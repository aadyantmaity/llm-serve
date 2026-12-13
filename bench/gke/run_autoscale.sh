#!/usr/bin/env bash
# Autoscaling on GKE: the scaler runs with its default settings, and the load
# starts at 0 replicas and 0 llama nodes.
#
# Timeline:
#   0 .. DURATION_S      k6 "ramp" scenario: the rate goes from RATE/10 to RATE
#   .. + POST_S          no load: the scale-down (60 s cooldown for each step,
#                        and 5 min without demand for 1 -> 0)
# A sampler writes, each 2 s: spec.replicas, ready replicas, llama nodes and
# the router /internal/load. The k6 raw samples give the client-side TTFT.
# bench/gke/autoscale.py joins them into one row for each 5 s.
#
#   RATE=3 DURATION_S=300 POST_S=420 bench/gke/run_autoscale.sh
source "$(dirname "$0")/lib.sh"

RATE=${RATE:-3}
DURATION_S=${DURATION_S:-300}
POST_S=${POST_S:-420}
MAX_TOKENS=${MAX_TOKENS:-64}
CSV=${CSV:-$RESULTS/autoscale.csv}
OUT=${OUT:-$BENCH/out/gke/autoscale/$(date +%Y%m%d-%H%M%S)}
mkdir -p "$OUT"

ensure_script_cm
ensure_pf
[[ $(k get deploy llama-server -o jsonpath='{.spec.replicas}') == 0 ]] || { log "llama-server must have 0 replicas"; exit 1; }
[[ $(k get deploy scaler -o jsonpath='{.status.readyReplicas}') == 1 ]] || { log "the scaler must run"; exit 1; }

samples=$OUT/samples.tsv
( while :; do
    t=$(now_ms)
    spec=$(k get deploy llama-server -o jsonpath='{.spec.replicas}' 2>/dev/null)
    ready=$(k get deploy llama-server -o jsonpath='{.status.readyReplicas}' 2>/dev/null)
    nodes=$(kubectl --context "$CTX" get nodes -l cloud.google.com/gke-nodepool=llama --no-headers 2>/dev/null | grep -c . || true)
    ensure_pf >/dev/null 2>&1 || true
    load=$(curl -fs -m 1 "$ROUTER/internal/load" || echo '{}')
    printf '%s\t%s\t%s\t%s\t%s\n' "$t" "${spec:-}" "${ready:-0}" "$nodes" "$load" >>"$samples"
    sleep 2
  done ) &
sampler=$!

k6_job "$OUT/k6" WORKLOAD=short STREAM=1 SCENARIO=ramp RATE="$RATE" DURATION_S="$DURATION_S" \
  GRACEFUL_S=120 MAX_TOKENS="$MAX_TOKENS" RUN_ID=autoscale K6_OUT=csv=/dev/stdout K6_CSV_TIME_FORMAT=unix_milli
log "load ended; observing the scale-down for $POST_S s"
sleep "$POST_S"
kill "$sampler" 2>/dev/null || true
k logs deploy/scaler --since=1h >"$OUT/scaler.log" 2>&1 || true
"$PY" "$GKE_DIR/autoscale.py" "$samples" "$OUT/k6.raw.csv.gz" "$CSV"
log "wrote $CSV"
