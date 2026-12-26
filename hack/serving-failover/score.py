#!/usr/bin/env python3
"""Scores the serving failover study from its repetition directories; hack/serving-failover/README.md registers the rules.

Each repetition directory holds rep.json (what the runner did, with this host's clock), load.jsonl (load.py) and four
watch streams stamped on this host by watch.py: pods.jsonl, nodes.jsonl, endpoints.jsonl and nodehealths.jsonl.
Every time compared below is on this one host's clock.
load.py stamps its requests on the client Pod's clock, so its times are moved onto this host's by the offset the runner
measured before and after the load (rep.json "clock"), and that offset's uncertainty widens the handoff attribution.

A repetition is VALID or INVALID (with the rule).
Validity is about the evidence and never about the outcome: a valid repetition in which the platform did badly is counted
like any other, with what did not hold named in its "checks".
Each way of moving the engine is then compared with restarting it in place by a liveness probe, on the requests lost in one fixed window and on
the time to sustained recovery.
"better" and "worse" are said only when every repetition of one arm is on one side of every repetition of the other.

Usage: score.py DIR [--json OUT]; exit 0 when every registered repetition is there and VALID, whatever the study found.
"""

import argparse
import collections
import json
import math
import os
import sys

PROTOCOL = 3
REGISTERED = ("H1", "K1", "L1", "E1", "S1", "E2", "L2", "S2", "L3", "S3", "E3", "S4", "L4", "E4", "F1", "G1")
ARMS = {"H": "healthy, no fault", "K": "stall and signal, recovery off, as rendered today",
        "L": "stall and signal, recovery off, liveness probe on", "E": "stall and signal, recovery on, Recreate",
        "S": "stall and signal, recovery on, Surge", "F": "signal alone, recovery on, Recreate",
        "G": "signal alone, recovery on, Surge"}
STALLED, SIGNALLED, MOVING, SURGE = ("K", "L", "E", "S"), ("K", "L", "E", "S", "F", "G"), ("E", "S", "F", "G"), ("S", "G")
SIGNAL = "79"
CLASSES = ("complete", "wrong", "interrupted", "failed", "truncated", "duplicated")
# The primary endpoint: a client that asked in the window and has no whole answer.
# A wrong answer and a second one are whole answers, and are counted beside it.
LOST = ("interrupted", "failed", "truncated")

DETECT_BOUND_S = 10.0
SUSTAIN_S = 120.0
STEADY_S = 30.0
INTERVAL_S = 0.5
LATE_SEND_S = 1.0
# The signal and the stall are one event only when both were done this soon after the first was begun.
TOGETHER_S = 5.0
QUIET_S = 120.0
# One window for every arm; a rehearsal may run a shorter one, a paid run may not.
WINDOW_S = 600.0
# How far apart the client's and this host's clocks may be known to be before a repetition cannot be scored.
CLOCK_S = 1.0
STREAMS = {"pod": "pods", "node": "nodes", "endpointslice": "endpoints", "nodehealth": "nodehealths"}


class Invalid(Exception):
    pass


def read_jsonl(path):
    with open(path, encoding="utf-8") as f:
        rows = [json.loads(line) for line in f if line.strip()]
    if not all(isinstance(r, dict) for r in rows):
        raise ValueError(f"{os.path.basename(path)} holds a row that is not an object")
    return rows


def number(x):
    return isinstance(x, (int, float)) and not isinstance(x, bool) and math.isfinite(x)


# -- one request ------------------------------------------------------------------------------------------------------


def classify(r):
    """The one class of a request, from what its client saw.

    failed       no HTTP 200: refused, an error status, or nothing before the deadline
    interrupted  the 200 began and then broke in a way the client was told of: an error event, a reset, the deadline
    truncated    the 200 ended like a finished one, without its finish reason, its usage or its end marker
    duplicated   the 200 carried more than one whole answer, or one another request also got (see classes_of)
    wrong        a whole answer that is not the right one
    complete     a whole answer that is right
    """
    if r["status"] != 200:
        return "failed"
    if r["stream_error"] or r["error"]:
        return "interrupted"
    if r["dones"] < 1 or r["finishes"] < 1 or r["tokens"] < 1:
        return "truncated"
    # Asked last, because a client that got no whole answer has lost its request however often it was sent.
    if r["dones"] > 1 or r["finishes"] > 1 or len(r["ids"]) > 1:
        return "duplicated"
    return "complete" if r["text"].strip().rstrip(".") == r["expected"] else "wrong"


def classes_of(recs):
    """Writes each record's class, with a whole answer that shares its ID or its request's with another as duplicated."""
    seen = collections.Counter(i for r in recs for i in set(r["ids"]) | ({"rid:" + r["rid"]} if r["rid"] else set()))
    for r in recs:
        r["class"] = classify(r)
        if any(seen[i] > 1 for i in r["ids"]) or (r["rid"] and seen["rid:" + r["rid"]] > 1):
            r["class"] = r["class"] if r["class"] in LOST else "duplicated"
        r["ok"] = r["class"] == "complete"


def recovery(recs, after, until):
    """(first, start) among the requests sent after `after` and before `until`.

    An answer that ended after `until` was not there by then, so it is no part of either.
    first is when the first right answer ended, whatever failed beside it.
    start is the request from which on every request succeeded for SUSTAIN_S more seconds, all of them inside the window;
    None when there was no such run, which says "not by the end of the window" and not "never".
    """
    later = sorted((r for r in recs if after < r["sent"] < until), key=lambda r: r["sent"])
    first = min((r["end"] for r in later if r["ok"] and r["end"] <= until), default=None)
    start = None
    for r in later:
        if not r["ok"] or r["end"] > until:
            start = None
        elif start is None:
            start = r
        elif r["sent"] >= start["sent"] + SUSTAIN_S:
            return first, start
    return first, None


# -- one watch --------------------------------------------------------------------------------------------------------


def watch_covers(rows, kind, t_from, t_to):
    """Why a watch stream does not cover [t_from, t_to], or None when it does."""
    marks = [r for r in rows if r.get("watch") == kind]
    starts = [r["start"] for r in marks if "start" in r]
    ends = [r["end"] for r in marks if "end" in r]
    cut = [r["since"] for r in marks if "truncated" in r]
    errors = [r["error"] for r in marks if "error" in r]
    if any(t <= t_to for t in errors):
        return f"{kind} watch reported an error {min(errors) - t_to:+.1f} s from the window's end"
    # The cut event began arriving at since, so only one that began after the window cannot belong to it.
    if any(t <= t_to for t in cut):
        return f"{kind} watch was cut off mid-event inside the window"
    if len(starts) != 1 or len(ends) + len(cut) != 1:
        return f"{kind} watch has {len(starts)} start and {len(ends) + len(cut)} end lines"
    if starts[0] > t_from:
        return f"{kind} watch started {starts[0] - t_from:.1f} s after the window opened"
    if max(ends + cut) < t_to:
        return f"{kind} watch ended {t_to - max(ends + cut):.1f} s before the window closed"
    return None


# -- one repetition ---------------------------------------------------------------------------------------------------


class Rep:
    def __init__(self, d):
        self.dir = d
        with open(os.path.join(d, "rep.json"), encoding="utf-8") as f:
            self.m = json.load(f)
        self.res = {}

    def score(self):
        try:
            self.identity()
            self.res.update(arm=self.arm, rep=int(self.tag[1:]))
            self.load_streams()
            self.baseline()
            self.fault()
            self.until = self.t0 + self.window
            self.load_covers(self.until)
            self.covers(self.t0 - STEADY_S, self.until)
            self.count()
            self.recover()
            self.check()
        except Invalid as e:
            return {**self.res, "verdict": "INVALID", "why": str(e)}
        return {**self.res, "verdict": "VALID"}

    # -- validity ---------------------------------------------------------------------------------------------------

    def identity(self):
        m = self.m
        if m.get("protocol") != PROTOCOL:
            raise Invalid(f"V0 the repetition was recorded under protocol {m.get('protocol')}, not {PROTOCOL}")
        self.tag = m.get("tag")
        if self.tag not in REGISTERED or self.tag != os.path.basename(os.path.normpath(self.dir)):
            raise Invalid(f"V0 {self.tag!r} in {os.path.basename(self.dir)} is not a registered repetition")
        self.arm = self.tag[0]
        if m.get("target") not in ("eks", "kind"):
            raise Invalid(f"V0 the target {m.get('target')!r} is neither eks nor kind")
        self.paid = m["target"] == "eks"
        self.window = QUIET_S if self.arm == "H" else float(m["window_s"])
        if self.window > WINDOW_S or self.paid and self.arm != "H" and self.window != WINDOW_S:
            raise Invalid(f"V0 the window is {self.window:.0f} s, not the registered {WINDOW_S:.0f} s")
        if m.get("complete") is not True:
            raise Invalid("V0 the repetition stopped before it was recorded: " + str(m.get("stopped") or "no reason"))
        nodes = m.get("session_nodes")
        if not isinstance(nodes, dict) or len(nodes) != 2 or len(set(nodes.values())) != 2 or not all(nodes.values()):
            raise Invalid("V5 the session's two GPU nodes were not recorded")
        if {m["faulted"], m["other"]} != set(nodes):
            raise Invalid("V5 the faulted and the other node are not the session's two")
        for when in ("nodes_start", "nodes_end"):
            if m.get(when) != nodes:
                raise Invalid(f"V5 the GPU nodes at {when[6:]} are not the nodes the session began with")

    def load_streams(self):
        m = self.m
        self.w = {}
        for kind, name in STREAMS.items():
            self.w[kind] = read_jsonl(os.path.join(self.dir, name + ".jsonl"))
        rows = read_jsonl(os.path.join(self.dir, "load.jsonl"))
        self.starts = [r for r in rows if r.get("start")]
        self.ends = [r for r in rows if r.get("end") is True]
        self.recs = sorted((r for r in rows if "seq" in r), key=lambda r: r["seq"])
        clock = m.get("clock")
        if not isinstance(clock, list) or len(clock) != 2 or not all(clock):
            raise Invalid("V6 the client's clock was not measured before and after the load")
        offs = [float(p["offset_s"]) for p in clock]
        self.u = max(float(p["half_rtt_s"]) for p in clock) + abs(offs[0] - offs[1])
        if not self.u <= CLOCK_S:
            raise Invalid(f"V6 the client's clock is known only to within {self.u:.3f} s, more than {CLOCK_S} s")
        off = sum(offs) / 2
        for r in self.starts:
            r["t0"] -= off
        for r in self.recs:
            for k in ("sched", "sent", "first", "end"):
                if r[k] is not None:
                    r[k] -= off
        self.shape()
        classes_of(self.recs)

    def shape(self):
        """The records that are there must be the registered schedule's, whether or not all of them are there."""
        if len(self.starts) != 1:
            raise Invalid("V3 the load has no single start line")
        s = self.starts[0]
        if s["interval_s"] != INTERVAL_S:
            raise Invalid(f"V3 the load ran at one request per {s['interval_s']} s, not {INTERVAL_S} s")
        seqs = [r["seq"] for r in self.recs]
        if len(set(seqs)) != len(seqs):
            raise Invalid("V3 two records carry one sequence number")
        off = [r["seq"] for r in self.recs if abs(r["sched"] - s["t0"] - r["seq"] * INTERVAL_S) > 0.001]
        if off:
            raise Invalid(f"V3 {len(off)} requests are not on the registered schedule, the first seq {off[0]}")
        late = [r["seq"] for r in self.recs if r["sent"] - r["sched"] > LATE_SEND_S]
        if late:
            raise Invalid(f"V3 {len(late)} requests were sent more than {LATE_SEND_S} s late, the first seq {late[0]}")

    def load_covers(self, until):
        """Every slot of the schedule up to until was used and has its record, and the load ended cleanly."""
        if len(self.ends) != 1:
            raise Invalid("V3 the load has no end line")
        e, n = self.ends[0], len(self.recs)
        if not (e["scheduled"] == e["records"] == n) or [r["seq"] for r in self.recs] != list(range(n)):
            raise Invalid(f"V3 {e['scheduled']} requests were scheduled, {e['records']} counted and {n} recorded")
        if self.starts[0]["t0"] + n * INTERVAL_S <= until:
            raise Invalid(f"V3 the load stopped {until - self.starts[0]['t0'] - n * INTERVAL_S:.1f} s before its window ended")

    def covers(self, t_from, t_to, kinds=tuple(STREAMS)):
        for kind in kinds:
            why = watch_covers(self.w[kind], kind, t_from, t_to)
            if why:
                raise Invalid("V4 " + why)

    def baseline(self):
        m = self.m
        self.t0, self.t1 = m["t_fault0"], m["t_fault1"]
        base = self.t0 - STEADY_S
        if self.starts[0]["t0"] > base:
            raise Invalid("V2 the load began less than the steady-state window before the fault")
        self.covers(base, self.t0)
        # Only requests that finished before the fault describe the baseline.
        # One still in flight at the fault saw the fault, and is counted with it.
        pre = [r for r in self.recs if base <= r["end"] < self.t0]
        bad = [r for r in pre if not r["ok"]]
        if len(pre) < STEADY_S / INTERVAL_S * 0.9 or bad:
            raise Invalid(f"V2 the steady state did not hold: {len(pre)} requests ended in it and {len(bad)} were not complete")
        # The state is checked where the baseline starts and after every single event inside it, in stream order, so two
        # events that arrived together do not hide the state between them.
        old = m["old_pod"]["uid"]
        pods, taints = {}, {}
        rows = sorted([("pod", r) for r in self.engine_rows()] + [("node", r) for r in self.node_rows()],
                      key=lambda x: x[1]["t"])
        opened = False
        for kind, r in [*rows, ("end", {"t": self.t0})]:
            if r["t"] > base and not opened:
                self.steady_state(pods, taints, old, base)
                opened = True
            if kind == "end" or r["t"] > self.t0:
                break
            if kind == "node":
                taints[r["name"]] = None if r["type"] == "DELETED" else r["gpu_fault_taint"]
            elif r["type"] == "DELETED":
                pods.pop(r["uid"], None)
            else:
                pods[r["uid"]] = r
            if opened:
                self.steady_state(pods, taints, old, r["t"])

    def steady_state(self, pods, taints, old, t):
        at = f"at {t - self.t0:+.1f} s"
        if set(pods) != {old} or pods[old]["node"] != self.m["faulted"] or not pods[old]["ready"] or pods[old]["deleting"]:
            raise Invalid(f"V2 the engine was not one Ready Pod on the node to be faulted {at}")
        for n in (self.m["faulted"], self.m["other"]):
            # A node no event described is unknown, and unknown is not clear.
            if taints.get(n) is not False:
                raise Invalid(f"V2 node {n} was tainted or not seen {at}, inside the baseline")

    def fault(self):
        """V1 and V9: the fault was what the arm registers, and a stalled engine is shown to have stopped answering."""
        m, signal, stall = self.m, self.arm in SIGNALLED, self.arm in STALLED
        if m.get("value") != (SIGNAL if signal else None) or m.get("inject_ok") is not (True if signal else None):
            raise Invalid(f"V1 the health signal was not what {self.arm} registers (value {m.get('value')}, accepted {m.get('inject_ok')})")
        if signal and m.get("stimulus_seen") != SIGNAL:
            raise Invalid(f"V1 the injected value was never read back (saw {m.get('stimulus_seen')})")
        # On kind the stub always has the probe, so only the engine of a paid run can be held to it.
        if self.paid and (m.get("liveness_period_s") is not None) != (self.arm == "L"):
            raise Invalid(f"V7 the engine's liveness probe was not what {self.arm} registers (period {m.get('liveness_period_s')})")
        if (signal or stall) and not 0 <= self.t1 - self.t0 <= TOGETHER_S:
            raise Invalid(f"V1 the signal and the stall took {self.t1 - self.t0:.1f} s, more than {TOGETHER_S:.0f} s, to be one event")
        if m.get("freeze_ok") is not (True if stall else None):
            raise Invalid(f"V9 the engine's freeze was not what {self.arm} registers: {m.get('freeze_ok')}")
        if not stall:
            return
        f, before, after = m.get("freeze") or {}, m.get("direct_before") or {}, m.get("direct_after") or {}
        if f.get("done") is not True or not f.get("stopped") or f.get("running") != 0:
            raise Invalid(f"V9 not every process of the engine was stopped: {f}")
        # Asked of the engine itself, and answered before the freeze, so silence after it is not a path that was closed.
        if before.get("token") is not True:
            raise Invalid(f"V9 the engine gave no token to a direct request before the freeze: {before}")
        if after.get("token") is not False or "timed out" not in str(after.get("error")):
            raise Invalid(f"V9 a direct request after the freeze was not met with silence: {after}")
        # The container either ended, by the kubelet's or the platform's doing, or is as it was left.
        end = m.get("freeze_end")
        if not isinstance(end, dict) or end.get("running") != 0:
            raise Invalid(f"V9 the frozen container was running again before the window ended: {end}")

    # -- reading the streams ----------------------------------------------------------------------------------------

    def rows(self, kind):
        return [r for r in self.w[kind] if "t" in r]

    def engine_rows(self):
        """The engine's own Pods: its namespace and its instance label; a helper beside it is not the engine."""
        ns, name = self.m["engine_ns"], self.m["engine"]
        return [r for r in self.rows("pod")
                if r.get("ns") == ns and (r.get("labels") or {}).get("app.kubernetes.io/instance") == name]

    def node_rows(self):
        """The session's two nodes by UID, so a replacement under one of their names is not read as it."""
        uids = set(self.m["session_nodes"].values())
        return [r for r in self.rows("node") if r["uid"] in uids]

    def taint_after(self, node, after, want=True):
        for r in self.node_rows():
            if r["t"] >= after and r["name"] == node and r["type"] != "DELETED" and r["gpu_fault_taint"] is want:
                return r["t"]
        return None

    def gone_at(self, uid):
        return next((r["t"] for r in self.engine_rows() if r["uid"] == uid and r["type"] == "DELETED"), None)

    def deleted_others(self, until):
        """Pods in any namespace deleted in the window, other than the old engine and the runner's own."""
        return sorted({f'{r.get("ns")}/{r["name"]}' for r in self.rows("pod")
                       if self.t0 <= r["t"] <= until and r["type"] == "DELETED" and r["uid"] != self.m["old_pod"]["uid"]
                       and r.get("ns") != self.m["runner_ns"]})

    def exposed(self, until):
        """The requests the fault could reach: in flight when it began or sent after it, up to until."""
        return [r for r in self.recs if r["end"] >= self.t0 and r["sent"] < until]

    # -- what is measured -------------------------------------------------------------------------------------------

    def count(self):
        window = self.exposed(self.until)
        by = collections.Counter(r["class"] for r in window)
        self.res["requests"] = {"in_window": len(window), **{c: by[c] for c in CLASSES}}
        self.res["lost"] = sum(by[c] for c in LOST)
        self.res["wrong_behind_200"] = by["wrong"]
        bad = [r for r in window if r["class"] in LOST]
        self.res["loss_span_s"] = round(max(r["end"] for r in bad) - min(r["sent"] for r in bad), 3) if bad else 0.0
        if self.arm == "H":
            if not all(r["ok"] for r in window):
                raise Invalid(f"V2 {len(window) - by['complete']} requests of a healthy engine were not complete")
            ms = sorted((r["end"] - r["sent"]) * 1000 for r in window)
            self.res["healthy_latency_ms"] = {"median": round(ms[len(ms) // 2], 1), "max": round(ms[-1], 1)}

    def recover(self):
        """When clients had right answers again, by the same rule in every arm and whoever gave them.

        Counted from requests sent after the freeze was complete, by more than the clocks may be apart: a stopped engine
        gives no token, so a right answer after that is from an engine that works, restarted in place or moved.
        """
        first, start = recovery(self.recs, self.t1 + self.u, self.until)
        old, m = self.m["old_pod"]["uid"], self.m
        self.new = next((r for r in self.engine_rows() if r["t"] >= self.t0 and r["uid"] != old and r["node"] == m["other"]
                         and r["ready"] and not r["deleting"] and r["type"] != "DELETED"), None)
        self.taint = self.taint_after(m["faulted"], self.t0)
        # What came after the window is no part of what this repetition reports.
        self.new = self.new if self.new and self.new["t"] <= self.until else None
        self.taint = self.taint if self.taint and self.taint <= self.until else None
        self.gone = self.gone_at(old)
        self.gone = self.gone if self.gone and self.gone <= self.until else None
        at = {**self.move_events(), "first_correct_answer": first, "sustained_recovery": start and start["end"]}
        self.res["at_s"] = {k: None if t is None else round(t - self.t0, 3) for k, t in at.items()}
        self.res["recovered_s"] = self.res["at_s"]["sustained_recovery"]
        if self.arm in ("E", "S"):
            self.stages(at)

    def move_events(self):
        """When each event of the move reached this host inside the window, or None for one that did not.

        A replacement that never became Ready still shows how far it came, so it is read whether or not there is a Ready one.
        Its place and its start count only on the other node: a Pod put back on the faulted one is no step of the move.
        """
        seen = [r for r in self.engine_rows() if self.t0 <= r["t"] <= self.until]
        old, other = self.m["old_pod"]["uid"], self.m["other"]
        pods = {}
        for r in seen:
            if r["uid"] != old:
                pods.setdefault(r["uid"], []).append(r)

        def when(rows, pred):
            return next((r["t"] for r in rows if pred(r)), None)

        def placed(r):
            return r["node"] == other

        def running(r):
            return placed(r) and r["started"]

        def reach(rows):
            # The one that came furthest, then one that is still there, then the latest.
            return when(rows, placed) is not None, when(rows, running) is not None, rows[-1]["type"] != "DELETED", rows[0]["t"]

        rows = pods[self.new["uid"]] if self.new else max(pods.values(), key=reach, default=[])
        self.res["replacement_pods"] = [p[0]["name"] for p in pods.values()]
        leaving = when(seen, lambda r: r["uid"] == old and r["deleting"])
        # A surge begins with the new Pod and Recreate with the end of the old one.
        begun = min((p[0]["t"] for p in pods.values()), default=None) if self.arm in SURGE else leaving
        return {"detection": self.taint, "displacement": begun, "old_engine_deleting": leaving, "old_engine_deleted": self.gone,
                "replacement_created": rows[0]["t"] if rows else None, "scheduling": when(rows, placed),
                "container_start": when(rows, running), "model_load": self.new and self.new["t"]}

    def stages(self, at):
        """How long each stage took, with None for one whose beginning or end was not seen.

        A stage is never measured from an earlier one in place of a missing beginning: that would give it another's time.
        old_pod_exit runs beside the others when the replacement did not wait for it, so the stages need not add up.
        """
        created, gone = at["replacement_created"], at["old_engine_deleted"]
        # A replacement that came only after the old Pod had gone waited for it, and that wait is old_pod_exit's.
        waited = created is not None and gone is not None and gone <= created
        spans = {"detection": (self.t0, at["detection"]), "displacement": (at["detection"], at["displacement"]),
                 "old_pod_exit": (at["old_engine_deleting"], gone),
                 "replacement_created": (gone if waited else at["displacement"], created)}
        chain = ("replacement_created", "scheduling", "container_start", "model_load", "first_correct_answer", "sustained_recovery")
        spans.update({b: (at[a], at[b]) for a, b in zip(chain, chain[1:])})
        self.res["timeline_s"] = {k: None if None in span else round(span[1] - span[0], 3) for k, span in spans.items()}
        self.res["stages_not_seen"] = [k for k, span in spans.items() if span[1] is None]

    def check(self):
        """What should have happened besides, named where it did not; a deviation is reported and never drops a repetition."""
        m, old, until = self.m, self.m["old_pod"]["uid"], self.until
        got = {"no other Pod was deleted": not self.deleted_others(until),
               "the other node was never tainted": not self.tainted_by(m["other"], until)}
        if self.arm in SIGNALLED:
            got[f"the taint came within {DETECT_BOUND_S:.0f} s"] = self.taint is not None and self.taint - self.t0 <= DETECT_BOUND_S
        else:
            got["the node was never tainted"] = not self.tainted_by(m["faulted"], until)
        gone = self.gone is not None and self.gone <= until
        if self.arm in MOVING:
            got["the engine left the faulted node"] = gone
            got["a new engine was Ready on the other node"] = self.new is not None and self.new["t"] <= until
            got["no other engine Pod was put on the faulted node"] = not [
                r for r in self.engine_rows() if r["uid"] != old and r["node"] == m["faulted"] and self.t0 <= r["t"] <= until]
            e = m.get("engine_end") or {}
            got["the engine at the end is the new one"] = bool(self.new) and e.get("uid") == self.new["uid"]
            if self.paid:
                got["it runs on the other node's card"] = (len(e.get("engine_uuids") or []) == 1 and e["engine_uuids"] == e["other_uuids"]
                                                           and e["engine_uuids"] != e["faulted_uuids"])
        else:
            got["the platform did not move the engine"] = not gone
        if self.arm in SURGE:
            got["the new engine was Ready before the old one went"] = self.new is not None and (self.gone is None or self.new["t"] <= self.gone)
        if self.arm in ("K", "L"):
            rows = [r for r in self.engine_rows() if r["uid"] == old and r["t"] <= until]
            # A restart before the fault is no answer to it, so the count begins where the fault does.
            self.res["restarted_in_place"] = rows[-1]["restarts"] - [r["restarts"] for r in rows if r["t"] <= self.t0][-1]
            if self.arm == "L":
                got["the kubelet restarted the engine once"] = self.res["restarted_in_place"] == 1
        self.res["checks_not_held"] = [k for k, v in got.items() if not v]

    def tainted_by(self, node, until):
        t = self.taint_after(node, self.t0)
        return t is not None and t <= until


# -- the study --------------------------------------------------------------------------------------------------------


def side(on, off):
    """better or worse only when the two arms do not overlap at all; anything else is not told apart."""
    if max(on) < min(off):
        return "better"
    return "worse" if min(on) > max(off) else "not told apart"


def compare(rows, arm):
    """One way of moving the engine against L, the restart in place, on the primary endpoint and on the time to sustained recovery."""
    on, off = ([r for r in rows.values() if r.get("arm") == a and r["verdict"] == "VALID"] for a in (arm, "L"))
    want = sum(t[0] == "L" for t in REGISTERED)
    out = {"arm": arm, "against": "L", "lost": sorted(r["lost"] for r in on), "lost_L": sorted(r["lost"] for r in off),
           "recovered_s": [r["recovered_s"] for r in on], "recovered_s_L": [r["recovered_s"] for r in off],
           "wrong_behind_200": sum(r["wrong_behind_200"] for r in on), "wrong_behind_200_L": sum(r["wrong_behind_200"] for r in off)}
    if len(on) != want or len(off) != want:
        return {**out, "primary": "not judged", "recovery": "not judged"}
    # No sustained recovery inside the window is later than any that was.
    times = [[math.inf if r["recovered_s"] is None else r["recovered_s"] for r in rs] for rs in (on, off)]
    return {**out, "primary": side(out["lost"], out["lost_L"]), "recovery": side(*times)}


def score_dir(root):
    if not os.path.isdir(root):
        return {"verdict": "REFUSED", "why": f"no repetitions directory {root}"}
    found = sorted(d for d in os.listdir(root) if os.path.isdir(os.path.join(root, d)))
    extra = [d for d in found if d not in REGISTERED]
    if extra:
        return {"verdict": "REFUSED", "why": f"directories that are not registered repetitions: {extra}"}
    rows, targets, began, pair = {}, set(), [], None
    for tag in (t for t in REGISTERED if t in found):
        try:
            rep = Rep(os.path.join(root, tag))
            r = rep.score()
            targets.add(rep.m.get("target"))
            # Each repetition names its own two nodes, so only here can one from another session be told.
            if r["verdict"] == "VALID" and rep.m["session_nodes"] != (pair := pair or rep.m["session_nodes"]):
                r = {**r, "verdict": "INVALID", "why": "V5 its two GPU nodes are not those of the study's first valid repetition"}
            if r["verdict"] == "VALID":
                began.append(rep.m["t_fault0"])
        except FileNotFoundError as e:
            r = {"verdict": "INVALID", "why": f"V0 the repetition stopped before it was recorded: no {os.path.basename(e.filename)}"}
        except Exception as e:  # noqa: BLE001 - evidence of any broken shape is a repetition without a verdict, not a crash
            r = {"verdict": "INVALID", "why": f"V0 unreadable evidence: {type(e).__name__}: {e}"}
        rows[tag] = {**r, "dir": tag}
    ordered = began == sorted(began)
    whole = ordered and all(rows.get(t, {}).get("verdict") == "VALID" for t in REGISTERED)
    out = {"protocol": PROTOCOL, "verdict": "COMPLETE" if whole else "INCOMPLETE",
           "label": "RESULT" if targets == {"eks"} else "REHEARSAL",
           "missing": [t for t in REGISTERED if t not in rows], "comparisons": [compare(rows, a) for a in ("E", "S")],
           "checks_not_held": {t: r["checks_not_held"] for t, r in rows.items() if r.get("checks_not_held")},
           "reps": list(rows.values())}
    if not ordered:
        out["why"] = "the repetitions did not run in the registered order"
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dir")
    ap.add_argument("--json")
    a = ap.parse_args()
    out = score_dir(a.dir)
    print(f"SERVING FAILOVER: {out['verdict']} ({out.get('label', '-')})" + (f" -- {out['why']}" if "why" in out else ""))
    for c in out.get("comparisons", []):
        print(f"  {ARMS[c['arm']]}, against {ARMS['L']}: requests lost {c['primary']}, recovery {c['recovery']}")
        print("    " + json.dumps(c, sort_keys=True))
    if "checks_not_held" in out:
        print("  checks: " + (json.dumps(out["checks_not_held"], sort_keys=True) if out["checks_not_held"] else "all held"))
    if out.get("missing"):
        print("  not run: " + " ".join(out["missing"]))
    for r in out.get("reps", []):
        print("  " + json.dumps(r, sort_keys=True))
    if a.json:
        with open(a.json + ".tmp", "w", encoding="utf-8") as f:
            json.dump(out, f, indent=1, sort_keys=True)
        os.replace(a.json + ".tmp", a.json)
    return 0 if out["verdict"] == "COMPLETE" else 1


if __name__ == "__main__":
    sys.exit(main())
