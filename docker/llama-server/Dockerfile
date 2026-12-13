# llama-server, built from pinned llama.cpp source, with
# Qwen2.5-0.5B-Instruct (Q4_K_M) baked in. CPU only.
#
# Build (from the repo root, which is the build context):
#   docker build -f docker/llama-server/Dockerfile -t llama-server:dev .
#   docker buildx build --platform linux/amd64 -f docker/llama-server/Dockerfile .
#
# Run:
#   docker run --rm -p 8080:8080 llama-server:dev
#   docker run --rm -p 8080:8080 -e LLAMA_ARG_N_PARALLEL=8 -e LLAMA_ARG_CTX_SIZE=16384 llama-server:dev
#   docker run --rm -p 8080:8080 llama-server:dev --threads 2      # extra args are appended
#
# Why build from source rather than FROM the official
# ghcr.io/ggml-org/llama.cpp:server-<tag> image: see
# docs/design/model-server.md. In short: we pin the exact source commit,
# control the CPU build flags, get a much smaller Debian-slim runtime (no
# Python/ffmpeg), and can apply our own patches to llama.cpp later.

# The llama.cpp release tag and the commit it must resolve to. Same pin as
# the local build in third_party/llama.cpp. Checking the commit protects
# against a moved tag.
ARG LLAMA_CPP_TAG=b13235
ARG LLAMA_CPP_COMMIT=6790357d4f99d81e3ead72b4e7f64e33467d6066
# trixie (Debian 13, GCC 14): bookworm's GCC 12 cannot compile the armv9.2/SME
# CPU variants that GGML_CPU_ALL_VARIANTS includes on arm64.
ARG DEBIAN_IMAGE=debian:trixie-slim

# ---- Stage 1: fetch and verify the model -----------------------------------
# --platform=$BUILDPLATFORM: the GGUF file is identical for every CPU arch, so
# this stage always runs natively on the build machine. That means one
# download, shared by all target arches, and no QEMU emulation.
FROM --platform=$BUILDPLATFORM alpine:3.20 AS model
RUN apk add --no-cache bash curl
COPY scripts/download-model.sh /download-model.sh
RUN /download-model.sh /models/model.gguf

# ---- Stage 2: compile llama-server -------------------------------------------
FROM ${DEBIAN_IMAGE} AS build
ARG LLAMA_CPP_TAG
ARG LLAMA_CPP_COMMIT
RUN apt-get update \
 && apt-get install -y --no-install-recommends build-essential cmake git ca-certificates \
 && rm -rf /var/lib/apt/lists/*

# CPU flags, the important part:
#   GGML_NATIVE=OFF         do not tune for the build machine's CPU
#                           (-march=native), which can crash with SIGILL on
#                           another node's CPU.
#   GGML_BACKEND_DL=ON +
#   GGML_CPU_ALL_VARIANTS=ON
#                           compile the CPU backend once per CPU feature level
#                           (x86: SSE4.2, AVX2, AVX-512, ...; arm64: armv8.0,
#                           armv8.2 dotprod, ...) as separate .so files. At
#                           startup ggml loads the best one this CPU supports,
#                           so the same image uses AVX2 on an e2-standard-4
#                           and still runs on older CPUs.
#   LLAMA_OPENSSL=OFF       HTTPS is only for downloading models by URL.
#   LLAMA_USE_PREBUILT_UI=OFF  no web chat UI; we only serve the API.
# With BACKEND_DL, the ggml target depends on every backend module, so
# `--target llama-server` also builds all the CPU variant .so files.
#
# Clone, compile and delete in ONE layer: only /out (~30 MB) stays in the
# build cache, not the ~400 MB source + object tree. -j 4 caps compiler memory
# and CPU so the build does not starve the rest of the machine.
RUN git clone --depth 1 --branch "${LLAMA_CPP_TAG}" https://github.com/ggml-org/llama.cpp /src \
 && cd /src \
 && test "$(git rev-parse HEAD)" = "${LLAMA_CPP_COMMIT}" \
 && cmake -S . -B build \
      -DCMAKE_BUILD_TYPE=Release \
      -DBUILD_SHARED_LIBS=ON \
      -DGGML_NATIVE=OFF \
      -DGGML_BACKEND_DL=ON \
      -DGGML_CPU_ALL_VARIANTS=ON \
      -DLLAMA_OPENSSL=OFF \
      -DLLAMA_USE_PREBUILT_UI=OFF \
      -DLLAMA_BUILD_TESTS=OFF \
      -DLLAMA_BUILD_EXAMPLES=OFF \
 && cmake --build build --config Release -j 4 --target llama-server \
 && mkdir -p /out \
 && cp build/bin/llama-server /out/ \
 && cp -P build/bin/*.so* /out/ \
 && cd / && rm -rf /src

# ---- Stage 3: runtime ---------------------------------------------------------
FROM ${DEBIAN_IMAGE}

# libgomp1: llama.cpp uses OpenMP for its CPU thread pool.
# curl: only for the Docker HEALTHCHECK below.
RUN apt-get update \
 && apt-get install -y --no-install-recommends libgomp1 curl \
 && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/ /app/
COPY --from=model /models/model.gguf /models/model.gguf

# The binary and the ggml backend .so files live together in /app. ggml looks
# for the CPU variant libraries next to the executable.
ENV LD_LIBRARY_PATH=/app

# llama-server reads every flag from a LLAMA_ARG_* env var, so these are
# defaults that `docker run -e`, a k8s manifest or the batching benchmark can
# override without rebuilding. See docs/design/model-server.md for each value.
ENV LLAMA_ARG_MODEL=/models/model.gguf \
    LLAMA_ARG_HOST=0.0.0.0 \
    LLAMA_ARG_PORT=8080 \
    LLAMA_ARG_N_PARALLEL=4 \
    LLAMA_ARG_CTX_SIZE=8192 \
    LLAMA_ARG_CONT_BATCHING=1 \
    LLAMA_ARG_KV_UNIFIED=0 \
    LLAMA_ARG_THREADS=3 \
    LLAMA_ARG_CACHE_RAM=512 \
    LLAMA_ARG_ENDPOINT_METRICS=1

EXPOSE 8080

# No root needed: the server only reads the model and listens on a high port.
USER 65534:65534

# Docker-level health check for `docker run` and compose. Kubernetes ignores it
# and uses its own probes against the same /health endpoint.
HEALTHCHECK --interval=5s --timeout=3s --start-period=30s --retries=3 \
    CMD curl -fsS http://localhost:8080/health || exit 1

# Extra `docker run` args are passed straight through as llama-server flags.
ENTRYPOINT ["/app/llama-server"]
