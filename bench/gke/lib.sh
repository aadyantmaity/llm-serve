# Shared helpers for the GKE benchmark runners (bench/gke/*.sh).
#
# Differences from bench/lib.sh (the local runners):
#   - k6 runs as a Job in the cluster (deploy/k6/job.yaml), not on this
#     machine. A port-forward would be the bottleneck of the benchmark.
#   - The k6 JSON summary (and the raw CSV, when asked) come from the pod log.
#   - The router load and metrics come from every router pod, through the
#     API server proxy (routers.py). GKE runs 2 routers, and a port-forward
#     to svc/router reaches only one of them.
#   - Single requests (cold start) and the llama-server metrics use short
#     port-forwards. These carry only a few small requests.
# The k6 script and the workloads are the files in bench/, without changes.
set -euo pipefail

GKE_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
BENCH=$(dirname "$GKE_DIR")
ROOT=$(dirname "$BENCH")
RESULTS=${RESULTS:-$ROOT/results/gke}
PY=${PY:-python3}
CTX=${KUBE_CONTEXT:-gke_llm-serving-517618_us-west1-a_llm-serve}
export KUBE_CONTEXT=$CTX # for routers.py
ROUTER_SVC=http://router.llm-serve.svc.cluster.local:8000
PF_ROUTER_PORT=${PF_ROUTER_PORT:-28000}
ROUTER=http://127.0.0.1:$PF_ROUTER_PORT

export PYTHONPATH="$BENCH${PYTHONPATH:+:$PYTHONPATH}"
mkdir -p "$RESULTS"

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }

# ---- stop file and dry run ---------------------------------------------------------
# bench/STOP (make bench-stop): each runner checks it at the start of each
# cell. The cell that runs completes and writes its row; the remaining cells
# are skipped. make bench-gke then skips the remaining suites, makes the
# plots and runs make down.
STOP_FILE=${STOP_FILE:-$BENCH/STOP}
# stop_now N: true (and one log line) if the STOP file exists. N = the cells
# that the runner skips.
stop_now() {
  [[ -f $STOP_FILE ]] || return 1
  log "STOP file found: skipping $1 remaining cells"
  return 0
}
# DRY_RUN=1: no cluster calls. Each runner only prints its cells (and sleeps
# DRY_CELL_S for each one). Use it to test the cell loops and the stop file.
dry() { [[ ${DRY_RUN:-0} == 1 ]]; }
k() { kubectl --context "$CTX" -n llm-serve "$@"; }
now_ms() { "$PY" -c 'import time; print(int(time.time()*1000))'; }

# ---- port-forward to the router ------------------------------------------------
# A port-forward stops when its pod stops (for example after a router
# rollout). ensure_pf starts a new one when the old one does not answer.
PF_PID=""
ensure_pf() {
  if curl -fs -m 2 "$ROUTER/healthz" >/dev/null 2>&1; then return 0; fi
  [[ -n $PF_PID ]] && kill "$PF_PID" 2>/dev/null || true
  k port-forward svc/router "$PF_ROUTER_PORT:8000" >/dev/null 2>&1 &
  PF_PID=$!
  for _ in $(seq 1 50); do
    curl -fs -m 1 "$ROUTER/healthz" >/dev/null 2>&1 && return 0
    sleep 0.2
  done
  log "port-forward to the router does not answer"; return 1
}
stop_pf() { [[ -n $PF_PID ]] && kill "$PF_PID" 2>/dev/null || true; PF_PID=""; }
trap stop_pf EXIT

# ---- load and metrics of all routers --------------------------------------------
# routers_load: one JSON object for all router pods ({} if one does not answer).
# The counts are summed; healthy_backends and total_backends are the minimum,
# so N means that every router sees N. Refer to routers.py.
routers_load() { "$PY" "$GKE_DIR/routers.py" load; }
load_field() { routers_load | "$PY" -c "import sys,json; print(json.load(sys.stdin)['$1'])"; }
# scrape_routers OUT: the /metrics text of all routers in one file (empty if one
# does not answer). promstats sums the series of the routers.
scrape_routers() { "$PY" "$GKE_DIR/routers.py" metrics >"$1" || : >"$1"; }

# wait_router_healthy N TIMEOUT_S
wait_router_healthy() {
  local n=$1 deadline=$(( $(date +%s) + ${2:-180} ))
  while (( $(date +%s) < deadline )); do
    [[ $(load_field healthy_backends 2>/dev/null) == "$n" && $(load_field total_backends 2>/dev/null) == "$n" ]] && return 0
    sleep 1
  done
  log "router: not $n healthy backends"; return 1
}

scrape() { curl -fs -m 5 "$1" >"$2" || : >"$2"; }

# ---- llama-server --------------------------------------------------------------
# fresh_llama N: delete all llama-server pods and wait for N new ready pods.
# New pods have an empty KV cache and an empty prompt cache. The nodes and
# the image stay, so this takes seconds, not minutes.
fresh_llama() {
  local n=$1
  k scale deploy/llama-server --replicas="$n" >/dev/null
  k delete pod -l app=llama-server --grace-period=1 --wait=false >/dev/null 2>&1 || true
  sleep 3
  k rollout status deploy/llama-server --timeout=600s >/dev/null
  until [[ $(k get pods -l app=llama-server --no-headers 2>/dev/null | grep -c .) == "$n" ]]; do sleep 2; done
  wait_router_healthy "$n" 300
}

# set_policy POLICY: change ROUTING_POLICY of the router and wait.
set_policy() {
  local cur
  cur=$(k get deploy router -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="ROUTING_POLICY")].value}')
  [[ $cur == "$1" ]] && return 0
  k set env deploy/router ROUTING_POLICY="$1" >/dev/null
  k rollout status deploy/router --timeout=180s >/dev/null
  stop_pf
}

# ---- k6 as a Job -----------------------------------------------------------------
ensure_script_cm() {
  k delete configmap k6-script --ignore-not-found >/dev/null
  k create configmap k6-script --from-file=llm.js="$BENCH/k6/llm.js" \
    --from-file=short.json="$BENCH/workloads/short.json" \
    --from-file=sessions.json="$BENCH/workloads/sessions.json" >/dev/null
}

# k6_job OUT_PREFIX KEY=VALUE...: run the k6 script once in the cluster.
# Writes OUT_PREFIX.log (the full pod log), OUT_PREFIX.json (the summary) and,
# with K6_OUT=csv=/dev/stdout, OUT_PREFIX.raw.csv.gz (the raw samples).
# TARGET defaults to the router Service.
k6_job() {
  local out=$1; shift
  local lits=(--from-literal=SUMMARY_OUT=stdout) has_target=0
  for kv in "$@"; do lits+=(--from-literal="$kv"); [[ $kv == TARGET=* ]] && has_target=1; done
  (( has_target )) || lits+=(--from-literal=TARGET="$ROUTER_SVC")
  k delete job k6 --ignore-not-found --wait=true >/dev/null
  k delete configmap k6-env --ignore-not-found >/dev/null
  k create configmap k6-env "${lits[@]}" >/dev/null
  k apply -f "$ROOT/deploy/k6/job.yaml" >/dev/null
  # Wait for the end (complete or failed) in short steps, with one progress
  # line each 30 s, so that a person or an agent that reads the log sees
  # that the run continues.
  local start; start=$(date +%s)
  local deadline=$(( start + 900 )) n=0
  while (( $(date +%s) < deadline )); do
    local s; s=$(k get job k6 -o jsonpath='{.status.succeeded}{"/"}{.status.failed}' 2>/dev/null || echo "/")
    [[ $s == 1/* || $s == */1 ]] && break
    n=$((n + 1)); (( n % 15 == 0 )) && log "  k6 job $(basename "$out"): running for $(( $(date +%s) - start )) s"
    sleep 2
  done
  k logs job/k6 >"$out.log" 2>&1 || true
  "$PY" "$GKE_DIR/split_log.py" "$out.log" "$out.json" "$out.raw.csv.gz"
}

# In a dry run, the cluster helpers do nothing.
if dry; then
  log "DRY_RUN=1: no cluster calls; each cell only prints its name"
  k() { :; }
  ensure_pf() { :; }
  stop_pf() { :; }
  ensure_script_cm() { :; }
  set_policy() { :; }
  fresh_llama() { :; }
  wait_router_healthy() { :; }
  scrape() { :; }
  scrape_routers() { :; }
  routers_load() { echo "{}"; }
  k6_job() { log "  dry k6 job: $(basename "$1")"; sleep "${DRY_CELL_S:-0}"; }
fi
