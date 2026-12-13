# Component contract (router <-> scaler <-> model servers)

Fixed up front so that components can be built in parallel. Change only with a note in DESIGN.md.

## Model server
- `llama-server` (llama.cpp), model Qwen2.5-0.5B-Instruct GGUF Q4_K_M baked into the image at `/models/model.gguf`.
- Listens on port **8080**. Health: `GET /health` (200 when the model is loaded, 503 while loading).
- The router talks to it through llama-server's OpenAI-compatible `POST /v1/completions` (and `/v1/chat/completions`), streaming via SSE when `"stream": true`.

## Router (Go module `github.com/aadyantmaity/llm-serve/router`)
- Listens on **:8000** (API) and serves Prometheus metrics at `GET /metrics` on the same port.
- Public API: `POST /v1/completions`, `POST /v1/chat/completions` (OpenAI-shaped, streaming supported), `GET /healthz`.
- Backend discovery, selected by flags/env:
  - `BACKENDS=http://a:8080,http://b:8080` static list (docker compose, tests)
  - `BACKEND_DNS=llama-server-headless.llm-serve.svc.cluster.local:8080`: re-resolves the headless Service A records every 2s (Kubernetes)
- `ROUTING_POLICY` = `round-robin` | `least-outstanding` | `prefix-hash` (consistent hashing with bounded load).
- `GET /internal/load` returns JSON the scaler polls:
  ```json
  {"queued": 3, "inflight": 4, "waiting_for_backend": 0, "healthy_backends": 2, "total_backends": 2}
  ```
  - `queued`: requests waiting in per-backend queues
  - `inflight`: requests currently being served by a backend
  - `waiting_for_backend`: requests held because there are zero healthy backends (cold start / scale-from-zero)
- When there are zero healthy backends, the router holds requests up to `COLD_START_TIMEOUT` (default 180s) and then returns 503.
- When a backend's queue is full (`MAX_QUEUE_PER_BACKEND`), it returns **429** with a `Retry-After` header.

## Scaler (Go module `github.com/aadyantmaity/llm-serve/scaler`)
- Polls `ROUTER_LOAD_URL` (default `http://router.llm-serve.svc.cluster.local:8000/internal/load`) every `POLL_INTERVAL` (default 2s).
- Scales Deployment `llama-server` in namespace `llm-serve` via the scale subresource (client-go).
- 0 -> 1 immediately when `waiting_for_backend > 0`.
- Exposes its own `/metrics` on **:9090**.

## Kubernetes names
namespace `llm-serve`; Deployments `llama-server`, `router`, `scaler`; Services `llama-server-headless` (clusterIP: None), `router`.

## Images
`us-west1-docker.pkg.dev/llm-serving-517608/llm-serve/{router,scaler,llama-server}:<tag>`
