# Model server design (llama-server + Qwen2.5-0.5B)

The model server is a stock **llama.cpp `llama-server`** with one small model
baked into its image. We don't write custom server code. The decisions are
about which model, how it ships, and how the server is tuned.

| What | Value |
|---|---|
| llama.cpp release | **`b13235`** (commit `6790357d4f99d81e3ead72b4e7f64e33467d6066`) |
| Image base | `ghcr.io/ggml-org/llama.cpp:server-b13235` (multi-arch: amd64, arm64) |
| Model | `Qwen/Qwen2.5-0.5B-Instruct-GGUF`, file `qwen2.5-0.5b-instruct-q4_k_m.gguf` |
| HF revision | `9217f5db79a29953eb74d5343926648285ec7e67` |
| Model sha256 | `74a4da8c9fdbcd15bd1f6d01d621410d31c6fc00986f5eb687824e7b93d7a9db` (491,400,032 bytes) |
| Port | 8080 |

## Quick start

```bash
# native build (Mac dev; Metal is used locally, the deployed image is CPU only)
git clone --depth 1 --branch b13235 https://github.com/ggml-org/llama.cpp third_party/llama.cpp
cmake -S third_party/llama.cpp -B third_party/llama.cpp/build -DCMAKE_BUILD_TYPE=Release \
      -DLLAMA_OPENSSL=OFF -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF
cmake --build third_party/llama.cpp/build --config Release -j 8 --target llama-server

scripts/download-model.sh          # -> models/model.gguf, sha256-verified, idempotent
scripts/run-llama-local.sh         # -> http://127.0.0.1:8080

# container (CPU only, model baked in)
docker build -f docker/llama-server/Dockerfile -t llama-server:dev .
docker run --rm -p 8080:8080 llama-server:dev
```

`-DLLAMA_OPENSSL=OFF`: on this Mac, CMake found an x86_64 OpenSSL in the
legacy `/usr/local` Homebrew, and the arm64 link failed. HTTPS is only used for
llama-server's built-in "download a model from a URL" feature, which we don't
use, so we turn it off. The build takes about 2 minutes on an M4 with
`-j 8 --target llama-server`.

## Configuration: every knob is an env var

llama-server reads every flag from an environment variable as well
(`--parallel` is `LLAMA_ARG_N_PARALLEL`, and so on; `llama-server --help` lists
each one). We use that one mechanism everywhere. The local script, the
Dockerfile `ENV` defaults and (later) the k8s manifest all set the same
`LLAMA_ARG_*` names. So the batching benchmark can sweep parameters with
`docker run -e ...` or a manifest patch and never rebuild. Command-line args
still work too, because the image ENTRYPOINT is `llama-server` itself.
If both are set, the command-line arg wins. This was checked in the container:
`docker run -e LLAMA_ARG_N_PARALLEL=8 -e LLAMA_ARG_CTX_SIZE=16384 llama-server:dev --threads 2`
logs `n_threads = 2`, `n_slots = 8, n_ctx_slot = 2048`.

| Env var | Image default | Local default | Why |
|---|---|---|---|
| `LLAMA_ARG_N_PARALLEL` | 4 | 4 | Number of slots, i.e. requests decoded together in one batch. |
| `LLAMA_ARG_CTX_SIZE` | 8192 | 8192 | Total KV-cache tokens, **split across slots**: 2048 each. |
| `LLAMA_ARG_CONT_BATCHING` | 1 | 1 | New requests join the running batch between decode steps (the default; set explicitly for clarity). |
| `LLAMA_ARG_KV_UNIFIED` | 0 | 0 | One fixed KV partition per slot, so per-slot context is exactly ctx/parallel (see below). |
| `LLAMA_ARG_THREADS` | 3 | auto | Compute threads. See "Threads vs cores". |
| `LLAMA_ARG_N_GPU_LAYERS` | 0 | default (Metal) | Deployment target has no GPU. Set to 0 locally to mimic it. |
| `LLAMA_ARG_CACHE_RAM` | 512 | default (8192) | Caps the host-RAM prompt cache in MiB (see "Surprises"). |
| `LLAMA_ARG_ENDPOINT_METRICS` | 1 | 1 | Turns on Prometheus `/metrics` on the server. |
| `LLAMA_ARG_HOST` / `PORT` | 0.0.0.0 / 8080 | 127.0.0.1 / 8080 | |

### KV cache per slot = ctx / parallel

llama-server allocates **one** KV cache of `--ctx-size` tokens and, with
`kv_unified=false`, splits it evenly across the `--parallel` slots. The startup
log shows it:

```
llama_context: n_seq_max = 4
llama_context: n_ctx     = 8192
llama_context: n_ctx_seq = 2048        <- per slot
llama_kv_cache: size = 96.00 MiB (2048 cells, 24 layers, 4/4 seqs), K (f16): 48.00 MiB, V (f16): 48.00 MiB
```

Qwen2.5-0.5B has 24 layers and 2 KV heads (GQA) of dimension 64. One token's
K+V in f16 is therefore `2 (K,V) x 24 x 2 x 64 x 2 bytes = 12 KiB`, and 8192
tokens take **96 MiB**, which matches the log. That's tiny, so memory isn't
what limits us. The tradeoff is **concurrency versus per-request length**: if
you double `parallel` at a fixed ctx, each request's maximum prompt+output
halves. A request that doesn't fit is rejected up front with HTTP 400 (shown
below). It isn't truncated silently. When you raise `parallel` in the benchmark,
raise `ctx` with it.

In this llama.cpp version, *unified* KV (one shared pool that any slot can use)
is turned on automatically only when `--parallel` is left on auto. We set it
off explicitly so the ctx/parallel rule is predictable and easy to explain.
Unified KV is a possible later optimization when request lengths vary a lot.

### Threads vs cores

CPU token generation is mostly **memory-bandwidth bound**: each generated token
reads all the weights once (about 0.46 GB here). Prompt processing (prefill) is
more compute bound. Things we took into account:

* **e2-standard-4 = 4 vCPUs = 2 physical cores x 2 hyperthreads.** Hyperthreads
  share each core's SIMD units, so going from 2 to 4 threads helps a lot less
  than 2x on the real target.
* **Don't use more threads than the pod's CPU limit.** llama.cpp threads meet
  at a barrier after every matmul. If the CFS quota throttles even one thread,
  the whole step waits. That makes latency spiky and often *slower* than using
  fewer threads. A 4-vCPU node only has about 3.9 allocatable CPUs, and
  kube-system pods take some of that, so a llama-server pod realistically gets
  a limit of about 3. Hence **`THREADS=3`** as the image default. The
  benchmark should sweep 2/3/4 together with the pod CPU limit.
* HTTP handling uses its own small thread pool and costs almost nothing next
  to inference.

Measured on the M4 with CPU only (`N_GPU_LAYERS=0`), one request, 128
generated tokens. This only shows the shape of the curve; the M4's cores are
much faster than an e2 vCPU:

| threads | prefill tok/s | decode tok/s |
|---|---|---|
| 2 | 107 | 51 |
| 3 | 156 | 64 |
| 4 | 200 | 73 |

Decode scales sub-linearly (2->4 threads gives 1.4x), which fits the
bandwidth-bound picture. Prefill scales close to linearly.

## Model and quantization

* **Qwen2.5-0.5B-Instruct**: the smallest current instruct model that still
  writes coherent chat answers. The goal of the project is the *serving system*
  (routing, batching, autoscaling, cold start), not answer quality. A 0.5B
  model gives usable throughput on a 4-vCPU node with no GPU and keeps the
  image and cold start small.
* **Q4_K_M GGUF from the official Qwen repo**: about 4-bit weights. The file
  is 3x smaller than f16 and decode is roughly 3x faster, because decode
  is bandwidth bound. On small models the quality loss is small. We use the
  publisher's own file, pinned to a commit and verified by sha256, so the
  supply chain is easy to describe.

## Baking the model into the image

The three ways to get weights into a pod:

| Option | Cold start | Downsides |
|---|---|---|
| **Bake into image (chosen)** | Image pull only (node-local after the first pull) | Bigger image; a model change means a rebuild |
| Init container downloads from HF/GCS | Pull + 470 MB download **on every new pod** | Depends on HF uptime and rate limits at scale-out time; slower |
| PersistentVolume (ReadOnlyMany) | Fast mount | Extra infra (PV/PD/Filestore); RWO disks can't attach to several nodes |

Scale-from-zero cold start is something this project measures, so it matters.
Baking makes a new replica on a node that already has the image start in
seconds, with no network dependency. It's also the most reproducible option:
the image digest pins server and model together. At 0.5B the cost is small
(about 470 MB more in the image). For a 70B model you would switch to a volume
or a node-local cache.

The model is downloaded in a separate build stage that runs with
`--platform=$BUILDPLATFORM`. GGUF files don't depend on the CPU architecture,
so a multi-arch build downloads once, natively, and both the amd64 and arm64
images copy the same verified file.

## Official base image vs building from source

Chosen: `FROM ghcr.io/ggml-org/llama.cpp:server-b13235`.

* **Already multi-arch** (amd64 and arm64 manifests). Compiling in the
  Dockerfile would mean compiling C++ under QEMU for the non-native arch, about
  10x slower (tens of minutes per build).
* **Portable CPU performance.** The official amd64 build uses
  `GGML_BACKEND_DL` + `GGML_CPU_ALL_VARIANTS`: it ships kernels for each x86
  feature level (AVX2, AVX-512, ...) and picks the best one at runtime. If we
  built it ourselves we'd have to choose between `-march=native` (fast, but may
  crash with SIGILL on a different GKE CPU generation) and a generic build
  (safe but slow), or copy the upstream build setup.
* **Same release as the local build** (one tag pin), and the image was built
  by the upstream project's CI.
* What we give up is control over compile flags. If the benchmark ever
  needs a custom flag, the fallback is a two-stage source build pinned to the
  same tag.

## HTTP API (verified against b13235)

All examples were run against `scripts/run-llama-local.sh`. Response
`model` fields show the model *path*; llama-server ignores the request's
`model` field, so the router can send anything.

### `GET /health`

```
$ curl -i localhost:8080/health
HTTP/1.1 200 OK
{"status":"ok"}
```

While the model is still loading it returns **503** with
`{"error":{"message":"Loading model","type":"unavailable_error","code":503}}`.
Before the listener is up, the TCP connection is refused. Both mean "not ready".

### `POST /completion` (llama.cpp native API)

```bash
curl -s localhost:8080/completion -d '{"prompt":"The capital of France is","n_predict":8}'
```
```json
{"index":0,"content":" Paris. Paris is situated in the center","tokens":[],"id_slot":0,
 "stop":true,"stop_type":"limit","model":"...","tokens_predicted":8,"tokens_evaluated":5,
 "tokens_cached":4,"truncated":false,"generation_settings":{...},"prompt":"...",
 "timings":{"cache_n":4,"prompt_n":1,"prompt_ms":19.3,"predicted_n":8,"predicted_ms":65.3,
            "predicted_per_second":107.2, ...}}
```

### `POST /v1/completions` (OpenAI-compatible)

```bash
curl -s localhost:8080/v1/completions -H 'Content-Type: application/json' \
  -d '{"model":"qwen","prompt":"The capital of France is","max_tokens":8,"temperature":0}'
```
```json
{"choices":[{"text":" Paris. It is the largest city in","index":0,"logprobs":null,"finish_reason":"length"}],
 "created":1797151637,"model":"/.../model.gguf","system_fingerprint":"b1-6790357",
 "object":"text_completion",
 "usage":{"completion_tokens":8,"prompt_tokens":5,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":4}},
 "id":"chatcmpl-XTh8...","timings":{...}}
```

### `POST /v1/chat/completions` (OpenAI-compatible)

```bash
curl -s localhost:8080/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"qwen","messages":[{"role":"user","content":"Say hi in 3 words."}],"max_tokens":16,"temperature":0}'
```
```json
{"choices":[{"finish_reason":"stop","index":0,"message":{"role":"assistant","content":"Hello!"}}],
 "created":1797151638,"model":"/.../model.gguf","system_fingerprint":"b1-6790357","object":"chat.completion",
 "usage":{"completion_tokens":3,"prompt_tokens":36,"total_tokens":39,"prompt_tokens_details":{"cached_tokens":0}},
 "id":"chatcmpl-ogMQ...","timings":{...}}
```

### Streaming (`"stream": true`): exact SSE format

Response headers:

```
HTTP/1.1 200 OK
Server: llama.cpp
X-Accel-Buffering: no
Content-Type: text/event-stream
Transfer-Encoding: chunked
```

Body framing, byte-exact:

* Each event is exactly **one line `data: <compact JSON>\n` followed by an empty
  line `\n`**, so events are separated by `\n\n`. Line endings are LF only
  (no CR). There are no `event:`, `id:` or `retry:` fields and no `:` comment
  or keep-alive lines.
* There is one event per generated token, flushed right away.
* The **OpenAI endpoints (`/v1/completions`, `/v1/chat/completions`) end with
  `data: [DONE]\n\n`** after the last JSON chunk, then close the response.
* The **native `/completion` endpoint does NOT send `[DONE]`**. Its last event
  has `"stop": true`, and then the stream closes.

`/v1/completions`, raw (`max_tokens: 4`):

```
data: {"choices":[{"text":" Paris","index":0,"logprobs":null,"finish_reason":null}],"created":1797151642,"model":"/.../model.gguf","system_fingerprint":"b1-6790357","object":"text_completion","id":"chatcmpl-IYAw..."}

data: {"choices":[{"text":".","index":0,"logprobs":null,"finish_reason":null}],...}

data: {"choices":[{"text":" It","index":0,"logprobs":null,"finish_reason":null}],...}

data: {"choices":[{"text":" is","index":0,"logprobs":null,"finish_reason":null}],...}

data: {"choices":[{"text":"","index":0,"logprobs":null,"finish_reason":"length"}],...,"usage":{"completion_tokens":4,"prompt_tokens":5,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":4}},"id":"chatcmpl-IYAw...","timings":{...}}

data: [DONE]

```

Final-chunk rules for `/v1/completions`: the last JSON chunk has empty `text`,
a non-null `finish_reason` (`"length"` or `"stop"`), and includes `usage` and
`timings` **even without `stream_options`**.

`/v1/chat/completions`, raw:

```
data: {"choices":[{"finish_reason":null,"index":0,"delta":{"role":"assistant","content":null}}],"created":1797151646,"id":"chatcmpl-v7Em...","model":"/.../model.gguf","system_fingerprint":"b1-6790357","object":"chat.completion.chunk"}

data: {"choices":[{"finish_reason":null,"index":0,"delta":{"content":"Hello"}}],...,"object":"chat.completion.chunk"}

data: {"choices":[{"finish_reason":null,"index":0,"delta":{"content":"!"}}],...}

data: {"choices":[{"finish_reason":"stop","index":0,"delta":{}}],...,"object":"chat.completion.chunk","timings":{...}}

data: [DONE]

```

Chat rules: the first chunk carries only `delta.role` (with `content: null`).
The finish chunk has an empty `delta` and **no `usage`** unless the request sets
`"stream_options":{"include_usage":true}`. In that case one more chunk comes
before `[DONE]`, with `"choices":[]` and the `usage` object (OpenAI behaviour):

```
data: {"choices":[{"finish_reason":"length","index":0,"delta":{}}],...}

data: {"choices":[],...,"object":"chat.completion.chunk","usage":{"completion_tokens":2,"prompt_tokens":30,"total_tokens":32,...},"timings":{...}}

data: [DONE]

```

Native `/completion` stream (no `[DONE]`):

```
data: {"index":0,"content":":\n\n","tokens":[1447],"stop":false,"id_slot":-1,"tokens_predicted":1,"tokens_evaluated":5}

data: {"index":0,"content":"The","tokens":[785],"stop":false,"id_slot":-1,"tokens_predicted":2,"tokens_evaluated":5}

data: {"index":0,"content":"","tokens":[],"id_slot":0,"stop":true,"model":"...","tokens_predicted":3,...,"generation_settings":{...},"timings":{...}}

```

**Notes for a proxy:**

* Pass bytes through and flush after every `\n\n`. Don't re-frame the stream.
  For token counting, split on `\n\n`, strip `data: ` and stop at `[DONE]`.
* Errors that happen *before* generation (bad JSON, prompt too long) arrive
  as a normal non-SSE JSON body with a 4xx status, even when `stream: true`.
  Check the status code and Content-Type before treating the body as SSE:
  ```
  400 {"error":{"code":400,"message":"request (3001 tokens) exceeds the available context size (2048 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":3001,"n_ctx":2048}}
  400 {"error":{"code":400,"message":"[json.exception.parse_error.101] ...","type":"invalid_request_error"}}
  ```
* **The server queues requests itself; it doesn't reject them.** With
  `parallel=4` and 6 concurrent requests, `/metrics` showed
  `llamacpp:requests_processing 4` and `llamacpp:requests_deferred 2`. The
  extra requests wait inside llama-server with no limit. This is why
  admission control (`MAX_QUEUE_PER_BACKEND`, 429) belongs in the router.

### Other useful endpoints

* `GET /metrics` (Prometheus): `llamacpp:requests_processing`,
  `llamacpp:requests_deferred`, `llamacpp:tokens_predicted_total`,
  `llamacpp:prompt_tokens_total`, `llamacpp:predicted_tokens_seconds`, ...
* `GET /slots`: per-slot state (`id`, `n_ctx`=2048, `is_processing`).

## Cold start

A new replica becomes ready after **image pull** (skipped if the node
already has the image), then **container start**, then **model load** (mmap of
the GGUF plus KV/compute buffer allocation), and finally `/health` returns 200.

**Image size**

| | amd64 | arm64 |
|---|---|---|
| Official base `server-b13235` (compressed) | 316 MB | 308 MB |
| Model layer | 491 MB uncompressed (~477 MB compressed; quantized weights barely compress) | same |
| **Total `llama-server:dev`** (compressed content) | **793 MB** | **786 MB** |

The model is about 60% of the image. The rest is mostly the official image's
Ubuntu userland with Python. A slimmer base (distroless with only
`llama-server` and its `.so` files) could save about 250 MB of pull. We
skipped that for now, because it would mean building llama.cpp ourselves (see
above).

**Measured container start to `/health` 200** (image already local; host
page cache warm):

| Image | Trials | Start to 200 |
|---|---|---|
| linux/amd64, under QEMU/Rosetta emulation on the M4 | 3 | 1.19 s, 1.28 s, 1.16 s |
| linux/arm64, native | | not measured yet: the local Docker store has a corrupted copy of the arm64 base layer (see commit history) |
| native macOS build (`run-llama-local.sh`, CPU) for reference | several | 0.7 s warm, 16.5 s with a cold page cache |

How it was measured: wall-clock from just before `docker run -d` until the
first `GET /health` that returns 200 (polled every 50 ms). That includes
creating the container. During the load window `/health` returns 503
`Loading model`. Before that the connection is refused.

**What this means for scale-from-zero on GKE (estimates, to be measured
there):** with a warm page cache the model loads in about 1 s, so cold start
is dominated by (1) the **image pull** on a node that doesn't have it yet:
about 790 MB, roughly 10-20 s from Artifact Registry in the same region,
including decompression; and (2) on a fresh node, **reading the 491 MB GGUF
from the boot disk** into the page cache, a few seconds on pd-balanced. If a
node already ran a replica, both mostly disappear: a pod that restarts on the
same node is ready in about 1-2 s. That's also why we don't download the
model at startup: that would add a 470 MB internet download (about 45-90 s in
our tests, depending on HF throughput) to *every* new pod.

`/health` only reports 200 once the model is fully loaded, so it is the right
Kubernetes **readiness** probe. Use a generous `initialDelaySeconds` or a
startupProbe for liveness so slow pulls and loads aren't killed.

## Surprises

* **"Q4_K_M" is mostly not Q4_K for this model.** The loader reports
  `q5_0: 133, q8_0: 13, q4_K: 12, q6_K: 12` tensors, 6.16 bits/weight on
  average. K-quants need tensor rows that are a multiple of 256. Qwen2.5-0.5B's
  hidden size is 896 (not a multiple of 256), so most tensors fall back to
  q5_0. The file is 463 MiB rather than the ~350 MiB you'd expect from "4-bit".
* **Prompt cache in host RAM defaults to 8 GiB.** Recent llama-server versions
  keep idle slots' KV in a RAM cache (`--cache-ram`, default 8192 MiB). In a pod
  with a memory limit that's an OOM-kill waiting to happen, so the image
  caps it at 512 MiB.
* **Unified KV is on by default only when `--parallel` is auto.** See above.
  We pin it off.
* **First local start was slow (about 10 s with Metal, 16 s CPU-only), later
  starts take 0.7 s.** Loading uses mmap, so startup time is mostly reading
  463 MB from disk into the page cache, plus Metal shader compilation on the
  first Metal run. Once the file is cached, it's under a second.
* **The default port in this build is 9931, not 8080**, so we always set
  `LLAMA_ARG_PORT=8080` explicitly.
