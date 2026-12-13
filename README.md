# llm-serve

llm-serve is a small LLM serving platform. It runs on GKE.

The platform has three parts:

- **Router (Go):** The router receives OpenAI-style requests. It sends each request to a model server. It uses a routing policy, request queues and Prometheus metrics.
- **Model servers (C++):** Each model server is a llama.cpp `llama-server` process. It runs Qwen2.5-0.5B-Instruct on CPU.
- **Scaler (Go):** The scaler changes the number of model servers. It uses the queue depth of the router. It can decrease the number to zero.

This project is not complete. For the design decisions, refer to [DESIGN.md](DESIGN.md). For the interfaces between the parts, refer to [docs/CONTRACT.md](docs/CONTRACT.md).
