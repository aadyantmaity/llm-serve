#!/usr/bin/env python3
"""Turn one k6 run into one CSV row.

    summarize.py --csv results/policies.csv --summary out/x/summary.json \
        [--prom-before out/x/before.prom --prom-after out/x/after.prom] \
        --set policy=prefix-hash --set rate=0.2 --set rep=1 ...

The --set columns come first, in the given order, then the measured columns.
If the CSV does not exist, the script writes the header line first.

Measured columns (latencies in ms; k6 percentiles are exact, from all samples):
  duration_s          wall time of the k6 run, including the drain of in-flight work
  n_ok .. n_other     request outcomes (see bench/k6/llm.js)
  iterations          completed k6 iterations (requests for "short", sessions for "sessions")
  dropped_iters       iterations k6 could not start (no free VU): a sign of overload
  served_req_per_s    n_ok / duration_s
  out_tok_per_s       completion tokens / duration_s
  ttft_*              client-side time to first token (streaming only)
  e2e_*               client-side time to the last byte
  prefill_*           llama-server timings.prompt_ms: server time for the uncached prompt part
  cache_hit_ratio     prompt tokens served from the KV cache / all prompt tokens
  router_ttft_*       router histogram (bucket estimate; mean is exact). Cross-check only.
  router_retries      router_retries_total delta; router_rejected likewise
  llama_mean_batch    (batching suite) average busy slots per llama_decode() call
"""
import argparse
import csv
import json
import math
from pathlib import Path

import promstats


def val(metrics, name, stat="med"):
    m = metrics.get(name)
    if not m or stat not in m:
        return float("nan")
    return m[stat]


def count(metrics, name):
    return int(metrics.get(name, {}).get("count", 0))


def fmt(x):
    if isinstance(x, float):
        return "" if math.isnan(x) else f"{x:.3f}".rstrip("0").rstrip(".")
    return x


def row_from(summary, before=None, after=None):
    m = summary["metrics"]
    dur = summary["test_run_duration_ms"] / 1000
    prompt, cached = count(m, "tokens_prompt"), count(m, "tokens_cached")
    r = {
        "duration_s": dur,
        "n_ok": count(m, "req_ok"),
        "n_429": count(m, "req_429"),
        "n_5xx": count(m, "req_5xx"),
        "n_aborted": count(m, "req_aborted"),
        "n_conn": count(m, "req_conn_error"),
        "n_other": count(m, "req_other"),
        "iterations": count(m, "iterations"),
        "dropped_iters": count(m, "dropped_iterations"),
        "served_req_per_s": count(m, "req_ok") / dur,
        "out_tok_per_s": count(m, "tokens_out") / dur,
    }
    for stat, col in (("med", "p50"), ("p(90)", "p90"), ("p(99)", "p99"), ("avg", "mean")):
        r[f"ttft_{col}_ms"] = val(m, "ttft_ms", stat)
    r["ttft_first_p50_ms"] = val(m, "ttft_first_turn_ms")
    r["ttft_followup_p50_ms"] = val(m, "ttft_followup_ms")
    r["ttft_followup_p99_ms"] = val(m, "ttft_followup_ms", "p(99)")
    for stat, col in (("med", "p50"), ("p(90)", "p90"), ("p(99)", "p99"), ("avg", "mean")):
        r[f"e2e_{col}_ms"] = val(m, "e2e_ms", stat)
    r["prefill_p50_ms"] = val(m, "server_prefill_ms")
    r["prefill_followup_p50_ms"] = val(m, "server_prefill_followup_ms")
    r["prompt_tokens"] = prompt
    r["cached_tokens"] = cached
    r["cache_hit_ratio"] = cached / prompt if prompt else float("nan")
    if before is not None and after is not None:
        h = promstats.hist_delta(before, after, "router_time_to_first_byte_seconds", stream="true")
        r["router_ttft_mean_ms"] = h["mean"] * 1000
        r["router_ttft_p50_ms"] = h["p50"] * 1000
        r["router_ttft_p99_ms"] = h["p99"] * 1000
        r["router_retries"] = promstats.total(after, "router_retries_total") - promstats.total(before, "router_retries_total")
        r["router_rejected"] = promstats.total(after, "router_rejected_total") - promstats.total(before, "router_rejected_total")
    else:  # no router in the path (e.g. k6 -> llama-server directly): keep the columns, empty
        for k in ("router_ttft_mean_ms", "router_ttft_p50_ms", "router_ttft_p99_ms", "router_retries", "router_rejected"):
            r[k] = float("nan")
    return r


def llama_delta(before_path, after_path):
    """Mean batch size = average busy slots per llama_decode() call during the run.

    llama-server exports n_decode_total (a counter) and n_busy_slots_per_decode
    (a running average since start). busy_total = average * n_decode, so the
    run's own average is (busy_after - busy_before) / (decodes_after - decodes_before).
    """
    try:
        b = promstats.parse(Path(before_path).read_text())
        a = promstats.parse(Path(after_path).read_text())
    except OSError:
        b = a = []
    nd_b, nd_a = promstats.total(b, "llamacpp:n_decode_total"), promstats.total(a, "llamacpp:n_decode_total")
    busy_b = promstats.total(b, "llamacpp:n_busy_slots_per_decode") * nd_b
    busy_a = promstats.total(a, "llamacpp:n_busy_slots_per_decode") * nd_a
    return {"llama_decode_calls": nd_a - nd_b,
            "llama_mean_batch": (busy_a - busy_b) / (nd_a - nd_b) if nd_a > nd_b else float("nan")}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--csv", required=True)
    ap.add_argument("--summary", required=True)
    ap.add_argument("--prom-before")
    ap.add_argument("--prom-after")
    ap.add_argument("--llama-before", help="llama-server /metrics before the run (batching suite)")
    ap.add_argument("--llama-after")
    ap.add_argument("--set", action="append", default=[], help="KEY=VALUE column")
    a = ap.parse_args()

    summary = json.loads(Path(a.summary).read_text())
    before = after = None
    if a.prom_before and a.prom_after:
        before = promstats.parse(Path(a.prom_before).read_text())
        after = promstats.parse(Path(a.prom_after).read_text())
    row = dict(kv.split("=", 1) for kv in a.set)
    row.update(row_from(summary, before, after))
    if a.llama_before:
        row.update(llama_delta(a.llama_before, a.llama_after))

    path = Path(a.csv)
    new = not path.exists() or path.stat().st_size == 0
    if not new:
        with path.open() as f:
            header = next(csv.reader(f))
        if header != list(row.keys()):
            raise SystemExit(f"{path}: columns differ from the existing header; use a new file")
    with path.open("a", newline="") as f:
        w = csv.writer(f)
        if new:
            w.writerow(row.keys())
        w.writerow(fmt(v) for v in row.values())


if __name__ == "__main__":
    main()
