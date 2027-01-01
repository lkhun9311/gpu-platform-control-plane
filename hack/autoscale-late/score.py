#!/usr/bin/env python3
"""Scores the late-autoscaling study against its registration (issue 1125).

Usage: score.py start DIR              one start cell, as a line of starts.jsonl
       score.py calibration DIR OUT    the KV-cache use of one engine at the rate it holds
       score.py cell DIR PLAN          one cell of the plan
       score.py study RUN_DIR          every cell, every arm and one line per prediction

What nobody recorded is no result and never a zero: a count, an end or a state is used only when something in the recording shows it.
Exit 0 when a cell is a result or every prediction holds, 1 when a prediction does not hold, and 2 when something is no result.
The registration is docs/superpowers/specs/2026-12-26-late-autoscaling-design.md, and the numbers below are its numbers.
"""
import json
import os
import statistics
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path[:0] = [HERE, os.path.join(HERE, "..", "..", "experiments", "a10g-capacity", "kit")]
import analysis  # noqa: E402 -- found through the path set above
import cells  # noqa: E402
import phases  # noqa: E402

OBJECTIVE_MS = 2000
# The predictions' bounds.
ALIKE, COSTS, HELPS, STILL = 0.05, 1.20, 0.15, 0.30
TRIGGERS_ALIKE_S = 10
# What makes a cell a test of the question at all.
OVERLOADED, HOLDS = 0.20, 0.05
START_LIKE = (0.6, 1.5)
SPREAD = (0.35, 0.65)
GAP_S, LAG_MS, LAGGED = 5, 100, 0.01


class NoResult(Exception):
    pass


def read(d, name):
    try:
        with open(os.path.join(d, name), encoding="utf-8") as f:
            return f.read()
    except OSError as e:
        raise NoResult(f"{os.path.basename(d)}: {type(e).__name__}: {name}") from None


def lines(d, name):
    try:
        return [json.loads(x) for x in read(d, name).splitlines() if x]
    except ValueError as e:
        raise NoResult(f"{os.path.basename(d)}: {name}: {e}") from None


def recording(d, name):
    """A recording that was closed, since what followed the last line of a cut one is unknown."""
    rows = lines(d, name)
    if not rows or not rows[-1].get("end"):
        raise NoResult(f"{os.path.basename(os.path.normpath(d))}: {name} was cut, so what followed its last line is unknown")
    return rows


class Cell:
    """One recorded load with the engines that were there while it ran."""

    def __init__(self, d):
        self.dir, self.id = d, os.path.basename(os.path.normpath(d))
        self.head = json.loads(read(d, "cell.json"))
        self.contract = json.loads(read(d, "contract.json"))
        self.watch, self.client = recording(d, "watch.jsonl"), recording(d, "client.jsonl")
        try:
            self.meta, self.rows = analysis.read_stage(os.path.join(d, "load"))
        except (analysis.Refused, OSError, ValueError, KeyError) as e:
            raise NoResult(f"{self.id}: {e}") from None
        want = [f"{s['name']}:{s['rateRps']:g}:{s['durationS']:g}" for s in self.meta["segments"]]
        if ",".join(want) != self.head["segments"] or self.meta["seed"] != self.head["seed"]:
            raise NoResult(f"{self.id}: the load was {want} with seed {self.meta['seed']} and not what the cell asked for")
        self.origin = self.rows[0]["replayOriginUnixNanos"] / 1e9
        seg = {s["name"]: s for s in self.meta["segments"]}
        self.burst, self.burst_end = self.origin + seg["burst"]["startMs"] / 1e3, self.origin + seg["burst"]["endMs"] / 1e3
        self.end = self.origin + self.meta["segments"][-1]["endMs"] / 1e3
        self.engines()
        self.sender()
        # Asked of every engine, since one that answers wrongly is broken whether it was there before the burst or came for it.
        wrong = [(x["pod"], x["answer"]) for x in self.client if x.get("right") is False]
        if wrong:
            raise NoResult(f"{self.id}: engine {wrong[0][0]} answered {wrong[0][1]!r}, which is not the right answer")
        # The client asks again after a probe that failed, so an engine that never answered one leaves no line and not a wrong one.
        silent = set(self.first) - {x["pod"] for x in self.client if x.get("right")}
        if silent:
            raise NoResult(f"{self.id}: engine {min(silent)} never gave the right answer")

    def covered(self, times, what):
        at = [self.burst] + [t for t in times if self.burst < t < self.end] + [self.end]
        hole = max(b - a for a, b in zip(at, at[1:]))
        if hole > GAP_S:
            raise NoResult(f"{self.id}: {what} for {hole:.1f} s")

    def engines(self):
        seen = [w for w in self.watch if "error" not in w and not w.get("end")]
        self.covered([w["t"] for w in seen], "nobody read the cluster")
        self.pods = {}
        for w in seen:
            for name, p in w["pods"].items():
                q = self.pods.setdefault(name, {"scheduled": None, "ready": None, "deleted": None, "gone": None, "restarts": 0})
                q["restarts"] = max(q["restarts"], p["restarts"])
                q["scheduled"] = q["scheduled"] or p["scheduled"]
                q["ready"] = q["ready"] or p["ready"]
                if p["deleted"] and not q["deleted"]:
                    # deletionTimestamp is when the grace period ends, so the request came that much earlier.
                    q["deleted"] = phases.stamp(p["deleted"]) - (p["grace"] or 0)
            for name, q in self.pods.items():
                if name not in w["pods"] and q["gone"] is None:
                    q["gone"] = w["t"]
        self.seen = seen
        for name, q in self.pods.items():
            if q["restarts"]:
                raise NoResult(f"{self.id}: engine {name} restarted")
            if q["gone"] is not None and not q["deleted"]:
                raise NoResult(f"{self.id}: engine {name} went away and nobody saw it being removed")
        self.first = [n for n, q in self.pods.items() if q["ready"] and phases.stamp(q["ready"]) <= self.burst]
        self.added = [n for n in self.pods if n not in self.first]

    def sender(self):
        sent = [r for r in self.rows if analysis.nanos(r, "sendNanos") is not None]
        late = sum(analysis.nanos(r, "sendNanos") - analysis.nanos(r, "intendedNanos") > LAG_MS * 1e6 for r in sent)
        if len(sent) != len(self.rows) or late > LAGGED * len(self.rows):
            raise NoResult(f"{self.id}: {len(self.rows) - len(sent)} requests were never sent and {late} were sent late, so the load was not the one asked for")

    def requests(self):
        """The requests from the start of the burst on: how many, how many missed the objective, and how the streams that broke did.

        A stream that reached its end with the wrong tokens is a miss and no break, since nothing cut it.
        One the client gave up on while tokens were coming says when, and not who ended it, so it is kept apart.
        """
        n = missed = 0
        cut, refused, given_up, turned_away = [], [], [], []
        for r in self.rows:
            at = self.origin + r["scheduledOffsetMs"] / 1e3
            if at < self.burst:
                continue
            n += 1
            how, http, stream = analysis.classify(r, self.contract, analysis.output_tokens(self.contract))
            first = analysis.nanos(r, "firstContentNanos")
            # From the moment the request was due and not from its send, so a sender that fell behind cannot hide a wait.
            missed += how != "completed" or first is None or (first - analysis.nanos(r, "intendedNanos")) / 1e6 > OBJECTIVE_MS
            if how == "completed" or stream == "contract":
                continue
            if stream == "timeout":
                if http == "200" and first is not None:
                    # The client's timeout runs from the send, and a first token can come at any time in it.
                    sent = analysis.nanos(r, "sendNanos")
                    given_up.append(tuple((r["replayOriginUnixNanos"] + t) / 1e9 for t in (first, sent + self.contract["workload"]["request_timeout_s"] * 10**9)))
                continue
            # A request that was refused or lost its connection has no end of a stream, and the sender then writes only when it returned.
            at = r.get("endUnixNanos") or r.get("returnedUnixNanos")
            sent = analysis.nanos(r, "sendNanos")
            # Only the gateway answers 429, so no engine that left can be behind one.
            (cut if http == "200" else refused if http != "429" else turned_away).append((None if sent is None else (r["replayOriginUnixNanos"] + sent) / 1e9, at / 1e9 if at else None))
        return n, missed, cut, refused, given_up, turned_away

    def added_start(self):
        """The one engine that was added, and its start in phases."""
        if len(self.added) != 1:
            raise NoResult(f"{self.id}: {len(self.added)} engines were added and one was expected")
        name = self.added[0]
        right = [c["t"] for c in self.client if c.get("pod") == name and c.get("right")]
        if not right:
            raise NoResult(f"{self.id}: the added engine never gave the right answer")
        pod = json.loads(read(self.dir, f"pod-{name}.json"))
        events = json.loads(read(self.dir, f"events-{name}.json"))["items"]
        nodes = {}
        for w in self.seen:
            nodes.update(w["nodes"])
        image = next(c["image"] for c in pod["spec"]["containers"] if c["name"] == "server")
        try:
            made = phases.stamp(nodes[pod["spec"]["nodeName"]]["created"])
            out = phases.split(self.burst, pod, events, read(self.dir, f"log-{name}.txt"), image, right[0], made, stand_in=self.head["rehearsal"])
        except (phases.Unreadable, KeyError) as e:
            raise NoResult(f"{self.id}: the start of {name} cannot be split: {e}") from None
        return out

    def gpu_seconds(self):
        """The time engines held a GPU, from the start of the burst.

        The engine that is removed is charged until its Pod is gone, also past the end of the load, or a late scale-down would look free.
        That holds for the first engine too: two GPUs are held until either one leaves, so the sum does not depend on which one Kubernetes picks.
        """
        total = 0.0
        for name, q in self.pods.items():
            if not q["scheduled"]:
                continue
            begin = max(self.burst, phases.stamp(q["scheduled"]))
            stop = q["gone"] if q["gone"] is not None and q["deleted"] else self.end
            if self.head["arm"].startswith("fixed"):
                stop = self.end
            total += max(0.0, stop - begin)
        return total

    def counted(self, name, at, since=0.0):
        """The reading of an engine's counter closest to a moment, as (time, count), of those taken since another."""
        near = [(abs(c["t"] - at), c["t"], c["served"]) for c in self.client if c.get("pod") == name and "served" in c and c["t"] >= since]
        if not near or min(near)[0] > GAP_S:
            raise NoResult(f"{self.id}: nobody read the counter of engine {name} within {GAP_S} s of {at - self.burst:.1f} s after the burst began")
        return min(near)[1:]

    def served(self, name):
        """How many requests of the load one engine finished in the burst."""
        q = self.pods[name]
        ready = phases.stamp(q["ready"]) if q["ready"] else None
        # The Service sends nothing to an engine that is not Ready, so this zero is known and needs no counter.
        if ready is None or ready > self.burst_end:
            return 0
        if name in self.first:
            since, before = self.counted(name, self.burst)
        else:
            # A new engine counts from zero, and its first reading can already hold requests it served.
            since, before = 0.0, 0
        # One that left during the burst has no counter at the burst's end.
        at = self.burst_end if q["gone"] is None else min(self.burst_end, q["gone"])
        if q["deleted"]:
            # Its count is final when it was read to the end of its drain and was idle then, however long it then takes to go.
            # An earlier idle reading is not enough, because requests still arrive until every node has dropped its endpoint.
            # So readings that stop during the drain leave the count open.
            last = max((c for c in self.client if c.get("pod") == name and "served" in c and q["deleted"] <= c["t"] <= at), key=lambda c: c["t"], default=None)
            if last and last["t"] >= q["deleted"] + cells.DRAIN_S - GAP_S and last.get("running") == 0 and last.get("waiting") == 0:
                at = last["t"]
        until, after = self.counted(name, at, max(since, ready))
        if after < before:
            raise NoResult(f"{self.id}: the counter of engine {name} fell from {before:g} to {after:g}")
        # The client's own question is counted by the engine too, and it is not part of the load.
        asked = sum(c.get("pod") == name and "answer" in c and since < c["t"] <= until for c in self.client)
        return max(0, after - before - asked)

    def shares(self):
        """Each engine's share of the requests served in the burst, from its own counter."""
        got = {p: self.served(p) for p in self.pods}
        if not sum(got.values()):
            raise NoResult(f"{self.id}: no engine's counter grew in the burst, so there is nothing to share")
        return {p: g / sum(got.values()) for p, g in got.items()}


def score_cell(d, plan):
    c = Cell(d)
    want = next((x for x in plan["cells"] if x["id"] == c.id), None)
    if want is None or any(c.head.get(k) != want[k] for k in want):
        raise NoResult(f"{c.id}: the cell is not the one in the plan")
    if c.head["spec"] != cells.spec(want["arm"], plan["kv_target"]):
        raise NoResult(f"{c.id}: its scaling block is not the plan's")
    n, missed, cut, refused, given_up, turned_away = c.requests()
    out = {"id": c.id, "rep": want["rep"], "length": want["length"], "arm": want["arm"], "burst_s": want["burst_s"], "requests": n, "missed": missed,
           "missed_share": missed / n, "gpu_s": round(c.gpu_seconds(), 1), "cut": len(cut), "refused": len(refused) + len(turned_away), "rehearsal": c.head["rehearsal"]}
    lo = 2 if want["arm"] == "fixed-2" else 1
    if len(c.first) != lo:
        raise NoResult(f"{c.id}: {len(c.first)} engines were Ready when the burst began and the arm has {lo}")
    if want["arm"].startswith("fixed"):
        if c.added or any(q["deleted"] and q["deleted"] < c.end for q in c.pods.values()):
            raise NoResult(f"{c.id}: the engines of a fixed arm changed")
        if lo == 2 and not c.head["rehearsal"]:
            share = c.shares()
            if len(share) != 2 or not all(SPREAD[0] <= s <= SPREAD[1] for s in share.values()):
                raise NoResult(f"{c.id}: the two engines served {share}, so requests were not spread and a second engine is not what was measured")
        # Asked of each cell at once, because every further cell would be bought for a burst that tests nothing.
        if not c.head["rehearsal"] and (out["missed_share"] < OVERLOADED if lo == 1 else out["missed_share"] > HOLDS):
            raise NoResult(f"{c.id}: it missed {100 * out['missed_share']:.1f}%, so the burst was not one that two engines hold and one does not")
        return out
    s = c.added_start()
    out["start"] = s
    if not c.head["rehearsal"]:
        if s["kind"] != "disk":
            raise NoResult(f"{c.id}: the engine started as '{s['kind']}' and the cell is about an engine whose model is on the disk")
        if not START_LIKE[0] * plan["start_s"] <= s["start_s"] <= START_LIKE[1] * plan["start_s"]:
            raise NoResult(f"{c.id}: the engine took {s['start_s']:.0f} s and the bursts were sized for {plan['start_s']:.0f} s")
    removed = [q["deleted"] for q in c.pods.values() if q["deleted"]]
    # Without them "no stream ended after the removal" and the GPU time would be about a scale-down nobody saw.
    if not removed or any(q["deleted"] and q["gone"] is None for q in c.pods.values()):
        raise NoResult(f"{c.id}: nobody saw an engine being removed and gone")
    if len(removed) != 1:
        raise NoResult(f"{c.id}: {len(removed)} engines were removed and one scale-down was expected, so what followed cannot be laid to one of them")
    out["ready_after_burst"] = c.burst + s["start_s"] > c.burst_end
    out["removed_s"] = round(min(removed) - c.burst, 1)
    out["removed_in_burst"] = min(removed) < c.burst_end
    # Nothing recorded says which engine held a request of the load, so a cell can leave prediction 4 undecided and never refute it.
    # Only the drain check can, where every stream is known and the engine that stays accounts for its own.
    # One whose end nobody recorded is counted, since it cannot be shown to have come before.
    # One sent when the removed engine was already gone could not reach it, so what broke it was something else.
    gone = next(q["gone"] for q in c.pods.values() if q["deleted"])
    after = [sent for sent, ended in cut + refused if ended is None or ended >= min(removed) - phases.STAMP_S]
    out["broken_once_gone"] = sum(sent is not None and sent > gone + phases.STAMP_S for sent in after)
    out["broken_after_removal"] = len(after) - out["broken_once_gone"]
    out["undecided_after_removal"] = out["broken_after_removal"] + sum(first <= min(removed) <= until for first, until in given_up)
    out["served_by_added"] = round(sum(v for p, v in c.shares().items() if p in c.added), 3)
    # An engine under overload that does not answer the controller in time holds the replicas, which would be a cause of lateness of its own.
    said = [w for w in c.seen if w.get("active")]
    c.covered([w["t"] for w in said], "the controller did not say whether it read the signals")
    out["unread_share"] = round(statistics.mean(w["active"] != "SignalsRead" for w in said if c.burst <= w["t"] < c.end), 3)
    return out


def score_start(d):
    c = Cell(d)
    s = c.added_start()
    if not c.head["rehearsal"] and s["kind"] != c.head["kind"]:
        raise NoResult(f"{c.id}: the start was prepared as '{c.head['kind']}' and happened as '{s['kind']}'")
    return {"id": c.id, "rep": c.head["rep"], **s, "kind": c.head["kind"], "rehearsal": c.head["rehearsal"]}


def score_calibration(d):
    c = Cell(d)
    n, missed, *_ = c.requests()
    if len(c.first) != 1 or c.added:
        raise NoResult(f"calibration: {len(c.first)} and {len(c.added)} engines, and it is about one")
    kv = [x["kv"] for x in c.client if "kv" in x and c.burst <= x["t"] < c.burst_end]
    if len(kv) < 0.9 * (c.burst_end - c.burst):
        raise NoResult(f"calibration: {len(kv)} KV-cache readings in {c.burst_end - c.burst:.0f} s")
    if missed > 0.01 * n and not c.head["rehearsal"]:
        raise NoResult(f"calibration: one engine missed {missed} of {n} requests at the rate it held before, so the rates of this study are not its rates")
    return {"kv_usage": kv, "requests": n, "missed": missed, "kv_target": cells.kv_target(kv)}


# ---- the study ----

def drain(d):
    """What a scale-down did to streams of three lengths that were running on two engines when one was removed."""
    rows = json.loads(read(d, "long.json"))
    head = json.loads(read(d, "cell.json"))
    client = recording(d, "client.jsonl")
    watch = [w for w in recording(d, "watch.jsonl") if "pods" in w]
    asked = [phases.stamp(p["deleted"]) - (p["grace"] or 0) for w in watch for p in w["pods"].values() if p["deleted"]]
    if not asked:
        raise NoResult("drain: no engine was removed")
    at = min(asked)
    gone = next(n for w in watch for n, p in w["pods"].items() if p["deleted"])
    held = [c["running"] for c in client if c.get("pod") == gone and "running" in c and at - 3 <= c["t"] <= at + 1]
    if not held or max(held) < 2:
        raise NoResult(f"drain: the removed engine was seen with {held} running streams, so removing it tested nothing")
    # Judged by the stream's end and not by its chunks, since one chunk can carry several tokens.
    running = [r for r in rows if r["begun"] < at < r["ended"]]
    if len(running) < len(rows) / 2:
        raise NoResult(f"drain: only {len(running)} of {len(rows)} streams were running when the engine was removed")
    # What the engine that stays held at the removal and did not finish afterwards is the most streams that can have broken there.
    # No other request is sent in this check, so every stream above that number was cut on the engine that left.
    stays = [n for w in watch for n in w["pods"] if n != gone]
    if len(set(stays)) != 1:
        raise NoResult(f"drain: {sorted(set(stays))} stayed and one engine was expected to")
    seen = [c for c in client if c.get("pod") == stays[0]]
    # Both numbers from one reading, or a stream that finished between two of them would still be held against this engine.
    # A reading after the removal would miss a stream this engine had already dropped by then.
    base = [c for c in seen if {"running", "waiting", "finished"} <= c.keys() and at - 3 <= c["t"] <= at]
    if not base:
        raise NoResult("drain: nobody read what the engine that stays held at the removal")
    base = max(base, key=lambda c: c["t"])
    count = [(c["t"], c["finished"]) for c in seen if "finished" in c and c["t"] > base["t"]]
    # A stream without its first token by that reading can have reached this engine after it.
    # Its end would then be counted and its start not, which would hide a stream that broke here, so it is taken as one held here too.
    after = sum(r["first"] is None or r["first"] > base["t"] for r in rows)
    elsewhere = max(0, base["running"] + base["waiting"] + after - (count[-1][1] - base["finished"] if count else 0))
    # One that reached its end was not cut, however many tokens it had, and one its client stopped waiting for does not say who ended it.
    broken = [r for r in running if r["error"] or not r["done"]]
    given_up = [r for r in broken if "timed out" in (r["error"] or "")]
    cut = [r for r in broken if r not in given_up]
    # Without a first token before the removal it can have been on its way to either engine, or to none.
    early = [r for r in cut if r["ended"] - at < head["bound_s"]]
    # Without readings from the removal to the last cut, its count of finished streams says nothing about them.
    if early and (not count or count[-1][0] < max(r["ended"] for r in early)):
        raise NoResult("drain: the finished streams of the engine that stays were not read from the removal to the last cut")
    # A stream still running at the last reading has not finished yet, and the count would take it as one that broke here.
    last = max((c for c in seen if "finished" in c), key=lambda c: c["t"], default={})
    if early and (last.get("running"), last.get("waiting")) != (0, 0):
        raise NoResult("drain: the engine that stays was still at work when its finished streams were last read")
    # The bound and the client's clock agree to within two seconds, so a cut that close to it is early for nobody to say.
    placed = [r for r in early if r["ended"] - at < head["bound_s"] - 2 and r["first"] is not None and r["first"] <= at]
    blamed = max(0, len(placed) - int(elsewhere))
    return {"removed_at": at, "running": len(running), "cut": len(cut), "given_up": len(given_up), "blamed": blamed, "undecided": len(early) - blamed + len(given_up), "bound_s": head["bound_s"],
            "on_removed": max(held), "cut_after_s": sorted(round(r["ended"] - at, 1) for r in cut)}


def predictions(got, starts, plan, drained):
    by = {(c["length"], c["arm"], c["rep"]): c for c in got}
    reps = range(1, cells.REPS + 1)

    def med(length, arm, f):
        return statistics.median(f(by[length, arm, r], by[length, "fixed-1", r]) for r in reps)

    def less(c, f):
        return f["missed_share"] - c["missed_share"]

    def dearer(c, f):
        return c["gpu_s"] / f["gpu_s"]

    signals = ("queue", "queue-kv")
    pairs = [(n, a) for n in ("short", "equal") for a in signals]
    saved, cost = {p: med(*p, less) for p in pairs}, {p: med(*p, dearer) for p in pairs}
    # On both sides, since a scaled arm that misses more than the fixed one is not alike it either.
    yield (1, all(abs(s) <= ALIKE for s in saved.values()) and all(c >= COSTS for c in cost.values()),
           "a burst no longer than an engine's start: " + "; ".join(f"{n} {a}: misses {-100 * saved[n, a]:+.1f} points, GPU time x{cost[n, a]:.2f}" for n, a in pairs))
    long = {a: (med("long", a, less), statistics.median(by["long", a, r]["missed_share"] for r in reps)) for a in signals}
    yield (2, all(s >= HELPS and m >= STILL for s, m in long.values()),
           "a burst of three starts: " + "; ".join(f"{a}: misses {-100 * s:+.1f} points, {100 * m:.0f}% still missed" for a, (s, m) in long.items()))
    apart = {n: statistics.median(by[n, "queue-kv", r]["missed_share"] - by[n, "queue", r]["missed_share"] for r in reps) for n in cells.LENGTHS}
    trigger = {n: statistics.median(by[n, "queue-kv", r]["start"]["phases"]["trigger"][1] - by[n, "queue", r]["start"]["phases"]["trigger"][1] for r in reps)
               for n in cells.LENGTHS}
    yield (3, all(abs(v) <= ALIKE for v in apart.values()) and all(abs(v) <= TRIGGERS_ALIKE_S for v in trigger.values()),
           "KV-cache use beside the queue: " + "; ".join(f"{n}: misses {100 * apart[n]:+.1f} points, asked {trigger[n]:+.1f} s later" for n in cells.LENGTHS))
    scaled = [c for c in got if c["arm"] in signals]
    # A stream that outlasts the drain and the engine's own shutdown is cut, and the page says so instead of promising otherwise.
    # Nothing says whether the scale-down ended a stream its client gave up on, so with one of those "none" is not known.
    undecided = sum(c["undecided_after_removal"] for c in scaled) + drained["undecided"]
    yield (4, False if drained["blamed"] else None if undecided else True,
           f"{undecided} broken streams of the {len(scaled)} scaled cells and the drain check do not say what ended them; of {drained['running']} long streams, {drained['on_removed']:.0f} on the removed engine, {drained['cut']} were cut, after {drained['cut_after_s']} s, and {drained['blamed']} of them early and by the scale-down, "
           f"with a bound of {drained['bound_s']} s")
    kinds = {k: statistics.median(s["start_s"] for s in starts if s["kind"] == k) for k in cells.KINDS}
    # Only an image that was there already has no phase, and the wait for the node counts all the same.
    outside = statistics.median(sum(b - a for a, b in (s["phases"]["node"], s["phases"].get("image", (0, 0)))) for s in starts if s["kind"] == "node") / kinds["node"]
    yield (5, kinds["disk"] < kinds["download"] < kinds["node"] and outside >= 0.5,
           "starts: " + ", ".join(f"{k} {v:.0f} s" for k, v in kinds.items()) + f"; {100 * outside:.0f}% of a new node's is the node and the image")


def study(run):
    plan = json.loads(read(run, "plan.json"))
    if cells.REPS != 3 and "rehearsal=1" not in read(run, "provenance.txt").splitlines():
        raise NoResult(f"{cells.REPS} repetitions belong to the rehearsal")
    calibration, starts = json.loads(read(run, "calibration.json")), lines(run, "starts.jsonl")
    if plan != json.loads(json.dumps(cells.make_plan(calibration, starts))):
        raise NoResult("the plan does not follow from the calibration and the starts")
    print(f"an engine with its model on the disk was able to serve {plan['start_s']:.1f} s after the burst began (median of {plan['disk_starts_s']}); "
          f"bursts {plan['burst_s']}; KV-cache target {plan['kv_target']}%")
    for s in starts:
        print(phases.show(s))
    got, bad = [], []
    for c in plan["cells"]:
        try:
            r = score_cell(os.path.join(run, "cells", c["id"]), plan)
        except NoResult as e:
            bad.append(str(e))
            continue
        got.append(r)
        extra = "" if "start" not in r else (
            f", engine after {r['start']['start_s']:.0f} s ({'after' if r['ready_after_burst'] else 'in'} the burst), {100 * r['served_by_added']:.0f}% of the burst on it, "
            f"removed at {r['removed_s']} s{' in the burst' if r['removed_in_burst'] else ''}, "
            f"signals unread {100 * r['unread_share']:.0f}% of the time")
        print(f"{r['id']}: missed {r['missed']} of {r['requests']} ({100 * r['missed_share']:.1f}%), {r['gpu_s']:.0f} GPU seconds, {r['cut']} cut, {r['refused']} refused{extra}")
    if bad:
        for b in bad:
            print(f"no result: {b}")
        return 2
    for n in cells.LENGTHS:
        for a in cells.ARMS:
            mine = [c for c in got if (c["length"], c["arm"]) == (n, a)]
            m = sorted(c["missed_share"] for c in mine)
            print(f"{n} ({plan['burst_s'][n]} s) {a}: missed {100 * statistics.median(m):.1f}% ({100 * m[0]:.1f} to {100 * m[-1]:.1f}), "
                  f"{statistics.median(c['gpu_s'] for c in mine):.0f} GPU seconds")
    rehearsal = any(c["rehearsal"] for c in got)
    code = 0
    for n, holds, text in predictions(got, starts, plan, drain(os.path.join(run, "drain"))):
        print(f"prediction {n}: {'no result' if holds is None else 'holds' if holds else 'REFUTED'}: {text}")
        # A refutation stands whatever else is not known, and "holds" needs every prediction decided.
        code = 1 if holds is False else code or (2 if holds is None else 0)
    if rehearsal:
        print("REHEARSAL: none of this is a result")
    # A crash exits with 1 as a refutation does, so the runner looks for this line before it believes a 1.
    print("scored to the end")
    return code


def main(argv):
    try:
        if argv[1:2] == ["start"] and len(argv) == 3:
            print(json.dumps(score_start(argv[2])))
        elif argv[1:2] == ["calibration"] and len(argv) == 4:
            got = score_calibration(argv[2])
            with open(argv[3], "x", encoding="utf-8") as f:
                json.dump(got, f)
        elif argv[1:2] == ["cell"] and len(argv) == 4:
            with open(argv[3], encoding="utf-8") as f:
                print(json.dumps(score_cell(argv[2], json.load(f))))
        elif argv[1:2] == ["study"] and len(argv) == 3:
            return study(argv[2])
        else:
            raise SystemExit(__doc__)
    except NoResult as e:
        print(f"no result: {e}")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
