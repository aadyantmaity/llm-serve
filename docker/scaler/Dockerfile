# syntax=docker/dockerfile:1
#
# Build from the repo root:
#   docker build -f docker/scaler/Dockerfile -t scaler .
# Multi-arch (amd64 GKE nodes + arm64 Macs):
#   docker buildx build --platform linux/amd64,linux/arm64 -f docker/scaler/Dockerfile -t scaler .

# Stage 1: build. --platform=$BUILDPLATFORM runs the Go compiler natively on
# the build machine and cross-compiles with GOARCH=$TARGETARCH. That's much
# faster than compiling under QEMU emulation for the other architecture.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

# Download modules in their own layer so code changes don't re-download them.
COPY scaler/go.mod scaler/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY scaler/ ./
# CGO_ENABLED=0: a static binary with no libc dependency, so it runs on
# distroless/static (no libc in the image). -trimpath and -s -w drop local
# paths and debug symbols for a smaller, reproducible binary.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/scaler ./cmd/scaler

# Stage 2: run. distroless/static has no shell and no package manager, only
# CA certificates, tzdata and /etc/passwd: a very small attack surface.
# :nonroot runs as UID 65532.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/scaler /scaler
EXPOSE 9090
USER nonroot:nonroot
ENTRYPOINT ["/scaler"]
