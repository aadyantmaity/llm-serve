# llm-serve design

This document gives the design of llm-serve. It records each decision, the alternatives and the tradeoffs. It also gives the failure modes, the limitations and the next steps.

Each component has a detailed design document. This document gives the summary and links to them:

| Component | Design document | Code |
|---|---|---|
| Router | [docs/design/router.md](docs/design/router.md) | `router/` |
| Scaler | [docs/design/scaler.md](docs/design/scaler.md) | `scaler/` |
| Model server | [docs/design/model-server.md](docs/design/model-server.md) | `docker/llama-server/`, `scripts/` |
| Deployment | [docs/design/deploy.md](docs/design/deploy.md) | `deploy/`, `Makefile` |
| Interfaces | [docs/CONTRACT.md](docs/CONTRACT.md) | |
| Benchmarks | [bench/README.md](bench/README.md) | `bench/`, `results/` |

## Contents

1. [Goals and non-goals](#1-goals-and-non-goals)
2. [Terms](#2-terms)
3. [Architecture](#3-architecture)
4. [Request lifecycle](#4-request-lifecycle)
5. [Decisions](#5-decisions)
6. [Failure modes](#6-failure-modes)
7. [Differences between the documents and the code](#7-differences-between-the-documents-and-the-code)
8. [Known limitations](#8-known-limitations)
9. [What I would do next](#9-what-i-would-do-next)
10. [Interview cheat sheet](#10-interview-cheat-sheet)

## 1. Goals and non-goals

### Goals

- Serve a small LLM on CPU through an OpenAI-compatible API, with streaming. The model is Qwen2.5-0.5B-Instruct, GGUF Q4_K_M.
- Send each request to one of many model servers. Compare three routing policies with measurements.
- Keep the latency of accepted requests in a known range. Refuse extra requests early with 429.
- Change the number of model servers with the queue depth. The number can go from 0 to N and from N to 0.
- Continue to serve requests when a model server fails.
- Keep the cost low. The idle cluster costs approximately 0.08 USD each hour. Model nodes cost money only when there is traffic.
- Make each part small, so that one person can explain it and test it.
- Each number that we publish comes from a script in `bench/`. The results are in `results/`.

### Non-goals

- Answer quality. The project examines the serving system, not the model.
- GPU serving. Section 9 gives the GPU path.
- Authentication, TLS, per-user rate limits and billing.
- High availability of the router and the scaler. Each runs as one replica (section 8).
- More than one model, and LoRA adapters.
- Changes to llama.cpp. A scheduling change is a stretch goal only (section 9).

## 2. Terms

This document uses each term with one meaning only.

| Term | Meaning |
|---|---|
| model server | One `llama-server` process with the model loaded. In Kubernetes, one model server is one pod. |
| replica | One pod of the `llama-server` Deployment. The scaler counts replicas. |
| backend | The router's record of one model server: its address, its slots, its queue and its health. |
| slot | A place for one running request. A model server has `--parallel` slots (4). The router uses the same number for each backend. |
| queue | The FIFO list of requests in the router that wait for a slot on one backend. |
| in-flight request | A request that has a slot. A model server processes it now. |
| load | The in-flight requests plus the queued requests of one backend, as one router sees them. The routing policies use this number. |
| demand | `queued + inflight + waiting_for_backend` from the router. The scaler uses this number. |
| cold start | The period from "no model server is ready" to "a model server sends the first token". |
| cold-start hold | The router keeps a request while no backend is healthy. It does not fail the request. |
| prefill | The step that processes the prompt tokens. It is limited by compute. |
| decode | The step that generates one output token. On a CPU, it is limited by memory bandwidth. |
| KV cache | The attention keys and values of earlier tokens. A model server can use them again for a request with the same prefix. |
| TTFT | Time to first token. In the benchmarks, the time from the send of the request to the first response byte at the client. |
| TTFB | Time to first byte. The router metric for the time from the arrival of the request to the first body byte. For a stream, it is the TTFT at the router. |
| tick | One cycle of the scaler loop (each 2 seconds). |
| window | A period of recent scaler samples that one scaling rule examines. |

## 3. Architecture

The system has three components. Each component is a separate program and a separate Deployment.

```mermaid
flowchart LR
    client([Client])

    subgraph system["GKE node pool 'system': 1 x e2-standard-2, always on"]
        router["Router (Go)<br/>policy, per-backend queues,<br/>retries, cold-start hold"]
        scaler["Scaler (Go)<br/>control loop each 2 s"]
        prom[("Prometheus")]
    end

    subgraph llama["GKE node pool 'llama': e2-standard-4, 0 to 4 nodes, tainted"]
        ls1["llama-server pod 1<br/>Qwen2.5-0.5B, 4 slots"]
        ls2["llama-server pod 2"]
        lsn["llama-server pod N"]
    end

    dns[["Headless Service DNS<br/>llama-server-headless"]]
    api[["Kubernetes API server"]]

    client -->|"POST /v1/chat/completions<br/>SSE response"| router
    router -->|"one request for each slot"| ls1
    router --> ls2
    router --> lsn
    router -.->|"A records each 2 s"| dns
    router -.->|"GET /health each 1 s, each pod"| ls1
    scaler -->|"GET /internal/load each 2 s"| router
    scaler -->|"update deployments/scale"| api
    api -->|"create and delete pods"| llama
    prom -.->|"scrape /metrics"| router
    prom -.->|"scrape /metrics"| scaler
    prom -.->|"scrape /metrics"| ls1
```

| Component | Language | Function | Replicas |
|---|---|---|---|
| Router | Go | Receives OpenAI-style requests. Selects a backend with a routing policy. Keeps a bounded queue for each backend. Streams the answer back. Gives the load to the scaler. | 1 |
| Model server | C++ (llama.cpp `llama-server`) | Runs the model with 4 slots and continuous batching. The model file is in the image. | 0 to 4 |
| Scaler | Go | Reads the demand from the router each 2 seconds. Sets the replica count of the `llama-server` Deployment. | 1 |
| Prometheus | | Collects the metrics of all components. For demos and benchmarks only. | 1 |

The interfaces between the components are in [docs/CONTRACT.md](docs/CONTRACT.md):

| Interface | From | To | Format |
|---|---|---|---|
| Public API | Client | Router `:8000` | `POST /v1/completions`, `POST /v1/chat/completions`, OpenAI shape, SSE when `"stream": true` |
| Inference | Router | Model server `:8080` | The same requests, forwarded byte for byte |
| Health | Router, kubelet | Model server | `GET /health`: 503 while the model loads, 200 when it is loaded |
| Discovery | Router | Cluster DNS | A records of `llama-server-headless` (`clusterIP: None`) |
| Load | Scaler | Router | `GET /internal/load`: `{"queued", "inflight", "waiting_for_backend", "healthy_backends", "total_backends"}` |
| Scaling | Scaler | Kubernetes API | `get` and `update` on `deployments/scale` of `llama-server` only |

**Where the state is.** The router keeps all request state in memory: the queues, the in-flight counts and the health of each backend. The scaler keeps only a short history of load samples. The model servers keep their KV caches. Nothing uses a database.

**Why one number appears in three places.** The model server has 4 slots (`LLAMA_ARG_N_PARALLEL=4`). The router sends a maximum of 4 requests to each backend (`MAX_INFLIGHT_PER_BACKEND=4`). The scaler targets a demand of 4 for each replica (`TARGET_PER_REPLICA=4`). If you change one of these values, change all three.

## 4. Request lifecycle

The diagram shows a streamed chat request. In this example, the first backend fails before it sends a byte, and the router retries on a second backend.

```mermaid
sequenceDiagram
    participant C as Client
    participant R as Router
    participant S as Scaler
    participant A as Backend A
    participant B as Backend B

    C->>R: POST /v1/chat/completions (stream: true)
    R->>R: Read the body (max 8 MiB). Get the routing key.
    opt No healthy backend (scale from zero)
        R->>R: Cold-start hold (waiting_for_backend + 1)
        S->>R: GET /internal/load
        S->>S: Demand > 0 at 0 replicas: set 1 replica
        Note over R: Wait until a backend is healthy, max 180 s
    end
    R->>R: Policy selects A. Get a slot on A (or wait in its queue).
    R->>A: Forward the request
    A--xR: Connection refused (the client has no byte yet)
    R->>R: Remove A from the routing set. Retry on a backend not tried.
    R->>B: Forward the same body
    B-->>R: 200, headers and first token
    R-->>C: Headers (flush)
    loop Each SSE event
        B-->>R: data: {...}
        R-->>C: Write and flush
    end
    B-->>R: data: [DONE]
    R-->>C: data: [DONE]
    R->>R: Release the slot. Record the metrics.
```

The steps:

| # | Step | Details | Code |
|---|---|---|---|
| 1 | Read the body | The limit is 8 MiB (else 413). The router keeps the body in memory, because a retry must send it again. | `proxy/server.go` |
| 2 | Parse a small part | The router reads `stream` and the routing key only. It does not validate the request. llama-server validates it and returns 400. | `proxy/request.go` |
| 3 | Cold-start hold | If no backend is healthy, the request waits for a maximum of `COLD_START_TIMEOUT` (180 s). It counts in `waiting_for_backend`. After the timeout, the client gets 503. | `proxy/server.go` |
| 4 | Select a backend | The policy selects from the healthy backends that this request did not try yet. | `policy/` |
| 5 | Get a slot | If the backend has a free slot and an empty queue, the request runs now. Else it waits in the FIFO queue of that backend. | `backend/limiter.go` |
| 6 | Overflow | If the queue of the selected backend is full, the router tries the other backends, the least loaded first. If all queues are full, the client gets 429 with `Retry-After`. | `proxy/server.go` |
| 7 | Forward | The router sends the original bytes with the client's context. It copies the status and the headers, then flushes. It copies the body and flushes after each read. | `proxy/forward.go` |
| 8 | Retry or stop | If the attempt failed before the client got a byte, the router retries on a different backend (max 2 retries). After the first byte, it never retries. | `proxy/server.go` |
| 9 | Finish | The router releases the slot. The slot goes directly to the oldest queued request. The router records the metrics. | `proxy/server.go` |

The status codes that the client can get:

| Status | Source | Meaning |
|---|---|---|
| 200 | Model server | The request is complete. A stream ends with `data: [DONE]`. |
| 400 | Model server | The request is not correct, or the prompt is longer than the context of a slot (2048 tokens). No retry. |
| 413 | Router | The body is larger than 8 MiB. |
| 429 | Router | All backend queues are full. The `Retry-After` header is 1 second. |
| 502 | Router | All attempts failed with connection errors or 502. |
| 503 | Router | No backend became healthy in 180 s, or all attempts got 503. |
| Connection reset | Router | The model server failed after the response started. The router aborts the connection, so that the client cannot think that a partial answer is complete. |

When the client disconnects, the router cancels the backend request. The model server sees the closed socket and stops the generation. A request in a queue or in the cold-start hold leaves immediately. The metrics record status 499 for these requests.

## 5. Decisions

This section is not written yet.

## 6. Failure modes

This section is not written yet.

## 7. Differences between the documents and the code

This section is not written yet.

## 8. Known limitations

This section is not written yet.

## 9. What I would do next

This section is not written yet.

## 10. Interview cheat sheet

This section is not written yet.
