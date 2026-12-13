#!/usr/bin/env bash
# Router overhead: k6 -> fakebackend directly vs k6 -> router -> fakebackend.
#
#   bench/run_router_overhead.sh            # full run (~10 min)
#   REPS=1 DURATION_S=5 RATES=50 bench/run_router_overhead.sh   # smoke test
#
# The fake backend has a fixed, small cost (TTFT 10 ms, 16 tokens at 1000 tok/s)
# and no slot limit, so the only difference between the two paths is the router:
# one extra HTTP hop, body parsing, the policy, the limiter and the streaming copy.
# The router gets very large slot and queue limits here, so its admission control
# never makes a request wait; we measure the proxy cost, not queueing.
#
# The two targets alternate inside each repetition (direct, router, router, direct, ...)
# so that slow drift of the machine (heat, background work) hits both equally.
source "$(dirname "$0")/lib.sh"

RATES=${RATES:-"50 200 500"}   # requests per second
REPS=${REPS:-3}
DURATION_S=${DURATION_S:-30}
FAKE_TTFT=${FAKE_TTFT:-10ms}
FAKE_TPS=${FAKE_TPS:-1000}
MAX_TOKENS=${MAX_TOKENS:-16}
CSV=${CSV:-$RESULTS/router_overhead.csv}
OUT=${OUT:-$BENCH/out/router_overhead/$(date +%Y%m%d-%H%M%S)}
FAKE_PORT=18101
ROUTER_PORT=18000

mkdir -p "$OUT" "$(dirname "$CSV")"
build_bins
[[ "${APPEND:-0}" == 1 ]] || rm -f "$CSV"  # APPEND=1: add rows (chunked runs)
write_meta "${CSV%.csv}.meta.json" router_overhead RATES="$RATES" REPS="$REPS" DURATION_S="$DURATION_S" \
  FAKE_TTFT="$FAKE_TTFT" FAKE_TPS="$FAKE_TPS" MAX_TOKENS="$MAX_TOKENS" STREAM=1 WORKLOAD=short \
  ROUTER="policy=least-outstanding max-inflight=100000 max-queue=100000" \
  NOTE="k6, router and fakebackend share one machine"

start_fake $FAKE_PORT fake "$OUT/fake.log" -ttft "$FAKE_TTFT" -tokens-per-sec "$FAKE_TPS" -parallel 0
start_router $ROUTER_PORT least-outstanding "http://127.0.0.1:$FAKE_PORT" 100000 100000 "$OUT/router.log"
wait_ok "http://127.0.0.1:$FAKE_PORT/health" 10
wait_ok "http://127.0.0.1:$ROUTER_PORT/healthz" 10
sleep 2 # first health probe

# Short warmup of both paths (connection pools, Go runtime, page cache).
for t in "http://127.0.0.1:$FAKE_PORT" "http://127.0.0.1:$ROUTER_PORT"; do
  k6_run "$OUT/warmup.json" "$OUT/warmup.log" -e TARGET="$t" -e RATE=50 -e DURATION_S=5 -e MAX_TOKENS="$MAX_TOKENS"
done

for rep in ${REP_LIST:-$(seq 1 "$REPS")}; do  # REP_LIST="2 3": run only these repetitions
  for rate in $RATES; do
    if (( rep % 2 )); then order="direct router"; else order="router direct"; fi
    for target in $order; do
      port=$FAKE_PORT; [[ $target == router ]] && port=$ROUTER_PORT
      id="rep$rep-rate$rate-$target"
      log "overhead $id"
      prom=()
      if [[ $target == router ]]; then
        scrape "http://127.0.0.1:$ROUTER_PORT/metrics" "$OUT/$id.before.prom"
      fi
      k6_run "$OUT/$id.json" "$OUT/$id.log" -e TARGET="http://127.0.0.1:$port" -e RATE="$rate" \
        -e DURATION_S="$DURATION_S" -e MAX_TOKENS="$MAX_TOKENS" -e STREAM=1 -e WORKLOAD=short
      if [[ $target == router ]]; then
        scrape "http://127.0.0.1:$ROUTER_PORT/metrics" "$OUT/$id.after.prom"
        prom=(--prom-before "$OUT/$id.before.prom" --prom-after "$OUT/$id.after.prom")
      fi
      "$PY" "$BENCH/summarize.py" --csv "$CSV" --summary "$OUT/$id.json" "${prom[@]+"${prom[@]}"}" \
        --set target="$target" --set rate="$rate" --set rep="$rep"
    done
  done
done
log "wrote $CSV"
