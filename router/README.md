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

For a real model server, set `BACKENDS` to the llama-server address (port 8080). For Kubernetes, do not set `BACKENDS`. Set these variables:

- `DISCOVERY_MODE=endpointslices`, `BACKEND_SERVICE=llama-server-headless` and `POD_NAMESPACE` (from the downward API). The router watches the EndpointSlices of the Service. The pod needs the ServiceAccount of `deploy/base/router-rbac.yaml`.
- `BACKEND_DNS=llama-server-headless.llm-serve.svc.cluster.local:8080`. In `endpointslices` mode, this is the fallback. Without `DISCOVERY_MODE`, the router polls this name each 2 s.

## Backend timeouts

The router stops a backend attempt that takes too long. Change the limits with these environment variables:

| Env | Default | Applies to | Meaning |
|---|---|---|---|
| `BACKEND_CONNECT_TIMEOUT` | `2s` | All requests | The TCP connect to the backend. |
| `BACKEND_FIRST_BYTE_TIMEOUT` | `30s` | Streamed requests | The time to the response headers. |
| `BACKEND_REQUEST_TIMEOUT` | `300s` | Non-streamed requests | The full attempt. |
| `BACKEND_STREAM_IDLE_TIMEOUT` | `30s` | Streamed requests | The longest time with no bytes from the backend. |

The value 0 turns off a timeout (not for the connect timeout). A timeout before the first byte ejects the backend, and the router retries on a different backend. A timeout after the first byte aborts the client connection. The metric `router_backend_timeouts_total{kind}` counts the timeouts. For the full rules, see section 5a of the design document.

## Test the failure cases with the fake backend

Use these `fakebackend` flags:

| Flag | Result |
|---|---|
| `-hang` | The backend accepts completion requests and never answers. `/health` still returns 200. |
| `-stall-after N` | A stream stops after N tokens. The connection stays open. |
| `-fail-rate F` | The fraction F of the requests fail before the first token. |
| `-startup-delay D` | `/health` returns 503 for the time D, as when llama-server loads the model. |

To see the first-byte timeout and the retry, do these steps:

1. Start one fake backend with `-hang` on port 8081.
2. Start one normal fake backend on port 8082.
3. Start the router with both backends and `BACKEND_FIRST_BYTE_TIMEOUT=2s`.
4. Send two streamed requests.
5. Read `router_backend_timeouts_total` and `router_retries_total` in `/metrics`.

```sh
go run ./cmd/fakebackend -addr :8081 -hang &
go run ./cmd/fakebackend -addr :8082 &
BACKENDS=http://localhost:8081,http://localhost:8082 BACKEND_FIRST_BYTE_TIMEOUT=2s go run ./cmd/router
```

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
