#!/usr/bin/env bash
# Run llama-server locally (native build from third_party/llama.cpp) on :8080.
#
#   scripts/run-llama-local.sh [extra llama-server args...]
#
# Every setting is a LLAMA_ARG_* environment variable. llama-server reads these
# natively (each flag in `llama-server --help` lists its env name), and the
# Docker image uses the same variables, so a benchmark sweep can do e.g.
#
#   LLAMA_ARG_N_PARALLEL=8 LLAMA_ARG_CTX_SIZE=16384 scripts/run-llama-local.sh
#
# and the same knobs work unchanged on `docker run -e ...` or in a k8s manifest.
#
# Defaults (see docs/design/model-server.md for the reasoning):
#   N_PARALLEL=4      4 slots = up to 4 requests decoded together in one batch
#   CTX_SIZE=8192     total KV cache tokens, split evenly: 8192/4 = 2048 per slot
#   CONT_BATCHING=1   new requests join the running batch between decode steps
#   KV_UNIFIED=0      fixed per-slot KV partitions, so ctx/parallel holds exactly
#   N_GPU_LAYERS      unset = llama.cpp default (Metal offload on a Mac).
#                     Set to 0 to mimic the CPU-only deployment target.
#   THREADS           unset = llama.cpp picks (physical performance cores).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="${LLAMA_SERVER_BIN:-$ROOT/third_party/llama.cpp/build/bin/llama-server}"

export LLAMA_ARG_MODEL="${LLAMA_ARG_MODEL:-$ROOT/models/model.gguf}"
export LLAMA_ARG_HOST="${LLAMA_ARG_HOST:-127.0.0.1}"
export LLAMA_ARG_PORT="${LLAMA_ARG_PORT:-8080}"
export LLAMA_ARG_N_PARALLEL="${LLAMA_ARG_N_PARALLEL:-4}"
export LLAMA_ARG_CTX_SIZE="${LLAMA_ARG_CTX_SIZE:-8192}"
export LLAMA_ARG_CONT_BATCHING="${LLAMA_ARG_CONT_BATCHING:-1}"
export LLAMA_ARG_KV_UNIFIED="${LLAMA_ARG_KV_UNIFIED:-0}"
export LLAMA_ARG_ENDPOINT_METRICS="${LLAMA_ARG_ENDPOINT_METRICS:-1}"   # /metrics (Prometheus)

if [[ ! -x "$BIN" ]]; then
  echo "llama-server not found at $BIN; build it first (see docs/design/model-server.md)" >&2
  exit 1
fi
if [[ ! -f "$LLAMA_ARG_MODEL" ]]; then
  echo "model not found at $LLAMA_ARG_MODEL; run scripts/download-model.sh" >&2
  exit 1
fi

echo "llama-server on ${LLAMA_ARG_HOST}:${LLAMA_ARG_PORT}  parallel=${LLAMA_ARG_N_PARALLEL} ctx=${LLAMA_ARG_CTX_SIZE} threads=${LLAMA_ARG_THREADS:-auto} ngl=${LLAMA_ARG_N_GPU_LAYERS:-default}"
exec "$BIN" "$@"
