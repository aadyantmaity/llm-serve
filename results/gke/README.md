# Results on GKE

These results come from a real GKE cluster on 2026-12-13. The local results (Apple M4) are in [../README.md](../README.md).
A later run with EndpointSlice discovery and 2 routers is in [../gke-2routers/README.md](../gke-2routers/README.md).
The scripts are in [bench/gke/](../../bench/gke/). The machine and the settings are in [meta.json](meta.json).

## Setup

| Item | Value |
|---|---|
| Project and zone | `llm-serving-517618`, `us-west1-a` (free-trial account) |
| Cluster | GKE Standard 1.36.6-gke.1146000, zonal, `--autoscaling-profile optimize-utilization` |
| System pool | `default-pool`: 1 × e2-standard-2, always on. It runs the GKE system pods, the router, the scaler, Prometheus and the k6 Job. |
| llama pool | `llama`: e2-standard-2, autoscaled 0 to 3, taint `workload=llama:NoSchedule`, 40 GB pd-balanced |
| CPU platform | Intel Broadwell on all 4 nodes (from `gcloud compute instances list`) |
| llama-server pod | 1 thread, `--parallel 4`, ctx 8192, `requests = limits = 1250m` CPU and 2 GiB, one pod for each node |
| Router | `least-outstanding` unless the test changes it, `MAX_INFLIGHT_PER_BACKEND=4`, `BACKEND_STREAM_IDLE_TIMEOUT=180s` (refer to "Findings") |
| Images | Built by Cloud Build at commit `2a1159b` (amd64) |
| Load generator | k6 2.4.0 as a Job in the cluster (`deploy/k6/job.yaml`), with `bench/k6/llm.js` and `bench/workloads/` unchanged |

The k6 Job sends requests to the router Service in the cluster. A port-forward from the laptop would be the bottleneck. The project also has no free IP address for a load balancer.

**Measured node resources.** A llama node has 1.930 allocatable CPUs. The GKE DaemonSets request 0.301 CPU. Thus 1.629 CPU is free, and the 1.25-CPU pod fits with a margin of 0.379 CPU.

## Headline numbers

| Test | Result |
|---|---|
| Scale from zero, no llama node (3 runs) | First byte after **84.2 to 90.7 s** (median 84.7 s) |
| Scale from zero, node already there (3 runs) | First byte after **4.4 to 10.9 s** (median 5.2 s) |
| Autoscaling 0 → 3 under a ramp | 3 pods ready 190 s after the start of the load. Scale-down 3 → 2 → 1 → 0 as designed. |
| Routing policies, sessions, TTFT p50 | prefix-hash **2.0 s**, least-outstanding 18.9 s, round-robin **27.8 s** (at 2 sessions/min) |
| Kill 1 of 3 pods under load (3 runs) | 91 of 92 requests ok. The new pod was in the router **27 to 32 s** after the kill. |
| Batching, one pod at saturation (0.4 req/s) | `--parallel 4`: **17.6** output tokens/s, `--parallel 1`: 12.3 (+43%). `--parallel 8`: 16.3. |

## 1. Scale from zero (cold start)

Script: `bench/gke/run_coldstart.sh`. Data: [coldstart.csv](coldstart.csv), [coldstart.png](coldstart.png).

Method:

1. Set 0 replicas.
2. For a `cold_node` run, resize the llama pool to 0 nodes. For a `warm_node` run, keep the node of the run before.
3. Send one streamed chat request (16 tokens) through the router, and measure the time to the first byte.
4. Read the times of the phases from the node, the pod and the events. These times have a resolution of 1 s.

Times are seconds after the request. The values are the median, with the minimum and the maximum in brackets.

| Phase | cold_node | warm_node |
|---|---|---|
| Scaler sets 1 replica | 1.6 (1.1–1.7) | 1.6 (1.1–2.2) |
| Node created | 47.0 (45.5–48.9) | node exists |
| Pod scheduled | 48.0 (46.5–49.9) | 1.1 (0.7–1.5) |
| Image pull (530 MB) | 27.9 (27.5–28.2) | 0 (image on the node) |
| Container started | 80.9 (77.5–81.0) | 2.1 (1.7–2.5) |
| Pod Ready (model loaded, probe passed) | 84.0 (80.5–84.9) | 4.1 (2.7–4.5) |
| **First byte at the client** | **84.7 (84.2–90.7)** | **5.2 (4.4–10.9)** |

What the numbers show:

- The new node is the largest part (about 47 s). The image pull is the second part (about 28 s).
- The model load is short (about 2 s, then the readiness probe), because the model is in the image.
- From "pod Ready" to the first byte, the router needs 0.7 to 6.8 s. The router reads the DNS records each 2 s, but NodeLocal DNSCache keeps an empty answer for 5 s (refer to "Findings").
- All requests completed. The router held each request until a backend was ready. The longest hold was 90.7 s. This is less than `COLD_START_TIMEOUT` (180 s).
- In kind (image on the node, Apple M4), the median was 4.6 s. The warm_node runs on GKE are similar.

## 2. Autoscaling from 0 replicas and 0 nodes

Script: `bench/gke/run_autoscale.sh`. Data: [autoscale.csv](autoscale.csv) (5-second bins), [autoscale_decisions.csv](autoscale_decisions.csv) (each scaler decision), [autoscale.png](autoscale.png).

Method: the scaler runs with its default settings. k6 sends short prompts (64 tokens) with the `ramp` scenario: the rate increases from 0.2 to 2 req/s in 300 s. After the load, we observe the cluster for 420 s more.

| t (s) | Event |
|---|---|
| 0 | The load starts. 0 replicas, 0 llama nodes. |
| 10 | The scaler sets 1 replica (`cold_start`). The router holds the requests (`waiting_for_backend`, up to 50). |
| 60 | The first llama node exists. |
| 105 | The first pod is Ready. The router sends the held requests to it. |
| 110 | The scaler sets 3 replicas (`high_load`: 16 queued and 4 in flight on 1 replica). |
| 155 | 3 llama nodes exist. |
| 190 | 3 pods are Ready. The scaler holds at the maximum (`at_max`). |
| about 300 | The load stops. The router queues become empty. |
| +60 s steps | `low_load`: 3 → 2, then 2 → 1, 60 s apart. |
| 5 min after the last demand | `idle_to_zero`: 1 → 0. The cluster autoscaler then removes the empty nodes. |

The scaler made each decision as the design gives it. The `pods_starting` rule held further scale-ups while the new pods started.

The load was more than the capacity. After the first pod was ready, the pods served 172 answers in 261 s (approximately 0.66 req/s of 64-token answers). The ramp went to 2 req/s. Thus the router queues became full (16 for each backend), and the router answered 146 requests with 429. 172 requests completed, with a TTFT p50 of 49.7 s. There were no 5xx responses and no broken streams. The test shows the scaling path and the backpressure. It is not a latency result.

## 3. Routing policies

Script: `bench/gke/run_policies.sh`. Data: [policies.csv](policies.csv), [policies.png](policies.png).

Method: the same as `bench/run_policies.sh`.

- 3 llama-server pods. The scaler is stopped, so the count stays 3.
- For each cell, new pods (empty caches), a warmup of 8 s with short prompts, then 180 s of session arrivals. A session has 4 turns and a growing history. `MAX_TOKENS=32`, `THINK_S=1`.
- 2 rates: 2 and 3 sessions/min (0.0333 and 0.05 sessions/s). The rates are lower than in the local test, because one e2 thread is much slower than one M4 core. 3 sessions/min is near the capacity.
- 3 repetitions. The policy order rotates with the repetition.
- k6 `GRACEFUL_S=300`. A session takes approximately 2 minutes. Thus the sessions that start near the end of the 180 s can complete.

All 18 cells: no 429, no 5xx, no broken streams and no connection errors.

Mean of 3 runs, with the minimum and the maximum in brackets. Each run has 24 to 40 requests (6 to 10 sessions). **Use the TTFT p50 and the cache hit ratio for conclusions.** The p99 is one of the slowest 1 or 2 requests of a run, so it is not robust (refer to the notes below).

| Rate | Policy | TTFT p50 (s) | TTFT p99 (s) | Follow-up turn TTFT p50 (s) | Cache hit ratio | Served (req/s) |
|---|---|---|---|---|---|---|
| 2/min | round-robin | 27.8 (27.7–28.0) | 52.8 (51.3–54.0) | 27.0 (23.9–29.1) | 0.38 | 0.085 |
| 2/min | least-outstanding | 18.9 (15.1–26.6) | 36.2 (34.2–39.4) | 2.5 (2.0–3.5) | 0.46 | 0.097 |
| 2/min | **prefix-hash** | **2.0 (1.9–2.1)** | **28.6 (28.2–28.9)** | 1.9 (1.9–2.0) | **0.71** | 0.122 |
| 3/min | round-robin | 28.8 (28.0–29.5) | 62.9 (53.0–75.8) | 24.1 (15.1–29.4) | 0.41 | 0.105 |
| 3/min | least-outstanding | 6.7 (2.2–15.4) | 51.3 (34.0–62.1) | 2.2 (2.0–2.5) | 0.56 | 0.150 |
| 3/min | prefix-hash | 2.7 (2.1–3.7) | 43.3 (31.6–62.7) | 2.1 (2.0–2.1) | 0.69 | 0.158 |

What the numbers show:

- **The prefix cache is the largest effect on GKE.** The prefill of a session prompt (approximately 730 tokens or more) takes many seconds on one e2 thread. A follow-up turn on the same pod uses the KV cache of the earlier turns. Then its TTFT is approximately 2 s.
- **round-robin sends the next turn to a different pod.** Thus each turn does a full prefill, and the TTFT p50 is approximately 28 s.
- **prefix-hash** keeps a session on one pod. It has the highest cache hit ratio and the lowest TTFT p50.
- **least-outstanding** is between the two. Its result changes much between the runs (2.2 to 15.4 s at 3/min). A follow-up turn gets the cache only when the pod of the earlier turn is also the least busy pod. This occurs by chance, not by design.
- **The p99 is high for all policies (28 to 76 s), and it is not robust.** The first turn of each session has no cache. Its prefill waits for the other slots on a one-thread CPU. With 24 to 40 requests in a run, the p99 changes much between the runs. Example: prefix-hash at 3/min had a p99 of 31.6 s in one run and 62.7 s in a different run. Do not compare the policies with the p99.

## 4. Failure of one pod

Script: `bench/gke/run_failure.sh`. Data: [failure.csv](failure.csv) (1-second timeline), [failure_summary.csv](failure_summary.csv), [failure_recovery.csv](failure_recovery.csv), [failure.png](failure.png).

Method: 3 pods, `least-outstanding`, 0.25 req/s of short prompts (64 tokens) for 120 s. At 40 s, `kubectl delete pod --grace-period=0 --force` on one pod. Kubernetes starts the replacement pod.

| Run | Requests | Failed | Router retries | Replacement Ready (s after kill) | Dead pod out of the router (s) | New pod in the router (s) |
|---|---|---|---|---|---|---|
| 1 | 31 | 0 | 1 | 3.6 | 4.9 | 32.0 |
| 2 | 31 | 1 (a broken stream) | 0 | 4.6 | 4.9 | 30.0 |
| 3 | 30 | 0 | 0 | 3.7 | 4.9 | 27.0 |

What the numbers show:

- 91 of 92 requests completed. The failed request was a stream that ran on the killed pod. The router cannot retry a stream after the first byte. A request that had not started on the pod went to a different pod (one retry in run 1).
- The router removed the dead pod after 4.9 s, from its health checks.
- The replacement pod was Ready in approximately 4 s, because the node and the image were already there. But the router used it only after 27 to 32 s. The cause is DNS caching (refer to "Findings").
- The TTFT p50 stayed between 0.4 and 0.6 s before, during and after the failure. At this rate, 2 pods have sufficient capacity.

`bench/failure.py` gives `rejoined_after_restart_s` from the restart event. On GKE, the router still counted the killed pod as healthy at the time of the restart event. Thus that column is not the recovery time. Use `failure_recovery.csv`.

## 5. Batching

Script: `bench/gke/run_batching.sh`. Data: [batching.csv](batching.csv), [batching.png](batching.png).

Method: the same as `bench/run_batching.sh`, with one difference: 1 thread, not 3.

- One llama-server pod on its own node. k6 sends requests to the pod IP directly (no router).
- For each `--parallel` value (1, 2, 4, 8), a new pod with `LLAMA_ARG_N_PARALLEL` and `LLAMA_ARG_CTX_SIZE = parallel × 2048`.
- Short prompts, 64 output tokens, streamed. 90 s for each rate, `GRACEFUL_S=30`.
- Rates 0.05, 0.1, 0.2 and 0.4 req/s. 2 repetitions.

One request alone takes approximately 4.9 s (approximately 13 output tokens/s). Up to 0.2 req/s, all `--parallel` values serve the full rate. The only difference is the queue: at 0.2 req/s, `--parallel 1` has a TTFT p50 of 0.8 s, and `--parallel 4` has 0.16 s.

At 0.4 req/s the pod is overloaded with each setting. This rate shows the maximum throughput. Mean of 2 runs (minimum and maximum in brackets):

| `--parallel` | Served (req/s) | Output tokens/s | Mean batch size | TTFT p50 (s) | TTFT p99 (s) |
|---|---|---|---|---|---|
| 1 | 0.19 | 12.3 | 1.0 | 29.5 (29.3–29.6) | 59.1 |
| 2 | 0.24 | 15.5 | 2.0 | 19.2 (18.8–19.5) | 41.1 |
| **4** | **0.28** | **17.6** | 3.7 | 11.3 (11.3–11.3) | 25.6 |
| 8 | 0.25 | 16.3 | 6.1 | 6.6 (6.0–7.1) | 18.3 |

What the numbers show:

- **Batching increases the throughput, but only to 4 slots.** One decode step reads all the weights. With 4 slots, one read makes approximately 4 tokens. Thus 4 slots give 43% more tokens/s than 1 slot.
- **8 slots give no more throughput on one thread.** The compute for 8 sequences in each step is larger than the saving on the memory reads. The throughput decreases a little (16.3 tokens/s).
- **More slots decrease the TTFT under overload.** A request starts earlier when more slots are free. But each token comes more slowly. The total time of a request is the lowest at 4 slots. The e2e p50 is 24.3 s at 4 slots, 34.4 s at 1 slot and 32.4 s at 8 slots.
- The deployed setting (`--parallel 4`) is thus the best of the four on this node.

## Findings

1. **The router stream-idle timeout was too short for this CPU.** In the first policy cell, the router stopped 7 healthy streams (`router_backend_timeouts_total{kind="stream_idle"} 7`, k6: `unexpected EOF`). The model server sends the first chunk at once. Then it sends no bytes during the prefill. With 4 slots that prefill long prompts on one thread, the prefill took more than the 30 s default. We set `BACKEND_STREAM_IDLE_TIMEOUT=180s` in `deploy/base/router.yaml` and ran the cell again. The results above use 180 s.
2. **GKE DNS caching delays the router.** NodeLocal DNSCache caches the answers for `cluster.local` (`success 30`, `denial 5` in its Corefile). The router reads the headless-Service records each 2 s, but it can get an answer that is up to 30 s old. A new pod thus joins the router up to 30 s late, and a cold start gets up to 5 s more. A fix: the router reads the EndpointSlices of the Service through the Kubernetes API (a watch), not DNS. **Status:** the router now does this (`DISCOVERY_MODE=endpointslices`, DESIGN.md section 5.8). This run used DNS. We did not run it again, so the effect on GKE is not measured.
3. **One e2 thread is slow.** One Broadwell hyperthread gives approximately 13 output tokens/s for one request, and 17.6 tokens/s with 4 slots busy. The rates in this document are thus much lower than in the local results. The shape of the results (which policy wins, where the queue grows) is the comparison, not the absolute numbers.
4. **A rolling update needs `maxSurge: 0` on a full pool.** With 3 replicas and a maximum of 3 nodes, a surge pod gets no node. The gke overlay uses `maxSurge: 0, maxUnavailable: 1`.

## Caveats

- **Few repetitions.** Policies: 3 runs for each cell. Batching: 2 runs. Failure: 3 runs. Cold start: 3 cold-node runs and 3 warm-node runs. The min..max ranges in the tables show the spread.

- One cluster, one day, one zone. The CPU platform was Intel Broadwell on all nodes. Other e2 nodes can get AMD or newer Intel CPUs.
- The min..max range is not a confidence interval.
- k6 runs on the system node, next to the router. At these rates, k6 uses little CPU.
- The failure analysis joins the k6 times (clock of the k6 pod) and the router samples (clock of the laptop). Both use NTP. We did not correct the difference.
- The coordinator stopped the policy runner during the run (at 21:55 UTC), because only 2 repetitions were planned. We ran the 3 missing cells (rate 3/min, repetition 3) again and added them to the CSV. Thus the policy results have 3 repetitions.

## Cost of the run

| Item | Value |
|---|---|
| Cloud Build | 1 build, 35.6 min (llama-server 34.7 min, scaler 7.1 min, router 3.0 min, at the same time), default e2-standard-2 machine. In the free tier (2,500 build-minutes each month). |
| Cluster lifetime | 19:49:27 to 23:37:52 UTC: **3 h 48 min** (`make up` to the end of `make down`) |
| System node | approximately 3.75 node-hours |
| llama nodes | approximately 8.1 node-hours. This is an estimate from the timeline. 3 nodes ran during the policy and failure tests, and 1 node during the batching test. |
| VMs | approximately 11.9 node-hours × 0.067 USD = **0.79 USD** |
| Disks and IP addresses | approximately 11.9 node-hours × (0.0055 + 0.005) USD = 0.12 USD |
| GKE cluster fee | 3.8 h × 0.10 USD = 0.38 USD. The GKE free tier credit pays for one zonal cluster. |
| Artifact Registry | approximately 0.6 GB of images: a few cents each month, until the repository is deleted |
| **Total** | **approximately 0.91 USD** without the cluster fee, approximately 1.29 USD with it. The free-trial credits pay for all of it. |

The prices are approximate list prices. The billing report of the project gives the exact value after 1 to 2 days.

After `make down`, these commands returned no items:

- `gcloud container clusters list`
- `gcloud compute instances list`
- `gcloud compute disks list`
- `gcloud compute addresses list`
- `gcloud compute forwarding-rules list` (no load balancer)
- `gcloud compute routers list` (no Cloud NAT)

A second `make down` reported "Nothing to delete".
