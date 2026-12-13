# Results

This folder contains the benchmark results. Each CSV file has a `.meta.json` file next to it. The meta file records the machine, the software versions, the model sha256 and the run configuration. The scripts are in [`bench/`](../bench/README.md).

There are two sets of results:

| Set | Where | Purpose |
|---|---|---|
| GKE | [`gke/`](gke/README.md) | The headline numbers: routing policies, batching, cold start from zero nodes, autoscaling and replica failure on the real target. |
| Local | This folder | Tests that do not need the target hardware: replica failure, router overhead and cold start on kind. |

## Local results

Machine: Apple M4 (4 performance cores, 6 efficiency cores), 16 GB, macOS. The power state of each test is in the "Measurement incident" section. llama-server is llama.cpp `b13235`, CPU only (`-ngl 0`), with Qwen2.5-0.5B-Instruct Q4_K_M.

### Replica failure under load

File: [`failure.csv`](failure.csv), [`failure_summary.csv`](failure_summary.csv), [`failure.png`](failure.png).

Method: 3 llama-server processes (1 thread each) are behind the router, with steady load. The script kills one server with SIGKILL at 40 s. It starts the server again at 80 s. The test ran 3 times.

| Measurement | Run 1 | Run 2 | Run 3 |
|---|---|---|---|
| Requests | 121 | 120 | 121 |
| Failed requests | 1 (0.83%) | 1 (0.83%) | 1 (0.83%) |
| Time until the router removed the dead server | 2.09 s | 1.92 s | 2.09 s |
| Time until the restarted server received requests again | 1.18 s | 1.92 s | 1.16 s |

The failed request in each run was the stream on the killed server. The router does not retry a stream after it sends the first byte, because the client already has part of the answer.

### Router overhead

File: [`router_overhead.csv`](router_overhead.csv), [`router_overhead.png`](router_overhead.png).

Method: k6 sends requests to the fake backend (`router/cmd/fakebackend`) directly, and then through the router. The fake backend has a fixed 10 ms time to first token. This test measures only the cost of the router.

| Rate (requests/s) | TTFT p50, direct | TTFT p50, through the router | Added time |
|---|---|---|---|
| 50 | 10.48 ms | 10.77 ms | 0.29 ms |
| 200 | 10.26 ms | 10.49 ms | 0.23 ms |
| 500 | 10.12 ms | 10.18 ms | 0.06 ms |

All requests succeeded at all rates. One run at each rate.

### Cold start on kind

File: [`coldstart-kind.csv`](coldstart-kind.csv).

Method: the llama-server Deployment is at 0 replicas. The script sends one request through the router. The router holds the request. The scaler sets 1 replica. The time is from the request to the first byte of the response. The image was already on the node, so this time does not include an image pull or a new node.

| Measurement | Value |
|---|---|
| Runs | 5, all HTTP 200 |
| Time to first byte | 3.58, 4.49, 4.67, 4.58, 4.71 s (median 4.58 s) |

For the cold start from zero nodes on GKE, refer to [`gke/`](gke/README.md).

## Measurement incident

The first local batching and routing-policy runs ran on battery power. On battery, this Mac uses Low Power Mode, which slows llama.cpp. The bench agent found the problem with `pmset -g log`: the Mac used battery power until 10:40 local time. A later run on AC power decoded approximately 2 times faster with the same settings.

We removed those results (commit `9208069`). The routing-policy and batching numbers now come from GKE. The replica failure and router overhead tests started after 10:40, so they ran on AC power.

The kind cold-start test ran at approximately 01:45 local time, also on battery. Most of that time is pod scheduling and model load, not token generation, so Low Power Mode has less effect. But the time can be shorter on AC power. Use the GKE cold-start numbers as the reference.

The scripts now stop if the Mac is on battery or in Low Power Mode. They also wait for an idle machine before each measurement, and they record the power state in the meta file.
