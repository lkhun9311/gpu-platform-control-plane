#!/usr/bin/env python3
"""Scores the serving failover study from its repetition directories; hack/serving-failover/README.md registers the rules.

Each repetition directory holds rep.json (what the runner did, with this host's clock), load.jsonl (load.py) and four
watch streams stamped on this host by watch.py: pods.jsonl, nodes.jsonl, endpoints.jsonl and nodehealths.jsonl.
Every time compared below is on this one host's clock.
load.py stamps its requests on the client Pod's clock, so its times are moved onto this host's by the offset the runner
measured before and after the load (rep.json "clock"), and that offset's uncertainty widens the handoff attribution.

A repetition is PASS, FAIL (with the rule that failed) or INVALID (with the validity rule).
What was seen to go wrong fails a repetition before the end of its evidence is looked at; what was never seen fails it
only when the evidence covers the time in which it should have been seen.
An arm is PASS when each of its registered repetitions is there once and passes, FAIL when a valid one fails, otherwise
UNJUDGED.

Usage: score.py DIR [--json OUT]; exit 0 only when every registered arm is PASS.
       score.py --progress LOAD --after T: what the runner asks while a repetition runs; T is on the client's clock.
"""

import argparse
import collections
import json
import math
import os
import sys

PROTOCOL = 2
REGISTERED = ("N1", "B1", "C1", "E1", "E2", "C2", "C3", "E3", "D1", "S1", "S2", "D2", "D3", "S3")
ARMS = {"N": "healthy baseline", "B": "benign value", "C": "recovery off, Recreate", "E": "recovery on, Recreate",
        "D": "recovery off, Surge", "S": "recovery on, Surge"}
AUTOMATION, CONTROL, SURGE = ("E", "S"), ("C", "D"), ("D", "S")
PAIRS = (("C", "E"), ("D", "S"))
VALUES = {"N": None, "B": "1", "C": "79", "D": "79", "E": "79", "S": "79"}
CLASSES = ("complete", "wrong", "interrupted", "failed", "truncated", "duplicated")

DETECT_BOUND_S = 10.0
RECOVER_BOUND_S = 900.0
SUSTAIN_S = 120.0
STEADY_S = 30.0
INTERVAL_S = 0.5
LATE_SEND_S = 1.0
RETURN_BOUND_S = 120.0
CLEAR_BOUND_S = 10.0
QUIET_S = 120.0
# The control's registered window; a rehearsal may run a shorter one, a paid run may not.
CONTROL_S = 600.0
# How far apart the client's and this host's clocks may be known to be before a repetition cannot be scored.
CLOCK_S = 1.0
# A completion this close to the later counter reading may not be in the engine's counter yet.
COUNTER_LAG_S = 2.0
BENIGN = "DCGM_FI_DEV_ECC_SBE_VOL_TOTAL=1"
CARD_MODEL = "NVIDIA A10G"
STREAMS = {"pod": "pods", "node": "nodes", "endpointslice": "endpoints", "nodehealth": "nodehealths"}


class Invalid(Exception):
    pass


class Fail(Exception):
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
    duplicated   the 200 carried more than one answer, or an answer another request also got (see classes_of)
    interrupted  the 200 began and then broke in a way the client was told of: an error event, a reset, the deadline
    truncated    the 200 ended like a finished one, without its finish reason, its usage or its end marker
    wrong        a whole answer that is not the right one
    complete     a whole answer that is right
    """
    if r["status"] != 200:
        return "failed"
    if r["dones"] > 1 or r["finishes"] > 1 or len(r["ids"]) > 1:
        return "duplicated"
    if r["stream_error"] or r["error"]:
        return "interrupted"
    if r["dones"] != 1 or r["finishes"] != 1 or r["tokens"] < 1:
        return "truncated"
    return "complete" if r["text"].strip().rstrip(".") == r["expected"] else "wrong"


def classes_of(recs):
    """Writes each record's class, with an answer or a request ID two requests share counted as duplicated in both."""
    seen = collections.Counter(i for r in recs for i in set(r["ids"]) | ({"rid:" + r["rid"]} if r["rid"] else set()))
    for r in recs:
        r["class"] = classify(r)
        if any(seen[i] > 1 for i in r["ids"]) or (r["rid"] and seen["rid:" + r["rid"]] > 1):
            r["class"] = "duplicated"
        r["ok"] = r["class"] == "complete"


def recovery(recs, after):
    """(first, start, confirmed) for the requests sent after `after`, in the order they were sent.

    first is when the first right answer ended, whatever failed beside it.
    start is the request from which on every request succeeded, and confirmed is whether that held for SUSTAIN_S more
    seconds; a failure sent before then moves the start past it.
    """
    later = sorted((r for r in recs if r["sent"] > after), key=lambda r: r["sent"])
    first = min((r["end"] for r in later if r["ok"]), default=None)
    start = None
    for r in later:
        if not r["ok"]:
            start = None
        elif start is None:
            start = r
        elif r["sent"] >= start["sent"] + SUSTAIN_S:
            return first, start, True
    return first, start, False


def progress(path, after):
    """What a load still running shows; the last line may be half written, and a request in flight has no record yet."""
    recs = {}
    with open(path, encoding="utf-8") as f:
        for line in f:
            try:
                r = json.loads(line)
            except ValueError:
                break
            if "seq" in r:
                recs[r["seq"]] = r
    whole = []
    while len(whole) in recs:
        whole.append(recs[len(whole)])
    everything = list(recs.values())
    classes_of(everything)
    first = min((r["end"] for r in everything if r["sent"] > after and r["ok"]), default=None)
    return first is not None, recovery(whole, after)[2]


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
            self.count()
            if self.arm in AUTOMATION:
                self.automation()
            elif self.arm in CONTROL:
                self.control()
            else:
                self.quiet()
        except Invalid as e:
            return {**self.res, "verdict": "INVALID", "why": str(e)}
        except Fail as e:
            return {**self.res, "verdict": "FAIL", "why": str(e)}
        return {**self.res, "verdict": "PASS"}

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
        self.t0, self.t1, self.end = m["t_inj0"], m["t_inj1"], m["t_window_end"]
        want = VALUES[self.arm]
        if want is not None:
            if m.get("value") != want or m.get("inject_ok") is not True:
                raise Invalid(f"V1 the injection of {want} was not accepted (value {m.get('value')}, ok {m.get('inject_ok')})")
            if m.get("stimulus_seen") != want:
                raise Invalid(f"V1 the injected value {want} was never read back (saw {m.get('stimulus_seen')})")
        base = self.t0 - STEADY_S
        if self.starts[0]["t0"] > base:
            raise Invalid("V2 the load began less than the steady-state window before the injection")
        self.covers(base, self.t0)
        # Only requests that finished before the injection describe the baseline.
        # One still in flight at the injection saw the treatment, and is judged with it.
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

    def gone(self, uid):
        return next((r["t"] for r in self.engine_rows() if r["uid"] == uid and r["type"] == "DELETED"), None)

    def displaced_at(self, node, until):
        """When serving-displaced-at took a value it did not have before the injection."""
        before = None
        for r in self.rows("nodehealth"):
            if r["node"] != node:
                continue
            v = r["ann"].get("serving-displaced-at")
            if r["t"] < self.t0:
                before = v
            elif r["t"] <= until and v and v != before:
                return r["t"]
        return None

    def deleted_others(self, until):
        """Pods in any namespace deleted in the window, other than the old engine and the runner's own."""
        return sorted({f'{r.get("ns")}/{r["name"]}' for r in self.rows("pod")
                       if self.t0 <= r["t"] <= until and r["type"] == "DELETED" and r["uid"] != self.m["old_pod"]["uid"]
                       and r.get("ns") != self.m["runner_ns"]})

    def exposed(self, until):
        """The requests the stimulus could reach: in flight at the injection or sent after it, up to until."""
        return [r for r in self.recs if r["end"] >= self.t0 and r["sent"] <= until]

    def count(self):
        """What the client saw, attached before any rule, so a failed repetition reports it as a passing one does."""
        window = self.exposed(self.end)
        everything = self.exposed(math.inf)
        by = collections.Counter(r["class"] for r in window)
        self.res["requests"] = {"in_window": len(window), **{c: by[c] for c in CLASSES}}
        self.res["requests_until_the_load_stopped"] = {
            "sent": len(everything), "not_complete": sum(not r["ok"] for r in everything)}
        self.bad = [r for r in window if not r["ok"]]
        if self.bad:
            self.res["client_outage_s"] = round(max(r["end"] for r in self.bad) - min(r["sent"] for r in self.bad), 3)

    # -- the rules --------------------------------------------------------------------------------------------------

    def detected(self, rule):
        taint = self.taint_after(self.m["faulted"], self.t0)
        if taint is None:
            self.covers(self.t0, self.t0 + DETECT_BOUND_S, ("node",))
        if taint is None or taint - self.t0 > DETECT_BOUND_S:
            raise Fail(f"{rule} no gpu-fault taint on the faulted node within {DETECT_BOUND_S:.0f} s of the injection")
        self.res["detect_s"] = [round(taint - self.t1, 3), round(taint - self.t0, 3)]
        return taint

    def automation(self):
        m, old = self.m, self.m["old_pod"]["uid"]
        taint = self.detected("P1")
        clear = m["t_clear0"]
        untaint = self.taint_after(m["faulted"], clear, False)
        # Until the taint is seen to go, and not until the clear is asked for: the node is quarantined in between.
        strays = sorted({r["name"] for r in self.engine_rows() if r["uid"] != old and r["node"] == m["faulted"]
                         and self.t0 <= r["t"] < (untaint or math.inf)})
        if strays:
            raise Fail(f"P2 engine Pods were placed on the faulted node while it was tainted: {strays}")
        others = self.deleted_others(self.end)
        if others:
            raise Fail(f"P6 other Pods were deleted in the window: {others}")
        other_taint = self.taint_after(m["other"], self.t0)
        if other_taint is not None and other_taint <= self.end:
            raise Fail("P6 the other node was tainted")
        gone = self.gone(old)
        # A terminating Pod can still read Ready, so it is not the engine that took over.
        new = next((r for r in self.engine_rows() if r["t"] >= self.t0 and r["uid"] != old and r["node"] == m["other"]
                    and r["ready"] and not r["deleting"] and r["type"] != "DELETED"), None)
        if self.arm == "S":
            if gone is not None and (new is None or new["t"] > gone):
                raise Fail("P7 the old engine was deleted before a new one was Ready")
            if self.bad:
                raise Fail(f"P7 {len(self.bad)} of {self.res['requests']['in_window']} requests were not complete under "
                           "make-before-break")
        limit = self.t0 + RECOVER_BOUND_S
        if gone is None or new is None:
            self.covers(self.t0, limit, ("pod",))
        if gone is None or gone > limit:
            raise Fail(f"P2 the old engine Pod did not leave within {RECOVER_BOUND_S:.0f} s")
        if new is None or new["t"] > limit:
            raise Fail(f"P2 no new engine became Ready on the other node within {RECOVER_BOUND_S:.0f} s")
        # One replica, so an answer to a request sent after the old Pod was deleted is the new engine's.
        # Leaving the ready endpoints is not enough: the gateway's pooled connections can still reach a draining engine.
        first, start, confirmed = recovery([r for r in self.recs if r["sent"] <= self.end], gone + self.u)
        self.timeline(taint, gone, new, first, start["end"] if confirmed else None)
        if not confirmed:
            self.load_covers(limit + SUSTAIN_S)
            raise Fail(f"P4 no {SUSTAIN_S:.0f} s without a failed request began within {RECOVER_BOUND_S:.0f} s")
        if start["end"] > limit:
            # A missing record may be a failure that is not known, so only a whole load says when the run began.
            self.load_covers(start["sent"] + SUSTAIN_S)
            raise Fail(f"P4 sustained recovery began {start['end'] - self.t0:.0f} s after the injection, more than {RECOVER_BOUND_S:.0f} s")
        self.returned()
        self.load_covers(self.end)
        self.covers(self.t0 - STEADY_S, self.end)
        # P2 is about the node for as long as it was tainted, which is past the window's end.
        self.covers(self.end, untaint, ("pod", "node"))
        if self.paid:
            self.card(gone, new)

    def timeline(self, taint, gone, new, first, sustained):
        """The recovery cut at the first receipt of each step, each part from the end of the one before it.

        sustained_recovery is when the first request of the unbroken run ended, so it is 0 when no failure followed the
        first right answer; that the run then held for SUSTAIN_S is the rule, and not a part of the time.
        """
        rows = [r for r in self.engine_rows() if r["uid"] == new["uid"]]
        def when(pred):
            return next((r["t"] for r in rows if pred(r)), None)
        marks = [("detection", taint), ("displacement", when(lambda r: True)), ("scheduling", when(lambda r: r["node"])),
                 ("container_start", when(lambda r: r["started"])), ("model_load", new["t"]),
                 ("first_correct_answer", first), ("sustained_recovery", sustained)]
        parts, last = {}, self.t0
        for name, t in marks:
            parts[name] = None if t is None else round(t - last, 3)
            last = last if t is None else t
        self.res["timeline_s"] = parts
        self.res["at_s"] = {k: None if t is None else round(t - self.t0, 3) for k, t in
                            [*marks, ("old_engine_deleted", gone)]}

    def card(self, gone, new):
        """P3: the engine that took over runs on the other node's card and answered what the client got."""
        s = self.m.get("gpu_samples") or []
        fields = ("engine_uuids", "faulted_uuids", "other_uuids")
        if len(s) != 2 or any(not number(x.get("success")) or not number(x.get("t0")) or not number(x.get("t1"))
                              or any(len(x.get(k) or []) != 1 for k in fields) for x in s):
            # A reading that failed, or that named two cards, is an instrument failure and not the wrong card.
            raise Invalid(f"V8 the GPU evidence was not read twice, each with one UUID per card: {s}")
        before, after = s
        if before["pod_uid"] != new["uid"] or after["pod_uid"] != new["uid"]:
            raise Invalid("V8 the GPU evidence was read from another Pod than the engine that took over")
        if not gone <= before["t0"] <= before["t1"] < after["t0"] <= after["t1"] <= self.end:
            raise Invalid("V8 the GPU evidence was not read inside the window after the old engine was gone")
        for x in s:
            if x["engine_uuids"] != x["other_uuids"] or x["engine_uuids"] == x["faulted_uuids"]:
                raise Fail(f"P3 the new engine's card is not the other node's card: {x}")
        got = sum(r["ok"] and r["sent"] > before["t1"] + self.u and r["end"] < after["t0"] - self.u - COUNTER_LAG_S
                  for r in self.recs)
        rose = after["success"] - before["success"]
        if got < 1:
            raise Invalid("V8 no request ran between the two counter readings")
        if rose < got:
            raise Fail(f"P3 the new engine counted {rose:.0f} answers while the client got {got}")
        self.res["gpu"] = {"card": s[0]["engine_uuids"][0], "engine_answers": rose, "client_answers": got}

    def returned(self):
        """P5: the taint goes because the fault was cleared, and in E and S the node then runs a GPU job."""
        m = self.m
        clear = m["t_clear0"]
        if m.get("clear_ok") is not True:
            raise Invalid("V1 writing zero was not accepted, so the fault was not shown to be cleared")
        seen = [r for r in self.node_rows() if r["name"] == m["faulted"] and r["t"] < clear]
        if not seen or not seen[-1]["gpu_fault_taint"]:
            raise Fail("P5 the taint was gone before the fault was cleared")
        un = self.taint_after(m["faulted"], clear, False)
        if un is None:
            self.covers(clear, clear + CLEAR_BOUND_S, ("node",))
        if un is None or un - clear > CLEAR_BOUND_S:
            raise Fail(f"P5 the taint did not come off within {CLEAR_BOUND_S:.0f} s of the clear")
        self.res["clear_s"] = round(un - clear, 3)
        if self.arm not in AUTOMATION:
            return
        p = m.get("return_probe") or {}
        if not p.get("ok") or p.get("node") != m["faulted"] or not number(p.get("t_end")):
            raise Fail(f"P5 the return probe did not run on the cleared node: {p}")
        # From the clear, as registered, and not from the probe's own creation.
        self.res["return_probe_s"] = round(p["t_end"] - clear, 3)
        if p["t_end"] - clear > RETURN_BOUND_S:
            raise Fail(f"P5 the return probe ended {p['t_end'] - clear:.0f} s after the clear, more than {RETURN_BOUND_S:.0f} s")

    def control(self):
        m, old = self.m, self.m["old_pod"]["uid"]
        if self.paid and self.end - self.t0 < CONTROL_S:
            raise Invalid(f"V4 the control watched {self.end - self.t0:.0f} s, not the registered {CONTROL_S:.0f} s")
        taint = self.detected("Q1")
        gone = self.gone(old)
        if gone is not None and gone <= self.end:
            raise Fail("Q2 the engine left the faulted node with serving recovery off")
        if self.displaced_at(m["faulted"], self.end) is not None:
            raise Fail("Q2 serving-displaced-at was written with serving recovery off")
        self.load_covers(self.end)
        self.covers(self.t0 - STEADY_S, self.end)
        last = [r for r in self.engine_rows() if r["uid"] == old and r["t"] <= self.end][-1]
        if last["node"] != m["faulted"] or last["deleting"]:
            raise Fail("Q2 the engine is not on the faulted node at the window's end")
        self.res["on_flagged_card_s"] = round(self.end - taint, 3)
        self.returned()

    def quiet(self):
        """N (no fault) and B (benign value): serving recovery on, and nothing may happen in the same 120 s."""
        m = self.m
        end = self.t0 + QUIET_S
        if self.end < end:
            raise Invalid(f"V4 the quiet window is shorter than {QUIET_S:.0f} s")
        if self.arm == "B":
            self.benign_read(end)
        for n in (m["faulted"], m["other"]):
            t = self.taint_after(n, self.t0)
            if t is not None and t <= end:
                raise Fail(f"N1 node {n} was tainted with no fault")
        gone = self.gone(m["old_pod"]["uid"])
        if gone is not None and gone <= end:
            raise Fail("N2 the engine was displaced with no fault")
        bad = [r for r in self.exposed(end) if not r["ok"]]
        if bad:
            raise Fail(f"N3 {len(bad)} requests were not complete with no fault")
        self.load_covers(end)
        self.covers(self.t0 - STEADY_S, end)
        ms = sorted((r["end"] - r["sent"]) * 1000 for r in self.exposed(end))
        self.res["healthy_latency_ms"] = {"median": round(ms[len(ms) // 2], 1), "max": round(ms[-1], 1)}

    def benign_read(self, end):
        """V7: the operator read the injected value from the faulted card after the injection, not one left from before."""
        card = (self.m.get("cards") or {}).get(self.m["faulted"])
        if not card:
            raise Invalid("V7 the faulted card's UUID was not read, so a reading cannot be matched to it")
        token = f"{card}/{BENIGN}"
        before = None
        for r in self.rows("nodehealth"):
            if r["node"] != self.m["faulted"]:
                continue
            carries = token in (r["ann"].get("reading") or "").split(",")
            if r["t"] < self.t0:
                before = (carries, r["ann"].get("reading-at"))
            elif r["t"] <= end and carries and before and not before[0] and r["ann"].get("reading-at") != before[1]:
                return
        raise Invalid("V7 the operator's reading did not change to the benign value, so quiet shows nothing")


# -- the study --------------------------------------------------------------------------------------------------------


def pairs(rows):
    """Each baseline beside the treatment that ran next to it, for a reader; the verdicts come from the rules alone."""
    out = []
    for off, on in PAIRS:
        for i in (1, 2, 3):
            a, b = rows.get(f"{off}{i}"), rows.get(f"{on}{i}")
            if not a or not b or "INVALID" in (a["verdict"], b["verdict"]):
                out.append({"pair": f"{off}{i}-{on}{i}", "usable": False})
                continue
            out.append({"pair": f"{off}{i}-{on}{i}", "usable": True,
                        "off_on_flagged_card_s": a.get("on_flagged_card_s"),
                        "off_not_complete": a["requests"]["in_window"] - a["requests"]["complete"],
                        "on_left_card_s": (b.get("at_s") or {}).get("old_engine_deleted"),
                        "on_sustained_recovery_s": (b.get("at_s") or {}).get("sustained_recovery"),
                        "on_not_complete": b["requests"]["in_window"] - b["requests"]["complete"]})
    return out


def score_dir(root):
    if not os.path.isdir(root):
        return {"verdict": "REFUSED", "why": f"no repetitions directory {root}", "arms": {}}
    found = sorted(d for d in os.listdir(root) if os.path.isdir(os.path.join(root, d)))
    extra = [d for d in found if d not in REGISTERED]
    if extra:
        return {"verdict": "REFUSED", "why": f"directories that are not registered repetitions: {extra}", "arms": {}}
    rows, targets, began = {}, set(), []
    for tag in (t for t in REGISTERED if t in found):
        try:
            rep = Rep(os.path.join(root, tag))
            r = rep.score()
            targets.add(rep.m.get("target"))
            if r["verdict"] != "INVALID":
                began.append(rep.m["t_inj0"])
        except FileNotFoundError as e:
            r = {"verdict": "INVALID", "why": f"V0 the repetition stopped before it was recorded: no {os.path.basename(e.filename)}"}
        except Exception as e:  # noqa: BLE001 - evidence of any broken shape is a repetition without a verdict, not a crash
            r = {"verdict": "INVALID", "why": f"V0 unreadable evidence: {type(e).__name__}: {e}"}
        rows[tag] = {**r, "dir": tag}
    arms = {}
    for arm in ARMS:
        got = [rows.get(t, {}).get("verdict") for t in REGISTERED if t[0] == arm]
        valid = [v for v in got if v in ("PASS", "FAIL")]
        arms[arm] = "FAIL" if "FAIL" in valid else "PASS" if len(valid) == len(got) else "UNJUDGED"
    ordered = began == sorted(began)
    passed = ordered and all(v == "PASS" for v in arms.values())
    out = {"protocol": PROTOCOL, "verdict": "PASS" if passed else "NOT PASS",
           "label": "RESULT" if targets == {"eks"} else "REHEARSAL", "arms": arms,
           "missing": [t for t in REGISTERED if t not in rows], "pairs": pairs(rows), "reps": list(rows.values())}
    if not ordered:
        out["why"] = "the repetitions did not run in the registered order"
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dir", nargs="?")
    ap.add_argument("--json")
    ap.add_argument("--progress")
    ap.add_argument("--after", type=float)
    a = ap.parse_args()
    if a.progress:
        answered, sustained = progress(a.progress, a.after)
        print("sustained" if sustained else "answered" if answered else "waiting")
        return 0
    out = score_dir(a.dir)
    print(f"SERVING FAILOVER: {out['verdict']} ({out.get('label', '-')})" + (f" -- {out['why']}" if "why" in out else ""))
    for arm, v in out["arms"].items():
        print(f"  arm {arm} ({ARMS[arm]}): {v}")
    if out.get("missing"):
        print("  not run: " + " ".join(out["missing"]))
    for r in out.get("pairs", []) + out.get("reps", []):
        print("  " + json.dumps(r, sort_keys=True))
    if a.json:
        with open(a.json + ".tmp", "w", encoding="utf-8") as f:
            json.dump(out, f, indent=1, sort_keys=True)
        os.replace(a.json + ".tmp", a.json)
    return 0 if out["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
