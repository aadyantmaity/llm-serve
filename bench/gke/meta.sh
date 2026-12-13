#!/usr/bin/env bash
# Write results/gke/meta.json: the cluster, the nodes and the pod settings.
# It reads only (kubectl get, gcloud ... list/describe). Run it while llama
# nodes exist, so that their CPU platform is in the file.
#
#   bench/gke/meta.sh [KEY=VALUE ...]
source "$(dirname "$0")/lib.sh"
ZONE=${ZONE:-us-west1-a}
CLUSTER=${CLUSTER:-llm-serve}
W=$(mktemp -d)

kubectl --context "$CTX" get nodes -o json >"$W/nodes.json"
gcloud compute instances list --filter="zone:$ZONE" --format=json >"$W/instances.json"
gcloud container clusters describe "$CLUSTER" --zone "$ZONE" --format=json >"$W/cluster.json"
k get deploy -o json >"$W/deploy.json"
k get pods -o json >"$W/pods.json"
pod=$(k get pods -l app=llama-server -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
[[ -n $pod ]] && k logs "$pod" 2>/dev/null | grep -E 'n_threads|n_slots|load_model: loading' >"$W/system_info.txt" || : >"$W/system_info.txt"

"$PY" - "$W" "$RESULTS/meta.json" "$@" <<'EOF'
import json, sys, datetime as dt
w, out, *kv = sys.argv[1:]
L = lambda n: json.load(open(f"{w}/{n}"))
nodes, inst, cl, dep, pods = L("nodes.json"), L("instances.json"), L("cluster.json"), L("deploy.json"), L("pods.json")
cpu = {i["name"]: i.get("cpuPlatform") for i in inst}
meta = {
    "written_utc": dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "cluster": {"name": cl["name"], "location": cl["location"], "version": cl.get("currentMasterVersion"),
                "autoscaling_profile": cl.get("autoscaling", {}).get("autoscalingProfile"),
                "node_pools": [{"name": p["name"], "machine_type": p["config"]["machineType"],
                                "disk": f'{p["config"].get("diskSizeGb")} GB {p["config"].get("diskType")}',
                                "spot": p["config"].get("spot", False),
                                "autoscaling": p.get("autoscaling", {})} for p in cl["nodePools"]]},
    "nodes": [{"name": n["metadata"]["name"],
               "pool": n["metadata"]["labels"].get("cloud.google.com/gke-nodepool"),
               "machine_type": n["metadata"]["labels"].get("node.kubernetes.io/instance-type"),
               "cpu_platform": cpu.get(n["metadata"]["name"]),
               "allocatable_cpu": n["status"]["allocatable"]["cpu"],
               "allocatable_memory": n["status"]["allocatable"]["memory"],
               "kernel": n["status"]["nodeInfo"]["kernelVersion"],
               "os_image": n["status"]["nodeInfo"]["osImage"],
               "kubelet": n["status"]["nodeInfo"]["kubeletVersion"],
               "container_runtime": n["status"]["nodeInfo"]["containerRuntimeVersion"]} for n in nodes["items"]],
    "deployments": {d["metadata"]["name"]: {
        "image": d["spec"]["template"]["spec"]["containers"][0]["image"],
        "resources": d["spec"]["template"]["spec"]["containers"][0].get("resources"),
        "env": {e["name"]: e.get("value") for e in d["spec"]["template"]["spec"]["containers"][0].get("env", [])}}
        for d in dep["items"]},
    "image_digests": sorted({c["imageID"] for p in pods["items"] for c in p["status"].get("containerStatuses", []) if c.get("imageID")}),
    "llama_system_info": open(f"{w}/system_info.txt").read().strip(),
    "k6": "grafana/k6:2.4.0 as a Job on the system node (deploy/k6/job.yaml)",
    "notes": "Power-independent facts: cloud VMs, no laptop power or thermal state.",
}
for x in kv:
    k_, v = x.split("=", 1); meta.setdefault("run", {})[k_] = v
json.dump(meta, open(out, "w"), indent=1)
print(f"wrote {out}")
EOF
rm -rf "$W"
