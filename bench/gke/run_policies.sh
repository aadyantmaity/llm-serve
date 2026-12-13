#!/usr/bin/env bash
# Routing policies on GKE: the same method as bench/run_policies.sh.
#
# Each (rate, policy, rep) cell:
#   1. Set ROUTING_POLICY on the router (a rollout of the router).
#   2. COLD_CACHE=1: delete the 3 llama-server pods and wait for 3 new ready
#      pods (empty KV cache and prompt cache). Approximately 40 s more for
#      each cell.
#      COLD_CACHE=0 (default): keep the pods. Each cell uses a new RUN_ID,
#      and the first line of each session prompt contains it. Thus no
#      prompt of a cell can match the cached prefix of an earlier cell.
#      The tradeoff: the slots and the prompt cache of the pods are not
#      empty, and the process is warm (page cache, allocator).
#   3. Warmup: WARMUP_S of short prompts at 1 req/s (no session prefix).
#   4. Measure: DURATION_S of session arrivals at RATE sessions/s.
# The scaler must be stopped (replicas 0), so that the replica count stays 3.
# The policy order rotates with the repetition, as in the local runner.
#
#   RATES="0.05 0.1" REPS=3 bench/gke/run_policies.sh
source "$(dirname "$0")/lib.sh"

N_SERVERS=3
POLICIES=(${POLICIES:-round-robin least-outstanding prefix-hash})
RATES=${RATES:-"0.05 0.1"}
REPS=${REPS:-3}
DURATION_S=${DURATION_S:-60}
WARMUP_S=${WARMUP_S:-8}
THINK_S=${THINK_S:-1}
MAX_TOKENS=${MAX_TOKENS:-32}
# A session takes about 2 min on one e2 thread. 300 s lets the sessions that
# start near the end complete, so k6 does not count them as errors.
GRACEFUL_S=${GRACEFUL_S:-300}
COLD_CACHE=${COLD_CACHE:-0}
CSV=${CSV:-$RESULTS/policies.csv}
OUT=${OUT:-$BENCH/out/gke/policies/$(date +%Y%m%d-%H%M%S)}
dry && OUT=$(mktemp -d) CSV=/dev/null
mkdir -p "$OUT"
[[ "${APPEND:-0}" == 1 ]] || dry || rm -f "$CSV"

ensure_script_cm
np=${#POLICIES[@]}
reps=(${REP_LIST:-$(seq 1 "$REPS")}); rates=($RATES)
total=$(( ${#reps[@]} * ${#rates[@]} * np )); cell=0
for rep in ${REP_LIST:-$(seq 1 "$REPS")}; do
  for rate in $RATES; do
    for kk in $(seq 0 $((np - 1))); do
      policy=${POLICIES[$(((kk + rep - 1) % np))]}
      id="rate$rate-$policy-rep$rep"
      stop_now $((total - cell)) && break 3
      cell=$((cell + 1))
      log "policies $id (cell $cell of $total)"
      dry && { k6_job "$OUT/$id"; continue; }
      set_policy "$policy"
      if [[ $COLD_CACHE == 1 ]]; then
        fresh_llama $N_SERVERS
      else
        k scale deploy/llama-server --replicas=$N_SERVERS >/dev/null
        k rollout status deploy/llama-server --timeout=600s >/dev/null
        wait_router_healthy $N_SERVERS 300
      fi
      k6_job "$OUT/$id.warmup" WORKLOAD=short RATE=1 DURATION_S="$WARMUP_S" MAX_TOKENS=16
      ensure_pf
      scrape "$ROUTER/metrics" "$OUT/$id.before.prom"
      k6_job "$OUT/$id" WORKLOAD=sessions STREAM=1 RATE="$rate" THINK_S="$THINK_S" \
        MAX_TOKENS="$MAX_TOKENS" DURATION_S="$DURATION_S" GRACEFUL_S="$GRACEFUL_S" RUN_ID="$id-$(date +%s)"
      ensure_pf
      scrape "$ROUTER/metrics" "$OUT/$id.after.prom"
      "$PY" "$BENCH/summarize.py" --csv "$CSV" --summary "$OUT/$id.json" \
        --prom-before "$OUT/$id.before.prom" --prom-after "$OUT/$id.after.prom" \
        --set policy="$policy" --set rate_sessions_per_s="$rate" \
        --set offered_req_per_s="$("$PY" -c "print($rate*4)")" --set rep="$rep" --set cold_cache="$COLD_CACHE"
    done
  done
done
log "wrote $CSV"
