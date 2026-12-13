#!/usr/bin/env bash
# Cold start on GKE: request sent -> first response byte, from 0 replicas.
#
# Two kinds of run:
#   cold_node  0 replicas and 0 llama nodes. The cluster autoscaler must add a
#              node, and the node must pull the llama-server image.
#   warm_node  0 replicas, but the llama node from the run before still
#              exists and has the image.
# Each cold_node run is followed by one warm_node run.
#
# The scaler must run (it does 0 -> 1). The request goes through a
# port-forward to the router; for one request that adds only milliseconds.
# The breakdown comes from the Kubernetes objects. Their times have a
# resolution of 1 s.
#
#   RUNS=3 bench/gke/run_coldstart.sh
source "$(dirname "$0")/lib.sh"

RUNS=${RUNS:-3}
ZONE=${ZONE:-us-west1-a}
CLUSTER=${CLUSTER:-llm-serve}
CSV=${CSV:-$RESULTS/coldstart.csv}
OUT=${OUT:-$BENCH/out/gke/coldstart/$(date +%Y%m%d-%H%M%S)}
mkdir -p "$OUT"
[[ "${APPEND:-0}" == 1 ]] || rm -f "$CSV"
[[ -f $CSV ]] || echo "run,kind,start_utc,ttfb_s,total_s,http_code,scaler_decision_s,node_created_s,node_ready_s,pod_scheduled_s,image_pull_s,container_started_s,pod_ready_s,node_name" >"$CSV"

llama_nodes() { kubectl --context "$CTX" get nodes -l cloud.google.com/gke-nodepool=llama --no-headers 2>/dev/null | grep -c . || true; }

wait_zero_replicas() {
  k scale deploy/llama-server --replicas=0 >/dev/null
  until [[ -z $(k get pods -l app=llama-server --no-headers 2>/dev/null) ]]; do sleep 2; done
  wait_router_zero
}
wait_router_zero() {
  until ensure_pf && [[ $(load_field total_backends 2>/dev/null) == 0 ]]; do sleep 1; done
}

# remove_llama_nodes: resize the llama pool to 0 now. The cluster autoscaler
# can add nodes again later (the autoscaling limits stay 0..3).
remove_llama_nodes() {
  gcloud container clusters resize "$CLUSTER" --node-pool llama --num-nodes 0 --zone "$ZONE" --quiet >/dev/null 2>&1
  until [[ $(llama_nodes) == 0 ]]; do sleep 5; done
}

one_run() {
  local run=$1 kind=$2
  ensure_pf
  local t0 spec_t="" out
  t0=$(now_ms)
  # Background watcher: the first time spec.replicas >= 1 (the scaler decision).
  ( while :; do
      r=$(k get deploy llama-server -o jsonpath='{.spec.replicas}' 2>/dev/null || echo 0)
      if (( ${r:-0} >= 1 )); then now_ms >"$OUT/spec_t"; break; fi
      sleep 0.3
    done ) &
  local w=$!
  out=$(curl -sN -o /dev/null -m 400 -w '%{http_code} %{time_starttransfer} %{time_total}' \
    "$ROUTER/v1/chat/completions" -H 'Content-Type: application/json' \
    -d '{"stream":true,"max_tokens":16,"temperature":0,"messages":[{"role":"user","content":"Say hello."}]}' || true)
  wait "$w" 2>/dev/null || true
  spec_t=$(cat "$OUT/spec_t" 2>/dev/null || echo ""); rm -f "$OUT/spec_t"
  read -r code ttfb total <<<"$out"

  local pod node
  pod=$(k get pods -l app=llama-server -o jsonpath='{.items[0].metadata.name}')
  node=$(k get pod "$pod" -o jsonpath='{.spec.nodeName}')
  k get pod "$pod" -o json >"$OUT/run$run-$kind.pod.json"
  kubectl --context "$CTX" get node "$node" -o json >"$OUT/run$run-$kind.node.json"
  k get events --field-selector involvedObject.name="$pod" -o json >"$OUT/run$run-$kind.events.json"
  "$PY" - "$OUT/run$run-$kind" "$t0" "${spec_t:-}" "$run" "$kind" "$code" "$ttfb" "$total" "$node" >>"$CSV" <<'EOF'
import json, sys, datetime as dt, re
pre, t0, spec_t, run, kind, code, ttfb, total, node = sys.argv[1:]
t0 = int(t0) / 1000
ts = lambda s: dt.datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc).timestamp()
rel = lambda t: "" if t is None else f"{t - t0:.1f}"
pod = json.load(open(pre + ".pod.json")); nd = json.load(open(pre + ".node.json"))
ev = json.load(open(pre + ".events.json"))["items"]
cond = {c["type"]: ts(c["lastTransitionTime"]) for c in pod["status"]["conditions"]}
ncond = {c["type"]: ts(c["lastTransitionTime"]) for c in nd["status"]["conditions"]}
node_created = ts(nd["metadata"]["creationTimestamp"])
started = pod["status"]["containerStatuses"][0]["state"].get("running", {}).get("startedAt")
pull = ""
for e in ev:
    m = re.search(r"Successfully pulled image .* in ([0-9.]+)(ms|s)", e.get("message", ""))
    if m:
        pull = float(m.group(1)) / (1000 if m.group(2) == "ms" else 1)
    elif "already present on machine" in e.get("message", ""):
        pull = 0.0
# A node created before the request (warm_node) gets an empty value.
nc = node_created if node_created >= t0 - 1 else None
nr = ncond.get("Ready") if nc else None
print(",".join(str(x) for x in [
    run, kind, dt.datetime.fromtimestamp(t0, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    ttfb, total, code, "" if not spec_t else f"{int(spec_t)/1000 - t0:.1f}",
    rel(nc), rel(nr), rel(cond.get("PodScheduled")),
    "" if pull == "" else f"{pull:.1f}", rel(ts(started)) if started else "", rel(cond.get("Ready")), node]))
EOF
  log "run $run $kind: http=$code ttfb=${ttfb}s"
  tail -1 "$CSV" >&2
}

for run in $(seq 1 "$RUNS"); do
  log "run $run: 0 replicas and 0 llama nodes"
  wait_zero_replicas
  remove_llama_nodes
  one_run "$run" cold_node
  log "run $run: 0 replicas, warm node"
  wait_zero_replicas
  if [[ $(llama_nodes) -ge 1 ]]; then one_run "$run" warm_node; else log "the node is already gone: no warm run"; fi
done
log "wrote $CSV"
