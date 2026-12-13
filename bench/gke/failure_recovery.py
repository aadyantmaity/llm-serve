#!/usr/bin/env python3
"""Recovery times of the GKE failure runs, from the router samples.

    failure_recovery.py OUT_DIR results/gke/failure_recovery.csv

bench/failure.py measures "rejoined" from the restart event. On GKE the
router still counts the killed pod as healthy for some seconds after the
kill, so that value does not show the recovery. This script uses the
samples of /internal/load (one each second) directly:

  ejected_s     kill -> the first sample with fewer than 3 healthy backends
  recovered_s   kill -> the first sample with 3 healthy backends again,
                after the ejection (the replacement pod is in the routing set)
  pod_ready_s   kill -> the replacement pod is Ready (events.tsv "restart")
"""
import csv
import sys
from pathlib import Path

out_dir, out_csv = Path(sys.argv[1]), sys.argv[2]
rows = []
for ev_path in sorted(out_dir.glob("rep*.events.tsv")):
    rep = ev_path.name.split(".")[0]
    ev = dict(line.split("\t") for line in ev_path.read_text().splitlines() if line)
    kill, ready, n = int(ev["kill"]), int(ev["restart"]), int(ev["n_servers"])
    samples = []
    for line in (out_dir / f"{rep}.samples.tsv").read_text().splitlines():
        ms, healthy, *_ = line.split("\t")
        if healthy:
            samples.append((int(ms), int(healthy)))
    ejected = next((t for t, h in samples if t >= kill and h < n), None)
    recovered = next((t for t, h in samples if ejected and t >= ejected and h == n), None)
    f = lambda t: "" if t is None else f"{(t - kill) / 1000:.1f}"
    rows.append({"rep": rep[3:], "pod_ready_s": f(ready), "ejected_s": f(ejected), "recovered_s": f(recovered)})

with open(out_csv, "w", newline="") as fh:
    w = csv.DictWriter(fh, fieldnames=["rep", "pod_ready_s", "ejected_s", "recovered_s"])
    w.writeheader()
    w.writerows(rows)
for r in rows:
    print(r)
