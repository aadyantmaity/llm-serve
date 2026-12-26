# Results on GKE: EndpointSlice discovery and 2 routers

These results come from a real GKE cluster on 2026-12-26. This run tests two changes:

- The router finds the llama-server pods with an EndpointSlice watch, not with DNS (DESIGN.md, section 5.8).
- GKE runs 2 router replicas. The scaler adds the load of all routers (DESIGN.md, section 5.22).

This run is small. It has only the autoscale, cold-start and failure suites. The earlier results, with DNS discovery and 1 router, are in [../gke/README.md](../gke/README.md). The settings are in [meta.json](meta.json).

## Setup

The cluster, the node pools and the llama-server pods are the same as in [../gke/README.md](../gke/README.md): e2-standard-2 nodes, 1 thread, `--parallel 4`. The differences:

| Item | Earlier run (2026-12-13) | This run (2026-12-26) |
|---|---|---|
| Discovery in the router | DNS, each 2 s | EndpointSlice watch (`DISCOVERY_MODE=endpointslices`) |
| Router replicas | 1 | 2 |
| Scaler load source | One URL (`svc/router`) | Each router pod (`ROUTER_SERVICE=router-headless`) |
| How the scripts read the router | A port-forward to one router | Each router pod through the API server proxy (`bench/gke/routers.py`) |
| Images | Commit `2a1159b` | Router `5993876`, scaler `ef88b77`, llama-server unchanged |

Cluster time: approximately 27 min. Estimated cost: approximately 0.17 USD.

## Headline numbers

| Test | Earlier run (DNS, 1 router) | This run (EndpointSlices, 2 routers) |
|---|---|---|
| Kill 1 of 3 pods: the router stops using the killed pod | 4.9 s (3 runs) | **Less than approximately 1 s** (3 runs) |
| Kill 1 of 3 pods: the new pod is in the router | 27 to 32 s after the kill | **4.1 to 5.1 s** after the kill (3 runs) |
| Kill 1 of 3 pods: the new pod is Ready | 3.6 to 4.6 s | 3.9 to 4.9 s |
| Kill 1 of 3 pods: failed requests | 1 of 92 | 2 of 91 |
| Autoscale 0 → 3 under a ramp | 0 errors (5xx), 146 × 429 | **4 errors (502)**, 44 × 429. Refer to "Finding: 502 with 2 routers". |

## 1. Failure: kill 1 of 3 pods under load

Script: `bench/gke/run_failure.sh`, 3 runs, 0.25 req/s, `least-outstanding`. Data: [failure.csv](failure.csv), [failure_summary.csv](failure_summary.csv), [failure_recovery.csv](failure_recovery.csv), [failure.png](failure.png).

`failure_recovery.csv` comes from `bench/gke/failure_recovery.py`, the same script as for the earlier run:

| Run | Pod Ready (s after the kill) | Ejected (s) | New pod in the router (s) |
|---|---|---|---|
| 1 | 3.9 | 0.1 | 4.1 |
| 2 | 4.9 | 0.1 | 5.1 |
| 3 | 3.9 | 0.1 | 4.1 |

Result:

- The new pod is in the router approximately 0.2 s after it is Ready. With DNS, the delay after Ready was 23 to 28 s. The cause was NodeLocal DNSCache.
- The router stops using the killed pod at once. The forced delete removes the endpoint from the EndpointSlice. With DNS, the router noticed the kill only from its health probes (4.9 s).
- 2 requests failed. Each was a stream in progress on the killed pod. The router cannot move a stream after its first byte. This is the same as in the earlier run.

**Sample resolution.** Each sample asks 2 router pods through the API server, so one sample takes approximately 1 s. The time of a sample is the time at its start. Thus "0.1 s" means "in the first sample after the kill", that is, less than approximately 1 s. The earlier run read one router through a port-forward and had a finer resolution.

## 2. Autoscale 0 → 3 under a ramp

Script: `bench/gke/run_autoscale.sh`, ramp to 1 req/s for 240 s, then 120 s without load. Data: [autoscale.csv](autoscale.csv), [autoscale.png](autoscale.png).

- The scaler read both routers in all samples (`routers: 2`).
- It scaled 0 → 1 at 19.8 s, 1 → 3 at approximately 124 s, then 3 → 2 → 1 after the load stopped. The scale-down to 0 needs 5 min without demand. The run stopped before that.
- 3 pods were ready at approximately 217 s. The earlier run had 190 s. Most of the time is the new llama nodes, and the node creation time changes from run to run.
- k6: 77 ok, 44 × 429, 4 × 502, 6 dropped iterations.

### Finding: 502 with 2 routers

The 4 errors are a real problem of the 2-router setup. DESIGN.md, section 5.22 names this risk. The samples and the router code show the most likely cause. We did not keep the router logs, so this is not confirmed.

1. Each router sends up to `MAX_INFLIGHT_PER_BACKEND` = 4 requests to a pod. With 2 routers, the one ready pod had 8 requests in progress (`inflight: 8` in the samples). The pod has 4 slots (`--parallel 4`). The other 4 requests waited inside llama-server.
2. A request that waits inside llama-server gets no response headers. After 30 s, `BACKEND_FIRST_BYTE_TIMEOUT` stopped one of these requests.
3. The router treats a timeout before the first byte like a backend that does not answer. It ejected the pod (passive ejection, `router/internal/proxy/server.go`).
4. That router then had no backend for a few seconds (sample at 150 s: `healthy_backends: 0`, `waiting_for_backend: 34`). 4 requests that had waited 65 to 134 s failed together with 502 at 142 s.

With 1 router, requests above the limit wait in the router queue. A timeout before the first byte cannot occur there. Thus the earlier run had no 502.

**Fix (not done yet).** Possible fixes:

- Set `MAX_INFLIGHT_PER_BACKEND` to `--parallel` divided by the number of routers (2 for 2 routers) in the GKE overlay. Then no request waits inside llama-server.
- Or do not eject a backend after a timeout before the first byte when the backend has more requests in progress than slots.

We did not test a fix in this run.

## 3. Cold start

Script: `bench/gke/run_coldstart.sh` and the first pod of the autoscale run. Data: [coldstart.csv](coldstart.csv).

| Kind | Result |
|---|---|
| `autoscale_first` (from 0 nodes, during the ramp) | First byte after 119.8 s. Node created after 69.5 s, pod Ready after 119.5 s. |
| `warm_node` (1 run) | **Not valid.** The request failed after 1.07 s without an HTTP response (`http_code` 000). |

- `autoscale_first` is not the same test as `cold_node` in the earlier run (84.7 s median). It starts with the k6 ramp, so the first request comes later, and the node and the image times change from run to run. One run is not sufficient to compare.
- We do not know why the `warm_node` request failed. The cluster was deleted before we could read the router logs. Possible causes are the port-forward and the router hold path at 0 backends. The row stays in `coldstart.csv` with `http_code` 000. Do not use it. Thus this folder has no `coldstart.png`.

## Conclusions

- The EndpointSlice watch works on GKE. A new pod gets traffic approximately 4 to 5 s after a kill, not 27 to 32 s. The killed pod leaves the routing set at once.
- The scaler reads and adds the load of 2 routers correctly.
- With 2 routers and the per-router limit of 4, a pod gets more requests than slots. This caused 4 × 502 in the autoscale test. The limit must change before 2 routers are the default. The GKE overlay now sets 2 for each router. A new run had 0 × 502: [../gke-2routers-limit2](../gke-2routers-limit2/README.md).
