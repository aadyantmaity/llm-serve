# Router design

The router is the entry point of llm-serve. It receives OpenAI-style completion requests. It selects a llama-server replica and streams the answer to the client. It also gives load numbers to the autoscaler.

- Code: `router/` (Go module `github.com/aadyantmaity/llm-serve/router`).
- Interfaces: [docs/CONTRACT.md](../CONTRACT.md).

## 1. Architecture

```
                 +------------------------------ router -------------------------------+
  client ------> | handler -> cold-start hold -> policy.Pick -> backend queue -> forward | ----> llama-server pod A
  (SSE back) <-- |   |                                (Limiter)           (stream copy) | ----> llama-server pod B
                 |   +-- /metrics, /internal/load, /healthz                             |
                 |                                                                      |
                 |  discovery (static|DNS|EndpointSlices) --> Pool <-- health per pod   |
                 +----------------------------------------------------------------------+
                         ^ polls /internal/load of each router pod every 2s
                       scaler
```

| Package | Function |
|---|---|
| `internal/config` | Reads the settings from environment variables. Flags override them. |
| `internal/discovery` | Finds the backend addresses. It uses a static `BACKENDS` list, the A records of a headless Service (`BACKEND_DNS`) or a watch on the EndpointSlices of that Service (`DISCOVERY_MODE=endpointslices`). |
| `internal/backend` | `Backend` is one pod. `Limiter` is its slots and its FIFO queue. `Pool` is the set of backends and their health. |
| `internal/policy` | Selects a backend: `round-robin`, `least-outstanding` or `prefix-hash`. |
| `internal/proxy` | The HTTP handlers: request lifecycle, forwarding, retries, cold start and `/internal/load`. |
| `internal/metrics` | The Prometheus metrics. |
| `internal/fakellm`, `cmd/fakebackend` | A fake llama-server for tests and for overhead measurements. |

Each part has a small interface or type. Thus, tests can replace each part:

- Discovery sends a full address list to a callback. A test can call `Pool.Update` directly.
- A policy receives its candidates as a slice. A test can make backends and set their load.
- The fake backend is a normal `http.Handler`. Tests run it with `httptest`.

## 2. Request lifecycle

1. **Read the body.** The limit is 8 MiB (else 413). The router keeps the body in memory, because a retry must send it again.
2. **Parse a small part of the body.** The router reads `stream` (for metric labels) and the routing key (for `prefix-hash`). It forwards the original bytes, not a new encoding. It does not validate the request. llama-server validates it, and the router sends its 400 to the client.
3. **Hold the request during a cold start.** If no backend is healthy, the request waits. It waits until a backend is healthy or until `COLD_START_TIMEOUT` (180s) ends. During the wait, the request counts in `waiting_for_backend`. After the timeout, the client gets 503.
4. **Select a backend.** The policy selects from the healthy backends that this request did not try yet.
5. **Get a slot on that backend** (see section 4). If its queue is full, the router tries the other backends, the least loaded first. If all queues are full, the client gets **429** with `Retry-After`. If the backend leaves the routing set while the request waits, the router goes back to step 3 with this request.
6. **Forward the request.** The router sends the request with the context of the client and the backend timeouts (section 5a). It copies the status and the headers and flushes them. Then it copies the body and flushes after each read.
7. **Retry or stop.** If the attempt failed before the client got a byte, the router retries on a different backend (section 5). Else the request is complete.
8. **Release the slot** and record the metrics.

### Streaming

llama-server sends one SSE event (`data: {...}\n\n`) for each token or small group of tokens. It flushes each event. The router must not add a delay to each token:

- The router flushes the response headers immediately. Thus, the client knows that the router accepted the request before the first token.
- The router reads the backend body into a 32 KiB buffer. It writes and flushes the data from each read. A read returns when some bytes are available, so the router sends each event when it arrives. `io.Copy` does not flush. With `io.Copy`, the client gets tokens only when the 4 KiB buffer of net/http is full.
- The transport has `DisableCompression: true`. Without this setting, Go requests gzip from the backend and decompresses it. The decompressor keeps data in a buffer.
- The router does not parse the events. It copies bytes, so it works with all streaming formats.

### Cancellation

The backend request uses the request context of the client. When the client disconnects, the sequence is as follows:

1. net/http cancels the context.
2. The transport closes the backend connection.
3. llama-server detects the closed socket and stops the generation.

Thus, the slot does not generate tokens for a client that is not there. A request in a queue or in the cold-start hold also stops immediately when its client disconnects.

### A backend failure during a stream

The router cannot retry in this case (section 5). It aborts the client connection with `panic(http.ErrAbortHandler)`. `httputil.ReverseProxy` does the same. If the router ended the response normally, the chunked encoding would end correctly. Then a client could think that a partial answer is complete.

## 3. Routing policies

All policies implement this interface:

```go
type Policy interface {
    Name() string
    Pick(candidates []*backend.Backend, key string) *backend.Backend
}
```

The candidates are the healthy backends that this request did not try yet. Thus, each policy gets health filters and retry failover without more code. The "load" of a backend is the number of requests from this router that run on it or wait in its queue.

### round-robin

The router sends the requests to the backends in sequence. This policy is the baseline.

- **Good when** all requests have approximately the same cost.
- **Bad** for LLMs. One request can generate 5 tokens and the next request can generate 500. Thus, one backend can get many long requests while a different backend has no work.

### least-outstanding

The router sends each request to the backend with the lowest load. When loads are equal, the scan starts at a rotating index. Equal loads are frequent at low load, when all counts are 0. This policy is the default.

- **Good when** the cost of a request changes and is not known. This is the usual case for LLMs. A backend with long generations keeps a high count, so it gets fewer new requests.
- **Bad** for cache locality. The next turn of a chat can go to a different pod. That pod must compute the full prompt again.

### prefix-hash (consistent hashing with bounded loads)

**Goal: KV cache reuse.** llama-server keeps the KV cache of the last prompt in each slot. For the next request, it uses the longest common prefix again. Thus, the router must send all turns of a chat to the same pod. It must also send all requests with the same long system prompt to the same pod. Then the pod does not compute that prefix again. This decreases the time to first token, often by most of the prompt-processing time.

**Routing key.** The router uses the first item from this list that is available:

1. The `X-Session-ID` header. The client knows which requests are related.
2. The OpenAI `user` field.
3. For chat: the messages up to and including the first user message, cut to `PREFIX_HASH_KEY_BYTES` (512). These are the system prompt and the first question. All later turns of the chat contain these messages again, so the key does not change during the chat. A key from the full message list changes at each turn.
4. For completions: the first 512 bytes of the prompt. Requests with the same 512-byte prefix also share that part of the KV cache. Limit: a prompt shorter than 512 bytes gets a new key when it becomes longer. For stickiness, clients must send `X-Session-ID`.
5. No key: the router uses least-outstanding. If the router hashed an empty key, all these requests would go to one pod.

**Hash ring.** Each backend has 100 points ("virtual nodes") on a ring of 64-bit hashes. Each point is at `hash(addr + "#" + i)`. The router hashes the key to a point. The first backend in the clockwise direction is the "home" of the key.

- With one point for each backend, the arcs have very different lengths.
- With v points for each backend, the share of each backend changes by approximately 1/√v. For 100 points, this is ±10%.
- The router keeps the ring in a cache. It makes a new ring only when the set of candidates changes.
- The ring depends only on the **set** of backend addresses, not on their order. The router sorts the addresses, and it sorts the points by hash and then by address. Thus two router replicas that found the backends in a different order build the same ring. `TestTwoPoolsLearnInDifferentOrders` examines this with two real pools.

**Hash function.** The router uses SHA-256 and keeps the first 8 bytes. The hash must be the same in all router replicas and after each restart. If not, two router replicas send one session to two pods. Thus, `hash/maphash` is not possible, because it uses a random seed for each process. FNV is fast, but it does not distribute similar inputs (`pod#1`, `pod#2`) well. SHA-256 of 512 bytes takes approximately one microsecond, which is very small compared to inference.

**Bounded load.** This method is from Mirrokni, Thorup and Zadimoghaddam (Google, 2016). With plain consistent hashing, a hot key goes to one pod at all loads. A hot key is, for example, a very active session or a system prompt that all users share. With bounded loads, a backend can accept the request only if its load is less than this capacity:

```
capacity = ceil(c × (total load + 1) / n)        c = PREFIX_HASH_LOAD_FACTOR = 1.25
```

If the home backend is at capacity, the router continues clockwise to the next backend. The `+1` counts the new request. The sum of the capacities is equal to or more than the total load, so one backend always has space. The properties are:

- No backend gets more than 25% above the average load.
- A key leaves its home only while the home has too much load. Then it goes to a stable second backend (the next backend on the ring). That backend soon has a warm cache too.
- c sets the balance between load and cache hits. If c = 1, the policy is plain least-loaded (no locality). If c = ∞, the policy is plain consistent hashing (no balance). The value 1.25 is the example value from the paper. Adjust it with the benchmarks.

**Minimal remapping.** When the router adds a backend, only the keys on the arcs of its new points move. This is approximately 1/n of all keys, and all of them move to the new backend. When the router removes a backend, only the keys of that backend move. With `hash(key) % n`, almost all keys move at each scale event, and the warm caches become useless. The unit tests examine both directions.

- **Good when** requests share prefixes. Examples are multi-turn chat, agents that send a long context again, and a long common system prompt.
- **Bad when** requests share no keys. Then the balance is a little worse than least-outstanding. Also, clients must send a key for short prompts.

**Limit.** The load is the local view of one router replica. With many router replicas, each replica balances only its own requests. The hash ring is the same in all replicas, so the home of a key is the same in all replicas. But the bounded-load capacity is also local. Each router compares the load that **it** sent to a backend with the average of **its** loads. Thus a backend can get more than 1.25 times the average of the total load, and two routers can move the same hot key to different second backends. Section 7a gives the details.

## 4. Queueing model

Each backend has a `Limiter` with these limits:

- `MAX_INFLIGHT_PER_BACKEND` slots (default 4). Set this value equal to `--parallel` of llama-server.
- A FIFO queue of `MAX_QUEUE_PER_BACKEND` entries (default 16).

The `Limiter` operates as follows:

- If a slot is free and no request waits, a new request runs immediately.
- Else, the request goes to the end of the queue. At `Release`, the slot goes directly to the oldest request in the queue.
- Each waiting request has its own channel in a `container/list`, so the order is strictly FIFO. With a channel semaphore or `sync.Cond`, the order is not defined. Then one request can wait much longer than the others.
- If the queue is full, `Acquire` immediately returns `ErrQueueFull`. The router then tries the other backends, the least loaded first.
- If all backends are full, the client gets **429** with `Retry-After` (`RETRY_AFTER`, default 1s). Thus, 429 always means "all backends are full".
- If the client of a waiting request disconnects, the request leaves the queue. Sometimes `Release` gives a slot to that request at the same time. Then the request gives the slot to the next request, so no slot is lost. A stress test with `-race` examines this case.

**A backend that leaves the routing set.** A backend leaves the routing set when the router ejects it, when it becomes unhealthy, or when discovery removes it. Then the pool calls `Limiter.Close`:

- `Close` wakes all requests in the queue with `ErrBackendGone`.
- After `Close`, `Acquire` returns `ErrBackendGone` immediately. The backend gets no new requests.
- Requests that have a slot continue. They call `Release` normally.
- When the backend becomes healthy again, the pool calls `Limiter.Open`.

A request that gets `ErrBackendGone` sent no bytes to the backend. Thus, the router routes it again through the policy. It goes to a healthy backend, or to the cold-start hold if no backend is healthy. This is not a failed attempt, and it does not use a retry. The metric `router_rerouted_total` counts these requests.

**The race between `Release` and `Close`.** Each queued request has a `waiter` with a channel and an error field. `Release` sets the error to nil and closes the channel: the request now has a slot. `Close` sets the error to `ErrBackendGone` and closes the channel: the request has no slot. Both functions change the waiter under the limiter lock. If the client disconnects at the same time, the request reads the error field. It gives the slot to the next request only if `Release` woke it. A stress test with `-race` runs `Close`, `Open`, `Release` and cancellations at the same time and finds no lost slot.

**Moving queued requests to idle backends.** A request joins the queue of one backend when it arrives. Without help, it stays there, also when a new backend becomes healthy and is idle. Thus `Pool.RunRebalance` calls `Pool.Rebalance` each `REBALANCE_INTERVAL` (default 100 ms, 0 turns it off):

- For each healthy backend, `Limiter.reserve` takes a free slot if the limiter is open, a slot is free and no request waits there.
- `Limiter.handOff` gives that slot to the oldest request in the longest queue. The waiter wakes with `err = nil` and `slot` = the new limiter.
- If no request waits anywhere, the pool frees the reserved slot with `Release`.
- `Backend.Acquire` returns the backend that gave the slot. The proxy sends the request there and calls `Release` on it.
- The pool locks one limiter at a time, never two. Thus no lock-order problem can occur.
- If the client disconnects at the moment of the move, the request frees the slot on the new backend (`w.slot.Release()`). A test covers this case.

`router_queue_moves_total` counts the moves. Measured reason: on GKE, 32 requests stayed in the queue of the first pod while 2 new pods were almost idle ([results/gke-2routers-limit2](../../results/gke-2routers-limit2/README.md)).

**Lock order.** The pool changes the health of a backend and opens or closes its limiter in one critical section. Thus, the routing set and the limiter state agree. The lock order is: first the pool lock, then the limiter lock. The limiter never takes the pool lock.

**The limits are for each router.** `MAX_INFLIGHT_PER_BACKEND` and `MAX_QUEUE_PER_BACKEND` limit the requests of **one router** on one backend. With N routers, one backend can get up to N × `MAX_INFLIGHT_PER_BACKEND` requests at the same time. Section 7a gives the effect and the recommended setting.

**Why does the router have a queue?** llama-server has `--parallel` slots and an internal queue with no limit. If the router sent all requests to llama-server, it could not do these things:

- See the waiting requests. The scaler needs that number.
- Move waiting requests to a different backend.
- Refuse requests early.

**Why 429 and not a queue with no limit?** The hardware sets the maximum throughput. When requests arrive faster than that, a queue with no limit does not serve more requests. It only makes each request wait longer. Then clients stop at their timeout, and the work for those requests is lost. A queue with a limit keeps the latency of accepted requests in a known range. A fast 429 tells clients to send fewer requests. Also, the queue depth is the scaling signal. The scaler adds replicas when `queued` increases, so 429 responses do not continue for a long time. With 4 slots and 16 queue entries, a request in the queue waits for approximately 4 generation times at most.

## 5. Retries

The router retries an attempt on a different backend only when all of these conditions are true:

1. The attempt failed **before the client got a byte**. Failures of this type are connection refused, connection reset and a backend timeout before the first byte (section 5a). A 502 or a 503 from the backend is also of this type. llama-server sends 503 while it loads the model.
2. The client is connected.
3. A healthy backend is available that this request did not try.
4. The router made fewer than `MAX_RETRIES` (2) retries.

**Why is a retry safe?** A completion has no side effects. If the router runs a prompt two times, the only cost is compute. Usually, the failed attempt did little work before the failure. Thus, the router does not need idempotency keys, as a payment API does.

**Why no retry after the response starts?** After the status line and some tokens go to the client, a second attempt makes a different answer, because sampling is random. The client then gets the start of one answer and a second answer after it. Thus, the router never retries after the first byte. If the backend fails, the router aborts the client connection (section 2).

Other rules:

- The router sends a 4xx or a 500 from the backend to the client without a retry. These errors are about the request, or they come from a bug that occurs again.
- A connection error or a timeout before the first byte also removes the backend from the routing set immediately (passive ejection). The requests in its queue then go to other backends (section 4).
- If the failed backend was the last healthy backend, the retry waits in the cold-start hold until a backend is healthy.
- For a non-streamed request, llama-server sends the headers only after the full generation. Thus, a backend failure or a request timeout during the generation occurs before the first byte. The router ejects the backend and retries the full request on a different backend. The client gets one complete answer, but the compute of the first attempt is lost.

## 5a. Backend timeouts

Without backend timeouts, a model server that accepts a request and then sends nothing keeps that request until the client stops. Each attempt has its own context. The context has the client context as its parent and adds these timeouts:

| Timeout | Env | Default | Applies to | Measures |
|---|---|---|---|---|
| Connect | `BACKEND_CONNECT_TIMEOUT` | `2s` | All requests | The TCP connect to the backend. |
| First byte | `BACKEND_FIRST_BYTE_TIMEOUT` | `30s` | Streamed requests | The time from the start of the attempt to the response headers. |
| Request | `BACKEND_REQUEST_TIMEOUT` | `300s` | Non-streamed requests | The full attempt, from the start to the last body byte. |
| Stream idle | `BACKEND_STREAM_IDLE_TIMEOUT` | `30s` | Streamed requests | The longest time between two reads of the body, after the headers. |

The value 0 turns off the first-byte, request and stream-idle timeouts.

**Why two types of requests?**

- For a stream, llama-server sends the response headers before it processes the prompt. Thus, the first-byte timeout can be short. After the headers, the stream-idle timeout measures each gap. The first gap is the prompt processing (the time to the first token). The other gaps are between tokens.
- For a non-streamed request, llama-server sends the headers only after the full generation. A short header timeout would stop correct long generations. Thus, the router uses one longer timeout for the full attempt.

**What a timeout does.**

| When | Result |
|---|---|
| Before the first byte to the client | The attempt fails with the reason `timeout_first_byte` or `timeout_request`. The router ejects the backend (passive ejection) and retries on a different backend with the rules of section 5. |
| After the first byte to the client | The router aborts the client connection. This is the same as a backend that stops during a stream. The router does not retry. |

**How the router knows the cause.** A timeout cancels the attempt context with `context.WithCancelCause`. The cause is a `timeoutError` with the timeout kind. A client disconnect cancels the same context, but without this cause. Thus, the router counts a timeout only when the backend was too slow, not when the client left.

**Why eject on a timeout?** A backend that hangs for one request usually hangs for all requests. Its `/health` can still return 200. For example, the HTTP threads of llama-server can answer while the inference loop does not move. Then the active check never removes the backend. Passive ejection removes it, and the requests in its queue go to other backends. If the backend is correct, the next good probe adds it again within 1s.

The metric `router_backend_timeouts_total{kind}` counts the timeouts. The kinds are `connect`, `first_byte`, `request` and `stream_idle`.

## 6. Discovery and health

**Discovery** sends the full address list each time the list changes. The pool makes its set equal to the list. Backends that stay in the list keep their queue and their health state.

The router needs the pod list. Per-pod queues, per-pod health and hashing to one pod are not possible behind one kube-proxy IP. Thus the backends are the pods of a headless Service (`clusterIP: None`). There are three sources. All three call the same `Pool.Update`. Thus health checks, ejection and the queue moves do not change with the source.

- `BACKENDS`: a static list, for docker compose and tests.
- `DISCOVERY_MODE=dns` (the default) with `BACKEND_DNS`: the router resolves the headless Service each 2s.
  - A headless Service returns one A record for each ready pod. A normal Service returns one virtual IP.
  - DNS polling needs no RBAC and no client-go.
  - "No such host" means zero ready pods (scale to zero). Then the list becomes empty.
  - For all other DNS errors, the router keeps the last list. A DNS error gives no information about the pods.
  - DNS caches add delay. On GKE, NodeLocal DNSCache keeps an answer for up to 30s. In the GKE failure test, a replacement pod was Ready approximately 4s after the kill. But it joined the router only 27 to 32s after the kill (`results/gke/README.md`).
- `DISCOVERY_MODE=endpointslices` with `BACKEND_SERVICE`, `POD_NAMESPACE` and `BACKEND_PORT_NAME`: the router watches the EndpointSlices of the headless Service with a client-go informer. Kubernetes uses this mode (`deploy/base/router.yaml`).
  - The informer lists and watches only the router namespace, with the label selector `kubernetes.io/service-name=<BACKEND_SERVICE>`.
  - On each add, update or delete of a slice, the router makes the full list again from the informer cache. When the list changes, it calls `Pool.Update`.
  - An endpoint is a backend only when `conditions.ready` is true or not set. The API docs say: interpret a nil `ready` as ready.
  - A terminating endpoint is never a backend, also when `ready` is true. (`ready` is true on a terminating pod only when the Service has `publishNotReadyAddresses`.)
  - The port is the slice port with the name `BACKEND_PORT_NAME` (`http`). A slice without that port gives no backends.
  - The router merges all slices of the Service. A Service can have more than one slice.
  - The router uses the first address of each endpoint. It skips FQDN slices.
  - **Fallback to DNS.** If `BACKEND_DNS` is also set, the router uses DNS polling in two cases. First: at startup, the router is not in a cluster (no in-cluster config). Second: the first list does not succeed in 30s, for example because a RBAC rule is missing. Without `BACKEND_DNS`, the router waits for the watch.
  - The router needs RBAC: `get`, `list` and `watch` on `discovery.k8s.io` `endpointslices`, in its namespace only (`deploy/base/router-rbac.yaml`).

**Health checks.** One goroutine for each backend sends `GET /health` each `HEALTH_CHECK_INTERVAL` (1s). The timeout is `HEALTH_CHECK_TIMEOUT` (1s).

| Event | Result |
|---|---|
| The router finds a new backend. | The backend is **unhealthy** at the start. The router sends a probe immediately. The backend joins after its first 200. |
| 2 probes in sequence fail on a healthy backend. | The backend leaves the routing set. One slow probe on a busy pod must not remove capacity when the load is high. |
| A real request gets a connection error or a timeout before the first byte (passive ejection). | The backend leaves the routing set immediately. It joins again after its next good probe. |

When a backend leaves the routing set, the requests in its queue go to other backends (section 4).

The pool tells the waiting requests about health changes. To do this, it closes the current channel and makes a new channel. This action wakes all requests in the cold-start hold at the same time. A channel works in a `select` with the request context. `sync.Cond` does not.

## 7. Cold start and `/internal/load`

When there are zero healthy backends, the router holds each request and does not fail it. This occurs after a scale to zero, or when all pods load the model. The sequence is as follows:

1. The held request counts in `waiting_for_backend`.
2. The scaler sees `waiting_for_backend > 0` and scales from 0 to 1.
3. The `/health` of the new pod returns 200.
4. All held requests continue.

If no backend is healthy after `COLD_START_TIMEOUT` (180s), the held request gets 503.

`GET /internal/load` returns:

```json
{"queued": 3, "inflight": 4, "waiting_for_backend": 0, "healthy_backends": 2, "total_backends": 2}
```

| Field | Meaning in this implementation |
|---|---|
| `queued` | The number of requests in the per-backend FIFO queues of this router. The sum includes all discovered backends, healthy or not. |
| `inflight` | The number of requests that have a slot. The router sent these requests to a model server, and they are not complete. This number includes streams that the router copies now. |
| `waiting_for_backend` | The number of requests in the cold-start hold (zero healthy backends). `queued` and `inflight` do not include them. |
| `healthy_backends` | The number of backends in the routing set: the last probe was good and the router did not eject the backend. |
| `total_backends` | The number of backends that discovery returns now, healthy or not. |

All counts are for **this router only**. With several routers, the scaler reads each router and adds `queued`, `inflight` and `waiting_for_backend`. `healthy_backends` and `total_backends` are the view of this router of the shared pods. The scaler uses the maximum of these two fields, not the sum.

These requests are not in the counts:

- Requests that send their body to the router at that time.
- Requests that run on a backend that discovery removed. This occurs only during a scale-down, when the numbers become lower anyway.

`GET /healthz` shows the liveness of the router process. It always returns 200. It must not depend on the backends. With zero model servers, the router must stay up to hold requests and to report `waiting_for_backend`.

## 7a. Several router replicas

The GKE overlay runs 2 router replicas. kind and docker compose run 1. Each replica is independent: it has its own discovery, its own health checks, its own queues and its own `/internal/load`. The replicas do not talk to each other.

| Item | Behavior with N routers | Correct? |
|---|---|---|
| Discovery and health | Each router finds and probes the pods itself. Each pod gets N probes each second. | Yes. A pod can be healthy in one router a moment before the other. |
| `prefix-hash` home | The ring is the same in all routers (section 3). A key has the same home in all routers. | Yes, while the routers see the same set of healthy backends. During a change of the set, the routers can disagree for one health interval or one discovery refresh. |
| Bounded-load capacity | Each router uses its own loads. | Approximate. See below. |
| Slots and queues | Each router has `MAX_INFLIGHT_PER_BACKEND` slots and `MAX_QUEUE_PER_BACKEND` queue entries for each backend. | Approximate. See below. |
| 429 | A router returns 429 when **its** queues are full. | Approximate. The total queue capacity is N × the configured value. |
| `/internal/load` | Each router reports its own requests. The scaler adds the counts of all routers. | Yes. See [scaler.md](scaler.md#several-router-replicas). |
| Metrics | Each router has its own series. Prometheus scrapes each router pod through `router-headless`. The `instance` label shows the router. | Yes, if queries use `sum()` over the routers. For `router_backend_healthy`, use `max by (backend)`. |

**The per-router limits: a known tradeoff.** With N routers, a backend can get up to N × `MAX_INFLIGHT_PER_BACKEND` requests. With 2 routers and the default of 4, this is 8 requests on a model server with 4 slots. llama-server runs 4 of them and keeps the others in its own queue, which has no limit. The effects:

- The extra requests wait inside llama-server. The router cannot move them to a different backend, and it does not count them as `queued`. Their TTFT includes this wait.
- The scaler signal stays correct. The scaler adds `inflight` and `queued` of all routers. A request that waits inside llama-server counts as `inflight` in its router. Thus the demand is the same as with one router, and the scaler adds replicas at the same demand.
- 429 starts later: at N × (`MAX_INFLIGHT_PER_BACKEND` + `MAX_QUEUE_PER_BACKEND`) requests for each backend, not at 1 ×.

The code keeps the limits for each router. It does not divide them by N automatically, because:

- kube-proxy balances **connections**, not requests. A client with keep-alive connections (for example, one gateway or one k6 process) can send most of its requests to one router. With a divided limit, that router uses only 1/N of the slots of each pod, and it returns 429 while slots are free.
- N changes during a rolling update of the router (a surge pod), and when a router stops. A divided limit is then wrong.
- The scaler, which decides the capacity, already sees the full demand.

**Measured on GKE.** With 2 routers and 4 for each router, a waiting request hit the 30 s first-byte timeout, the router ejected a good pod, and 4 requests got 502 ([results/gke-2routers](../../results/gke-2routers/README.md)). A request that waits inside llama-server looks like a dead backend.

**The setting.** The GKE overlay (2 routers) sets `MAX_INFLIGHT_PER_BACKEND` to `--parallel / N` = 2. `MAX_QUEUE_PER_BACKEND` stays 16: the queue is in the router, where requests can still move. The base (1 router) keeps 4. If you change the router replicas, change this value too.

## 8. Metrics

| Metric | Type | Labels | Purpose |
|---|---|---|---|
| `router_requests_total` | counter | `status`, `policy`, `backend` | Throughput and error rate for each backend. `status="499"` means that the client disconnected first (nginx convention). Thus, cancellations do not count as errors. |
| `router_request_duration_seconds` | histogram | `policy`, `stream` | End-to-end latency. It includes the queue wait and the cold-start wait. |
| `router_time_to_first_byte_seconds` | histogram | `policy`, `stream` | For streams, this is the time to first token: queue wait plus prompt processing. Chat users feel this latency. `prefix-hash` must make it better. |
| `router_queue_wait_seconds` | histogram | | The time in the queue. It shows the difference between "the model is slow" and "we need more replicas". |
| `router_requests_in_progress` | gauge | | The number of requests in the router at all stages. |
| `router_backend_inflight_requests` | gauge | `backend` | The slots in use for each backend. |
| `router_backend_queue_depth` | gauge | `backend` | The queue length for each backend. This is the scaling signal. |
| `router_backend_healthy` | gauge | `backend` | 1 if the backend is in the routing set. |
| `router_waiting_for_backend` | gauge | | The number of requests in the cold-start hold. |
| `router_retries_total` | counter | `reason` | `connect`, `status_502`, `status_503`, `timeout_first_byte`, `timeout_request`. |
| `router_backend_timeouts_total` | counter | `kind` | Backend timeouts: `connect`, `first_byte`, `request`, `stream_idle` (section 5a). |
| `router_rerouted_total` | counter | | Queued requests that the router routed again, because their backend left the routing set (section 4). |
| `router_queue_moves_total` | counter | | Queued requests that moved to a backend with a free slot and no queue (section 4). |
| `router_rejected_total` | counter | `reason` | `queue_full` (429) and `cold_start_timeout` (503). |

**Buckets.** The default Prometheus buckets (5ms to 10s) are for web APIs. A completion from a 0.5B model on a CPU takes from approximately 100ms (a few tokens) to more than one minute. Hundreds of tokens, or a queue wait, take that long. A cold-start hold can continue for 180s. Thus, the router uses these buckets:

| Histogram | Buckets (seconds) |
|---|---|
| Duration | 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120, 180, 300 |
| Time to first byte | 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 180 (more buckets at the low end, where cache hits show) |
| Queue wait | 0.001 to 60 |

Each bucket is approximately two times the previous bucket. Thus, the relative error of a quantile estimate is almost the same at all scales. 12 or 13 buckets keep the number of series small.

**Per-backend gauges.** A custom collector reads them from the limiters and the pool at each scrape. If the router updated gauges at each change, the gauges would be a second copy of the state. That copy can become incorrect, and removed backends would leave old series.

**Private registry.** The server owns the registry for its metrics. It does not use the global registry. Thus, tests can make many routers without "duplicate registration" panics.

The `backend` label contains pod addresses. The number of values is equal to the number of pods, which is small.

The router does not add a label for its own name. Prometheus adds the `instance` label (the pod IP and port) when it scrapes each router pod (section 7a).

## 9. Configuration

The router reads environment variables. Flags override them (see `router -h`).

| Env | Flag | Default | Meaning |
|---|---|---|---|
| `LISTEN_ADDR` | `-listen` | `:8000` | The address for the API, `/metrics`, `/healthz` and `/internal/load`. |
| `BACKENDS` | `-backends` | | A static list: `http://a:8080,http://b:8080`. |
| `BACKEND_DNS` | `-backend-dns` | | The `host:port` of a headless Service. Set only one of `BACKENDS` and `BACKEND_DNS`. In `endpointslices` mode, it is optional and it is the fallback. |
| `DNS_REFRESH_INTERVAL` | `-dns-interval` | `2s` | |
| `DISCOVERY_MODE` | `-discovery-mode` | `dns` | `dns` or `endpointslices`. It applies only when `BACKENDS` is not set. |
| `BACKEND_SERVICE` | `-backend-service` | | The headless Service of the backends. `endpointslices` mode needs it. |
| `BACKEND_PORT_NAME` | `-backend-port-name` | `http` | The name of the Service port. An empty name (flag only) selects an unnamed port. |
| `POD_NAMESPACE` | `-namespace` | | The namespace of the Service. `endpointslices` mode needs it. Set it with the downward API (`metadata.namespace`). |
| `ROUTING_POLICY` | `-policy` | `least-outstanding` | `round-robin`, `least-outstanding` or `prefix-hash`. |
| `MAX_INFLIGHT_PER_BACKEND` | `-max-inflight` | `4` | Make it equal to `--parallel` of llama-server. |
| `MAX_QUEUE_PER_BACKEND` | `-max-queue` | `16` | |
| `REBALANCE_INTERVAL` | `-rebalance-interval` | `100ms` | How often queued requests move to idle backends. `0` turns it off. |
| `RETRY_AFTER` | `-retry-after` | `1s` | The `Retry-After` value on 429. |
| `COLD_START_TIMEOUT` | `-cold-start-timeout` | `180s` | Also accepts seconds as a number (`180`). |
| `HEALTH_CHECK_INTERVAL` | `-health-interval` | `1s` | |
| `HEALTH_CHECK_TIMEOUT` | `-health-timeout` | `1s` | |
| `MAX_RETRIES` | `-max-retries` | `2` | |
| `BACKEND_CONNECT_TIMEOUT` | `-connect-timeout` | `2s` | The TCP connect timeout. It must be more than 0. |
| `BACKEND_FIRST_BYTE_TIMEOUT` | `-first-byte-timeout` | `30s` | Streams: the time to the response headers. 0 turns it off. |
| `BACKEND_REQUEST_TIMEOUT` | `-request-timeout` | `300s` | Non-streamed requests: the full attempt. 0 turns it off. |
| `BACKEND_STREAM_IDLE_TIMEOUT` | `-stream-idle-timeout` | `30s` | Streams: the longest time with no bytes. 0 turns it off. |
| `PREFIX_HASH_KEY_BYTES` | `-prefix-bytes` | `512` | |
| `PREFIX_HASH_LOAD_FACTOR` | `-load-factor` | `1.25` | The value c of bounded loads. |
| `SHUTDOWN_TIMEOUT` | `-shutdown-timeout` | `30s` | The grace period on SIGTERM. Set the `terminationGracePeriodSeconds` of the pod to a higher value. |

Durations use Go syntax (`500ms`, `3m`). If a value is incorrect, the router stops at startup. It does not use a default value without a message.

**Graceful shutdown.** On SIGTERM, the server stops accepting connections. It waits for the running requests, including streams, for a maximum of `SHUTDOWN_TIMEOUT`. Discovery and health checks continue during this time, so a retry uses a correct backend set.

**Timeouts.**

- `ReadHeaderTimeout` is 10s. It gives protection against clients that send headers slowly.
- There is no `WriteTimeout` and no transport `ResponseHeaderTimeout`. These timeouts apply to all requests in the same way. A non-streamed completion sends its headers only at the end of generation, which can take minutes. The router sets the backend timeouts for each attempt instead (section 5a).
- The transport keeps a maximum of 128 idle connections for each backend. With the Go default of 2, the router opens a new TCP connection for most requests at high load.

## 10. Alternatives

**Envoy.** Envoy has least-request balancing, ring-hash and Maglev hashing, and `hash_balance_factor` (bounded loads). It also has retries before the response starts, outlier detection, circuit breakers and `STRICT_DNS` discovery. For most production systems, Envoy is the correct choice. We use our own router here for these reasons:

- Scale from zero needs the router to *hold* requests while there are zero endpoints. It also needs a load signal that includes these held requests. Envoy fails immediately when a cluster has no healthy hosts. It does not give a count of "requests that wait for an endpoint" in a form that the scaler can read.
- The scaler needs a small, exact JSON (`queued`, `inflight`, `waiting_for_backend`). With Envoy, the scaler must scrape and combine many stats.
- Prefix-hash needs a key from the JSON body (the messages up to the first user turn). Envoy hashes on headers, cookies or source IP. A key from the body needs a Lua or Wasm filter.
- This is a learning project. Each function in this document is a small amount of code that we can test and explain.

**nginx.** nginx has `proxy_buffering off` for SSE, `hash $key consistent` for consistent hashing and `proxy_next_upstream` for retries before the response starts. The free version does not have these functions:

- Per-upstream FIFO queues with a limit (nginx Plus only).
- Active health checks (nginx Plus only).
- DNS resolution of upstreams at an interval.
- A bounded-load hash.
- A cold-start hold with a load endpoint.

**Gateway API Inference Extension, KServe, vLLM router.** These are LLM routers on Envoy. They have KV-cache-aware and queue-aware scheduling. They are the production version of this router. They need an Envoy gateway and CRDs, which is too much for this project. Also, they hide the design decisions that we want to make and measure.

**`httputil.ReverseProxy`.** It streams SSE correctly, because it flushes immediately for `text/event-stream`. A retry `RoundTripper` below it can do retries, because a transport sees only the errors before the response headers. But the router must also do these things:

- Keep the backend slot until it copies the last byte of the body.
- Select the backend for each attempt.
- Record the time of the first body byte.

With `ReverseProxy`, this logic goes into a transport, a body wrapper and `ModifyResponse`. Our forward loop has approximately 80 lines, and the point of no return (`WriteHeader`) is one line.

**DNS polling only (the first design).** DNS polling needs no RBAC, no client-go and less code. The DNS of a headless Service contains only ready pods. We expected that a 2s poll is sufficiently fast. On GKE, NodeLocal DNSCache made the answers up to 30s old. Thus Kubernetes now uses the EndpointSlice watch. DNS stays the default for other setups, and it is the fallback. The cost of the watch: a RBAC Role, a large dependency (client-go) and a larger router binary.

**The Endpoints API (core/v1) in place of EndpointSlices.** The Endpoints API is deprecated. EndpointSlices also give the `terminating` condition.

**A watch on Pods.** The router must then apply the Service selector and read the pod readiness itself. The EndpointSlice controller does this work already.

**Shared state between router replicas (for example, in Redis).** Shared state gives a global view of the load for least-outstanding and bounded loads. But it adds a dependency and a network call for each request. A local view is sufficient: each replica balances its own share, and the hash ring is the same in all replicas.

## 11. Tests

| Level | What the tests examine |
|---|---|
| Unit tests | Config parsing, including `DISCOVERY_MODE`. DNS discovery with a fake resolver (add, remove, NXDOMAIN, temporary errors). The EndpointSlice mapping: ready, `ready` not set, not ready, terminating, terminating and ready, more than one slice, ports by name, unnamed ports, IPv6 and FQDN. The EndpointSlice watch with the client-go fake clientset: the first list, the label and namespace filters, scale up, a pod that becomes ready, a pod that terminates, scale to zero, and the fallback when the list is forbidden. Health changes and passive ejection. The limiter: limits, FIFO order, cancellation, `Close` and `Open`, and stress tests of cancel against grant and of `Close` against `Release`. Ejection and removal wake the queued requests. All policies: distribution, stickiness across replicas, the load bound, the second-choice backend and minimal remapping. The same home for each key when the candidates come in a different order, and when two pools find the backends in a different order. Routing-key extraction. |
| Proxy tests (`httptest` backends) | No buffering: the backend makes one event at a time, and the test reads each event before it lets the backend make the next. Cancellation gets to the backend. Retries on 503 and on connection refused, with the same body. No retry on 400. No retry after the stream starts. 429 with `Retry-After`. The move to a different backend when a queue is full. Cold-start hold and timeout. `/internal/load` values. A backend that hangs: the first-byte timeout and the request timeout, then a retry on a different backend. A stream that stops after 2 tokens: abort after the stream-idle timeout, with no retry. Queued requests on an ejected backend: they complete on a different backend, or wait in the cold-start hold until a new backend appears. |
| Integration test (`router/integration`) | The real router handler and three `fakellm` backends. Concurrent streams. A backend that stops during the run. A backend that hangs under load (it accepts requests, sends nothing and still passes `/health`): all 24 streams complete, and no slot is lost. Queue overflow. A hold during scale from zero. Client cancellation. |

All tests run with `go test -race ./...`.
