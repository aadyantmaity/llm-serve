# llama-server with Qwen2.5-0.5B-Instruct (Q4_K_M) baked in. CPU only.
#
# The compiled llama.cpp comes from the base image
# (docker/llama-cpp-base/Dockerfile, tag = the llama.cpp tag). This image
# only downloads and verifies the model and sets the server defaults, so a
# build takes about 1 minute, not about 35.
#
# Build (from the repo root, which is the build context). Build the base first:
#   docker build -f docker/llama-cpp-base/Dockerfile -t llm-serve/llama-cpp-base:b13235 .
#   docker build -f docker/llama-server/Dockerfile -t llama-server:dev .
#   (or: make images)
#
# Run:
#   docker run --rm -p 8080:8080 llama-server:dev
#   docker run --rm -p 8080:8080 -e LLAMA_ARG_N_PARALLEL=8 -e LLAMA_ARG_CTX_SIZE=16384 llama-server:dev
#   docker run --rm -p 8080:8080 llama-server:dev --threads 2      # extra args are appended
#
# Why build from source rather than FROM the official
# ghcr.io/ggml-org/llama.cpp:server-<tag> image: see
# docs/design/model-server.md.

# The base image. Cloud Build sets the Artifact Registry name.
ARG BASE_IMAGE=llm-serve/llama-cpp-base:b13235

# ---- Stage 1: fetch and verify the model -----------------------------------
# --platform=$BUILDPLATFORM: the GGUF file is identical for every CPU arch, so
# this stage always runs natively on the build machine.
FROM --platform=$BUILDPLATFORM alpine:3.20 AS model
RUN apk add --no-cache bash curl
COPY scripts/download-model.sh /download-model.sh
RUN /download-model.sh /models/model.gguf

# ---- Stage 2: runtime ---------------------------------------------------------
FROM ${BASE_IMAGE}

COPY --from=model /models/model.gguf /models/model.gguf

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
