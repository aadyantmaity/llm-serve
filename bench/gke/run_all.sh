#!/usr/bin/env bash
# One unattended GKE benchmark run: make push, make up, make deploy, the
# selected suites, plots, and ALWAYS make down at the end (also after a
# failure or Ctrl-C). Run it through `make bench-gke`.
#
#   SUITES="autoscale coldstart policies failure batching" make bench-gke
#
# The suites always run in this order, whatever the order in SUITES:
#   autoscale  from 0 replicas and 0 llama nodes, ramp load, scaler on.
#              Its first pod also gives the from-zero cold start
#              (coldstart.csv, kind autoscale_first).
#   coldstart  1 warm-node run (node and image present, 0 pods).
#   policies   3 policies x 2 rates x 2 reps, 60 s, no pod restarts (COLD_CACHE=0)
#   failure    1 forced pod kill under steady load, 3 replicas
#   batching   --parallel 1, 4, 8 at 0.1 and 0.4 req/s, 1 rep, k6 to the pod
# These are the defaults of the "Middle" plan: approximately 40 min of
# benchmarks and approximately 75 min of cluster time. Each suite reads
# its own variables (see its script) from the environment.
set -euo pipefail
cd "$(dirname "$0")/../.."
export PATH="$PATH:/opt/homebrew/bin"
SUITES=${SUITES:-"autoscale coldstart policies failure batching"}
ZONE=${ZONE:-us-west1-a}
CLUSTER=${CLUSTER:-llm-serve}
RESULTS=${RESULTS:-results/gke}
EST_MIN=${EST_MIN:-75}
has() { [[ " $SUITES " == *" $1 "* ]]; }
log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }

echo "make bench-gke: suites: $SUITES"
echo "It runs: make push (only missing images), make up, make deploy, the suites, plots, make down."
echo "Expected cluster time: about $EST_MIN min. At most about 0.27 USD/h for the nodes (3 e2-standard-2 llama nodes; more for c2d)"
echo "plus 0.10 USD/h cluster fee: about $(python3 -c "print(round(($EST_MIN/60)*0.37, 2))") USD in total."
echo "The prices are approximate. make down always runs at the end."
read -r -p "Continue? [y/N] " a
[[ $a == [yY] ]] || { echo "Stopped. Nothing was created."; exit 1; }

UP_T=""
finish() {
  local rc=$?
  set +e
  log "make down (exit code of the run: $rc)"
  make down
  echo "--- left in the project (all lists must be empty):"
  gcloud container clusters list --format='value(name)'
  gcloud compute instances list --format='value(name)'
  gcloud compute disks list --format='value(name)'
  if [[ -n $UP_T ]]; then
    local min; min=$(( ($(date +%s) - UP_T) / 60 ))
    echo "Cluster time: about $min min. Estimated cost: at most about $(python3 -c "print(round(($min/60)*0.37, 2))") USD (approximate)."
  fi
  exit $rc
}
trap finish EXIT
trap 'exit 130' INT TERM

make push
UP_T=$(date +%s)
echo y | make up
make deploy
K="kubectl --context gke_llm-serving-517618_${ZONE}_${CLUSTER} -n llm-serve"

if has autoscale; then
  log "autoscale: 0 replicas, 0 llama nodes"
  $K scale deploy/llama-server --replicas=0
  gcloud container clusters resize "$CLUSTER" --node-pool llama --num-nodes 0 --zone "$ZONE" --quiet
  rm -f "$RESULTS/coldstart.csv"
  RATE=${AUTOSCALE_RATE:-1} DURATION_S=${AUTOSCALE_DURATION_S:-240} POST_S=${AUTOSCALE_POST_S:-120} \
    bench/gke/run_autoscale.sh
fi
if has coldstart; then
  log "coldstart: warm node"
  APPEND=1 KINDS=warm_node RUNS=1 bench/gke/run_coldstart.sh
fi
# The remaining suites need fixed replica counts: stop the scaler.
$K scale deploy/scaler --replicas=0
if has policies; then
  log "policies"
  RATES=${POLICY_RATES:-"0.0333 0.05"} DURATION_S=${POLICY_DURATION_S:-60} REPS=${POLICY_REPS:-2} \
    COLD_CACHE=${COLD_CACHE:-0} bench/gke/run_policies.sh
fi
if has failure; then
  log "failure"
  RATE=0.25 REPS=1 bench/gke/run_failure.sh
fi
bench/gke/meta.sh SUITES="$SUITES" || true
if has batching; then
  log "batching"
  PARALLELS="1 4 8" RATES=${BATCH_RATES:-"0.1 0.4"} REPS=1 DURATION_S=60 GRACEFUL_S=30 bench/gke/run_batching.sh
fi

log "plots"
PLOT_PY=bench/.venv/bin/python; [[ -x $PLOT_PY ]] || PLOT_PY=python3
$PLOT_PY bench/plot.py --results "$RESULTS" || true
$PLOT_PY bench/gke/plot.py --results "$RESULTS" || true
log "done; make down follows"
