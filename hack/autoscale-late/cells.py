#!/usr/bin/env python3
"""The cells of the late-autoscaling study, their order, their bursts, what is expected of them and the time they take (issue 1125).

Usage: cells.py time START_S                 the expected seconds of the starts and of the cells when an engine starts in START_S
       cells.py plan CALIBRATION STARTS OUT  writes the plan every cell follows, from the two measurements made before the first cell
       cells.py next PLAN CELLS_DIR          the next cell as one JSON line, or {"done": true}
       cells.py starts                       the start cells in order, one per line: REPETITION KIND
       cells.py spec ARM KV_TARGET           the scaling block of an arm as JSON
       cells.py rendered DEPLOYMENT 0|1      refuses an engine this cluster's operator renders without what the study rests on
       cells.py predict START_S              what the simulation below expects of each arm and burst

The thresholds and the burst lengths are not arguments anywhere.
They follow from the calibration and the starts by the rules in this file, and `plan` refuses to replace a plan that exists.
"""
import json
import math
import os
import statistics
import sys

# One A10G held 7 requests a second and not 8, and served 8.2 while overloaded (results/2026-12-26-observe-eks).
# So one engine cannot hold the burst and two can: each gets 6, a rate one engine held.
BASE_RPS, BURST_RPS, HELD_RPS = 2, 12, 7
LEAD_S, TAIL_S = 30, 240
# Only the kind rehearsal sets this, and the session and the scorer refuse it in a paid run.
REPS = int(os.environ.get("LATE_REHEARSAL_REPS") or 3)
ARMS = ["fixed-1", "fixed-2", "queue", "queue-kv"]
# In measured start times of an engine whose model is on the node's disk: shorter, about equal and longer.
LENGTHS = {"short": 0.5, "equal": 1.0, "long": 3.0}
# The kinds of start, and a different one first in each repetition.
KINDS = ["disk", "download", "node"]
START_ORDER = [["node", "disk", "download"], ["download", "node", "disk"], ["disk", "download", "node"]]
# A start cell's burst only has to make the queue ask for an engine.
START_BURST_S, START_TAIL_S = 40, 60
# A Latin square and a half: no arm keeps its place, so a drift of the session does not favour one.
ARM_ORDER = [[0, 1, 2, 3], [3, 2, 1, 0], [1, 3, 0, 2]]
LENGTH_ORDER = [["short", "long", "equal"], ["equal", "short", "long"], ["long", "equal", "short"]]
QUEUE_TARGET, COOLDOWN_S, DRAIN_S = 2, 60, 60
# What the operator gives a vLLM engine to finish its streams after the drain.
SHUTDOWN_S = 25
SEED = 11250
# The seconds a cell takes beside its trace: the switch of the arm, an idle engine and the copies.
OVERHEAD_S = 75


def spec(arm, kv_target):
    """Every arm is the same autoscaled engine with other bounds, so no switch of arms changes a Pod's template or restarts an engine."""
    lo, hi = {"fixed-1": (1, 1), "fixed-2": (2, 2), "queue": (1, 2), "queue-kv": (1, 2)}[arm]
    # A KV-cache target of 100 cannot be exceeded, so the queue decides alone.
    return {"minReplicas": lo, "maxReplicas": hi, "targetWaitingPerReplica": QUEUE_TARGET,
            "targetKVCacheUsagePercent": kv_target if arm == "queue-kv" else 100,
            "scaleUpCooldown": "0s", "scaleDownCooldown": f"{COOLDOWN_S}s", "drainSeconds": DRAIN_S}


def lengths(start_s):
    """The burst lengths in whole multiples of 5 s."""
    return {name: 5 * round(share * start_s / 5) for name, share in LENGTHS.items()}


def kv_target(usage):
    """The KV-cache use that 90% of the readings stayed under while one engine held its rate, in whole percent.

    An engine that needs more than this is at the edge of what one engine holds, which is when a second one is due.
    """
    ranked = sorted(usage)
    return max(1, math.ceil(100 * ranked[math.ceil(0.9 * len(ranked)) - 1]))


def cells(burst):
    out = []
    for rep in range(REPS):
        for n, length in enumerate(LENGTH_ORDER[rep]):
            order = ARM_ORDER[(rep + n) % len(ARM_ORDER)]
            for a in order:
                # The arms of one repetition and length replay the same arrivals, so their misses differ by the arm alone.
                seed = SEED + 10 * rep + list(LENGTHS).index(length)
                out.append({"id": f"r{rep + 1}-{length}-{ARMS[a]}", "rep": rep + 1, "length": length, "arm": ARMS[a], "burst_s": burst[length], "seed": seed,
                            "segments": f"base:{BASE_RPS}:{LEAD_S},burst:{BURST_RPS}:{burst[length]},tail:{BASE_RPS}:{TAIL_S}"})
    return out


def seconds(start_s):
    """Expected seconds: the starts, each with its settling, and the cells."""
    settle = COOLDOWN_S + DRAIN_S + 30
    # A download adds the 38 s it took on EKS, and a new node its launch and the 256 s its image took.
    extra = {"disk": 0, "download": 40, "node": 90 + 256 + 40 + 120}
    starts = REPS * sum(LEAD_S + start_s + e + settle + OVERHEAD_S for e in extra.values())
    # A fixed arm of two engines first waits for the second one.
    waits = sum(start_s for c in cells(lengths(start_s)) if c["arm"] == "fixed-2")
    return math.ceil(starts), math.ceil(waits + sum(LEAD_S + c["burst_s"] + TAIL_S + OVERHEAD_S for c in cells(lengths(start_s))))


# ---- the simulation the predictions come from ----

SLOTS, OUT_TOKENS = 64, 128
# Tokens a second of one engine, and the most one stream gets: 8.2 requests a second when full and about 4 s a request when not.
ENGINE_TPS, STREAM_TPS = 8.2 * OUT_TOKENS, 32
KV_PER_REQUEST = 0.093 / 63
TIMEOUT_S, OBJECTIVE_S = 60, 2


def simulate(arm, burst_s, start_s, target=5, tail_s=TAIL_S, rates=(BASE_RPS, BURST_RPS)):
    """One cell with evenly spaced arrivals alternating over the engines that are Ready; no noise, so it says what to expect and proves nothing."""
    dt, end = 0.1, burst_s + tail_s
    lo, hi = {"fixed-1": (1, 1), "fixed-2": (2, 2)}.get(arm, (1, 2))
    engines = [{"up": -1e9, "gone": None, "wait": [], "run": []} for _ in range(lo)]
    t, due, turn, total, missed, quiet, last, read_at, peak = 0.0, 0.0, 0, 0, 0, None, -1e9, 0.0, 0
    gives_back = None
    while t < end or any(e["wait"] or e["run"] for e in engines):
        ready = [e for e in engines if e["up"] <= t and e["gone"] is None]
        while due <= t and due < end:
            ready[turn % len(ready)]["wait"].append(due)
            turn, total = turn + 1, total + 1
            due += 1 / (rates[1] if due < burst_s else rates[0])
        for e in engines:
            if e["up"] > t:
                continue
            missed += sum(t - a > TIMEOUT_S for a in e["wait"])
            e["wait"] = [a for a in e["wait"] if t - a <= TIMEOUT_S]
            while e["wait"] and len(e["run"]) < SLOTS:
                missed += t - e["wait"].pop(0) > OBJECTIVE_S
                e["run"].append(OUT_TOKENS)
            speed = min(STREAM_TPS, ENGINE_TPS / max(1, len(e["run"]))) * dt
            e["run"] = [left - speed for left in e["run"] if left > speed]
        peak = max(peak, max(len(e["wait"]) for e in engines))
        if lo != hi and t >= read_at:
            read_at += 5
            want = max(math.ceil(sum(len(e["wait"]) for e in ready) / QUEUE_TARGET),
                       math.ceil(sum(len(e["run"]) for e in ready) * KV_PER_REQUEST * 100 / target) if arm == "queue-kv" else 0, 1)
            now = sum(e["gone"] is None for e in engines)
            if want > now and now < hi:
                engines.append({"up": t + start_s, "gone": None, "wait": [], "run": []})
                last, quiet = t, None
            elif want < now and len(ready) == now:
                quiet = t if quiet is None else quiet
                if t - quiet >= COOLDOWN_S and t - last >= COOLDOWN_S:
                    engines[-1]["gone"], last, quiet = t, t, None
                    gives_back = t if gives_back is None else gives_back
            else:
                quiet = None
        t += dt
    held = sum((e["gone"] + DRAIN_S if e["gone"] is not None else max(end, e["up"])) - max(e["up"] - start_s, 0) for e in engines)
    return {"missed": missed / total, "gpu_s": held, "queue_peak": peak, "gives_back_at": gives_back}


# ---- the plan ----

def make_plan(calibration, starts):
    disk = [s["start_s"] for s in starts if s["kind"] == "disk"]
    if sorted((s["rep"], s["kind"]) for s in starts) != sorted((r + 1, k) for r in range(REPS) for k in KINDS):
        raise SystemExit("cells: the starts are not every kind in every repetition, so no burst length follows from them")
    start_s = statistics.median(disk)
    burst = lengths(start_s)
    return {"start_s": start_s, "disk_starts_s": disk, "kv_target": kv_target(calibration["kv_usage"]), "burst_s": burst, "cells": cells(burst)}


def rendered(deployment, rehearsal):
    """Why the engine the operator rendered is not the one the study is about, or None."""
    pod = deployment["spec"]["template"]["spec"]
    c = pod["containers"][0]
    if ((c.get("lifecycle") or {}).get("preStop") or {}).get("sleep", {}).get("seconds") != DRAIN_S:
        return f"the engine does not drain for {DRAIN_S} s"
    if rehearsal:
        # A stand-in is rendered as a generic server, which has neither of the engine's own settings.
        return None
    if f"--shutdown-timeout={SHUTDOWN_S}" not in c["args"]:
        return "the operator in this cluster lets a removed engine abort its streams, so it is older than this study"
    if not any((v.get("hostPath") or {}).get("path", "").startswith("/var/lib/gpuaas/hf-cache/") for v in pod.get("volumes", [])):
        return "the engine's weights would not stay on the node"
    return None


def main(argv):
    cmd, args = argv[1], argv[2:]
    if cmd == "time":
        print(*seconds(float(args[0])))
    elif cmd == "starts":
        for r, kinds in enumerate(START_ORDER[:REPS]):
            for k in kinds:
                print(r + 1, k)
    elif cmd == "spec":
        print(json.dumps(spec(args[0], int(args[1]))))
    elif cmd == "plan":
        with open(args[0], encoding="utf-8") as f:
            calibration = json.load(f)
        with open(args[1], encoding="utf-8") as f:
            starts = [json.loads(x) for x in f if x.strip()]
        # "x" refuses a plan that exists, because one made again after a cell would be a threshold chosen afterwards.
        with open(args[2], "x", encoding="utf-8") as f:
            json.dump(make_plan(calibration, starts), f, indent=1)
    elif cmd == "next":
        with open(args[0], encoding="utf-8") as f:
            plan = json.load(f)
        left = [c for c in plan["cells"] if not os.path.exists(os.path.join(args[1], c["id"]))]
        print(json.dumps(left[0] if left else {"done": True}))
    elif cmd == "rendered":
        with open(args[0], encoding="utf-8") as f:
            why = rendered(json.load(f), args[1] == "1")
        if why:
            raise SystemExit(why)
    elif cmd == "predict":
        for name, burst_s in lengths(float(args[0])).items():
            for arm in ARMS:
                r = simulate(arm, burst_s, float(args[0]))
                back = "" if r["gives_back_at"] is None else f", gives an engine back at {r['gives_back_at']:.0f} s"
                print(f"{name} {burst_s} s {arm}: missed {r['missed']:.2f}, GPU seconds {r['gpu_s']:.0f}{back}")
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit(__doc__)
    main(sys.argv)
