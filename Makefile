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
# Image tags. Each tag is the last git commit that changed the files of the
# image. Thus an image gets a new tag only when its files change, and
# `make push` can skip the images that are already in Artifact Registry.
# The llama.cpp base image uses the pinned llama.cpp tag.
tag_of          = $(shell git log -1 --format=%h -- $(1))
LLAMA_CPP_TAG   ?= $(shell sed -n 's/^ARG LLAMA_CPP_TAG=//p' docker/llama-cpp-base/Dockerfile)
ROUTER_TAG      ?= $(call tag_of,router docker/router)
SCALER_TAG      ?= $(call tag_of,scaler docker/scaler)
LLAMA_TAG       ?= $(call tag_of,docker/llama-server docker/llama-cpp-base scripts/download-model.sh)
# FORCE=1: `make push` builds all four images, also the ones that exist.
FORCE           ?= 0
SYSTEM_MACHINE  ?= e2-standard-2
LLAMA_MACHINE   ?= e2-standard-2
LLAMA_MAX_NODES ?= 3
# 40 GB pd-balanced boot disk on each node. pd-balanced counts as SSD quota
# (SSD_TOTAL_GB = 250). The GKE default, 100 GB, would need 400 GB for 4 nodes.
DISK_GB         ?= 40
# Quotas of the project (us-west1, read on 2026-12-14, paid account).
# `make up` runs check-quota and refuses a configuration that can go above
# one of them. Override a value if the quota changes (make up CPU_LIMIT_ALL=24).
#   CPUS_ALL_REGIONS = 12   the binding CPU limit for all machine families
#   CPUS (us-west1)  = 32
#   per family: E2_CPUS 8, C2D_CPUS 32, C3_CPUS 8, N2_CPUS 32, N2D_CPUS 8
#   IN_USE_ADDRESSES = 4    one external IPv4 address for each node
#   SSD_TOTAL_GB     = 250  pd-balanced boot disks count as SSD
#   PREEMPTIBLE_CPUS = 0
CPU_LIMIT_ALL    ?= 12
CPU_LIMIT_REGION ?= 32
CPU_LIMIT_e2     ?= 8
CPU_LIMIT_c2d    ?= 32
CPU_LIMIT_c3     ?= 8
CPU_LIMIT_n2     ?= 32
CPU_LIMIT_n2d    ?= 8
SSD_LIMIT_GB     ?= 250
IP_LIMIT         ?= 4
# SPOT=1: the llama pool uses Spot VMs (about 70% cheaper, but Google can
# stop a node with 30 s notice). PREEMPTIBLE_CPUS is 0 in this project, so
# Spot nodes possibly cannot start. Not verified. See docs/design/deploy.md.
# LLAMA_MACHINE: e2-standard-2 (default, comparable with the results) or,
# for example, c2d-standard-2 (faster cores, about 0.09 USD/h, approximate).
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
.PHONY: help test llama-base images compose-up compose-down k8s-validate \
        kind-up kind-load kind-deploy kind-down \
        up check-quota down registry push deploy \
        k6-gke bench-gke bench-stop

help: ## Show the targets
	@grep -hE '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

# ---- build and test ------------------------------------------------------------
test: ## Run the Go vet and unit tests of the router and the scaler
	cd router && go vet ./... && go test -race ./...
	cd scaler && go vet ./... && go test -race ./...

llama-base: ## Build the llama.cpp base image locally, only if it is missing
	@docker image inspect llm-serve/llama-cpp-base:$(LLAMA_CPP_TAG) >/dev/null 2>&1 \
	  && echo "llm-serve/llama-cpp-base:$(LLAMA_CPP_TAG) exists" \
	  || docker build -f docker/llama-cpp-base/Dockerfile -t llm-serve/llama-cpp-base:$(LLAMA_CPP_TAG) .

images: llama-base ## Build the images for this machine's CPU (arm64 on a Mac)
	docker build -f docker/router/Dockerfile -t llm-serve/router:dev router
	docker build -f docker/scaler/Dockerfile -t llm-serve/scaler:dev .
	docker build -f docker/llama-server/Dockerfile \
	  --build-arg BASE_IMAGE=llm-serve/llama-cpp-base:$(LLAMA_CPP_TAG) -t llm-serve/llama-server:dev .

# ---- docker compose ------------------------------------------------------------
compose-up: llama-base ## Start router + 2 llama-server + Prometheus (GRAFANA=1 adds Grafana)
	@# No --build: compose builds an image only when it is missing. Run `make images` to rebuild.
	LLAMA_CPP_TAG=$(LLAMA_CPP_TAG) $(COMPOSE) up -d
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
# vCPUs of a machine type <family>-<type>-<vCPUs> (e2-standard-2 -> 2,
# c2d-standard-4 -> 4). e2-micro, e2-small and e2-medium have 2 vCPUs.
# Other names (for example custom types) give no value, and check-quota stops.
vcpus  = $(if $(filter e2-micro e2-small e2-medium,$(1)),2,$(if $(word 4,$(subst -, ,$(1))),,$(word 3,$(subst -, ,$(1)))))
family = $(firstword $(subst -, ,$(1)))
SYSTEM_FAMILY := $(call family,$(SYSTEM_MACHINE))
LLAMA_FAMILY  := $(call family,$(LLAMA_MACHINE))
# Approximate on-demand us-west1 price for each vCPU-hour, by family. Used
# only for the cost text of `make up`. Verify before you continue.
PRICE_VCPU_e2  ?= 0.0335
PRICE_VCPU_c2d ?= 0.0454

check-quota: ## Refuse a cluster that can go above the project quotas
	@sys=$(call vcpus,$(SYSTEM_MACHINE)); llama=$(call vcpus,$(LLAMA_MACHINE)); \
	if ! [[ $$sys =~ ^[0-9]+$$ && $$llama =~ ^[0-9]+$$ ]]; then \
	  echo "ERROR: cannot get the vCPU count of $(SYSTEM_MACHINE) or $(LLAMA_MACHINE)."; exit 1; fi; \
	if [[ -z "$(CPU_LIMIT_$(SYSTEM_FAMILY))" || -z "$(CPU_LIMIT_$(LLAMA_FAMILY))" ]]; then \
	  echo "ERROR: no CPU quota is known for the family of $(SYSTEM_MACHINE) or $(LLAMA_MACHINE). Set CPU_LIMIT_<family>."; exit 1; fi; \
	nodes=$$(( 1 + $(LLAMA_MAX_NODES) )); \
	cpu=$$(( sys + llama * $(LLAMA_MAX_NODES) )); \
	if [[ "$(SYSTEM_FAMILY)" == "$(LLAMA_FAMILY)" ]]; then fam_llama=$$cpu; fam_sys=$$cpu; \
	else fam_llama=$$(( llama * $(LLAMA_MAX_NODES) )); fam_sys=$$sys; fi; \
	ssd=$$(( nodes * $(DISK_GB) )); \
	fail=0; \
	if (( cpu > $(CPU_LIMIT_ALL) )); then fail=1; \
	  echo "ERROR: $$cpu vCPUs: 1 x $(SYSTEM_MACHINE) ($$sys) + $(LLAMA_MAX_NODES) x $(LLAMA_MACHINE) ($$llama each). Quota CPUS_ALL_REGIONS: $(CPU_LIMIT_ALL)."; fi; \
	if (( cpu > $(CPU_LIMIT_REGION) )); then fail=1; \
	  echo "ERROR: $$cpu vCPUs in the region. Quota CPUS: $(CPU_LIMIT_REGION)."; fi; \
	if (( fam_llama > $(CPU_LIMIT_$(LLAMA_FAMILY)) )); then fail=1; \
	  echo "ERROR: $$fam_llama $(LLAMA_FAMILY) vCPUs. Quota for the $(LLAMA_FAMILY) family: $(CPU_LIMIT_$(LLAMA_FAMILY))."; fi; \
	if [[ "$(SYSTEM_FAMILY)" != "$(LLAMA_FAMILY)" ]] && (( fam_sys > $(CPU_LIMIT_$(SYSTEM_FAMILY)) )); then fail=1; \
	  echo "ERROR: $$fam_sys $(SYSTEM_FAMILY) vCPUs. Quota for the $(SYSTEM_FAMILY) family: $(CPU_LIMIT_$(SYSTEM_FAMILY))."; fi; \
	if (( ssd > $(SSD_LIMIT_GB) )); then fail=1; \
	  echo "ERROR: $$ssd GB of SSD disk: $$nodes nodes x $(DISK_GB) GB pd-balanced. Quota: $(SSD_LIMIT_GB) GB."; fi; \
	if (( nodes > $(IP_LIMIT) )); then fail=1; \
	  echo "ERROR: $$nodes external IPv4 addresses: one for each node. Quota IN_USE_ADDRESSES: $(IP_LIMIT)."; fi; \
	if (( fail )); then \
	  echo "       Decrease LLAMA_MAX_NODES, LLAMA_MACHINE or DISK_GB. Nothing was created."; exit 1; fi; \
	echo "Quota check (maximum use): $$cpu of $(CPU_LIMIT_ALL) vCPUs, $$fam_llama of $(CPU_LIMIT_$(LLAMA_FAMILY)) $(LLAMA_FAMILY) vCPUs, $$ssd of $(SSD_LIMIT_GB) GB SSD, $$nodes of $(IP_LIMIT) IP addresses."

up: check-quota ## Create the GKE cluster (asks for confirmation; prints the cost)
	@$(if $(SPOT_FLAG),echo "WARNING: SPOT=1. The PREEMPTIBLE_CPUS quota of this project is 0. Spot nodes possibly cannot start. Use SPOT=0 if the llama pool stays at 0 nodes.",true)
	@echo "This creates in project $(PROJECT), zone $(ZONE):"
	@echo "  1. GKE Standard zonal cluster '$(CLUSTER)'."
	@echo "     Fee: 0.10 USD/h. The GKE free tier credit (74.40 USD/month) covers one zonal cluster."
	@echo "  2. Node pool 'default-pool' (system): 1 x $(SYSTEM_MACHINE), always on.  About $$(awk 'BEGIN{printf "%.2f", $(call vcpus,$(SYSTEM_MACHINE))*$(or $(PRICE_VCPU_$(SYSTEM_FAMILY)),0)}') USD/h."
	@echo "     It runs the GKE system pods, the router, the scaler and Prometheus."
	@echo "  3. Node pool 'llama': $(LLAMA_MACHINE), autoscaled 0..$(LLAMA_MAX_NODES)$(if $(SPOT_FLAG), (Spot; not verified),)."
	@echo "     About $$(awk 'BEGIN{printf "%.2f", $(call vcpus,$(LLAMA_MACHINE))*$(or $(PRICE_VCPU_$(LLAMA_FAMILY)),0)*$(if $(SPOT_FLAG),0.3,1)}') USD/h for each node$(if $(PRICE_VCPU_$(LLAMA_FAMILY)),, (no price known for $(LLAMA_FAMILY): shown as 0)). It has 0 nodes when no llama-server pod runs."
	@echo "  Total: about $$(awk 'BEGIN{printf "%.2f", $(call vcpus,$(SYSTEM_MACHINE))*$(or $(PRICE_VCPU_$(SYSTEM_FAMILY)),0)}') USD/h when idle, about $$(awk 'BEGIN{printf "%.2f", $(call vcpus,$(SYSTEM_MACHINE))*$(or $(PRICE_VCPU_$(SYSTEM_FAMILY)),0) + $(LLAMA_MAX_NODES)*$(call vcpus,$(LLAMA_MACHINE))*$(or $(PRICE_VCPU_$(LLAMA_FAMILY)),0)*$(if $(SPOT_FLAG),0.3,1)}') USD/h at $(LLAMA_MAX_NODES) llama nodes."
	@echo "  Add about 0.01 USD/h for each node for its $(DISK_GB) GB disk and its external IPv4 address."
	@echo "  The prices are approximate us-west1 list prices. Verify them before you continue."
	@echo "  Paid account: the remaining free-trial credit is used first, then the card. A budget alert is set."
	@echo "  Run 'make down' at the end of every session."
	@read -r -p "Create these resources? [y/N] " a; [[ $$a == [yY] ]] || { echo "Stopped. Nothing was created."; exit 1; }
	$(GCLOUD) container clusters create $(CLUSTER) --zone $(ZONE) \
	  --release-channel regular \
	  --machine-type $(SYSTEM_MACHINE) --num-nodes 1 \
	  --disk-type pd-balanced --disk-size $(DISK_GB) \
	  --logging SYSTEM --monitoring SYSTEM \
	  --autoscaling-profile optimize-utilization \
	  --enable-image-streaming \
	  --max-surge-upgrade 0 --max-unavailable-upgrade 1
	$(GCLOUD) container node-pools create llama --cluster $(CLUSTER) --zone $(ZONE) \
	  --machine-type $(LLAMA_MACHINE) $(SPOT_FLAG) \
	  --num-nodes 0 --enable-autoscaling --min-nodes 0 --max-nodes $(LLAMA_MAX_NODES) \
	  --node-taints workload=llama:NoSchedule \
	  --disk-type pd-balanced --disk-size $(DISK_GB) \
	  --enable-image-streaming \
	  --max-surge-upgrade 0 --max-unavailable-upgrade 1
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

registry: ## Create the Artifact Registry repository (skips it if it exists)
	@if $(GCLOUD) artifacts repositories describe llm-serve --location $(REGION) >/dev/null 2>&1; then \
	  echo "Repository llm-serve exists in $(REGION). Nothing to do."; \
	else \
	  $(GCLOUD) services enable container.googleapis.com artifactregistry.googleapis.com cloudbuild.googleapis.com && \
	  $(GCLOUD) artifacts repositories create llm-serve --location $(REGION) --repository-format docker; \
	fi

push: ## Build the missing amd64 images with Cloud Build (FORCE=1: all)
	@set -e; \
	if [[ -n $$(git status --porcelain -- router scaler docker scripts) && "$(ALLOW_DIRTY)" != 1 ]]; then \
	  echo "ERROR: uncommitted changes in the image files. The tags come from git commits,"; \
	  echo "       so an existing tag would hide the change. Commit first, or set ALLOW_DIRTY=1 FORCE=1."; \
	  exit 1; fi; \
	need() { if [[ "$(FORCE)" == 1 ]] || ! $(GCLOUD) artifacts docker images describe "$(REGISTRY)/$$1:$$2" >/dev/null 2>&1; \
	         then echo 1; else echo 0; fi; }; \
	base=$$(need llama-cpp-base $(LLAMA_CPP_TAG)); llama=$$(need llama-server $(LLAMA_TAG)); \
	router=$$(need router $(ROUTER_TAG)); scaler=$$(need scaler $(SCALER_TAG)); \
	echo "build (1) or skip (0): llama-cpp-base:$(LLAMA_CPP_TAG)=$$base llama-server:$(LLAMA_TAG)=$$llama router:$(ROUTER_TAG)=$$router scaler:$(SCALER_TAG)=$$scaler"; \
	if [[ $$base$$llama$$router$$scaler == 0000 ]]; then echo "All images exist. Nothing to build."; exit 0; fi; \
	$(GCLOUD) builds submit --config deploy/cloudbuild.yaml \
	  --substitutions _REGISTRY=$(REGISTRY),_BASE_TAG=$(LLAMA_CPP_TAG),_LLAMA_TAG=$(LLAMA_TAG),_ROUTER_TAG=$(ROUTER_TAG),_SCALER_TAG=$(SCALER_TAG),_BUILD_BASE=$$base,_BUILD_LLAMA=$$llama,_BUILD_ROUTER=$$router,_BUILD_SCALER=$$scaler \
	  $(if $(BUILD_MACHINE),--machine-type $(BUILD_MACHINE),) .

deploy: ## Deploy the gke overlay with the image tags of the current files
	kubectl kustomize deploy/overlays/gke \
	  | sed -e 's#/router:TAG$$#/router:$(ROUTER_TAG)#' -e 's#/scaler:TAG$$#/scaler:$(SCALER_TAG)#' \
	        -e 's#/llama-server:TAG$$#/llama-server:$(LLAMA_TAG)#' \
	  | kubectl --context $(GKE_CONTEXT) apply -f -
	kubectl --context $(GKE_CONTEXT) -n llm-serve rollout status deploy/router deploy/scaler --timeout 180s

# ---- in-cluster k6 (GKE benchmarks) ---------------------------------------------
# k6 runs as a Job in the cluster and sends requests to the router Service.
# A port-forward from the laptop would be the bottleneck. The Job uses
# bench/k6/llm.js and bench/workloads/*.json without changes.
K6_CONTEXT    ?= $(GKE_CONTEXT)
K6_TARGET     ?= http://router.llm-serve.svc.cluster.local:8000
K6_WORKLOAD   ?= short
K6_SCENARIO   ?= steady
K6_RATE       ?= 1
K6_DURATION_S ?= 60
K6 := kubectl --context $(K6_CONTEXT) -n llm-serve

k6-gke: ## Run the bench k6 script as a Job in the cluster; prints the JSON summary
	$(K6) delete job k6 --ignore-not-found
	@# create, not apply: apply would also copy the files (about 155 KB) into
	@# an annotation, and annotations have a limit of 256 KB.
	$(K6) delete configmap k6-script k6-env --ignore-not-found
	$(K6) create configmap k6-script --from-file=llm.js=bench/k6/llm.js \
	  --from-file=short.json=bench/workloads/short.json \
	  --from-file=sessions.json=bench/workloads/sessions.json
	$(K6) create configmap k6-env --from-literal=TARGET=$(K6_TARGET) --from-literal=WORKLOAD=$(K6_WORKLOAD) \
	  --from-literal=SCENARIO=$(K6_SCENARIO) --from-literal=RATE=$(K6_RATE) \
	  --from-literal=DURATION_S=$(K6_DURATION_S)
	$(K6) apply -f deploy/k6/job.yaml
	@# The time limit includes the k6 drain time (GRACEFUL_S, max 120 s).
	-$(K6) wait --for=condition=complete job/k6 --timeout=$$(( $(K6_DURATION_S) + 300 ))s
	$(K6) logs job/k6

bench-gke: ## Unattended GKE benchmark run; always ends with make down (SUITES=...)
	bench/gke/run_all.sh

bench-stop: ## Stop make bench-gke after the current cell (then plots and make down)
	@touch bench/STOP
	@echo "bench/STOP created. The current cell completes; the other cells and suites are skipped; make down runs."
