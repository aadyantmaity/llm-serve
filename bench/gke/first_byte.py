#!/usr/bin/env python3
"""Time of the first response byte of the first successful request in a k6 raw CSV.

    first_byte.py k6.raw.csv.gz T0_MS     -> seconds after T0 (empty if none)

k6 gives each http_req_* sample the time when the request ended. Thus the
first byte of a request is at (end time - http_req_receiving).
"""
import csv
import gzip
import sys

t0 = int(sys.argv[2])
best = None
for r in csv.DictReader(gzip.open(sys.argv[1], "rt")):
    if r["metric_name"] == "http_req_receiving" and r.get("status") == "200":
        fb = int(r["timestamp"]) - float(r["metric_value"])
        best = fb if best is None else min(best, fb)
print("" if best is None else f"{(best - t0) / 1000:.1f}")
