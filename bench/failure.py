#!/usr/bin/env python3
"""Helpers for bench/run_failure.sh.

    failure.py now                                  print the time in ms (portable `date +%s%3N`)
    failure.py sample ROUTER_URL OUT.tsv            every second, append: ms healthy_backends retries rejected
    failure.py analyze --rep N --raw k6.csv.gz --samples s.tsv --events e.tsv \
                       --timeline results/failure.csv --summary results/failure_summary.csv

The k6 raw CSV has one `req_outcome` sample per request (tag outcome=ok|429|5xx|
aborted|conn|other) and one `ttft_ms` sample per successful request. The time
of a sample is when the request *ended*, so an aborted stream appears at the
moment the client saw the error.
"""
import csv
import gzip
import json
import math
import sys
import time
import urllib.request
from pathlib import Path

import promstats

FAIL = ("5xx", "aborted", "conn", "other")


def now_ms():
    return int(time.time() * 1000)


def sample(url, out):
    with open(out, "a") as f:
        while True:
            t = now_ms()
            healthy, retries, rejected = "", "", ""
            try:
                load = json.load(urllib.request.urlopen(url + "/internal/load", timeout=1))
                healthy = load["healthy_backends"]
                m = promstats.parse(urllib.request.urlopen(url + "/metrics", timeout=1).read().decode())
                retries = promstats.total(m, "router_retries_total")
                rejected = promstats.total(m, "router_rejected_total")
            except Exception:  # router busy or down: leave the fields empty
                pass
            f.write(f"{t}\t{healthy}\t{retries}\t{rejected}\n")
            f.flush()
            time.sleep(max(0.0, 1.0 - (now_ms() - t) / 1000))


def pct(xs, q):
    if not xs:
        return float("nan")
    xs = sorted(xs)
    return xs[min(len(xs) - 1, int(math.ceil(q * len(xs))) - 1)]


def fmt(x):
    if isinstance(x, float):
        return "" if math.isnan(x) else f"{x:.3f}".rstrip("0").rstrip(".")
    return x


def append(path, row):
    path = Path(path)
    new = not path.exists() or path.stat().st_size == 0
    with path.open("a", newline="") as f:
        w = csv.writer(f)
        if new:
            w.writerow(row.keys())
        w.writerow(fmt(v) for v in row.values())


def analyze(args):
    opts = dict(zip(args[::2], args[1::2]))
    events = dict(line.split("\t") for line in Path(opts["--events"]).read_text().split("\n") if line)
    t0 = int(events["start"])
    kill_s = (int(events["kill"]) - t0) / 1000
    restart_s = (int(events["restart"]) - t0) / 1000
    n_servers = int(events["n_servers"])

    outcomes, ttfts = [], []  # (t_s, outcome) and (t_s, ms)
    with gzip.open(opts["--raw"], "rt") as f:
        for r in csv.DictReader(f):
            t = (int(r["timestamp"]) - t0) / 1000
            if r["metric_name"] == "req_outcome":
                outcomes.append((t, r["extra_tags"].split("outcome=", 1)[1].split("&")[0]))
            elif r["metric_name"] == "ttft_ms":
                ttfts.append((t, float(r["metric_value"])))

    samples = []
    for line in Path(opts["--samples"]).read_text().splitlines():
        ms, healthy, retries, rejected = line.split("\t")
        samples.append(((int(ms) - t0) / 1000, int(healthy) if healthy else None,
                        float(retries) if retries else None))

    rep = opts["--rep"]
    end = max([t for t, _ in outcomes] + [0])
    for sec in range(0, int(end) + 1):
        row = {"rep": rep, "t_s": sec, "kill_s": kill_s, "restart_s": restart_s}
        in_bin = [o for t, o in outcomes if sec <= t < sec + 1]
        for k in ("ok", "429") + FAIL:
            row["n_" + k] = sum(1 for o in in_bin if o == k)
        lat = [v for t, v in ttfts if sec <= t < sec + 1]
        row["ttft_p50_ms"] = pct(lat, 0.5)
        s = [x for x in samples if sec <= x[0] < sec + 1]
        row["healthy_backends"] = s[-1][1] if s and s[-1][1] is not None else ""
        row["router_retries_total"] = s[-1][2] if s and s[-1][2] is not None else ""
        append(opts["--timeline"], row)

    fails = [t for t, o in outcomes if o in FAIL]
    after_kill = [t for t in fails if t >= kill_s]

    def first(cond, since):
        for t, h, _ in samples:
            if t >= since and h is not None and cond(h):
                return t - since
        return float("nan")

    def window_ttft(a, b, q):
        return pct([v for t, v in ttfts if a <= t < b], q)

    rejoin = first(lambda h: h == n_servers, restart_s)
    retries = [r for _, _, r in samples if r is not None]
    summary = {
        "rep": rep,
        "kill_s": kill_s,
        "restart_s": restart_s,
        "requests": len(outcomes),
        "ok": sum(1 for _, o in outcomes if o == "ok"),
        "rejected_429": sum(1 for _, o in outcomes if o == "429"),
        "failed": len(fails),
        "failed_aborted_streams": sum(1 for t, o in outcomes if o == "aborted"),
        "failed_pct": 100 * len(fails) / max(1, len(outcomes)),
        "last_failure_after_kill_s": (max(after_kill) - kill_s) if after_kill else float("nan"),
        "ejected_after_kill_s": first(lambda h: h < n_servers, kill_s),
        "rejoined_after_restart_s": rejoin,
        "router_retries": (retries[-1] - retries[0]) if retries else float("nan"),
        "ttft_p50_before_ms": window_ttft(0, kill_s, 0.5),
        "ttft_p99_before_ms": window_ttft(0, kill_s, 0.99),
        "ttft_p50_degraded_ms": window_ttft(kill_s, restart_s, 0.5),
        "ttft_p99_degraded_ms": window_ttft(kill_s, restart_s, 0.99),
        "ttft_p50_after_ms": window_ttft(restart_s + (0 if math.isnan(rejoin) else rejoin), end + 1, 0.5),
        "ttft_p99_after_ms": window_ttft(restart_s + (0 if math.isnan(rejoin) else rejoin), end + 1, 0.99),
    }
    append(opts["--summary"], summary)
    print(" ".join(f"{k}={fmt(v)}" for k, v in summary.items()), file=sys.stderr)


def main():
    cmd, *args = sys.argv[1:]
    if cmd == "now":
        print(now_ms())
    elif cmd == "sample":
        sample(*args)
    elif cmd == "analyze":
        analyze(args)
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    main()
