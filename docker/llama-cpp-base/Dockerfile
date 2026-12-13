# llama-cpp-base: llama-server and its ggml .so files, compiled from a pinned
# llama.cpp tag, on a Debian slim runtime. No model and no server settings.
#
# Why a separate image: the llama.cpp compile takes about 35 min on the
# default Cloud Build machine, but the pinned tag changes rarely. The
# llama-server image (docker/llama-server/Dockerfile) starts FROM this image
# and only adds the model and the settings. Thus a normal `make push` does
# not compile llama.cpp. The tag of this image is the llama.cpp tag.
#
# Build (from the repo root; the context is not used):
#   docker build -f docker/llama-cpp-base/Dockerfile -t llm-serve/llama-cpp-base:b13235 .

# The llama.cpp release tag and the commit it must resolve to. Checking the
# commit protects against a moved tag. Change both together, and the image
# tag (LLAMA_CPP_TAG in the Makefile reads it from this line).
ARG LLAMA_CPP_TAG=b13235
ARG LLAMA_CPP_COMMIT=6790357d4f99d81e3ead72b4e7f64e33467d6066
# trixie (Debian 13, GCC 14): bookworm's GCC 12 cannot compile the armv9.2/SME
# CPU variants that GGML_CPU_ALL_VARIANTS includes on arm64.
ARG DEBIAN_IMAGE=debian:trixie-slim

# ---- Stage 1: compile llama-server ---------------------------------------------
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
#                           startup ggml loads the best one this CPU supports.
#   LLAMA_OPENSSL=OFF       HTTPS is only for downloading models by URL.
#   LLAMA_USE_PREBUILT_UI=OFF  no web chat UI; we only serve the API.
# Clone, compile and delete in ONE layer: only /out (~30 MB) stays in the
# build cache. -j 4 caps compiler memory and CPU.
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

# ---- Stage 2: runtime base ---------------------------------------------------------
FROM ${DEBIAN_IMAGE}
ARG LLAMA_CPP_TAG
# libgomp1: llama.cpp uses OpenMP for its CPU thread pool.
# curl: for the Docker HEALTHCHECK of the llama-server image.
RUN apt-get update \
 && apt-get install -y --no-install-recommends libgomp1 curl \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /app/
# ggml looks for the CPU variant libraries next to the executable.
ENV LD_LIBRARY_PATH=/app
LABEL org.opencontainers.image.title="llama-cpp-base" \
      org.llm-serve.llama-cpp-tag="${LLAMA_CPP_TAG}"
