# Shared helpers for the bench/run_*.sh scripts. Source it; do not run it.
#
# The scripts start every process themselves (llama-server, router, fakebackend),
# on ports 18000-18199 so that they do not collide with a docker compose stack or
# a port-forward on 8000/8080. A trap stops all started processes on exit.

set -euo pipefail
export PATH="$PATH:/opt/homebrew/bin"

BENCH="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$BENCH/.." && pwd)"
RESULTS="$ROOT/results"
LLAMA_BIN="${LLAMA_BIN:-$ROOT/third_party/llama.cpp/build/bin/llama-server}"
MODEL="${MODEL:-$ROOT/models/model.gguf}"
ROUTER_BIN="$BENCH/bin/router"
FAKE_BIN="$BENCH/bin/fakebackend"
K6_SCRIPT="$BENCH/k6/llm.js"
PY="${PY:-python3}"

PIDS=()
LAST_PID=

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }

cleanup() {
  for p in "${PIDS[@]:-}"; do [[ -n "$p" ]] && kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
}
trap cleanup EXIT INT TERM

# require_ac_power: refuse to run on battery. macOS on battery can enable Low Power
# Mode (pmset "lowpowermode 1" for Battery Power), which roughly halved llama.cpp
# speed in our runs. Set ALLOW_BATTERY=1 to run anyway (e.g. FAKE=1 smoke tests).
require_ac_power() {
  [[ "${ALLOW_BATTERY:-0}" == 1 || "${FAKE:-0}" == 1 ]] && return 0
  if ! pmset -g batt 2>/dev/null | head -1 | grep -q "AC Power"; then
    log "on battery power: results would not be comparable; connect AC or set ALLOW_BATTERY=1"; exit 1
  fi
  if pmset -g 2>/dev/null | grep -Eq "lowpowermode[[:space:]]+1"; then
    log "Low Power Mode is on; turn it off"; exit 1
  fi
}
require_ac_power

# build_bins: build the router and fakebackend from router/ into bench/bin (gitignored).
build_bins() {
  mkdir -p "$BENCH/bin"
  (cd "$ROOT/router" && go build -o "$ROUTER_BIN" ./cmd/router && go build -o "$FAKE_BIN" ./cmd/fakebackend)
}

# wait_ok URL TIMEOUT_S: wait until URL answers 200.
wait_ok() {
  local url=$1 timeout=${2:-60} i=0
  until curl -fs -o /dev/null --max-time 1 "$url"; do
    i=$((i + 1))
    if (( i > timeout * 5 )); then log "timeout waiting for $url"; return 1; fi
    sleep 0.2
  done
}

# require_free_port PORT: stop if something already listens there (e.g. a leftover
# process from an earlier run). Otherwise k6 would measure the wrong server.
require_free_port() {
  if curl -s -o /dev/null --max-time 1 "http://127.0.0.1:$1/"; then
    log "port $1 is already in use; stop the old process first"; exit 1
  fi
}

# kill_pid PID: stop one process and forget it.
kill_pid() {
  kill "$1" 2>/dev/null || true
  wait "$1" 2>/dev/null || true
  local keep=() p
  for p in "${PIDS[@]:-}"; do [[ "$p" != "$1" && -n "$p" ]] && keep+=("$p"); done
  PIDS=("${keep[@]:-}")
}

stop_all() { cleanup; PIDS=(); }

# start_llama PORT THREADS PARALLEL CTX LOGFILE -> sets LAST_PID
#   -ngl 0          no GPU offload: CPU only, like the deployed image
#   --threads(-batch) fixed, so the CPU budget is known
#   --no-kv-unified each slot gets exactly CTX/PARALLEL tokens of KV cache
#   --cache-ram 512 the same host-RAM prompt cache limit as the Docker image
start_llama() {
  local port=$1 threads=$2 parallel=$3 ctx=$4 logf=$5
  require_free_port "$port"
  "$LLAMA_BIN" -m "$MODEL" --host 127.0.0.1 --port "$port" \
    -ngl 0 --threads "$threads" --threads-batch "$threads" \
    --parallel "$parallel" --ctx-size "$ctx" --cont-batching --no-kv-unified \
    --cache-ram "${LLAMA_CACHE_RAM:-512}" --metrics --no-webui \
    >"$logf" 2>&1 &
  LAST_PID=$!
  PIDS+=($LAST_PID)
}

# start_router PORT POLICY BACKENDS MAX_INFLIGHT MAX_QUEUE LOGFILE [extra flags] -> sets LAST_PID
start_router() {
  local port=$1 policy=$2 backends=$3 inflight=$4 queue=$5 logf=$6
  require_free_port "$port"
  shift 6
  "$ROUTER_BIN" -listen "127.0.0.1:$port" -backends "$backends" -policy "$policy" \
    -max-inflight "$inflight" -max-queue "$queue" "$@" >"$logf" 2>&1 &
  LAST_PID=$!
  PIDS+=($LAST_PID)
}

# start_fake PORT NAME LOGFILE [extra flags] -> sets LAST_PID
start_fake() {
  local port=$1 name=$2 logf=$3
  require_free_port "$port"
  shift 3
  "$FAKE_BIN" -addr "127.0.0.1:$port" -name "$name" "$@" >"$logf" 2>&1 &
  LAST_PID=$!
  PIDS+=($LAST_PID)
}

# k6_run SUMMARY_JSON LOGFILE [-e K=V ...]: run the k6 script once.
k6_run() {
  local summary=$1 logf=$2
  shift 2
  k6 run --quiet --no-color -e SUMMARY_OUT="$summary" "$@" "$K6_SCRIPT" >"$logf" 2>&1 || {
    log "k6 failed, see $logf"; tail -5 "$logf" >&2; return 1; }
  tail -1 "$logf" >&2
}

# scrape URL FILE: save one Prometheus scrape.
scrape() { curl -fs --max-time 5 "$1" >"$2" || : >"$2"; }

# write_meta FILE SUITE KEY=VALUE...: machine info and run config as JSON.
write_meta() {
  local file=$1 suite=$2
  shift 2
  "$PY" "$BENCH/meta.py" "$file" "$suite" "$@"
}

# wait_router_healthy PORT N TIMEOUT_S: wait until the router sees N healthy backends.
wait_router_healthy() {
  local port=$1 n=$2 timeout=${3:-60} i=0
  until curl -fs --max-time 1 "http://127.0.0.1:$port/internal/load" | grep -q "\"healthy_backends\":$n[,}]"; do
    i=$((i + 1))
    if (( i > timeout * 5 )); then log "router on $port: not $n healthy backends"; return 1; fi
    sleep 0.2
  done
}

# start_backend PORT THREADS PARALLEL CTX LOGFILE: a llama-server, or with FAKE=1
# a fakebackend with the same slot count (for smoke tests without the model).
start_backend() {
  if [[ "${FAKE:-0}" == 1 ]]; then
    start_fake "$1" "fake$1" "$5" -ttft "${FAKE_TTFT:-50ms}" -tokens-per-sec "${FAKE_TPS:-100}" -parallel "$3"
  else
    start_llama "$@"
  fi
}

# wait_backend_idle PORT TIMEOUT_S: wait until a llama-server has no running or
# queued request (after an overloaded run, cancelled work can still drain).
wait_backend_idle() {
  [[ "${FAKE:-0}" == 1 ]] && return 0
  local port=$1 timeout=${2:-120} i=0 m
  while (( i < timeout )); do
    m=$(curl -fs --max-time 2 "http://127.0.0.1:$port/metrics" || true)
    if grep -q '^llamacpp:requests_processing 0' <<<"$m" && grep -q '^llamacpp:requests_deferred 0' <<<"$m"; then
      return 0
    fi
    sleep 1; i=$((i + 1))
  done
  log "llama-server $port still busy after ${timeout}s"
}

# cpu_idle: system-wide idle CPU percent over a 2 s sample (macOS top).
cpu_idle() { top -l 2 -s 2 -n 0 2>/dev/null | awk '/CPU usage/ {v=$7} END {sub("%","",v); print int(v)}'; }

# wait_quiet [MIN_IDLE] [MAX_WAIT_S]: before a measurement, wait until the machine
# is mostly idle. On AC power macOS runs background jobs (Spotlight, XProtect,
# ANE model compiles) that can take 1-2 cores for minutes and slow llama.cpp.
# Call it while our own servers are idle. Logs the idle value to $OUT/quiet.log.
wait_quiet() {
  local min=${1:-${MIN_IDLE:-90}} max=${2:-600} waited=0 idle
  while :; do
    idle=$(cpu_idle)
    if (( idle >= min )); then break; fi
    if (( waited >= max )); then log "machine still busy (idle ${idle}%); measuring anyway"; break; fi
    (( waited == 0 )) && log "machine busy (idle ${idle}%), waiting"
    sleep 10; waited=$((waited + 14))
  done
  echo "$(date +%T) idle=${idle}% waited=${waited}s ${QUIET_TAG:-}" >>"${OUT:-/tmp}/quiet.log"
}
