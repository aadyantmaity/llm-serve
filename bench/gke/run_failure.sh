#!/usr/bin/env bash
# Failure on GKE: kill one of 3 llama-server pods under steady load.
# The same load and analysis as bench/run_failure.sh, with two differences:
#   - The kill is `kubectl delete pod --grace-period=0 --force` (no preStop,
#     no drain). Kubernetes starts the replacement pod itself; we do not.
#   - The "restart" event is the time when the replacement pod is Ready.
#     Thus rejoined_after_restart_s is the time from Ready to "the router
#     uses the pod again". The full recovery is restart_s - kill_s + that.
# The k6 raw samples come from the Job log (K6_OUT=csv=/dev/stdout).
# The k6 clock (in the pod) and this machine's clock (events, router
# samples) are both NTP clocks; their difference is not corrected.
#
#   RATE=1 REPS=3 bench/gke/run_failure.sh
source "$(dirname "$0")/lib.sh"

N_SERVERS=3
RATE=${RATE:-1}
REPS=${REPS:-3}
DURATION_S=${DURATION_S:-120}
KILL_AT_S=${KILL_AT_S:-40}
MAX_TOKENS=${MAX_TOKENS:-64}
CSV=${CSV:-$RESULTS/failure.csv}
SUMMARY_CSV=${SUMMARY_CSV:-${CSV%.csv}_summary.csv}
OUT=${OUT:-$BENCH/out/gke/failure/$(date +%Y%m%d-%H%M%S)}
dry && OUT=$(mktemp -d) CSV=/dev/null SUMMARY_CSV=/dev/null
mkdir -p "$OUT"
[[ "${APPEND:-0}" == 1 ]] || dry || rm -f "$CSV" "$SUMMARY_CSV"

ensure_script_cm
set_policy least-outstanding
reps=(${REP_LIST:-$(seq 1 "$REPS")}); total=${#reps[@]}; cell=0
for rep in "${reps[@]}"; do
  id="rep$rep"
  stop_now $((total - cell)) && break
  cell=$((cell + 1))
  log "failure $id (cell $cell of $total)"
  dry && { k6_job "$OUT/$id"; continue; }
  fresh_llama $N_SERVERS
  k6_job "$OUT/$id.warmup" WORKLOAD=short RATE="$RATE" DURATION_S=10 MAX_TOKENS="$MAX_TOKENS"
  ensure_pf

  "$PY" "$BENCH/failure.py" sample "$ROUTER" "$OUT/$id.samples.tsv" &
  sampler=$!
  events="$OUT/$id.events.tsv"
  k6_job "$OUT/$id" WORKLOAD=short STREAM=1 RATE="$RATE" DURATION_S="$DURATION_S" \
    MAX_TOKENS="$MAX_TOKENS" RUN_ID="$id" K6_OUT=csv=/dev/stdout K6_CSV_TIME_FORMAT=unix_milli &
  job=$!
  # t = 0 when the k6 pod runs.
  until [[ $(k get pods -l job-name=k6 -o jsonpath='{.items[0].status.phase}' 2>/dev/null) == Running ]]; do sleep 0.3; done
  printf 'n_servers\t%s\nstart\t%s\n' "$N_SERVERS" "$(now_ms)" >"$events"
  sleep "$KILL_AT_S"
  victim=$(k get pods -l app=llama-server -o jsonpath='{.items[0].metadata.name}')
  printf 'kill\t%s\n' "$(now_ms)" >>"$events"
  k delete pod "$victim" --grace-period=0 --force >/dev/null 2>&1
  log "killed $victim"
  # The replacement: a llama-server pod that is not one of the old pods and is Ready.
  until k get pods -l app=llama-server -o jsonpath='{range .items[*]}{.metadata.name} {.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' \
        | awk -v v="$victim" '$1!=v && $2=="True"' | grep -c . | grep -qx "$N_SERVERS"; do sleep 0.3; done
  printf 'restart\t%s\n' "$(now_ms)" >>"$events"
  log "replacement Ready"
  wait "$job" || log "k6 job error"
  kill "$sampler" 2>/dev/null || true
  "$PY" "$BENCH/failure.py" analyze --rep "$rep" --raw "$OUT/$id.raw.csv.gz" --samples "$OUT/$id.samples.tsv" \
    --events "$events" --timeline "$CSV" --summary "$SUMMARY_CSV"
done
log "wrote $CSV and $SUMMARY_CSV"
