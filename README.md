# llm-serve

A small LLM serving platform: a Go router with pluggable routing policies, queueing and metrics in front of llama.cpp `llama-server` replicas, plus a Go autoscaler that scales on queue depth (including scale-to-zero), running on GKE.

Work in progress. See [DESIGN.md](DESIGN.md) for design decisions and [docs/CONTRACT.md](docs/CONTRACT.md) for the interfaces between components.
