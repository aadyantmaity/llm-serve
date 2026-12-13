# llm-serve design

This document gives the design of llm-serve. It records each decision, the alternatives and the tradeoffs. It also gives the failure modes, the limitations and the next steps.

Each component has a detailed design document. This document gives the summary and links to them:

| Component | Design document | Code |
|---|---|---|
| Router | [docs/design/router.md](docs/design/router.md) | `router/` |
| Scaler | [docs/design/scaler.md](docs/design/scaler.md) | `scaler/` |
| Model server | [docs/design/model-server.md](docs/design/model-server.md) | `docker/llama-server/`, `scripts/` |
| Deployment | [docs/design/deploy.md](docs/design/deploy.md) | `deploy/`, `Makefile` |
| Interfaces | [docs/CONTRACT.md](docs/CONTRACT.md) | |
| Benchmarks | [bench/README.md](bench/README.md) | `bench/`, `results/` |

## Contents

1. [Goals and non-goals](#1-goals-and-non-goals)
2. [Terms](#2-terms)
3. [Architecture](#3-architecture)
4. [Request lifecycle](#4-request-lifecycle)
5. [Decisions](#5-decisions)
6. [Failure modes](#6-failure-modes)
7. [Differences between the documents and the code](#7-differences-between-the-documents-and-the-code)
8. [Known limitations](#8-known-limitations)
9. [What I would do next](#9-what-i-would-do-next)
10. [Interview cheat sheet](#10-interview-cheat-sheet)

## 1. Goals and non-goals

### Goals

- Serve a small LLM on CPU through an OpenAI-compatible API, with streaming. The model is Qwen2.5-0.5B-Instruct, GGUF Q4_K_M.
- Send each request to one of many model servers. Compare three routing policies with measurements.
- Keep the latency of accepted requests in a known range. Refuse extra requests early with 429.
- Change the number of model servers with the queue depth. The number can go from 0 to N and from N to 0.
- Continue to serve requests when a model server fails.
- Keep the cost low. The idle cluster costs approximately 0.08 USD each hour. Model nodes cost money only when there is traffic.
- Make each part small, so that one person can explain it and test it.
- Each number that we publish comes from a script in `bench/`. The results are in `results/`.

### Non-goals

- Answer quality. The project examines the serving system, not the model.
- GPU serving. Section 9 gives the GPU path.
- Authentication, TLS, per-user rate limits and billing.
- High availability of the router and the scaler. Each runs as one replica (section 8).
- More than one model, and LoRA adapters.
- Changes to llama.cpp. A scheduling change is a stretch goal only (section 9).

## 2. Terms

This document uses each term with one meaning only.

| Term | Meaning |
|---|---|
| model server | One `llama-server` process with the model loaded. In Kubernetes, one model server is one pod. |
| replica | One pod of the `llama-server` Deployment. The scaler counts replicas. |
| backend | The router's record of one model server: its address, its slots, its queue and its health. |
| slot | A place for one running request. A model server has `--parallel` slots (4). The router uses the same number for each backend. |
| queue | The FIFO list of requests in the router that wait for a slot on one backend. |
| in-flight request | A request that has a slot. A model server processes it now. |
| load | The in-flight requests plus the queued requests of one backend, as one router sees them. The routing policies use this number. |
| demand | `queued + inflight + waiting_for_backend` from the router. The scaler uses this number. |
| cold start | The period from "no model server is ready" to "a model server sends the first token". |
| cold-start hold | The router keeps a request while no backend is healthy. It does not fail the request. |
| prefill | The step that processes the prompt tokens. It is limited by compute. |
| decode | The step that generates one output token. On a CPU, it is limited by memory bandwidth. |
| KV cache | The attention keys and values of earlier tokens. A model server can use them again for a request with the same prefix. |
| TTFT | Time to first token. In the benchmarks, the time from the send of the request to the first response byte at the client. |
| TTFB | Time to first byte. The router metric for the time from the arrival of the request to the first body byte. For a stream, it is the TTFT at the router. |
| tick | One cycle of the scaler loop (each 2 seconds). |
| window | A period of recent scaler samples that one scaling rule examines. |

## 3. Architecture

This section is not written yet.

## 4. Request lifecycle

This section is not written yet.

## 5. Decisions

This section is not written yet.

## 6. Failure modes

This section is not written yet.

## 7. Differences between the documents and the code

This section is not written yet.

## 8. Known limitations

This section is not written yet.

## 9. What I would do next

This section is not written yet.

## 10. Interview cheat sheet

This section is not written yet.
