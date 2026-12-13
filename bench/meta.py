#!/usr/bin/env python3
"""Write a sidecar JSON with the machine info and the run config.

    meta.py results/policies.meta.json policies KEY=VALUE ...

Every results CSV has one of these next to it, so a number can always be traced
back to the hardware, the software versions and the exact settings.
"""
import datetime
import hashlib
import json
import platform
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def sh(*cmd):
    try:
        return subprocess.run(cmd, capture_output=True, text=True, timeout=10).stdout.strip()
    except (OSError, subprocess.SubprocessError):
        return ""


def sysctl(name):
    return sh("sysctl", "-n", name)


def model_sha256(path):
    h = hashlib.sha256()  # ~1 s for 470 MB
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    out, suite, *kv = sys.argv[1:]
    model = ROOT / "models" / "model.gguf"
    llama = ROOT / "third_party" / "llama.cpp"
    meta = {
        "suite": suite,
        "date_utc": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
        "git_commit": sh("git", "-C", str(ROOT), "rev-parse", "--short", "HEAD"),
        "machine": {
            "cpu": sysctl("machdep.cpu.brand_string") or platform.processor(),
            "cores_total": sysctl("hw.ncpu"),
            "cores_performance": sysctl("hw.perflevel0.physicalcpu"),
            "cores_efficiency": sysctl("hw.perflevel1.physicalcpu"),
            "memory_gb": round(int(sysctl("hw.memsize") or 0) / 2**30, 1),
            "power_source": sh("pmset", "-g", "batt").splitlines()[0] if sh("pmset", "-g", "batt") else "",
            "low_power_mode_now": "lowpowermode         1" in sh("pmset", "-g") or "lowpowermode 1" in sh("pmset", "-g"),
            "os": f"{platform.system()} {platform.release()} ({sh('sw_vers', '-productVersion')})",
        },
        "software": {
            "llama_cpp_tag": "b13235",
            "llama_cpp_commit": sh("git", "-C", str(llama), "rev-parse", "--short", "HEAD"),
            "model": "Qwen2.5-0.5B-Instruct Q4_K_M",
            "model_sha256": model_sha256(model) if model.exists() else "",
            "k6": sh("k6", "version").splitlines()[0] if sh("k6", "version") else "",
            "go": sh("go", "version"),
        },
        "config": dict(x.split("=", 1) for x in kv),
    }
    Path(out).parent.mkdir(parents=True, exist_ok=True)
    Path(out).write_text(json.dumps(meta, indent=1) + "\n")


if __name__ == "__main__":
    main()
