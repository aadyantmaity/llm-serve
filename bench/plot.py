#!/usr/bin/env python3
"""Plot the benchmark CSVs in results/ to PNG files in results/.

    bench/.venv/bin/python bench/plot.py [--results DIR]

Each point is the mean over the repetitions. The error bars span the minimum
and the maximum of the repetitions (with 3 repetitions a standard deviation
says little, and min..max shows every run). A plot is skipped when its CSV
does not exist.
"""
import argparse
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402
import pandas as pd  # noqa: E402

# Categorical colors in a fixed order (validated colorblind-safe reference palette).
SERIES = ["#257de0", "#f47230", "#00b894", "#f2a600"]
TEXT2 = "#666666"
POLICY_ORDER = ["round-robin", "least-outstanding", "prefix-hash"]

plt.rcParams.update({
    "figure.dpi": 120, "savefig.dpi": 120, "font.size": 10,
    "axes.spines.top": False, "axes.spines.right": False,
    "axes.edgecolor": TEXT2, "axes.labelcolor": "#191919",
    "xtick.color": TEXT2, "ytick.color": TEXT2,
    "axes.grid": True, "grid.color": "#e6e6e6", "grid.linewidth": 0.6,
    "legend.frameon": False, "lines.linewidth": 2, "lines.markersize": 6,
})


def agg(df, keys, col):
    g = df.groupby(keys)[col]
    out = g.agg(["mean", "min", "max", "count"]).reset_index()
    out["lo"] = out["mean"] - out["min"]
    out["hi"] = out["max"] - out["mean"]
    return out


def errline(ax, x, a, color, label, marker="o"):
    ax.errorbar(x.to_numpy(), a["mean"].to_numpy(), yerr=[a["lo"].to_numpy(), a["hi"].to_numpy()], color=color, label=label, marker=marker,
                capsize=3, elinewidth=1)


def note(fig, text):
    fig.text(0.01, 0.005, text, fontsize=8, color=TEXT2, ha="left", va="bottom")


def plot_policies(res):
    df = pd.read_csv(res / "policies.csv")
    reps = df["rep"].nunique()
    fig, axes = plt.subplots(1, 3, figsize=(13, 4))
    panels = [("ttft_followup_p50_ms", "Follow-up turns: TTFT p50 (ms)"),
              ("ttft_p99_ms", "All turns: TTFT p99 (ms)"),
              ("cache_hit_ratio", "Prompt tokens served from KV cache")]
    policies = [p for p in POLICY_ORDER if p in set(df["policy"])]
    for ax, (col, title) in zip(axes, panels):
        for i, pol in enumerate(policies):
            a = agg(df[df["policy"] == pol], ["offered_req_per_s"], col)
            dodge = (i - 1) * 0.008  # small x offset so the error bars do not hide each other
            errline(ax, a["offered_req_per_s"] + dodge, a, SERIES[i], pol)
        ax.set_title(title, loc="left", fontsize=10)
        ax.set_xlabel("Offered load (requests/s, 4 per session)")
        if col == "cache_hit_ratio":
            ax.set_ylim(0, 1)
            ax.yaxis.set_major_formatter(matplotlib.ticker.PercentFormatter(1.0))
        else:
            ax.set_ylim(bottom=0)
    axes[0].legend(loc="upper left")
    note(fig, f"Mean of {reps} runs; bars = min..max. Multi-turn sessions, streaming, via router. See results/README.md.")
    fig.tight_layout(rect=(0, 0.03, 1, 1))
    fig.savefig(res / "policies.png")
    plt.close(fig)


def plot_batching(res):
    df = pd.read_csv(res / "batching.csv")
    reps = df["rep"].nunique()
    fig, axes = plt.subplots(1, 2, figsize=(11, 4.2))
    panels = [("e2e_p99_ms", "Request latency p99 (s)"), ("ttft_p99_ms", "TTFT p99 (s)")]
    for ax, (col, title) in zip(axes, panels):
        for i, p in enumerate(sorted(df["parallel"].unique())):
            sub = df[df["parallel"] == p]
            x = agg(sub, ["offered_req_per_s"], "out_tok_per_s")
            y = agg(sub, ["offered_req_per_s"], col)
            ax.errorbar(x["mean"].to_numpy(), y["mean"].to_numpy() / 1000,
                        xerr=[x["lo"].to_numpy(), x["hi"].to_numpy()],
                        yerr=[y["lo"].to_numpy() / 1000, y["hi"].to_numpy() / 1000], color=SERIES[i % len(SERIES)],
                        marker="o", capsize=3, elinewidth=1, label=f"--parallel {p}")
        ax.set_yscale("log")
        ax.yaxis.set_major_formatter(matplotlib.ticker.FuncFormatter(lambda v, _: f"{v:g}"))
        ax.set_title(title, loc="left", fontsize=10)
        ax.set_xlabel("Served output tokens/s")
    axes[0].legend(loc="upper left")
    note(fig, f"One llama-server, CPU only. Points = offered rates; mean of {reps} runs, bars = min..max. Log y axis.")
    fig.tight_layout(rect=(0, 0.03, 1, 1))
    fig.savefig(res / "batching.png")
    plt.close(fig)


def plot_failure(res):
    df = pd.read_csv(res / "failure.csv")
    kill, restart = df["kill_s"].mean(), df["restart_s"].mean()
    df["failed"] = df[["n_5xx", "n_aborted", "n_conn", "n_other"]].sum(axis=1)
    reps = sorted(df["rep"].unique())
    fig, axes = plt.subplots(3, 1, figsize=(10, 6.5), sharex=True,
                             gridspec_kw={"height_ratios": [2, 1.2, 1]})
    for i, r in enumerate(reps):
        sub = df[df["rep"] == r]
        # 5-second windows: at ~1 req/s, per-second counts are mostly 0, 1 or 2 and hide the trend.
        win = sub.assign(w=sub["t_s"] // 5 * 5).groupby("w")["n_ok"].sum() / 5
        axes[0].step(win.index, win.values, where="post", color=SERIES[i % 4], linewidth=1.5, label=f"run {r}")
        axes[2].step(sub["t_s"], pd.to_numeric(sub["healthy_backends"], errors="coerce"), where="post",
                     color=SERIES[i % 4], linewidth=1.2)
    failed = df.groupby("t_s")["failed"].sum()
    axes[1].bar(failed.index, failed.values, width=0.9, align="edge", color="#ec4647")  # bin [t, t+1)
    axes[0].set_ylabel("OK responses/s\n(5 s windows)")
    axes[1].set_ylabel(f"Failed requests\n(sum of {len(reps)} runs)")
    axes[2].set_ylabel("Healthy\nbackends")
    axes[2].set_xlabel("Time since load start (s)")
    axes[2].yaxis.set_major_locator(matplotlib.ticker.MaxNLocator(integer=True))
    for ax in axes:
        ax.axvspan(kill, restart, color="#999999", alpha=0.12, linewidth=0)
    axes[0].set_ylim(0, axes[0].get_ylim()[1] * 1.15)
    axes[0].text(kill, axes[0].get_ylim()[1], " server killed", color=TEXT2, va="top", fontsize=8)
    axes[0].text(restart, axes[0].get_ylim()[1], " restarted", color=TEXT2, va="top", fontsize=8)
    axes[0].legend(loc="lower right", ncol=len(reps))
    note(fig, "Grey band: one of the llama-servers is down (SIGKILL until restart). Steady arrival rate through the router.")
    fig.tight_layout(rect=(0, 0.03, 1, 1))
    fig.savefig(res / "failure.png")
    plt.close(fig)


def plot_overhead(res):
    df = pd.read_csv(res / "router_overhead.csv")
    reps = df["rep"].nunique()
    rates = sorted(df["rate"].unique())
    fig, axes = plt.subplots(1, 2, figsize=(10, 3.8))
    width = 0.38
    for ax, (col, title) in zip(axes, [("ttft_p50_ms", "TTFT p50 (ms)"), ("ttft_p99_ms", "TTFT p99 (ms)")]):
        for i, target in enumerate(["direct", "router"]):
            a = agg(df[df["target"] == target], ["rate"], col).set_index("rate").loc[rates]
            xs = [k + (i - 0.5) * width for k in range(len(rates))]
            ax.bar(xs, a["mean"].to_numpy(), width=width - 0.03, color=SERIES[i],
                   label="k6 → fakebackend" if i == 0 else "k6 → router → fakebackend",
                   yerr=[a["lo"].to_numpy(), a["hi"].to_numpy()], capsize=3, error_kw={"elinewidth": 1})
        ax.set_xticks(range(len(rates)), [f"{r:g} req/s" for r in rates])
        ax.set_title(title, loc="left", fontsize=10)
        ax.grid(axis="x", visible=False)
    axes[0].legend(loc="lower left")
    note(fig, f"Fake backend: fixed 10 ms TTFT. Mean of {reps} runs, bars = min..max. Same machine for k6, router and backend.")
    fig.tight_layout(rect=(0, 0.04, 1, 1))
    fig.savefig(res / "router_overhead.png")
    plt.close(fig)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--results", default=str(Path(__file__).resolve().parent.parent / "results"))
    res = Path(ap.parse_args().results)
    for name, fn in [("policies", plot_policies), ("batching", plot_batching),
                     ("failure", plot_failure), ("router_overhead", plot_overhead)]:
        if (res / f"{name}.csv").exists():
            fn(res)
            print(f"wrote {res / (name + '.png')}")
        else:
            print(f"skip {name}: no {name}.csv")


if __name__ == "__main__":
    main()
