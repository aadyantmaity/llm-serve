#!/usr/bin/env python3
"""Print one row of results/gke/coldstart.csv from the saved Kubernetes objects.

    coldstart_row.py PREFIX T0_MS SPEC_MS RUN KIND HTTP_CODE TTFB_S TOTAL_S NODE

PREFIX.pod.json, PREFIX.node.json and PREFIX.events.json are the pod, its
node and the events of the pod (kubectl get -o json). T0_MS is the time of
the request (ms). SPEC_MS is the time when spec.replicas became 1 (empty if
not known). All output times are seconds after T0. Kubernetes times have a
resolution of 1 s.
"""
import datetime as dt
import json
import re
import sys

pre, t0, spec_t, run, kind, code, ttfb, total, node = sys.argv[1:10]
t0 = int(t0) / 1000


def ts(s):
    return dt.datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc).timestamp()


def rel(t):
    return "" if t is None else f"{t - t0:.1f}"


pod = json.load(open(pre + ".pod.json"))
nd = json.load(open(pre + ".node.json"))
ev = json.load(open(pre + ".events.json"))["items"]
cond = {c["type"]: ts(c["lastTransitionTime"]) for c in pod["status"]["conditions"]}
ncond = {c["type"]: ts(c["lastTransitionTime"]) for c in nd["status"]["conditions"]}
node_created = ts(nd["metadata"]["creationTimestamp"])
started = pod["status"]["containerStatuses"][0]["state"].get("running", {}).get("startedAt")
pull = ""
for e in ev:
    m = re.search(r"Successfully pulled image .* in ([0-9.]+)(ms|s)", e.get("message", ""))
    if m:
        pull = float(m.group(1)) / (1000 if m.group(2) == "ms" else 1)
    elif "already present on machine" in e.get("message", ""):
        pull = 0.0
# A node created before the request (warm node) gets empty node columns.
nc = node_created if node_created >= t0 - 1 else None
nr = ncond.get("Ready") if nc else None
print(",".join(str(x) for x in [
    run, kind, dt.datetime.fromtimestamp(t0, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    ttfb, total, code, "" if not spec_t else f"{int(spec_t) / 1000 - t0:.1f}",
    rel(nc), rel(nr), rel(cond.get("PodScheduled")),
    "" if pull == "" else f"{pull:.1f}", rel(ts(started)) if started else "", rel(cond.get("Ready")), node]))
