#!/usr/bin/env bash
# Download the model served by llama-server and verify its checksum.
#
#   scripts/download-model.sh [output-path]      (default: models/model.gguf)
#
# Model: Qwen2.5-0.5B-Instruct, GGUF, Q4_K_M quantization (~470 MiB), from the
# official Qwen repo on Hugging Face. The URL is pinned to a repo *commit*, not
# "main", so the bytes can never change underneath us; the sha256 below is the
# Git LFS object id Hugging Face publishes for that file.
#
# Idempotent: if the file already exists with the right hash, it does nothing.
# Downloads go to a .part file and are only renamed into place after the hash
# checks out, so an interrupted run never leaves a half-written model.gguf.
#
# Used both locally and inside docker/llama-server/Dockerfile.
set -euo pipefail

REPO="Qwen/Qwen2.5-0.5B-Instruct-GGUF"
REVISION="9217f5db79a29953eb74d5343926648285ec7e67"
FILE="qwen2.5-0.5b-instruct-q4_k_m.gguf"
SHA256="74a4da8c9fdbcd15bd1f6d01d621410d31c6fc00986f5eb687824e7b93d7a9db"
URL="https://huggingface.co/${REPO}/resolve/${REVISION}/${FILE}"

# Default output path is relative to the repo root, wherever the script is run from.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OUT="${1:-${SCRIPT_DIR}/../models/model.gguf}"

# macOS has `shasum`, most Linux images have `sha256sum`.
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

mkdir -p "$(dirname "$OUT")"

if [[ -f "$OUT" ]]; then
  if [[ "$(sha256_of "$OUT")" == "$SHA256" ]]; then
    echo "model already present and verified: $OUT"
    exit 0
  fi
  echo "existing $OUT has the wrong checksum; re-downloading" >&2
fi

echo "downloading $URL"
# -C - resumes a previous partial download of the .part file. Show a progress
# bar only on a terminal; in `docker build` logs it would be thousands of lines.
progress=(-sS)
[[ -t 2 ]] && progress=(--progress-bar)
curl -fL "${progress[@]}" --retry 5 --retry-delay 2 -C - -o "${OUT}.part" "$URL"

actual="$(sha256_of "${OUT}.part")"
if [[ "$actual" != "$SHA256" ]]; then
  echo "checksum mismatch: expected $SHA256, got $actual" >&2
  rm -f "${OUT}.part"
  exit 1
fi

mv "${OUT}.part" "$OUT"
echo "model downloaded and verified: $OUT"
