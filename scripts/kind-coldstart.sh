#!/usr/bin/env bash
# Measure scale-from-zero in the kind cluster: request sent -> first byte.
#
# Each run:
#   1. waits until llama-server has 0 replicas and the router sees 0 backends;
#   2. sends one streaming chat request through the router;
#   3. records the time of the first response byte (curl time_starttransfer),
#      the time when spec.replicas became 1 (the scaler decision) and the time
#      when the pod became Ready.
#
# Prerequisites: make kind-up kind-deploy, and a port-forward to the router:
#   kubectl --context kind-llm-serve -n llm-serve port-forward svc/router 28080:8000
#
# Usage: scripts/kind-coldstart.sh [RUNS] [CSV]
set -euo pipefail

RUNS=${1:-3}
CSV=${2:-results/coldstart-kind.csv}
URL=${ROUTER_URL:-http://127.0.0.1:28080}
K="kubectl --context ${KUBE_CONTEXT:-kind-llm-serve} -n llm-serve"

now() { python3 -c 'import time; print(f"{time.time():.3f}")'; }
field() { curl -s -m 2 "$URL/internal/load" | python3 -c "import sys,json; print(json.load(sys.stdin)['$1'])"; }

[[ -f $CSV ]] || echo "run,start_utc,ttfb_s,total_s,http_code,scale_decision_s,pod_ready_s,image_on_node" > "$CSV"

for run in $(seq 1 "$RUNS"); do
  echo "run $run: waiting for 0 replicas and 0 router backends (scaler IDLE_TO_ZERO)..."
  until [[ $($K get deploy llama-server -o jsonpath='{.spec.replicas}') == 0 && $(field total_backends) == 0 ]]; do
    sleep 2
  done

  # Watch the Deployment in the background: first time spec=1, first time ready=1.
  t0=$(now)
  watch_out=$(mktemp)
  (
    spec_t="" ready_t=""
    while [[ -z $ready_t ]]; do
      # jsonpath prints no newline, so read returns 1: '|| true' keeps set -e quiet.
      read -r spec ready < <($K get deploy llama-server -o jsonpath='{.spec.replicas} {.status.readyReplicas}') || true
      t=$(now)
      [[ -z $spec_t && ${spec:-0} -ge 1 ]] && spec_t=$t
      [[ -z $ready_t && ${ready:-0} -ge 1 ]] && ready_t=$t
      sleep 0.2
    done
    echo "$spec_t $ready_t" > "$watch_out"
  ) &
  watcher=$!

  out=$(curl -sN -o /dev/null -m 200 -w '%{http_code} %{time_starttransfer} %{time_total}' \
    "$URL/v1/chat/completions" -H 'Content-Type: application/json' \
    -d '{"stream":true,"max_tokens":16,"temperature":0,"messages":[{"role":"user","content":"Say hello."}]}')
  read -r code ttfb total <<<"$out"
  wait "$watcher"
  read -r spec_t ready_t < "$watch_out"; rm -f "$watch_out"

  dec=$(python3 -c "print(f'{$spec_t-$t0:.2f}')")
  rdy=$(python3 -c "print(f'{$ready_t-$t0:.2f}')")
  start=$(date -u -r "${t0%.*}" +%Y-%m-%dT%H:%M:%SZ)
  echo "$run,$start,$ttfb,$total,$code,$dec,$rdy,yes" >> "$CSV"
  echo "run $run: http=$code ttfb=${ttfb}s total=${total}s scaler 0->1 at ${dec}s pod Ready at ${rdy}s"
done
