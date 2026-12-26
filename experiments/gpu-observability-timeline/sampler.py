"""Scrapes the engine's and the GPU exporter's metrics once a second onto one clock, one JSON line per tick.

    python3 -I sampler.py --engine URL --dcgm URL --out FILE --stop-file PATH [--interval-s 1]

Each line is {"t": wall seconds at the scrape's start, "engine": {...} or {"error": ...}, "dcgm": {...} or {"error": ...}}.
A failed scrape is written as an error, never skipped, so a gap in the evidence is visible as one rather than as a quiet second.
Standard library only, so it runs in the client Pod's bare Python.
"""

import argparse
import json
import math
import os
import re
import time
import urllib.request

LINE = re.compile(r'^([A-Za-z_:][A-Za-z0-9_:]*)(\{(.*)\})?\s+(\S+)(\s+\S+)?$')
LABEL = re.compile(r'([A-Za-z_][A-Za-z0-9_]*)="((?:[^"\\]|\\.)*)"')

ENGINE = ("vllm:num_requests_waiting", "vllm:num_requests_running", "vllm:kv_cache_usage_perc",
          "vllm:time_to_first_token_seconds_count", "vllm:time_to_first_token_seconds_sum")
DCGM = ("DCGM_FI_DEV_GPU_UTIL", "DCGM_FI_DEV_FB_USED", "DCGM_FI_DEV_FB_FREE", "DCGM_FI_DEV_POWER_USAGE")
IDENTITY = ("UUID", "gpu", "Hostname", "namespace", "pod", "container")


def parse(text):
    """Every sample as (name, labels, value); a value that is not a number is kept as NaN for the scorer to refuse."""
    out = []
    for line in text.splitlines():
        if not line or line.startswith("#"):
            continue
        m = LINE.match(line.strip())
        if not m:
            continue
        try:
            v = float(m.group(4))
        except ValueError:
            v = math.nan
        out.append((m.group(1), dict(LABEL.findall(m.group(3) or "")), v))
    return out


def engine_sample(samples):
    got = {}
    for name, labels, v in samples:
        if name in ENGINE:
            # One engine per scrape; a second series of the same name would be summed silently, so it is recorded.
            got.setdefault(name, []).append(v)
        elif name == "vllm:time_to_first_token_seconds_bucket":
            got.setdefault("ttft_buckets", {})[labels.get("le", "")] = v
    return {k: (v[0] if len(v) == 1 else {"multiple": v}) if isinstance(v, list) else v for k, v in got.items()}


def dcgm_sample(samples):
    got = {}
    for name, labels, v in samples:
        if name in DCGM:
            got.setdefault(name, []).append({"v": v, **{k: labels[k] for k in IDENTITY if k in labels}})
    return got


def fetch(url, timeout):
    with urllib.request.urlopen(url, timeout=timeout) as r:
        return r.read().decode("utf-8", "replace")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--engine", required=True)
    ap.add_argument("--dcgm", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--stop-file", required=True)
    ap.add_argument("--interval-s", type=float, default=1.0)
    a = ap.parse_args()
    nxt = time.time()
    with open(a.out, "a", buffering=1) as f:
        while not os.path.exists(a.stop_file):
            t = time.time()
            rec = {"t": t}
            for key, url, pick in (("engine", a.engine, engine_sample), ("dcgm", a.dcgm, dcgm_sample)):
                try:
                    rec[key] = pick(parse(fetch(url, a.interval_s * 0.8)))
                except Exception as e:  # noqa: BLE001 -- any failure is the evidence, written down as such
                    rec[key] = {"error": f"{type(e).__name__}: {e}"[:200]}
            f.write(json.dumps(rec) + "\n")
            nxt += a.interval_s
            time.sleep(max(nxt - time.time(), 0))
        f.write(json.dumps({"t": time.time(), "end": True}) + "\n")


if __name__ == "__main__":
    main()
