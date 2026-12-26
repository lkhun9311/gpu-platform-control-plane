"""The GPU observability cell: device, engine and reservation signals of one A10G on one clock, idle, steady and burst.

    timeline.py score CONTRACT CELL_DIR     writes CELL_DIR/timeline.json; exit 0 VALID, 1 INVALID, 2 refused

CELL_DIR holds samples.jsonl (sampler.py), engine-pod.json (the engine Pod as the API server returned it after the run) and
one directory per order, each with phases.json and a capacityrun stage directory per loaded phase.
The verdict is about the evidence, not about the GPU: VALID means every signal was present, in range, on one device and one
Pod, with no gap over the contract's bound, through every phase of both orders.
What the signals then show between phases is reported as observations and never decides the verdict.
Only the standard library is used.
"""

import importlib.util
import json
import math
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "a10g_analysis", os.path.join(HERE, "..", "a10g-capacity", "kit", "analysis.py"))
A = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(A)
Refused = A.Refused

ENGINE_SERIES = ("vllm:num_requests_waiting", "vllm:num_requests_running", "vllm:kv_cache_usage_perc",
                 "vllm:time_to_first_token_seconds_count", "vllm:time_to_first_token_seconds_sum")
DCGM_SERIES = ("DCGM_FI_DEV_GPU_UTIL", "DCGM_FI_DEV_FB_USED", "DCGM_FI_DEV_FB_FREE", "DCGM_FI_DEV_POWER_USAGE")
# The bounds a reading must lie in; one outside is a broken scrape, never a reading.
RANGE = {"vllm:kv_cache_usage_perc": (0.0, 1.0), "DCGM_FI_DEV_GPU_UTIL": (0.0, 100.0),
         "DCGM_FI_DEV_POWER_USAGE": (0.0, 1000.0), "DCGM_FI_DEV_FB_USED": (0.0, 1e7), "DCGM_FI_DEV_FB_FREE": (0.0, 1e7)}
PER_TENANT = ("not reported: one engine serves every tenant, and a device counter cannot say whose request a kernel ran for, "
              "so a split of these figures by tenant would be an allocation rule, not a measurement")


def load(path):
    with open(path) as f:
        return json.load(f)


def read_samples(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def finite(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)


def pick(xs, q):
    xs = sorted(xs)
    return xs[max(math.ceil(q * len(xs)) - 1, 0)] if xs else None


def engine_identity(pod):
    md, st = pod.get("metadata", {}), pod.get("status", {})
    started = None
    restarts = 0
    for cs in st.get("containerStatuses", []):
        restarts += cs.get("restartCount", 0)
        run = cs.get("state", {}).get("running", {})
        if run.get("startedAt"):
            started = run["startedAt"]
    gpus = 0
    for c in pod.get("spec", {}).get("containers", []):
        gpus += int(c.get("resources", {}).get("requests", {}).get("nvidia.com/gpu", 0) or 0)
    return {"namespace": md.get("namespace"), "pod": md.get("name"), "uid": md.get("uid"), "node": pod.get("spec", {}).get("nodeName"),
            "running_since": started, "restarts": restarts, "gpus": gpus}


def iso_s(ts):
    import datetime
    return datetime.datetime.strptime(ts, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=datetime.timezone.utc).timestamp()


def validity(c, samples, phases, ident):
    """Every reason the evidence cannot stand, by registered check V1 to V5."""
    tl = c["timeline"]
    bad = []
    if ident["restarts"]:
        bad.append(f"V4 the engine container restarted {ident['restarts']} time(s), so its counters do not span the cell")
    # A replacement Pod has no restart of its own, so the container must also be older than the first phase.
    if not ident["running_since"] or iso_s(ident["running_since"]) > phases[0]["start"]:
        bad.append(f"V4 the engine container has run since {ident['running_since']}, not since before the first phase")
    if ident["gpus"] != 1:
        bad.append(f"V3 the engine Pod requests {ident['gpus']} GPUs, and this cell observes one")
    uuids, prev_count = set(), None
    for ph in phases:
        ticks = [s for s in samples if ph["start"] <= s["t"] < ph["end"] and not s.get("end")]
        want = (ph["end"] - ph["start"]) / tl["scrape_interval_s"]
        for key, series in (("engine", ENGINE_SERIES), ("dcgm", DCGM_SERIES)):
            ok = [s for s in ticks if "error" not in s.get(key, {"error": 1}) and all(k in s[key] for k in series)]
            if len(ok) < tl["min_tick_fraction"] * want:
                bad.append(f"V1 {ph['order']}/{ph['name']}: {len(ok)} complete {key} ticks of {want:.0f} expected")
            ts = [ph["start"]] + [s["t"] for s in ok] + [ph["end"]]
            gap = max(b - a for a, b in zip(ts, ts[1:]))
            if gap > tl["max_gap_s"]:
                bad.append(f"V1 {ph['order']}/{ph['name']}: a {gap:.1f} s gap in the {key} series")
        for s in ticks:
            e, d = s.get("engine", {}), s.get("dcgm", {})
            for k in ENGINE_SERIES:
                v = e.get(k)
                if k in e and not finite(v):
                    bad.append(f"V2 {k} is {v!r} at t={s['t']:.0f}")
                lo_hi = RANGE.get(k)
                if lo_hi and finite(v) and not lo_hi[0] <= v <= lo_hi[1]:
                    bad.append(f"V2 {k}={v} at t={s['t']:.0f} is outside {lo_hi}")
            cnt = e.get("vllm:time_to_first_token_seconds_count")
            if finite(cnt):
                if prev_count is not None and cnt < prev_count:
                    bad.append(f"V4 the TTFT histogram count fell from {prev_count} to {cnt} at t={s['t']:.0f}: the engine restarted")
                prev_count = cnt
            for k in DCGM_SERIES:
                rows = d.get(k) if isinstance(d.get(k), list) else []
                for r in rows:
                    uuids.add(r.get("UUID"))
                    lo, hi = RANGE[k]
                    if not finite(r.get("v")) or not lo <= r["v"] <= hi:
                        bad.append(f"V2 {k}={r.get('v')!r} at t={s['t']:.0f}")
                    # The exporter names the Pod a device is allocated to, which is how this device is the engine's.
                    if (r.get("namespace"), r.get("pod")) != (ident["namespace"], ident["pod"]):
                        bad.append(f"V3 {k} at t={s['t']:.0f} is attributed to {r.get('namespace')}/{r.get('pod')}, "
                                   f"not the engine {ident['namespace']}/{ident['pod']}")
                if len(rows) > 1:
                    bad.append(f"V3 {k} has {len(rows)} series at t={s['t']:.0f}; this cell observes one device")
    uuids.discard(None)
    if len(uuids) != 1:
        bad.append(f"V3 {len(uuids)} device UUIDs across the cell: {sorted(uuids)}")
    # Keep the list readable: a broken series repeats its reason every second.
    seen, out = set(), []
    for b in bad:
        key = b.split(" at t=")[0]
        if key not in seen:
            seen.add(key)
            out.append(b)
    return out


def at_or_before(samples, t, *keys):
    """The last sample up to t that has every key, since a scrape can bring one series and lose another."""
    best = None
    for s in samples:
        if s["t"] <= t and all(finite(s.get("engine", {}).get(k)) for k in keys):
            best = s
    return best


def phase_summary(c, samples, ph, ident, stage):
    ticks = [s for s in samples if ph["start"] <= s["t"] < ph["end"] and not s.get("end")]

    def series(key, k):
        if key == "engine":
            return [s["engine"][k] for s in ticks if finite(s.get("engine", {}).get(k))]
        return [r["v"] for s in ticks for r in (s.get("dcgm", {}).get(k) or []) if isinstance(r, dict) and finite(r.get("v"))]

    out = {"order": ph["order"], "phase": ph["name"], "rate_rps": ph.get("rate_rps", 0), "seconds": ph["end"] - ph["start"]}
    for label, key, k in (("gpu_util_pct", "dcgm", "DCGM_FI_DEV_GPU_UTIL"), ("power_w", "dcgm", "DCGM_FI_DEV_POWER_USAGE"),
                          ("fb_used_mib", "dcgm", "DCGM_FI_DEV_FB_USED"), ("kv_usage", "engine", "vllm:kv_cache_usage_perc"),
                          ("waiting", "engine", "vllm:num_requests_waiting"), ("running", "engine", "vllm:num_requests_running")):
        xs = series(key, k)
        out[label] = {"p50": pick(xs, 0.5), "p95": pick(xs, 0.95), "max": max(xs) if xs else None, "n": len(xs)}
    ttft = ("vllm:time_to_first_token_seconds_count", "vllm:time_to_first_token_seconds_sum")
    a, b = at_or_before(samples, ph["start"], *ttft), at_or_before(samples, ph["end"], *ttft)
    if a and b:
        dc = b["engine"]["vllm:time_to_first_token_seconds_count"] - a["engine"]["vllm:time_to_first_token_seconds_count"]
        ds = b["engine"]["vllm:time_to_first_token_seconds_sum"] - a["engine"]["vllm:time_to_first_token_seconds_sum"]
        out["engine_ttft"] = {"requests": dc, "mean_ms": ds / dc * 1000 if dc > 0 else None,
                              "source": "histogram sum and count, differenced across the phase"}
    # Reserved: the device is the engine's from its container's start, busy or not.
    since = iso_s(ident["running_since"]) if ident.get("running_since") else None
    held = max(0.0, ph["end"] - max(ph["start"], since)) if since is not None else None
    util = series("dcgm", "DCGM_FI_DEV_GPU_UTIL")
    out["reserved_gpu_s"] = held * ident["gpus"] if held is not None else None
    out["util_weighted_gpu_s"] = (sum(util) / len(util) / 100.0) * (ph["end"] - ph["start"]) if util else None
    if stage:
        meta, rows = A.read_stage(stage)
        led = A.ledger(rows, c, A.output_tokens(c))
        done = A.completed_rows(rows, c, A.output_tokens(c))
        out["client"] = {"ledger": led, "ttft": A.quantiles([A.ttft_ms(r) for r in done], c["metrics"]["min_samples_p99"])}
    return out


def observations(summaries):
    """Directional readings; each is reported as seen or not seen, and none of them is a gate."""
    out = []
    for order in sorted({s["order"] for s in summaries}):
        by = {s["phase"]: s for s in summaries if s["order"] == order}
        for label in ("gpu_util_pct", "kv_usage", "power_w"):
            vals = [by.get(p, {}).get(label, {}).get("p50") for p in ("idle", "steady", "burst")]
            if None in vals:
                continue
            out.append({"order": order, "signal": label, "p50_idle_steady_burst": vals,
                        "rises_with_load": vals[0] <= vals[1] <= vals[2]})
    return out


def under_load(ph, stage, phase_s):
    """The part of a loaded phase in which the stage was sending.

    The runner stamps a phase's end after the last answer and the copy of the stage's files, when the engine holds no request.
    Counted in, that idle tail lowers the utilisation of exactly the phases that drained longest.
    """
    import datetime
    start = datetime.datetime.fromisoformat(load(os.path.join(stage, "meta.json"))["startedUtc"].replace("Z", "+00:00")).timestamp()
    if not ph["start"] - 1 <= start <= ph["end"]:
        raise Refused(f"{stage}: the stage started at {start:.0f}, outside its phase")
    return dict(ph, start=start, end=min(start + phase_s, ph["end"]))


def score(c, cell):
    ident = engine_identity(load(os.path.join(cell, "engine-pod.json")))
    samples = read_samples(os.path.join(cell, "samples.jsonl"))
    phases, stages = [], {}
    for k, order in enumerate(c["timeline"]["orders"]):
        od = os.path.join(cell, f"order{k + 1}")
        got = load(os.path.join(od, "phases.json"))
        if [p["name"] for p in got] != order:
            raise Refused(f"{od}: phases ran {[p['name'] for p in got]}, the contract orders {order}")
        for p in got:
            p["order"] = f"order{k + 1}"
            if p["end"] - p["start"] < c["timeline"]["phase_s"] - 1:
                raise Refused(f"{od}: {p['name']} lasted {p['end'] - p['start']:.0f} s, short of {c['timeline']['phase_s']}")
            sd = os.path.join(od, p["name"])
            stages[(p["order"], p["name"])] = sd if os.path.isdir(sd) else None
            if p.get("rate_rps", 0) > 0 and stages[(p["order"], p["name"])] is None:
                raise Refused(f"{od}: {p['name']} sent load and left no stage directory")
            if p.get("rate_rps", 0) > 0:
                p = under_load(p, sd, c["timeline"]["phase_s"])
                if p["end"] - p["start"] < c["timeline"]["phase_s"] - 1:
                    raise Refused(f"{od}: {p['name']} was under load for {p['end'] - p['start']:.0f} s, short of {c['timeline']['phase_s']}")
            phases.append(p)
    bad = validity(c, samples, phases, ident)
    summaries = [phase_summary(c, samples, p, ident, stages[(p["order"], p["name"])]) for p in phases]
    for s in summaries:
        led = (s.get("client") or {}).get("ledger")
        if led and led["unsent"]:
            bad.append(f"V5 {s['order']}/{s['phase']}: {led['unsent']} planned requests were never sent")
    out = {"contract": c["contract"], "verdict": "VALID" if not bad else "INVALID", "reasons": bad, "engine": ident,
           "phases": summaries, "observations": observations(summaries), "per_tenant": PER_TENANT}
    with open(os.path.join(cell, "timeline.json"), "w") as f:
        json.dump(out, f, indent=1, sort_keys=True)
        f.write("\n")
    return out


def main(argv):
    if len(argv) != 4 or argv[1] != "score":
        print(__doc__, file=sys.stderr)
        return 2
    try:
        out = score(load(argv[2]), argv[3])
    except (Refused, OSError, KeyError, ValueError) as e:
        print(f"refused: {e}", file=sys.stderr)
        return 2
    print(out["verdict"] + ("" if not out["reasons"] else ": " + "; ".join(out["reasons"][:8])))
    for s in out["phases"]:
        print(f"{s['order']}/{s['phase']}: util p50 {s['gpu_util_pct']['p50']}, power p50 {s['power_w']['p50']} W, "
              f"kv p50 {s['kv_usage']['p50']}, waiting max {s['waiting']['max']}")
    return 0 if out["verdict"] == "VALID" else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
