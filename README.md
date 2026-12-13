# llm-serve

llm-serve is a small LLM serving platform. It runs on GKE.

The platform has three parts:

- **Router (Go):** The router receives OpenAI-style requests. It sends each request to a model server. It uses a routing policy, request queues and Prometheus metrics.
- **Model servers (C++):** Each model server is a llama.cpp `llama-server` process. It runs Qwen2.5-0.5B-Instruct on CPU.
- **Scaler (Go):** The scaler changes the number of model servers. It uses the queue depth of the router. It can decrease the number to zero.

This project is not complete. For the design decisions, refer to [DESIGN.md](DESIGN.md). For the interfaces between the parts, refer to [docs/CONTRACT.md](docs/CONTRACT.md).

## Quick start

Run `make help` to see all targets.

### Docker compose (local, free)

The stack has the router, two llama-server replicas and Prometheus.

1. Start the stack. The first start builds the llama-server image (approximately 6 minutes).
2. Send a request.
3. Stop the stack.

```sh
make compose-up                 # GRAFANA=1 adds Grafana on :3000; ROUTER_PORT=28000 if :8000 is in use
curl -s localhost:8000/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"max_tokens":16,"messages":[{"role":"user","content":"Say hi."}]}'
open http://localhost:9090      # Prometheus
make compose-down
```

### kind (local Kubernetes, free)

1. Create the cluster, build the images and deploy.
2. Open a port-forward to the router.
3. Send requests. The scaler sets 0 replicas after 60 seconds without traffic.
4. Delete the cluster.

```sh
make kind-up kind-deploy
kubectl --context kind-llm-serve -n llm-serve port-forward svc/router 28080:8000 &
curl -s localhost:28080/v1/completions -H 'Content-Type: application/json' -d '{"prompt":"Hi","max_tokens":8}'
make kind-down
```

### GKE (costs money)

> **Cost warning.** The idle cluster costs approximately 0.08 USD each hour (2 USD each day). Each active model node adds approximately 0.14 USD each hour. For the details, refer to [docs/design/deploy.md](docs/design/deploy.md).
>
> **Run `make down` at the end of every session.**

1. Log in with `gcloud auth login` and select the project.
2. Create the registry and push the images. Cloud Build builds the amd64 images.
3. Create the cluster. The command shows the cost and asks for confirmation.
4. Deploy.
5. Delete the cluster.

```sh
make registry push
make up                         # SPOT=1 for a cheaper llama node pool
make deploy
kubectl -n llm-serve port-forward svc/router 8000:8000
make down
```
