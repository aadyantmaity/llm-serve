# Model server design (llama-server + Qwen2.5-0.5B)

The model server is the standard llama.cpp `llama-server` program. The image contains one small model. We do not write server code. This document records the decisions about the model, the image and the server settings.

| Item | Value |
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

Why `-DLLAMA_OPENSSL=OFF`:

- On this Mac, CMake found an x86_64 OpenSSL in the old `/usr/local` Homebrew. The arm64 link failed.
- llama-server uses HTTPS only to download models from a URL. We do not use that function.
- Thus we disable OpenSSL.

The native build takes approximately 2 minutes on an Apple M4 (`-j 8 --target llama-server`).

## Configuration: each setting is an environment variable

llama-server reads each command-line flag from an environment variable also. For example, `--parallel` is `LLAMA_ARG_N_PARALLEL`. The output of `llama-server --help` shows the variable for each flag.

We use this one method in all locations:

- The local script sets `LLAMA_ARG_*` variables.
- The Dockerfile sets the same variables as `ENV` defaults.
- The Kubernetes manifest will set the same variables.

Thus the batching benchmark can change a setting with `docker run -e ...` or with a manifest change. It does not need a new image. Command-line arguments also work, because the image ENTRYPOINT is `llama-server`. If a flag and its variable both have values, the flag has priority. We tested this in the container:
`docker run -e LLAMA_ARG_N_PARALLEL=8 -e LLAMA_ARG_CTX_SIZE=16384 llama-server:dev --threads 2`
logs `n_threads = 2`, `n_slots = 8, n_ctx_slot = 2048`.

| Environment variable | Image default | Local default | Reason |
|---|---|---|---|
| `LLAMA_ARG_N_PARALLEL` | 4 | 4 | The number of slots. One slot holds one request. The server decodes all active slots in one batch. |
| `LLAMA_ARG_CTX_SIZE` | 8192 | 8192 | The total number of KV cache tokens. The server divides this number between the slots: 2048 tokens for each slot. |
| `LLAMA_ARG_CONT_BATCHING` | 1 | 1 | A new request joins the active batch between two decode steps. This is the default. We set it to make the configuration clear. |
| `LLAMA_ARG_KV_UNIFIED` | 0 | 0 | Each slot gets one fixed part of the KV cache. Thus the context for each slot is exactly ctx/parallel. |
| `LLAMA_ARG_THREADS` | 3 | auto | The number of compute threads. Refer to "Threads and cores". |
| `LLAMA_ARG_N_GPU_LAYERS` | 0 | default (Metal) | The deployment target has no GPU. Set 0 locally to copy the target behavior. |
| `LLAMA_ARG_CACHE_RAM` | 512 | default (8192) | The maximum size of the prompt cache in host RAM, in MiB. Refer to "Surprises". |
| `LLAMA_ARG_ENDPOINT_METRICS` | 1 | 1 | Enables the Prometheus `/metrics` endpoint on the server. |
| `LLAMA_ARG_HOST` / `PORT` | 0.0.0.0 / 8080 | 127.0.0.1 / 8080 | |

### KV cache for each slot = ctx / parallel

llama-server allocates one KV cache of `--ctx-size` tokens. With `kv_unified=false`, it divides this cache equally between the `--parallel` slots. The startup log shows the division:

```
llama_context: n_seq_max = 4
llama_context: n_ctx     = 8192
llama_context: n_ctx_seq = 2048        <- per slot
llama_kv_cache: size = 96.00 MiB (2048 cells, 24 layers, 4/4 seqs), K (f16): 48.00 MiB, V (f16): 48.00 MiB
```

The calculation of the KV cache size:

- Qwen2.5-0.5B has 24 layers and 2 KV heads (GQA). Each head has dimension 64.
- K and V for one token in f16 use `2 (K,V) x 24 x 2 x 64 x 2 bytes = 12 KiB`.
- 8192 tokens use **96 MiB**. This value agrees with the log.

96 MiB is small, so memory is not the limit. The limit is a balance between concurrency and request length. If you double `parallel` and keep the same ctx, the maximum prompt plus output for each request becomes half. The server rejects a request that is too long with HTTP 400 (example below). The server does not cut the request. When you increase `parallel` in the benchmark, increase `ctx` also.

In this llama.cpp version, the server enables unified KV only when `--parallel` has the value auto. Unified KV is one shared pool that all slots use. We disable it, so the ctx/parallel rule is always true and easy to explain. Unified KV is a possible future improvement for requests with very different lengths.

### Threads and cores

On a CPU, token generation is mostly limited by memory bandwidth. For each generated token, the CPU reads all the weights one time (approximately 0.46 GB). Prompt processing (prefill) is mostly limited by compute.

We used these facts to select the default:

- **An e2-standard-4 has 4 vCPUs. These are 2 physical cores with 2 hyperthreads each.** Two hyperthreads use the same SIMD units. Thus 4 threads give much less than 2 times the speed of 2 threads.
- **Do not use more threads than the CPU limit of the pod.** llama.cpp threads wait for each other at the end of each matrix multiplication. If the CFS quota stops one thread, all threads wait. Latency then becomes irregular, and frequently it is worse than with fewer threads.
- A 4-vCPU node has approximately 3.9 allocatable CPUs. kube-system pods use part of this. Thus a llama-server pod gets a CPU limit of approximately 3. For this reason, the image default is **`THREADS=3`**.
- The benchmark must test 2, 3 and 4 threads, each with a matching pod CPU limit.
- HTTP processing uses a different small thread pool. Its cost is very small.

We measured these values on the M4 with CPU only (`N_GPU_LAYERS=0`). Each test used one request and 128 generated tokens. The M4 cores are much faster than e2 vCPUs, so use only the shape of the data:

| threads | prefill tok/s | decode tok/s |
|---|---|---|
| 2 | 107 | 51 |
| 3 | 156 | 64 |
| 4 | 200 | 73 |

Decode speed increases less than the thread count: 2 to 4 threads gives 1.4 times the speed. This agrees with a memory-bandwidth limit. Prefill speed increases almost equally with the thread count.

## Model and quantization

- **Qwen2.5-0.5B-Instruct.** This is the smallest current instruct model that gives correct chat answers. The project examines the serving system: routing, batching, autoscaling and cold start. Answer quality is not the objective. A 0.5B model gives usable throughput on a 4-vCPU node without a GPU. It also keeps the image small and the cold start short.
- **Q4_K_M GGUF from the official Qwen repository.** The weights use approximately 4 bits. The file is 3 times smaller than f16. Decode is approximately 3 times faster, because decode speed depends on memory bandwidth. The quality loss is small for small models. We use the file from the publisher, with a pinned commit and a sha256 check. Thus the source of the model is clear.

## The model is in the image

There are three methods to put the weights into a pod:

| Method | Cold start | Disadvantages |
|---|---|---|
| **Put the model in the image (selected)** | Image pull only. After the first pull, the image is on the node. | The image is larger. A new model needs a new image. |
| An init container downloads the model from HF or GCS | Image pull plus a 470 MB download **for each new pod** | Depends on HF availability and rate limits during scale-out. Slower. |
| PersistentVolume (ReadOnlyMany) | Fast mount | More infrastructure (PV, PD or Filestore). An RWO disk cannot attach to many nodes. |

This project measures the cold start from zero replicas, so cold start is important. With the model in the image, a new replica on a node that has the image starts in seconds. It needs no network. This method also gives the best reproducibility, because one image digest pins the server and the model together. For a 0.5B model, the cost is small: the image is approximately 470 MB larger. For a 70B model, use a volume or a cache on the node.

A separate build stage downloads the model. This stage uses `--platform=$BUILDPLATFORM`. A GGUF file is the same for all CPU architectures. Thus a multi-arch build downloads the file one time, on the native platform. The amd64 image and the arm64 image copy the same verified file.

## Official base image or build from source

Selected: `FROM ghcr.io/ggml-org/llama.cpp:server-b13235`.

- **The image is already multi-arch** (amd64 and arm64 manifests). A source build in the Dockerfile must compile C++ under QEMU for the other architecture. This is approximately 10 times slower (tens of minutes for each build).
- **The image gives good CPU performance on all x86 CPUs.** The official amd64 build uses `GGML_BACKEND_DL` and `GGML_CPU_ALL_VARIANTS`. It contains kernels for each x86 feature level (AVX2, AVX-512 and others). At runtime, it selects the best kernel for the CPU. A source build must also solve this problem. `-march=native` is fast, but it can fail with SIGILL on a different GKE CPU generation. A generic build is safe but slow.
- **The image uses the same release as the local build** (one tag pin). The CI of the upstream project built the image.
- The disadvantage: we cannot control the compile flags. If the benchmark needs a special flag, the alternative is a two-stage source build with the same tag.

## HTTP API (verified with b13235)

We ran all examples with `scripts/run-llama-local.sh`. The `model` field in each response shows the model *path*. llama-server ignores the `model` field in the request, so the router can send any value.

### `GET /health`

```
$ curl -i localhost:8080/health
HTTP/1.1 200 OK
{"status":"ok"}
```

| Server state | Result |
|---|---|
| The listener is not open | The TCP connection fails (refused). |
| The model is loading | **503** with `{"error":{"message":"Loading model","type":"unavailable_error","code":503}}` |
| The model is loaded | **200** with `{"status":"ok"}` |

A refused connection and a 503 both mean "not ready".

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

### Streaming (`"stream": true`): the exact SSE format

Response headers:

```
HTTP/1.1 200 OK
Server: llama.cpp
X-Accel-Buffering: no
Content-Type: text/event-stream
Transfer-Encoding: chunked
```

The body format, byte for byte:

- Each event is **one line `data: <compact JSON>\n` and one empty line `\n`**. Thus `\n\n` separates the events.
- The line endings are LF only. There is no CR.
- There are no `event:`, `id:` or `retry:` fields. There are no `:` comment lines and no keep-alive lines.
- The server sends one event for each generated token. It sends each event immediately.
- **The OpenAI endpoints (`/v1/completions`, `/v1/chat/completions`) send `data: [DONE]\n\n`** after the last JSON chunk. Then the server closes the response.
- **The native `/completion` endpoint does not send `[DONE]`.** Its last event has `"stop": true`. Then the server closes the stream.

`/v1/completions`, raw (`max_tokens: 4`):

```
data: {"choices":[{"text":" Paris","index":0,"logprobs":null,"finish_reason":null}],"created":1797151642,"model":"/.../model.gguf","system_fingerprint":"b1-6790357","object":"text_completion","id":"chatcmpl-IYAw..."}

data: {"choices":[{"text":".","index":0,"logprobs":null,"finish_reason":null}],...}

data: {"choices":[{"text":" It","index":0,"logprobs":null,"finish_reason":null}],...}

data: {"choices":[{"text":" is","index":0,"logprobs":null,"finish_reason":null}],...}

data: {"choices":[{"text":"","index":0,"logprobs":null,"finish_reason":"length"}],...,"usage":{"completion_tokens":4,"prompt_tokens":5,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":4}},"id":"chatcmpl-IYAw...","timings":{...}}

data: [DONE]

```

The rules for the last chunk of `/v1/completions`:

- `text` is empty.
- `finish_reason` is not null. The value is `"length"` or `"stop"`.
- The chunk contains `usage` and `timings`, **also when the request has no `stream_options`**.

`/v1/chat/completions`, raw:

```
data: {"choices":[{"finish_reason":null,"index":0,"delta":{"role":"assistant","content":null}}],"created":1797151646,"id":"chatcmpl-v7Em...","model":"/.../model.gguf","system_fingerprint":"b1-6790357","object":"chat.completion.chunk"}

data: {"choices":[{"finish_reason":null,"index":0,"delta":{"content":"Hello"}}],...,"object":"chat.completion.chunk"}

data: {"choices":[{"finish_reason":null,"index":0,"delta":{"content":"!"}}],...}

data: {"choices":[{"finish_reason":"stop","index":0,"delta":{}}],...,"object":"chat.completion.chunk","timings":{...}}

data: [DONE]

```

The rules for `/v1/chat/completions`:

- The first chunk contains only `delta.role`, with `content: null`.
- The finish chunk has an empty `delta`.
- By default, the finish chunk has **no `usage`**.
- If the request sets `"stream_options":{"include_usage":true}`, the server sends one more chunk before `[DONE]`. This chunk has `"choices":[]` and the `usage` object. This is the OpenAI behavior.

```
data: {"choices":[{"finish_reason":"length","index":0,"delta":{}}],...}

data: {"choices":[],...,"object":"chat.completion.chunk","usage":{"completion_tokens":2,"prompt_tokens":30,"total_tokens":32,...},"timings":{...}}

data: [DONE]

```

The native `/completion` stream (no `[DONE]`):

```
data: {"index":0,"content":":\n\n","tokens":[1447],"stop":false,"id_slot":-1,"tokens_predicted":1,"tokens_evaluated":5}

data: {"index":0,"content":"The","tokens":[785],"stop":false,"id_slot":-1,"tokens_predicted":2,"tokens_evaluated":5}

data: {"index":0,"content":"","tokens":[],"id_slot":0,"stop":true,"model":"...","tokens_predicted":3,...,"generation_settings":{...},"timings":{...}}

```

**Notes for a proxy:**

- Send the bytes without change. Flush after each `\n\n`. Do not change the event format.
- To count tokens, split the body at `\n\n`. Remove `data: ` from each event. Stop at `[DONE]`.
- Some errors occur before generation starts, for example bad JSON or a prompt that is too long. For these errors, the server sends a normal JSON body with a 4xx status, not SSE. This is also true when `stream: true`. Examine the status code and the Content-Type before you read the body as SSE:
  ```
  400 {"error":{"code":400,"message":"request (3001 tokens) exceeds the available context size (2048 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":3001,"n_ctx":2048}}
  400 {"error":{"code":400,"message":"[json.exception.parse_error.101] ...","type":"invalid_request_error"}}
  ```
- **The server puts extra requests in a queue. It does not reject them.** We sent 6 concurrent requests with `parallel=4`. `/metrics` showed `llamacpp:requests_processing 4` and `llamacpp:requests_deferred 2`. The extra requests wait in llama-server, and the queue has no limit. For this reason, admission control (`MAX_QUEUE_PER_BACKEND`, 429) is in the router.

### Other useful endpoints

- `GET /metrics` (Prometheus): `llamacpp:requests_processing`, `llamacpp:requests_deferred`, `llamacpp:tokens_predicted_total`, `llamacpp:prompt_tokens_total`, `llamacpp:predicted_tokens_seconds` and other metrics.
- `GET /slots`: the state of each slot (`id`, `n_ctx`=2048, `is_processing`).

## Cold start

A new replica becomes ready after these steps:

1. **Image pull.** This step does not occur if the node already has the image.
2. **Container start.**
3. **Model load.** The server maps the GGUF file into memory (mmap) and allocates the KV and compute buffers.
4. `/health` returns 200.

**Image size**

| | amd64 | arm64 |
|---|---|---|
| Official base `server-b13235` (compressed) | 316 MB | 308 MB |
| Model layer | 491 MB uncompressed (~477 MB compressed; quantized weights barely compress) | same |
| **Total `llama-server:dev`** (compressed content) | **793 MB** | **786 MB** |

The model is approximately 60% of the image. Most of the remaining size is the Ubuntu files and Python in the official image. A smaller base (distroless with only `llama-server` and its `.so` files) can remove approximately 250 MB from the pull. We did not do this yet, because it needs a source build of llama.cpp (refer to the section above).

**Measured time from container start to `/health` 200.** The image was local, and the model file was in the host page cache.

| Image | Tests | Start to 200 |
|---|---|---|
| linux/amd64, with QEMU/Rosetta emulation on the M4 | 3 | 1.19 s, 1.28 s, 1.16 s |
| linux/arm64, native | | Not measured. The local Docker store has a damaged copy of the arm64 base layer. |
| Native macOS build (`run-llama-local.sh`, CPU), for comparison | several | 0.7 s with the file in the page cache, 16.5 s without it |

The measurement method:

- The time starts immediately before `docker run -d`. Thus it includes the creation of the container.
- The script sends `GET /health` each 50 ms. The time stops at the first 200 response.
- During the load, `/health` returns 503 `Loading model`. Before the load, the connection fails.

**Expected scale-from-zero behavior on GKE.** These are estimates. We will measure them on GKE.

- With the model file in the page cache, the model loads in approximately 1 s.
- On a node without the image, the **image pull** uses most of the time. The image is approximately 790 MB. From Artifact Registry in the same region, the pull and decompression take approximately 10-20 s.
- On a new node, the server must **read the 491 MB GGUF file from the boot disk**. This takes some seconds on pd-balanced.
- If a replica ran on the node before, these two costs are almost zero. A pod that restarts on the same node is ready in approximately 1-2 s.
- For this reason, the pod does not download the model at startup. That download adds 470 MB from the internet to *each* new pod. In our tests, it took approximately 45-90 s, because the HF throughput changes.

`/health` returns 200 only after the model is fully loaded. Thus `/health` is the correct Kubernetes **readiness** probe. For liveness, use a long `initialDelaySeconds` or a startupProbe. This prevents a kill during a slow pull or a slow load.

## Surprises

- **"Q4_K_M" is mostly not Q4_K for this model.** The loader shows `q5_0: 133, q8_0: 13, q4_K: 12, q6_K: 12` tensors. The average is 6.16 bits for each weight. K-quants need tensor rows with a length that is a multiple of 256. The hidden size of Qwen2.5-0.5B is 896, which is not a multiple of 256. Thus most tensors use q5_0. The file is 463 MiB, not the approximately 350 MiB that "4-bit" suggests.
- **The prompt cache in host RAM has a default size of 8 GiB.** New llama-server versions keep the KV of idle slots in a RAM cache (`--cache-ram`, default 8192 MiB). In a pod with a memory limit, this can cause an OOM kill. Thus the image sets the maximum to 512 MiB.
- **llama.cpp enables unified KV by default only when `--parallel` is auto.** Refer to the KV cache section. We disable it.
- **The first local start was slow.** It took approximately 10 s with Metal and 16 s with CPU only. The subsequent starts took 0.7 s. The server loads the model with mmap. Thus most of the startup time is the read of 463 MB from the disk into the page cache. The first Metal start also compiles the Metal shaders. When the file is in the page cache, the start takes less than 1 s.
- **The default port in this build is 9931, not 8080.** Thus we always set `LLAMA_ARG_PORT=8080`.
