#!/usr/bin/env python3
"""Plots for the GKE-only results. The other GKE CSVs (policies, batching,
failure) have the same columns as the local ones: use bench/plot.py --results
results/gke for them.

    bench/.venv/bin/python bench/gke/plot.py [--results results/gke]

coldstart.png   one bar for each run, split into the measured phases
autoscale.png   replicas, llama nodes, router queue and client TTFT over time
"""
import argparse
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402
import pandas as pd  # noqa: E402

SERIES = ["#257de0", "#f47230", "#00b894", "#f2a600", "#8e6cd8"]
TEXT2 = "#666666"
plt.rcParams.update({
    "figure.dpi": 120, "savefig.dpi": 120, "font.size": 10,
    "axes.spines.top": False, "axes.spines.right": False,
    "axes.edgecolor": TEXT2, "xtick.color": TEXT2, "ytick.color": TEXT2,
    "axes.grid": True, "grid.color": "#e6e6e6", "grid.linewidth": 0.6,
    "legend.frameon": False, "lines.linewidth": 2,
})


def plot_coldstart(res):
    d = pd.read_csv(res / "coldstart.csv")
    d["label"] = d["kind"].str.replace("_", " ") + " " + d["run"].astype(str)
    d = d.sort_values(["kind", "run"]).reset_index(drop=True)
    # Phases as differences of the cumulative times (s after the request).
    node = d["pod_scheduled_s"].fillna(0)
    started = d["container_started_s"]
    ready = d["pod_ready_s"]
    phases = [
        ("node: autoscaler + VM + kubelet", node.where(d["kind"] == "cold_node", 0)),
        ("schedule + image pull + start", started - node.where(d["kind"] == "cold_node", 0)),
        ("model load + readiness probe", ready - started),
        ("router: DNS refresh + health check + first token", d["ttfb_s"] - ready),
    ]
    fig, ax = plt.subplots(figsize=(8, 3.6))
    left = pd.Series(0.0, index=d.index)
    for (name, v), c in zip(phases, SERIES):
        v = v.clip(lower=0)
        ax.barh(d["label"], v, left=left, color=c, label=name, height=0.6)
        left += v
    for i, t in enumerate(d["ttfb_s"]):
        ax.text(t + 1, i, f"{t:.1f} s", va="center", fontsize=9, color="#191919")
    ax.set_xlabel("seconds from request to first byte")
    ax.invert_yaxis()
    ax.legend(loc="lower right", fontsize=8)
    ax.set_title("GKE scale from zero: time to first byte", loc="left", fontsize=10)
    fig.tight_layout()
    fig.savefig(res / "coldstart.png")


def plot_autoscale(res):
    d = pd.read_csv(res / "autoscale.csv")
    fig, axes = plt.subplots(3, 1, figsize=(8, 7), sharex=True)
    ax = axes[0]
    ax.step(d["t_s"], d["spec_replicas"], where="post", color=SERIES[0], label="spec.replicas")
    ax.step(d["t_s"], d["ready_replicas"], where="post", color=SERIES[1], label="ready replicas")
    ax.step(d["t_s"], d["llama_nodes"], where="post", color=SERIES[2], label="llama nodes", linestyle="--")
    ax.set_ylabel("count")
    ax.legend(loc="upper right", fontsize=8)
    ax = axes[1]
    ax.plot(d["t_s"], d["waiting"], color=SERIES[3], label="waiting for a backend")
    ax.plot(d["t_s"], d["queued"], color=SERIES[0], label="queued in the router")
    ax.plot(d["t_s"], d["inflight"], color=SERIES[1], label="in flight")
    ax.set_ylabel("requests")
    ax.legend(loc="upper right", fontsize=8)
    ax = axes[2]
    ax.plot(d["t_s"], d["ttft_p50_ms"] / 1000, color=SERIES[4], marker=".", label="TTFT p50 (5 s bins)")
    ax.set_yscale("log")
    ax.set_ylabel("TTFT (s)")
    ax.set_xlabel("seconds after the start of the load")
    ax.legend(loc="upper right", fontsize=8)
    axes[0].set_title("GKE autoscaling from 0 replicas and 0 nodes (ramp load, scaler defaults)",
                      loc="left", fontsize=10)
    fig.tight_layout()
    fig.savefig(res / "autoscale.png")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--results", default=str(Path(__file__).resolve().parents[2] / "results" / "gke"))
    res = Path(ap.parse_args().results)
    for name, fn in [("coldstart", plot_coldstart), ("autoscale", plot_autoscale)]:
        if (res / f"{name}.csv").exists():
            fn(res)
            print(f"wrote {res / name}.png")


if __name__ == "__main__":
    main()
