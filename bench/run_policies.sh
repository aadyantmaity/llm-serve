#!/usr/bin/env bash
# Routing policies: round-robin vs least-outstanding vs prefix-hash on the
# multi-turn "sessions" workload, at several fixed arrival rates.
#
#   bench/run_policies.sh                                   # full run
#   FAKE=1 REPS=1 RATES=1 DURATION_S=5 WARMUP_S=3 bench/run_policies.sh   # smoke test, no model
#
# Each measurement is one (rate, policy, rep) cell:
#   1. Start N fresh llama-servers. Fresh = empty KV cache and empty prompt cache,
#      so no cell can profit from the cache of an earlier cell.
#   2. Start the router with the policy.
#   3. Warmup: WARMUP_S of short independent prompts at 1 req/s. They warm the
#      processes (page cache, allocator, thread pools) but leave no session
#      prefix in any cache.
#   4. Measure: DURATION_S of session arrivals at RATE sessions/s.
#   5. Stop everything.
# The policy order rotates with the repetition, so a slow drift of the machine
# (heat, background work) does not always hit the same policy.
source "$(dirname "$0")/lib.sh"

N_SERVERS=${N_SERVERS:-3}
THREADS=${THREADS:-1}          # per server; 3 x 1 fits the 4 performance cores of the M4
PARALLEL=${PARALLEL:-4}        # llama-server slots = router max-inflight per backend
CTX=${CTX:-8192}               # 2048 tokens per slot
MAX_QUEUE=${MAX_QUEUE:-16}
POLICIES=(${POLICIES:-round-robin least-outstanding prefix-hash})
RATES=${RATES:-"0.1 0.2 0.3"}  # sessions per second; one session = 4 requests
REPS=${REPS:-3}
DURATION_S=${DURATION_S:-60}
WARMUP_S=${WARMUP_S:-8}
THINK_S=${THINK_S:-1}
MAX_TOKENS=${MAX_TOKENS:-32}
CSV=${CSV:-$RESULTS/policies.csv}
OUT=${OUT:-$BENCH/out/policies/$(date +%Y%m%d-%H%M%S)}
ROUTER_PORT=18000
BASE_PORT=18081

mkdir -p "$OUT" "$(dirname "$CSV")"
build_bins
[[ "${APPEND:-0}" == 1 ]] || rm -f "$CSV"  # APPEND=1: add rows (chunked runs)
write_meta "${CSV%.csv}.meta.json" policies FAKE="${FAKE:-0}" N_SERVERS="$N_SERVERS" THREADS="$THREADS" \
  PARALLEL="$PARALLEL" CTX="$CTX" MAX_QUEUE="$MAX_QUEUE" POLICIES="${POLICIES[*]}" RATES="$RATES" REPS="$REPS" \
  DURATION_S="$DURATION_S" WARMUP_S="$WARMUP_S" THINK_S="$THINK_S" MAX_TOKENS="$MAX_TOKENS" \
  WORKLOAD=sessions STREAM=1 TURNS=4 LLAMA="-ngl 0 --threads $THREADS --parallel $PARALLEL --ctx-size $CTX --no-kv-unified --cache-ram ${LLAMA_CACHE_RAM:-512}"

backends=""
for i in $(seq 0 $((N_SERVERS - 1))); do backends+="${backends:+,}http://127.0.0.1:$((BASE_PORT + i))"; done

np=${#POLICIES[@]}
for rep in ${REP_LIST:-$(seq 1 "$REPS")}; do  # REP_LIST="2 3": run only these repetitions
  for rate in $RATES; do
    for k in $(seq 0 $((np - 1))); do
      policy=${POLICIES[$(((k + rep - 1) % np))]}
      id="rate$rate-$policy-rep$rep"
      log "policies $id"
      for i in $(seq 0 $((N_SERVERS - 1))); do
        start_backend $((BASE_PORT + i)) "$THREADS" "$PARALLEL" "$CTX" "$OUT/$id.llama$i.log"
      done
      for i in $(seq 0 $((N_SERVERS - 1))); do wait_ok "http://127.0.0.1:$((BASE_PORT + i))/health" 120; done
      QUIET_TAG=$id wait_quiet
      start_router $ROUTER_PORT "$policy" "$backends" "$PARALLEL" "$MAX_QUEUE" "$OUT/$id.router.log"
      wait_router_healthy $ROUTER_PORT "$N_SERVERS" 30

      common=(-e TARGET="http://127.0.0.1:$ROUTER_PORT" -e WORKLOAD=sessions -e STREAM=1
              -e RATE="$rate" -e THINK_S="$THINK_S" -e MAX_TOKENS="$MAX_TOKENS")
      # Warmup with short independent prompts: it touches the model on each server
      # but leaves no session prefix in any cache.
      k6_run "$OUT/$id.warmup.json" "$OUT/$id.warmup.log" -e TARGET="http://127.0.0.1:$ROUTER_PORT" \
        -e WORKLOAD=short -e RATE=1 -e DURATION_S="$WARMUP_S" -e MAX_TOKENS=16
      scrape "http://127.0.0.1:$ROUTER_PORT/metrics" "$OUT/$id.before.prom"
      k6_run "$OUT/$id.json" "$OUT/$id.log" "${common[@]}" -e DURATION_S="$DURATION_S" -e RUN_ID="$id"
      scrape "http://127.0.0.1:$ROUTER_PORT/metrics" "$OUT/$id.after.prom"

      "$PY" "$BENCH/summarize.py" --csv "$CSV" --summary "$OUT/$id.json" \
        --prom-before "$OUT/$id.before.prom" --prom-after "$OUT/$id.after.prom" \
        --set policy="$policy" --set rate_sessions_per_s="$rate" \
        --set offered_req_per_s="$(awk "BEGIN{print $rate*4}")" --set rep="$rep"
      stop_all
    done
  done
done
log "wrote $CSV"
