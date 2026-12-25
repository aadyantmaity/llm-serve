# Component contract (router, scaler and model servers)

This document gives the interfaces between the parts. We wrote it first, so that each part can be built at the same time. If you change an interface, write the change and the reason in DESIGN.md.

## Model server
- The model server is `llama-server` from llama.cpp.
- The image contains the model file at `/models/model.gguf`. The model is Qwen2.5-0.5B-Instruct, GGUF Q4_K_M.
- The model server listens on port **8080**.
- `GET /health` gives 200 when the model is loaded. It gives 503 while the model loads.
- The router uses the OpenAI-compatible endpoints `POST /v1/completions` and `POST /v1/chat/completions`.
- When a request has `"stream": true`, the model server sends the response as SSE.

## Router
Go module: `github.com/aadyantmaity/llm-serve/router`

- The router listens on port **8000**.
- `GET /metrics` on port 8000 gives the Prometheus metrics.
- Public API: `POST /v1/completions`, `POST /v1/chat/completions` and `GET /healthz`. The API has the OpenAI shape and supports streaming.
- The router finds the model servers in one of three ways:

  | Setting | Example | Use |
  |---|---|---|
  | `BACKENDS` | `http://a:8080,http://b:8080` | A fixed list for docker compose and tests. |
  | `BACKEND_DNS` (with `DISCOVERY_MODE=dns`, the default) | `llama-server-headless.llm-serve.svc.cluster.local:8080` | The router reads the A records of the headless Service each 2 seconds. |
  | `DISCOVERY_MODE=endpointslices`, `BACKEND_SERVICE`, `POD_NAMESPACE`, `BACKEND_PORT_NAME` | `llama-server-headless`, `llm-serve`, `http` | Kubernetes. The router watches the EndpointSlices of the headless Service. It uses the endpoints that are ready and not terminating. `BACKEND_DNS` is the fallback. |

- In `endpointslices` mode, the router needs a ServiceAccount with `get`, `list` and `watch` on `discovery.k8s.io` `endpointslices` in its namespace (`deploy/base/router-rbac.yaml`).

- `ROUTING_POLICY` has one of these values: `round-robin`, `least-outstanding` or `prefix-hash`. The `prefix-hash` policy uses consistent hashing with a load limit.
- `GET /internal/load` gives this JSON. The scaler reads it.
  ```json
  {"queued": 3, "inflight": 4, "waiting_for_backend": 0, "healthy_backends": 2, "total_backends": 2}
  ```

  | Field | Meaning |
  |---|---|
  | `queued` | The number of requests in the queues of the model servers. |
  | `inflight` | The number of requests that a model server processes now. |
  | `waiting_for_backend` | The number of requests that wait because no model server is healthy. This occurs during a cold start. |

  Each router reports only its own requests. With more than one router replica, the scaler reads each router and adds the counts.

- If no model server is healthy, the router keeps the request. It waits for a maximum of `COLD_START_TIMEOUT` (default 180 seconds). After this time, it gives 503.
- Each model server has a queue with a maximum length of `MAX_QUEUE_PER_BACKEND`. When the queue is full, the router gives **429** with a `Retry-After` header.

## Scaler
Go module: `github.com/aadyantmaity/llm-serve/scaler`

- The scaler reads the router load each `POLL_INTERVAL` (default 2 seconds), in one of two modes:

  | Setting | Example | Use |
  |---|---|---|
  | `ROUTER_SERVICE` | `router-headless` | Kubernetes (`deploy/base`). The scaler lists the EndpointSlices of this Service, reads `/internal/load` of each router pod, and adds the counts. |
  | `ROUTER_LOAD_URL` | `http://router.llm-serve.svc.cluster.local:8000/internal/load` (the default) | One router: docker compose, tests. Used when `ROUTER_SERVICE` is not set. |

- If some routers do not answer, the scaler can scale up on the sum of the others, but it does not scale down.
- The scaler changes the replicas of the Deployment `llama-server` in the namespace `llm-serve`. It uses the scale subresource through client-go.
- When `waiting_for_backend` is more than 0 and there are 0 replicas, the scaler sets 1 replica immediately.
- The scaler gives its Prometheus metrics on port **9090** at `/metrics`.

## Kubernetes names
| Kind | Name |
|---|---|
| Namespace | `llm-serve` |
| Deployments | `llama-server`, `router`, `scaler` |
| Services | `llama-server-headless` (clusterIP: None), `router`, `router-headless` (clusterIP: None) |

## Images
`us-west1-docker.pkg.dev/llm-serving-517618/llm-serve/{router,scaler,llama-server}:<tag>`
