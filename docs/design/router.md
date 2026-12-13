# Router design

The router is the front door of llm-serve. It receives OpenAI-style completion requests, chooses a llama-server replica, and streams the answer back. It also gives the autoscaler the load numbers it needs.

Code: `router/` (Go module `github.com/aadyantmaity/llm-serve/router`). Interfaces: [docs/CONTRACT.md](../CONTRACT.md).

## 1. Architecture

```
                 +------------------------------ router -------------------------------+
  client ------> | handler -> cold-start hold -> policy.Pick -> backend queue -> forward | ----> llama-server pod A
  (SSE back) <-- |   |                                (Limiter)           (stream copy) | ----> llama-server pod B
                 |   +-- /metrics, /internal/load, /healthz                             |
                 |                                                                      |
                 |  discovery (static | DNS every 2s) --> Pool <-- health loop per pod  |
                 +----------------------------------------------------------------------+
                         ^ polls /internal/load every 2s
                       scaler
```

| Package | Job |
|---|---|
| `internal/config` | Read settings from env vars, with flags as overrides. |
| `internal/discovery` | Find backend addresses: a static `BACKENDS` list, or the A records of a headless Service (`BACKEND_DNS`). |
| `internal/backend` | `Backend` (one pod), `Limiter` (its slots and FIFO queue), `Pool` (the set of backends and their health). |
| `internal/policy` | Choose a backend: `round-robin`, `least-outstanding`, `prefix-hash`. |
| `internal/proxy` | The HTTP handlers: request lifecycle, forwarding, retries, cold start, `/internal/load`. |
| `internal/metrics` | Prometheus metrics. |
| `internal/fakellm`, `cmd/fakebackend` | A fake llama-server for tests and overhead measurements. |

Each part is behind a small interface or type so that tests can replace it. Discovery reports a full address list to a callback, so a test can call `Pool.Update` directly. A policy receives its candidates as a slice, so a test can build backends and set their load. The fake backend is a normal `http.Handler`, so tests run it with `httptest`.

## 2. Request lifecycle

1. **Read the body** (limit 8 MiB → 413). The router keeps the body in memory because a retry must send it again.
2. **Parse a little of it**: `stream` (for metric labels) and the routing key (for `prefix-hash`). The router forwards the original bytes, not a re-encoded copy. It does not validate the request; llama-server does that and its 400 goes back to the client.
3. **Cold-start hold**. If no backend is healthy, the request waits until one is healthy or `COLD_START_TIMEOUT` (180s) passes. While it waits it counts in `waiting_for_backend`. After the timeout the client gets 503.
4. **Choose a backend**. The policy chooses from the healthy backends that this request has not tried yet.
5. **Take a slot** on that backend (see section 4). If its queue is full, try the other backends, least loaded first. If every queue is full: 429 with `Retry-After`.
6. **Forward**. Send the request with the client's context. Copy the status and headers, flush them, then copy the body and flush after every read.
7. **Retry or finish**. If the attempt failed before any byte reached the client, retry on another backend (section 5). Otherwise the request is done.
8. **Release the slot** and record metrics.

### Streaming

llama-server sends one SSE event (`data: {...}\n\n`) per token or small group of tokens and flushes it. The router must not add delay per token:

- It flushes the response headers at once, so the client knows the request was accepted before the first token.
- It reads the backend body into a 32 KiB buffer and writes and flushes whatever each read returns. A read returns as soon as some bytes are available, so each event is passed on as it arrives. `io.Copy` would not flush, and the client would see tokens only when net/http's 4 KiB buffer filled.
- The transport has `DisableCompression: true`. Otherwise Go asks the backend for gzip and decompresses it, and the decompressor buffers.
- The router does not parse the events. It copies bytes, so it works for any streaming format.

### Cancellation

The backend request uses the client's request context. When the client disconnects, net/http cancels that context, the transport closes the backend connection, and llama-server sees the closed socket and stops generating. A slot that would keep generating tokens for nobody is freed. A request that is waiting in a queue or in the cold-start hold also leaves at once when its client goes away.

### When a backend fails mid-stream

The router cannot retry (section 5). It aborts the client connection (`panic(http.ErrAbortHandler)`, the same as `httputil.ReverseProxy`). If it ended the response normally, the chunked encoding would end cleanly and a client could take a truncated answer for a complete one.

## 3. Routing policies

All policies implement:

```go
type Policy interface {
    Name() string
    Pick(candidates []*backend.Backend, key string) *backend.Backend
}
```

The candidates are the healthy backends not yet tried for this request, so every policy gets health filtering and retry failover without extra code. "Load" of a backend means requests from this router that are running on it plus requests waiting in its queue.

### round-robin

Sends requests to the backends in turn. It is the baseline.
**Wins when** all requests cost about the same. **Loses** for LLMs, because one request can generate 5 tokens and the next 500: a backend can collect several long requests while another is idle.

### least-outstanding

Sends each request to the backend with the lowest load. Ties (common at low load, when every count is 0) are broken round-robin, by starting the scan at a rotating index.
**Wins when** request cost varies and is unknown, which is the normal LLM case: a backend that is busy with long generations keeps a high count and gets fewer new requests. It is the default. **Loses** cache locality: the next turn of a chat goes to any pod, which must compute the whole prompt again.

### prefix-hash (consistent hashing with bounded loads)

**Goal: KV cache reuse.** llama-server keeps the KV cache of the last prompt in each slot and reuses the longest common prefix for the next request. If all turns of a chat, or all requests with the same long system prompt, go to the same pod, that prefix is not computed again. This reduces time to first token, often by most of the prompt-processing time.

**Routing key**, in order of preference:

1. `X-Session-ID` header. The client knows best which requests belong together.
2. The OpenAI `user` field.
3. Chat: the messages up to and including the first user message (system prompt and opening question), cut to `PREFIX_HASH_KEY_BYTES` (512). Every later turn of the conversation repeats these messages, so the key is the same for the whole chat. A key made from the whole message list would change at every turn.
4. Completions: the first 512 bytes of the prompt. Requests that share this prefix also share that much KV cache. Limit: a prompt shorter than 512 bytes that grows on the next request gets a new key. Clients that want stickiness should send `X-Session-ID`.
5. No key: fall back to least-outstanding. Hashing an empty key would send all such requests to one pod.

**Hash ring.** Each backend has 100 points ("virtual nodes") on a ring of 64-bit hashes, at `hash(addr + "#" + i)`. A key is hashed to a point; the first backend clockwise is its home. With one point per backend the arcs would be very unequal; with v points the share of each backend varies by about 1/√v, so ±10% for 100 points. The ring is cached and rebuilt only when the candidate set changes.

**Hash function.** SHA-256, first 8 bytes. It must give the same value in every router replica and after every restart, otherwise two router replicas would send one session to two pods. That rules out `hash/maphash`, which has a random seed per process. FNV is fast but spreads similar inputs (`pod#1`, `pod#2`) badly. SHA-256 of 512 bytes takes about a microsecond, which is nothing next to inference.

**Bounded load** (Mirrokni, Thorup, Zadimoghaddam, Google, 2016). Plain consistent hashing sends a hot key (one very active session, or one system prompt shared by all users) to one pod, however busy it is. With bounded loads, a backend may take the request only if its load is below

```
capacity = ceil(c × (total load + 1) / n)        c = PREFIX_HASH_LOAD_FACTOR = 1.25
```

If the home backend is at capacity, the walk continues clockwise to the next backend. The `+1` counts the request being placed; because the capacities add up to at least the total, some backend always has room. Properties:

- No backend gets more than 25% above the average load.
- A key moves away from its home only while the home is overloaded, and it then goes to a stable second choice (the next backend on the ring), which soon has a warm cache too.
- c trades balance for cache hits: c = 1 is plain least-loaded (no locality), c = ∞ is plain consistent hashing (no balance). 1.25 is the example value from the paper; it is a starting point to tune with the benchmarks.

**Minimal remapping.** When a backend is added, only keys on the arcs taken by its points move, about 1/n of all keys, and they all move to the new backend. When a backend is removed, only its keys move. With `hash(key) % n`, almost every key would move on every scale event and every warm cache would become useless. The unit tests check both directions.

**Wins when** requests share prefixes: multi-turn chat, agents that resend a long context, a long common system prompt. **Loses** a little balance compared with least-outstanding when keys are not shared at all, and needs clients to send a key for short prompts.

**Limitation.** Load is the router replica's local view. With several router replicas, each one balances only its own requests. The ring itself is identical in all replicas, so stickiness holds across replicas.

## 4. Queueing model

Each backend has a `Limiter`: `MAX_INFLIGHT_PER_BACKEND` slots (default 4, set it equal to llama-server `--parallel`) and a FIFO wait queue of `MAX_QUEUE_PER_BACKEND` entries (default 16).

- A request that finds a free slot (and nobody waiting) runs at once.
- Otherwise it joins the end of the queue. On `Release`, the slot goes directly to the oldest waiter. Each waiter has its own channel in a `container/list`, so the order is strictly FIFO. With a channel semaphore or `sync.Cond` the wake-up order is undefined and an unlucky request could wait much longer than the others.
- If the queue is full, `Acquire` fails at once with `ErrQueueFull`. The router then tries the other backends, least loaded first. Only if every backend is full does the client get **429** with `Retry-After` (`RETRY_AFTER`, default 1s). So 429 always means "the whole fleet is full".
- A waiter whose client disconnects leaves the queue. If `Release` handed it a slot at the same moment, it passes the slot on, so no slot leaks (a stress test checks this under `-race`).

**Why queue in the router at all?** llama-server runs `--parallel` slots and queues the rest internally, without a bound. If the router sent everything through, it could not see the waiting work (the scaler needs that number), could not move waiting work to another backend, and could not refuse work early.

**Why 429 instead of an unbounded queue?** Throughput is fixed by the hardware. When requests arrive faster than that, an unbounded queue does not serve more requests; it only makes every request wait longer, until clients time out and the work done for them is wasted. A bounded queue keeps latency bounded for the requests it accepts, and a fast 429 tells clients to back off. The queue depth is also the scaling signal: the scaler adds replicas when `queued` grows, so 429s should be short-lived. With 4 slots and 16 queue entries, a queued request waits at most about 4 generation times.

## 5. Retries

The router retries an attempt on another backend if and only if all of these are true:

1. It failed **before any byte was written to the client**: connection refused or reset, connect timeout (2s), or a 502 or 503 from the backend (llama-server answers 503 while it loads the model).
2. The client is still connected.
3. There is a healthy backend that this request has not tried yet.
4. Fewer than `MAX_RETRIES` (2) retries were made.

**Why this is safe.** A completion has no side effects. Running a prompt twice costs only compute, and the failed attempt usually did little work before failing. So, unlike a payment API, the router does not need idempotency keys.

**Why never after the response started.** Once the status line and some tokens reach the client, a second attempt would produce a different answer (sampling is random) and the client would get the start of one answer joined to a second answer. So after the first byte the router never retries; if the backend fails, the client connection is aborted (section 2).

Other rules: a 4xx or 500 from the backend is passed through (it is about the request, or a bug that would repeat). A connection error also ejects the backend from the routing set at once (passive ejection). If the failed backend was the last healthy one, the retry waits in the cold-start hold for a backend to come back.

## 6. Discovery and health

**Discovery** reports the full list of addresses whenever it changes. The pool makes its set equal to the list; backends that stay keep their queue and health state.

- `BACKENDS`: static list (docker compose, tests).
- `BACKEND_DNS`: resolve a headless Service every 2s. A headless Service (`clusterIP: None`) returns one A record per ready pod instead of one virtual IP. The router needs the pod list: per-pod queues, per-pod health and hashing to a specific pod are impossible behind one kube-proxy IP. Polling DNS is simpler than a client-go watch on EndpointSlices and needs no RBAC; 2s is short next to model load time. "No such host" means zero ready pods (scaled to zero), so the list becomes empty. Any other DNS error keeps the last list, because a DNS hiccup says nothing about the pods.

**Health checking.** One goroutine per backend polls `GET /health` every `HEALTH_CHECK_INTERVAL` (1s), timeout `HEALTH_CHECK_TIMEOUT` (1s).

- A new backend starts **unhealthy** and is probed at once. It joins after its first 200.
- A healthy backend leaves after **2** failed probes in a row. One slow probe while the pod is busy should not remove capacity when it is most needed.
- **Passive ejection**: a connection error on a real request removes the backend at once. It rejoins after its next good probe.
- Health changes are broadcast by closing and replacing a channel. That wakes every request in the cold-start hold at once and works in a `select` with the request context (`sync.Cond` does not).

## 7. Cold start and `/internal/load`

When there are zero healthy backends (scale to zero, or every pod still loading the model), a request is held instead of failed. While held it counts in `waiting_for_backend`. The scaler sees `waiting_for_backend > 0` and scales from 0 to 1. When the pod's `/health` returns 200, all held requests continue. After `COLD_START_TIMEOUT` (180s) a held request gets 503.

`GET /internal/load` returns:

```json
{"queued": 3, "inflight": 4, "waiting_for_backend": 0, "healthy_backends": 2, "total_backends": 2}
```

| Field | Exact meaning in this implementation |
|---|---|
| `queued` | Sum over all discovered backends (healthy or not) of requests waiting in the router's per-backend FIFO queue. |
| `inflight` | Sum over all discovered backends of requests holding a slot, that is, sent to the model server and not finished. Includes streams still being copied. |
| `waiting_for_backend` | Requests in the cold-start hold (zero healthy backends). Not included in `queued` or `inflight`. |
| `healthy_backends` | Backends in the routing set (last probe good, not ejected). |
| `total_backends` | Backends currently returned by discovery, healthy or not. |

Requests that are still reading their body, or that are finishing on a backend that discovery has already removed, are not counted. The second case only happens during a scale-down, when the numbers are about to fall anyway.

`GET /healthz` is the router's own liveness and always returns 200. It must not depend on backends: with zero model servers the router must stay up to hold requests and report `waiting_for_backend`.

## 8. Metrics

| Metric | Type | Labels | Why |
|---|---|---|---|
| `router_requests_total` | counter | `status`, `policy`, `backend` | Throughput and error rate per backend. `status="499"` means the client left first (nginx convention), so cancellations are not counted as errors. |
| `router_request_duration_seconds` | histogram | `policy`, `stream` | End-to-end latency, including queue and cold-start waits. |
| `router_time_to_first_byte_seconds` | histogram | `policy`, `stream` | For streams this is time to first token: queue wait plus prompt processing. It is the latency a chat user feels, and the number `prefix-hash` should improve. |
| `router_queue_wait_seconds` | histogram | | Time waiting for a slot. Separates "the model is slow" from "we need more replicas". |
| `router_requests_in_progress` | gauge | | Requests inside the router at any stage. |
| `router_backend_inflight_requests` | gauge | `backend` | Slots in use per backend. |
| `router_backend_queue_depth` | gauge | `backend` | Queue length per backend (the scaling signal). |
| `router_backend_healthy` | gauge | `backend` | 1 if in the routing set. |
| `router_waiting_for_backend` | gauge | | Requests in the cold-start hold. |
| `router_retries_total` | counter | `reason` | `connect`, `status_502`, `status_503`. |
| `router_rejected_total` | counter | `reason` | `queue_full` (429) and `cold_start_timeout` (503). |

**Buckets.** The Prometheus defaults (5ms to 10s) suit web APIs. A completion from a 0.5B model on CPU takes from about 100ms (a few tokens) to over a minute (hundreds of tokens, or after a queue wait), and a cold-start hold lasts up to 180s. So:

- Duration: 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120, 180, 300 s.
- TTFB: 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 180 s (finer at the low end, where cache hits show).
- Queue wait: 1ms to 60s.

The buckets roughly double, so the relative error of a quantile estimate is similar at every scale, and 12–13 buckets keep the series count small.

**Per-backend gauges are read at scrape time** by a custom collector, from the limiters and the pool. Updating gauges at every change would be a second copy of the state that can drift, and removed backends would leave stale series.

**Private registry.** Metrics are registered in a registry owned by the server, not the global one, so tests can build many routers without "duplicate registration" panics.

The `backend` label holds pod addresses. Its cardinality is the number of pods, which is small and bounded.

## 9. Configuration

Env vars (flags override, see `router -h`):

| Env | Flag | Default | Meaning |
|---|---|---|---|
| `LISTEN_ADDR` | `-listen` | `:8000` | API, `/metrics`, `/healthz`, `/internal/load`. |
| `BACKENDS` | `-backends` | | Static list `http://a:8080,http://b:8080`. |
| `BACKEND_DNS` | `-backend-dns` | | `host:port` of a headless Service. Set exactly one of the two. |
| `DNS_REFRESH_INTERVAL` | `-dns-interval` | `2s` | |
| `ROUTING_POLICY` | `-policy` | `least-outstanding` | `round-robin`, `least-outstanding`, `prefix-hash`. |
| `MAX_INFLIGHT_PER_BACKEND` | `-max-inflight` | `4` | Match llama-server `--parallel`. |
| `MAX_QUEUE_PER_BACKEND` | `-max-queue` | `16` | |
| `RETRY_AFTER` | `-retry-after` | `1s` | `Retry-After` on 429. |
| `COLD_START_TIMEOUT` | `-cold-start-timeout` | `180s` | Also accepts plain seconds (`180`). |
| `HEALTH_CHECK_INTERVAL` | `-health-interval` | `1s` | |
| `HEALTH_CHECK_TIMEOUT` | `-health-timeout` | `1s` | |
| `MAX_RETRIES` | `-max-retries` | `2` | |
| `PREFIX_HASH_KEY_BYTES` | `-prefix-bytes` | `512` | |
| `PREFIX_HASH_LOAD_FACTOR` | `-load-factor` | `1.25` | c of bounded loads. |
| `SHUTDOWN_TIMEOUT` | `-shutdown-timeout` | `30s` | Grace period on SIGTERM. Set the pod's `terminationGracePeriodSeconds` higher. |

Durations accept Go syntax (`500ms`, `3m`). Bad values stop the router at startup instead of falling back silently.

**Graceful shutdown.** On SIGTERM the server stops accepting connections and waits up to `SHUTDOWN_TIMEOUT` for running requests, including streams, to finish.

**Server timeouts.** `ReadHeaderTimeout` is 10s (protects against slow-header clients). There is no `WriteTimeout` and no backend `ResponseHeaderTimeout`, because a non-streamed completion sends its headers only when generation ends, which can take minutes. The client's context bounds each request instead. The transport keeps up to 128 idle connections per backend; Go's default of 2 would open a new TCP connection for most requests under load.

## 10. Alternatives considered

**Envoy.** Envoy has least-request balancing, ring-hash and Maglev consistent hashing, retries with `retry_on: connect-failure,reset` (only before the response starts), outlier detection, circuit breakers with `max_pending_requests` (which return 503), and DNS discovery with `STRICT_DNS`. It is the right choice for most production systems. We build our own here because:
- Scale-from-zero needs requests to be *held* while there are zero endpoints, and a load signal that includes those held requests. Envoy fails fast when a cluster has no healthy hosts and does not export "requests waiting for an endpoint" in a form the scaler can read.
- The scaler needs a small, exact JSON (`queued`, `inflight`, `waiting_for_backend`). With Envoy we would scrape and combine several stats.
- Prefix-hash needs a key derived from the JSON body (messages up to the first user turn). Envoy hashes on headers, cookies or source IP; using the body needs a Lua or Wasm filter.
- Bounded loads exist in Envoy (`hash_balance_factor`) and HAProxy (`hash-balance-factor`), so that part alone would not justify a custom router.
- This is a learning project. Each behaviour above is a few dozen lines that we can test and explain.

**nginx.** `proxy_buffering off` streams SSE, `hash $key consistent` gives consistent hashing, and `proxy_next_upstream` retries before the response starts. It lacks per-upstream bounded FIFO queues (that is nginx Plus), active health checks (Plus), DNS re-resolution of upstreams in the free version, a bounded-load hash and, again, a cold-start hold with a load endpoint.

**Gateway API Inference Extension / KServe / vLLM router.** These are LLM-aware routers on top of Envoy, with KV-cache-aware and queue-aware scheduling. They are the "real world" version of this router. They need an Envoy-based gateway and CRDs, which is too heavy for this project, and they hide the design decisions we want to make and measure ourselves.

**`httputil.ReverseProxy` instead of our own forward loop.** It streams SSE correctly (it flushes at once for `text/event-stream`). Retries could be added with a retrying `RoundTripper` under it, since a transport only sees errors before the response headers. But the per-backend slot must be held until the last body byte is copied, the backend must be chosen per attempt, and we want the time of the first body byte. With `ReverseProxy` that logic would be split across a transport, a body wrapper and `ModifyResponse`. Our forward loop is about 80 lines, and the point of no return (`WriteHeader`) is one visible line.

**client-go watch on EndpointSlices instead of DNS polling.** Faster updates and readiness information, but it needs RBAC, a client-go dependency, and more code. DNS of a headless Service already lists only ready pods, and 2s is fast enough.

**Shared state between router replicas (for example in Redis).** That would give a global view of load for least-outstanding and bounded loads. It adds a dependency and a network call per request. Local views are good enough: each replica balances its own share, and the hash ring is the same in every replica.

## 11. Testing

- Unit tests per package: config parsing, DNS discovery (fake resolver: add, remove, NXDOMAIN, transient errors), health transitions and passive ejection, limiter (bounds, FIFO order, cancellation, a cancel-vs-grant race stress test), every policy (distribution, stickiness across replicas, the load bound, spill-over, minimal remapping on scale up and down), request-key extraction.
- Proxy tests with `httptest` backends: no buffering (the test lets the backend produce one event at a time and reads it before allowing the next), cancellation reaches the backend, retries on 503 and connection refused with the body resent intact, no retry on 400, no retry after streaming started, 429 with `Retry-After`, spill-over, cold-start hold and timeout, `/internal/load` values.
- Integration test (`router/integration`): the real router handler over three `fakellm` backends with concurrent streaming load, a backend killed mid-run, queue overflow and a scale-from-zero hold.
- Everything runs with `go test -race ./...`.
