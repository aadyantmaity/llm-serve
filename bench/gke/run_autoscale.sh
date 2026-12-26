#!/usr/bin/env bash
# Autoscaling on GKE: the scaler runs with its default settings, and the load
# starts at 0 replicas and 0 llama nodes.
#
# Timeline:
#   0 .. DURATION_S      k6 "ramp" scenario: the rate goes from RATE/10 to RATE
#   .. + POST_S          no load: the scale-down (60 s cooldown for each step,
#                        and 5 min without demand for 1 -> 0)
# A sampler writes, each 2 s: spec.replicas, ready replicas, llama nodes and
# the /internal/load of all routers (routers.py). The k6 raw samples give the client-side TTFT.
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

if dry; then
  log "autoscale: 1 cell (ramp for $DURATION_S s, then $POST_S s without load)"
  stop_now 1 && exit 0
  k6_job "$OUT/k6"
  exit 0
fi
stop_now 1 && exit 0
ensure_script_cm
[[ $(k get deploy llama-server -o jsonpath='{.spec.replicas}') == 0 ]] || { log "llama-server must have 0 replicas"; exit 1; }
[[ $(k get deploy scaler -o jsonpath='{.status.readyReplicas}') == 1 ]] || { log "the scaler must run"; exit 1; }

samples=$OUT/samples.tsv
first=$OUT/first
( saved=0
  while :; do
    t=$(now_ms)
    spec=$(k get deploy llama-server -o jsonpath='{.spec.replicas}' 2>/dev/null || true)
    ready=$(k get deploy llama-server -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)
    nodes=$(kubectl --context "$CTX" get nodes -l cloud.google.com/gke-nodepool=llama --no-headers 2>/dev/null | grep -c . || true)
    load=$(routers_load 2>/dev/null || echo '{}')
    printf '%s\t%s\t%s\t%s\t%s\n' "$t" "${spec:-}" "${ready:-0}" "$nodes" "$load" >>"$samples"
    # Save the first pod, its node and its events: the from-zero cold start.
    # Take the Ready pod, not items[0]: items[0] can be a Pending pod with
    # no node. A failed kubectl call must not stop the sampler.
    if (( saved == 0 && ${ready:-0} >= 1 )); then
      pod=$(k get pods -l app=llama-server -o jsonpath='{range .items[?(@.status.containerStatuses[0].ready==true)]}{.metadata.name}{"\n"}{end}' 2>/dev/null | head -1 || true)
      node=$([[ -n $pod ]] && k get pod "$pod" -o jsonpath='{.spec.nodeName}' 2>/dev/null || true)
      if [[ -n $node ]] &&
         k get pod "$pod" -o json >"$first.pod.json" &&
         kubectl --context "$CTX" get node "$node" -o json >"$first.node.json" &&
         k get events --field-selector involvedObject.name="$pod" -o json >"$first.events.json"; then
        saved=1
      else
        rm -f "$first".*.json
      fi
    fi
    sleep 2
  done ) &
sampler=$!

k6_job "$OUT/k6" WORKLOAD=short STREAM=1 SCENARIO=ramp RATE="$RATE" DURATION_S="$DURATION_S" \
  GRACEFUL_S=120 MAX_TOKENS="$MAX_TOKENS" RUN_ID=autoscale K6_OUT=csv=/dev/stdout K6_CSV_TIME_FORMAT=unix_milli
log "load ended; observing the scale-down for $POST_S s"
# Short steps: a STOP file ends the observation early (the data so far stays).
end=$(( $(date +%s) + POST_S ))
while (( $(date +%s) < end )); do
  [[ -f $STOP_FILE ]] && { log "STOP file found: ending the scale-down observation early"; break; }
  sleep 5
done
kill "$sampler" 2>/dev/null || true
k logs deploy/scaler --since=1h >"$OUT/scaler.log" 2>&1 || true
"$PY" "$GKE_DIR/autoscale.py" "$samples" "$OUT/k6.raw.csv.gz" "$CSV"

# The from-zero cold start of this run, as one row of coldstart.csv
# (kind autoscale_first). t = 0 is the first sample (the load starts). The
# first byte is the end of the first successful request minus its
# http_req_receiving time (k6 sample times are request end times).
COLD_CSV=${COLD_CSV:-$RESULTS/coldstart.csv}
if [[ -s $first.pod.json && -s $first.node.json ]]; then
  [[ -f $COLD_CSV ]] || echo "run,kind,start_utc,ttfb_s,total_s,http_code,scaler_decision_s,node_created_s,node_ready_s,pod_scheduled_s,image_pull_s,container_started_s,pod_ready_s,node_name" >"$COLD_CSV"
  t0=$(head -1 "$samples" | cut -f1)
  spec_t=$(awk -F'\t' '$2>=1 {print $1; exit}' "$samples")
  fb=$("$PY" "$GKE_DIR/first_byte.py" "$OUT/k6.raw.csv.gz" "$t0")
  node=$("$PY" -c "import json,sys; print(json.load(open(sys.argv[1]))['metadata']['name'])" "$first.node.json")
  "$PY" "$GKE_DIR/coldstart_row.py" "$first" "$t0" "$spec_t" 1 autoscale_first 200 "$fb" "" "$node" >>"$COLD_CSV"
  log "from-zero cold start (autoscale_first): $(tail -1 "$COLD_CSV")"
fi
log "wrote $CSV"
