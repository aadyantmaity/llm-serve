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
| `bench/gke/` | The GKE benchmark runners and `run_all.sh` (`make bench-gke`) |
| `docker/llama-cpp-base/` | The llama.cpp compile, as a separate base image |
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
| ServiceAccount, Role, RoleBinding `scaler` | `scaler-rbac.yaml` | Refer to `scaler.md`. The Role can also list EndpointSlices. |
| ServiceAccount, Role, RoleBinding `router` | `router-rbac.yaml` | `get`, `list` and `watch` on `endpointslices` in `llm-serve` only. Refer to `router.md`, section 6. |
| Deployment `llama-server` | `llama-server.yaml` | No `replicas` field. Refer to "The replicas field". |
| Service `llama-server-headless` | `llama-server.yaml` | `clusterIP: None` |
| Deployment and Service `router` | `router.yaml` | One replica in the base, 2 in the GKE overlay. `DISCOVERY_MODE=endpointslices`, `BACKEND_DNS` as the fallback |
| Service `router-headless` | `router-headless.yaml` | `clusterIP: None`. The scaler and Prometheus find each router pod through it. |
| PodDisruptionBudget `router` | `overlays/gke/router-pdb.yaml` | GKE only. `maxUnavailable: 1` |
| Deployment and Service `scaler` | `scaler.yaml` | One replica, `Recreate` strategy. The Service is only for Prometheus. |
| Deployment and Service `prometheus`, ConfigMap `prometheus-config` | `prometheus.yaml`, `prometheus.yml` | DNS service discovery, no RBAC |

### Why the Service of llama-server is headless

- A headless Service has no virtual IP. Its DNS name gives one A record for each ready pod.
- The router reads these records each 2 seconds. Then it balances the requests itself.
- A normal ClusterIP Service hides the pods behind one IP. The router then cannot count the slots and the queue of each pod.

### Router replicas: 1 in kind and compose, 2 on GKE

- The router keeps the queues and the in-flight counts of each backend in memory. Each router knows only its own requests.
- Thus the scaler does not read the load through the `router` Service. It lists the EndpointSlices of `router-headless`, reads each router pod and adds the counts (`ROUTER_SERVICE`). Refer to `scaler.md`, "Several router replicas".
- Prometheus scrapes each router pod through the DNS name of `router-headless`.
- The GKE overlay sets 2 replicas and a PodDisruptionBudget (`maxUnavailable: 1`). A router that stops then does not stop the service.
- Both routers run on the one system node. Thus 2 routers do not protect against the loss of that node.
- A second router requests 0.2 CPU more on the system node. We did not measure the system node with 2 routers.
- kind and compose keep 1 router. This keeps the laptop setup small.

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

The project quotas limit the cluster to 4 nodes and to 8 E2 vCPUs (refer to "Account and project quotas"). Thus each llama node is an e2-standard-2 by default.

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

`--parallel` stays 4. Thus the scaler `TARGET_PER_REPLICA` stays 4 also. The router `MAX_INFLIGHT_PER_BACKEND` is `--parallel` divided by the number of routers: 4 in the base (1 router), 2 in the GKE overlay (2 routers). The routers together then send a maximum of 4 requests to a pod. See "Several router replicas" in DESIGN.md.

One thread gives less throughput for each pod than 3 threads. The 4 slots still share each read of the weights (continuous batching). Thus the throughput for each CPU is approximately the same.

The router, the scaler and Prometheus request little CPU (0.2, 0.05 and 0.1). The router has no CPU limit, because CFS throttling adds latency to each token.

### c2d-standard-2 as the llama machine

`make up LLAMA_MACHINE=c2d-standard-2` uses AMD EPYC (C2D) nodes for the llama pool. The default stays e2-standard-2, so that new results compare with the results in `results/gke/`.

| Item | e2-standard-2 | c2d-standard-2 |
|---|---|---|
| vCPUs | 2 (1 physical core with 2 hyperthreads) | 2 (1 physical core with SMT) |
| Memory | 8 GB | 8 GB |
| Allocatable CPU | 1.930 (measured) | approximately 1.93 (the same GKE reservation for 2 vCPUs; not measured) |
| llama-server pod | 1.25 CPU, 1 thread | 1.25 CPU, 1 thread: it fits in the same way |
| Speed for each core | Intel Broadwell in our run | approximately 2 times faster (approximate; to verify) |
| Price | approximately 0.067 USD/h | approximately 0.09 USD/h (approximate; to verify) |

**Why 1 thread also on c2d.** The 2 vCPUs are the 2 SMT threads of one core. A second llama.cpp thread shares the execution units and the memory bandwidth of the same core, so it adds little to decode. Also, 2 threads need a CPU limit of 2, and only approximately 1.63 CPU is free on the node. A limit below the thread count causes CFS throttling. Thus the pod keeps 1 thread and 1.25 CPU.

**Planned experiment: e2 against c2d.** Run `make bench-gke` two times: one time with the default, one time with `LLAMA_MACHINE=c2d-standard-2`. Compare the cold start, the batching throughput at saturation and the policy TTFT. Expected result: lower TTFT and higher throughput on c2d at a cost approximately 35% higher for each node. Not measured yet.

## Probes and termination

| Probe | Settings | Reason |
|---|---|---|
| startupProbe | `/health`, each 1 s, 60 failures | The model load can be slow on a new node, because the page cache is empty. The other probes start only after this probe succeeds. Thus a slow load does not cause a restart. |
| readinessProbe | `/health`, each 2 s, 2 failures | `/health` returns 200 only after the model load. Only ready pods are ready endpoints in the EndpointSlices (and in the DNS records) of the headless Service. Thus this probe decides when the router can see the pod. |
| livenessProbe | `/health`, each 10 s, timeout 5 s, 3 failures | It restarts a server that does not answer. It tolerates 30 s of failures, because a busy CPU can answer late. A restart costs a cold start. |

The router also does its own health checks each second. Thus the router can stop sending requests to a pod before Kubernetes marks the pod not ready.

**Termination.** llama-server stops immediately on SIGTERM. It does not wait for the running requests. The pod uses these settings:

1. Kubernetes removes the pod from the Service and runs `preStop: sleep 15` at the same time.
2. In these 15 seconds, the EndpointSlice marks the pod as terminating, and the DNS records do not include the pod. The router removes the pod when the watch reports the change (or at its next DNS refresh, 2 s, in DNS mode). The running requests complete.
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

### Account and project quotas

The billing account was a free trial. It is now a paid account. The remaining free-trial credit is used first, then the card is charged. A budget alert is set. We read the quotas of the project `llm-serving-517618` on 2026-12-14.

| Quota or limit | Value | Use at the default maximum (1 system node + 3 e2 llama nodes) | Effect on the design |
|---|---|---|---|
| `CPUS_ALL_REGIONS` | 12 | 8 vCPUs | The binding CPU limit for all families. 3 c2d-standard-4 llama nodes (14 vCPUs) do not fit. |
| `CPUS` (us-west1) | 32 | 8 vCPUs | No effect. |
| `E2_CPUS` (us-west1) | 8 | 8 vCPUs | 1 e2 system node and a maximum of 3 e2 llama nodes. |
| `C2D_CPUS`, `N2_CPUS` (us-west1) | 32 each | 0 | Space for c2d or n2 llama nodes, inside the limit of 12. |
| `C3_CPUS`, `N2D_CPUS` (us-west1) | 8 each | 0 | |
| `SSD_TOTAL_GB` (us-west1) | 250 GB | 160 GB | Each node has a 40 GB pd-balanced boot disk. Refer to "Boot disks". |
| `IN_USE_ADDRESSES` (us-west1) | 4 | 4 | Each node has one external IPv4 address. This is the binding limit for the node count. Refer to "More than 4 nodes". |
| `PREEMPTIBLE_CPUS` | 0 | 0 | Spot VMs possibly cannot start. `SPOT` is 0 by default, and `make up SPOT=1` prints a warning. |

**The quota check.** `make up` runs `make check-quota` first. The target calculates the maximum use of the configuration and stops if one value is more than its quota:

| Value | Calculation | Default | Make variable for the quota |
|---|---|---|---|
| vCPUs, all families | system vCPUs + `LLAMA_MAX_NODES` × llama vCPUs | 2 + 3 × 2 = 8 | `CPU_LIMIT_ALL` (12), `CPU_LIMIT_REGION` (32) |
| vCPUs of the llama family | `LLAMA_MAX_NODES` × llama vCPUs, plus the system node if it is the same family | 8 (e2) | `CPU_LIMIT_e2` (8), `CPU_LIMIT_c2d` (32), `CPU_LIMIT_c3` (8), `CPU_LIMIT_n2` (32), `CPU_LIMIT_n2d` (8) |
| SSD disk | (1 + `LLAMA_MAX_NODES`) × `DISK_GB` | 4 × 40 = 160 GB | `SSD_LIMIT_GB` (250) |
| IP addresses | 1 + `LLAMA_MAX_NODES` | 4 | `IP_LIMIT` (4) |

The target reads the vCPU count from the machine name (`<family>-<type>-<vCPUs>`). It stops for a name that it cannot read (for example a custom type) and for a family with no known quota.

| Test | Result |
|---|---|
| Default (e2-standard-2, 3 llama nodes) | passes: 8 of 12 vCPUs, 8 of 8 e2 vCPUs, 160 GB, 4 IP addresses |
| `LLAMA_MAX_NODES=4` | refused: 10 e2 vCPUs (quota 8) and 5 IP addresses (quota 4) |
| `LLAMA_MACHINE=c2d-standard-4` | refused: 14 vCPUs (quota `CPUS_ALL_REGIONS` 12) |
| `LLAMA_MACHINE=c2d-standard-2` | passes: 8 of 12 vCPUs, 6 of 32 c2d vCPUs |

**Boot disks.** The GKE default boot disk is 100 GB pd-balanced. pd-balanced counts as SSD quota. Thus 4 nodes with the default disk need 400 GB, and the creation of the fourth node fails. `make up` sets `--disk-type pd-balanced --disk-size 40` on both pools (`DISK_GB=40`). 4 × 40 GB = 160 GB. 40 GB holds the node image, the llama-server image (approximately 1.2 GB unpacked) and the logs.

**Node upgrades.** By default, GKE adds one extra node (a surge node) during a node upgrade. With 3 llama nodes, that node is a fifth node. It needs 2 more vCPUs, 40 GB more disk and a fifth IP address, and the upgrade fails on the quotas. Thus `make up` sets `--max-surge-upgrade 0 --max-unavailable-upgrade 1` on both pools. An upgrade then stops one node before it creates the new node.

The scaler `MAX_REPLICAS` (3) must be equal to `LLAMA_MAX_NODES` (3). With more replicas than nodes, the extra pods stay Pending.

**More than 4 nodes.** Each public GKE node uses one external IPv4 address, and the quota is 4. To have more nodes, use private nodes (`--enable-private-nodes`). Private nodes have no external address. Then:

- Private Google Access lets the nodes pull from Artifact Registry. All our images are in Artifact Registry, except Prometheus (Docker Hub) and k6 (Docker Hub). Copy these two images to Artifact Registry.
- Cloud NAT gives the nodes access to the internet, if a pod needs it. Cloud NAT costs money (approximately 0.045 USD/h for each gateway and a fee for each GB). Ask before you create it.

We did not do this. The current design stays inside 4 nodes.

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

The account is paid. The remaining free-trial credit is used first, then the card is charged. A budget alert is set.

| Item | On-demand | Spot |
|---|---|---|
| GKE cluster fee (zonal Standard) | 0.10 USD/h. The GKE free tier credit (74.40 USD/month) covers one zonal cluster for each billing account. | same |
| system node, e2-standard-2 | 0.067 USD/h | not used |
| `llama` node, e2-standard-2 (default) | 0.067 USD/h | approximately 0.02 USD/h (the price changes) |
| `llama` node, c2d-standard-2 | approximately 0.09 USD/h (to verify) | not verified |
| 40 GB pd-balanced disk, for each node | 0.006 USD/h | same |
| External IPv4 address, for each node | 0.005 USD/h | same |

| State | e2 llama pool | c2d llama pool |
|---|---|---|
| Idle: 0 llama nodes | approximately **0.07 USD/h** (1.70 USD/day) | same |
| 1 llama node | approximately 0.14 USD/h | approximately 0.16 USD/h |
| 3 llama nodes (the maximum) | approximately **0.27 USD/h** | approximately 0.34 USD/h |

These totals are the VM prices. Add approximately 0.01 USD/h for each node for its disk and its IP address. Add 0.10 USD/h if the GKE free tier credit is not available. Artifact Registry storage (about 0.6 GB of images) costs a few cents each month.

Our full GKE run on 2026-12-13 (3 h 48 min) cost approximately 0.91 USD, or 1.29 USD with the cluster fee. Refer to [results/gke/README.md](../../results/gke/README.md).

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

Each image tag is the last git commit that changed the files of the image. `make push` and `make deploy` calculate the same tags. Refer to "Faster runs".

## Faster runs

The first GKE run took 35.6 min of Cloud Build and 3 h 48 min of cluster time. These changes make the next runs shorter:

| Change | How to use it | Expected effect |
|---|---|---|
| **Skip unchanged images.** The llama.cpp compile is in its own image, `llama-cpp-base:<llama.cpp tag>`. The llama-server image starts FROM it and adds the model. Each image tag is the last git commit that changed its files. `make push` asks Artifact Registry and builds only the missing images. | `make push`. `FORCE=1` builds all four images. `make push` refuses uncommitted image files, because the tag would not change (`ALLOW_DIRTY=1` to override). | No build when nothing changed. A router or scaler change: approximately 3 to 7 min. A model or llama-server setting change: approximately 1 min. A new llama.cpp tag: approximately 35 min, as before. |
| **GKE image streaming.** `make up` sets `--enable-image-streaming` on both pools. A node starts the container before the full image is on the node. It is free with Artifact Registry. | Automatic. | The measured image pull was approximately 28 s of the 85 s cold start. llama-server reads the full model (491 MB) at startup, so part of this time moves into the model load. Expected: a cold start that is some seconds shorter. **Not measured yet.** |
| **No pod restarts between policy cells.** Each cell uses a new `RUN_ID`. The first line of each session prompt contains it, so no prompt can match a cached prefix of an earlier cell. | Default (`COLD_CACHE=0`). `COLD_CACHE=1` restarts the 3 pods for each cell. | Approximately 40 s less for each cell. The tradeoff: the slots, the prompt cache and the process are warm, not empty. The KV cache of an earlier cell cannot help, but the page cache and the allocator are already warm. |
| **One unattended run.** `make bench-gke` asks y/N one time (with the cost), then runs `make push`, `make up`, `make deploy`, the suites, `meta.json` and the plots. A trap always runs `make down`, also after a failure or Ctrl-C. It prints the cluster time and the estimated cost. | `make bench-gke`. `SUITES="autoscale coldstart policies failure batching"` selects the suites. | The "Middle" plan: approximately 40 min of benchmarks and approximately 75 min of cluster time (approximately 0.50 USD). |

The Middle-plan defaults of `make bench-gke`:

| Suite | Default |
|---|---|
| autoscale | From 0 replicas and 0 llama nodes, ramp to 1 req/s for 240 s, 120 s after the load. The first pod also gives the from-zero cold start (`coldstart.csv`, kind `autoscale_first`). |
| coldstart | 1 warm-node run |
| policies | 3 policies × 2 rates (2 and 3 sessions/min) × 2 repetitions, 60 s each, `COLD_CACHE=0` |
| failure | 1 forced kill of 1 of 3 pods at 0.25 req/s |
| batching | `--parallel` 1, 4 and 8 at 0.1 and 0.4 req/s, 1 repetition, k6 to the pod directly |

With 60 s cells and 1 or 2 repetitions, the results have fewer requests and no good measure of the spread. Use them for a quick comparison, not as final numbers.

**Stop a run early.** Run `make bench-stop`. It creates the file `bench/STOP`. Then:

1. The cell that runs now completes and writes its row.
2. Each runner skips its remaining cells. It writes the line "STOP file found: skipping N remaining cells".
3. `make bench-gke` skips the remaining suites.
4. The plots use the rows that exist.
5. The trap runs `make down` and the cleanup listing, as always.

`make bench-gke` deletes an old `bench/STOP` file at the start and writes a warning. Thus an old file cannot stop a new run. Git ignores the file.

**Watch a run.** Run `make bench-gke` in the background and read its output. Each cell writes one line when it starts. Each k6 Job writes a progress line each 30 s. No step waits for more than a few seconds without a check.

**Test without a cluster.** `DRY_RUN=1` makes no cloud calls and no cluster calls. The script prints the `make`, `gcloud` and `kubectl` commands and the cells of each suite. `DRY_CELL_S` sets the time for each cell. Use it to test the flow and the stop file:

```sh
echo y | DRY_RUN=1 DRY_CELL_S=1 bench/gke/run_all.sh
```

Two more options that we did not do:

| Option | Effect | Why not now |
|---|---|---|
| A larger Cloud Build machine (`make push BUILD_MACHINE=e2-highcpu-8`) | The llama.cpp compile in approximately 10 min, not 35 min | It is not in the free tier: approximately 0.15 USD for each full build. With the base image, the compile is rare. |
| Compute-optimized llama nodes (for example c2d-standard-2) | Faster cores: shorter prefill, a shorter TTFT and a higher throughput | When we planned it, it needed a paid account. The account is now paid (the upgrade keeps the remaining credit). `LLAMA_MACHINE=c2d-standard-2` is now possible. Refer to "c2d-standard-2 as the llama machine". |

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
3. **The router: approximately 0 to 1.4 s more.** The router reads the DNS records each 2 s, and then it checks `/health`. (These runs used DNS discovery. The router now watches EndpointSlices. We did not measure the cold start again.)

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

- **DNS caching.** NodeLocal DNSCache keeps a `cluster.local` answer for up to 30 s. With DNS discovery, the router thus saw a new pod up to 30 s late. In kind, CoreDNS uses a TTL of 5 s. The router now watches EndpointSlices, and DNS is only the fallback. We did not measure the effect on GKE yet.
- **CPU speed.** One e2 thread is much slower than one M4 core. The router needs `BACKEND_STREAM_IDLE_TIMEOUT=180s`, because a long prefill sends no bytes for more than 30 s.
