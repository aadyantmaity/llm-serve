#!/usr/bin/env bash
# Batching on GKE: the same method as bench/run_batching.sh.
# One llama-server pod (1 thread, 1.25 CPU, on its own e2-standard-2 node).
# k6 sends requests to the pod IP directly (no router), so the curve shows
# only the server. For each PARALLEL value, the Deployment gets new
# LLAMA_ARG_N_PARALLEL and LLAMA_ARG_CTX_SIZE values (a rollout on the same
# node). The scaler must be stopped.
#
#   PARALLELS="1 2 4 8" RATES="0.25 0.5 1" REPS=2 bench/gke/run_batching.sh
source "$(dirname "$0")/lib.sh"

PARALLELS=${PARALLELS:-"1 2 4 8"}
CTX_PER_SLOT=${CTX_PER_SLOT:-2048}
RATES=${RATES:-"0.25 0.5 1"}
REPS=${REPS:-2}
DURATION_S=${DURATION_S:-40}
GRACEFUL_S=${GRACEFUL_S:-30}
WARMUP_S=${WARMUP_S:-10}
MAX_TOKENS=${MAX_TOKENS:-64}
CSV=${CSV:-$RESULTS/batching.csv}
OUT=${OUT:-$BENCH/out/gke/batching/$(date +%Y%m%d-%H%M%S)}
PF_LLAMA_PORT=28081
LLAMA=http://127.0.0.1:$PF_LLAMA_PORT
dry && OUT=$(mktemp -d) CSV=/dev/null
mkdir -p "$OUT"
[[ "${APPEND:-0}" == 1 ]] || dry || rm -f "$CSV"

LPF=""
llama_pf() {
  [[ -n $LPF ]] && kill "$LPF" 2>/dev/null || true
  k port-forward "pod/$1" "$PF_LLAMA_PORT:8080" >/dev/null 2>&1 &
  LPF=$!
  for _ in $(seq 1 50); do curl -fs -m 1 "$LLAMA/health" >/dev/null 2>&1 && return 0; sleep 0.2; done
  log "port-forward to $1 does not answer"; return 1
}
trap 'stop_pf; [[ -n $LPF ]] && kill $LPF 2>/dev/null || true' EXIT

# Wait until the server has no running and no waiting requests.
wait_idle() {
  for _ in $(seq 1 180); do
    m=$(curl -fs -m 2 "$LLAMA/metrics" || true)
    p=$(awk '/^llamacpp:requests_processing /{print $2}' <<<"$m")
    d=$(awk '/^llamacpp:requests_deferred /{print $2}' <<<"$m")
    [[ ${p%.*} == 0 && ${d%.*} == 0 ]] && return 0
    sleep 1
  done
  log "llama-server not idle after 180 s"
}

ensure_script_cm
reps=(${REP_LIST:-$(seq 1 "$REPS")}); pars=($PARALLELS); rates=($RATES)
total=$(( ${#reps[@]} * ${#pars[@]} * ${#rates[@]} )); cell=0
for rep in ${REP_LIST:-$(seq 1 "$REPS")}; do
  for parallel in $PARALLELS; do
    ctx=$((parallel * CTX_PER_SLOT))
    stop_now $((total - cell)) && break 2
    log "batching rep$rep parallel=$parallel ctx=$ctx"
    if dry; then
      for rate in $RATES; do
        stop_now $((total - cell)) && break 3
        cell=$((cell + 1)); log "batching rep$rep-p$parallel-rate$rate (cell $cell of $total)"
        k6_job "$OUT/rep$rep-p$parallel-rate$rate"
      done
      continue
    fi
    k scale deploy/llama-server --replicas=1 >/dev/null
    k set env deploy/llama-server LLAMA_ARG_N_PARALLEL="$parallel" LLAMA_ARG_CTX_SIZE="$ctx" >/dev/null
    # A new pod for each PARALLEL value, also when the env did not change.
    k delete pod -l app=llama-server --grace-period=1 --wait=false >/dev/null 2>&1 || true
    sleep 3
    k rollout status deploy/llama-server --timeout=600s >/dev/null
    k wait --for=condition=Ready pod -l app=llama-server --timeout=300s >/dev/null
    pod=$(k get pods -l app=llama-server --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')
    ip=$(k get pod "$pod" -o jsonpath='{.status.podIP}')
    llama_pf "$pod"
    k6_job "$OUT/rep$rep-p$parallel.warmup" TARGET="http://$ip:8080" WORKLOAD=short RATE=0.5 \
      DURATION_S="$WARMUP_S" MAX_TOKENS="$MAX_TOKENS"
    for rate in $RATES; do
      id="rep$rep-p$parallel-rate$rate"
      stop_now $((total - cell)) && break 3
      cell=$((cell + 1))
      log "batching $id (cell $cell of $total)"
      wait_idle
      scrape "$LLAMA/metrics" "$OUT/$id.before.prom"
      k6_job "$OUT/$id" TARGET="http://$ip:8080" WORKLOAD=short STREAM=1 RATE="$rate" \
        DURATION_S="$DURATION_S" GRACEFUL_S="$GRACEFUL_S" MAX_TOKENS="$MAX_TOKENS" RUN_ID="$id"
      llama_pf "$pod" || true
      scrape "$LLAMA/metrics" "$OUT/$id.after.prom"
      "$PY" "$BENCH/summarize.py" --csv "$CSV" --summary "$OUT/$id.json" \
        --llama-before "$OUT/$id.before.prom" --llama-after "$OUT/$id.after.prom" \
        --set parallel="$parallel" --set ctx="$ctx" --set threads=1 \
        --set offered_req_per_s="$rate" --set rep="$rep"
    done
  done
done
# Back to the deployed values.
dry || k set env deploy/llama-server LLAMA_ARG_N_PARALLEL=4 LLAMA_ARG_CTX_SIZE=8192 >/dev/null
log "wrote $CSV"
