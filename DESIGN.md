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
- Keep the cost low. The idle cluster costs approximately 0.07 USD each hour. Model nodes cost money only when there is traffic. The project quotas limit the cluster to 4 nodes (external IP addresses) and 12 vCPUs.
- Make each part small, so that one person can explain it and test it.
- Each number that we publish comes from a script in `bench/`. The results are in `results/`.

### Non-goals

- Answer quality. The project examines the serving system, not the model.
- GPU serving. Section 9 gives the GPU path.
- Authentication, TLS, per-user rate limits and billing.
- High availability of the scaler. It runs as one replica (section 8). The router runs 2 replicas on GKE (section 5.22), but both are on the one system node.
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

    subgraph llama["GKE node pool 'llama': e2-standard-2, 0 to 3 nodes, tainted"]
        ls1["llama-server pod 1<br/>Qwen2.5-0.5B, 4 slots"]
        ls2["llama-server pod 2"]
        lsn["llama-server pod N"]
    end

    api[["Kubernetes API server"]]

    client -->|"POST /v1/chat/completions<br/>SSE response"| router
    router -->|"one request for each slot"| ls1
    router --> ls2
    router --> lsn
    router -.->|"watch EndpointSlices of llama-server-headless"| api
    router -.->|"GET /health each 1 s, each pod"| ls1
    scaler -->|"GET /internal/load each 2 s,<br/>each router pod"| router
    scaler -->|"update deployments/scale"| api
    api -->|"create and delete pods"| llama
    prom -.->|"scrape /metrics"| router
    prom -.->|"scrape /metrics"| scaler
    prom -.->|"scrape /metrics"| ls1
```

| Component | Language | Function | Replicas |
|---|---|---|---|
| Router | Go | Receives OpenAI-style requests. Selects a backend with a routing policy. Keeps a bounded queue for each backend. Streams the answer back. Gives the load to the scaler. | 2 on GKE, 1 in kind and compose |
| Model server | C++ (llama.cpp `llama-server`) | Runs the model with 4 slots and continuous batching. The model file is in the image. | 0 to 4 |
| Scaler | Go | Reads the demand from each router each 2 seconds and adds it. Sets the replica count of the `llama-server` Deployment. | 1 |
| Prometheus | | Collects the metrics of all components. For demos and benchmarks only. | 1 |

The interfaces between the components are in [docs/CONTRACT.md](docs/CONTRACT.md):

| Interface | From | To | Format |
|---|---|---|---|
| Public API | Client | Router `:8000` | `POST /v1/completions`, `POST /v1/chat/completions`, OpenAI shape, SSE when `"stream": true` |
| Inference | Router | Model server `:8080` | The same requests, forwarded byte for byte |
| Health | Router, kubelet | Model server | `GET /health`: 503 while the model loads, 200 when it is loaded |
| Discovery | Router | Kubernetes API (fallback: cluster DNS) | A watch on the EndpointSlices of `llama-server-headless` (`clusterIP: None`). The fallback reads the A records of the same Service each 2 s. |
| Load | Scaler | Each router pod | `GET /internal/load`: `{"queued", "inflight", "waiting_for_backend", "healthy_backends", "total_backends"}`. The scaler finds the router pods in the EndpointSlices of `router-headless`. |
| Scaling | Scaler | Kubernetes API | `get` and `update` on `deployments/scale` of `llama-server` only, and `list` on `endpointslices` |

**Where the state is.** The router keeps all request state in memory: the queues, the in-flight counts and the health of each backend. The scaler keeps only a short history of load samples. The model servers keep their KV caches. Nothing uses a database.

**Why one number appears in three places.** The model server has 4 slots (`LLAMA_ARG_N_PARALLEL=4`). The router sends a maximum of 4 requests to each backend (`MAX_INFLIGHT_PER_BACKEND=4`). The scaler targets a demand of 4 for each replica (`TARGET_PER_REPLICA=4`). If you change one of these values, change all three. With N routers, the router value is 4 / N (5.22).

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

Each decision has four parts: **Decision**, **Why**, **Alternatives considered** and **Tradeoff**.

| # | Decision | Area |
|---|---|---|
| 5.1 | Go for the router and the scaler | Languages |
| 5.2 | A custom router, not Envoy, nginx or Istio | Router |
| 5.3 | Three routing policies, with bounded-load consistent hashing | Router |
| 5.4 | A bounded queue for each backend, and 429 | Router |
| 5.5 | Overflow to other backends before 429 | Router |
| 5.6 | Retry only before the first byte | Router |
| 5.7 | Active and passive health checks | Router |
| 5.8 | An EndpointSlice watch for discovery, with DNS as the fallback | Router |
| 5.9 | Scaling on queue depth, not CPU | Scaler |
| 5.10 | Scale to zero and the cold-start hold | Scaler and router |
| 5.11 | Hysteresis | Scaler |
| 5.12 | Fail-safe polling | Scaler |
| 5.13 | The scale subresource and least-privilege RBAC | Scaler |
| 5.14 | The model is in the image | Model server |
| 5.15 | Build llama.cpp from source | Model server |
| 5.16 | One model server with 1 thread on each e2-standard-2 | Model server |
| 5.17 | `--parallel 4` and continuous batching | Model server |
| 5.18 | Two node pools inside the project quotas, and Spot as an option | Infrastructure |
| 5.19 | Cloud Build for the amd64 images | Infrastructure |
| 5.20 | Metrics: TTFT and LLM-sized buckets | Observability |
| 5.21 | Benchmark method | Measurement |
| 5.22 | Several router replicas | Router and scaler |

### 5.1 Go for the router and the scaler

**Decision.** We wrote the router and the scaler in Go.

**Why.**

- `net/http` and `http.ResponseController` give streaming with an explicit flush. The router needs this for SSE.
- One goroutine for each request is a simple model for long streams. A stream can take more than one minute.
- `client-go` is the standard Kubernetes client. It has `GetScale` and `UpdateScale` for the scale subresource.
- `CGO_ENABLED=0` gives a static binary. It runs on `distroless/static` as a non-root user.
- Go cross-compiles for amd64 and arm64 without QEMU. Thus a multi-arch image builds quickly on a Mac.
- `go test -race` finds data races. The limiter and the pool have concurrent code, and the tests use the race detector.

**Alternatives considered.**

| Option | Why not |
|---|---|
| Rust (tokio, hyper) | No garbage collector and lower tail latency. But the code takes longer to write. The router adds milliseconds, and inference takes seconds. |
| Python (FastAPI, aiohttp) | Fast to write. But the per-token overhead is higher, and the image is larger. A Python scaler also needs a Kubernetes client library. |
| Logic inside llama-server (C++) | No extra hop. But each model server sees only its own queue. Global routing and scaling need a component that sees all servers. |

**Tradeoff.** Go has a garbage collector. Its pauses are short compared to a token time (approximately 15 ms or more on a CPU). We also write more code than an Envoy configuration needs (section 5.2).

### 5.2 A custom router, not Envoy, nginx or Istio

**Decision.** We wrote a small router in Go. It has approximately 80 lines for the forward loop. Details: [router.md, section 10](docs/design/router.md#10-alternatives).

**Why.** The system needs four functions that the standard proxies do not have in a simple form:

1. **A cold-start hold.** At 0 replicas, the router must keep requests until a backend is ready. Envoy fails a request immediately when a cluster has no healthy host.
2. **An exact load signal.** The scaler needs `queued`, `inflight` and `waiting_for_backend` in one small JSON document. With Envoy, the scaler must scrape and combine many statistics.
3. **A routing key from the JSON body.** The `prefix-hash` key is the messages up to the first user message. Envoy hashes headers, cookies or the source IP. A key from the body needs a Lua or Wasm filter.
4. **Per-backend bounded FIFO queues with 429.** nginx has queues for upstreams only in nginx Plus.

The project is also a learning project. Each function is a small amount of code that we can test and explain.

**Alternatives considered.**

| Option | What it has | What it does not have |
|---|---|---|
| Envoy | Least-request, ring-hash and Maglev, `hash_balance_factor` (bounded loads), retries before the response, outlier detection, `STRICT_DNS` | A hold at zero endpoints, a load signal that includes held requests, a hash key from the body without a filter |
| nginx (free version) | `proxy_buffering off` for SSE, `hash $key consistent`, `proxy_next_upstream` | Active health checks, bounded upstream queues, periodic DNS resolution, bounded-load hashing |
| Istio (Envoy sidecars) | The same balancing as Envoy, mTLS, traffic policy | The same gaps as Envoy. Also a control plane and one sidecar for each pod. This is too much for one service. |
| Gateway API Inference Extension, KServe, vLLM router | KV-cache-aware and queue-aware scheduling on Envoy | They need an Envoy gateway and CRDs. They also hide the decisions that this project wants to make and measure. |
| `httputil.ReverseProxy` | Correct SSE flushing | The slot must stay until the last body byte, and each attempt needs a new backend. This logic goes into a transport, a body wrapper and `ModifyResponse`. |

**Tradeoff.** We own the code. That includes its bugs and its security. The router has no TLS, no HTTP/2 to the backends and no authentication. For production, I recommend Envoy with the Gateway API Inference Extension, or Envoy with an external processing filter.

### 5.3 Three routing policies, with bounded-load consistent hashing

**Decision.** The router has three policies. `ROUTING_POLICY` selects one. The default is `least-outstanding`. Details: [router.md, section 3](docs/design/router.md#3-routing-policies).

| Policy | Rule | Good when | Bad when |
|---|---|---|---|
| `round-robin` | The next backend in sequence | All requests have the same cost. It is the baseline. | Request costs are different. One request can generate 5 tokens and the next 500. |
| `least-outstanding` (default) | The backend with the lowest load. Equal loads start the scan at a rotating index. | The request cost is not known. This is the usual case for LLMs. | Requests share prefixes. The next turn of a chat can go to a different pod, which must compute the prompt again. |
| `prefix-hash` | Consistent hashing with bounded loads on a routing key | Requests share prefixes: multi-turn chat, agents, long per-user context | Requests share no key. Then the balance is a little worse than `least-outstanding`. |

**Why `prefix-hash` exists.** A model server keeps the KV cache of the last prompt in each slot. For the next request in that slot, it computes only the tokens after the longest common prefix. If all turns of a chat go to the same pod, the pod does not compute the earlier turns again. This decreases TTFT.

**The routing key.** The router uses the first item from this list that is available:

1. The `X-Session-ID` header.
2. The OpenAI `user` field.
3. For chat: the messages up to and including the first user message, cut to 512 bytes. Later turns contain these messages again, so the key does not change.
4. For completions: the first 512 bytes of the prompt.
5. No key: the router uses `least-outstanding`. A hash of an empty key sends all these requests to one pod.

**Consistent hashing.** Each backend has 100 points on a ring of 64-bit hashes. The router hashes the key to a point. The first backend in the clockwise direction is the "home" of the key.

- When a backend joins or leaves, only approximately 1/n of the keys move. With `hash(key) % n`, almost all keys move, and the warm caches become useless.
- 100 points for each backend keep the share of each backend within approximately ±10%.
- The hash is SHA-256 (first 8 bytes). It is the same in all router replicas and after each restart. `hash/maphash` uses a random seed for each process, so it is not possible.

**Bounded loads, in plain words.** This method is from Mirrokni, Thorup and Zadimoghaddam ("Consistent Hashing with Bounded Loads", Google, 2016). Plain consistent hashing sends a hot key to one pod at all loads. With bounded loads, each backend has a capacity:

```
capacity = ceil(c × (total load + 1) / n)        c = PREFIX_HASH_LOAD_FACTOR = 1.25
```

- If the home backend is at capacity, the router goes clockwise to the next backend that has space.
- No backend gets more than 25% above the average load.
- A key leaves its home only while the home has too much load. It then goes to a stable second backend, which soon has a warm cache too.
- The value c sets the balance between load and cache hits. With c = 1, the policy is least-loaded. With a very large c, the policy is plain consistent hashing.

**Alternatives considered.**

| Option | Why not |
|---|---|
| Power of two choices | Good balance with little state. But it gives no cache locality. |
| Plain consistent hashing (Envoy ring-hash, nginx `hash consistent`) | A hot session or a shared system prompt overloads one pod. |
| Rendezvous hashing | The same locality and remapping properties. But each pick computes one hash for each backend. |
| KV-aware routing that reads the slot state of each model server | The best cache hit rate. But it needs a new protocol with the model server. Section 9 gives this as a next step. |

**Tradeoff.** `prefix-hash` depends on a good key. A completion prompt shorter than 512 bytes gets a new key when it becomes longer. Thus clients must send `X-Session-ID` for stickiness. The load in the capacity formula is the view of one router replica only (section 5.22).

### 5.4 A bounded queue for each backend, and 429

**Decision.** Each backend has `MAX_INFLIGHT_PER_BACKEND` slots (4) and a FIFO queue of `MAX_QUEUE_PER_BACKEND` entries (16). When all queues are full, the client gets 429 with `Retry-After: 1`. Details: [router.md, section 4](docs/design/router.md#4-queueing-model).

**Why.**

- **llama-server never rejects a request.** It has `--parallel` slots and an internal queue with no limit. We sent 6 concurrent requests with 4 slots. Its `/metrics` showed 4 processing and 2 deferred.
- If the router sent all requests to llama-server, it could not count the waiting requests. The scaler needs that number.
- It also could not move a waiting request to a different backend, or refuse a request early.
- **A queue with no limit does not increase throughput.** The hardware sets the maximum throughput. Above it, a queue only makes each request wait longer. Then clients stop at their timeout, and the work for those requests is lost.
- A bounded queue keeps the latency of accepted requests in a known range. With 4 slots and 16 queue entries, a request waits for approximately 4 generation times at most.
- A fast 429 tells the client to send fewer requests. At the same time, the queue depth tells the scaler to add replicas.

**How the queue works.** Each waiting request has its own channel in a `container/list`. `Release` gives the slot directly to the oldest request. A new request takes a free slot only when no request waits, so it cannot pass the queue. If a client disconnects at the same time as `Release` gives it a slot, the request gives the slot to the next request. A stress test with `-race` examines this case.

**Alternatives considered.**

| Option | Why not |
|---|---|
| No queue in the router (send all to llama-server) | Waiting requests are not visible. They cannot move, and nothing refuses them. |
| A queue with no limit | Latency increases with no limit during overload. Clients time out, and the work is lost. |
| One global queue with late binding (a request gets the first free slot on any backend) | Better tail latency, because no request waits behind a slow backend. But `prefix-hash` must send a request to one backend. It is a good next step for `least-outstanding`. |
| A channel semaphore or `sync.Cond` | The wake-up order is not defined. One request can wait much longer than the others. |

**Tradeoff.** The router binds a request to a backend when the request enters the queue. A queued request can wait behind long generations on its backend while a different backend becomes free. `least-outstanding` decreases this risk, because it selects the backend with the shortest queue. Also, 429 moves work to the client: the client must retry.

### 5.5 Overflow to other backends before 429

**Decision.** If the queue of the selected backend is full, the router tries the other healthy backends, the least loaded first. The client gets 429 only when all queues are full.

**Why.** `round-robin` and `prefix-hash` do not always select the least loaded backend. Without overflow, a request can get 429 while a different backend has space. With overflow, 429 always means "the system is full", never "one backend is full".

**Alternatives considered.**

| Option | Why not |
|---|---|
| 429 when the selected queue is full | False rejections at medium load, mostly with `round-robin` and `prefix-hash` |
| Wait for the selected backend with no queue limit | This is an unbounded queue again (section 5.4). |

**Tradeoff.** An overflowed `prefix-hash` request goes to a backend that does not have its prefix. That request gets no cache hit. Bounded loads usually move the key before its home queue is full, so overflow is rare.

**Later: queued requests move to idle backends.** Overflow acts only when a request arrives. A request that is already in a queue stayed there. On GKE, the requests that queued during a cold start waited for the first pod while 2 new pods were almost idle: 32 queued and 4 in flight with 3 healthy pods, and a TTFT p50 of approximately 100 s ([results/gke-2routers-limit2](results/gke-2routers-limit2/README.md)).

Now the pool calls `Rebalance` each `REBALANCE_INTERVAL` (default 100 ms). For each healthy backend with a free slot and no queue, it takes the oldest request from the longest queue and gives it that slot. The request has sent nothing, so the move is safe. `router_queue_moves_total` counts the moves. Details: [router.md, section 4](docs/design/router.md#4-queueing-model).

| Option | Why not |
|---|---|
| Wake the queued request and route it again through the policy | The policy can select the same busy backend again, and the request then goes to the end of the queue. |
| Move requests at once when a slot becomes free (no ticker) | Faster by up to 100 ms, but `Release` must then find and lock a second limiter. The ticker keeps one lock at a time. 100 ms is small next to a request of many seconds. |

**Tradeoff.** A moved `prefix-hash` request leaves its home backend and gets no cache hit. It moves only when it would otherwise wait for a slot while another backend is idle.

### 5.6 Retry only before the first byte

**Decision.** The router retries an attempt on a different backend only when all of these conditions are true. Details: [router.md, section 5](docs/design/router.md#5-retries).

1. The attempt failed before the client got a byte. These failures are: connection refused, connection reset, a backend timeout before the first byte (connect 2 s, first byte 30 s for streams, full request 300 s for non-streamed requests), and 502 or 503 from the backend.
2. The client is connected.
3. A healthy backend is available that this request did not try.
4. The router made fewer than `MAX_RETRIES` (2) retries.

**Why.**

- **A retry is safe.** A completion has no side effects. If the router runs a prompt two times, the only cost is compute. Thus the router does not need idempotency keys.
- **A retry after the first byte is not safe.** The client already has part of one answer. Sampling is random, so a second attempt makes a different answer. The client then gets the start of one answer and a second answer after it.
- If a stream fails after the first byte, the router aborts the client connection with `panic(http.ErrAbortHandler)`. A normal end of the response ends the chunked encoding correctly. Then a client can think that a partial answer is complete.
- The router does not retry 4xx or 500. These errors come from the request, or from a bug that occurs again.
- llama-server returns 503 while it loads the model. A retry moves the request to a ready backend.

**A non-streamed request.** For a non-streamed request, llama-server sends the headers only after the full generation. Thus a model server failure during generation occurs "before the first byte". The router retries the full request on a different backend. The client gets one complete answer, but the compute of the first attempt is lost.

**Alternatives considered.**

| Option | Why not |
|---|---|
| Resume a broken stream on a different backend | The router must send the prompt plus the tokens already sent, and skip them in the new output. This needs deterministic sampling and a token-level protocol. |
| Hedged requests (send to two backends, use the first answer) | It doubles the compute. On a CPU, compute is the limit. |
| No retries in the router (the client retries) | A scale-down or a pod failure then shows errors that the router can hide easily. |

**Tradeoff.** A stream that fails after the first byte reaches the client as an error. The client must retry it. In the kind test, we deleted one of 3 pods under load. 3 of 406 streams stopped before `[DONE]`. The other 403 returned 200.

### 5.7 Active and passive health checks

**Decision.** The router uses two health checks. Kubernetes uses a third. Details: [router.md, section 6](docs/design/router.md#6-discovery-and-health).

| Check | Who | Rule |
|---|---|---|
| Active | Router | One goroutine for each backend sends `GET /health` each 1 s (timeout 1 s). 2 failures in sequence remove the backend. 1 success adds it again. A new backend is unhealthy until its first 200. |
| Passive | Router | A connection error or a backend timeout before the first byte on a real request removes the backend immediately. The requests in its queue go to other backends. The next good probe adds it again. |
| Readiness | Kubelet | `GET /health` each 2 s, 2 failures. Only ready pods are ready endpoints in the EndpointSlices (and in the DNS records) of the headless Service. |

**Why.**

- The active check finds a model server that loads the model (503) or does not answer, also when it gets no traffic.
- The passive check is fast. In the kind test, the router removed a deleted pod in the same second.
- The router needs 2 failed probes, not 1. A busy CPU can answer a probe late. One slow probe must not remove capacity when the load is high.
- The router does not remove a backend on a 503 response. The request moves to a different backend, and the active check decides the health.
- When the health changes, the pool closes a channel and makes a new one. This wakes all requests in the cold-start hold at the same time. A channel works in a `select` with the request context. `sync.Cond` does not.

**Alternatives considered.**

| Option | Why not |
|---|---|
| Kubernetes readiness only | Slower: readiness (2 s × 2) plus the discovery delay. It also does not see a connection error immediately. |
| Passive checks only | A backend with no traffic is never checked. A loading backend gets real requests and returns 503. |
| Outlier detection on error rates (Envoy) | Better for partial failures, but more code and more settings. |

**Tradeoff.** Each backend gets one probe each second from each router replica. This is a very small cost. A probe timeout of 1 s can remove a backend that is very busy but correct.

### 5.8 An EndpointSlice watch for discovery, with DNS as the fallback

**Decision.** In Kubernetes, the router watches the EndpointSlices of `llama-server-headless` with a client-go informer (`DISCOVERY_MODE=endpointslices`). The Service has `clusterIP: None`. A backend is an endpoint that is ready (or has no `ready` value) and is not terminating. DNS polling each 2 s (`DISCOVERY_MODE=dns`) stays the default outside Kubernetes. It is also the fallback when the watch cannot start. Details: [router.md, section 6](docs/design/router.md#6-discovery-and-health).

**Why.**

- The router needs the list of pods. Per-pod queues, per-pod health and hashing to one pod are not possible behind one Service IP.
- DNS caches delay the list. On GKE, NodeLocal DNSCache keeps a `cluster.local` answer for up to 30 s. In the GKE failure test, a replacement pod was Ready approximately 4 s after the kill, but it joined the router only 27 to 32 s after the kill ([results/gke/README.md](results/gke/README.md)).
- A watch gets each change from the API server when the EndpointSlice controller writes it. No cache and no poll interval are between them.
- The slices also give the `terminating` condition. The router removes a pod when the pod starts to terminate or stops being ready.
- The readiness probe still decides which pods are ready.
- All sources call the same `Pool.Update`. Health checks, ejection and the queue moves do not change.
- The RBAC is small: a namespaced Role with `get`, `list` and `watch` on `endpointslices` only (`deploy/base/router-rbac.yaml`).

**Expected effect, not measured.** We expect that a new pod joins the router approximately 1 to 2 s after it is Ready: the EndpointSlice update, then the first good `/health` probe (each 1 s). We did not measure this on GKE or in kind yet.

**Alternatives considered.**

| Option | Why not |
|---|---|
| DNS polling only (the first design) | No RBAC, no client-go and less code. But on GKE, DNS caching made a new pod wait up to 30 s. It stays the default for other setups and the fallback. |
| A shorter DNS interval | It does not help. The cache in NodeLocal DNSCache, not the interval, causes the delay. |
| The Endpoints API (core/v1) | Deprecated. It has no `terminating` condition. |
| A watch on Pods | The router must then apply the Service selector and read the readiness itself. The EndpointSlice controller does this already. |
| A normal ClusterIP Service | kube-proxy selects the pod. The router cannot count slots or queues for each pod. |
| A static `BACKENDS` list | Correct for docker compose and tests only. The router supports it. |

**Tradeoff.** The router gets a large dependency (client-go) and needs RBAC. It also depends on the API server. If the API server stops, the informer keeps the last list and tries again. A RBAC error at startup makes the router wait 30 s and then use DNS. The Role cannot limit the list to one Service, because RBAC cannot filter on labels. Thus the router can read all EndpointSlices in `llm-serve`. They contain only pod IPs and ports.

### 5.9 Scaling on queue depth, not CPU

**Decision.** The scaler uses demand (`queued + inflight + waiting_for_backend`) from the router. The target is 4 for each replica, which is the slot count. Details: [scaler.md](docs/design/scaler.md#signal-queue-depth-and-in-flight-requests-not-cpu).

**Why.**

- **CPU is the wrong signal.** llama.cpp uses all its threads for each token. One request already shows CPU near the limit. CPU is almost the same at 2 and at 20 concurrent requests.
- CPU shows "the replica is busy". It does not show "users wait". An HPA on CPU adds replicas at the first request, or never. The threshold decides which.
- **Demand above 4 for each replica means "requests wait in a queue".** Users feel this as latency. Thus it is the correct time to add a replica.
- The router sees each request, including the requests that it holds because no backend exists. A metric from a pod cannot show these requests.

**Alternatives considered.**

| Option | Evaluation |
|---|---|
| HPA on CPU | The wrong signal (see above). |
| HPA on a custom metric (prometheus-adapter) | Possible. But scale to zero needs the `HPAScaleToZero` feature gate, which is alpha. The 0 → 1 path also adds the scrape interval, the adapter and the HPA sync period (15 s). |
| KEDA with the Prometheus scaler | Supports scale to zero. A good production choice. It needs the KEDA operator and CRDs. |
| KEDA HTTP add-on | Its interceptor holds requests during scale from zero, as our router does. This is the production version of our design. |

**Tradeoff.** We wrote and maintain approximately 600 lines of Go. For production, I recommend KEDA. In this project, the custom scaler needs no extra cluster components, reads `waiting_for_backend` directly, and has a unit test for each rule.

### 5.10 Scale to zero and the cold-start hold

**Decision.** `MIN_REPLICAS` is 0. After 5 minutes (`IDLE_TO_ZERO`) with zero demand, the scaler sets 0 replicas. At 0 replicas, the router holds new requests for a maximum of 180 s. The scaler sets 1 replica at the first tick with demand.

**How it works.**

1. A request arrives. No backend is healthy, so the router holds it and increases `waiting_for_backend`.
2. The scaler polls `/internal/load` (each 2 s). It sees demand at 0 replicas. It sets 1 replica immediately, without a window (rule `cold_start`).
3. Kubernetes starts a pod. On GKE, the cluster autoscaler can first add a node.
4. The model loads. `/health` returns 200. The readiness probe passes, so the pod becomes a ready endpoint of the Service.
5. The router finds the pod (EndpointSlice watch, or DNS each 2 s) and probes it (each 1 s). The pool wakes all held requests.

The scaler sets exactly 1 replica, not `ceil(waiting / 4)`. One replica stops the timeout. When that replica serves, the normal scale-up rule sees the real queue and adds more.

**Measured (with DNS discovery).** All cold-start numbers in this section come from runs with DNS discovery, before the EndpointSlice watch. In kind, with the image already on the node, the median time to the first byte was 4.58 s (5 runs, `results/coldstart-kind.csv`). The three polling intervals (scaler 2 s, readiness 2 s, DNS 2 s) are a large part of this time. On GKE from 0 nodes, the median was 84.7 s (3 runs): approximately 47 s for the new node and 28 s for the image pull. With a node that already has the image, the median was 5.2 s. Refer to [results/gke/README.md](results/gke/README.md).

**Why.** An idle e2-standard-2 llama node costs approximately 0.067 USD each hour and does no work. The router holds requests, so a cold start is slow but it is not an error.

**Alternatives considered.**

| Option | Why not |
|---|---|
| `MIN_REPLICAS=1` | No cold start, but one node always runs. Use it for latency benchmarks. |
| Fail requests at 0 replicas (503) and let clients retry | The user sees errors. The scaler also needs a different signal to start the first replica. |
| Knative or the KEDA HTTP add-on | The same pattern (an activator or an interceptor holds requests). More components. |

**Tradeoff.** The first user after an idle period waits for a full cold start. `COLD_START_TIMEOUT` (180 s) must be longer than the slowest cold start. The scaler's `STARTUP_GRACE` (3 minutes) has the same value. After that time, the held requests have failed already.

### 5.11 Hysteresis

**Decision.** Scale-up is fast and scale-down is slow. The two thresholds are different. Details: [scaler.md](docs/design/scaler.md#scale-down-one-step-slow-with-hysteresis).

With `n` replicas and target `T` = 4:

| Direction | Condition | Window | Step |
|---|---|---|---|
| Up | Demand > `T × n` in **all** samples | 10 s, and the window starts after the last scale-up | To `ceil(minimum demand / T)`, max +2 |
| Down | Demand ≤ `T × (n − 1)` in all samples | 60 s, and no scale event in that time | −1 |
| To zero | Demand = 0 in all samples | 5 minutes | To 0 |

**Why.**

- **The costs are not symmetric.** Too few replicas: users wait now. Too many replicas: we pay for an idle node for one minute. A wrong scale-down also costs a cold start later.
- **The gap between `T × n` and `T × (n − 1)` stops flapping.** After a scale-down, the demand for each replica is still ≤ T. Thus a scale-down cannot cause a scale-up. Demand must increase by more than one replica's capacity first.
- **The scale-up uses the minimum demand in the window.** A spike of 40 requests in one tick does not add 8 replicas.
- **The step limit (+2)** limits the effect of a wrong measurement. The next window measures again.
- The scaler divides demand by `spec.replicas`, not by the healthy backends. Thus pods that start already count as capacity.
- The `pods_starting` rule holds a scale-up while new pods load. During a cold start, the queue is long because the new capacity does not serve yet.

`TestNoFlapping` simulates 10 minutes of demand that moves across the scale-up threshold. The replica count does not change.

**Alternatives considered.**

| Option | Why not |
|---|---|
| HPA-style ratio (`ceil(current × metric / target)`) with a 10% tolerance and a 5-minute stabilization window | Similar result. The HPA formula is less clear for a queue signal, and it is not in our control loop. |
| A PID controller | Too complex for a signal that changes in steps of one request. |
| Symmetric thresholds | Demand near the threshold causes flapping. Each flap costs a cold start. |

**Tradeoff.** The cluster keeps extra replicas for at least 60 s after the load decreases. A sudden burst waits 10 s before the first scale-up. During that time, the queues and 429 protect latency.

### 5.12 Fail-safe polling

**Decision.** When a poll fails, the scaler deletes its full sample history and holds the replica count. Details: [scaler.md](docs/design/scaler.md#safe-behavior-when-data-is-missing).

**Why.**

- A failed poll is a network error, a timeout, a status other than 200, incorrect JSON or a negative number.
- The windows must not have gaps. Example: 50 s of idle samples, then a 30 s outage. If the scaler kept the old samples, the first good sample would complete "60 s of idle".
- With no samples, `Decide` returns `no_data` and holds.
- Result: **a router outage can delay a scale-down, but it cannot cause a scale-down.**
- When the router is down, the scaler cannot know if there is no traffic or if it cannot see the traffic. Less capacity during an incident makes the incident worse.

Other safe rules:

| Event | Action |
|---|---|
| The API server fails on a read | Skip the tick. Keep the history. |
| The API server fails on a write, or returns Conflict | Log and count the error. Do not retry in this tick. The next tick reads the state again. |
| The scaler starts again | Empty history. No change (except 0 → 1) until each window is full. |
| SIGTERM | Complete the tick and stop. Do not change the replicas. |

**Measured.** The kind end-to-end test stopped the fake router for 25 s at 4 replicas, with a 15 s cooldown. The scaler made 25 `no_data` decisions and kept 4 replicas.

**Alternatives considered.**

| Option | Why not |
|---|---|
| Treat a failed poll as zero demand | A router outage then causes a scale to zero. |
| Skip only the failed sample | The windows then contain gaps and can complete with old data. |

**Tradeoff.** After an outage, a scale-up also waits for a full new window (10 s). Scale from zero still works on the first good sample.

**Several routers.** The same rule applies when no router answers. When only some routers answer, the scaler keeps a partial sample: it can scale up on it, but not scale down (section 5.22).

### 5.13 The scale subresource and least-privilege RBAC

**Decision.** The scaler calls `GetScale` and `UpdateScale` on `deployments/scale`. Its Role gives only these permissions. Details: [scaler.md](docs/design/scaler.md#rbac-least-privilege).

| apiGroup | resource | resourceNames | verbs |
|---|---|---|---|
| `apps` | `deployments/scale` | `llama-server` | `get`, `update` |
| `apps` | `deployments` | `llama-server` | `get` |
| `discovery.k8s.io` | `endpointslices` | (all, see 5.22) | `list` |

**Why.**

- RBAC can give `update` on `deployments/scale` without `update` on `deployments`. The scaler can change the replica count and nothing else.
- A compromised scaler cannot change the image, add a container or mount a secret.
- It is a Role, not a ClusterRole. `resourceNames` names only `llama-server`. The scaler cannot scale the router or itself.
- HPA, KEDA and `kubectl scale` use the same interface.
- Each write sends the `resourceVersion` that the scaler read. If a different client changed the Deployment, the write fails with Conflict, and the next tick decides again.
- The kind test checks the Role with `kubectl auth can-i` and runs the scaler with the ServiceAccount token.

Two related rules in the manifests:

- The `llama-server` manifest has **no `replicas` field**. With the field, each `kubectl apply` sets the count back. Without it, `apply` does not change the scaler's value. Details: [deploy.md](docs/design/deploy.md#the-replicas-field).
- The scaler Deployment uses the `Recreate` strategy. A rolling update runs two scalers at the same time, and they can cancel the decisions of each other.

**Alternatives considered.**

| Option | Why not |
|---|---|
| `update` or `patch` on `deployments` | A bug can change any field of the Deployment. |
| A ClusterRole | Permissions outside the namespace are not necessary. |
| A CRD and an operator | More code and more permissions for one number. |

**Tradeoff.** One scaler replica and no leader election. If the scaler stops, the cluster keeps its current size until the Deployment starts the scaler again. [scaler.md](docs/design/scaler.md#more-than-one-replica-leader-election) gives a Lease-based design for more replicas.

### 5.14 The model is in the image

**Decision.** The `llama-server` image contains the model file at `/models/model.gguf`. A build stage downloads it from a pinned Hugging Face revision and checks its sha256. Details: [model-server.md](docs/design/model-server.md#the-model-is-in-the-image).

**Why.**

- This project measures the cold start from zero, so the cold start is important.
- With the model in the image, a pod on a node that has the image starts in approximately 1 s. It needs no network.
- One image digest pins the server and the model together. This gives the best reproducibility.
- The model is small: the arm64 image is 524 MB, and the model is approximately 90% of it.
- The download stage runs on the build platform. The GGUF file is the same for all CPU types, so a multi-arch build downloads it one time.

**Alternatives considered.**

| Option | Cold start | Why not |
|---|---|---|
| An init container downloads the model from Hugging Face or GCS | Image pull plus a 470 MB download for each new pod (45 to 90 s from Hugging Face in our tests) | Slower. Depends on the availability and rate limits of the source during a scale-out. |
| A PersistentVolume (ReadOnlyMany) | Fast mount | More infrastructure. A ReadWriteOnce disk cannot attach to many nodes. |

**Tradeoff.** A new model needs a new image. On a new node, the image pull (approximately 525 MB) is the largest part of the pod start. For a 70B model, this method is not practical. Then use a volume or a cache on the node.

### 5.15 Build llama.cpp from source

**Decision.** The image compiles `llama-server` from the llama.cpp tag `b13235` on `debian:trixie-slim`. The build checks that the tag gives commit `6790357d…`. Details: [model-server.md](docs/design/model-server.md#build-from-source-or-use-the-official-image).

**The incident that started this decision.** The first image used `FROM ghcr.io/ggml-org/llama.cpp:server-b13235`. During development, the host disk became full while Docker pulled that image.

1. Docker wrote the Ubuntu base layer incompletely. 14,049 files in the layer had a size of 0 bytes, for example `libc.so.6` and `dash`.
2. Each container from that image failed with `exec format error`.
3. A new pull did not repair the layer, because Docker kept the damaged copy.
4. We did not purge the Docker data, because other projects on the same machine use it.
5. A source build on Debian does not use the damaged layer. Thus we changed to a source build (commit `9885751`).

**Why we keep the source build.** The incident was the trigger. These are the reasons that stay true:

| Reason | Details |
|---|---|
| Exact source pin | The build fails if the tag moves to a different commit. |
| Control of the CPU flags | `GGML_NATIVE=OFF` prevents a `-march=native` binary that fails with SIGILL on a different CPU. `GGML_BACKEND_DL=ON` and `GGML_CPU_ALL_VARIANTS=ON` build one CPU backend for each feature level. At startup, ggml loads the best one, for example AVX2 on an e2-standard-2. |
| Smaller image | 524 MB, against 786 MB for the version based on the official image. The runtime has no Python and no ffmpeg. |
| Patches | A change to llama.cpp (section 9) can apply a patch before the compile step. |

Why `trixie` and not `bookworm`: the arm64 CPU variants include armv9.2 with SME. GCC 12 in bookworm does not know these `-march` values, and the build failed. GCC 14 in trixie compiles them.

The builder stage clones, compiles and deletes the source in one `RUN` step. Only approximately 30 MB stays in the build cache. The compile uses `-j 4`, so it does not use all the CPU and memory of the host.

**Alternatives considered.**

| Option | Why not |
|---|---|
| The official image | The upstream CI builds it, and an image build takes seconds. But we cannot control the flags or apply patches, and it is larger. |
| Repair the local Docker store (`docker system prune`) | It deletes the data of other projects on the same machine. It also does not give the other advantages. |

**Tradeoff.** The build takes time: 5.6 minutes on an Apple M4, and longer on the default Cloud Build machine. We must also update the Debian base for security fixes.

### 5.16 One model server with 1 thread on each e2-standard-2

**Decision.** Each `llama-server` pod has `requests = limits = 1250m CPU` and 2 GiB of memory. `LLAMA_ARG_THREADS` is 1. One pod uses one e2-standard-2 node. Details: [deploy.md](docs/design/deploy.md#pod-sizing-on-e2-standard-2) and [model-server.md](docs/design/model-server.md#threads-and-cores).

**Why.**

- **The quotas allow 8 E2 vCPUs and 4 nodes.** The system node uses 2 vCPUs. Thus the llama pool has 6 vCPUs: 3 nodes of 2 vCPUs. `LLAMA_MACHINE=c2d-standard-2` is an option with faster cores (refer to deploy.md); the pod size stays the same.
- **The pod fits with a margin.** An e2-standard-2 has 1.93 allocatable CPUs. On GKE, the DaemonSets on a llama node requested 0.30 CPU (measured). Thus 1.63 CPU is free, and the pod takes 1.25.
- **One compute thread gets one full CPU.** The other 0.25 CPU is for the HTTP threads. Thus the CFS quota does not stop the compute thread.
- **Threads must not be more than the CPU limit.** llama.cpp threads wait for each other at the end of each matrix multiplication. If the CFS quota stops one thread, all threads wait.
- **The local benchmarks use the same shape** (3 servers with 1 thread each). Thus the GKE numbers and the local numbers compare directly.
- **Guaranteed QoS.** `requests` equal `limits`, so the kubelet evicts this pod last.
- **A simple scaling unit.** One more replica is one more node. The cluster autoscaler adds a node when a pod is Pending and removes it when the pod stops.
- **Memory.** The model is 491 MB (mmap). The KV cache is 96 MiB. The prompt cache has a limit of 512 MiB. The idle server uses 385 MiB. 2 GiB gives a margin.

**Alternatives considered.**

| Option | Why not |
|---|---|
| 1.5 CPU for each pod | Fits only if the DaemonSets use less than 0.43 CPU. A wrong estimate makes the pod stay Pending. |
| 2 threads with a 1.25-CPU limit | CFS throttling makes the latency irregular. |
| e2-standard-4 llama nodes, 3 threads | This was the first design. 3 llama nodes and the system node use 14 vCPUs, more than the E2 quota (8) and `CPUS_ALL_REGIONS` (12). |
| 1 llama node of e2-standard-4 and 1 thread on each of 3 pods | Fewer nodes, but 3 pods on one node divide the memory bandwidth. Also, the node never goes below 4 vCPUs when one pod runs. |

**Tradeoff.** One thread gives less throughput for each pod than 3 threads. Approximately 0.4 CPU of each llama node is not used. After the first `make up`, examine the node with `kubectl describe node`, and increase the pod CPU if the margin is large. A scale-up on GKE needs a new node, which adds approximately one minute. The router has no CPU limit, because CFS throttling of the proxy adds latency to each token.

### 5.17 `--parallel 4` and continuous batching

**Decision.** Each model server has 4 slots (`--parallel 4`), 8192 tokens of context (2048 for each slot) and continuous batching. Unified KV is off. Details: [model-server.md](docs/design/model-server.md#configuration-each-setting-is-an-environment-variable).

**Why.**

- **Batching increases throughput on a memory-bound CPU.** Decode reads all the weights for each step. With 4 active slots, one read of the weights makes 4 tokens.
- **Continuous batching** lets a new request join the batch between two decode steps. It does not wait for the batch to finish.
- **4 slots keep the context for each slot at 2048 tokens.** The context is `ctx / parallel`. The `sessions` benchmark prompt (approximately 730 tokens and a growing history) fits.
- **Unified KV off** makes the rule "context for each slot = ctx / parallel" always true and easy to explain.
- The KV cache for 8192 tokens is 96 MiB. Memory is not the limit.
- All settings are `LLAMA_ARG_*` environment variables. The batching benchmark changes them without a new image.

**Alternatives considered.**

| Option | Effect |
|---|---|
| `--parallel 1` | The lowest latency for each request. Low throughput, and a long queue for each replica. |
| `--parallel 8` or 16 | Higher throughput, but slower tokens for each request and a longer TTFT. The context for each slot becomes smaller unless `ctx` increases. |
| Unified KV | Better for requests with very different lengths. Harder to explain the limits. |

The batching benchmark (`bench/run_batching.sh`) sweeps `--parallel` and the arrival rate. The results will be in [results/README.md](results/README.md).

**Tradeoff.** A prompt plus output longer than 2048 tokens gets 400 from llama-server. If you change `--parallel`, also change `MAX_INFLIGHT_PER_BACKEND` in the router and `TARGET_PER_REPLICA` in the scaler.

### 5.18 Two node pools inside the project quotas, and Spot as an option

**Decision.** GKE Standard, zonal, with two node pools. The default total is a maximum of 4 nodes and 8 vCPUs. Details: [deploy.md](docs/design/deploy.md#gke-node-pools).

| Pool | Machine | Nodes | vCPUs | Taint | Runs |
|---|---|---|---|---|---|
| `default-pool` (system) | e2-standard-2 | 1, always on | 2 | none | GKE system pods, router, scaler, Prometheus |
| `llama` | e2-standard-2 | 0 to 3, autoscaled | 0 to 6 | `workload=llama:NoSchedule` | `llama-server` only |

**Why.**

- The GCP account is paid. The remaining free-trial credit is used first, then the card. A budget alert is set.
- The project quotas: 12 vCPUs in all regions, 8 E2 vCPUs (32 C2D, 32 N2, 8 C3, 8 N2D), 250 GB of SSD disk and 4 external IP addresses. The default maximum (4 nodes) uses 8 vCPUs, 160 GB and 4 addresses.
- The 4 IP addresses limit the node count. Private nodes (no external address) with Private Google Access or Cloud NAT are the path to more nodes.
- `make up` runs `check-quota` first. It refuses a configuration above one of these quotas.
- Each node has a 40 GB pd-balanced disk. The GKE default (100 GB) would need 400 GB for 4 nodes.
- No address is free for a LoadBalancer. Thus the router Service is ClusterIP. GKE benchmarks run k6 as a Job in the cluster (`make k6-gke`), because a port-forward would be the bottleneck.
- Both pools use `--max-surge-upgrade 0 --max-unavailable-upgrade 1`. A surge node during an upgrade would go above the vCPU, disk and address quotas.
- The scaler `MAX_REPLICAS` is 3, equal to the maximum number of llama nodes.
- Some pods must always run: the GKE system pods, the router and the scaler. The router must hold requests at 0 replicas, and the scaler must see them.
- The llama nodes cost money only when a model server runs.
- The taint keeps all other pods off the llama nodes. Thus the cluster autoscaler can remove a llama node when its model server stops.
- e2-medium is too small for the system pool. The GKE system pods request approximately 0.7 CPU, and an e2-medium has approximately 0.94 allocatable.
- `--autoscaling-profile optimize-utilization` removes empty nodes faster than the default profile.
- No GPU nodes: the project has no GPU quota, and the design is CPU only.

**Cost** (approximate us-west1 list prices, VM prices only; verify before `make up`):

| State | On-demand | Spot llama pool |
|---|---|---|
| Idle, 0 llama nodes | approximately 0.07 USD/h (1.70 USD/day) | same |
| 1 llama node | approximately 0.14 USD/h | approximately 0.09 USD/h |
| 3 llama nodes | approximately 0.27 USD/h | approximately 0.13 USD/h |

Each node also costs approximately 0.01 USD/h for its disk and its IP address. The GKE free tier credit pays the cluster fee of one zonal cluster. **Run `make down` at the end of every session.**

**Spot.** `make up SPOT=1` puts the llama pool on Spot VMs. `SPOT` is 0 by default, because the project has a `PREEMPTIBLE_CPUS` quota of 0. Spot VMs possibly cannot start, and `make up SPOT=1` prints a warning. Spot VMs cost approximately 60 to 70% less. Google can stop a Spot VM with 30 s of notice. The model servers have no state, so a preemption loses only the running requests. The router and the scaler never use Spot, because the full service stops without them. Use on-demand VMs for latency benchmarks.

**Alternatives considered.**

| Option | Why not |
|---|---|
| One e2-standard-2 pool with min 1 | The system pods, our pods and one model server need 2.3 CPU, more than 1.93. The node also never goes to 0. |
| One pool with min 0 | The system pods and the router need a node, so the last node is never removed. |
| GKE Autopilot | Billing by pod request makes scale to zero automatic. But it gives less control of the node type, and node provisioning is part of each cold start. A good alternative. |

**Tradeoff.** The always-on node costs approximately 1.70 USD each day. A cold start from 0 llama nodes includes node creation. The maximum is 3 model servers, so the GKE tests cannot show more than 12 parallel slots.

### 5.19 Cloud Build for the amd64 images

**Decision.** `make push` runs `gcloud builds submit` with `deploy/cloudbuild.yaml`. Cloud Build builds the three images on amd64 machines and pushes them to Artifact Registry. Details: [deploy.md](docs/design/deploy.md#images-and-cloud-build).

**Why.**

- The development Mac is arm64. The GKE nodes are amd64.
- An amd64 compile of llama.cpp under QEMU emulation is very slow and needs several GB of free disk. The Mac did not have sufficient free disk.
- Cloud Build machines are amd64, so the compile is native. The three builds run at the same time.
- `.gcloudignore` uploads only `docker/`, `router/`, `scaler/` and `scripts/`. It does not upload `models/` (470 MB) or `third_party/`.
- Each image tag is the last git commit that changed the files of the image. `make push` builds only the images that are not in Artifact Registry. The llama.cpp compile is in a separate base image (`llama-cpp-base:<llama.cpp tag>`), so it runs only when the llama.cpp tag changes. `make deploy` replaces the `:TAG` placeholder with these tags.

**Alternatives considered.**

| Option | Why not |
|---|---|
| `docker buildx --platform linux/amd64` on the Mac | QEMU emulation, very slow, and not sufficient disk. |
| Cross-compile llama.cpp for amd64 on arm64 | Possible, but a C++ cross toolchain is more work than a native amd64 build. |
| GitHub Actions on amd64 runners | A good option for CI. It needs credentials for Artifact Registry in GitHub. |

**Tradeoff.** The default Cloud Build machine has a free tier of 2,500 build-minutes each month. A faster machine (`BUILD_MACHINE=e2-highcpu-8`) is not free. We ran `make push` on 2026-12-13: 35.6 min on the default machine, in the free tier.

### 5.20 Metrics: TTFT and LLM-sized buckets

**Decision.** The router exports Prometheus histograms with custom buckets. The most important metric is the time to first byte, which is the TTFT for a stream. Details: [router.md, section 8](docs/design/router.md#8-metrics).

| Metric | Why |
|---|---|
| `router_time_to_first_byte_seconds` | Chat users feel the TTFT. `prefix-hash` must make it better. |
| `router_queue_wait_seconds` | It shows the difference between "the model is slow" and "we need more replicas". |
| `router_request_duration_seconds` | The end-to-end latency, including the queue and the cold-start hold. |
| `router_backend_queue_depth`, `router_backend_inflight_requests`, `router_backend_healthy` | The state of each backend. The queue depth is the scaling signal. |
| `router_waiting_for_backend` | The number of requests in the cold-start hold. |
| `router_rejected_total{reason}`, `router_retries_total{reason}` | 429, cold-start timeouts and retries. |
| `router_requests_total{status}` | `status="499"` means that the client disconnected first. Cancellations do not count as errors. |
| `scaler_decisions_total{reason}` | One count for each tick, with a fixed set of reasons. It explains each scaling action. |

**Buckets.** The default Prometheus buckets (5 ms to 10 s) are for web APIs. A completion on a CPU takes from approximately 100 ms to more than one minute. A cold-start hold can take 180 s.

| Histogram | Buckets (seconds) |
|---|---|
| Duration | 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120, 180, 300 |
| TTFB | 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 180 |
| Queue wait | 0.001, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60 |

Each bucket is approximately two times the previous bucket. Thus the relative error of a quantile estimate is almost the same at all scales. The TTFB histogram has more buckets at the low end, where cache hits show.

Other choices:

- A custom collector reads the per-backend gauges at each scrape. Gauges that the code updates at each change are a second copy of the state, and removed backends leave old series.
- The server owns a private registry. Tests can make many routers without "duplicate registration" errors.
- The `backend` label has one value for each pod. The number of pods is small.
- llama-server also exports its own metrics (`LLAMA_ARG_ENDPOINT_METRICS=1`), for example `llamacpp:requests_deferred`.

**Alternatives considered.** OpenTelemetry tracing gives one trace for each request. It needs a collector, and the metrics answer our questions. Native Prometheus histograms need no bucket list, but not all tools support them yet.

**Tradeoff.** A quantile from buckets can be wrong by up to one bucket width. Thus the benchmarks use client-side values for the headline numbers (section 5.21).

### 5.21 Benchmark method

**Decision.** k6 sends the load from the client side, with an open arrival model. The scripts are in `bench/`, and the results are in `results/`. Details: [bench/README.md](bench/README.md).

| Choice | Why |
|---|---|
| **Client-side TTFT** | k6 reads the full response, so it cannot time the first SSE event. But llama-server sends the headers together with the first token, and the router flushes the headers when they arrive. Thus "request sent → first response byte" in k6 is the TTFT. With a fake backend at 50 ms TTFT, k6 measured a p50 of 51.5 ms. |
| **Fixed decode work** | Each request sets `max_tokens` and `ignore_eos: true`, with `temperature` 0. Each request then generates exactly `max_tokens` tokens in all runs. |
| **Unique session prefixes** | Each system prompt starts with a unique `Session <run>-<n>` line. Only the turns of one session share a prefix. Thus the routing policy decides the cache hits. |
| **Canned history** | The conversation history contains fixed assistant replies, not the model output. All runs send the same tokens. |
| **Open arrival model** | k6 starts iterations on a schedule. A slow server does not slow the load generator, so overload shows ("coordinated omission"). |
| **New servers for each cell** | No cell gets cache hits from an earlier cell. |
| **Warmup with different sessions** | The processes are warm, but no prefix is shared with the measured sessions. |
| **Rotated order, 3 repetitions** | A slow change of the machine does not always affect the same variant. The error bars show the minimum and the maximum. |
| **Exact percentiles** | k6 keeps all samples. The router histogram is a cross-check only. In a smoke test, the true p50 was 52 ms and the bucket estimate was 75 ms. |
| **CPU only, fixed threads** | The deployed image is CPU only. The total llama.cpp threads stay below the core count, so k6 and the router have free cores. |

**Why unique sessions.** Many applications use one system prompt for all users. Then all servers cache it after a few requests, and the routing policy is not important. A per-session context is the case where routing decides the cache hits. We measure that case and we state the choice.

**Alternatives considered.**

| Option | Why not |
|---|---|
| A closed model (N users in a loop) | The load decreases when the server becomes slow. The overload does not show. |
| Server-side TTFT only (router histogram) | Bucket error, and it does not include the client's network path. |
| Random output lengths | More realistic, but each run has different decode work. Then differences between policies are hard to see. |

**Tradeoff.** The benchmarks run on an Apple M4, not on GKE. The M4 has performance and efficiency cores, and macOS does not let a process select its cores. Thus the numbers show the shape of the results, not GKE values. `results/README.md` gives the thread settings and this limit.

### 5.22 Several router replicas

**Decision.** The GKE overlay runs 2 router replicas, with a PodDisruptionBudget (`maxUnavailable: 1`). kind and docker compose keep 1. The scaler reads `/internal/load` from **each** router pod and adds the counts. It finds the pods in the EndpointSlices of a new headless Service, `router-headless`. The routers do not share state. Details: [router.md, section 7a](docs/design/router.md#7a-several-router-replicas) and [scaler.md](docs/design/scaler.md#several-router-replicas).

**Why.**

- With one router, a router crash, a rollout or an eviction stops the full service. With 2 routers, the other router continues to serve and to hold requests during a cold start.
- Each router knows only its own requests. A `GET` through the `router` Service goes to one random router. The scaler would then see only part of the demand, and it could scale down under load.

**How the scaler adds the load.**

| Field | Combination | Reason |
|---|---|---|
| `queued`, `inflight`, `waiting_for_backend` | sum | Each request is in exactly one router. |
| `healthy_backends`, `total_backends` | maximum | All routers see the same pods. A sum would count each pod N times. |

**The rule for a router that does not answer.** A sum without one router is a **lower bound** of the demand.

| Routers that answer | Result |
|---|---|
| All | A complete sample. All rules apply. |
| Some | A partial sample. The scaler can scale up and cold-start on it. It does not scale down or scale to zero while a window contains a partial sample. Otherwise it holds with `partial_data`. |
| None, or the EndpointSlice list fails or is empty | No data. The history is deleted (5.12). |

A lower bound is safe for a scale-up: the real demand is at least this high. It is not safe for a scale-down: the missing router can hold many requests. This keeps the rule of 5.12: missing data can delay a scale-down, but it cannot cause one. A router that never answers blocks scale-down until it leaves the Service. `scaler_routers_missing` shows it. The scaler lists **all** endpoints, also the ones that are not ready. Thus a terminating router that completes its streams gives partial data. It does not disappear from the count without a sign.

**The hash ring.** `prefix-hash` must send a key to the same pod from each router. The hash is SHA-256, the same in each process (5.3). The ring depends only on the set of addresses: the router sorts the addresses and the ring points. A test builds two pools that find the backends in different orders and checks that each key has the same home.

**The per-router limits (a known tradeoff).** `MAX_INFLIGHT_PER_BACKEND`, `MAX_QUEUE_PER_BACKEND` and the bounded-load capacity are for each router. With N routers, a backend can get up to N × 4 requests at the same time. llama-server runs 4 and keeps the others in its own queue. The code keeps the limits for each router. It does not divide them by N automatically:

- kube-proxy balances connections, not requests. A client with keep-alive connections can send most requests to one router. A divided limit would then leave slots free and return 429 too early.
- N changes during a rollout (a surge pod) and when a router stops. A divided limit is then wrong.
- The scaler signal stays correct. A request that waits inside llama-server counts as `inflight` in its router, so the summed demand is the same as with one router.

The cost: with 2 routers, some requests can wait inside llama-server, where the router cannot move them. 429 starts at 2 × the capacity of one router. The bounded-load cap is approximate.

**Measured: this cost is real.** In the GKE autoscale run with 2 routers and 4 for each router ([results/gke-2routers](results/gke-2routers/README.md)), the one ready pod got 8 requests. 4 waited inside llama-server. One of them hit the 30 s first-byte timeout, and passive ejection (5.7) removed a good pod from one router. That router then had no backends, and 4 requests got 502.

**The setting.** The GKE overlay sets `MAX_INFLIGHT_PER_BACKEND` = `--parallel / N` = 4 / 2 = 2. Thus no request waits inside llama-server. The cost: a router that gets most of the connections can use only 2 slots of each pod, and it returns 429 earlier. If you change the router replicas, change this value too. The base (1 router) keeps 4.

**Other changes for several routers.**

- Prometheus scrapes each router pod through `router-headless` (`dns_sd_configs`). Through the `router` Service, each scrape went to a random router.
- The Grafana queries add the per-router gauges with `sum()`, and count each backend once with `max by (backend)`.

**Alternatives considered.**

| Option | Why not |
|---|---|
| The scaler reads `sum(...)` of the router metrics from Prometheus | Prometheus becomes a part of the control loop. Its scrape interval (5 s) adds delay to scale from zero, and the in-cluster Prometheus has no high availability. |
| DNS A records of `router-headless` in the scaler | No RBAC. But the DNS records contain only ready pods. A terminating router with running streams then disappears from the sum without a sign. NodeLocal DNSCache can also keep an old answer for up to 30 s (deploy.md). |
| A client-go watch (informer) on EndpointSlices | Also correct. But it needs `watch` in the Role and a cache that can be late. A list each 2 s is simpler and is a very small load on the API server. |
| Shared state between routers (for example, Redis) | A global view for the limits and for bounded loads. But it adds a dependency and a network call to each request (5.3, section 9). |
| Divide the limits by the router count in the code | N changes during a rollout and when a router stops. We set 4 / N by hand in the GKE overlay (see the per-router limits above). |
| Scale down on partial data, with the missing router counted as 0 | A router that does not answer could then cause a scale-down under load. |

**Tradeoff.**

- Both routers run on the one system node. They do not protect against the loss of that node. The second router requests 0.2 CPU more on that node.
- The `list` permission on EndpointSlices cannot use `resourceNames`. The scaler can read the slices of all Services in `llm-serve` (pod IPs and ports only).
- A router rollout or a router that does not answer delays scale-down by at least one cooldown.
- The router has no `preStop` delay. On SIGTERM, it stops accepting connections at once, and kube-proxy can still send a new connection to it for a short time. With 2 routers, the client can retry on the other router.
- The GKE benchmark scripts read `/internal/load` and `/metrics` of each router pod through the API server proxy (`bench/gke/routers.py`). A port-forward to `svc/router` connects to one router pod only. The scripts sum the counts. For `healthy_backends` and `total_backends`, they use the minimum, so "N healthy" means that every router sees N. The GKE results from before this change used 1 router.
- Nothing in this section is measured on GKE yet.

## 6. Failure modes

| What fails | What happens | How we see it |
|---|---|---|
| A model server stops (crash, pod deleted, OOM kill) | Streams that started on it stop without `[DONE]`; the client sees a reset. New requests get a connection error, and the router retries them on a different backend. Passive ejection removes the backend immediately. Its queued requests then go to other backends, or to the cold-start hold. The Deployment starts a new pod. | `router_backend_healthy{backend}` = 0, `router_retries_total{reason="connect"}`, the restart count in `kubectl get pods`, router log "backend ejected" |
| A model server does not answer (it accepts TCP, but sends nothing) | A running stream fails after the first-byte timeout (30 s) or the stream-idle timeout (30 s). A non-streamed request fails after the request timeout (300 s). A failure before the first byte ejects the backend, and the router retries the request on a different backend. After the first byte, the router aborts the client connection. When the backend leaves the routing set (ejection, or two failed probes), its queued requests go to other backends. The liveness probe restarts the server after approximately 30 s. | `router_backend_timeouts_total{kind}`, `router_retries_total{reason="timeout_first_byte"}`, `router_rerouted_total`, `router_backend_healthy` = 0 |
| A model server loads the model (503) | The router retries the request on a different backend. The active check keeps the backend out of the routing set until it returns 200. | `router_retries_total{reason="status_503"}` |
| All model servers are down, or there are 0 replicas | The router holds the requests for a maximum of 180 s. The scaler sees demand at 0 replicas and sets 1 replica. If no backend is ready in time, the client gets 503. | `router_waiting_for_backend`, `router_rejected_total{reason="cold_start_timeout"}`, `scaler_decisions_total{reason="cold_start"}` |
| Overload (more requests than the slots and queues can hold) | The router returns 429 with `Retry-After: 1`. After 10 s of high demand, the scaler adds up to 2 replicas. | `router_rejected_total{reason="queue_full"}`, `router_backend_queue_depth`, `scaler_decisions_total{reason="high_load"}` |
| A model server fails during a stream | The router cannot retry. It aborts the client connection, so that the partial answer does not look complete. | `router_requests_total` with status 200 and a short duration, router log "backend failed after the response started" |
| A llama node stops, or Google stops a Spot VM (30 s notice) | The pods on the node stop. `preStop: sleep 15` gives running requests time to complete. The new pod needs a new node, so the next requests can wait in the cold-start hold. | Node events, `router_backend_healthy`, `router_waiting_for_backend` |
| No capacity for a new pod (Spot not available, 3 nodes reached, or a CPU or IP quota) | The pod stays Pending. The `pods_starting` rule holds further scale-ups for a maximum of 3 minutes. Requests get 429 or, at 0 replicas, 503 after 180 s. | Pending pods, `scaler_decisions_total{reason="pods_starting"}` or `{reason="at_max"}` |
| The router stops (one replica: kind, compose) | The full service stops. Running requests are lost. The scaler gets no data and keeps the replica count. The Deployment starts the router again. | `up{job="router"}` = 0, `scaler_poll_errors_total`, scaler log "poll router load failed" |
| One router of 2 stops (GKE) | Its running requests and its queues are lost. New connections go to the other router. The scaler gets partial data until the pod leaves the EndpointSlice: it can scale up, but it does not scale down. | `up{job="router"}` = 0 for one `instance`, `scaler_routers_missing` > 0, `scaler_decisions_total{reason="partial_data"}` |
| The scaler stops | No autoscaling. The cluster keeps its size. At 0 replicas, requests wait 180 s and then get 503. | `up{job="scaler"}` = 0, no `scaler_decisions_total` increase |
| The Kubernetes API fails, or a write gets Conflict | Read error: the scaler skips the tick. Write error: the next tick reads the state again and decides again. | `scaler_kube_api_errors_total`, scaler log |
| A DNS error (DNS mode or fallback) | The router keeps the last backend list. "No such host" means 0 pods and gives an empty list. | Router log "dns lookup failed" |
| The EndpointSlice watch cannot start (no RBAC, API server down at startup) | After 30 s, the router uses DNS polling (`BACKEND_DNS`). Without `BACKEND_DNS`, it waits. | Router log "endpointslice watch did not sync; using fallback discovery" |
| The API server stops after the start | The informer keeps the last list and tries the watch again. The health checks still remove dead pods. | client-go "Failed to watch" log lines |
| The client disconnects | The router cancels the backend request. The model server stops the generation. A queued or held request leaves immediately. | `router_requests_total{status="499"}` |
| The prompt is too long for a slot (more than 2048 tokens) | llama-server returns 400. The router sends it to the client without a retry. | `router_requests_total{status="400"}` |
| The prompt cache uses too much RAM | The default `--cache-ram` is 8 GiB, which can cause an OOM kill in a 2 GiB pod. The image sets 512 MiB. | Container OOM events |
| A person adds `replicas` to the `llama-server` manifest | Each `kubectl apply` sets the count back. The scaler corrects it at the next tick. | `scaler_scale_events_total` after each deploy |

## 7. Differences between the documents and the code

We compared the design documents with the code. Where they are different, the code is correct. These are the differences:

| # | Document | What the document says | What the code does |
|---|---|---|---|
| 1 | [docs/CONTRACT.md](docs/CONTRACT.md), Scaler | "When `waiting_for_backend` is more than 0 and there are 0 replicas, the scaler sets 1 replica." | The scaler sets 1 replica when the total demand (`queued + inflight + waiting_for_backend`) is more than 0 at 0 replicas (`scaler/internal/policy/policy.go`). The result is almost always the same, because at 0 replicas only held requests remain. |
| 2 | [docs/design/router.md](docs/design/router.md), section 5 | (Fixed.) The document did not give the non-streamed case. Section 5 now gives it, and section 5a gives the timeouts. | For a non-streamed request, llama-server sends the headers after the full generation. A model server failure or a request timeout during generation occurs before the first byte. Thus the router retries the full request and ejects the backend (`router/internal/proxy/server.go`). |
| 3 | `deploy/cloudbuild.yaml` and [docs/design/deploy.md](docs/design/deploy.md), "Images and Cloud Build" | BuildKit is necessary because the Dockerfiles use cache mounts. | Only `docker/scaler/Dockerfile` uses `RUN --mount=type=cache`. BuildKit is still necessary for `--platform=$BUILDPLATFORM` and the per-Dockerfile `.dockerignore` files. |
| 4 | [docs/design/model-server.md](docs/design/model-server.md), "Configuration" | "The Kubernetes manifest will set the same variables." | The manifest sets `LLAMA_ARG_THREADS`, `LLAMA_ARG_N_PARALLEL`, `LLAMA_ARG_CTX_SIZE` and `LLAMA_ARG_ENDPOINT_METRICS`. The other values (`CONT_BATCHING`, `KV_UNIFIED`, `CACHE_RAM`) come from the image `ENV`. We changed the sentence to the present tense. |
| 5 | [docs/design/router.md](docs/design/router.md), section 3 and section 10 | (Fixed.) Each router replica balances its own share, and the hash ring is the same in all replicas. | The scaler read `/internal/load` from one router through the Service. Now it reads each router pod and adds the counts (section 5.22). |

## 8. Known limitations

| Limitation | Effect | Section |
|---|---|---|
| One router replica in kind and compose; 2 routers on one node on GKE | In kind and compose, the router is a single point of failure. On GKE, the loss of the system node stops both routers. A router restart loses its queues and its running streams. | 5.2, 5.22 |
| Limits and bounded loads for each router | With N routers, a backend can get up to N × `MAX_INFLIGHT_PER_BACKEND` requests. Each router balances only its own requests. | 5.3, 5.22 |
| A silent router blocks scale-down | While a router in the EndpointSlices does not answer, the scaler does not scale down. | 5.22 |
| Early binding to a backend | A queued request stays on its backend. It does not move when a different backend becomes free. It moves only when its backend leaves the routing set (ejected, unhealthy or removed). | 5.4 |
| Fixed backend timeouts | The first-byte, stream-idle and request timeouts are the same for all requests. A very long prompt that takes more than 30 s of prompt processing fails with a stream-idle timeout. Increase `BACKEND_STREAM_IDLE_TIMEOUT` for long prompts. | 6 |
| No retry after the first byte | A model server failure cuts the running streams. The client must retry. | 5.6 |
| Cache locality from a key only | `prefix-hash` guesses the cache state from a hash. It does not know which prefixes each model server has. | 5.3 |
| No request priority and no fairness between clients | One client can fill all queues. | 9 |
| No authentication, TLS or per-client rate limits | Do not expose the router to the internet. | 1 |
| One scaler replica, no leader election | If the scaler stops, there is no autoscaling and no scale from zero. | 5.13 |
| CPU only, 0.5B model | The numbers do not apply to GPU serving. | 1 |
| One GKE run only | The GKE numbers come from one cluster on one day (Intel Broadwell nodes). Refer to [results/gke/README.md](results/gke/README.md). | 5.10, 5.19 |
| Benchmarks on a laptop | The M4 has performance and efficiency cores. The numbers show the shape of the results only. | 5.21 |
| Prometheus has `emptyDir` storage | The metrics are lost when the pod stops. | |

## 9. What I would do next

| # | Change | Why | How |
|---|---|---|---|
| 1 | **Routers on different nodes** (2 replicas are done, 5.22) | Survive the loss of one node. | A second system node and a pod anti-affinity rule for the router. A `preStop` delay on the router, so that a rollout does not refuse new connections. Measure 1 and 2 routers on GKE. |
| 2 | **Shared load state** (only if necessary) | A global view of the load for `least-outstanding` and bounded loads. | A shared store (for example Redis) with load counts. It adds a network call to each request and a new dependency. First, measure if local views are a problem. Power-of-two-choices on local views is a cheaper improvement. |
| 3 | **KV-aware routing** | More cache hits than a hash. | Read the slot state of each model server (`GET /slots`, `llamacpp:*` metrics) and score each backend by cached prefix and queue length. This is the method of the Gateway API Inference Extension. |
| 4 | **Request priority** | Interactive requests must not wait behind batch requests. | Two FIFO queues in each `Limiter`, with a strict priority or a weighted share. Then per-client fair queueing. |
| 5 | **Late binding for `least-outstanding`** | A request takes the first free slot on any backend. Better tail latency. | One central queue for keyless requests. Keep per-backend queues for `prefix-hash`. |
| 6 | **Autoscaling on a TTFT SLO** | The user feels TTFT, not queue depth. | Keep queue depth as the fast signal. Add a slow rule: when the p95 TTFT is above the SLO for some minutes, add a replica, also if the queue is short. |
| 7 | **KEDA and the HTTP add-on** | A supported component in place of our scaler. | KEDA Prometheus scaler on `router_backend_queue_depth` and `router_waiting_for_backend`, or the HTTP add-on interceptor in place of our cold-start hold. |
| 8 | **GPU path** | Much higher throughput per replica. | An L4 node pool, and vLLM or llama.cpp with CUDA. The router and the scaler stay the same. The slot count becomes much larger. The cold start becomes longer, so a node cache for the weights becomes necessary. |
| 9 | **Timeouts that depend on the prompt** (the fixed timeouts are done) | A long prompt needs more prompt-processing time than a short prompt. | Set the stream-idle limit for the first token from the prompt length. Use the measured prompt-processing speed. |
| 10 | **A llama.cpp scheduling change (stretch goal)** | Better control of latency in the model server. | Candidate 1: a bounded internal queue that returns 503. The router already retries 503. Candidate 2: chunked prefill, so that a long prompt does not stop the decode of other slots. Candidate 3: an endpoint that gives the cached prefix hashes of each slot. The source build (5.15) can apply the patch. |
| 11 | **Endpoints in place of DNS** (done, not measured on GKE) | A new pod joins the router at once. | Done: `DISCOVERY_MODE=endpointslices` (section 5.8). The router watches the EndpointSlices of the Service, with a Role for `get`, `list` and `watch`. On GKE, DNS caching delayed a new pod by up to 30 s. We did not measure the new delay on GKE yet. To measure it, run the failure test of [results/gke/README.md](results/gke/README.md) again and compare the "New pod in the router" column. |
| 12 | **Leader election for the scaler** | Faster failover. | A `coordination.k8s.io` Lease, as [scaler.md](docs/design/scaler.md#more-than-one-replica-leader-election) gives. |

## 10. Interview cheat sheet

**1. Why did you write your own router and not use Envoy?**
Scale from zero needs a router that holds requests at zero endpoints and reports them to the scaler. Envoy fails immediately when no host is healthy. The `prefix-hash` key also comes from the JSON body, and Envoy needs a Lua or Wasm filter for that. For production, I recommend Envoy with the Gateway API Inference Extension.

**2. How does `prefix-hash` work?**
It sends all turns of a chat to the same model server, so the server uses its KV cache of the earlier turns. Consistent hashing with 100 points for each backend moves only approximately 1/n of the keys at a scale event. Bounded loads (Mirrokni et al., Google, 2016) limit each backend to 1.25 times the average, and a hot key moves to the next backend.

**3. Why do you return 429 and not queue all requests?**
llama-server queues all requests with no limit, so the router must apply the limit. Above the maximum throughput, a longer queue only adds latency, and clients time out after the work is done. A bounded queue keeps the latency of accepted requests in a known range, and the queue depth tells the scaler to add replicas.

**4. When does the router retry?**
The router retries a connection error, a 502 or a 503 only before the first byte, on a new backend, with a maximum of 2 retries. A completion has no side effects, so a retry costs only compute. After the first byte, a retry adds a second, different answer, so the router aborts the connection.

**5. Why not an HPA on CPU?**
llama.cpp uses all its threads for each token, so one request already shows CPU near the limit. CPU shows "busy", not "users wait". The scaler uses demand (queued plus in-flight plus held requests) with a target of 4 for each replica, which is the slot count.

**6. How does scale from zero work, and how long does it take?**
The router holds the request and reports `waiting_for_backend`. The scaler sees demand at 0 replicas and sets 1 replica at the next 2-second tick. In kind, the median time to the first byte was 4.58 s. On GKE, a new node adds approximately one minute, so the router holds requests for up to 180 s.

**7. How do you prevent flapping and unsafe scale-downs?**
Scale-up needs demand above `4 × n` for 10 s. Scale-down needs demand at or below `4 × (n − 1)` for 60 s, so a scale-down cannot cause a scale-up. A failed poll deletes the sample history, so a router outage can delay a scale-down but never cause one.

**8. What happens when a pod dies during a request?**
Streams that started on it stop, and the client sees a reset, not a false `[DONE]`. Queued and new requests get a connection error, and the router retries them on a different backend and ejects the dead one immediately. In kind, we killed 1 of 3 pods under load, and 403 of 406 requests returned 200.

**9. How did you size the CPU and the batching?**
The quotas allow 8 E2 vCPUs and 4 nodes, so each llama node is an e2-standard-2 with approximately 1.93 allocatable CPUs. The DaemonSets use 0.30 (measured on GKE). One pod of 1.25 CPU with 1 thread fits with a margin. Threads must not be more than the limit, because CFS throttling stops the llama.cpp thread barrier. Decode is limited by memory bandwidth, so 4 slots with continuous batching make 4 tokens for each read of the weights.

**10. How do you know that your benchmark numbers are correct?**
TTFT comes from the client: llama-server sends the headers with the first token, so the k6 time to the first byte is the TTFT. Each request generates exactly `max_tokens` tokens, and each session has a unique prefix. k6 uses an open arrival model, and each cell starts new servers and runs 3 times.

**11. How do several routers work together?**
They do not talk to each other. Each router finds and probes the pods itself. The hash ring depends only on the set of pod addresses, so a key has the same home in each router. The scaler lists the EndpointSlices of `router-headless`, reads `/internal/load` from each router and adds the counts. If one router does not answer, the sum is a lower bound: the scaler can scale up on it, but it does not scale down. The slot and queue limits are for each router, so with 2 routers a pod can get up to 8 requests. We accept this, because the scaler still sees the full demand.
