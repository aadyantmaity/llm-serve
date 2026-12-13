# Deployment design

This document records the deployment decisions for docker compose, kind and GKE.
For the names, ports and environment variables, refer to [CONTRACT.md](../CONTRACT.md).

## Files

| Path | Content |
|---|---|
| `deploy/compose/` | The docker compose stack, the Prometheus configuration and the optional Grafana dashboard |
| `deploy/base/` | The Kubernetes objects that are the same in kind and in GKE |
| `deploy/overlays/kind/` | Local images, smaller pods, short scaler windows |
| `deploy/overlays/gke/` | Artifact Registry images, a dedicated node pool for llama-server |
| `deploy/cloudbuild.yaml` | The Cloud Build configuration for the amd64 images |
| `.gcloudignore` | The list of files that `make push` uploads to Cloud Build |
| `Makefile` | One entry point for all targets. Run `make help`. |
| `scripts/kind-coldstart.sh`, `scripts/kind-load.sh` | The cold-start measurement and the load generator for kind |
| `deploy/k6/job.yaml` | The in-cluster k6 Job for GKE benchmarks (`make k6-gke`) |

## Docker compose

The stack has five services: `llama-1`, `llama-2`, `router`, `prometheus` and, optionally, `grafana`.

Decisions:

| Decision | Reason |
|---|---|
| The file is `deploy/compose/compose.yaml`, not `compose.yaml` in the root. | All deployment files are in `deploy/`. The Makefile hides the `-f` path. |
| Two named services, not `deploy.replicas: 2`. | The router needs a fixed `BACKENDS` list in compose. Two names give two stable URLs and one metric series for each backend. |
| Each llama-server gets `cpus: 1.25` and `LLAMA_ARG_THREADS=1`. | The same values as one GKE pod. Thus a compose test uses the same thread settings. |
| Grafana is in the `grafana` profile. | The default stack does not download the Grafana image. This is important on a host with little free disk. |
| The host ports are variables (`ROUTER_PORT`, `PROMETHEUS_PORT`, `GRAFANA_PORT`). | Other programs on the host can use port 8000. |
| `make compose-up` does not use `--build`. | Compose builds an image only when it is missing. A llama-server build takes approximately 6 minutes. |

The Grafana dashboard has six panels: request rate, p50 and p99 latency, TTFT, queue depth, in-flight requests and replicas.

## Kubernetes objects

| Object | File | Notes |
|---|---|---|
| Namespace `llm-serve` | `namespace.yaml` | Kustomize puts all objects in this namespace. |
| ServiceAccount, Role, RoleBinding `scaler` | `scaler-rbac.yaml` | Refer to `scaler.md`. |
| Deployment `llama-server` | `llama-server.yaml` | No `replicas` field. Refer to "The replicas field". |
| Service `llama-server-headless` | `llama-server.yaml` | `clusterIP: None` |
| Deployment and Service `router` | `router.yaml` | One replica, `BACKEND_DNS` |
| Deployment and Service `scaler` | `scaler.yaml` | One replica, `Recreate` strategy. The Service is only for Prometheus. |
| Deployment and Service `prometheus`, ConfigMap `prometheus-config` | `prometheus.yaml`, `prometheus.yml` | DNS service discovery, no RBAC |

### Why the Service of llama-server is headless

- A headless Service has no virtual IP. Its DNS name gives one A record for each ready pod.
- The router reads these records each 2 seconds. Then it balances the requests itself.
- A normal ClusterIP Service hides the pods behind one IP. The router then cannot count the slots and the queue of each pod.

### Why one router replica

- The router keeps the queues and the in-flight counts of each backend in memory.
- The scaler reads the load from the router through the Service.
- With two routers, each poll gets the load of only one router. The scaler then sees half of the demand.
- More routers need a shared load signal, for example a sum in Prometheus.

### Why the scaler uses the Recreate strategy

A rolling update runs the old scaler and the new scaler at the same time.
Two scalers can cancel the decisions of each other (refer to `scaler.md`).
`Recreate` stops the old pod before it starts the new pod.

### Prometheus

- One pod, `emptyDir` storage, 6 hours of retention. It is for demos and benchmarks.
- `dns_sd_configs` on `llama-server-headless` finds each ready llama-server pod.
- `kubernetes_sd_configs` needs a ClusterRole to list pods. DNS discovery needs no RBAC. Thus the pod has no ServiceAccount token.
- The `configMapGenerator` adds a hash of the content to the ConfigMap name. A change of `prometheus.yml` thus restarts Prometheus.

## Pod sizing on e2-standard-2

The free-trial account allows a maximum of 8 vCPUs at the same time (refer to "Free-trial limits"). Thus each llama node is an e2-standard-2.

An e2-standard-2 has 2 vCPUs and 8 GB. The 2 vCPUs are one physical core with 2 hyperthreads.

We measured these values with `kubectl describe node` on a llama node (GKE 1.36.6, 2026-12-13):

| Item | CPU |
|---|---|
| Allocatable CPU of an e2-standard-2 (GKE reserves 0.07) | 1.930 |
| GKE DaemonSets on each llama node: kube-proxy 0.100, fluentbit-gke 0.105, node-local-dns 0.030, filestore-node 0.025, gke-metrics-agent 0.021, pdcsi-node 0.015, gmp collector 0.005 | 0.301 |
| Free for the llama-server pod | 1.629 |
| **llama-server pod: `requests = limits = 1250m`** | **1.250** |
| Margin | 0.379 |

Our first estimate for the DaemonSets was 0.25 CPU. The measured value is 0.30. The 1.25-CPU pod still fits. We did not increase it: one compute thread cannot use more than one CPU.

We selected one pod for each node, with 1.25 CPU and `LLAMA_ARG_THREADS=1`. The reasons:

- **One compute thread gets one full CPU.** The other 0.25 CPU is for the HTTP threads and the main loop of the server. Thus the CFS quota does not stop the compute thread.
- **Threads must not be more than the CPU limit.** The llama.cpp threads wait for each other at the end of each matrix multiplication. If the CFS quota stops one thread, all threads wait.
- **The margin is large on purpose.** If the DaemonSet requests increase in a later GKE version, the pod must still fit. A pod that does not fit stays Pending, and a cold start never completes. After a GKE upgrade, run `kubectl describe node` on a llama node again.
- **The local benchmarks use the same shape.** They run 3 servers with 1 thread each. Thus the GKE numbers and the local numbers compare directly.
- **The scaling unit is simple.** One more replica is one more node. The cluster autoscaler adds a node when a llama-server pod is Pending. It removes the node when the pod stops.
- **Guaranteed QoS.** `requests` equal `limits` for CPU and memory. The kubelet evicts this pod last.
- **Memory is 2 GiB.** The model is 491 MB (mmap). The KV cache is 96 MiB. The prompt cache has a limit of 512 MiB (`LLAMA_ARG_CACHE_RAM`). The idle server uses 385 MiB. An e2-standard-2 has approximately 6 GB allocatable memory.

`--parallel` stays 4. Thus the router `MAX_INFLIGHT_PER_BACKEND` and the scaler `TARGET_PER_REPLICA` stay 4 also. These three values must always be equal.

One thread gives less throughput for each pod than 3 threads. The 4 slots still share each read of the weights (continuous batching). Thus the throughput for each CPU is approximately the same.

The router, the scaler and Prometheus request little CPU (0.2, 0.05 and 0.1). The router has no CPU limit, because CFS throttling adds latency to each token.

## Probes and termination

| Probe | Settings | Reason |
|---|---|---|
| startupProbe | `/health`, each 1 s, 60 failures | The model load can be slow on a new node, because the page cache is empty. The other probes start only after this probe succeeds. Thus a slow load does not cause a restart. |
| readinessProbe | `/health`, each 2 s, 2 failures | `/health` returns 200 only after the model load. Only ready pods are in the DNS records of the headless Service. Thus this probe decides when the router can see the pod. |
| livenessProbe | `/health`, each 10 s, timeout 5 s, 3 failures | It restarts a server that does not answer. It tolerates 30 s of failures, because a busy CPU can answer late. A restart costs a cold start. |

The router also does its own health checks each second. Thus the router can stop sending requests to a pod before Kubernetes marks the pod not ready.

**Termination.** llama-server stops immediately on SIGTERM. It does not wait for the running requests. The pod uses these settings:

1. Kubernetes removes the pod from the Service and runs `preStop: sleep 15` at the same time.
2. In these 15 seconds, the DNS records do not include the pod. The router removes the pod at its next DNS refresh (2 s). The running requests complete.
3. Then Kubernetes sends SIGTERM. The server stops.
4. `terminationGracePeriodSeconds: 30` is longer than the sleep. It is also equal to the notice time of a Spot VM.

The rolling update uses `maxSurge: 1, maxUnavailable: 0`. Thus the new pod is ready before the old pod stops.

## The replicas field

The scaler sets `spec.replicas` of `llama-server` through the scale subresource.
If the manifest has `replicas: N`, each `kubectl apply` sets the count back to N.
Thus the `llama-server` manifest has no `replicas` field.

Two cases:

| Case | What occurs |
|---|---|
| **First create** | The API server sets the default, 1 replica. The first pod starts. The scaler sets 0 replicas after `IDLE_TO_ZERO` with no traffic. |
| **Each later apply** | The manifest does not include the field. Thus `kubectl apply` does not change it, and the scaler's value stays. |

Why we accept 1 replica at the first create:

- The first deploy shows immediately that the model server starts and becomes ready.
- On GKE, the first create also puts the image on a node. The cost is one node for `IDLE_TO_ZERO` (5 minutes), approximately 0.01 USD.
- To start at 0, run `kubectl -n llm-serve scale deploy/llama-server --replicas=0` one time after the first apply. Do not add `replicas: 0` to the manifest.

A trap: do not add `replicas` to the manifest and then remove it later.
Client-side apply records the applied fields in the `last-applied-configuration` annotation.
If a field is in the annotation but not in the new manifest, `kubectl apply` deletes the field. The API server then sets the default, 1 replica.

We tested this in kind (refer to "kind validation").

## Kustomize overlays

The base uses short image names (`router`, `scaler`, `llama-server`). Each overlay sets the real names with the `images` field.

| Setting | kind overlay | gke overlay |
|---|---|---|
| Images | `llm-serve/<name>:dev`, loaded with `kind load` | `us-west1-docker.pkg.dev/llm-serving-517618/llm-serve/<name>:<git commit>` |
| `imagePullPolicy` | `IfNotPresent`. There is no registry. | Default (`IfNotPresent` for a fixed tag) |
| llama-server CPU | request 1, limit 2, 2 threads | request 1.25, limit 1.25, 1 thread (base) |
| llama-server memory | request 1 GiB, limit 1.5 GiB | 2 GiB (base) |
| Node placement | One node for all pods | `nodeSelector` for the `llama` pool and a toleration for its taint |
| Scaler `MAX_REPLICAS` | 3 (base) | 3 (base) |
| Scaler windows | scale-up 6 s, cooldown 20 s, idle-to-zero 60 s, startup grace 60 s | Code defaults: 10 s, 60 s, 5 min, 3 min |

The kind overlay uses strategic merge patches for `env`. These patches merge the list by `name`. Thus the order of the base list is not important.

The gke overlay uses the tag `TAG`. Kustomize has no variables, by design. `make deploy` replaces `:TAG` with the git commit that `make push` built. Do not run `kubectl apply -k deploy/overlays/gke` directly.

## GKE node pools

The goal is 0 model nodes when there is no traffic. But some pods must always run: the GKE system pods (kube-dns, metrics-server, konnectivity), the router, the scaler and Prometheus. The router must keep requests during a cold start, and the scaler must see them.

| Option | Evaluation |
|---|---|
| **Two pools: a small always-on pool and an autoscaled llama pool with min 0 (selected)** | The llama nodes cost money only when a llama-server pod runs. The always-on cost is one small node. |
| One e2-standard-2 pool with min 1 | The one node must hold the system pods (approximately 0.7 CPU), our small pods (0.35 CPU) and one llama-server pod (1.25 CPU). This is 2.3 CPU, more than 1.93. Also, this node never goes to 0. |
| One pool with min 0 | It does not work. The system pods and the router need a node. Thus the autoscaler never removes the last node. |
| GKE Autopilot | It bills by pod request, so scale-to-zero is automatic. But it gives less control of the node type, and the cold start includes the Autopilot node provisioning. It is a good alternative. |

The selected design:

| Pool | Machine | Nodes | Taint | Runs |
|---|---|---|---|---|
| `default-pool` (the system pool) | e2-standard-2 (2 vCPU, 8 GB) | 1, always on | none | GKE system pods, router, scaler, Prometheus |
| `llama` | e2-standard-2 (2 vCPU, 8 GB) | autoscaled, 0 to `LLAMA_MAX_NODES` (3) | `workload=llama:NoSchedule` | only llama-server |

`gcloud container clusters create` always names the first pool `default-pool`. This document calls it the system pool.

Why e2-standard-2 and not e2-medium for the system pool: an e2-medium has approximately 0.94 allocatable CPU. On our system node, the GKE pods request 0.65 CPU, and our pods request 0.35 CPU (measured: 0.998 CPU in total). This is more than an e2-medium can hold.

The taint keeps all other pods off the llama nodes. Thus the autoscaler can remove an llama node when its llama-server pod stops. A kube-dns pod on that node would prevent the removal.

`make up` sets `--autoscaling-profile optimize-utilization`. With this profile, the cluster autoscaler removes empty nodes faster than with the default profile (10 minutes).

### Free-trial limits and project quotas

The billing account is a GCP free trial. We read the quotas of the project `llm-serving-517618` on 2026-12-13.

| Quota or limit | Value | Use at the maximum (1 system node + 3 llama nodes) | Effect on the design |
|---|---|---|---|
| `E2_CPUS` (us-west1) | 8 | 8 vCPUs | 1 system node (2 vCPUs) and a maximum of 3 llama nodes (2 vCPUs each). |
| `CPUS_ALL_REGIONS` | 12 | 8 vCPUs | No effect. `E2_CPUS` is the lower limit. |
| `SSD_TOTAL_GB` (us-west1) | 250 GB | 160 GB | Each node has a 40 GB pd-balanced boot disk. Refer to "Boot disks". |
| `IN_USE_ADDRESSES` (us-west1) | 4 | 4 | Each node has one external IPv4 address. No address is free for a LoadBalancer. Refer to "Access and benchmarks". |
| `PREEMPTIBLE_CPUS` | 0 | 0 | Spot VMs possibly cannot start. `SPOT` is 0 by default, and `make up SPOT=1` prints a warning. |
| Credits | 300 USD, expire on 2027-03-14 | | All costs below come from the credits. A budget alert at 50 USD each month shows the spend before the credits are used. |
| GPUs | not available | | The GPU path (DESIGN.md, section 9) needs a paid account. |

**The quota check.** `make up` runs `make check-quota` first. The target calculates the maximum use of the configuration and stops if one value is more than its quota:

| Value | Calculation | Default | Make variable for the quota |
|---|---|---|---|
| vCPUs | system vCPUs + `LLAMA_MAX_NODES` × llama vCPUs | 2 + 3 × 2 = 8 | `VCPU_LIMIT` (8) |
| SSD disk | (1 + `LLAMA_MAX_NODES`) × `DISK_GB` | 4 × 40 = 160 GB | `SSD_LIMIT_GB` (250) |
| IP addresses | 1 + `LLAMA_MAX_NODES` | 4 | `IP_LIMIT` (4) |

The 8-vCPU design uses the vCPU quota and the address quota completely. Thus the configuration cannot have one more node.

**Boot disks.** The GKE default boot disk is 100 GB pd-balanced. pd-balanced counts as SSD quota. Thus 4 nodes with the default disk need 400 GB, and the creation of the fourth node fails. `make up` sets `--disk-type pd-balanced --disk-size 40` on both pools (`DISK_GB=40`). 4 × 40 GB = 160 GB. 40 GB holds the node image, the llama-server image (approximately 1.2 GB unpacked) and the logs.

**Node upgrades.** By default, GKE adds one extra node (a surge node) during a node upgrade. With 3 llama nodes, that node is a fifth node. It needs 2 more vCPUs, 40 GB more disk and a fifth IP address, and the upgrade fails on the quotas. Thus `make up` sets `--max-surge-upgrade 0 --max-unavailable-upgrade 1` on both pools. An upgrade then stops one node before it creates the new node.

The scaler `MAX_REPLICAS` (3) must be equal to `LLAMA_MAX_NODES` (3). With more replicas than nodes, the extra pods stay Pending.

### Access and benchmarks

The 4 nodes use the 4 external IP addresses. Thus the router Service stays `ClusterIP`. Do not change it to `LoadBalancer`: a load balancer needs a fifth address.

- **Access.** Use `kubectl -n llm-serve port-forward svc/router 8000:8000`.
- **Benchmarks.** Do not send benchmark traffic through a port-forward. All requests then go through the API server and one tunnel, and that tunnel becomes the bottleneck.
- **In-cluster k6.** `make k6-gke` runs `bench/k6/llm.js` as a Job in the cluster (`deploy/k6/job.yaml`). The Job sends requests to the router Service directly.

How `make k6-gke` works:

1. It deletes the earlier Job and the two ConfigMaps.
2. It creates the ConfigMap `k6-script` from `bench/k6/llm.js` and `bench/workloads/{short,sessions}.json`. The Job mounts them in the same layout as `bench/`. Thus the script works without changes.
3. It creates the ConfigMap `k6-env` from `K6_WORKLOAD`, `K6_SCENARIO`, `K6_RATE` and `K6_DURATION_S`.
4. It starts the Job, waits for it, and prints the pod log. The log contains the JSON summary of the script (`SUMMARY_OUT=stdout`).

Example: `make k6-gke K6_RATE=2 K6_DURATION_S=120 > summary.json`.

Decisions for the Job:

| Decision | Reason |
|---|---|
| The Makefile creates the ConfigMaps, not kustomize. | Kustomize cannot read files outside the kustomization directory. The bench files are in `bench/`. |
| `kubectl create`, not `kubectl apply`, for the ConfigMap. | `apply` also copies the files (approximately 155 KB) into an annotation. The limit of all annotations is 256 KB. |
| The Job runs on the system node. | It has no toleration for the llama taint. Thus k6 does not take CPU from a model server. Its request (0.5 CPU) fits next to the router. |
| `backoffLimit: 0` | A failed benchmark must not run again without a person who sees it. |
| `grafana/k6:2.4.0` | The same k6 version as the local benchmarks. |

We ran the Job on GKE on 2026-12-13 for all benchmarks in `results/gke/`. Refer to [results/gke/README.md](../../results/gke/README.md).

### Hourly cost

These are approximate us-west1 list prices. Verify them on the GCP pricing pages before you run `make up`.

| Item | On-demand | Spot |
|---|---|---|
| GKE cluster fee (zonal Standard) | 0.10 USD/h. The GKE free tier credit (74.40 USD/month) covers one zonal cluster for each billing account. | same |
| system node, e2-standard-2 | 0.067 USD/h | not used |
| `llama` node, e2-standard-2 | 0.067 USD/h | approximately 0.02 USD/h (the price changes) |
| 40 GB pd-balanced disk, for each node | 0.006 USD/h | same |
| External IPv4 address, for each node | 0.005 USD/h | same |

| State | On-demand | Spot llama pool |
|---|---|---|
| Idle: 0 llama nodes | approximately **0.07 USD/h** (1.70 USD/day) | same |
| 1 llama node | approximately 0.14 USD/h | approximately 0.09 USD/h |
| 3 llama nodes (the maximum) | approximately **0.27 USD/h** | approximately 0.13 USD/h |

These totals are the VM prices. Add approximately 0.01 USD/h for each node for its disk and its IP address. Add 0.10 USD/h if the GKE free tier credit is not available. Artifact Registry storage (about 0.6 GB of images) costs a few cents each month.

**Run `make down` at the end of every session.** The idle cluster still costs approximately 1.70 USD each day.

### Spot VMs

`make up SPOT=1` creates the `llama` pool with Spot VMs. The system pool always uses on-demand VMs.

| Advantage | Disadvantage |
|---|---|
| Approximately 60 to 70% less cost for each llama node | Google can stop a Spot VM at any time, with 30 seconds of notice. |
| | The project has a `PREEMPTIBLE_CPUS` quota of 0. Spot VMs possibly cannot start. This is not verified. |
| The workload has no state. A stopped pod loses only its running requests. | Spot capacity can be unavailable. Then the pod stays Pending. The router keeps requests for 180 s and then returns 503. |
| | A preemption causes a cold start on a new node. |

The router and the scaler do not use Spot VMs. If they stop, the full service stops. Also, nothing can then increase the llama pool from 0.
For benchmarks that measure latency, use on-demand VMs. A preemption during a benchmark changes the result.

## Images and Cloud Build

`make push` runs `gcloud builds submit` with `deploy/cloudbuild.yaml`. It does not build on the Mac.

- The Mac is arm64. The GKE nodes are amd64.
- An amd64 compile of llama.cpp under QEMU emulation is very slow. It also needs several GB of free disk.
- Cloud Build machines are amd64. Thus the build is native.
- The three builds run at the same time (`waitFor: ['-']`).
- `.gcloudignore` uploads only `docker/`, `router/`, `scaler/` and `scripts/`. It does not upload `models/` (470 MB). The llama-server Dockerfile downloads and verifies the model itself.
- BuildKit (`DOCKER_BUILDKIT=1`) is necessary. The Dockerfiles use `--platform=$BUILDPLATFORM`, cache mounts and per-Dockerfile `.dockerignore` files.

**Cost.** The default Cloud Build machine (e2-standard-2) has a free tier of 2,500 build-minutes each month. The llama.cpp compile is the longest step. `make push BUILD_MACHINE=e2-highcpu-8` is faster, but it is not in the free tier.

**Permissions.** If the push fails with "permission denied", give the Cloud Build service account the role `roles/artifactregistry.writer`.

We ran `make push` on 2026-12-13. The build took 35.6 min on the default machine: llama-server 34.7 min, scaler 7.1 min and router 3.0 min, at the same time. BuildKit worked with `gcr.io/cloud-builders/docker`.

The image tag is the short git commit (`TAG`). Run `make push` and `make deploy` at the same commit, or give the same `TAG=...` to both.

## kind validation

We ran these tests on 2026-12-13 in a one-node kind cluster on an Apple M4 Mac (Docker with 10 CPUs and 8 GB).
We used the kind overlay and the arm64 images.

| Test | Result |
|---|---|
| `make k8s-validate` | Both overlays render. The client dry-run passes. A server dry-run of the gke overlay also passes. |
| (a) Requests through `port-forward svc/router` | A completion and a streamed chat completion returned 200. The stream ended with `data: [DONE]`. Prometheus showed the router, the scaler and the llama-server pod as `up`. Prometheus found the pod through DNS. |
| First create | `llama-server` started with 1 replica, as expected. |
| The replicas field | With the scaler stopped, we set 2 replicas and ran `kubectl apply -k` again. The count stayed 2. The same apply set the `scaler` Deployment back to 1, because its manifest has `replicas: 1`. |
| (b) Scale to zero without traffic | The scaler set 2 → 1 after 20 s (`low_load`) and 1 → 0 after 60 s (`idle_to_zero`). The pod stopped 15 s later (the `preStop` sleep). The router then showed 0 backends. |
| (c) Scale from zero | 5 of 5 requests returned 200. Refer to the table below. |
| (d) Scale-up under load | 16 concurrent streamed requests on 1 replica. After 6 s (`SCALE_UP_WINDOW`), the scaler set 1 → 3 (`high_load`). The two new pods were ready 2 to 4 s later. Then the scaler held at the maximum (`at_max`). |
| (e) Kill a pod under load | We deleted one of the 3 pods with `--grace-period=0 --force`. The router removed the pod at the same second. A new pod was in the router 4 s later. 3 streams that ran on the killed pod stopped before `[DONE]`. The other 403 of 406 requests returned 200. There were no 429 or 503 responses. |
| Restarts | No pod restarted, and no pod had an OOM kill. |

Notes:

- The router retries a request on a different backend only before the first response byte. The 3 cut streams had started on the killed pod. Thus the router could not retry them. A client must retry a cut stream.
- A `kubectl scale` by a person is temporary. In one test, the scaler changed a manual 2 → 1 after 2 seconds, because there was no load.
- During the load test, p50 latency was 7.4 s and p99 was 19.1 s for 64 tokens. These numbers come from a laptop with 3 pods. They are not benchmark results.

### Cold start in kind

`scripts/kind-coldstart.sh` measures each run. The results are in `results/coldstart-kind.csv`.

- The time starts when the request leaves curl. It stops at the first response byte.
- The image was already on the node (`kind load`). Thus there is no image pull.

| Run | First byte (s) | Scaler set 0 → 1 (s) | Pod Ready (s) |
|---|---|---|---|
| 1 | 3.58 | 0.39 | 1.89 |
| 2 | 4.49 | 1.01 | 4.21 |
| 3 | 4.67 | 1.28 | 4.63 |
| 4 | 4.58 | 1.30 | 3.71 |
| 5 | 4.71 | 1.29 | 3.09 |
| **Median** | **4.58** | 1.28 | 3.71 |

The time has three parts:

1. **The scaler decision: 0.4 to 1.3 s.** The scaler polls the router each 2 s.
2. **The pod start: approximately 1.5 to 3.4 s more.** This includes the container creation, the model load and the readiness probe (each 2 s).
3. **The router: approximately 0 to 1.4 s more.** The router reads the DNS records each 2 s, and then it checks `/health`.

The Ready times come from `kubectl get` each 0.2 s. Thus they have an error of approximately 0.3 s.

The polling intervals (scaler 2 s, readiness 2 s, DNS 2 s) are a large part of the 4.6 s. Shorter intervals can decrease the cold start, but they add load on the API server and on DNS.

`make kind-deploy` builds the images first (`make images`). In this test the images already existed, and the build cache was deleted to save disk. Thus we ran the two steps of the target directly: `kind load docker-image` and `kubectl apply -k deploy/overlays/kind`.

### scaler/e2e/kind.sh

The first run failed in phase 1. The cause was not the scaler. The script used port 18000 for its fake router. A different router on the same host already used port 18000. Thus the scaler read the load of the other router.
We changed the script: `LOAD_PORT` and `METRICS_PORT` are variables now, and the script stops with a clear error when a port is in use.
The second run (`LOAD_PORT=28500 METRICS_PORT=29590`) passed:

- 0 → 1 in 1 s
- scale-up to 4 in steps
- no scale-down during a 25 s router outage
- 4 → 1 in steps
- 1 → 0 after 31 s

## Differences between kind and GKE

| Item | kind | GKE |
|---|---|---|
| CPU architecture | arm64 (Mac) | amd64 |
| Nodes | One node for all pods | system pool (`default-pool`) and `llama` pool |
| Scale from zero | The image is already on the node. Only the pod start and the model load. Median 4.6 s. | The cluster autoscaler must add a node (approximately 47 s), and the node must pull the image (approximately 28 s). Median 84.7 s. |
| llama-server CPU | 2 threads, limit 2, on Apple M-series cores | 1 thread, limit 1.25, on e2 vCPUs (slower cores) |
| Scaler windows | Short (60 s to zero) | Code defaults (5 minutes to zero) |
| Images | `kind load`, no registry | Artifact Registry, built by Cloud Build |
| Cost | Free | Refer to "Hourly cost" |

The cold start on GKE from 0 nodes is thus much longer than in kind. We measured 84.2 to 90.7 s (3 runs). With a llama node that already has the image, it was 4.4 to 10.9 s. Both are less than the router `COLD_START_TIMEOUT` (180 s) and the scaler `STARTUP_GRACE` (3 minutes). Refer to [results/gke/README.md](../../results/gke/README.md).

Two more differences that we found on GKE:

- **DNS caching.** NodeLocal DNSCache keeps a `cluster.local` answer for up to 30 s. The router thus sees a new pod up to 30 s late. In kind, CoreDNS uses a TTL of 5 s.
- **CPU speed.** One e2 thread is much slower than one M4 core. The router needs `BACKEND_STREAM_IDLE_TIMEOUT=180s`, because a long prefill sends no bytes for more than 30 s.
