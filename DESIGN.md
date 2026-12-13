# Design

This document records the design decisions, the alternatives, and the tradeoffs. We update it when we change the system.

## Goals
- Serve a small LLM on CPU through an OpenAI-style API. The model is Qwen2.5-0.5B-Instruct with Q4_K_M quantization.
- Compare the routing policies.
- Tune the batch settings of the model server.
- Change the number of model servers with the queue depth. The number can go from 0 to N and from N to 0.
- Continue to serve requests when a model server fails.
- Each number that we publish comes from a benchmark in `results/`.
