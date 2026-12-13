# router

This directory contains the Go router. The router sends requests to llama-server replicas.

- Design and decisions: [docs/design/router.md](../docs/design/router.md).
- Interfaces: [docs/CONTRACT.md](../docs/CONTRACT.md).

## Run the router with fake backends

1. Go to the `router` directory.
2. Start two fake backends.
3. Start the router with the `prefix-hash` policy.
4. Send a streamed chat request.
5. Read the load report and the metrics.

```sh
cd router
go run ./cmd/fakebackend -addr :8081 -name a &
go run ./cmd/fakebackend -addr :8082 -name b &
BACKENDS=http://localhost:8081,http://localhost:8082 ROUTING_POLICY=prefix-hash go run ./cmd/router

curl -N localhost:8000/v1/chat/completions -H 'Content-Type: application/json' \
  -H 'X-Session-ID: demo' \
  -d '{"stream":true,"max_tokens":5,"messages":[{"role":"user","content":"hi"}]}'
curl localhost:8000/internal/load
curl localhost:8000/metrics | grep ^router_
```

For a real model server, set `BACKENDS` to the llama-server address (port 8080). For Kubernetes, set `BACKEND_DNS=llama-server-headless.llm-serve.svc.cluster.local:8080`. Do not set `BACKENDS` in that case.

## Run the tests

Run this command in the `router` directory:

```sh
go vet ./... && go test -race ./...
```

## Build the image

Run these commands in the root directory of the repository. The build context is `router/`.

```sh
docker build -f docker/router/Dockerfile -t router router
docker buildx build --platform linux/amd64,linux/arm64 -f docker/router/Dockerfile -t <registry>/router:<tag> --push router
```

The image also contains `/fakebackend`. To run it, use `--entrypoint /fakebackend`.
