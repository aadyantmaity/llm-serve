#!/usr/bin/env python3
"""Split the log of the in-cluster k6 Job into the summary and the raw CSV.

    split_log.py job.log summary.json raw.csv.gz

The pod log contains, in any order:
  - k6 log lines (time="..." level=...),
  - with K6_OUT=csv=/dev/stdout: the raw CSV (header "metric_name,timestamp,...",
    then one line for each sample; each line starts with a metric name),
  - the JSON summary of bench/k6/llm.js (SUMMARY_OUT=stdout). It is
    indented by 1, so it starts with a line "{", ends with a line "}", and
    each line between them starts with a space.
Prints one short result line, like the local runner.
"""
import gzip
import json
import re
import sys

log, out_json, out_csv = sys.argv[1:4]
lines = open(log, errors="replace").read().splitlines()

js, csv_lines, in_js = [], [], False
for ln in lines:
    if ln == "{":
        in_js, js = True, ["{"]
        continue
    if in_js:
        js.append(ln)
        if ln == "}":
            in_js = False
        continue
    if ln.startswith("metric_name,") or re.match(r"^[a-z_][a-z0-9_]*,\d", ln):
        csv_lines.append(ln)

if not js:
    sys.exit(f"no JSON summary in {log}")
summary = json.loads("\n".join(js))
json.dump(summary, open(out_json, "w"), indent=1)

if csv_lines:
    with gzip.open(out_csv, "wt") as f:
        f.write("\n".join(csv_lines) + "\n")

m = summary["metrics"]
c = lambda n: int(m.get(n, {}).get("count", 0))
ttft = m.get("ttft_ms", {}).get("med")
print(f"ok={c('req_ok')} 429={c('req_429')} 5xx={c('req_5xx')} aborted={c('req_aborted')} "
      f"conn={c('req_conn_error')} dropped={c('dropped_iterations')} "
      f"ttft_p50={'-' if ttft is None else f'{ttft:.0f}'}ms csv_rows={max(0, len(csv_lines) - 1)}",
      file=sys.stderr)
