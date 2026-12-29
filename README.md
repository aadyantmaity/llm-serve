# llm-serve

llm-serve is a small LLM serving platform on GKE. It serves Qwen2.5-0.5B-Instruct on CPU through an OpenAI-compatible API.

The platform has three components:

- **Router (Go):** The router receives OpenAI-style requests. It sends each request to a model server with a routing policy. It keeps a bounded queue for each model server and gives Prometheus metrics.
- **Model servers (C++):** Each model server is a llama.cpp `llama-server` process. It runs Qwen2.5-0.5B-Instruct (GGUF Q4_K_M) on CPU with 4 slots and continuous batching.
- **Scaler (Go):** The scaler changes the number of model servers with the queue depth of the router. It can decrease the number to zero and increase it from zero.

> **Cost warning.** The GKE cluster costs money. The idle cluster costs approximately 0.07 USD each hour. With 3 active model nodes, it costs approximately 0.27 USD each hour.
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

    subgraph llama["llama node pool, 0 to 3 nodes"]
        ls1["llama-server pod 1"]
        ls2["llama-server pod 2"]
        lsn["llama-server pod N"]
    end

    client -->|"OpenAI API, SSE"| router
    router --> ls1
    router --> ls2
    router --> lsn
    router -.->|"watch EndpointSlices (pod list)"| api
    scaler -->|"GET /internal/load each 2 s,<br/>each router pod"| router
    scaler -->|"update deployments/scale"| api
    api -->|"create and delete pods"| llama
```

1. A client sends a request to the router.
2. The router selects a model server with the routing policy. If that model server has no free slot, the request waits in a bounded queue. When all queues are full, the client gets 429.
3. The router forwards the request and streams the answer back to the client, one SSE event at a time.
4. The scaler reads the queue depth from each router pod each 2 seconds and adds the counts. It changes the replica count of the `llama-server` Deployment. GKE runs 2 router replicas; kind and compose run 1.
5. At zero replicas, the router holds the request. The scaler starts a model server, and the router sends the request when the model server is ready.

For the full design, refer to [DESIGN.md](DESIGN.md).

## Features

**Router**

- Three routing policies: `round-robin`, `least-outstanding` (default) and `prefix-hash`. `prefix-hash` is consistent hashing with bounded loads, for KV cache reuse.
- A bounded FIFO queue for each model server. 429 with `Retry-After` only when all queues are full.
- Retries on a different model server before the first response byte only.
- Active and passive health checks.
- Discovery from a static list, from the DNS records of a headless Service, or from a watch on the EndpointSlices of that Service (the Kubernetes default).
- A cold-start hold: requests wait while no model server is ready.
- Streaming without added delay: a flush after each read.
- Prometheus metrics with LLM-sized buckets, including the time to first token.

**Scaler**

- Scaling on demand (queued, in-flight and held requests), not on CPU.
- Scale to zero after 5 minutes without traffic. Scale from zero at the first poll with demand.
- Hysteresis: fast scale-up, slow scale-down, different thresholds.
- Several router replicas: the scaler finds each router pod in the EndpointSlices of a headless Service and adds their load.
- Fail-safe: a router outage can delay a scale-down, but it cannot cause one. If only some routers answer, the scaler can scale up, but not down.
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

> **Cost warning.** The prices are approximate. Verify them before `make up`.
>
> - The idle cluster costs approximately 0.07 USD each hour (1.70 USD each day).
> - With 3 model nodes (the maximum), it costs approximately 0.27 USD each hour.
> - Each node also costs approximately 0.01 USD each hour for its disk and its IP address.
> - The account is paid. The remaining free-trial credit is used first, then the card is charged. A budget alert is set.
> - With `LLAMA_MACHINE=c2d-standard-2` (faster cores), each model node costs approximately 0.09 USD each hour.
>
> For the details, refer to [docs/design/deploy.md](docs/design/deploy.md).
>
> **Run `make down` at the end of every session.**

The project quotas limit the cluster: 12 vCPUs in all regions, 8 E2 vCPUs and 4 external IP addresses (one for each node). The cluster uses 1 system node (2 vCPUs) and a maximum of 3 model nodes (2 vCPUs each). `make up` refuses a configuration above the project quotas.

The router has no external address. Use `kubectl port-forward` for access. For benchmarks on GKE, run k6 in the cluster: `make k6-gke K6_RATE=2`.

**First-time setup.** Do these steps one time:

1. Log in to your Google account.
2. Select the project.
3. Enable the APIs for GKE, Artifact Registry and Cloud Build.
4. Create the Artifact Registry repository.

```sh
gcloud auth login <your-account>
gcloud config set project llm-serving-517618
gcloud services enable container.googleapis.com artifactregistry.googleapis.com cloudbuild.googleapis.com
make registry                   # creates the repository; it does nothing if the repository exists
```

**Each session:**

1. Push the images. Cloud Build builds the amd64 images.
2. Create the cluster. The command shows the cost and asks for confirmation.
3. Deploy.
4. Delete the cluster.

```sh
make push
make up                         # LLAMA_MACHINE=c2d-standard-2 for faster nodes; SPOT=1 is not verified
make deploy
kubectl -n llm-serve port-forward svc/router 8000:8000
make down
```

`make push` builds only the images that changed. `make deploy` uses the tag of each image: the last commit that changed its files.

For one unattended benchmark run that always ends with `make down`, run `make bench-gke`. To stop it early, run `make bench-stop`. The current cell completes, the other cells are skipped, and `make down` runs. To test the flow without a cluster, run `echo y | DRY_RUN=1 bench/gke/run_all.sh`.

## Results

These results come from GKE, with a maximum of 3 model servers. Each model server has one CPU thread, so the absolute times are high. Compare the values with each other.

| Test | Result |
|---|---|
| Time to first token in multi-turn chats (median, 2 sessions each minute) | `prefix-hash` **2.0 s**, `least-outstanding` 18.9 s, `round-robin` 27.8 s |
| Prompt tokens served from the KV cache (same test) | `prefix-hash` **71%**, `least-outstanding` 46%, `round-robin` 38% |
| Scale from zero, the node must start first | First byte after 84.7 s (median of 3 runs) |
| Scale from zero, the node is ready | First byte after 5.2 s (median of 3 runs) |
| One of 3 model servers is killed under load | The replacement receives requests after **4 to 5 s** with the EndpointSlice watch, and after 27 to 32 s with DNS. 2 of 91 requests failed with the watch, and 1 of 92 with DNS. |
| Batching on one model server | 4 slots give 43% more output tokens each second than 1 slot |

The router adds less than 0.3 ms to the time to first token. This value comes from a local test with a fake backend.

Each test has only 2 or 3 runs. For the methods, the limits and the problems that the tests found, refer to:

- [results/gke/README.md](results/gke/README.md): the main GKE run
- [results/gke-2routers/README.md](results/gke-2routers/README.md): the EndpointSlice watch and 2 routers
- [results/README.md](results/README.md): the local tests
