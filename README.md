# llm-serve

llm-serve is a small LLM serving platform on GKE. It serves Qwen2.5-0.5B-Instruct on CPU through an OpenAI-compatible API.

The platform has three components:

- **Router (Go):** The router receives OpenAI-style requests. It sends each request to a model server with a routing policy. It keeps a bounded queue for each model server and gives Prometheus metrics.
- **Model servers (C++):** Each model server is a llama.cpp `llama-server` process. It runs Qwen2.5-0.5B-Instruct (GGUF Q4_K_M) on CPU with 4 slots and continuous batching.
- **Scaler (Go):** The scaler changes the number of model servers with the queue depth of the router. It can decrease the number to zero and increase it from zero.

> **Cost warning.** The GKE cluster costs money. The idle cluster costs approximately 0.08 USD each hour (2 USD each day). Each active model node adds approximately 0.14 USD each hour.
>
> **Run `make down` at the end of every session.**

## Documents

| Document | Content |
|---|---|
| [DESIGN.md](DESIGN.md) | The design: architecture, request lifecycle, each decision with its alternatives and tradeoffs, failure modes, limitations and next steps |
| [docs/CONTRACT.md](docs/CONTRACT.md) | The interfaces between the components |
| [docs/design/router.md](docs/design/router.md) | Router design |
| [docs/design/scaler.md](docs/design/scaler.md) | Scaler design |
| [docs/design/model-server.md](docs/design/model-server.md) | Model server design: the image, the settings and the llama-server API |
| [docs/design/deploy.md](docs/design/deploy.md) | Deployment design: docker compose, kind, GKE, sizing and cost |
| [bench/README.md](bench/README.md) | Benchmark tools and method |
| [results/README.md](results/README.md) | Benchmark results |

## Architecture

```mermaid
flowchart LR
    client([Client])
    router["Router (Go)<br/>policy, queues, retries,<br/>cold-start hold"]
    scaler["Scaler (Go)"]
    api[["Kubernetes API server"]]
    dns[["Headless Service DNS"]]

    subgraph llama["llama node pool, 0 to 4 nodes"]
        ls1["llama-server pod 1"]
        ls2["llama-server pod 2"]
        lsn["llama-server pod N"]
    end

    client -->|"OpenAI API, SSE"| router
    router --> ls1
    router --> ls2
    router --> lsn
    router -.->|"pod list each 2 s"| dns
    scaler -->|"GET /internal/load each 2 s"| router
    scaler -->|"update deployments/scale"| api
    api -->|"create and delete pods"| llama
```

1. A client sends a request to the router.
2. The router selects a model server with the routing policy. If that model server has no free slot, the request waits in a bounded queue. When all queues are full, the client gets 429.
3. The router forwards the request and streams the answer back to the client, one SSE event at a time.
4. The scaler reads the queue depth from the router each 2 seconds. It changes the replica count of the `llama-server` Deployment.
5. At zero replicas, the router holds the request. The scaler starts a model server, and the router sends the request when the model server is ready.

For the full design, refer to [DESIGN.md](DESIGN.md).

## Features

**Router**

- Three routing policies: `round-robin`, `least-outstanding` (default) and `prefix-hash`. `prefix-hash` is consistent hashing with bounded loads, for KV cache reuse.
- A bounded FIFO queue for each model server. 429 with `Retry-After` only when all queues are full.
- Retries on a different model server before the first response byte only.
- Active and passive health checks.
- Discovery from a static list or from the DNS records of a headless Service.
- A cold-start hold: requests wait while no model server is ready.
- Streaming without added delay: a flush after each read.
- Prometheus metrics with LLM-sized buckets, including the time to first token.

**Scaler**

- Scaling on demand (queued, in-flight and held requests), not on CPU.
- Scale to zero after 5 minutes without traffic. Scale from zero at the first poll with demand.
- Hysteresis: fast scale-up, slow scale-down, different thresholds.
- Fail-safe: a router outage can delay a scale-down, but it cannot cause one.
- The scale subresource with a least-privilege Role.

**Model server and deployment**

- llama.cpp built from a pinned source commit. One image runs on all x86 and arm64 CPU levels.
- The model is in the image, with a pinned revision and a sha256 check.
- docker compose, kind and GKE targets in one Makefile.
- Two GKE node pools: an always-on system pool and an autoscaled llama pool that can have 0 nodes. Spot is an option.

**Benchmarks**

- k6 with an open arrival model. Client-side time to first token.
- Suites for the routing policies, the batching settings, a model server failure and the router overhead.

## Repository layout

| Path | Content |
|---|---|
| `router/` | The router (Go module) |
| `scaler/` | The scaler (Go module) |
| `docker/` | The Dockerfiles of the three images |
| `deploy/compose/` | The docker compose stack, Prometheus and Grafana |
| `deploy/base/`, `deploy/overlays/` | Kubernetes manifests (kustomize) for kind and GKE |
| `deploy/cloudbuild.yaml` | The Cloud Build configuration for the amd64 images |
| `scripts/` | Model download, local llama-server, kind load and cold-start scripts |
| `bench/` | Benchmark scripts |
| `results/` | Benchmark results (CSV, PNG and a summary) |
| `docs/` | Interfaces and component designs |
| `Makefile` | One entry point for all targets. Run `make help`. |

## Quick start

Run `make help` to see all targets.

### Docker compose (local, free)

The stack has the router, two llama-server replicas and Prometheus.

1. Start the stack. The first start builds the llama-server image (approximately 6 minutes).
2. Send a request.
3. Stop the stack.

```sh
make compose-up                 # GRAFANA=1 adds Grafana on :3000; ROUTER_PORT=28000 if :8000 is in use
curl -s localhost:8000/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"max_tokens":16,"messages":[{"role":"user","content":"Say hi."}]}'
open http://localhost:9090      # Prometheus
make compose-down
```

### kind (local Kubernetes, free)

1. Create the cluster, build the images and deploy.
2. Open a port-forward to the router.
3. Send requests. The scaler sets 0 replicas after 60 seconds without traffic.
4. Delete the cluster.

```sh
make kind-up kind-deploy
kubectl --context kind-llm-serve -n llm-serve port-forward svc/router 28080:8000 &
curl -s localhost:28080/v1/completions -H 'Content-Type: application/json' -d '{"prompt":"Hi","max_tokens":8}'
make kind-down
```

### GKE (costs money)

> **Cost warning.** The idle cluster costs approximately 0.08 USD each hour (2 USD each day). Each active model node adds approximately 0.14 USD each hour. For the details, refer to [docs/design/deploy.md](docs/design/deploy.md).
>
> **Run `make down` at the end of every session.**

1. Log in with `gcloud auth login` and select the project.
2. Create the registry and push the images. Cloud Build builds the amd64 images.
3. Create the cluster. The command shows the cost and asks for confirmation.
4. Deploy.
5. Delete the cluster.

```sh
make registry push
make up                         # SPOT=1 for a cheaper llama node pool
make deploy
kubectl -n llm-serve port-forward svc/router 8000:8000
make down
```

## Results

The benchmark results are not available yet. When the benchmarks are complete, refer to [results/README.md](results/README.md).
