"""Scores the gateway HA study against its registration.

The registration is docs/superpowers/specs/2026-12-12-gateway-ha-registration.md; every constant and rule here is
copied from it, and test_score.py checks the two agree.
A rule the page does not state is not applied.

    python3 -I hack/gateway-ha/score.py <run dir> [--ramp-score <score.json of the run whose ramp decides eligibility>]

It writes <run dir>/score.json and prints the same as text.
A run that made the drills but not the ramp, such as a rerun of one test, has no median max sustained RPS of its own,
so its drills are inconclusive unless --ramp-score names the scored run whose ramp is to decide their eligibility.
Exits 0 when every registered number was computed, whatever the verdicts; 1 when any is refused or inconclusive;
2 on a usage error.
A FAIL is a result, so it exits 0; a number the evidence cannot support is not, so it exits 1.
"""

from __future__ import annotations

import json
import math
import os
import re
import statistics
import sys

STUDY = "gateway-ha-2026-12-12"
REPS = 3
RAMP_RATES = (50, 100, 200, 400, 800, 1200, 1600, 2000, 2500, 3000, 4000, 5000, 6000, 8000, 10000, 12000, 16000)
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
# DECISION_SLACK_S is cut from the end of every certainly-faulted window (amendment 7).
# The row's time is when the client sent it, and the gateway reaches Redis a little later; a request sent just before
# Redis answers again can get a valid answer and a 200, which is recovery, not a gate failing open.
# The gateway's Redis calls time out after 100 ms with no retry, so a second is ten of those plus the gateway's own work.
DECISION_SLACK_S = 1.0
CAP = 20
CAP_REACHED_MIN = 18
RL_RPM = 600
RL_BURST = 10
RL_AGREE = 1
RL_OFFERED = 30
CAP_OFFERED = 40
# The rate each test offers, which its runs' metadata must show.
OFFERED = {"podkill": DRILL_RATE, "rolling": DRILL_RATE, "rediskill": DRILL_RATE, "rediskillcap": DRILL_RATE,
           "redisfreeze": DRILL_RATE, "redisfreezecap": DRILL_RATE, "ratelimit": RL_OFFERED, "cap": CAP_OFFERED,
           "capkill": CAP_OFFERED}
# The length each test's load runs, which its runs' metadata must show, so a short run cannot leave a fault unexposed.
DURATION_S = {"podkill": 60, "rolling": 90, "rediskill": 90, "rediskillcap": 90, "capkill": 90, "redisfreeze": 60,
              "redisfreezecap": 60, "ratelimit": 60, "cap": 60}
# The load that must still run after a drill's first event, and the requests a fault window must hold.
MIN_EXPOSURE_S = 20
MIN_FAULT_ROWS = 20
# The share of a fault window's requests the gate under test must refuse with its own code.
FAULT_REFUSED_SHARE = 0.9
REFUSAL_CODES = ("rate_limit_unavailable", "inflight_unavailable", "inflight_recovering")
# The codes by which each Redis drill's gate refuses: tenant-grl meets only the rate limit, tenant-gcap only the cap.
GATE_CODES = {"rediskill": ("rate_limit_unavailable",), "redisfreeze": ("rate_limit_unavailable",),
              "rediskillcap": ("inflight_unavailable", "inflight_recovering"),
              "redisfreezecap": ("inflight_unavailable", "inflight_recovering")}
LEASE_LOST_CODE = "inflight_lease_lost"
# G's admitted count must reach this share of its bound, or the limiter refused what it should have served.
RL_ADMIT_MIN = 0.9
# The tenant each correctness test sends as, and the replicas each arm runs, for replica participation.
TENANT = {"ratelimit": "tenant-rl", "cap": "tenant-cap"}
REPLICAS = {"asis": 1, "tobe": 3, "control": 3}
MIN_REPLICA_SHARE = 0.1

TESTS = {
    "ramp": ("asis", "tobe", "direct"),
    "podkill": ("asis", "tobe"),
    "rolling": ("asis", "tobe"),
    "rediskill": ("tobe",),
    "rediskillcap": ("tobe",),
    "capkill": ("tobe",),
    "redisfreeze": ("tobe",),
    "redisfreezecap": ("tobe",),
    "ratelimit": ("asis", "tobe", "control"),
    "cap": ("asis", "tobe", "control"),
}
# The events each drill must record, each with the in-cluster stamps taken just before and just after the action.
EVENTS = {
    "podkill": ("kill",),
    "rolling": ("restart", "rollout_complete"),
    "rediskill": ("redis_stop", "redis_back"),
    "rediskillcap": ("redis_stop", "redis_back"),
    "capkill": ("redis_stop", "redis_back"),
    "redisfreeze": ("freeze",),
    "redisfreezecap": ("freeze",),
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


def load_gate(d: str, name: str) -> dict:
    """The health gate the runner passed before the run, refused when it is missing or did not pass."""
    path = os.path.join(d, "runs", name + ".gate.json")
    if not os.path.isfile(path):
        raise Refused(f"{name}: no health gate record, so the arm may have been unhealthy when the run began")
    gate = read_json(path)
    if gate.get("ok") is not True:
        raise Refused(f"{name}: the arm failed its health gate before the run "
                      f"({len(gate.get('attempts', []))} attempt(s)), so the run was not made")
    return gate


def load_run(d: str, name: str) -> tuple[list[dict], dict]:
    """Rows and metadata of one loadgen run, refused unless every scheduled row is there and the run was not cut."""
    # A run begun on an arm still failing from the run before measures that failure, not the scenario.
    load_gate(d, name)
    rows = read_jsonl(os.path.join(d, "runs", name + ".jsonl"))
    meta = read_json(os.path.join(d, "runs", name + ".meta.json"))
    test = name.split("-")[0]
    if test in OFFERED and meta.get("rates") != [OFFERED[test]]:
        raise Refused(f"{name}: offered {meta.get('rates')}/s, not the registered {OFFERED[test]}/s")
    if test in DURATION_S and meta.get("step_s") != DURATION_S[test]:
        raise Refused(f"{name}: ran {meta.get('step_s')} s, not the registered {DURATION_S[test]} s")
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
    if len({(r["step"], r["seq"]) for r in rows}) != len(rows):
        raise Refused(f"{name}: two rows share a scheduled slot")
    return rows, meta


def load_events(d: str, name: str, test: str, meta: dict) -> dict:
    """The drill's events, refused unless each took effect, they come in order, and the load surrounds them."""
    ev = {}
    for e in read_jsonl(os.path.join(d, "runs", name + ".events.jsonl")):
        if not isinstance(e.get("before_ms"), (int, float)) or not isinstance(e.get("after_ms"), (int, float)):
            raise Refused(f"{name}: event {e.get('event')} lacks its before and after stamps")
        if e["after_ms"] < e["before_ms"]:
            raise Refused(f"{name}: event {e.get('event')} ends before it begins")
        # A command that failed, or a stop no later check confirmed, is a drill that may not have happened.
        if e.get("ok") is not True:
            raise Refused(f"{name}: the {e.get('event')} action is not known to have taken effect "
                          f"({e.get('detail', 'no ok field')})")
        ev[e.get("event")] = e
    for want in EVENTS[test]:
        if want not in ev:
            raise Refused(f"{name}: no {want} event")
    order = [ev[w] for w in EVENTS[test]]
    if any(b["before_ms"] < a["before_ms"] for a, b in zip(order, order[1:])):
        raise Refused(f"{name}: the events are out of their order {EVENTS[test]}")
    start = meta["start_unix_ms"]
    end = start + meta["step_s"] * 1000
    t0 = order[0]["before_ms"]
    if t0 - start < MIN_BASELINE_S * 1000:
        raise Refused(f"{name}: the event came {(t0 - start) / 1000:.1f} s after the start, "
                      f"under {MIN_BASELINE_S} s of baseline")
    if end - t0 < MIN_EXPOSURE_S * 1000:
        raise Refused(f"{name}: the load ran {(end - t0) / 1000:.1f} s after the event, under {MIN_EXPOSURE_S} s")
    last = max(e["after_ms"] for e in order)
    if last > end - TAIL_S * 1000:
        raise Refused(f"{name}: an event ended {(end - last) / 1000:.1f} s before the load did, "
                      f"inside the final {TAIL_S} s")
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


def process_restarts(samples: list[tuple[float, str, float, float]]) -> list[dict]:
    """Each fall of a Pod's CPU counter, which only a new process makes, as the two samples it lies between.

    Found on the whole series before any window is cut from it, because a fall whose earlier sample is in the
    warm-up would otherwise vanish with that sample and leave a new process's figures looking ordinary.
    """
    by_pod: dict[str, list[tuple[float, float]]] = {}
    for t, pod, cpu, _rss in samples:
        by_pod.setdefault(pod, []).append((t, cpu))
    out = []
    for pod, s in sorted(by_pod.items()):
        s.sort()
        for a, b in zip(s, s[1:]):
            if b[1] < a[1]:
                out.append({"pod": pod, "after_ms": a[0], "before_ms": b[0], "cpu_from": a[1], "cpu_to": b[1]})
    return out


def resources(samples: list[tuple[float, str, float, float]], lo: float, hi: float, restarts: list[dict],
              step_lo: float) -> dict:
    """Per Pod, CPU cores between the first and last sample inside [lo, hi] and the last resident memory.

    A Pod whose process changed at any time in its step, from step_lo with the warm-up, has no figure for the step.
    """
    by_pod: dict[str, list[tuple[float, float, float]]] = {}
    for t, pod, cpu, rss in samples:
        if lo <= t <= hi:
            by_pod.setdefault(pod, []).append((t, cpu, rss))
    out = {}
    for pod, s in sorted(by_pod.items()):
        s.sort()
        hit = [x for x in restarts if x["pod"] == pod and x["before_ms"] > step_lo and x["after_ms"] < hi]
        if hit:
            out[pod] = {"cpu_cores": None, "rss_mib": None,
                        "note": f"a restart between {hit[0]['after_ms']:.0f} and {hit[0]['before_ms']:.0f} ms"}
            continue
        if len(s) < 2:
            out[pod] = {"cpu_cores": None, "rss_mib": round(s[-1][2] / 2**20, 1), "note": "one sample"}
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
    restarts = process_restarts(samples) if samples is not None else []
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
            st["pods"] = resources(samples, lo + WARMUP_S * 1000, hi, restarts, lo)
        steps.append(st)
    return steps


def max_sustained(steps: list[dict], all_run: bool) -> dict:
    """The highest rate whose step and every lower one met the SLO, or why the repetition is inconclusive."""
    best = None
    for st in steps:
        if not st["valid"]:
            return {"value": None, "inconclusive": f"step at {st['rate']}/s is invalid: {'; '.join(st['invalid_why'])}"}
        if not st["meets_slo"]:
            return {"value": best, "censored": False, "first_failing": st["rate"], "interval": [best, st["rate"]]}
        best = st["rate"]
    if not all_run:
        return {"value": None, "inconclusive": "the ramp stopped with every run step meeting the SLO"}
    # Every rung met the SLO, so the arm's capacity is at least the top rung and its upper end is unknown.
    return {"value": best, "censored": True, "interval": [best, None]}


def compare_ramp(ms: dict[str, list[dict]]) -> dict:
    """A's verdict from each arm's conclusive repetitions, a censored one read as a lower bound only.

    To-be is better when every as-is repetition found its ceiling, the lowest to-be lower bound is above the highest
    as-is ceiling, and the lowest direct lower bound is too, so the as-is ceiling is the gateway's and not the stub's.
    """
    a, b, dr = ms.get("asis", []), ms.get("tobe", []), ms.get("direct", [])
    for arm, v in (("asis", a), ("tobe", b), ("direct", dr)):
        if len(v) < MIN_CONCLUSIVE_REPS:
            return {"verdict": "inconclusive", "why": f"max sustained RPS: {len(v)} conclusive {arm} repetitions, "
                                                      f"under {MIN_CONCLUSIVE_REPS}"}
    av, bv, dv = [x["value"] for x in a], [x["value"] for x in b], [x["value"] for x in dr]
    if any(x["censored"] for x in a):
        return {"verdict": "inconclusive", "why": f"as-is headroom not established at the ladder top: as-is {sorted(av)}"}
    if min(dv) <= max(av):
        return {"verdict": "inconclusive", "why": f"engine bound: direct {sorted(dv)} is not above as-is {sorted(av)}"}
    to_be = [x["interval"] for x in b]
    if min(bv) > max(av):
        notes = []
        if any(x["censored"] for x in b):
            notes.append(f"to-be headroom not established at the ladder top in {sum(x['censored'] for x in b)} "
                         f"repetition(s)")
        if not all(x["censored"] for x in dr) and min(dv) <= max(bv):
            notes.append(f"to-be may be bound by the stub: direct {sorted(dv)}")
        return {"verdict": "tobe better", "why": f"max sustained RPS: lowest to-be {min(bv)} > highest as-is {max(av)}, "
                                                f"and lowest direct {min(dv)} > it",
                "tobe_intervals": to_be, "notes": notes}
    if not any(x["censored"] for x in b) and min(av) > max(bv):
        if min(dv) <= max(av):
            return {"verdict": "inconclusive", "why": f"engine bound: direct {sorted(dv)}"}
        return {"verdict": "asis better", "why": f"max sustained RPS: lowest as-is {min(av)} > highest to-be {max(bv)}",
                "tobe_intervals": to_be}
    return {"verdict": "no separable difference", "why": f"max sustained RPS: as-is {sorted(av)}, to-be intervals "
                                                         f"{to_be}", "tobe_intervals": to_be}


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
    conclusive: dict[str, list[dict]] = {}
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
            if arm in SAMPLE_TESTS["ramp"]:
                res["reps"][name]["gateway_restarts"] = restarts_during(d, name)
                # A process that restarted under the ramp is a finding about the arm, reported beside its figures.
                res["reps"][name]["process_restarts"] = process_restarts(samples)
            if ms.get("value") is not None:
                vals.setdefault(arm, []).append(ms["value"])
                censored.setdefault(arm, []).append(bool(ms.get("censored")))
                conclusive.setdefault(arm, []).append(ms)
            else:
                out["inconclusive"].append(f"{name}: {ms.get('inconclusive', 'no step met the SLO')}")
    for arm, v in vals.items():
        res["max_sustained"][arm] = {"per_rep": v, "median": statistics.median(v), "censored": censored[arm]}
    cmp = compare_ramp(conclusive)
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


def restarts_during(d: str, name: str) -> dict:
    """Container restarts of each gateway Pod between the health gate and the end of the run, with the last reason.

    Reported, not judged: a gateway that was OOM-killed under the ramp is a finding about the arm.
    """
    before = load_gate(d, name).get("pods")
    after = read_json(os.path.join(d, "runs", name + ".pods-after.json")).get("pods")
    if not isinstance(before, dict) or not isinstance(after, dict):
        raise Refused(f"{name}: the gate or the after record names no Pods")
    out = {}
    for pod, a in after.items():
        b = before.get(pod)
        if b is None:
            out[pod] = {"new_pod": True, "restarts": a.get("restarts"), "last_reason": a.get("last_reason")}
        else:
            out[pod] = {"restarts": a.get("restarts", 0) - b.get("restarts", 0), "last_reason": a.get("last_reason")}
    for pod in before:
        if pod not in after:
            out[pod] = {"gone": True}
    return out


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


def fault_window(rows: list[dict], lo: float, hi: float, codes: tuple[str, ...]) -> dict:
    """The requests sent inside a fault window, and how many the gate under test refused with its own code."""
    win = [r for r in rows if lo <= r["sent_unix_ms"] <= hi and r["outcome"] != "unsent"]
    refused = sum(1 for r in win if r["status"] == 503 and r.get("code") in codes)
    # Admitted counts every request the gateway answered 200, completed or not, because a stream admitted while the
    # store was gone and cut later was still let past the gate.
    # Unresolved is a request the window cannot place on either side: neither refused by the gate nor answered 200,
    # such as a 502 or a timeout before headers, which a gate that failed open could have let through (amendment 7).
    admitted = sum(1 for r in win if r["status"] == 200)
    return {"n": len(win), "refused_by_gate": refused, "unresolved": len(win) - refused - admitted,
            "completed": sum(1 for r in win if r["outcome"] == "completed"),
            "admitted": admitted}


def observed(windows: list[dict]) -> bool:
    """The fault windows held enough requests that one admitted inside them is a reading, not an edge effect.

    The windows themselves come from the harness's own record of the fault (failed PINGs, the freeze's call), not
    from the gateway's answers, so a gateway that failed open still has its fault observed.
    """
    return all(w["n"] >= MIN_FAULT_ROWS for w in windows)


def exposed(windows: list[dict]) -> bool:
    """A fault window was exercised when it held enough requests and the gate under test answered nearly all."""
    return all(w["n"] >= MIN_FAULT_ROWS and w["refused_by_gate"] >= FAULT_REFUSED_SHARE * w["n"] for w in windows)


def score_drill(d: str, test: str, arm: str, rep: int) -> dict:
    name = f"{test}-{arm}-r{rep}"
    rows, meta = load_run(d, name)
    ev = load_events(d, name, test, meta)
    start = meta["start_unix_ms"]
    end = start + meta["step_s"] * 1000
    t0 = ev[EVENTS[test][0]]["before_ms"]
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
    if test in ("rediskill", "rediskillcap"):
        stop, back = ev["redis_stop"], ev["redis_back"]
        res["refusals"] = refusals(rows)
        # Redis is certainly down from the stop's return until the last PING that failed, which began after
        # redis_back's before-stamp; a request sent later may have met a Redis already back.
        down = fault_window(rows, stop["after_ms"], back["before_ms"] - DECISION_SLACK_S * 1000, GATE_CODES[test])
        res["down"] = down
        res["completed_while_down"] = down["completed"]
        windows = [down]
        res["outage_s"] = round((back["after_ms"] - stop["before_ms"]) / 1000, 3)
        res["admitted_while_down"] = down["admitted"]
        safe = down["admitted"] == 0
        if test == "rediskillcap":
            # Only the cap holds after Redis returns empty, because only its leases were lost with the data.
            hold_end = back["before_ms"] + (LEASE_TTL_S - HOLD_SLACK_S) * 1000
            hold = fault_window(rows, back["after_ms"], hold_end, GATE_CODES[test])
            res["hold"] = hold
            res["completed_in_hold"] = hold["completed"]
            res["admitted_in_hold"] = hold["admitted"]
            windows.append(hold)
            safe = safe and hold["admitted"] == 0
        after_fault = hold_end if test == "rediskillcap" else back["after_ms"]
        res.update(verdicts(safe, exposed(windows), res["recovered_in_window"]
                            and window_completions(rows, after_fault, end) > 0, observed=observed(windows)))
    if test in ("redisfreeze", "redisfreezecap"):
        fz = ev["freeze"]
        lo = fz["after_ms"] - FREEZE_S * 1000 + FREEZE_CLOCK_GRACE_S * 1000
        hi = fz["before_ms"] + FREEZE_S * 1000 - DECISION_SLACK_S * 1000
        res["refusals"] = refusals(rows)
        res["frozen_window_s"] = round((hi - lo) / 1000, 3)
        if hi - lo < MIN_FREEZE_WINDOW_S * 1000:
            res["inconclusive"] = f"the certainly-frozen window is {(hi - lo) / 1000:.2f} s, under {MIN_FREEZE_WINDOW_S} s"
        frozen = fault_window(rows, lo, hi, GATE_CODES[test])
        res["frozen"] = frozen
        res["completed_while_frozen"] = frozen["completed"]
        res["admitted_while_frozen"] = frozen["admitted"]
        res.update(verdicts(frozen["admitted"] == 0, exposed([frozen]),
                            res["recovered_in_window"] and window_completions(rows, fz["after_ms"], end) > 0,
                            observed=observed([frozen]) and hi - lo >= MIN_FREEZE_WINDOW_S * 1000))
    if test in ("rediskill", "rediskillcap", "redisfreeze", "redisfreezecap"):
        windows = [res["frozen"]] if "frozen" in res else [res["down"]] + ([res["hold"]] if "hold" in res else [])
        unresolved = sum(w["unresolved"] for w in windows)
        res["unresolved_in_fault"] = unresolved
        if unresolved and not res["safety_violation"]:
            # A request that may have been admitted and then failed cannot count toward a pass.
            res["pass"] = False
            res.setdefault("inconclusive", f"{unresolved} request(s) in the fault window neither refused nor answered 200")
    return res


def verdicts(safety: bool, exposure: bool, availability: bool, why: str = "", observed: bool = False) -> dict:
    """Three separate findings; a repetition passes only when it was exposed, safe and available.

    An unexposed repetition is inconclusive rather than passed, because a fault the gate never met proves nothing.
    A repetition whose fault was observed and that admitted a request inside it is a safety violation whatever its
    exposure, because exposure is the share the gate refused, and a gate that failed open refuses less.
    """
    out = {"safety": safety, "exposure": exposure, "availability": availability,
           "pass": safety and availability and exposure,
           "safety_violation": observed and not safety}
    if not exposure:
        out["inconclusive"] = "the fault was not exercised" + (f": {why}" if why else "")
    return out


def stub_stats(d: str, name: str) -> dict:
    """The stub's counts for the run alone: its counters must read zero just before, so nothing earlier is in them."""
    s = read_json(os.path.join(d, "runs", name + ".stub.json"))
    before, after = s.get("before"), s.get("after")
    for label, x in (("before", before), ("after", after)):
        if not isinstance(x, dict) or not isinstance(x.get("requestsServed"), int) \
                or not isinstance(x.get("peakInFlight"), int):
            raise Refused(f"{name}.stub.json has no {label}.requestsServed and {label}.peakInFlight")
    if before["requestsServed"] != 0 or before["peakInFlight"] != 0:
        raise Refused(f"{name}: the stub's counters read {before} before the run, so the reset did not take")
    return {"requestsServed": after["requestsServed"] - before["requestsServed"], "peakInFlight": after["peakInFlight"]}


def participation(d: str, name: str, arm: str, tenant: str) -> dict:
    """Each gateway replica's share of the run's requests, from its own request counter before and after.

    A limit kept per replica passes when one replica takes all the traffic, so a pass counts only when every replica
    the arm runs took part.
    """
    m = read_json(os.path.join(d, "runs", name + ".gw-metrics.json"))
    before, after = m.get("before"), m.get("after")
    if not isinstance(before, dict) or not isinstance(after, dict):
        raise Refused(f"{name}.gw-metrics.json has no before and after")
    # A replica whose scrape failed is left out of a snapshot, and one missing from before would count its whole life.
    # So both snapshots must hold the same expected replicas, each with its request counter.
    if set(before) != set(after) or len(after) != REPLICAS[arm]:
        raise Refused(f"{name}.gw-metrics.json has replicas {sorted(before)} before and {sorted(after)} after, "
                      f"not the same {REPLICAS[arm]}")
    for label, snap in (("before", before), ("after", after)):
        for pod, series in snap.items():
            if not isinstance(series, dict) or not any(k.startswith("gpuaas_gateway_requests_total{") for k in series):
                raise Refused(f"{name}.gw-metrics.json: {pod} has no request counter {label} the run")
    needle = f'tenant="{tenant}"'

    def total(series: dict) -> float:
        return sum(v for k, v in series.items() if k.startswith("gpuaas_gateway_requests_total{") and needle in k)

    per = {pod: total(after[pod]) - total(before.get(pod, {})) for pod in after}
    n = sum(per.values())
    ok = len(per) == REPLICAS[arm] and n > 0 and all(v >= MIN_REPLICA_SHARE * n for v in per.values())
    return {"per_pod": per, "ok": ok}


def admission_envelope(rows: list[dict]) -> dict:
    """The largest excess of completed requests over the token bucket in any interval, and where it lies.

    A request was admitted somewhere between its send and its first byte, so the requests sent from the i-th
    completion to the j-th were all admitted between the i-th send and the latest first byte among them.
    A bucket of RL_BURST tokens filled at RL_RPM per minute admits at most RL_BURST plus the fill over that span; one
    more is allowed for a token that fills while the span's ends are rounded.
    """
    done = sorted((r["sent_unix_ms"], r["sent_unix_ms"] + max(r["ttfb_ms"], 0)) for r in rows
                  if r["outcome"] == "completed")
    rate = RL_RPM / 60 / 1000
    worst = {"excess": 0.0, "from_ms": None, "count": 0}
    for i in range(len(done)):
        hi = -math.inf
        for j in range(i, len(done)):
            hi = max(hi, done[j][1])
            excess = (j - i + 1) - (RL_BURST + rate * (hi - done[i][0]) + 1)
            if excess > worst["excess"]:
                worst = {"excess": round(excess, 3), "from_ms": done[i][0], "count": j - i + 1}
        if worst["excess"] > 0:
            # One interval over the bucket already fails the run; the rest would only cost time.
            break
    return worst


def score_capkill(d: str, rep: int) -> dict:
    name = f"capkill-tobe-r{rep}"
    rows, meta = load_run(d, name)
    ev = load_events(d, name, "capkill", meta)
    st = stub_stats(d, name)
    peak, served = st["peakInFlight"], st["requestsServed"]
    stop, back = ev["redis_stop"], ev["redis_back"]
    end = meta["start_unix_ms"] + meta["step_s"] * 1000
    completed = [r for r in rows if r["outcome"] == "completed"]
    # A stream admitted before the stop and still running after Redis answered again held its slot only through
    # renewal and reassertion, which is what this test exists to exercise.
    spanning = sum(1 for r in completed
                   if r["sent_unix_ms"] < stop["before_ms"] and r["sent_unix_ms"] + r["latency_ms"] > back["after_ms"])
    lost = sum(1 for r in rows if r.get("code") == LEASE_LOST_CODE)
    hold_end = back["before_ms"] + (LEASE_TTL_S - HOLD_SLACK_S) * 1000
    res = {"peak_in_flight": peak, "cap": CAP, "refusals": refusals(rows), "completed": len(completed),
           "stub_served": served, "spanning_streams": spanning, "lease_lost_cuts": lost}
    res.update(verdicts(peak <= CAP, spanning >= 1 and peak >= CAP_REACHED_MIN,
                        lost == 0 and abs(served - len(completed)) <= RL_AGREE
                        and window_completions(rows, hold_end, end) > 0,
                        f"{spanning} stream(s) spanned the outage and the peak was {peak}"))
    return res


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
    limited = sum(1 for r in rows if r["status"] == 429)
    env = admission_envelope(rows)
    part = participation(d, name, arm, TENANT["ratelimit"])
    res = {"admitted": served, "client_completed": completed, "bound": round(bound, 3), "ratio": round(served / bound, 3),
           "refused_429": limited, "envelope": env, "replicas": part}
    # The control's limit is per replica, so it need not refuse at all; its over-admission is what the test must see.
    res.update(verdicts(served <= math.floor(bound) + 1 and env["excess"] <= 0,
                        (limited > 0 or arm == "control") and part["ok"],
                        served >= RL_ADMIT_MIN * bound,
                        f"{limited} refused by the limit, replicas {part['per_pod']}"))
    if abs(served - completed) > RL_AGREE:
        res["inconclusive"] = f"the stub served {served} and the client completed {completed}"
    return res


def score_cap(d: str, arm: str, rep: int) -> dict:
    name = f"cap-{arm}-r{rep}"
    rows, _meta = load_run(d, name)
    st = stub_stats(d, name)
    peak, served = st["peakInFlight"], st["requestsServed"]
    completed = sum(1 for r in rows if r["outcome"] == "completed")
    limited = sum(1 for r in rows if r["status"] == 429 and r.get("code") == "inflight_limited")
    part = participation(d, name, arm, TENANT["cap"])
    res = {"peak_in_flight": peak, "cap": CAP, "completed": completed, "stub_served": served, "refused_429": limited,
           "replicas": part}
    # The control's limit is per replica, so its own refusals and peak are what the test must see over the cap.
    reached = peak >= CAP_REACHED_MIN and (limited > 0 or arm == "control")
    res.update(verdicts(peak <= CAP, reached and part["ok"], completed > 0 and abs(served - completed) <= RL_AGREE,
                        f"peak {peak}, {limited} refused by the cap, replicas {part['per_pod']}"))
    return res


# --- the run -------------------------------------------------------------------------------------------------------


def ramp_medians(path: str) -> tuple[str, dict]:
    """The median max sustained RPS per arm from another scored run of this study, and that run's name.

    It is read only to decide drill eligibility, and only from a run whose ramp was scored with every registered
    repetition, so an eligibility no ramp established cannot be borrowed.
    """
    res = read_json(path)
    if res.get("study") != STUDY:
        raise Refused(f"--ramp-score {path} is study {res.get('study')!r}, not {STUDY}")
    ramp = res.get("tests", {}).get("A_ramp", {})
    ms = ramp.get("max_sustained", {})
    # Only a finding about one drill or limit test leaves the ramp's medians standing.
    # Anything else, a ramp run or a finding about the whole run such as uncommitted code, voids them too, so the
    # entries are matched against what may stay rather than against what must go.
    drill = "|".join(t for t in TESTS if t != "ramp")
    keep = re.compile(rf"^((?:{drill})-[a-z]+-r[0-9]+|[B-H]_[a-z]+): ")
    bad = [r for r in res.get("refusals", []) + res.get("inconclusive", []) if not keep.match(r)]
    if res.get("reps") != REPS or bad or set(ms) != set(TESTS["ramp"]):
        raise Refused(f"--ramp-score {path} is not a valid run with {REPS} conclusive ramp repetitions per arm: "
                      f"{bad[:3]}")
    return res.get("run"), {a: v.get("median") for a, v in ms.items()}


def score(d: str, ramp_score: str | None = None) -> dict:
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
    if ramp_score is not None:
        source, medians = ramp_medians(ramp_score)
        out["drill_eligibility_from"] = {"run": source, "medians": medians}
    # An arm whose median max sustained RPS is under the registered floor has every drill verdict inconclusive, not
    # only a line in the list, so no verdict reads pass beside the reason it cannot be one.
    ineligible = {arm: f"{arm}'s median max sustained RPS is {m}, under {DRILL_MIN_MAX_SUSTAINED}, so a "
                       f"{DRILL_RATE}/s drill may be near overload"
                  for arm, m in ((a, medians.get(a)) for a in ("asis", "tobe"))
                  if m is None or m < DRILL_MIN_MAX_SUSTAINED}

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

    for tests, key in ((("podkill",), "B_podkill"), (("rolling",), "C_rolling"),
                       (("rediskill", "rediskillcap"), "D_rediskill"), (("redisfreeze", "redisfreezecap"), "F_redisfreeze")):
        res = {}
        for test in tests:
            res.update(drills(test, lambda arm, rep, test=test: score_drill(d, test, arm, rep)))
        out["tests"][key] = {"reps": res}
    out["tests"]["E_capkill"] = {"reps": drills("capkill", lambda arm, rep: score_capkill(d, rep))}
    for key, test in (("B_podkill", "podkill"), ("C_rolling", "rolling"), ("D_rediskill", "rediskill"),
                      ("E_capkill", "capkill"), ("F_redisfreeze", "redisfreeze")):
        for arm in TESTS[test]:
            if arm in ineligible:
                out["inconclusive"].append(f"{key}: {ineligible[arm]}")
    out["tests"]["G_ratelimit"] = {"reps": drills("ratelimit", lambda arm, rep: score_ratelimit(d, arm, rep))}
    out["tests"]["H_cap"] = {"reps": drills("cap", lambda arm, rep: score_cap(d, arm, rep))}

    def ok(test_key: str, arm: str) -> list[dict]:
        reps_ = out["tests"][test_key]["reps"]
        return [v for k, v in reps_.items() if k.split("-")[1] == arm and "refused" not in v and "inconclusive" not in v]

    def runs(test_key: str) -> int:
        return len({k.split("-")[0] for k in out["tests"][test_key]["reps"]})

    # B: failed requests and recovery time, lower is better.
    b = {}
    unrecovered = {arm: sum(1 for v in ok("B_podkill", arm) if not v["recovered_in_window"]) for arm in TESTS["podkill"]}
    for metric in ("failed", "recovery_s"):
        vals = {arm: [v[metric] for v in ok("B_podkill", arm) if v[metric] is not None] for arm in TESTS["podkill"]}
        b[metric] = compare("asis", "tobe", vals, False, f"pod kill {metric}")
        # A repetition still failing at the end of its window has no recovery time and a failed count cut by the
        # window, so neither is a number to rank; dropping it would compare the arms on their better repetitions.
        if any(unrecovered.values()):
            b[metric] = {"verdict": "inconclusive",
                         "why": f"pod kill {metric}: repetitions not recovered in the window {unrecovered}"}
        elif any(arm in ineligible for arm in TESTS["podkill"]):
            b[metric] = {"verdict": "inconclusive", "why": f"pod kill {metric}: {sorted(ineligible.values())}"}
    if any(unrecovered.values()):
        out["inconclusive"].append(f"B_podkill: repetitions not recovered in the window {unrecovered}")
    out["tests"]["B_podkill"].update({"comparison": b, "not_recovered_in_window": unrecovered})
    # C: zero-downtime is yes only on 0 errors in every registered repetition.
    c = {}
    for arm in TESTS["rolling"]:
        good = ok("C_rolling", arm)
        errs = [v["errors_after_warmup"] for v in good]
        if len(good) < REPS or arm in ineligible:
            c[arm] = {"zero_downtime": "inconclusive", "errors": errs}
        else:
            c[arm] = {"zero_downtime": "yes" if all(e == 0 for e in errs) else "no", "errors": errs}
    out["tests"]["C_rolling"]["verdict"] = c
    # D, E, F: a fail in any repetition fails the rule.
    for key, arm in (("D_rediskill", "tobe"), ("E_capkill", "tobe"), ("F_redisfreeze", "tobe")):
        good = ok(key, arm)
        # D and F run two tests each, one per admission gate, and every repetition of both must be conclusive.
        verdict = "inconclusive" if len(good) < REPS * runs(key) or arm in ineligible else (
            "pass" if all(v["pass"] for v in good) else "fail")
        # A safety violation fails the rule even in a repetition otherwise inconclusive, so failing open cannot hide
        # behind the low refusal share it causes (amendment 5).
        violated = sorted(k for k, v in out["tests"][key]["reps"].items()
                          if k.split("-")[1] == arm and "refused" not in v and v.get("safety_violation"))
        if violated:
            verdict = "fail"
            out["tests"][key]["safety_violations"] = violated
        out["tests"][key]["verdict"] = verdict
    # G and H: each arm passes or fails; the control must fail every repetition or the test is blind.
    for key in ("G_ratelimit", "H_cap"):
        verdict = {}
        for arm in ("asis", "tobe"):
            good = ok(key, arm)
            verdict[arm] = "inconclusive" if len(good) < REPS else ("pass" if all(v["pass"] for v in good) else "fail")
        # The control fails only when every repetition does: one it passes is one the test could not see.
        good = ok(key, "control")
        # The control is judged on safety alone: it must over-admit, while still serving, in every repetition.
        verdict["control"] = "inconclusive" if len(good) < REPS else (
            "fail" if not any(v["safety"] for v in good) else "passed in a repetition")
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
    if "drill_eligibility_from" in res:
        e = res["drill_eligibility_from"]
        lines.append(f"  drill eligibility from run {e['run']}: median max sustained RPS {json.dumps(e['medians'], sort_keys=True)}")
    for name, r in a["reps"].items():
        if "steps" not in r:
            continue
        lines.append(f"  {name}  gateway restarts during the run: {json.dumps(r.get('gateway_restarts', {}), sort_keys=True)}")
        for x in r.get("process_restarts", []):
            lines.append(f"    process restart: {x['pod']} between {x['after_ms']:.0f} and {x['before_ms']:.0f} ms "
                         f"(CPU counter {x['cpu_from']} -> {x['cpu_to']} s)")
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
    ramp_score = None
    if len(argv) == 4 and argv[2] == "--ramp-score":
        ramp_score = argv[3]
        argv = argv[:2]
    if len(argv) != 2 or not os.path.isdir(argv[1]):
        print(__doc__, file=sys.stderr)
        return 2
    try:
        res = score(argv[1], ramp_score)
    except Refused as e:
        print(f"REFUSED: {e}")
        return 1
    with open(os.path.join(argv[1], "score.json"), "w", encoding="utf-8") as f:
        json.dump(res, f, indent=2, sort_keys=True)
    sys.stdout.write(render(res))
    return 1 if res["refusals"] or res["inconclusive"] else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
