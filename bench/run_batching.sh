#!/usr/bin/env bash
# Batching: one llama-server, sweep --parallel (number of slots decoded together
# in one batch) and the arrival rate. Gives the throughput vs latency tradeoff.
#
#   bench/run_batching.sh                                        # full run
#   FAKE=1 REPS=1 PARALLELS="1 4" RATES="2 8" DURATION_S=5 bench/run_batching.sh   # smoke test
#
# k6 talks to llama-server directly (no router), so the curve shows only the
# server. llama-server queues extra requests without a limit; above capacity
# the queue (and the latency) grows for the whole run. Such points show as a
# served rate below the offered rate and a very high p99.
#
# CTX grows with PARALLEL (CTX_PER_SLOT tokens per slot), so each request has
# the same context budget at every PARALLEL value.
# Workload: independent short prompts, MAX_TOKENS output tokens each (ignore_eos),
# so every request does the same amount of decode work.
source "$(dirname "$0")/lib.sh"

THREADS=${THREADS:-3}          # 3 of the 4 performance cores; one stays free for k6
PARALLELS=${PARALLELS:-"1 2 4 8"}
CTX_PER_SLOT=${CTX_PER_SLOT:-2048}
RATES=${RATES:-"0.5 1 2 4"}     # requests per second
REPS=${REPS:-3}
DURATION_S=${DURATION_S:-40}
GRACEFUL_S=${GRACEFUL_S:-30}  # overloaded runs: stop waiting for the backlog after this
WARMUP_S=${WARMUP_S:-10}
MAX_TOKENS=${MAX_TOKENS:-64}
CSV=${CSV:-$RESULTS/batching.csv}
OUT=${OUT:-$BENCH/out/batching/$(date +%Y%m%d-%H%M%S)}
PORT=18091

mkdir -p "$OUT" "$(dirname "$CSV")"
[[ "${FAKE:-0}" == 1 ]] && build_bins
[[ "${APPEND:-0}" == 1 ]] || rm -f "$CSV"  # APPEND=1: add rows (chunked runs)
write_meta "${CSV%.csv}.meta.json" batching FAKE="${FAKE:-0}" THREADS="$THREADS" PARALLELS="$PARALLELS" \
  CTX_PER_SLOT="$CTX_PER_SLOT" RATES="$RATES" REPS="$REPS" DURATION_S="$DURATION_S" WARMUP_S="$WARMUP_S" \
  GRACEFUL_S="$GRACEFUL_S" MAX_TOKENS="$MAX_TOKENS" WORKLOAD=short STREAM=1 TARGET="llama-server direct (no router)" \
  LLAMA="-ngl 0 --threads $THREADS --ctx-size PARALLEL*$CTX_PER_SLOT --no-kv-unified --cont-batching"

for rep in ${REP_LIST:-$(seq 1 "$REPS")}; do  # REP_LIST="2 3": run only these repetitions
  for parallel in $PARALLELS; do
    ctx=$((parallel * CTX_PER_SLOT))
    log "batching rep$rep parallel=$parallel ctx=$ctx"
    start_backend $PORT "$THREADS" "$parallel" "$ctx" "$OUT/rep$rep-p$parallel.llama.log"
    wait_ok "http://127.0.0.1:$PORT/health" 120
    k6_run "$OUT/rep$rep-p$parallel.warmup.json" "$OUT/rep$rep-p$parallel.warmup.log" \
      -e TARGET="http://127.0.0.1:$PORT" -e RATE=0.5 -e DURATION_S="$WARMUP_S" -e MAX_TOKENS="$MAX_TOKENS"
    # Rates go up within one server start: a low-rate run leaves nothing behind,
    # and before each run we wait until the server is idle again.
    for rate in $RATES; do
      id="rep$rep-p$parallel-rate$rate"
      wait_backend_idle $PORT 180
      QUIET_TAG=$id wait_quiet
      scrape "http://127.0.0.1:$PORT/metrics" "$OUT/$id.before.prom"
      k6_run "$OUT/$id.json" "$OUT/$id.log" -e TARGET="http://127.0.0.1:$PORT" -e WORKLOAD=short -e STREAM=1 \
        -e RATE="$rate" -e DURATION_S="$DURATION_S" -e GRACEFUL_S="$GRACEFUL_S" -e MAX_TOKENS="$MAX_TOKENS" -e RUN_ID="$id"
      scrape "http://127.0.0.1:$PORT/metrics" "$OUT/$id.after.prom"
      "$PY" "$BENCH/summarize.py" --csv "$CSV" --summary "$OUT/$id.json" \
        --llama-before "$OUT/$id.before.prom" --llama-after "$OUT/$id.after.prom" \
        --set parallel="$parallel" --set ctx="$ctx" --set threads="$THREADS" \
        --set offered_req_per_s="$rate" --set rep="$rep"
    done
    stop_all
  done
done
log "wrote $CSV"
