# router

Go router in front of llama-server replicas. Design and every decision: [docs/design/router.md](../docs/design/router.md). Interfaces: [docs/CONTRACT.md](../docs/CONTRACT.md).

## Run locally with fake backends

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

Against a real model server, point `BACKENDS` at llama-server (port 8080). In Kubernetes, set `BACKEND_DNS=llama-server-headless.llm-serve.svc.cluster.local:8080` instead.

## Test

```sh
go vet ./... && go test -race ./...
```

## Image

```sh
# from the repo root; the build context is router/
docker build -f docker/router/Dockerfile -t router router
docker buildx build --platform linux/amd64,linux/arm64 -f docker/router/Dockerfile -t <registry>/router:<tag> --push router
```

The image also has `/fakebackend` (use `--entrypoint /fakebackend`).
