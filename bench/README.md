# Benchmarks

This directory contains the benchmark tools of llm-serve. The results go to `results/`. Each number that we publish comes from one of these scripts.

## Contents

| Path | Function |
|---|---|
| `workloads/gen.py` | Makes the prompt sets `short.json` and `sessions.json`. The seed is fixed, so the files are always the same. |
| `k6/llm.js` | The k6 load script. It has three arrival patterns and two workloads. |
| `run_policies.sh` | Compares the routing policies on multi-turn sessions. Writes `results/policies.csv`. |
| `run_batching.sh` | Sweeps `--parallel` and the arrival rate on one llama-server. Writes `results/batching.csv`. |
| `run_failure.sh` | Kills one llama-server under load and starts it again. Writes `results/failure.csv` and `results/failure_summary.csv`. |
| `run_router_overhead.sh` | Compares k6 → fakebackend with k6 → router → fakebackend. Writes `results/router_overhead.csv`. |
| `summarize.py` | Makes one CSV row from one k6 run. |
| `promstats.py` | Reads Prometheus text. Calculates histogram quantiles from bucket deltas. |
| `failure.py` | Samples the router each second. Makes the failure timeline. |
| `meta.py` | Writes the machine info and the run settings to `results/<suite>.meta.json`. |
| `plot.py` | Makes the PNG files in `results/` from the CSV files. |
| `lib.sh` | Shell functions that the `run_*.sh` scripts use. |

## Quick start

Install k6 and Go. Build llama-server and get the model (refer to `docs/design/model-server.md`). Then do these steps:

1. Make a Python environment for the plots.
2. Run a suite.
3. Make the plots.

```sh
python3 -m venv bench/.venv && bench/.venv/bin/pip install -r bench/requirements.txt
bench/run_batching.sh
bench/.venv/bin/python bench/plot.py
```

Each script reads its settings from environment variables. The first lines of each script show the variables and their default values.

To test a script without the model, set `FAKE=1`. The script then starts `fakebackend` processes and not llama-server:

```sh
FAKE=1 REPS=1 RATES=1 DURATION_S=5 WARMUP_S=3 bench/run_policies.sh
```

The scripts use ports 18000-18199. Thus they do not use the ports of docker compose (8000, 8080). If a port is in use, the script stops.

The raw output of each run goes to `bench/out/` (git ignores it). The CSV files and the PNG files go to `results/`.

## Workloads

| Workload | One k6 iteration | Prompt | Output |
|---|---|---|---|
| `short` | One request | One user message. With the chat template, approximately 35-40 prompt tokens. The prompts are independent. | `MAX_TOKENS` = 64 |
| `sessions` | One session: 4 requests in sequence | A long system prompt (955-1,000 tokens, measured with llama-server), then the conversation | `MAX_TOKENS` = 32 for each turn |

The `sessions` workload operates as follows:

- The system prompt is a support-agent instruction block. It contains a customer record and an order history.
- Turn *n* sends the system prompt, all earlier turns and the new question. A chat client does the same.
- The history contains canned assistant replies, not the real model output. Thus all runs send the same tokens. The history does not depend on the model.
- Between two turns, the session waits `THINK_S` (1 s).
- The script puts a unique line `Session <run>-<n>` at the start of each system prompt. Thus two sessions never have the same token prefix. Only the turns of one session share a prefix.
- Each request has the header `X-Session-ID`. The `prefix-hash` policy uses it as the routing key.

**Why unique sessions?** Many real applications use one system prompt for all users. In that case, each server caches the shared prompt after some requests, and all policies get cache hits. The routing policy is then not important. A per-session context (a document, a customer record, a long chat) is the case where routing decides the cache hits. We measure that case and we state this choice.

**Fixed output length.** Each request sets `max_tokens` and `ignore_eos: true`. `ignore_eos` is a llama.cpp extension. The server then always generates exactly `max_tokens` tokens. Thus each request has the same decode work in all runs. `temperature` is 0.

## Prompt caching in llama-server b13235

We read the server source (`tools/server/server-slot-sched.cpp` and `server-context.cpp`). These are the rules:

1. **`cache_prompt` is on by default.** A slot keeps the KV cache of its last prompt and its output. For a new request on that slot, the server keeps the longest common prefix (LCP) of the tokens. It computes only the remaining tokens.
2. **Slot selection by similarity.** For each free slot, the server calculates `LCP / new prompt length`. It selects the slot with the highest value, if the value is more than `--slot-prompt-similarity` (default 0.1). If no slot matches, the server selects an empty slot or the least recently used slot.
3. **Host-RAM prompt cache (`--cache-ram`).** Before the server gives a slot to a different prompt, it can save the old KV state to RAM. Later, it can load the best-matching saved state into a slot. The default limit is 8192 MiB. The Docker image sets 512 MiB, and the benchmarks use the same value. One 1,000-token state uses approximately 12 MiB (12 KiB for each token). Thus 512 MiB holds approximately 40 states of that size.
4. **`--cache-reuse` is off (0).** This function moves matching chunks that are not at the start of the prompt (KV shifting). Our prompts share a prefix only, so this function is not necessary.
5. **The cache is local to one process.** A server never uses the cache of a different server.

Thus a follow-up turn gets a cache hit when **the same server** has the earlier turns of the session, in a slot or in its RAM cache. Under `prefix-hash`, all turns of a session go to one server (if that server is not overloaded). Under `round-robin` and `least-outstanding`, a turn goes to a random server. With N servers, the chance that the server has seen the session is lower. The RAM cache also loses old states when many sessions are active.

The response shows the result for each request:

- `usage.prompt_tokens_details.cached_tokens` and `timings.cache_n`: the prompt tokens from the cache.
- `timings.prompt_ms`: the time to compute the remaining prompt tokens.

The k6 script records both values. The CSV column `cache_hit_ratio` is cached prompt tokens divided by all prompt tokens.

## Time to first token (TTFT)

k6 reads the full HTTP response before the script gets it. Thus k6 cannot give the time of the first SSE event in the body.

The k6 value `http_req_waiting` (request sent → first response byte) is **not** the TTFT. We measured this on llama-server b13235 with a streamed request:

| Event | Time after the request |
|---|---|
| Response headers | 3-4 ms |
| First SSE event (first token) | 99-146 ms |

llama-server sends the headers before it processes the prompt. The router copies the backend headers when they arrive, so the router does the same.

Thus the k6 script calculates the TTFT from two values:

```
TTFT = e2e (k6: request sent -> last byte) - timings.predicted_ms (llama-server)
```

- `timings.predicted_ms` is the time from the first token to the last token (`t_gen_last - t_prompt_last` in `server-common.h`). The first token comes from the last prompt batch.
- Thus the remainder is the time from the request to the first token, as the client sees it. It includes the network, the router, the queue and the prompt processing.
- A backend without `timings` (`fakebackend`) gives no `predicted_ms`. Then the script uses `http_req_waiting`. `fakebackend` sends its headers together with the first token, so that value is correct for it.

**Cross-check.** The router histogram `router_time_to_first_byte_seconds` records the time of the first *body* byte, which is the first token. The script scrapes the router before and after each run. `promstats.py` subtracts the two scrapes. In a test with one llama-server and the `sessions` workload, the means agreed:

| Source | Mean TTFT |
|---|---|
| k6 (e2e - predicted_ms) | 1017.1 ms |
| Router histogram (`_sum / _count`) | 1016.6 ms |

The histogram quantiles are not exact. The buckets double in size (250 ms, 500 ms, 1 s, 2.5 s, 5 s). `promstats.py` uses linear interpolation in a bucket, like PromQL `histogram_quantile()`. In the same test, the true p50 was 547 ms and the bucket estimate was 500 ms. The true p99 was 2.59 s and the bucket estimate was 4.85 s. Thus the CSV files contain the router values as a cross-check only. The plots and the headline numbers use the k6 values.

## Method

| Choice | Reason |
|---|---|
| **Open arrival model** (`constant-arrival-rate`) | k6 starts iterations on a schedule. It does not wait for earlier requests. With a closed model (N users in a loop), a slow server also slows the load generator, and the overload does not show ("coordinated omission"). If k6 has no free VU, it counts a dropped iteration. |
| **Fresh servers for each policy run** | Each (rate, policy, repetition) cell starts new llama-servers. Thus no cell gets cache hits from an earlier cell. |
| **Warmup with different sessions** | Before each measurement, a short run uses a different `RUN_ID`. It warms the processes but shares no prefix with the measured sessions. |
| **Rotated order** | The policy order changes with each repetition. The overhead test alternates direct and router. Thus a slow change of the machine (heat, background work) does not always affect the same variant. |
| **3 repetitions, min..max error bars** | Each point in a plot is the mean of the repetitions. The error bars show the lowest and the highest repetition. With 3 values, a standard deviation gives little information. |
| **Exact percentiles** | k6 keeps all samples. Its p50, p90 and p99 are exact. With approximately 200 requests in a run, a p99 depends on 2 or 3 requests. Thus we report p99 together with p50 and the spread. |
| **CPU only, fixed threads** | llama-server runs with `-ngl 0` (no Metal offload) and fixed `--threads`. The deployed image is CPU only, so these numbers have the correct shape. The total number of llama.cpp threads stays below the number of cores, so k6 and the router have free cores. |
| **Throughput** | `served_req_per_s` is the number of successful requests divided by the k6 run time. The run time includes the drain of the requests in progress at the end. Thus this value is a little lower than the offered rate, also without overload. A point is overloaded when its served rate is clearly lower than its offered rate, or when it has dropped iterations. |

### Several routers (GKE)

GKE runs 2 router replicas. A port-forward to `svc/router` connects to one router pod only. Thus the GKE runners do not read the router through a port-forward. `bench/gke/routers.py` reads `/internal/load` and `/metrics` of each router pod through the API server proxy.

| Value | How the runners combine the routers |
|---|---|
| `queued`, `inflight`, `waiting_for_backend` | The sum. Each request is in exactly one router. |
| `healthy_backends`, `total_backends` | The minimum. "N healthy" means that every router sees N. An ejection shows at the first router that ejects. |
| Counters and histograms in `/metrics` | The sum. `promstats` adds the series of all routers. |

If one router does not answer, the sample is empty. A partial sum would look like a drop in load. The GKE results from before this change used 1 router.

### Machine limits

The M4 has 4 performance cores and 6 efficiency cores. macOS does not let a process select its cores. llama.cpp threads wait for each other after each matrix operation. If one thread runs on an efficiency core, all threads of that server become slower. The `results/README.md` file states the thread settings of each suite and this limit.

## CSV columns

`summarize.py` writes the same measured columns for each suite. Its docstring describes each column. The first columns are the settings of the cell (for example `policy`, `rate_sessions_per_s` and `rep`). Each CSV has a file `<name>.meta.json`. It contains the date, the git commit, the CPU, the core counts, the llama.cpp commit, the model sha256, the k6 version and all settings.

## Smoke tests

We ran each script with `FAKE=1` and short durations. The results:

| Script | Result |
|---|---|
| `k6/llm.js` (`steady`, `ramp`, `spike`) | All requests OK. TTFT p50 51.5 ms with a 50 ms fake TTFT (`fakebackend` uses the `http_req_waiting` path). The iteration counts agree with the arrival pattern (ramp 99, spike 559). |
| `run_router_overhead.sh` | Direct TTFT p50 10.3-10.4 ms. Through the router 10.5-10.7 ms. |
| `run_policies.sh` | 6 cells, all requests OK, the policy order rotates. |
| `run_batching.sh` | The CSV has the overload points (served rate lower than offered rate, dropped iterations). |
| `run_failure.sh` | 2 streams broke at the kill (`aborted`). The router ejected the backend after 0.9 s. The restarted backend joined again 0.8 s after its start. |
| `plot.py` | Made all four PNG files from the smoke-test CSV files. |
