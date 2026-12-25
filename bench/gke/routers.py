#!/usr/bin/env python3
"""Read the load and the metrics of every router pod (GKE runs).

GKE runs 2 router replicas. A port-forward to svc/router connects to only one
of them, so its numbers show only part of the traffic. This tool asks each
router pod through the Kubernetes API server proxy
(/api/v1/namespaces/NS/pods/POD:8000/proxy/PATH). It needs no port-forward.

    routers.py load              print one JSON object for all routers
    routers.py metrics           print the /metrics text of all routers
    routers.py sample OUT.tsv    each second, append: ms healthy_backends retries rejected
                                 (the same columns as `failure.py sample`)

How the load of the routers is combined:
  - queued, inflight and waiting_for_backend: the sum. Each request is in
    exactly one router.
  - healthy_backends and total_backends: the minimum. A backend counts only
    when every router uses it. Thus "3 healthy" means that all routers see 3,
    and an ejection shows at the first router that ejects.
  - routers: the number of router pods.
If one router does not answer, `load` prints {} and `sample` writes empty
fields. A partial sum would look like a drop in load.

The /metrics text of the routers is put one after the other. promstats sums
all series with the same name and labels, so counters and histograms add up.

Environment: KUBE_CONTEXT (default: the GKE context), NAMESPACE (llm-serve),
ROUTER_PORT (8000).
"""
import json
import os
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor

import promstats

CTX = os.environ.get("KUBE_CONTEXT", "gke_llm-serving-517618_us-west1-a_llm-serve")
NS = os.environ.get("NAMESPACE", "llm-serve")
PORT = os.environ.get("ROUTER_PORT", "8000")
SUMMED = ("queued", "inflight", "waiting_for_backend")
MINIMUM = ("healthy_backends", "total_backends")


def kubectl(*args, timeout=5):
    return subprocess.run(["kubectl", "--context", CTX, "-n", NS, *args],
                          capture_output=True, text=True, timeout=timeout, check=True).stdout


def pods():
    """Names of the running router pods."""
    out = kubectl("get", "pods", "-l", "app=router", "--field-selector=status.phase=Running",
                  "-o", "jsonpath={.items[*].metadata.name}")
    return sorted(out.split())


def get(pod, path):
    return kubectl("get", "--raw", f"/api/v1/namespaces/{NS}/pods/{pod}:{PORT}/proxy{path}")


def get_all(path):
    """{pod: body or None} for every router pod. The calls run in parallel."""
    names = pods()

    def one(pod):
        try:
            return get(pod, path)
        except (subprocess.SubprocessError, OSError):
            return None

    with ThreadPoolExecutor(max_workers=max(1, len(names))) as ex:
        return dict(zip(names, ex.map(one, names)))


def combine(loads):
    """Combine the /internal/load objects of all routers (see the module doc)."""
    if not loads:
        return {}
    out = {k: sum(l[k] for l in loads) for k in SUMMED}
    out.update({k: min(l[k] for l in loads) for k in MINIMUM})
    out["routers"] = len(loads)
    return out


def load():
    try:
        bodies = get_all("/internal/load")
        if not bodies or None in bodies.values():
            return {}
        return combine([json.loads(b) for b in bodies.values()])
    except (subprocess.SubprocessError, OSError, ValueError, KeyError):
        return {}


def metrics():
    """The /metrics text of all routers, or "" if one router does not answer."""
    try:
        bodies = get_all("/metrics")
    except (subprocess.SubprocessError, OSError):
        return ""
    if not bodies or None in bodies.values():
        return ""
    return "\n".join(bodies.values())


def sample(out):
    with open(out, "a") as f:
        while True:
            t = int(time.time() * 1000)
            healthy, retries, rejected = "", "", ""
            l, text = load(), metrics()
            if l and text:
                m = promstats.parse(text)
                healthy = l["healthy_backends"]
                retries = promstats.total(m, "router_retries_total")
                rejected = promstats.total(m, "router_rejected_total")
            f.write(f"{t}\t{healthy}\t{retries}\t{rejected}\n")
            f.flush()
            time.sleep(max(0.0, 1.0 - (time.time() * 1000 - t) / 1000))


def main(argv):
    if argv[:1] == ["load"]:
        print(json.dumps(load()))
    elif argv[:1] == ["metrics"]:
        sys.stdout.write(metrics())
    elif argv[:1] == ["sample"] and len(argv) == 2:
        sample(argv[1])
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
