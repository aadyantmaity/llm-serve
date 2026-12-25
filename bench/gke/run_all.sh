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
#
# Stop early: `make bench-stop` (touch bench/STOP). The cell that runs
# completes and writes its row; all other cells and suites are skipped;
# the plots use the rows that exist; make down runs as always.
# A STOP file from an earlier run is deleted at the start (with a warning).
#
# DRY_RUN=1: no cloud and no cluster calls. The script prints the make,
# gcloud and kubectl commands and the cells of each suite (DRY_CELL_S
# seconds for each cell). Use it to test the flow and the stop file:
#   echo y | DRY_RUN=1 DRY_CELL_S=1 bench/gke/run_all.sh
#
# Run it in the background and read its log: each k6 Job prints a progress
# line each 30 s, and each cell prints one line when it starts.
set -euo pipefail
cd "$(dirname "$0")/../.."
export PATH="$PATH:/opt/homebrew/bin"
SUITES=${SUITES:-"autoscale coldstart policies failure batching"}
ZONE=${ZONE:-us-west1-a}
CLUSTER=${CLUSTER:-llm-serve}
RESULTS=${RESULTS:-results/gke}
EST_MIN=${EST_MIN:-75}
STOP_FILE=bench/STOP
has() { [[ " $SUITES " == *" $1 "* ]]; }
log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
dry() { [[ ${DRY_RUN:-0} == 1 ]]; }
# do_ CMD...: run a cloud or cluster command; in a dry run, only print it.
do_() { if dry; then log "DRY_RUN: $*"; else "$@"; fi; }
# want SUITE: the suite is selected and no STOP file exists.
want() {
  has "$1" || return 1
  if [[ -f $STOP_FILE ]]; then log "STOP file found: skipping the suite $1"; return 1; fi
}

if [[ -f $STOP_FILE ]]; then
  echo "WARNING: $STOP_FILE exists from an earlier run. It is deleted now, so that it does not stop this run."
  rm -f "$STOP_FILE"
fi

echo "make bench-gke: suites: $SUITES$(dry && echo ' (DRY_RUN: no cloud calls)')"
echo "It runs: make push (only missing images), make up, make deploy, the suites, plots, make down."
echo "Expected cluster time: about $EST_MIN min. At most about 0.27 USD/h for the nodes (3 e2-standard-2 llama nodes; more for c2d)"
echo "plus 0.10 USD/h cluster fee: about $(python3 -c "print(round(($EST_MIN/60)*0.37, 2))") USD in total."
echo "The prices are approximate. make down always runs at the end. To stop early: make bench-stop."
read -r -p "Continue? [y/N] " a
[[ $a == [yY] ]] || { echo "Stopped. Nothing was created."; exit 1; }

UP_T=""
finish() {
  local rc=$?
  set +e
  log "make down (exit code of the run: $rc)"
  do_ make down
  echo "--- left in the project (all lists must be empty):"
  do_ gcloud container clusters list --format='value(name)'
  do_ gcloud compute instances list --format='value(name)'
  do_ gcloud compute disks list --format='value(name)'
  if [[ -n $UP_T ]]; then
    local min; min=$(( ($(date +%s) - UP_T) / 60 ))
    echo "Cluster time: about $min min. Estimated cost: at most about $(python3 -c "print(round(($min/60)*0.37, 2))") USD (approximate)."
  fi
  [[ -f $STOP_FILE ]] && log "The run stopped early because of $STOP_FILE (it stays until the next run)."
  exit $rc
}
trap finish EXIT
trap 'exit 130' INT TERM

do_ make push
UP_T=$(date +%s)
if dry; then log "DRY_RUN: echo y | make up"; else echo y | make up; fi
do_ make deploy
K="kubectl --context gke_llm-serving-517618_${ZONE}_${CLUSTER} -n llm-serve"

if want autoscale; then
  log "suite autoscale: 0 replicas, 0 llama nodes"
  do_ $K scale deploy/llama-server --replicas=0
  do_ gcloud container clusters resize "$CLUSTER" --node-pool llama --num-nodes 0 --zone "$ZONE" --quiet
  dry || rm -f "$RESULTS/coldstart.csv"
  RATE=${AUTOSCALE_RATE:-1} DURATION_S=${AUTOSCALE_DURATION_S:-240} POST_S=${AUTOSCALE_POST_S:-120} \
    bench/gke/run_autoscale.sh
fi
if want coldstart; then
  log "suite coldstart: warm node"
  APPEND=1 KINDS=warm_node RUNS=1 bench/gke/run_coldstart.sh
fi
# The remaining suites need fixed replica counts: stop the scaler.
do_ $K scale deploy/scaler --replicas=0
if want policies; then
  log "suite policies"
  RATES=${POLICY_RATES:-"0.0333 0.05"} DURATION_S=${POLICY_DURATION_S:-60} REPS=${POLICY_REPS:-2} \
    COLD_CACHE=${COLD_CACHE:-0} bench/gke/run_policies.sh
fi
if want failure; then
  log "suite failure"
  RATE=0.25 REPS=${FAILURE_REPS:-1} bench/gke/run_failure.sh
fi
dry || bench/gke/meta.sh SUITES="$SUITES" || true
if want batching; then
  log "suite batching"
  PARALLELS="1 4 8" RATES=${BATCH_RATES:-"0.1 0.4"} REPS=1 DURATION_S=60 GRACEFUL_S=30 bench/gke/run_batching.sh
fi

log "plots (from the rows that exist)"
PLOT_PY=bench/.venv/bin/python; [[ -x $PLOT_PY ]] || PLOT_PY=python3
do_ $PLOT_PY bench/plot.py --results "$RESULTS" || true
do_ $PLOT_PY bench/gke/plot.py --results "$RESULTS" || true
log "done; make down follows"
