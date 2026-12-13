# Design

Decisions, alternatives considered, and tradeoffs. Updated as the project is built.

## Goals
- Serve a small LLM (Qwen2.5-0.5B-Instruct, Q4_K_M) on CPU behind an OpenAI-style API.
- Compare routing policies, tune batching, autoscale on queue depth including 0 <-> N, survive replica failure.
- Every claimed number comes from a committed benchmark in `results/`.
