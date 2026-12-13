# llm-serve: one entry point for local runs, kind and GKE.
#
#   make help
#
# GKE targets cost money. `make up` asks before it creates anything.
# Run `make down` at the end of every session.

SHELL := /bin/bash

# ---- GKE settings (override on the command line: make up SPOT=1) ----------
PROJECT         ?= llm-serving-517618
REGION          ?= us-west1
ZONE            ?= us-west1-a
CLUSTER         ?= llm-serve
REGISTRY        ?= $(REGION)-docker.pkg.dev/$(PROJECT)/llm-serve
# Image tag: the current git commit. `make push` and `make deploy` must use
# the same value (same commit, or pass TAG=... to both).
TAG             ?= $(shell git rev-parse --short HEAD)
SYSTEM_MACHINE  ?= e2-standard-2
LLAMA_MACHINE   ?= e2-standard-2
LLAMA_MAX_NODES ?= 3
DISK_GB         ?= 30
# SPOT=1: the llama pool uses Spot VMs (about 70% cheaper, but Google can
# stop a node with 30 s notice). See docs/design/deploy.md.
SPOT            ?= 0
# Empty: the Cloud Build default machine (free tier). Example: e2-highcpu-8.
BUILD_MACHINE   ?=

GKE_CONTEXT := gke_$(PROJECT)_$(ZONE)_$(CLUSTER)
GCLOUD      := gcloud --project $(PROJECT)
SPOT_FLAG   := $(if $(filter 1,$(SPOT)),--spot,)

# ---- local settings ----------------------------------------------------------
KIND_CLUSTER := llm-serve
KIND_CONTEXT := kind-$(KIND_CLUSTER)
IMAGES       := llm-serve/router:dev llm-serve/scaler:dev llm-serve/llama-server:dev
COMPOSE      := docker compose -f deploy/compose/compose.yaml $(if $(filter 1,$(GRAFANA)),--profile grafana,)

.DEFAULT_GOAL := help
.PHONY: help test images compose-up compose-down k8s-validate \
        kind-up kind-load kind-deploy kind-down \
        up down registry push deploy

help: ## Show the targets
	@grep -hE '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

# ---- build and test ------------------------------------------------------------
test: ## Run the Go vet and unit tests of the router and the scaler
	cd router && go vet ./... && go test -race ./...
	cd scaler && go vet ./... && go test -race ./...

images: ## Build the three images for this machine's CPU (arm64 on a Mac)
	docker build -f docker/router/Dockerfile -t llm-serve/router:dev router
	docker build -f docker/scaler/Dockerfile -t llm-serve/scaler:dev .
	docker build -f docker/llama-server/Dockerfile -t llm-serve/llama-server:dev .

# ---- docker compose ------------------------------------------------------------
compose-up: ## Start router + 2 llama-server + Prometheus (GRAFANA=1 adds Grafana)
	@# No --build: compose builds an image only when it is missing. Run `make images` to rebuild.
	$(COMPOSE) up -d
	@echo "router: http://localhost:$${ROUTER_PORT:-8000}   prometheus: http://localhost:$${PROMETHEUS_PORT:-9090}$(if $(filter 1,$(GRAFANA)),   grafana: http://localhost:$${GRAFANA_PORT:-3000},)"

compose-down: ## Stop and remove the compose stack
	docker compose -f deploy/compose/compose.yaml --profile grafana down

# ---- Kubernetes manifests ------------------------------------------------------
k8s-validate: ## Render both overlays and dry-run them against the kind cluster
	@# kubectl needs an API server to map the object kinds, even for a
	@# client dry-run. The kind cluster is free, so we use it (make kind-up).
	@for o in kind gke; do \
	  echo "== $$o"; \
	  kubectl kustomize deploy/overlays/$$o \
	    | kubectl --context $(KIND_CONTEXT) apply --dry-run=client -f - || exit 1; \
	done

# ---- kind (local Kubernetes, free) ---------------------------------------------
kind-up: ## Create a one-node kind cluster
	@kind get clusters 2>/dev/null | grep -qx $(KIND_CLUSTER) \
	  && echo "kind cluster $(KIND_CLUSTER) exists" \
	  || kind create cluster --name $(KIND_CLUSTER) --wait 120s

kind-load: images ## Build the images and copy them into the kind node
	kind load docker-image --name $(KIND_CLUSTER) $(IMAGES)

kind-deploy: kind-load ## Deploy the kind overlay and wait for the router
	kubectl --context $(KIND_CONTEXT) apply -k deploy/overlays/kind
	kubectl --context $(KIND_CONTEXT) -n llm-serve rollout status deploy/router deploy/scaler --timeout 120s
	@echo "Next: kubectl --context $(KIND_CONTEXT) -n llm-serve port-forward svc/router 8000:8000"

kind-down: ## Delete the kind cluster
	kind delete cluster --name $(KIND_CLUSTER)

# ---- GKE (costs money) -----------------------------------------------------------
up: ## Create the GKE cluster (asks for confirmation; prints the cost)
	@echo "This creates in project $(PROJECT), zone $(ZONE):"
	@echo "  1. GKE Standard zonal cluster '$(CLUSTER)'."
	@echo "     Fee: 0.10 USD/h. The GKE free tier credit (74.40 USD/month) covers one zonal cluster."
	@echo "  2. Node pool 'system': 1 x $(SYSTEM_MACHINE), always on.      About 0.07 USD/h."
	@echo "     It runs the GKE system pods, the router, the scaler and Prometheus."
	@echo "  3. Node pool 'llama': $(LLAMA_MACHINE), autoscaled 0..$(LLAMA_MAX_NODES)$(if $(SPOT_FLAG), (Spot),)."
	@echo "     About $(if $(SPOT_FLAG),0.05,0.14) USD/h for each node. It has 0 nodes when no llama-server pod runs."
	@echo "  Each node also has a $(DISK_GB) GB pd-balanced disk and an external IPv4 address (about 0.01 USD/h together)."
	@echo "  Total: about 0.08 USD/h when idle, about $(if $(SPOT_FLAG),0.30,0.65) USD/h at $(LLAMA_MAX_NODES) llama nodes."
	@echo "  The prices are approximate us-west1 list prices. Run 'make down' at the end of the session."
	@read -r -p "Create these resources? [y/N] " a; [[ $$a == [yY] ]] || { echo "Stopped. Nothing was created."; exit 1; }
	$(GCLOUD) container clusters create $(CLUSTER) --zone $(ZONE) \
	  --release-channel regular \
	  --machine-type $(SYSTEM_MACHINE) --num-nodes 1 \
	  --disk-type pd-balanced --disk-size $(DISK_GB) \
	  --logging SYSTEM --monitoring SYSTEM \
	  --autoscaling-profile optimize-utilization
	$(GCLOUD) container node-pools create llama --cluster $(CLUSTER) --zone $(ZONE) \
	  --machine-type $(LLAMA_MACHINE) $(SPOT_FLAG) \
	  --num-nodes 0 --enable-autoscaling --min-nodes 0 --max-nodes $(LLAMA_MAX_NODES) \
	  --node-taints workload=llama:NoSchedule \
	  --disk-type pd-balanced --disk-size $(DISK_GB)
	@# Writes the credentials to ~/.kube/config, never into this repository.
	$(GCLOUD) container clusters get-credentials $(CLUSTER) --zone $(ZONE)

down: ## Delete the GKE cluster (safe to run two times)
	@set -e; found=$$($(GCLOUD) container clusters list --zone $(ZONE) \
	    --filter "name=$(CLUSTER)" --format "value(name)"); \
	if [[ -n $$found ]]; then \
	  $(GCLOUD) container clusters delete $(CLUSTER) --zone $(ZONE) --quiet; \
	else \
	  echo "Cluster $(CLUSTER) does not exist in $(ZONE). Nothing to delete."; \
	fi
	@echo "The Artifact Registry images remain (a few cents per month). To delete them:"
	@echo "  $(GCLOUD) artifacts repositories delete llm-serve --location $(REGION)"

registry: ## Enable the APIs and create the Artifact Registry repository
	$(GCLOUD) services enable container.googleapis.com artifactregistry.googleapis.com cloudbuild.googleapis.com
	@$(GCLOUD) artifacts repositories describe llm-serve --location $(REGION) >/dev/null 2>&1 \
	  && echo "Repository llm-serve exists" \
	  || $(GCLOUD) artifacts repositories create llm-serve --location $(REGION) --repository-format docker

push: ## Build the amd64 images with Cloud Build and push them (TAG=git commit)
	@[[ -z $$(git status --porcelain -- router scaler docker scripts) ]] \
	  || echo "WARNING: uncommitted changes. The images will not match commit $(TAG)."
	$(GCLOUD) builds submit --config deploy/cloudbuild.yaml \
	  --substitutions _REGISTRY=$(REGISTRY),_TAG=$(TAG) \
	  $(if $(BUILD_MACHINE),--machine-type $(BUILD_MACHINE),) .

deploy: ## Deploy the gke overlay with the images of TAG
	kubectl kustomize deploy/overlays/gke | sed 's#:TAG$$#:$(TAG)#' \
	  | kubectl --context $(GKE_CONTEXT) apply -f -
	kubectl --context $(GKE_CONTEXT) -n llm-serve rollout status deploy/router deploy/scaler --timeout 180s
