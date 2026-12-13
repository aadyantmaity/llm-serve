#!/usr/bin/env python3
"""Join the autoscaling samples and the k6 raw samples into 5-second rows.

    autoscale.py samples.tsv k6.raw.csv.gz results/gke/autoscale.csv

samples.tsv: ms, spec.replicas, ready replicas, llama nodes, /internal/load JSON
(one line each 2 s). t = 0 is the first sample.
Output columns: t_s, spec_replicas, ready_replicas, llama_nodes, waiting,
queued, inflight (the last sample in the bin), n_ok, n_failed, n_429
(requests that ended in the bin), ttft_p50_ms, ttft_max_ms (successful
requests that ended in the bin).
"""
import csv
import gzip
import json
import sys

samples_path, raw_path, out_path = sys.argv[1:4]
BIN = 5

samples = []
for line in open(samples_path):
    ms, spec, ready, nodes, load = line.rstrip("\n").split("\t", 4)
    try:
        load = json.loads(load)
    except ValueError:
        load = {}
    samples.append((int(ms), spec, ready, nodes, load))
t0 = samples[0][0]

outcomes, ttfts = [], []
with gzip.open(raw_path, "rt") as f:
    for r in csv.DictReader(f):
        t = (int(r["timestamp"]) - t0) / 1000
        if r["metric_name"] == "req_outcome":
            outcomes.append((t, r["extra_tags"].split("outcome=", 1)[1].split("&")[0]))
        elif r["metric_name"] == "ttft_ms":
            ttfts.append((t, float(r["metric_value"])))


def pct(v, q):
    v = sorted(v)
    return round(v[min(len(v) - 1, int(q * len(v)))], 1) if v else ""


end = max([(s[0] - t0) / 1000 for s in samples] + [t for t, _ in outcomes])
with open(out_path, "w", newline="") as f:
    w = csv.writer(f)
    w.writerow(["t_s", "spec_replicas", "ready_replicas", "llama_nodes", "waiting", "queued", "inflight",
                "n_ok", "n_failed", "n_429", "ttft_p50_ms", "ttft_max_ms"])
    for b in range(0, int(end) + 1, BIN):
        s = [x for x in samples if b <= (x[0] - t0) / 1000 < b + BIN]
        last = s[-1] if s else (None, "", "", "", {})
        o = [k for t, k in outcomes if b <= t < b + BIN]
        lat = [v for t, v in ttfts if b <= t < b + BIN]
        w.writerow([b, last[1], last[2], last[3], last[4].get("waiting_for_backend", ""),
                    last[4].get("queued", ""), last[4].get("inflight", ""),
                    o.count("ok"), sum(1 for k in o if k not in ("ok", "429")), o.count("429"),
                    pct(lat, 0.5), max(lat) if lat else ""])
