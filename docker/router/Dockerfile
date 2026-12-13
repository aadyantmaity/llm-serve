# Router image: a static Go binary on distroless.
#
# Build context is the router module, so the large model files elsewhere
# in the repo are never sent to the Docker daemon:
#
#   docker build -f docker/router/Dockerfile -t router router
#   docker buildx build --platform linux/amd64,linux/arm64 \
#       -f docker/router/Dockerfile -t <registry>/router:<tag> --push router
#
# The image also contains /fakebackend (a fake llama-server), which is
# handy for docker compose tests: --entrypoint /fakebackend.

# The build stage runs on the build machine's own platform and
# cross-compiles: Go needs no emulator to build for another CPU, so a
# multi-arch build is as fast as a native one.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

# Download modules in their own layer, so code changes do not refetch them.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# CGO_ENABLED=0 gives a static binary that runs without libc (distroless
# static has none). -trimpath and -s -w make the build reproducible and
# smaller.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/router ./cmd/router && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/fakebackend ./cmd/fakebackend

# distroless/static: CA certificates and tzdata, no shell, no package
# manager. Small attack surface; runs as a non-root user (uid 65532).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/router /router
COPY --from=build /out/fakebackend /fakebackend
EXPOSE 8000
USER nonroot:nonroot
ENTRYPOINT ["/router"]
