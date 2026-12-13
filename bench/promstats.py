"""Small Prometheus text-format helpers (no dependencies).

The router exports cumulative counters and histograms. To get the numbers for
one benchmark run, we scrape /metrics before and after the run and subtract.
For a histogram, the difference of each cumulative bucket count is the number
of observations of this run that fell at or below that bucket bound.

Quantiles come from those bucket deltas with linear interpolation inside the
bucket, the same method as PromQL histogram_quantile(). The error of such an
estimate is up to the width of the bucket. The router's TTFT buckets roughly
double (25 ms, 50 ms, 100 ms, 250 ms, ...), so a p99 of "0.8 s" only means
"somewhere between 0.5 s and 1 s". The mean (sum/count) is exact.
"""
import math
import re

LINE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(.*)\})?\s+(\S+)')
LABEL = re.compile(r'(\w+)="((?:[^"\\]|\\.)*)"')


def parse(text):
    """Return a list of (name, labels dict, value)."""
    out = []
    for line in text.splitlines():
        if not line or line.startswith("#"):
            continue
        m = LINE.match(line)
        if not m:
            continue
        labels = dict(LABEL.findall(m.group(3) or ""))
        out.append((m.group(1), labels, float(m.group(4))))
    return out


def total(samples, name, **match):
    """Sum of all series of `name` whose labels include `match`."""
    return sum(v for n, l, v in samples if n == name and all(l.get(k) == w for k, w in match.items()))


def by_label(samples, name, label):
    res = {}
    for n, l, v in samples:
        if n == name:
            res[l.get(label, "")] = res.get(l.get(label, ""), 0.0) + v
    return res


def buckets(samples, name, **match):
    """Cumulative bucket counts {le: count} summed over matching series."""
    res = {}
    for n, l, v in samples:
        if n == name + "_bucket" and all(l.get(k) == w for k, w in match.items()):
            le = math.inf if l["le"] == "+Inf" else float(l["le"])
            res[le] = res.get(le, 0.0) + v
    return res


def quantile(q, cum):
    """histogram_quantile(q) from cumulative counts {upper_bound: count}."""
    bounds = sorted(cum)
    if not bounds or cum[bounds[-1]] <= 0:
        return float("nan")
    rank = q * cum[bounds[-1]]
    lower, below = 0.0, 0.0
    for b in bounds:
        if cum[b] >= rank:
            if math.isinf(b):  # in the +Inf bucket: the best answer is the last finite bound
                return lower
            return lower + (b - lower) * (rank - below) / max(cum[b] - below, 1e-12)
        lower, below = b, cum[b]
    return lower


def hist_delta(before, after, name, **match):
    """count, mean and quantiles (seconds) of one histogram between two scrapes."""
    b, a = buckets(before, name, **match), buckets(after, name, **match)
    delta = {le: a[le] - b.get(le, 0.0) for le in a}
    count = total(after, name + "_count", **match) - total(before, name + "_count", **match)
    s = total(after, name + "_sum", **match) - total(before, name + "_sum", **match)
    return {
        "count": count,
        "mean": s / count if count else float("nan"),
        "p50": quantile(0.50, delta),
        "p90": quantile(0.90, delta),
        "p99": quantile(0.99, delta),
    }
