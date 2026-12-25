# Scaler design

The scaler is a small Go program in `scaler/`. Its module is `github.com/aadyantmaity/llm-serve/scaler`.

Each 2 seconds, the scaler does these steps:

1. It reads the load from `GET /internal/load` of each router replica, and adds the counts (see [Several router replicas](#several-router-replicas)).
2. It calculates the number of `llama-server` replicas that are necessary.
3. It sets `spec.replicas` of the `llama-server` Deployment through the scale subresource.

The scaler can decrease the replicas to zero. It can also increase them from zero.

```
             GET /internal/load             GetScale / UpdateScale
  router  <----------------------  scaler  ----------------------->  API server
  pod 1     {"queued", "inflight",  (:9090      deployments/scale      (llama-server
  router  <-  "waiting_for_backend", /metrics)                          Deployment)
  pod 2       "healthy_backends"}      |
  (:8000)                              |  list endpointslices
                                       +----------------------->  API server
                                          (router-headless)
```

## Terms

| Term | Meaning |
|---|---|
| demand | `queued + inflight + waiting_for_backend`, added over all routers that answered |
| partial sample | A sample in which some routers did not answer. Its demand is a lower bound. |
| target | `TARGET_PER_REPLICA`: the demand that one replica must carry |
| scale-up | an increase of `spec.replicas` |
| scale-down | a decrease of `spec.replicas` |
| tick | one cycle of the control loop (each `POLL_INTERVAL`) |
| window | a period of recent samples that a rule examines |
| hold | a decision to keep the replica count the same |
| flapping | a replica count that increases and decreases again and again |

## Code layout

| Package | Function | I/O |
|---|---|---|
| `internal/policy` | `Decide()`: the full algorithm, as a pure function | none, and no clock |
| `internal/load` | HTTP poller for `/internal/load`: one URL (`Poller`), or all routers and their sum (`MultiPoller`, `Sum`) | HTTP |
| `internal/kube` | read and write the replicas through `deployments/scale`; list the router pods from EndpointSlices (`RouterLister`); make the clientset | Kubernetes API |
| `internal/controller` | the loop: read replicas, poll, decide, apply; sample history; metrics; logs | through interfaces |
| `cmd/scaler` | env configuration, wiring, `/metrics`, signals | |
| `cmd/fakeload` | test helper: an `/internal/load` endpoint with values that you set. A list of addresses gives one fake router for each address. | |
| `e2e/kind.sh` | end-to-end test in kind | |

The decision is the most important part. Thus, it is a separate pure function.
`Decide` gets "now" as an argument. It does not sleep, and it does not call other services.
Thus, a test can describe 10 minutes of load in a few lines.
The test then runs in microseconds.

## Signal: queue depth and in-flight requests, not CPU

The scaler uses demand from the router as its signal. It does not use CPU.

CPU is not a good signal for this workload:

- llama.cpp inference is CPU-bound. It uses all its threads for each token.
- Thus, a replica with one request already shows CPU near its limit.
- CPU is approximately the same at 2 concurrent requests and at 20 concurrent requests.
- CPU shows that "the replica is busy". It does not show that "users wait".
- An HPA on CPU increases the replicas at the first request, or never. The threshold decides which.

Queue depth is the signal that users feel.
Each `llama-server` replica has a fixed number of parallel slots (`--parallel 4`, see `model-server.md`).
A replica processes a maximum of 4 requests at the same time.
Request 5 waits in a queue, and its latency increases with the queue length.
Thus, "demand per replica above 4" means "requests wait in a queue". At that point, we need one more replica.
For this reason, the default of `TARGET_PER_REPLICA` is the slot count.

The router is the correct place for this measurement.
The router sees each request. With several routers, each router sees its own requests, and the scaler adds them. This includes the requests that it keeps because no backend exists (`waiting_for_backend`).
A metric from a pod cannot show these requests.

## The algorithm

`policy.Decide(Input, Config) Decision` applies these rules in sequence. The first rule that applies gives the result.
Each result has a `reason` string. The scaler writes the reason to the log and counts it in `scaler_decisions_total{reason}`.

| # | Condition | Result | Reason |
|---|---|---|---|
| 1 | There are no samples (the poll failed, or the scaler started again) | hold | `no_data` |
| 2 | The spec is not in the range `[MIN_REPLICAS, MAX_REPLICAS]` | the nearest limit | `below_min` / `above_max` |
| 3 | The spec is 0 and the latest sample has demand | **1, immediately** | `cold_start` |
| 3b | The spec is 0 and there is no demand | hold | `idle_at_zero` |
| 4 | Demand > target × replicas in **all** samples of the last `SCALE_UP_WINDOW`, and the window started after the last scale-up | `ceil(minimum demand in window / target)`, with a maximum of `+MAX_SCALE_UP_STEP` and `MAX_REPLICAS` | `high_load` |
| 4b | Rule 4 applies, but some replicas are not healthy and the last scale-up was less than `STARTUP_GRACE` ago | hold | `pods_starting` |
| 4c | Rule 4 applies, but the spec is already `MAX_REPLICAS` | hold | `at_max` |
| 4d | Rule 4 does not apply, and the latest sample is partial (some routers did not answer) | hold | `partial_data` |
| 5 | `MIN_REPLICAS` is 0 and demand was 0 for all of `IDLE_TO_ZERO`, with no partial sample | 0 | `idle_to_zero` |
| 6 | Demand ≤ target × (replicas − 1) for all of `SCALE_DOWN_COOLDOWN` with no partial sample, no scale event in that time, and replicas > max(MIN, 1) | replicas − 1 | `low_load` |
| 7 | No other rule applies | hold | `steady` |

A rule that examines a window also requires a sample history that is as long as the window.
For example, a scaler that started 5 seconds ago does not know the load of 60 seconds ago.
Thus, it must not think that the last 60 seconds were idle.

### Defaults

| Env var | Default | Reason |
|---|---|---|
| `ROUTER_SERVICE` | not set | The headless Service of the routers (`router-headless` in `deploy/base`). When it is set, the scaler polls each router pod of this Service in `NAMESPACE` (multi-router mode). |
| `ROUTER_PORT_NAME` | `http` | The name of the Service port that serves `/internal/load`. Only for the multi-router mode. |
| `ROUTER_LOAD_URL` | `http://router.llm-serve.svc.cluster.local:8000/internal/load` | The single-URL mode, when `ROUTER_SERVICE` is not set. For docker compose, the kind e2e test and local runs. If you set both variables, the scaler stops with an error. |
| `POLL_INTERVAL` | `2s` | It is the same as the DNS refresh of the router. It is fast enough for a cold start. |
| `POLL_TIMEOUT` | `1s` | It must be less than the interval. Thus, a router that does not answer costs only one tick. The scaler polls all routers at the same time, so the timeout applies once for each tick, not once for each router. |
| `MIN_REPLICAS` | `0` | Scale-to-zero is the default, because an idle model replica costs money. |
| `MAX_REPLICAS` | `4` | This is the cost limit for a small CPU node pool. |
| `TARGET_PER_REPLICA` | `4` | This is the number of `--parallel` slots in llama-server. |
| `MAX_SCALE_UP_STEP` | `2` | It limits the overshoot after a burst. The scaler measures again after each step. |
| `SCALE_UP_WINDOW` | `10s` | It ignores single spikes. The scaler still reacts in approximately 10 seconds. |
| `SCALE_DOWN_COOLDOWN` | `60s` | A removed replica costs a cold start if we need it again. Thus, scale-down is slow. |
| `IDLE_TO_ZERO` | `5m` | After 1 → 0, the next user waits for a full cold start. Thus, this window is the longest. |
| `STARTUP_GRACE` | `3m` | It is equal to the router `COLD_START_TIMEOUT`. After that time, the waiting requests have failed. |
| `NAMESPACE` / `DEPLOYMENT` | `llm-serve` / `llama-server` | The contract gives these values. |
| `METRICS_ADDR` | `:9090` | The contract gives this value. |
| `LOG_LEVEL` | `info` | At `debug`, the scaler writes each tick to the log. |
| `KUBECONFIG` | not set | The scaler uses it only outside a cluster. |

### Scale from zero is immediate (rule 3)

At 0 replicas, the router keeps the incoming requests for a maximum of `COLD_START_TIMEOUT` (180 seconds).
The router shows these requests as `waiting_for_backend`.
A user waits for the scaler. Also, the pod must get a node, start, and load a 0.5B model.
Thus, demand at zero gives 1 replica at the next tick, without a window.
In the kind test below, 0 → 1 took approximately 1 second.

The scaler sets exactly 1 replica, not `ceil(waiting/4)`.
One replica is sufficient to stop the 503 timeout.
When that replica serves requests, rule 4 sees the real queue numbers. Then rule 4 adds more replicas if necessary.
The cold-start rule must be fast. It does not have to be accurate.

### Scale-up: sustained, and sized for the minimum

Rule 4 requires demand above target in **all** samples of the window.
It uses the **minimum** demand in the window to calculate the replica count. It does not use the latest value or the peak.
For example, a spike of 40 requests in one tick does not add 8 replicas.
But 10 seconds of 9 or more requests adds sufficient replicas for 9 requests.
The step limit (`MAX_SCALE_UP_STEP`) limits the effect of a wrong measurement. The next window measures again.

The window must also start after the last scale-up.
If it does not, samples from a time with fewer replicas can cause a second scale-up at the next tick.

### Cold start and the router

Two mechanisms prevent too many scale-ups while new pods start:

1. **The scaler divides demand by `spec.replicas`, not by the healthy backends.**
   - Thus, pods that start are already capacity.
   - Example: 12 requests wait on 1 healthy pod, and the spec is already 3.
   - The demand per replica is 4. This is not above the target, so the scaler holds.
2. **The `pods_starting` hold (rule 4b).**
   - During a cold start, the queue is too long because the new capacity does not serve yet.
   - A scale-up on this queue adds pods for load that the new pods will process.
   - Thus, the scaler holds while `healthy_backends < replicas` after a recent scale-up.
   - The hold stops after `STARTUP_GRACE`.
   - Thus, a pod that never becomes ready (crash loop, no node) cannot stop all scaling.

The router and the scaler connect through `waiting_for_backend`.
The router keeps the requests and does not fail them. It also reports them to the scaler. The scaler reacts in one tick.
`healthy_backends` comes from the health checks of the router.
This is the correct value: a pod that is Running but still loads the model returns 503 on `/health`. It is not capacity yet.

### Scale-down: one step, slow, with hysteresis

Scale-up and scale-down are not symmetric. Scale-up is fast, and scale-down is slow:

| Problem | Cost | Reaction |
|---|---|---|
| Too few replicas | Users wait in a queue now. | Increase the replicas in approximately 10 seconds. |
| Too many replicas | We pay for an idle pod for one minute. If we remove a replica and need it again, we pay a cold start. | Wait 60 seconds. Remove one replica at a time. |

The thresholds are also different (hysteresis). With `n` replicas and target `T`:

- Scale-up occurs when demand > `T × n`.
- Scale-down occurs when demand ≤ `T × (n − 1)` for the full cooldown.

The reason for `n − 1`:

- After the scaler removes a replica, the demand per replica is still ≤ `T`.
- Thus, rule 4 cannot apply. A scale-down cannot cause a scale-up.
- Demand must increase by more than the capacity of one replica before the next scale-up. This is the gap between the two thresholds.
- Without the gap, demand near a threshold causes flapping. Each increase then costs a cold start.
- `TestNoFlapping` simulates 10 minutes of demand that moves across the scale-up threshold. The test makes sure that the replica count does not change.

After each scale event, the next scale-down waits for a full cooldown. Thus, there are a minimum of 60 seconds between steps.
Rule 6 never removes the last replica. Only rule 5 removes it.

### Scale-to-zero

After 5 minutes (`IDLE_TO_ZERO`) of zero demand, the scaler sets 0 replicas. This occurs from any replica count.
One request in those 5 minutes starts the period again.
A wrong scale-to-zero costs the most, because the next user waits for a full cold start. Thus, this window is the longest.
To disable scale-to-zero, set `MIN_REPLICAS=1`. For example, do this for a latency benchmark.

## Safe behavior when data is missing

The poller handles all failures in the same way. It reports "no data" for these failures:

- network error
- timeout
- status other than 200
- incorrect JSON
- negative numbers

After a failed poll, the controller **deletes the full sample history**.
With no samples, `Decide` holds (`no_data`).

The controller deletes the full history, not only one sample, because the windows must not have gaps.
Example: the scaler has 50 seconds of idle samples before a 30-second outage.
If the scaler keeps them, the first good sample after the outage completes "60 seconds of idle".
The scaler then decreases the replicas with data that has a gap in the middle.
After the history is deleted, each window must fill with new data before the scaler acts on it.

The result: **a router outage can delay a scale-down, but it cannot cause a scale-down.**
This is the safe direction. When the router is down, the scaler cannot know if there is no traffic or if it cannot see the traffic.
Less capacity during an incident makes the incident worse.
The cost: after an outage, a scale-up also needs a full new window (10 seconds).
Scale from zero still works on the first good sample.

With several routers, the rule is the same when **no** router answers. The rule for **some** routers that do not answer is in [Several router replicas](#several-router-replicas).

## Several router replicas

The router can run more than one replica (2 in the GKE overlay).
Each router keeps its queues and its in-flight counts in memory. It knows only its own requests.
Thus one `GET` through the `router` Service would go to one random router and see only part of the demand.

### Find the routers

`deploy/base/router-headless.yaml` is a headless Service with the same selector as the `router` Service.
With `ROUTER_SERVICE=router-headless`, the scaler does these steps at each tick:

1. It lists the EndpointSlices of `router-headless` in `NAMESPACE` (label `kubernetes.io/service-name`).
2. It makes one URL for each endpoint: `http://<first address>:<port named ROUTER_PORT_NAME>/internal/load`. It removes duplicates. One pod can be in two slices for a short time.
3. It sends a `GET` to all routers at the same time. Each `GET` has the `POLL_TIMEOUT`.
4. It adds the answers (`load.Sum`).

| Field | How the scaler combines it | Reason |
|---|---|---|
| `queued`, `inflight`, `waiting_for_backend` | sum | Each request is in exactly one router. |
| `healthy_backends`, `total_backends` | maximum | All routers see the same `llama-server` pods. A sum would count each pod once for each router. A router that started a moment ago has not probed all pods yet, so the maximum is the best view. |

The scaler uses **all** endpoints in the slices, also the endpoints that are not ready.
This includes a router that starts, and a router that terminates and completes its streams.
Such a router can hold requests that use model server slots.
If it does not answer, the data is partial (see below). It does not disappear from the count without a sign.

The scaler lists the slices at each tick. It does not keep a watch. The reasons:

- One small list each 2 seconds is a very small load on the API server.
- The Role needs only `list`. It does not need `watch`.
- The list is never older than the tick. A watch cache can be late, and that adds one more case to examine.

If the list fails, or if it contains no router, the result is "no data" (rule 1). The history is deleted, as for a failed poll.
A slice that does not have the named port is an error, not "zero routers".
At startup, the scaler lists the routers one time. If it cannot (for example, the Role is missing), it stops with the error.

### The rule for a router that does not answer

| Routers that answer | Result | Decision |
|---|---|---|
| All | A complete sample: the sum | All rules apply. |
| Some, not all | A **partial** sample: the sum of the answers, with `partial=true` | Scale-up (rule 4) and cold start (rule 3) can use it. Scale-down (rule 6) and scale to zero (rule 5) cannot. If no scale-up applies, the scaler holds with `partial_data`. |
| None (or the list fails, or it is empty) | No sample. The history is deleted. | `no_data`, as for one router. |

The reason: a partial sample is a **lower bound** of the real demand. The missing router can hold any number of requests.

- A lower bound is safe for a scale-up. The real demand is at least this high. The scale-up is sized with the minimum demand in the window, as always.
- A lower bound is not safe for a scale-down. The missing router can have many requests in flight.

A partial sample stays in the history. Rules 5 and 6 refuse each window that contains a partial sample.
Thus, after the missing router answers again, a scale-down needs a full window (`SCALE_DOWN_COOLDOWN`) of complete samples.
This is the same rule as "windows have no gaps" above, but the scale-up path continues to work.

**A router rollout.** During a rolling update of the router, the old router stops accepting connections on SIGTERM. It completes its streams for a maximum of `SHUTDOWN_TIMEOUT` (30 s).
The scaler then gets partial data until the pod leaves the EndpointSlice. Thus a router rollout delays a scale-down. It cannot cause one.
The streams on the old router are not in the count during this time. This can only delay a scale-up, because the sum is lower than the real demand.

**A router that never answers** (for example, a crash loop) blocks scale-down and scale to zero until it answers or until it leaves the Service.
This is the safe direction, and it is visible: `scaler_routers_missing` is above 0, and `scaler_decisions_total{reason="partial_data"}` increases.
Alert on `scaler_routers_missing > 0` for some minutes.

## Kubernetes: the scale subresource

The actuator uses `GetScale` and `UpdateScale` on `deployments/scale`. It does not update the Deployment object. The reasons:

- **Least privilege:** RBAC can give `update` on `deployments/scale` without `update` on `deployments`. The scaler can change the replica count and nothing else.
- **Limited damage:** a `Scale` object has only `spec.replicas`. A bug cannot change the image, the resources, or other fields that `kubectl apply` sets.
- **Standard interface:** HPA, KEDA and `kubectl scale` use the same interface.

The scaler reads `spec.replicas`, not `status.readyReplicas`.
The spec includes the pods that start. The cold-start rules need this value.

Each write sends the `resourceVersion` that the scaler read.
If a different client changed the Deployment after the read, the API server rejects the write with a Conflict.
The scaler does not try again in the same tick.
The next tick (2 seconds later) reads the state again and makes a new decision with new data.
This is safer than a second write of an old decision.

Deployment note: `kubectl apply` of a Deployment manifest with `replicas` sets the count to that value.
Thus, do not put `replicas` in the `llama-server` manifest. If it is there, the scaler corrects the count at the next tick.

The clientset uses the in-cluster configuration (the ServiceAccount token of the pod) first.
If that is not available, it uses a kubeconfig (`KUBECONFIG` or `~/.kube/config`). This is for local development and the kind test.

## RBAC: least privilege

`deploy/base/scaler-rbac.yaml` contains a ServiceAccount `scaler`, a Role and a RoleBinding in `llm-serve`:

| apiGroup | resource | resourceNames | verbs |
|---|---|---|---|
| `apps` | `deployments/scale` | `llama-server` | `get`, `update` |
| `apps` | `deployments` | `llama-server` | `get` |
| `discovery.k8s.io` | `endpointslices` | (all) | `list` |

- It is a **Role**, not a ClusterRole. It gives no permissions outside the namespace.
- **`resourceNames`** names only the `llama-server` Deployment. The scaler cannot scale the router or itself.
- Only the **scale subresource** is writable. A compromised scaler cannot change the image, add a container, or mount a secret.
- `list` on `endpointslices` is for the multi-router mode. RBAC cannot limit `list` with `resourceNames`, and the slice names are generated. Thus the scaler can read the slices of all Services in `llm-serve`. A slice contains only pod IPs, ports and conditions. There is no `get` and no `watch`, because the scaler lists at each tick.
- There is no watch, create or delete permission. There is no access to pods or secrets.

The kind test does a real check with `kubectl auth can-i --as system:serviceaccount:llm-serve:scaler`:

| Action | Expected result |
|---|---|
| get and update `llama-server/scale` | yes |
| update the `llama-server` Deployment | no |
| scale the router | no |
| list pods | no |
| get secrets | no |
| update `llama-server/scale` in `default` | no |
| list `endpointslices` | yes |
| watch or update `endpointslices` | no |
| list `endpointslices` in `default` | no |

Then the test runs the scaler with a token for that ServiceAccount. This shows that the Role gives sufficient permissions.

## Observability

The logs are JSON (`log/slog`), with one object on each line.
Each decision log has the current count, the desired count, the reason and the load numbers.
A change of replicas or of reason goes to the log at `INFO`.
A hold with the same reason as the tick before (for example, `steady` each 2 seconds) goes to the log at `DEBUG`. This keeps the log readable.
To see each tick, set `LOG_LEVEL=debug`.

Metrics on `:9090/metrics`:

| Metric | Type | Meaning |
|---|---|---|
| `scaler_desired_replicas` | gauge | the result of the last decision |
| `scaler_current_replicas` | gauge | `spec.replicas` at the last tick |
| `scaler_observed_demand` | gauge | queued + inflight + waiting at the last poll (the sum over the routers that answered) |
| `scaler_routers_answered` | gauge | routers that answered at the last poll (1 in the single-URL mode) |
| `scaler_routers_missing` | gauge | routers in the EndpointSlices that did not answer at the last poll with data |
| `scaler_partial_polls_total` | counter | polls with partial data (some routers did not answer) |
| `scaler_decisions_total{reason}` | counter | one for each tick |
| `scaler_scale_events_total{direction}` | counter | successful changes, `up` or `down` |
| `scaler_poll_errors_total` | counter | failed polls: no router answered, or the router list failed |
| `scaler_kube_api_errors_total` | counter | failed reads or writes of the scale subresource |
| `scaler_last_cold_start_timestamp_seconds` | gauge | Unix time of the last 0 → 1 |

`reason` has a fixed set of values. Thus, the label has a limited cardinality.
`/healthz` on the same port is for a liveness probe.

## Failure modes

| Failure | Result | Why this is acceptable |
|---|---|---|
| The router is down or slow, or sends incorrect JSON (all routers) | `no_data`. The history is deleted. The replicas do not change. `scaler_poll_errors_total` increases. | The scaler never decreases replicas without data. When the router is down, no requests get to the model servers. |
| One router of several does not answer | Partial samples. Scale-up continues on the sum of the other routers. No scale-down and no scale to zero. `scaler_routers_missing` is above 0. | The missing router can hold requests. A lower bound of the demand can add capacity, but it must not remove capacity. |
| The scaler cannot list the EndpointSlices | `no_data`, as for a failed poll. At startup: the scaler stops with the error. | The scaler cannot know which routers exist. |
| The API server fails on a read | The scaler skips the tick, because it does not know the current count. It keeps the history. | A decision needs the current count. The next tick tries again. |
| The API server fails on a write, or returns a Conflict | The scaler writes a log and counts the error. It does not update the time of the last scale event. | The next tick reads the state again and makes a new decision. |
| The scaler stops unexpectedly or starts again | The Deployment keeps its replica count. The new process starts with an empty history. It does not change the replicas (except 0 → 1) until each window is full again. | The cluster continues to serve at the last size. A crash cannot cause a scale-down. The cost: scale-to-zero waits 5 more minutes. |
| The scaler is down for a long time | No autoscaling and no scale from zero. At 0 replicas, requests wait 180 seconds and then get 503. | This is the real risk. Mitigation: a liveness probe on `/healthz`, and alerts on `up{job="scaler"} == 0` and on the rate of `scaler_poll_errors_total`. With `MIN_REPLICAS=1`, this failure stops only the elasticity, not the service. |
| Shutdown (SIGTERM) | The scaler completes the current tick and stops. It does not change the replicas. | A scaler that you upgrade must not remove capacity when it stops. |
| Start without RBAC or without the Deployment | The scaler stops with an error immediately (crash loop). | A crash loop with a clear error is easier to see than a pod that logs "forbidden" each 2 seconds. |
| A new pod never becomes ready | `pods_starting` holds scale-up for a maximum of `STARTUP_GRACE`. After that, the normal rules apply. | The scaler does not continue to ask for pods that cannot start. It also does not stop all scaling. |
| A person runs `kubectl scale` | The scaler reads the new spec at the next tick and uses it as the current count. The normal rules can change it later. | To fix the size, use `MIN_REPLICAS` and `MAX_REPLICAS`. |

## Why a custom scaler, not HPA or KEDA

| Option | Evaluation |
|---|---|
| HPA with CPU | CPU is the wrong signal (see above). |
| HPA with custom or external metrics | This is possible. Export the queue depth of the router to Prometheus, and install prometheus-adapter for HPA. But HPA can scale to zero and from zero only with the `HPAScaleToZero` feature gate. That gate is alpha for many releases, so a managed cluster must not depend on it. Also, the 0 → 1 path goes through the Prometheus scrape interval, the adapter and the HPA sync period (15 seconds by default). This adds tens of seconds to each cold start. |
| KEDA | KEDA supports scale-to-zero. Its **HTTP add-on** is the production alternative. An interceptor proxy keeps requests during scale from zero, as our router does. |

For a production system, I recommend KEDA. Use its Prometheus scaler on the queue metric of the router, or use the HTTP add-on.
In this project, we wrote our own scaler because the goal is to understand the parts. The custom scaler has these properties:

- It is approximately 600 lines of Go, without tests and comments.
- It needs no additional cluster components: no CRDs, no operator, no adapter.
- It reads `waiting_for_backend` from the router directly. Thus, 0 → 1 takes one poll.
- Each rule is visible and has unit tests.

## More than one replica: leader election

We run **1 replica** of the scaler.
Two scalers both read, decide and write.
The `resourceVersion` check prevents lost updates. But the two scalers can still cancel the decisions of each other.
Also, each scaler has a different time for the last scale event.

For faster failover with more replicas, I recommend this design:

- Use `tools/leaderelection` from client-go with a `coordination.k8s.io` Lease in `llm-serve`.
- All replicas run, but only the Lease holder runs the control loop.
- If the leader stops, a standby replica becomes the leader in the lease duration (approximately 15 seconds).
- Add RBAC for `get`, `create` and `update` on `leases`. Use `resourceNames` for `update`.
- The new leader starts with an empty history. Thus, the safe-behavior rules above already cover the change of leader.

For this project, one replica is sufficient. The Deployment starts it again if it stops. During that time, the cluster keeps its current size.

## Testing

| Package | Tests |
|---|---|
| `internal/policy` | A table test with one case for each rule and edge case. Plus `TestNoFlapping`. Coverage is 98%. |
| `internal/load` | An `httptest` server: good JSON, unknown fields, status other than 200, incorrect JSON, negative values, timeout, connection refused. `MultiPoller`: the sum of 3 routers, a partial answer (one router refused, one router 500), no data (list error, empty list, no answer), the polls run at the same time. `Sum`: sums and maximums. |
| `internal/kube` | `k8s.io/client-go/kubernetes/fake` (see the note below). `RouterLister`: two slices of one Service with a duplicate pod and a not-ready pod, slices of other Services, IPv6, no slices, a wrong port name, an API error, and only `list` calls. |
| `internal/controller` | A fake load source, a fake target and a fake clock (see the list below). |
| `cmd/scaler` | Configuration defaults, overrides and validation errors. The two router modes, and the error when both are set. |

The `internal/policy` table includes these cases:

- no data
- limits for minimum and maximum
- immediate cold start
- demand exactly at the threshold
- a low sample in the scale-up window
- size from the minimum demand
- a history that is too short
- the step limit and the maximum
- pods that start count as capacity
- the `pods_starting` hold and its time limit
- one request in the idle window
- the scale-down hysteresis gap
- a spike in the cooldown
- the cooldown after a scale-up and after a scale-down
- the rule for the last replica
- `MIN_REPLICAS`
- partial data: scale-up and cold start continue; no scale-down and no scale to zero; one partial sample in the window blocks a scale-down; a partial sample older than the window does not

Note on `internal/kube`: the object tracker of the fake clientset cannot change a Deployment into a `Scale`.
Thus, the test adds reactors that do the same work as the API server.
The tests check these items:

- get and set
- the case with no change
- a Conflict is returned and the scaler does not try again
- the only API calls are on `deployments/scale`, which is the RBAC permission

The `internal/controller` tests include these items:

- a lifecycle test (0 → 1 → 3 → 2 → 1 → 0)
- poll errors never cause a scale-down
- data from before an outage does not count after recovery
- read errors and write errors of the API
- the history has a size limit
- `Run` stops when the context is cancelled
- `TestSeveralRouters`: the real `RouterLister` (fake clientset with EndpointSlices), the real `MultiPoller` and the policy, with 3 HTTP fake routers:
  - Each router has a demand of 3. One router alone does not cause a scale-up. The sum (9) gives 3 replicas.
  - One router stops answering, and a different router gets 20 requests. The scaler scales up to the maximum.
  - The load stops, and the router stays silent for 6 minutes. The replicas do not decrease (`partial_data`).
  - The router answers again. The first scale-down comes after a full cooldown of complete data.
  - All routers stop answering. The result is `no_data`, and the history is deleted.

`go vet ./...` and `go test -race ./...` pass.

### End-to-end test in kind

`scaler/e2e/kind.sh` uses the single-URL mode. The scaler runs on the host and polls `cmd/fakeload` on `127.0.0.1`.
The EndpointSlice API does not accept loopback addresses, so the multi-router mode cannot point at the host in this test.
`TestSeveralRouters` covers the multi-router path. The kind test checks the RBAC for `endpointslices` with `auth can-i`.

`scaler/e2e/kind.sh` does these steps:

1. It creates a kind cluster `llm-serve-test`.
2. It applies the namespace and `deploy/base/scaler-rbac.yaml`.
3. It applies a dummy `llama-server` Deployment (`pause` image, 0 replicas).
4. It checks RBAC with `auth can-i`.
5. It runs the scaler on the host **as the scaler ServiceAccount**, against `cmd/fakeload`.
6. It changes the demand through the phases below and checks the replica count after each phase.
7. It deletes the cluster. It also does this after a failure.

A small loop does the work of the router.
It changes a "demand" number into the load JSON. It uses the ready replicas of the Deployment as `healthy_backends`.
When no replica is ready, all demand is `waiting_for_backend`.
The test uses short windows: poll 1s, scale-up window 5s, cooldown 15s, idle to zero 30s.

Timeline of the test on 2026-12-13. Times are seconds after the script started. The cluster creation used the first 95 seconds, approximately.

| t | Phase or event | spec.replicas | Scaler decision |
|---|---|---|---|
| 97–107s | idle | 0 | `idle_at_zero` |
| 107s | demand := 3 (all `waiting_for_backend`) | 0 → **1** in 1s | `cold_start` |
| 108s | demand := 20 | 1 | `steady` (window not full) |
| 115s | 20 requests on 1 replica for 5s | 1 → **3** (step limit 2) | `high_load` |
| 120s | load still too high, new pods ready | 3 → **4** (maximum) | `high_load` |
| 120–145s | router stopped for 25s, demand 0 (longer than the 15s cooldown) | **4, no change** | `no_data` ×25, 25 poll errors |
| 145s | router available again, demand := 2 | 4 | `steady` |
| 162s | 15s of new data, demand ≤ 12 | 4 → **3** | `low_load` |
| 178s | 15s later | 3 → **2** | `low_load` |
| 193s | 15s later | 2 → **1** | `low_load` |
| 193–203s | demand 2 on 1 replica | 1, no change | `steady` |
| 203s | demand := 0 | 1 | `steady` |
| 233s | 30s of zero demand | 1 → **0** | `idle_to_zero` |

Final metrics: `scale_events_total{up}=3, {down}=4`, `poll_errors_total=25`, `kube_api_errors_total=0`.

Notes:

- The first scale-down after the outage occurred 15 seconds after the router was available again. It did not occur immediately, because the scaler deleted the idle samples from before the outage.
- `pods_starting` did not occur in this test. The `pause` pods become ready in 1–2 seconds, which is faster than the 5-second window. The unit tests cover this rule. With the real model, this rule is important.
