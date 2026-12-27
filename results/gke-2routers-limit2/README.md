# GKE: 2 routers, limit of 2 for each router (2026-12-25)

This run tests one change: the GKE overlay sets `MAX_INFLIGHT_PER_BACKEND=2` for each of the 2 routers. Thus the 2 routers together send a maximum of 4 requests to a pod, the same as `--parallel`. The earlier run with a limit of 4 is in [../gke-2routers/README.md](../gke-2routers/README.md).

The cluster, the image and the test are the same as in that run: autoscale suite only, ramp to 1 req/s for 240 s, then 120 s without load. Cluster time: about 18 min.

## Result

| | Limit 4 for each router | Limit 2 for each router (this run) |
|---|---|---|
| ok | 77 | 80 |
| 5xx | **4 × 502** | **0** |
| 429 | 44 | 48 |
| Dropped iterations | 6 | 3 |
| TTFT p50 / p95 (ok requests) | 97.1 s / 194.9 s | 106.0 s / 179.5 s |
| Inflight, all routers, 3 pods healthy (scaler log) | 8 to 9 | 4 |

The 502s did not occur. The 429 count is almost the same. One run is not sufficient to show that the 502s cannot occur, but the cause (a pod with more requests than slots) cannot occur with this setting.

## The data is incomplete

The sampler of `run_autoscale.sh` stopped after 130 s. It took `items[0]` of the llama-server pods to save the first pod. That pod was Pending and had no node, `kubectl get node ""` failed, and `set -e` stopped the sampler. Then the run stopped before it wrote coldstart.csv. The script is now fixed: it takes a Ready pod, and a failed kubectl call does not stop the sampler.

- [autoscale.csv](autoscale.csv) has only the first 130 s. There is no plot.
- The k6 numbers above are complete.
- [scaler.log](scaler.log) has each scaler decision. It gives the scaling times: cold start at 48 s, 1 → 3 at 144 s, 3 pods healthy at 250 s, 3 → 2 at 398 s, 2 → 1 at 460 s (t = 0 is the scaler start).

## Finding: queued requests do not move to new pods

The TTFT is high in both runs (p50 about 100 s), and the cause is not the router count. The scaler log shows it. When 3 pods are healthy, the routers still have 32 queued requests and only 4 in flight. The 2 new pods are almost idle.

The router puts a request in the queue of one backend when the request arrives. It moves a queued request only when its backend is ejected or removed (`backend/pool.go`). A new backend gets only new requests. Thus the requests that arrived during the cold start wait for the first pod, also when 2 other pods are free.

A fix: when a backend has a free slot and its queue is empty, it takes the oldest request from the longest queue of another backend. This is now done (`Pool.Rebalance`, DESIGN.md 5.5). It is not measured on GKE yet.
