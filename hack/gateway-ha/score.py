"""Scores the gateway HA study against its registration.

The registration is docs/superpowers/specs/2026-12-12-gateway-ha-registration.md; every constant and rule here is
copied from it, and test_score.py checks the two agree.
A rule the page does not state is not applied.

    python3 -I hack/gateway-ha/score.py <run dir>

It writes <run dir>/score.json and prints the same as text.
Exits 0 when every registered number was computed, whatever the verdicts; 1 when any is refused or inconclusive;
2 on a usage error.
A FAIL is a result, so it exits 0; a number the evidence cannot support is not, so it exits 1.
"""

from __future__ import annotations

import json
import math
import os
import statistics
import sys

STUDY = "gateway-ha-2026-12-12"
REPS = 3
RAMP_RATES = (50, 100, 200, 400, 800, 1200, 1600, 2000, 2500, 3000, 4000, 5000, 6000, 8000)
STEP_S = 30
WARMUP_S = 5
MIN_STEP_N = 1000
MAX_LAG_P99_MS = 20
SLO_ERROR_RATE = 0.001
SLO_TTFT_P99_MS = 250
MIN_CONCLUSIVE_REPS = 2
DRILL_RATE = 100
DRILL_MIN_MAX_SUSTAINED = 200
DRILL_WARMUP_S = 5
TAIL_S = 5
MIN_BASELINE_S = 10
ROLLOUT_DEADLINE_S = 75
LEASE_TTL_S = 10
HOLD_SLACK_S = 0.5
FREEZE_S = 8
FREEZE_CLOCK_GRACE_S = 0.2
MIN_FREEZE_WINDOW_S = 5
CAP = 20
CAP_REACHED_MIN = 18
RL_RPM = 600
RL_BURST = 10
RL_AGREE = 1
RL_OFFERED = 30
CAP_OFFERED = 40
# The rate each test offers, which its runs' metadata must show.
OFFERED = {"podkill": DRILL_RATE, "rolling": DRILL_RATE, "rediskill": DRILL_RATE, "redisfreeze": DRILL_RATE,
           "ratelimit": RL_OFFERED, "cap": CAP_OFFERED, "capkill": CAP_OFFERED}
REFUSAL_CODES = ("rate_limit_unavailable", "inflight_unavailable", "inflight_recovering")

TESTS = {
    "ramp": ("asis", "tobe", "direct"),
    "podkill": ("asis", "tobe"),
    "rolling": ("asis", "tobe"),
    "rediskill": ("tobe",),
    "capkill": ("tobe",),
    "redisfreeze": ("tobe",),
    "ratelimit": ("asis", "tobe", "control"),
    "cap": ("asis", "tobe", "control"),
}
# The events each drill must record, each with the in-cluster stamps taken just before and just after the action.
EVENTS = {
    "podkill": ("kill",),
    "rolling": ("restart", "rollout_complete"),
    "rediskill": ("redis_stop", "redis_back"),
    "capkill": ("redis_stop", "redis_back"),
    "redisfreeze": ("freeze",),
}
STUB_TESTS = ("ratelimit", "cap", "capkill")
SAMPLE_TESTS = {"ramp": ("asis", "tobe")}


class Refused(Exception):
    """Evidence that is missing, malformed or contradicts itself; the number it would have produced is not reported."""


def pct(values: list[float], p: float) -> float | None:
    """Nearest-rank percentile, None for no values."""
    if not values:
        return None
    s = sorted(values)
    return s[max(0, math.ceil(p / 100 * len(s)) - 1)]


def read_jsonl(path: str) -> list[dict]:
    if not os.path.isfile(path):
        raise Refused(f"missing {os.path.basename(path)}")
    rows = []
    with open(path, encoding="utf-8") as f:
        for n, line in enumerate(f, 1):
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except json.JSONDecodeError as e:
                raise Refused(f"{os.path.basename(path)} line {n} is not JSON: {e}") from e
    return rows


def read_json(path: str) -> dict:
    if not os.path.isfile(path):
        raise Refused(f"missing {os.path.basename(path)}")
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except json.JSONDecodeError as e:
        raise Refused(f"{os.path.basename(path)} is not JSON: {e}") from e


ROW_KEYS = ("step", "rate", "seq", "sched_unix_ms", "sent_unix_ms", "lag_ms", "ttfb_ms", "ttft_ms", "latency_ms",
            "status", "outcome")


def load_run(d: str, name: str) -> tuple[list[dict], dict]:
    """Rows and metadata of one loadgen run, refused unless every scheduled row is there and the run was not cut."""
    rows = read_jsonl(os.path.join(d, "runs", name + ".jsonl"))
    meta = read_json(os.path.join(d, "runs", name + ".meta.json"))
    test = name.split("-")[0]
    if test in OFFERED and meta.get("rates") != [OFFERED[test]]:
        raise Refused(f"{name}: offered {meta.get('rates')}/s, not the registered {OFFERED[test]}/s")
    for r in rows:
        missing = [k for k in ROW_KEYS if k not in r]
        if missing:
            raise Refused(f"{name}: a row lacks {missing}")
    if meta.get("interrupted"):
        raise Refused(f"{name}: the loadgen was interrupted")
    if meta.get("rows_written") != len(rows) or meta.get("rows_expected") != len(rows):
        raise Refused(f"{name}: {len(rows)} rows, metadata says written {meta.get('rows_written')} "
                      f"of {meta.get('rows_expected')} scheduled")
    # Each step must hold exactly the requests its rate and length schedule, so a short or padded step cannot pass.
    per_step: dict[int, int] = {}
    for r in rows:
        per_step[r["step"]] = per_step.get(r["step"], 0) + 1
    for k in range(meta.get("steps_run", 0)):
        want = int(meta["rates"][k] * meta["step_s"])
        if per_step.get(k, 0) != want:
            raise Refused(f"{name}: step {k} holds {per_step.get(k, 0)} rows, its schedule {want}")
    if sum(per_step.values()) != len(rows) or set(per_step) - set(range(meta.get("steps_run", 0))):
        raise Refused(f"{name}: rows name steps the metadata says did not run")
    return rows, meta


def load_events(d: str, name: str, test: str) -> dict:
    ev = {}
    for e in read_jsonl(os.path.join(d, "runs", name + ".events.jsonl")):
        if not isinstance(e.get("before_ms"), (int, float)) or not isinstance(e.get("after_ms"), (int, float)):
            raise Refused(f"{name}: event {e.get('event')} lacks its before and after stamps")
        if e["after_ms"] < e["before_ms"]:
            raise Refused(f"{name}: event {e.get('event')} ends before it begins")
        ev[e.get("event")] = e
    for want in EVENTS[test]:
        if want not in ev:
            raise Refused(f"{name}: no {want} event")
    return ev


def is_error(r: dict) -> bool:
    return r["outcome"] != "completed"


# --- A. ramp -------------------------------------------------------------------------------------------------------


def step_windows(rows: list[dict]) -> dict[int, tuple[float, float]]:
    w: dict[int, list[float]] = {}
    for r in rows:
        lo_hi = w.setdefault(r["step"], [math.inf, -math.inf])
        lo_hi[0] = min(lo_hi[0], r["sched_unix_ms"])
        lo_hi[1] = max(lo_hi[1], r["sched_unix_ms"])
    return {k: (v[0], v[1]) for k, v in w.items()}


def resources(samples: list[tuple[float, str, float, float]], lo: float, hi: float) -> dict:
    """Per Pod, CPU cores between the first and last sample inside [lo, hi] and the last resident memory."""
    by_pod: dict[str, list[tuple[float, float, float]]] = {}
    for t, pod, cpu, rss in samples:
        if lo <= t <= hi:
            by_pod.setdefault(pod, []).append((t, cpu, rss))
    out = {}
    for pod, s in sorted(by_pod.items()):
        s.sort()
        if len(s) < 2:
            out[pod] = {"cpu_cores": None, "rss_mib": round(s[-1][2] / 2**20, 1), "note": "one sample"}
            continue
        if any(b[1] < a[1] for a, b in zip(s, s[1:])):
            out[pod] = {"cpu_cores": None, "rss_mib": None, "note": "CPU counter went down: a restart"}
            continue
        dt = (s[-1][0] - s[0][0]) / 1000
        out[pod] = {"cpu_cores": round((s[-1][1] - s[0][1]) / dt, 3), "rss_mib": round(s[-1][2] / 2**20, 1)}
    return out


def read_samples(d: str, name: str, offset_ms: float) -> list[tuple[float, str, float, float]]:
    path = os.path.join(d, "runs", name + ".samples.tsv")
    if not os.path.isfile(path):
        raise Refused(f"missing {name}.samples.tsv")
    out = []
    with open(path, encoding="utf-8") as f:
        for n, line in enumerate(f, 1):
            parts = line.rstrip("\n").split("\t")
            if n == 1 and parts[0] == "unix_ms":
                continue
            if len(parts) != 4:
                raise Refused(f"{name}.samples.tsv line {n} has {len(parts)} fields, not 4")
            try:
                out.append((float(parts[0]) + offset_ms, parts[1], float(parts[2]), float(parts[3])))
            except ValueError as e:
                raise Refused(f"{name}.samples.tsv line {n}: {e}") from e
    if not out:
        raise Refused(f"{name}.samples.tsv holds no sample")
    return out


def score_steps(rows: list[dict], meta: dict, samples) -> list[dict]:
    rates = tuple(meta.get("rates", ()))
    if rates != RAMP_RATES:
        raise Refused(f"ramp rates {rates} are not the registered {RAMP_RATES}")
    if meta.get("step_s") != STEP_S:
        raise Refused(f"ramp step {meta.get('step_s')} s is not the registered {STEP_S} s")
    windows = step_windows(rows)
    steps = []
    for k in range(meta["steps_run"]):
        lo, hi = windows.get(k, (None, None))
        if lo is None:
            raise Refused(f"step {k} ran and left no row")
        scored = [r for r in rows if r["step"] == k and r["sched_unix_ms"] >= lo + WARMUP_S * 1000]
        done = [r for r in scored if not is_error(r)]
        errors = [r for r in scored if is_error(r)]
        by = {}
        for r in errors:
            key = r["outcome"] + (":" + r["code"] if r.get("code") else "")
            by[key] = by.get(key, 0) + 1
        n = len(scored)
        lag = pct([r["lag_ms"] for r in scored if r["outcome"] != "unsent"], 99)
        unsent = sum(1 for r in scored if r["outcome"] == "unsent")
        st = {
            "step": k, "rate": rates[k], "n": n, "completed": len(done), "errors": len(errors),
            "error_rate": round(len(errors) / n, 6) if n else None, "errors_by": by,
            "lag_p99_ms": lag, "unsent": unsent,
        }
        for field in ("ttft_ms", "ttfb_ms", "latency_ms"):
            vals = [r[field] for r in done if r[field] >= 0]
            for p in (50, 95, 99):
                st[f"{field[:-3]}_p{p}_ms"] = pct(vals, p)
        why = []
        if n < MIN_STEP_N:
            why.append(f"{n} scored requests, under {MIN_STEP_N}")
        if unsent:
            why.append(f"{unsent} unsent")
        if lag is None or lag > MAX_LAG_P99_MS:
            why.append(f"client lag p99 {lag} ms over {MAX_LAG_P99_MS}")
        st["valid"] = not why
        st["invalid_why"] = why
        st["meets_slo"] = (n > 0 and len(errors) / n <= SLO_ERROR_RATE and st["ttft_p99_ms"] is not None
                           and st["ttft_p99_ms"] <= SLO_TTFT_P99_MS)
        if samples is not None:
            st["pods"] = resources(samples, lo + WARMUP_S * 1000, hi)
        steps.append(st)
    return steps


def max_sustained(steps: list[dict], all_run: bool) -> dict:
    """The highest rate whose step and every lower one met the SLO, or why the repetition is inconclusive."""
    best = None
    for st in steps:
        if not st["valid"]:
            return {"value": None, "inconclusive": f"step at {st['rate']}/s is invalid: {'; '.join(st['invalid_why'])}"}
        if not st["meets_slo"]:
            return {"value": best, "censored": False, "first_failing": st["rate"]}
        best = st["rate"]
    if not all_run:
        return {"value": None, "inconclusive": "the ramp stopped with every run step meeting the SLO"}
    return {"value": best, "censored": True}


def compare(lo_arm: str, hi_arm: str, vals: dict[str, list[float]], more_is_better: bool, what: str) -> dict:
    a, b = vals.get(lo_arm, []), vals.get(hi_arm, [])
    if len(a) < MIN_CONCLUSIVE_REPS or len(b) < MIN_CONCLUSIVE_REPS:
        return {"verdict": "inconclusive", "why": f"{what}: {len(a)} conclusive {lo_arm} and {len(b)} {hi_arm} "
                                                  f"repetitions, under {MIN_CONCLUSIVE_REPS}"}
    if more_is_better:
        if min(b) > max(a):
            return {"verdict": f"{hi_arm} better", "why": f"{what}: lowest {hi_arm} {min(b)} > highest {lo_arm} {max(a)}"}
        if min(a) > max(b):
            return {"verdict": f"{lo_arm} better", "why": f"{what}: lowest {lo_arm} {min(a)} > highest {hi_arm} {max(b)}"}
    else:
        if max(b) < min(a):
            return {"verdict": f"{hi_arm} better", "why": f"{what}: largest {hi_arm} {max(b)} < smallest {lo_arm} {min(a)}"}
        if max(a) < min(b):
            return {"verdict": f"{lo_arm} better", "why": f"{what}: largest {lo_arm} {max(a)} < smallest {hi_arm} {min(b)}"}
    return {"verdict": "no separable difference", "why": f"{what}: {lo_arm} {sorted(a)}, {hi_arm} {sorted(b)}"}


def score_ramp(d: str, manifest: dict, reps: int, out: dict) -> dict:
    res: dict = {"reps": {}, "max_sustained": {}}
    vals: dict[str, list[float]] = {}
    censored: dict[str, list[bool]] = {}
    for arm in TESTS["ramp"]:
        for rep in range(1, reps + 1):
            name = f"ramp-{arm}-r{rep}"
            try:
                rows, meta = load_run(d, name)
                samples = None
                if arm in SAMPLE_TESTS["ramp"]:
                    samples = read_samples(d, name, clock_offset(manifest, name))
                steps = score_steps(rows, meta, samples)
                ms = max_sustained(steps, meta["steps_run"] == len(RAMP_RATES))
            except Refused as e:
                res["reps"][name] = {"refused": str(e)}
                out["refusals"].append(f"{name}: {e}")
                continue
            res["reps"][name] = {"steps": steps, "max_sustained": ms, "stopped_why": meta.get("stopped_why", "")}
            if ms.get("value") is not None:
                vals.setdefault(arm, []).append(ms["value"])
                censored.setdefault(arm, []).append(bool(ms.get("censored")))
            else:
                out["inconclusive"].append(f"{name}: {ms.get('inconclusive', 'no step met the SLO')}")
    for arm, v in vals.items():
        res["max_sustained"][arm] = {"per_rep": v, "median": statistics.median(v), "censored": censored[arm]}
    cmp = compare("asis", "tobe", vals, True, "max sustained RPS")
    direct = vals.get("direct", [])
    for arm in ("asis", "tobe"):
        if vals.get(arm) and (len(direct) < MIN_CONCLUSIVE_REPS or min(direct) <= max(vals[arm])):
            cmp = {"verdict": "inconclusive", "why": f"engine bound: direct {sorted(direct)} is not above {arm} "
                                                      f"{sorted(vals[arm])}"}
            break
    res["comparison"] = cmp
    if cmp["verdict"] == "inconclusive":
        out["inconclusive"].append("A: " + cmp["why"])
    # Gateway-added TTFT p99 per step: an arm's p99 less direct's at the same rate and repetition, as a description.
    added: dict[str, dict] = {}
    for arm in ("asis", "tobe"):
        for rep in range(1, reps + 1):
            a, dr = res["reps"].get(f"ramp-{arm}-r{rep}", {}), res["reps"].get(f"ramp-direct-r{rep}", {})
            if "steps" not in a or "steps" not in dr:
                continue
            dmap = {s["rate"]: s["ttft_p99_ms"] for s in dr["steps"]}
            for s in a["steps"]:
                if s["ttft_p99_ms"] is not None and dmap.get(s["rate"]) is not None:
                    added.setdefault(arm, {}).setdefault(str(s["rate"]), []).append(
                        round(s["ttft_p99_ms"] - dmap[s["rate"]], 3))
    res["gateway_added_ttft_p99_ms"] = added
    return res


def clock_offset(manifest: dict, name: str) -> float:
    off = manifest.get("clock_offsets_ms", {}).get(name)
    if not isinstance(off, (int, float)):
        raise Refused(f"the manifest records no clock offset for {name}, so its samples cannot be placed in its steps")
    return off


# --- B to F. drills ------------------------------------------------------------------------------------------------


def baseline_and_recovery(rows: list[dict], start: float, t0: float, end: float) -> dict:
    """Errors before t0 (from the warm-up's end), errors from t0, and the recovery time from t0."""
    base = [r for r in rows if start + DRILL_WARMUP_S * 1000 <= r["sched_unix_ms"] < t0]
    after = [r for r in rows if r["sched_unix_ms"] >= t0]
    berr = [r for r in base if is_error(r)]
    aerr = [r for r in after if is_error(r)]
    by: dict[str, int] = {}
    for r in aerr:
        key = r["outcome"] + (":" + r["code"] if r.get("code") else "")
        by[key] = by.get(key, 0) + 1
    if aerr:
        last = max(r["sched_unix_ms"] for r in aerr)
        bin_end = t0 + (math.floor((last - t0) / 1000) + 1) * 1000
        recovery = (bin_end - t0) / 1000
        recovered = last < end - TAIL_S * 1000
    else:
        recovery, recovered = 0.0, True
    return {"baseline_n": len(base), "baseline_errors": len(berr), "after_n": len(after), "failed": len(aerr),
            "failed_by": by, "recovery_s": recovery if recovered else None, "recovered_in_window": recovered}


def window_completions(rows: list[dict], lo: float, hi: float) -> int:
    return sum(1 for r in rows if lo <= r["sent_unix_ms"] <= hi and r["outcome"] == "completed")


def refusals(rows: list[dict]) -> dict:
    c: dict[str, int] = {}
    for r in rows:
        if r["status"] == 503 and r.get("code") in REFUSAL_CODES:
            c[r["code"]] = c.get(r["code"], 0) + 1
    return c


def score_drill(d: str, test: str, arm: str, rep: int) -> dict:
    name = f"{test}-{arm}-r{rep}"
    rows, meta = load_run(d, name)
    ev = load_events(d, name, test)
    start = meta["start_unix_ms"]
    end = start + meta["step_s"] * 1000
    t0 = ev[EVENTS[test][0]]["before_ms"]
    if t0 - start < MIN_BASELINE_S * 1000:
        raise Refused(f"{name}: the event came {(t0 - start) / 1000:.1f} s after the start, under {MIN_BASELINE_S} s of baseline")
    res = baseline_and_recovery(rows, start, t0, end)
    if res["baseline_errors"]:
        res["inconclusive"] = f"{res['baseline_errors']} errors before the event"
    if test == "rolling":
        done_at = (ev["rollout_complete"]["after_ms"] - start) / 1000
        res["rollout_complete_s"] = round(done_at, 3)
        res["errors_after_warmup"] = sum(1 for r in rows if r["sched_unix_ms"] >= start + DRILL_WARMUP_S * 1000 and is_error(r))
        res["n_after_warmup"] = sum(1 for r in rows if r["sched_unix_ms"] >= start + DRILL_WARMUP_S * 1000)
        if done_at > ROLLOUT_DEADLINE_S:
            res["inconclusive"] = f"rollout completed at {done_at:.1f} s, after {ROLLOUT_DEADLINE_S} s"
    if test == "rediskill":
        stop, back = ev["redis_stop"], ev["redis_back"]
        res["refusals"] = refusals(rows)
        res["completed_while_down"] = window_completions(rows, stop["after_ms"], back["after_ms"])
        hold_end = back["before_ms"] + (LEASE_TTL_S - HOLD_SLACK_S) * 1000
        res["completed_in_hold"] = window_completions(rows, back["after_ms"], hold_end)
        res["outage_s"] = round((back["after_ms"] - stop["before_ms"]) / 1000, 3)
        res["pass"] = res["completed_while_down"] == 0 and res["completed_in_hold"] == 0
    if test == "redisfreeze":
        fz = ev["freeze"]
        lo = fz["after_ms"] - FREEZE_S * 1000 + FREEZE_CLOCK_GRACE_S * 1000
        hi = fz["before_ms"] + FREEZE_S * 1000
        res["refusals"] = refusals(rows)
        res["frozen_window_s"] = round((hi - lo) / 1000, 3)
        if hi - lo < MIN_FREEZE_WINDOW_S * 1000:
            res["inconclusive"] = f"the certainly-frozen window is {(hi - lo) / 1000:.2f} s, under {MIN_FREEZE_WINDOW_S} s"
        res["completed_while_frozen"] = window_completions(rows, lo, hi)
        res["pass"] = res["completed_while_frozen"] == 0
    return res


def stub_stats(d: str, name: str) -> dict:
    s = read_json(os.path.join(d, "runs", name + ".stub.json"))
    after = s.get("after")
    if not isinstance(after, dict) or not isinstance(after.get("requestsServed"), int) \
            or not isinstance(after.get("peakInFlight"), int):
        raise Refused(f"{name}.stub.json has no after.requestsServed and after.peakInFlight")
    return after


def score_capkill(d: str, rep: int) -> dict:
    name = f"capkill-tobe-r{rep}"
    rows, _meta = load_run(d, name)
    load_events(d, name, "capkill")
    peak = stub_stats(d, name)["peakInFlight"]
    return {"peak_in_flight": peak, "cap": CAP, "pass": peak <= CAP, "refusals": refusals(rows),
            "completed": sum(1 for r in rows if r["outcome"] == "completed")}


def score_ratelimit(d: str, arm: str, rep: int) -> dict:
    name = f"ratelimit-{arm}-r{rep}"
    rows, _meta = load_run(d, name)
    served = stub_stats(d, name)["requestsServed"]
    sent = [r["sent_unix_ms"] for r in rows if r["sent_unix_ms"] >= 0]
    if not sent:
        raise Refused(f"{name}: no request was sent")
    span = (max(sent) - min(sent)) / 1000
    bound = RL_BURST + RL_RPM / 60 * span
    completed = sum(1 for r in rows if r["outcome"] == "completed")
    res = {"admitted": served, "client_completed": completed, "bound": round(bound, 3),
           "pass": served <= math.floor(bound) + 1, "ratio": round(served / bound, 3)}
    if abs(served - completed) > RL_AGREE:
        res["inconclusive"] = f"the stub served {served} and the client completed {completed}"
    return res


def score_cap(d: str, arm: str, rep: int) -> dict:
    name = f"cap-{arm}-r{rep}"
    load_run(d, name)
    peak = stub_stats(d, name)["peakInFlight"]
    res = {"peak_in_flight": peak, "cap": CAP, "pass": peak <= CAP}
    if arm != "control" and peak < CAP_REACHED_MIN:
        res["inconclusive"] = f"peak {peak} never reached {CAP_REACHED_MIN}, so the cap was not exercised"
    return res


# --- the run -------------------------------------------------------------------------------------------------------


def score(d: str) -> dict:
    manifest = read_json(os.path.join(d, "manifest.json"))
    if manifest.get("study") != STUDY:
        raise Refused(f"the run is study {manifest.get('study')!r}, not {STUDY}")
    reps = manifest.get("reps")
    if not isinstance(reps, int) or reps < 1:
        raise Refused(f"the manifest's reps is {reps!r}")
    out: dict = {"study": STUDY, "run": os.path.basename(os.path.abspath(d)), "commit": manifest.get("commit"),
                 "target": manifest.get("target"), "reps": reps, "refusals": [], "inconclusive": [], "tests": {}}
    if manifest.get("dirty_files") != 0:
        out["refusals"].append(f"the run records {manifest.get('dirty_files')!r} uncommitted change(s) under cmd/, "
                               f"internal/, experiments/, config/ or hack/gateway-ha/, so the code that ran is not a commit")
    if reps < REPS:
        out["inconclusive"].append(f"{reps} repetition(s), under the registered {REPS}: a rehearsal, every comparison "
                                   f"is inconclusive")

    ramp = score_ramp(d, manifest, reps, out)
    out["tests"]["A_ramp"] = ramp
    medians = {a: v["median"] for a, v in ramp["max_sustained"].items()}

    def drills(test: str, scorer) -> dict:
        res: dict = {}
        for arm in TESTS[test]:
            for rep in range(1, reps + 1):
                name = f"{test}-{arm}-r{rep}"
                try:
                    res[name] = scorer(arm, rep)
                except Refused as e:
                    res[name] = {"refused": str(e)}
                    out["refusals"].append(f"{name}: {e}")
                    continue
                if "inconclusive" in res[name]:
                    out["inconclusive"].append(f"{name}: {res[name]['inconclusive']}")
        return res

    for test, key in (("podkill", "B_podkill"), ("rolling", "C_rolling"), ("rediskill", "D_rediskill"),
                      ("redisfreeze", "F_redisfreeze")):
        res = drills(test, lambda arm, rep, test=test: score_drill(d, test, arm, rep))
        for arm in TESTS[test]:
            m = medians.get(arm)
            if m is None or m < DRILL_MIN_MAX_SUSTAINED:
                out["inconclusive"].append(f"{key}: {arm}'s median max sustained RPS is {m}, under "
                                           f"{DRILL_MIN_MAX_SUSTAINED}, so a {DRILL_RATE}/s drill may be near overload")
        out["tests"][key] = {"reps": res}
    out["tests"]["E_capkill"] = {"reps": drills("capkill", lambda arm, rep: score_capkill(d, rep))}
    out["tests"]["G_ratelimit"] = {"reps": drills("ratelimit", lambda arm, rep: score_ratelimit(d, arm, rep))}
    out["tests"]["H_cap"] = {"reps": drills("cap", lambda arm, rep: score_cap(d, arm, rep))}

    def ok(test_key: str, arm: str) -> list[dict]:
        reps_ = out["tests"][test_key]["reps"]
        return [v for k, v in reps_.items() if k.split("-")[1] == arm and "refused" not in v and "inconclusive" not in v]

    # B: failed requests and recovery time, lower is better.
    b = {}
    for metric in ("failed", "recovery_s"):
        vals = {arm: [v[metric] for v in ok("B_podkill", arm) if v[metric] is not None] for arm in TESTS["podkill"]}
        b[metric] = compare("asis", "tobe", vals, False, f"pod kill {metric}")
    unrecovered = {arm: sum(1 for v in ok("B_podkill", arm) if not v["recovered_in_window"]) for arm in TESTS["podkill"]}
    out["tests"]["B_podkill"].update({"comparison": b, "not_recovered_in_window": unrecovered})
    # C: zero-downtime is yes only on 0 errors in every registered repetition.
    c = {}
    for arm in TESTS["rolling"]:
        good = ok("C_rolling", arm)
        errs = [v["errors_after_warmup"] for v in good]
        if len(good) < REPS:
            c[arm] = {"zero_downtime": "inconclusive", "errors": errs}
        else:
            c[arm] = {"zero_downtime": "yes" if all(e == 0 for e in errs) else "no", "errors": errs}
    out["tests"]["C_rolling"]["verdict"] = c
    # D, E, F: a fail in any repetition fails the rule.
    for key, arm in (("D_rediskill", "tobe"), ("E_capkill", "tobe"), ("F_redisfreeze", "tobe")):
        good = ok(key, arm)
        verdict = "inconclusive" if len(good) < REPS else ("pass" if all(v["pass"] for v in good) else "fail")
        out["tests"][key]["verdict"] = verdict
    # G and H: each arm passes or fails; the control must fail every repetition or the test is blind.
    for key in ("G_ratelimit", "H_cap"):
        verdict = {}
        for arm in ("asis", "tobe"):
            good = ok(key, arm)
            verdict[arm] = "inconclusive" if len(good) < REPS else ("pass" if all(v["pass"] for v in good) else "fail")
        # The control fails only when every repetition does: one it passes is one the test could not see.
        good = ok(key, "control")
        verdict["control"] = "inconclusive" if len(good) < REPS else (
            "fail" if not any(v["pass"] for v in good) else "passed in a repetition")
        if verdict["control"] != "fail":
            out["inconclusive"].append(f"{key}: the control's verdict is {verdict['control']}, not fail, so the test "
                                       f"is not shown able to see over-admission")
            verdict = {a: ("inconclusive" if a != "control" else v) for a, v in verdict.items()}
        out["tests"][key]["verdict"] = verdict
    return out


def render(res: dict) -> str:
    lines = [f"study {res['study']}  run {res['run']}  commit {res['commit']}  target {res['target']}  reps {res['reps']}"]
    a = res["tests"]["A_ramp"]
    lines.append("")
    lines.append("A. throughput ramp: max sustained RPS per repetition")
    for arm, v in a["max_sustained"].items():
        lines.append(f"  {arm:7s} {v['per_rep']}  median {v['median']}  censored {v['censored']}")
    lines.append(f"  comparison: {a['comparison']['verdict']} ({a['comparison']['why']})")
    for name, r in a["reps"].items():
        if "steps" not in r:
            continue
        lines.append(f"  {name}")
        for s in r["steps"]:
            pods = s.get("pods", {})
            cpu = " ".join(f"{p[-5:]}:{v['cpu_cores']}c/{v['rss_mib']}Mi" for p, v in pods.items())
            lines.append(f"    {s['rate']:>5}/s n={s['n']:<6} err={s['error_rate']} ttft p50/p95/p99="
                         f"{s['ttft_p50_ms']}/{s['ttft_p95_ms']}/{s['ttft_p99_ms']} lat p99={s['latency_p99_ms']} "
                         f"lag p99={s['lag_p99_ms']} slo={'Y' if s['meets_slo'] else 'N'}{'' if s['valid'] else ' INVALID'} {cpu}")
    for key in ("B_podkill", "C_rolling", "D_rediskill", "E_capkill", "F_redisfreeze", "G_ratelimit", "H_cap"):
        t = res["tests"][key]
        lines.append("")
        lines.append(key)
        for name, r in t["reps"].items():
            lines.append(f"  {name}: {json.dumps(r, sort_keys=True)}")
        for k in ("comparison", "verdict", "not_recovered_in_window"):
            if k in t:
                lines.append(f"  {k}: {json.dumps(t[k], sort_keys=True)}")
    lines.append("")
    for r in res["refusals"]:
        lines.append(f"REFUSED: {r}")
    for r in res["inconclusive"]:
        lines.append(f"INCONCLUSIVE: {r}")
    return "\n".join(lines) + "\n"


def main(argv: list[str]) -> int:
    if len(argv) != 2 or not os.path.isdir(argv[1]):
        print(__doc__, file=sys.stderr)
        return 2
    try:
        res = score(argv[1])
    except Refused as e:
        print(f"REFUSED: {e}")
        return 1
    with open(os.path.join(argv[1], "score.json"), "w", encoding="utf-8") as f:
        json.dump(res, f, indent=2, sort_keys=True)
    sys.stdout.write(render(res))
    return 1 if res["refusals"] or res["inconclusive"] else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
