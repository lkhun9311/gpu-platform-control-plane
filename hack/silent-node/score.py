#!/usr/bin/env python3
"""Scores the silent node rehearsal: what an engine's wait on a frozen node costs, and whether the promises about it hold.

Each case directory holds rep.json (what the runner did and when), load.jsonl (load.py), and the watch streams pods.jsonl,
nodes.jsonl and infd.jsonl (watch.py).
Every time is from this one host's clock, which the kind nodes share.

A case is NO RESULT when its evidence is missing, cut short, or does not show the situation the case is about.
Only a case with a result can PASS or FAIL.
The rehearsal PASSes when every registered case does; one case without a result leaves the rehearsal without one.

Usage: score.py DIR [--json OUT]   exit 0 PASS, 1 FAIL, 2 NO RESULT
       score.py --cases            the registered cases for the runner, one line each: name replicas limit freeze_s frozen
"""

import argparse
import json
import math
import os
import sys

# Kubernetes' own wait, which an engine without the field gets.
DEFAULT_LIMIT_S = 300
# expect: "stay" is a silence shorter than the limit, "move" a longer one, "held" one in which most nodes are silent.
# marked: whether the case is only about the wait when Kubernetes marked the frozen node for eviction.
# Kubernetes marks a node 40 to 60 s after it froze: 50 s of silence, counted from a report up to 10 s old, looked at every 5 s.
# So 30 s ends before the mark, 80 s ends after the mark and at least 20 s before a wait of 60 s is over, and 200 s outlasts both and an engine's start.
CASES = {
    "short-1": {"replicas": 1, "limit": 60, "freeze": 30, "frozen": 1, "expect": "stay", "marked": False},
    "short-2": {"replicas": 2, "limit": 60, "freeze": 30, "frozen": 1, "expect": "stay", "marked": False},
    "under-1": {"replicas": 1, "limit": 60, "freeze": 80, "frozen": 1, "expect": "stay", "marked": True},
    "under-2": {"replicas": 2, "limit": 60, "freeze": 80, "frozen": 1, "expect": "stay", "marked": True},
    "over-1": {"replicas": 1, "limit": 60, "freeze": 200, "frozen": 1, "expect": "move", "marked": True},
    "over-2": {"replicas": 2, "limit": 60, "freeze": 200, "frozen": 1, "expect": "move", "marked": True},
    "most-3": {"replicas": 3, "limit": 60, "freeze": 200, "frozen": 3, "expect": "held", "marked": False},
    "default-1": {"replicas": 1, "limit": 0, "freeze": 430, "frozen": 1, "expect": "move", "marked": True},
}
START_S = 20.0
# The startup probe asks every 10 s and readiness every 5 s; the rest is the time to make, place and start a Pod.
READY_SLACK_S = 30.0
MOVE_SLACK_S = 10.0
# A receipt time is late by the watch's delay, so an eviction can seem this much early.
EARLY_S = 3.0
STEADY_S = 20.0
AFTER_S = 80.0
# The longest silence after which a node may still not read as not Ready.
NOTICE_S = 65.0
# load.py asks a returned engine once a second and waits up to 5 s for it.
DIRECT_GAP_S = 8.0
STREAMS = {"pods": "pod", "nodes": "node", "infd": "infd"}


class NoResult(Exception):
    pass


def need(ok, why):
    if not ok:
        raise NoResult(why)


def read(path):
    try:
        with open(path, encoding="utf-8") as f:
            rows = [json.loads(line) for line in f if line.strip()]
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)} cannot be read: {e}") from e
    need(rows and all(isinstance(r, dict) for r in rows), f"{os.path.basename(path)} is empty or holds something else than objects")
    return rows


def number(x):
    return isinstance(x, (int, float)) and not isinstance(x, bool) and math.isfinite(x)


def read_rep(path, name, case):
    try:
        with open(os.path.join(path, "rep.json"), encoding="utf-8") as f:
            rep = json.load(f)
    except (OSError, ValueError) as e:
        raise NoResult(f"rep.json cannot be read: {e}") from e
    need(isinstance(rep, dict) and rep.get("case") == name, "rep.json is of another case")
    times = [rep.get(k) for k in ("steady_begin", "freeze_begin", "freeze_end", "return_begin", "return_end", "window_end")]
    need(all(number(t) for t in times) and times == sorted(times), "rep.json lacks a time or has them out of order")
    need(rep["freeze_begin"] - rep["steady_begin"] >= STEADY_S - 1, "the time before the freeze is too short")
    need(rep["window_end"] - rep["return_end"] >= AFTER_S - 1, "the time after the return is too short")
    # Measured from both ends, so neither a slow pause nor a slow return makes the silence another length than the case's.
    need(case["freeze"] - 1 <= rep["return_begin"] - rep["freeze_end"] and rep["return_end"] - rep["freeze_begin"] <= case["freeze"] + 10,
         "the nodes were not frozen for the length of the case")
    need(rep.get("limit") == case["limit"], "the deployment had another limit than the case")
    frozen, engines = rep.get("frozen"), rep.get("engines")
    need(isinstance(frozen, list) and len(set(frozen)) == case["frozen"], "another number of nodes was frozen")
    need(rep.get("paused") is True and rep.get("resumed") is True, "no proof that the nodes were frozen and came back")
    need(isinstance(engines, list) and len({e["uid"] for e in engines}) == case["replicas"] == len({e["node"] for e in engines}),
         "the engines before the freeze are not one on each node")
    need(set(frozen) <= {e["node"] for e in engines}, "a frozen node held no engine")
    need(rep.get("operator_node") and rep.get("client_node") and not {rep["operator_node"], rep["client_node"]} & set(frozen),
         "the operator or the load client was on a frozen node, or nobody recorded where they were")
    return rep


def read_stream(path, stem, begin, end):
    kind = STREAMS[stem]
    rows = read(os.path.join(path, stem + ".jsonl"))
    marks = [r for r in rows if r.get("watch") == kind]
    need(not any("error" in r for r in marks), f"the {kind} watch broke")
    need(any(r.get("start", math.inf) <= begin for r in marks) and any(r.get("end", 0) >= end for r in marks),
         f"the {kind} watch does not cover the case")
    events = [r for r in rows if "t" in r]
    need(any(r["t"] <= begin for r in events), f"the {kind} watch had seen nothing when the case began")
    return events


def read_load(path, rep):
    rows = read(os.path.join(path, "load.jsonl"))
    reqs = sorted((r for r in rows if "seq" in r), key=lambda r: r["seq"])
    last = rows[-1]
    need("start" in rows[0] and "scheduled" in last, "the load was cut short")
    need(last.get("scheduled") == last.get("records") == len(reqs) and [r["seq"] for r in reqs] == list(range(len(reqs))) and reqs,
         "requests are missing from the load's record")
    interval = rows[0]["interval_s"]
    gaps = [b["sent"] - a["sent"] for a, b in zip(reqs, reqs[1:], strict=False)]
    need(reqs[0]["sent"] <= rep["steady_begin"] and reqs[-1]["sent"] >= rep["window_end"] - 2 * interval and max(gaps, default=0) <= interval + 2,
         "the load does not cover the case")
    steady = [r for r in reqs if rep["steady_begin"] <= r["sent"] and r["end"] < rep["freeze_begin"]]
    need(len(steady) >= STEADY_S / interval / 2 and not any(r["error"] for r in steady), "requests already failed before the freeze")
    asked = {}
    for r in rows:
        if "direct" in r and rep["return_end"] <= r["sent"] < rep["window_end"]:
            asked.setdefault(r["direct"], []).append(r["sent"])
    need(set(asked) == {e["name"] for e in rep["engines"] if e["node"] in rep["frozen"]}, "a returned engine was not asked at its own address")
    # One that nobody asked any more could still be answering, so the questions have to go on until the case ends.
    for sent in asked.values():
        times = [rep["return_end"], *sorted(sent), rep["window_end"]]
        need(max(b - a for a, b in zip(times, times[1:], strict=False)) <= DIRECT_GAP_S, "a returned engine was not asked at its own address until the case ended")
    return reqs, [r for r in rows if "direct" in r]


def latest(events, t):
    """The last event of each object up to t, without the objects deleted by then."""
    state = {}
    for r in events:
        if r["t"] <= t:
            state[r["uid"]] = r
    return {u: r for u, r in state.items() if r["type"] != "DELETED"}


def serving(events, t):
    return sum(1 for r in latest(events, t).values() if r["ready"] and not r["deleting"])


def without_ready(events, begin, end):
    """Seconds in [begin, end] in which no Pod read as a Ready engine."""
    marks = [begin] + sorted(r["t"] for r in events if begin < r["t"] < end) + [end]
    return sum(b - a for a, b in zip(marks, marks[1:], strict=False) if serving(events, a) == 0)


def score_case(path, name):
    case = CASES[name]
    rep = read_rep(path, name, case)
    begin, end, froze, back = rep["steady_begin"], rep["window_end"], rep["freeze_begin"], rep["return_end"]
    pods, nodes, infd = (read_stream(path, s, begin, end) for s in STREAMS)
    reqs, directs = read_load(path, rep)
    frozen = set(rep["frozen"])

    need({n["name"] for n in latest(nodes, begin).values()} >= frozen, "a frozen node is not in the node watch")
    during = [r for r in nodes if froze <= r["t"] <= end]
    need(not any(r["name"] not in frozen and r["ready"] != "True" for r in during), "a node nobody froze stopped being Ready")
    if case["freeze"] >= NOTICE_S:
        need({r["name"] for r in during if r["ready"] != "True"} == frozen, "Kubernetes never noticed a frozen node")
    marked = {}
    for r in during:
        # As the nodes come back one by one Kubernetes may mark the last of them for a moment, which says nothing about the silence.
        if r["marked"] and r["t"] <= rep["return_begin"]:
            marked.setdefault(r["name"], r["t"])
    if case["marked"]:
        need(set(marked) == frozen, "Kubernetes never marked a frozen node for eviction, so no wait was measured")
    # A node that was deleted is not among the last ones seen, and it did not come back either.
    well = {n["name"] for n in latest(nodes, end).values() if n["ready"] == "True" and not n["marked"]}
    need(frozen <= well, "a frozen node did not come back")

    before = {e["uid"]: e for e in rep["engines"]}
    need(set(latest(pods, froze)) == set(before) and serving(pods, froze) == case["replicas"], "the engines at the freeze are not the ones recorded")
    window = [r for r in pods if froze <= r["t"] <= end]
    started = {r["uid"] for r in window} - set(before)
    evicted, gone = {}, set()
    for r in window:
        if r["uid"] in before and r["deleting"] and r["evicted"]:
            evicted.setdefault(r["uid"], r["t"])
        elif r["uid"] in before and (r["deleting"] or r["type"] == "DELETED"):
            gone.add(r["uid"])
    names = {before[u]["name"] for u in evicted}
    said = {r["reason"] for r in infd if froze <= r["t"] <= end and r["reason"]}

    inside = [r for r in reqs if froze <= r["sent"] < end]
    answered = [froze] + [r["sent"] for r in inside if not r["error"]] + [end]
    old = [r["end"] for r in directs if r["direct"] in names and r["answered"] and back <= r["sent"] < end]
    stale = [r for r in inside if r["engine"] in names and r["sent"] >= back]
    out = {
        "requests": len(inside), "failed": sum(1 for r in inside if r["error"]),
        "longest_without_answer_s": round(max(b - a for a, b in zip(answered, answered[1:], strict=False)), 1),
        "without_ready_engine_s": round(without_ready(pods, froze, end), 1),
        "engines_started": len(started), "engines_moved": len(evicted), "nodes_marked": len(marked),
        # How long a moved engine still answered at its own address once its node was back.
        "returned_engine_answered_s": round(max(old) - back, 1) if old else 0.0, "stale_answers": len(stale),
        "status": sorted(said),
    }

    wrong = []

    def check(ok, what):
        if not ok:
            wrong.append(what)

    check(not gone - set(evicted), "an engine was removed by something other than the eviction")
    check(serving(pods, end) == case["replicas"] == len(latest(pods, end)), "the deployment did not end with one engine for each replica")
    check(not stale, "a moved engine answered clients again after its node came back")
    check(not old or max(old) < end - 10, "a moved engine was still answering beside its replacement when the case ended")
    if case["expect"] == "stay":
        check(not evicted and not started, "an engine was moved although its node came back within the limit")
        if case["marked"]:
            check("WaitingForNode" in said, "the status never said that an engine was waiting")
    elif case["expect"] == "move":
        limit = case["limit"] or DEFAULT_LIMIT_S
        lost = {u for u, e in before.items() if e["node"] in frozen}
        check(set(evicted) == lost, "not exactly the engines of the frozen nodes were moved")
        waits = [t - marked[before[u]["node"]] for u, t in evicted.items() if before[u]["node"] in marked]
        out["waited_s"] = [round(w, 1) for w in waits]
        check(all(limit - EARLY_S <= w <= limit + MOVE_SLACK_S for w in waits), "an engine did not wait for the limit")
        full = next((t for t in sorted(r["t"] for r in window) if evicted and t > max(evicted.values()) and serving(pods, t) == case["replicas"]), None)
        out["replaced_after_mark_s"] = None if full is None else round(full - min(marked.values()), 1)
        check(full is not None and full - min(marked.values()) <= limit + MOVE_SLACK_S + START_S + READY_SLACK_S,
              "the replacement was not Ready within the limit and its start time")
        check({"WaitingForNode", "EngineMoved"} <= said, "the status did not say that the engine waited and was moved")
    else:
        unmarked = frozen - set(marked)
        check(unmarked, "Kubernetes marked every frozen node for eviction and so held nothing back")
        check(not any(before[u]["node"] in unmarked for u in evicted), "an engine was moved from a node that was not marked")
        check("EvictionNotStarted" in said, "the status never said that the eviction was held back")
    return out, wrong


def score(root):
    results = {}
    for name in CASES:
        try:
            need(os.path.isdir(os.path.join(root, name)), "the case was not run")
            out, wrong = score_case(os.path.join(root, name), name)
            results[name] = {"result": "FAIL" if wrong else "PASS", "why": wrong, **out}
        except NoResult as e:
            results[name] = {"result": "NO RESULT", "why": [str(e)]}
        except (KeyError, TypeError, ValueError, AttributeError) as e:
            # A record of another shape than the runner writes proves nothing, and must not stop the other cases.
            results[name] = {"result": "NO RESULT", "why": [f"a record is malformed: {type(e).__name__}: {e}"]}
    kinds = {r["result"] for r in results.values()}
    verdict = "NO RESULT" if "NO RESULT" in kinds else "FAIL" if "FAIL" in kinds else "PASS"
    return {"verdict": verdict, "cases": results}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("dir", nargs="?")
    p.add_argument("--json")
    p.add_argument("--cases", action="store_true")
    a = p.parse_args()
    if a.cases:
        for name, c in CASES.items():
            print(name, c["replicas"], c["limit"], c["freeze"], c["frozen"])
        return 0
    if not a.dir:
        p.error("name the rehearsal's directory")
    got = score(a.dir)
    if a.json:
        with open(a.json, "w", encoding="utf-8") as f:
            json.dump(got, f, indent=1, sort_keys=True)
            f.write("\n")
    print(got["verdict"])
    for name, r in got["cases"].items():
        print(f"{name}: {r['result']}" + "".join(f"\n  {w}" for w in r["why"]))
        print("".join(f"  {k}={v}" for k, v in r.items() if k not in ("result", "why")))
    return {"PASS": 0, "FAIL": 1, "NO RESULT": 2}[got["verdict"]]


if __name__ == "__main__":
    sys.exit(main())
