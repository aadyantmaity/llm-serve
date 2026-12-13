# Scaler design

The scaler is a small Go program (`scaler/`, module
`github.com/aadyantmaity/llm-serve/scaler`). Every 2 seconds it reads the
router's load from `GET /internal/load`, decides how many `llama-server`
replicas we need, and sets `spec.replicas` of the `llama-server` Deployment
through the scale subresource. It can scale to zero and back.

```
             GET /internal/load             GetScale / UpdateScale
  router  <----------------------  scaler  ----------------------->  API server
  (:8000)   {"queued", "inflight",  (:9090      deployments/scale      (llama-server
             "waiting_for_backend",  /metrics)                          Deployment)
             "healthy_backends"}
```

## Code layout

| Package | Job | I/O? |
|---|---|---|
| `internal/policy` | `Decide()`: the whole algorithm, a pure function | none, not even the clock |
| `internal/load` | HTTP poller for `/internal/load` | HTTP |
| `internal/kube` | read/write replicas via `deployments/scale`, clientset setup | Kubernetes API |
| `internal/controller` | the loop: read replicas, poll, decide, apply; sample history; metrics; logs | through interfaces |
| `cmd/scaler` | env config, wiring, `/metrics`, signals | |
| `cmd/fakeload` | test helper: a settable `/internal/load` | |
| `e2e/kind.sh` | end-to-end run in kind | |

The split exists so the part that matters most, the decision, can be tested
with a plain table of inputs and outputs. `Decide` takes "now" as an argument
and never sleeps or calls anything, so a test can describe "10 minutes of
oscillating load" in a few lines and run it in microseconds.

## Signal: queue depth and in-flight requests, not CPU

We scale on **demand = queued + inflight + waiting_for_backend**, from the
router.

CPU is a poor signal for this workload. llama.cpp inference is CPU-bound and
uses all its threads for every token, so a replica serving one request already
shows CPU near its limit. CPU is about the same at 2 concurrent requests and
at 20. It tells us "the replica is busy", not "users are waiting". An HPA on
CPU would either scale up as soon as there is any traffic or never, depending
on the threshold.

Queue depth is the signal users feel. Each `llama-server` replica has a fixed
number of parallel slots (`--parallel 4`, see `model-server.md`). Up to 4
requests per replica run at once; request 5 waits in a queue, and its latency
grows with the queue. So "demand per replica above 4" means exactly "requests
are queueing", and that is when we want another replica. That's why
`TARGET_PER_REPLICA` defaults to the slot count.

The router is the right place to measure it: it sees every request, including
the ones it is holding because no backend exists yet (`waiting_for_backend`),
which no per-pod metric could show.

## The algorithm

`policy.Decide(Input, Config) Decision` applies these rules in order. The first
one that applies wins. Each result carries a `reason` string, which is logged
and counted in `scaler_decisions_total{reason}`.

| # | Rule | Result | Reason |
|---|---|---|---|
| 1 | No samples (poller failed, or just restarted) | hold | `no_data` |
| 2 | Spec is outside `[MIN_REPLICAS, MAX_REPLICAS]` | clamp | `below_min` / `above_max` |
| 3 | Spec is 0 and the latest sample has any demand | **1, immediately** | `cold_start` |
| 3b | Spec is 0 and no demand | hold | `idle_at_zero` |
| 4 | Demand > target × replicas for **every** sample in the last `SCALE_UP_WINDOW`, and the window started after the last scale-up | `ceil(min demand in window / target)`, at most `+MAX_SCALE_UP_STEP` and at most `MAX_REPLICAS` | `high_load` |
| 4b | ...but some replicas are not healthy yet and the last scale-up was less than `STARTUP_GRACE` ago | hold | `pods_starting` |
| 4c | ...but already at `MAX_REPLICAS` | hold | `at_max` |
| 5 | `MIN_REPLICAS` is 0 and demand was 0 for the whole `IDLE_TO_ZERO` | 0 | `idle_to_zero` |
| 6 | Demand ≤ target × (replicas − 1) for the whole `SCALE_DOWN_COOLDOWN`, no scale event in that time, and replicas > max(MIN, 1) | replicas − 1 | `low_load` |
| 7 | otherwise | hold | `steady` |

"For the whole window" also means the history must reach back that far. A
scaler that started 5 seconds ago does not know what happened 60 seconds ago,
and it must not act as if the last 60 seconds were idle.

### Defaults

| Env var | Default | Why |
|---|---|---|
| `ROUTER_LOAD_URL` | `http://router.llm-serve.svc.cluster.local:8000/internal/load` | contract |
| `POLL_INTERVAL` | `2s` | same as the router's DNS refresh; fast enough for a cold start |
| `POLL_TIMEOUT` | `1s` | must be < interval, so a hung router costs one tick |
| `MIN_REPLICAS` | `0` | scale to zero is the default: an idle model replica costs money |
| `MAX_REPLICAS` | `4` | cost ceiling for a small CPU node pool |
| `TARGET_PER_REPLICA` | `4` | llama-server `--parallel` slots |
| `MAX_SCALE_UP_STEP` | `2` | limits overshoot on a burst; we re-measure after each step |
| `SCALE_UP_WINDOW` | `10s` | ignores single spikes, still reacts within ~10s |
| `SCALE_DOWN_COOLDOWN` | `60s` | slow down: a removed replica costs a cold start to get back |
| `IDLE_TO_ZERO` | `5m` | 1 → 0 makes the next user wait for a full cold start, so we wait longer |
| `STARTUP_GRACE` | `3m` | = router `COLD_START_TIMEOUT`; after that, requests waiting for that pod have failed anyway |
| `NAMESPACE` / `DEPLOYMENT` | `llm-serve` / `llama-server` | contract |
| `METRICS_ADDR` | `:9090` | contract |
| `LOG_LEVEL` | `info` | `debug` logs every tick |
| `KUBECONFIG` | unset | only used outside a cluster |

### Scale from zero is instant (rule 3)

When the Deployment is at 0, the router holds incoming requests (up to
`COLD_START_TIMEOUT`, 180s) and reports them as `waiting_for_backend`. A user is
blocked on us, and the pod still has to be scheduled, start, and load a 0.5B
model. So any demand at zero means 1 replica on the very next tick, with no
window. In the kind run below, 0 → 1 took about 1 second.

We go to exactly 1, not `ceil(waiting/4)`. One replica is enough to stop the
503 clock. Once it serves, the normal scale-up rule sees real queue numbers and
adds more. The cold-start rule only has to be fast, not accurate.

### Scale up: sustained, sized for the minimum

Rule 4 requires demand above target in **every** sample of the window, and it
sizes for the **minimum** demand in the window, not the latest or the peak. A
one-tick spike of 40 requests doesn't add 8 replicas; 10 seconds of at least 9
requests adds enough for 9. The step cap (`MAX_SCALE_UP_STEP`) limits the damage
if the measurement is wrong, and the next window measures again.

The window must also start after the last scale-up. Otherwise samples taken when
we had fewer replicas would justify another scale-up on the very next tick.

### Cold-start interplay with the router

Two things stop the scaler from piling on replicas while new ones start:

1. **Per-replica demand divides by `spec.replicas`, not by healthy backends.**
   Pods that are still starting already count as capacity. If 12 requests are
   queued on 1 healthy pod and we already asked for 3, demand per replica is 4,
   which is not above target, so nothing happens.
2. **`pods_starting` hold (rule 4b).** During a cold start the queue is inflated
   because capacity we already ordered isn't serving yet. If we reacted to it
   we would order more pods for load that the starting pods will absorb. So
   while `healthy_backends < replicas` after a recent scale-up, we hold. The
   hold ends after `STARTUP_GRACE`, so a pod that never becomes ready (crash
   loop, unschedulable) can't freeze scaling forever.

The router and the scaler meet at `waiting_for_backend`. The router holds
requests instead of failing them and tells us it is doing so; we react to it in
one tick. `healthy_backends` is the router's view (it health-checks the pods),
which is what matters: a pod that is Running but still loading the model
returns 503 on `/health` and isn't capacity yet.

### Scale down: one step, slowly, with hysteresis

Scale-up and scale-down are deliberately asymmetric: **fast up, slow down.**

- Too few replicas: users wait in a queue now. Act within ~10s.
- Too many replicas: we pay for an idle pod for a minute. And removing one we
  then need again costs a cold start. So wait 60s, and remove one at a time.

The thresholds also differ (hysteresis). With `n` replicas and target `T`:

- scale up when demand > `T × n`
- scale down when demand ≤ `T × (n − 1)` for the whole cooldown

Why `n − 1`: after removing a replica, demand per replica is still ≤ `T`, so
rule 4 can't fire. The scale-down itself can never cause a scale-up. Demand
must really grow by more than one replica's worth (the gap between the two
thresholds) to go back up. Without that gap, demand that hovers around a
threshold would make the replica count go up and down every few ticks
(flapping), and each "up" is a cold start. `TestNoFlapping` simulates 10 minutes
of demand oscillating across the scale-up threshold and checks there are zero
changes.

After any scale event, the next scale-down waits a full cooldown, so steps are
at least 60s apart. Rule 6 never removes the last replica; only rule 5 does.

### Scale to zero

After `IDLE_TO_ZERO` (5 minutes) of exactly zero demand, go straight to 0 (from
any count). One request in those 5 minutes resets the clock. This is the most
expensive mistake in the other direction, since the next user pays a full cold
start, so it has the longest window. Set `MIN_REPLICAS=1` to turn it off (for
example, for a latency benchmark).

## Failing safe on missing data

The poller treats every failure the same way: network error, timeout, non-200,
bad JSON, negative numbers. It is "no data". On a failed poll the controller
**clears the whole sample history**, and `Decide` with no samples holds
(`no_data`).

Why clear the history and not just skip one sample: the windows assume samples
with no gaps. If we kept 50 seconds of idle samples from before a 30-second
outage, the first good sample after it would complete "60 seconds of idle" and
we'd scale down using data with a hole in the middle. After clearing, every
window fills again with fresh data before we act on it.

The result: **a router outage can delay a scale-down, but it can never cause
one.** That is the safe direction. If the router is down, we can't tell "no
traffic" from "can't see the traffic", and removing capacity during an incident
makes the incident worse. The cost is that a scale-up also needs a fresh full
window (10s) after an outage. Scale from zero still works on the first good
sample.

## Kubernetes: the scale subresource

The actuator uses `GetScale`/`UpdateScale` on `deployments/scale` rather than
updating the Deployment:

- **Least privilege:** RBAC can grant `update` on `deployments/scale` without
  `update` on `deployments`. The scaler can change the replica count and
  nothing else.
- **Small blast radius:** a `Scale` object only has `spec.replicas`. A bug can't
  overwrite the image, resources or anything owned by `kubectl apply`.
- It's the same interface HPA, KEDA and `kubectl scale` use.

We read `spec.replicas`, not `status.readyReplicas`: spec includes pods that are
starting, which is what the cold-start logic needs.

Writes send back the `resourceVersion` we read, so if someone else changed the
Deployment in between, the API server rejects ours with a Conflict. We don't
retry inside the tick. The next tick (2s later) re-reads and decides again with
fresh data, which is safer than re-applying an old decision.

One deploy note: `kubectl apply` of a Deployment manifest that sets `replicas`
will reset the count. The `llama-server` manifest should leave `replicas` out
(or the scaler simply corrects it on the next tick).

Clientset: in-cluster config (the pod's ServiceAccount token) first, then a
kubeconfig (`KUBECONFIG` or `~/.kube/config`) for local development and the kind
test.

## RBAC: least privilege

`deploy/scaler-rbac.yaml` has a ServiceAccount `scaler`, a Role and a
RoleBinding in `llm-serve`:

| apiGroup | resource | resourceNames | verbs |
|---|---|---|---|
| `apps` | `deployments/scale` | `llama-server` | `get`, `update` |
| `apps` | `deployments` | `llama-server` | `get` |

- A **Role**, not a ClusterRole: nothing outside the namespace.
- **`resourceNames`**: only the `llama-server` Deployment. The scaler can't scale
  the router or itself.
- Only the **scale subresource** is writable. Even a compromised scaler can't
  change the image, add a container, or mount a secret.
- No list/watch, no pods, no secrets, no create/delete.

The kind test checks this for real with `kubectl auth can-i --as
system:serviceaccount:llm-serve:scaler`: yes for get/update of
`llama-server/scale`; no for updating the Deployment itself, scaling the router,
listing pods, reading secrets, or anything in `default`. Then it runs the
scaler with a token for that ServiceAccount, so the run also proves the Role
grants enough.

## Observability

Logs are JSON (`log/slog`), one object per line. Every decision is logged with
current, desired, reason and the load numbers. Changes of replicas or of reason
are logged at `INFO`; a repeated hold with the same reason (for example
`steady` every 2 seconds) is at `DEBUG` so the log stays readable
(`LOG_LEVEL=debug` shows every tick).

Metrics on `:9090/metrics`:

| Metric | Type | Meaning |
|---|---|---|
| `scaler_desired_replicas` | gauge | last decision |
| `scaler_current_replicas` | gauge | `spec.replicas` at the last tick |
| `scaler_observed_demand` | gauge | queued + inflight + waiting at the last poll |
| `scaler_decisions_total{reason}` | counter | one per tick |
| `scaler_scale_events_total{direction}` | counter | successful changes, `up`/`down` |
| `scaler_poll_errors_total` | counter | failed polls of the router |
| `scaler_kube_api_errors_total` | counter | failed reads/writes of the scale subresource |
| `scaler_last_cold_start_timestamp_seconds` | gauge | Unix time of the last 0 → 1 |

`reason` is a fixed set of strings, so the label has bounded cardinality.
`/healthz` on the same port is for a liveness probe.

## Failure modes

| Failure | What happens | Why that's OK |
|---|---|---|
| Router down / slow / bad JSON | `no_data`, history cleared, replicas held. `scaler_poll_errors_total` goes up. | Never scale down blind (see above). With the router down, no requests reach the model servers anyway. |
| API server errors on read | The tick is skipped (we don't know the current count). History is kept. | Nothing to decide without the current count; the next tick retries. |
| API server errors / conflict on write | Logged, counted, `lastScaleUp`/`Down` not updated. | Next tick re-reads and decides again. |
| Scaler crashes or restarts | The Deployment keeps its current replica count. The new process starts with empty history, so it won't scale down or up (except 0 → 1) until each window has filled again. | The cluster keeps serving at the last size; a crash can't cause a scale-down. The cost is that scale-to-zero waits 5 more minutes. |
| Scaler is down for a long time | No autoscaling, no scale from zero: requests at 0 replicas wait 180s then get 503. | The real risk. Mitigation: liveness probe on `/healthz`, alert on `up{job="scaler"} == 0` and on `scaler_poll_errors_total` rate. With `MIN_REPLICAS=1` this failure only loses elasticity, not availability. |
| Shutdown (SIGTERM) | Finish the current tick, stop, leave replicas as they are. | A scaler that is being upgraded must not take capacity away on its way out. |
| Startup without RBAC or Deployment | Exits with an error at once (crash loop). | A clear crash loop is easier to notice than a pod logging "forbidden" every 2s. |
| New pod never becomes ready | `pods_starting` holds scale-up for up to `STARTUP_GRACE`, then normal rules apply. | Don't keep asking for pods that can't start; don't freeze forever either. |
| Someone runs `kubectl scale` | The scaler sees the new spec on the next tick and treats it as current. It may undo it later by the normal rules. | Use `MIN_REPLICAS`/`MAX_REPLICAS` to pin the size instead. |

## Why a custom scaler, not HPA or KEDA

- **HPA with CPU:** wrong signal (see above).
- **HPA with custom/external metrics:** possible: export the router's queue
  depth to Prometheus and install prometheus-adapter so HPA can read it. But
  HPA can't scale to or from **zero** unless the `HPAScaleToZero` feature
  gate is on, and it has been alpha for many releases, which is not something
  to depend on in a managed cluster. Also, the 0 → 1 path would go through the
  Prometheus scrape interval, the adapter and the HPA sync period (15s by
  default), which adds tens of seconds to every cold start.
- **KEDA:** supports scale to zero, and its **HTTP add-on** is the production
  alternative: an interceptor proxy holds requests while scaling from zero,
  which is the same thing our router does. For a production system I would use
  KEDA (with the Prometheus scaler on the router's queue metric, or the HTTP
  add-on) instead of maintaining this. Here we write our own because the
  project is about understanding the parts: it's about 600 lines of Go without tests and comments, has no extra
  cluster components (no CRDs, no operator, no adapter), it reads the router's
  `waiting_for_backend` directly so 0 → 1 takes one poll, and every rule is
  visible and unit tested.

## More than one replica: leader election

We run **1 replica** of the scaler. Two scalers would both read, decide and
write; the resourceVersion check stops lost updates, but they could still
undo each other's decisions, and each would have its own idea of "last scale
event".

To run more (for faster failover), I would use client-go's
`tools/leaderelection` with a `coordination.k8s.io` Lease in `llm-serve`: every
replica runs, only the Lease holder runs the control loop, and a standby takes
over within the lease duration (~15s) if the leader dies. RBAC would add
`get`/`create`/`update` on `leases` (with `resourceNames` for the update). The
new leader starts with empty history, so the fail-safe rules above already
cover the handover. For this project, a single replica restarted by the
Deployment is good enough: while it restarts, the cluster keeps its current
size.

## Testing

- `internal/policy`: a table test with one case per rule and edge case (no
  data, clamping, instant cold start, exactly-at-threshold, a dip inside the up
  window, sizing for the minimum, short history, step and max caps, starting
  pods count as capacity, the `pods_starting` hold and its grace, the idle
  window being reset by one request, the scale-down hysteresis band, a spike
  inside the cooldown, cooldown after up and down events, the last-replica
  rule, `MIN_REPLICAS`), plus `TestNoFlapping`. Coverage 98%.
- `internal/load`: an `httptest` server for good JSON, unknown fields, non-200,
  bad JSON, negative values, timeout, and connection refused.
- `internal/kube`: `k8s.io/client-go/kubernetes/fake`. The fake's object tracker
  can't turn a Deployment into a `Scale`, so the test adds reactors that do what
  the API server does. The tests check get/set, the no-op case, that a Conflict
  is returned without a retry, and that the only API calls are on
  `deployments/scale` (what RBAC allows).
- `internal/controller`: fake load source, fake target and a fake clock. A
  lifecycle test (0 → 1 → 3 → 2 → 1 → 0), poll errors never scaling down
  (including pre-outage data not counting after recovery), API read/write
  errors, bounded history, and `Run` stopping on cancel.
- `cmd/scaler`: config defaults, overrides and validation errors.

`go vet ./...` and `go test -race ./...` pass.

### End-to-end in kind

`scaler/e2e/kind.sh` creates a kind cluster `llm-serve-test`, applies the
namespace, `deploy/scaler-rbac.yaml` and a dummy `llama-server` Deployment
(`pause` image, 0 replicas), checks RBAC with `auth can-i`, and runs the scaler
on the host **as the scaler ServiceAccount** against `cmd/fakeload`. A small
loop plays the router: it turns a "demand" number into the load JSON, using the
Deployment's ready replicas as `healthy_backends` (and all demand as
`waiting_for_backend` when none are ready). Short windows: poll 1s, up window
5s, cooldown 15s, idle to zero 30s. The cluster is deleted at the end, also on
failure.

Timeline from the run on 2026-12-13 (seconds since the script started; cluster
creation took the first ~95s):

| t | Phase / event | spec.replicas | Scaler decision |
|---|---|---|---|
| 97–107s | idle | 0 | `idle_at_zero` |
| 107s | demand := 3 (all `waiting_for_backend`) | 0 → **1** within 1s | `cold_start` |
| 108s | demand := 20 | 1 | `steady` (window not yet full) |
| 115s | 20 requests on 1 replica for 5s | 1 → **3** (step cap 2) | `high_load` |
| 120s | still overloaded, new pods ready | 3 → **4** (max) | `high_load` |
| 120–145s | router killed for 25s, demand 0 (longer than the 15s cooldown) | **4 held** | `no_data` ×25, 25 poll errors |
| 145s | router back, demand := 2 | 4 | `steady` |
| 162s | 15s of fresh data, demand ≤ 12 | 4 → **3** | `low_load` |
| 178s | 15s later | 3 → **2** | `low_load` |
| 193s | 15s later | 2 → **1** | `low_load` |
| 193–203s | demand 2 on 1 replica | 1 held | `steady` |
| 203s | demand := 0 | 1 | `steady` |
| 233s | 30s of zero demand | 1 → **0** | `idle_to_zero` |

Final metrics: `scale_events_total{up}=3, {down}=4`, `poll_errors_total=25`,
`kube_api_errors_total=0`. Things to note:

- The first scale-down after the outage came 15s after the router came back,
  not right away: the pre-outage idle samples were discarded.
- `pods_starting` didn't show up in this run because `pause` pods are ready in
  1–2 seconds, faster than the 5s window. It is covered by the unit tests; with
  the real model it will matter.
