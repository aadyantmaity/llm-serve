#!/usr/bin/env bash
# End-to-end check of the scaler against a real API server in kind.
#
# What it does:
#   1. Creates a kind cluster, the llm-serve namespace, the scaler RBAC from
#      deploy/base/scaler-rbac.yaml and a dummy llama-server Deployment (pause
#      image, 0 replicas).
#   2. Builds a kubeconfig that authenticates AS the scaler ServiceAccount, so
#      the run also proves the Role grants enough (and the test below proves
#      it grants no more).
#   3. Runs cmd/fakeload (a settable /internal/load) and the scaler on this
#      machine, with short windows so the run takes a few minutes.
#   4. Drives demand through: idle -> cold start -> overload -> router outage
#      -> low load -> idle, and checks the replica count after each phase.
#   5. Deletes the cluster (also on failure).
#
# Usage, from the repo root:  scaler/e2e/kind.sh
set -euo pipefail

# Override to run next to another kind cluster with this name.
CLUSTER=${CLUSTER:-llm-serve-test}
NS=llm-serve
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
# Override if another program uses these ports: LOAD_PORT=28500 scaler/e2e/kind.sh
LOAD_PORT=${LOAD_PORT:-18000}
METRICS_PORT=${METRICS_PORT:-19090}
DEMAND_FILE=$WORK/demand
PIDS=()

# A busy port is a silent failure: fakeload cannot listen, and the scaler
# polls the other program. Check before the slow cluster creation.
for port in "$LOAD_PORT" "$METRICS_PORT"; do
  if curl -s -m 1 -o /dev/null "127.0.0.1:$port"; then
    echo "port $port is in use; set LOAD_PORT / METRICS_PORT to free ports" >&2
    exit 1
  fi
done

cleanup() {
  for p in "${PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done
  kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
  rm -f "$WORK/scaler.kubeconfig" "$WORK/ca.crt"
  echo "kind cluster $CLUSTER deleted; scaler log kept at $WORK/scaler.log"
}
trap cleanup EXIT

START=$(date +%s)
log() { printf '[t=%4ss] %s\n' "$(( $(date +%s) - START ))" "$*"; }

kctl() { kubectl --context "kind-$CLUSTER" "$@"; }

# --- cluster -----------------------------------------------------------------
log "creating kind cluster $CLUSTER"
kind create cluster --name "$CLUSTER" --wait 120s >/dev/null
kctl create namespace "$NS" >/dev/null
kctl apply -f "$ROOT/deploy/base/scaler-rbac.yaml" >/dev/null
kctl apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: llama-server, namespace: $NS}
spec:
  replicas: 0
  selector: {matchLabels: {app: llama-server}}
  template:
    metadata: {labels: {app: llama-server}}
    spec:
      terminationGracePeriodSeconds: 0
      containers: [{name: pause, image: registry.k8s.io/pause:3.10}]
EOF

# Least-privilege check: the ServiceAccount can do exactly what we granted.
SA=system:serviceaccount:$NS:scaler
check_can() {
  local want=$1; shift
  local got; got=$(kctl auth can-i --as "$SA" "$@" 2>/dev/null || true)
  [[ $got == "$want" ]] || { log "RBAC FAIL: can-i $* = $got, want $want"; exit 1; }
}
check_can yes update deployments.apps/llama-server --subresource=scale -n "$NS"
check_can yes get deployments.apps/llama-server --subresource=scale -n "$NS"
check_can no update deployments.apps/llama-server -n "$NS"
check_can no update deployments.apps/router --subresource=scale -n "$NS"
check_can no list pods -n "$NS"
check_can no get secrets -n "$NS"
check_can no update deployments.apps/llama-server --subresource=scale -n default
# Multi-router mode (ROUTER_SERVICE): list the router EndpointSlices, nothing more.
check_can yes list endpointslices.discovery.k8s.io -n "$NS"
check_can no watch endpointslices.discovery.k8s.io -n "$NS"
check_can no update endpointslices.discovery.k8s.io -n "$NS"
check_can no list endpointslices.discovery.k8s.io -n default
log "RBAC: scaler SA can get/update llama-server scale, list endpointslices, and nothing else checked"

# Kubeconfig for the scaler ServiceAccount (short-lived token).
SERVER=$(kctl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
kctl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' \
  | base64 -d > "$WORK/ca.crt"
TOKEN=$(kctl -n "$NS" create token scaler --duration 1h)
KCFG=$WORK/scaler.kubeconfig
kubectl config --kubeconfig "$KCFG" set-cluster kind --server "$SERVER" \
  --certificate-authority "$WORK/ca.crt" --embed-certs >/dev/null
kubectl config --kubeconfig "$KCFG" set-credentials scaler --token "$TOKEN" >/dev/null
kubectl config --kubeconfig "$KCFG" set-context scaler --cluster kind --user scaler --namespace "$NS" >/dev/null
kubectl config --kubeconfig "$KCFG" use-context scaler >/dev/null

# --- fake router + scaler ----------------------------------------------------
(cd "$ROOT/scaler" && go build -o "$WORK/fakeload" ./cmd/fakeload && go build -o "$WORK/scaler" ./cmd/scaler)

start_fakeload() {
  "$WORK/fakeload" -addr "127.0.0.1:$LOAD_PORT" >"$WORK/fakeload.log" 2>&1 &
  FAKELOAD_PID=$!
  PIDS+=("$FAKELOAD_PID")
  disown "$FAKELOAD_PID" # no "Terminated" noise when we kill it
}
start_fakeload

# Plays the router's part: turns "demand" into the /internal/load fields,
# using the Deployment's ready replicas as healthy backends. With 0 ready,
# all demand is waiting_for_backend, as in the real router during a cold start.
(
  while true; do
    demand=$(cat "$DEMAND_FILE" 2>/dev/null || echo 0)
    ready=$(kctl -n "$NS" get deploy llama-server -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)
    ready=${ready:-0}
    if (( ready == 0 )); then
      body="{\"waiting_for_backend\":$demand}"
    else
      slots=$(( ready * 4 )); inflight=$(( demand < slots ? demand : slots ))
      body="{\"inflight\":$inflight,\"queued\":$(( demand - inflight )),\"healthy_backends\":$ready,\"total_backends\":$ready}"
    fi
    curl -s -m 1 -X POST "127.0.0.1:$LOAD_PORT/set" -d "$body" >/dev/null 2>&1 || true
    sleep 1
  done
) &
PIDS+=($!); disown $!

echo 0 > "$DEMAND_FILE"
KUBECONFIG="$KCFG" \
ROUTER_LOAD_URL="http://127.0.0.1:$LOAD_PORT/internal/load" \
METRICS_ADDR="127.0.0.1:$METRICS_PORT" \
POLL_INTERVAL=1s POLL_TIMEOUT=500ms \
SCALE_UP_WINDOW=5s SCALE_DOWN_COOLDOWN=15s IDLE_TO_ZERO=30s STARTUP_GRACE=60s \
MAX_REPLICAS=4 MAX_SCALE_UP_STEP=2 TARGET_PER_REPLICA=4 \
  "$WORK/scaler" >"$WORK/scaler.log" 2>&1 &
PIDS+=($!); disown $!

replicas() { kctl -n "$NS" get deploy llama-server -o jsonpath='{.spec.replicas}'; }
ready() { local r; r=$(kctl -n "$NS" get deploy llama-server -o jsonpath='{.status.readyReplicas}'); echo "${r:-0}"; }

# wait_for N TIMEOUT: wait until spec.replicas == N, logging every change.
wait_for() {
  local want=$1 timeout=$2 deadline=$(( $(date +%s) + $2 )) last=""
  while (( $(date +%s) < deadline )); do
    local r; r=$(replicas)
    [[ $r != "$last" ]] && { log "  spec.replicas=$r ready=$(ready)"; last=$r; }
    [[ $r == "$want" ]] && return 0
    sleep 1
  done
  log "FAIL: replicas=$(replicas), want $want within ${timeout}s"; tail -20 "$WORK/scaler.log"; exit 1
}

# hold_at N SECONDS: replicas must stay N for the whole time.
hold_at() {
  local want=$1 end=$(( $(date +%s) + $2 ))
  while (( $(date +%s) < end )); do
    local r; r=$(replicas)
    [[ $r == "$want" ]] || { log "FAIL: replicas changed to $r, want to hold $want"; tail -20 "$WORK/scaler.log"; exit 1; }
    sleep 1
  done
}

set_demand() { echo "$1" > "$DEMAND_FILE"; log "demand := $1"; }

# --- scenario ----------------------------------------------------------------
log "phase 1: idle at zero (10s)"
hold_at 0 10

log "phase 2: cold start: 3 requests waiting, expect 0 -> 1 immediately"
t=$(date +%s); set_demand 3
wait_for 1 10
log "  0 -> 1 took $(( $(date +%s) - t ))s"

log "phase 3: overload: 20 requests, expect scale up in steps of 2 to max 4"
set_demand 20
wait_for 4 90

log "phase 4: router outage for 25s with zero demand (> 15s cooldown): must not scale down"
set_demand 0
kill "$FAKELOAD_PID"
hold_at 4 25
start_fakeload
log "  router back"

log "phase 5: low load: 2 requests, expect one step down per 15s cooldown to 1"
set_demand 2
wait_for 3 40
wait_for 2 30
wait_for 1 30
hold_at 1 10

log "phase 6: idle: expect scale to zero after 30s of zero demand"
t=$(date +%s); set_demand 0
wait_for 0 60
log "  1 -> 0 took $(( $(date +%s) - t ))s"

log "scaler decisions (INFO, from the JSON log):"
grep '"msg":"decision"' "$WORK/scaler.log" | grep '"level":"INFO"' \
  | sed -E 's/.*"time":"[^T]*T([0-9:]+)[^"]*".*"current":([0-9]+),"desired":([0-9]+),"reason":"([a-z_]+)".*/  \1  \2 -> \3  \4/'
log "metrics:"
curl -s "127.0.0.1:$METRICS_PORT/metrics" | grep -E '^scaler_(decisions|scale_events|poll_errors|kube_api_errors)' | sed 's/^/  /'
log "PASS"
