#!/usr/bin/env bash
# Failure: kill one of N llama-servers under steady load, restart it later.
# Measures the errors over time, the time until the router ejects the dead
# backend, and the time until the restarted backend serves again.
#
#   bench/run_failure.sh                                       # full run (~8 min)
#   FAKE=1 REPS=1 DURATION_S=20 KILL_AT_S=6 RESTART_AT_S=12 bench/run_failure.sh   # smoke test
#
# Timeline of one repetition (t = 0 when k6 starts):
#   0 .. KILL_AT_S         steady load on N healthy servers
#   KILL_AT_S              SIGKILL one llama-server (a crash: no graceful shutdown,
#                          open connections reset, streams in progress break off)
#   KILL_AT_S..RESTART_AT_S  N-1 servers carry the load
#   RESTART_AT_S           start the same server again on the same port
#   .. DURATION_S          load continues; the router health probe adds it back
# A background sampler reads the router's /internal/load and retry counter every second.
source "$(dirname "$0")/lib.sh"

N_SERVERS=${N_SERVERS:-3}
THREADS=${THREADS:-1}
PARALLEL=${PARALLEL:-4}
CTX=${CTX:-8192}
MAX_QUEUE=${MAX_QUEUE:-16}
POLICY=${POLICY:-least-outstanding}
RATE=${RATE:-2}               # requests per second (short workload)
REPS=${REPS:-3}
DURATION_S=${DURATION_S:-120}
KILL_AT_S=${KILL_AT_S:-40}
RESTART_AT_S=${RESTART_AT_S:-80}
MAX_TOKENS=${MAX_TOKENS:-64}
CSV=${CSV:-$RESULTS/failure.csv}
SUMMARY_CSV=${SUMMARY_CSV:-${CSV%.csv}_summary.csv}
OUT=${OUT:-$BENCH/out/failure/$(date +%Y%m%d-%H%M%S)}
ROUTER_PORT=18000
BASE_PORT=18081
VICTIM=0                      # index of the server that we kill

mkdir -p "$OUT" "$(dirname "$CSV")"
build_bins
[[ "${APPEND:-0}" == 1 ]] || rm -f "$CSV" "$SUMMARY_CSV"  # APPEND=1: add rows (chunked runs)
write_meta "${CSV%.csv}.meta.json" failure FAKE="${FAKE:-0}" N_SERVERS="$N_SERVERS" THREADS="$THREADS" \
  PARALLEL="$PARALLEL" CTX="$CTX" MAX_QUEUE="$MAX_QUEUE" POLICY="$POLICY" RATE="$RATE" REPS="$REPS" \
  DURATION_S="$DURATION_S" KILL_AT_S="$KILL_AT_S" RESTART_AT_S="$RESTART_AT_S" MAX_TOKENS="$MAX_TOKENS" \
  WORKLOAD=short STREAM=1 KILL_SIGNAL=KILL \
  ROUTER_DEFAULTS="health-interval=1s health-timeout=1s max-retries=2 (2 failed probes eject; a connection error ejects at once)"

now() { "$PY" "$BENCH/failure.py" now; }

backends=""
for i in $(seq 0 $((N_SERVERS - 1))); do backends+="${backends:+,}http://127.0.0.1:$((BASE_PORT + i))"; done

for rep in ${REP_LIST:-$(seq 1 "$REPS")}; do  # REP_LIST="2 3": run only these repetitions
  id="rep$rep"
  log "failure $id"
  pids=()
  for i in $(seq 0 $((N_SERVERS - 1))); do
    start_backend $((BASE_PORT + i)) "$THREADS" "$PARALLEL" "$CTX" "$OUT/$id.llama$i.log"
    pids+=("$LAST_PID")
  done
  for i in $(seq 0 $((N_SERVERS - 1))); do wait_ok "http://127.0.0.1:$((BASE_PORT + i))/health" 120; done
  start_router $ROUTER_PORT "$POLICY" "$backends" "$PARALLEL" "$MAX_QUEUE" "$OUT/$id.router.log"
  wait_router_healthy $ROUTER_PORT "$N_SERVERS" 30
  # Short warmup so that the first seconds of the timeline are not a cold start.
  k6_run "$OUT/$id.warmup.json" "$OUT/$id.warmup.log" -e TARGET="http://127.0.0.1:$ROUTER_PORT" \
    -e RATE="$RATE" -e DURATION_S=10 -e MAX_TOKENS="$MAX_TOKENS"

  "$PY" "$BENCH/failure.py" sample "http://127.0.0.1:$ROUTER_PORT" "$OUT/$id.samples.tsv" &
  sampler=$!
  PIDS+=($sampler)
  events="$OUT/$id.events.tsv"
  printf 'n_servers\t%s\nstart\t%s\n' "$N_SERVERS" "$(now)" >"$events"
  K6_CSV_TIME_FORMAT=unix_milli k6 run --quiet --no-color --out "csv=$OUT/$id.raw.csv.gz" \
    -e SUMMARY_OUT="$OUT/$id.json" -e TARGET="http://127.0.0.1:$ROUTER_PORT" -e WORKLOAD=short -e STREAM=1 \
    -e RATE="$RATE" -e DURATION_S="$DURATION_S" -e MAX_TOKENS="$MAX_TOKENS" -e RUN_ID="$id" \
    "$K6_SCRIPT" >"$OUT/$id.log" 2>&1 &
  k6pid=$!

  sleep "$KILL_AT_S"
  printf 'kill\t%s\n' "$(now)" >>"$events"
  kill -KILL "${pids[$VICTIM]}"
  log "killed server $VICTIM (pid ${pids[$VICTIM]})"
  sleep $((RESTART_AT_S - KILL_AT_S))
  printf 'restart\t%s\n' "$(now)" >>"$events"
  start_backend $((BASE_PORT + VICTIM)) "$THREADS" "$PARALLEL" "$CTX" "$OUT/$id.llama$VICTIM.restart.log"
  log "restarted server $VICTIM"

  wait "$k6pid" || log "k6 exited with an error (see $OUT/$id.log)"
  tail -1 "$OUT/$id.log" >&2
  kill "$sampler" 2>/dev/null || true
  "$PY" "$BENCH/failure.py" analyze --rep "$rep" --raw "$OUT/$id.raw.csv.gz" --samples "$OUT/$id.samples.tsv" \
    --events "$events" --timeline "$CSV" --summary "$SUMMARY_CSV"
  stop_all
done
log "wrote $CSV and $SUMMARY_CSV"
