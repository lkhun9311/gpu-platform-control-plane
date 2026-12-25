#!/usr/bin/env python3
"""Scores the serving failover study from its repetition directories; hack/serving-failover/README.md registers the rules.

Each repetition directory holds rep.json (what the runner did, with this host's clock), load.jsonl (load.py) and four
watch streams stamped on this host by watch.py: pods.jsonl, nodes.jsonl, endpoints.jsonl and nodehealths.jsonl.
Every time compared below is on this one host's clock.
load.py stamps its requests on the client Pod's clock, so its times are moved onto this host's by the offset the runner
measured before and after the load (rep.json "clock"), and that offset's uncertainty widens the handoff attribution.

Verdicts per repetition: PASS, FAIL (with the rule that failed) or INVALID (with the validity rule).
Per arm: PASS when its registered number of valid repetitions pass (three; one for N and B), FAIL when any valid repetition fails, otherwise UNJUDGED.
Usage: score.py DIR [--json OUT]; exit 0 only when every arm that ran is PASS.
"""

import argparse
import json
import os
import sys

DETECT_BOUND_S = 10.0
MOVE_BOUND_S = 900.0
SUSTAIN_S = 120.0
STEADY_S = 30.0
LATE_SEND_S = 1.0
RETURN_BOUND_S = 120.0
CLEAR_BOUND_S = 10.0
QUIET_S = 120.0
# The control arm's registered window; a rehearsal may run a shorter one, a paid run may not.
CONTROL_S = 300.0
# The registered repetitions per arm: N and B are one-repetition negative controls, the others three.
REPS = {"N": 1, "B": 1}
REPS_DEFAULT = 3
# How far apart the client's and this host's clocks may be known to be before a repetition cannot be scored.
CLOCK_S = 1.0
AUTOMATION = ("E", "S")
# Every arm the registration runs; the study passes only when each of them has its passing repetitions.
REGISTERED = ("B", "C", "E", "N", "S")


def read_jsonl(path):
    out = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                out.append(json.loads(line))
    return out


def watch_covers(rows, kind, t_from, t_to):
    """Reports why a watch stream does not cover [t_from, t_to], or None when it does."""
    # A truncated stamp records when watch.py read the end of input, so it is the stream's end-of-input time.
    # Each rule checks its interval separately: validity checks the window for V4, and score_return checks the clear.
    truncated = [r["truncated"] for r in rows if r.get("watch") == kind and "truncated" in r]
    if any(t < t_to for t in truncated):
        return f"{kind} watch was truncated mid-event, so an event may be missing"
    starts = [r["start"] for r in rows if r.get("watch") == kind and "start" in r]
    ends = [r["end"] for r in rows if r.get("watch") == kind and "end" in r]
    if len(starts) != 1 or len(ends) > 1 or not ends and not truncated:
        return f"{kind} watch has {len(starts)} start and {len(ends)} end lines"
    if starts[0] > t_from:
        return f"{kind} watch started {starts[0] - t_from:.1f} s after the window opened"
    terminal = ends + truncated
    if max(terminal) < t_to:
        return f"{kind} watch ended {t_to - max(terminal):.1f} s before the window closed"
    return None


def events(rows):
    return [r for r in rows if "t" in r]


class Rep:
    def __init__(self, d):
        self.dir = d
        with open(os.path.join(d, "rep.json"), encoding="utf-8") as f:
            self.meta = json.load(f)
        self.load = read_jsonl(os.path.join(d, "load.jsonl"))
        self.clock_error = self._align_load()
        self.w = {k: read_jsonl(os.path.join(d, k + "s.jsonl")) for k in ("pod", "node", "endpoint", "nodehealth")}

    def _align_load(self):
        """Moves the load's client-clock times onto this host's clock; returns why that cannot be done, or None.

        Each probe gives offset = client - host midpoint, known to within half its round trip.
        The two probes bracket the load, so their disagreement is drift the load may have seen.
        """
        probes = self.meta.get("clock")
        self.clock_u = 0.0
        if not isinstance(probes, list) or len(probes) != 2:
            return "V6 the client's clock was not measured before and after the load"
        offs = [float(p["offset_s"]) for p in probes]
        self.clock_u = max(float(p["half_rtt_s"]) for p in probes) + abs(offs[0] - offs[1])
        if self.clock_u > CLOCK_S:
            return f"V6 the client's clock is known only to within {self.clock_u:.3f} s, more than {CLOCK_S} s"
        off = sum(offs) / 2
        for r in self.load:
            for k in ("sched", "sent", "t0"):
                if isinstance(r.get(k), (int, float)) and not isinstance(r.get(k), bool):
                    r[k] -= off
            if "seq" in r and isinstance(r.get("end"), (int, float)):
                r["end"] -= off
        return None

    # -- validity -------------------------------------------------------------------------------------------------

    def validity(self):
        m = self.meta
        if m.get("interrupted"):
            return "V5 a node was replaced or lost during the repetition: " + str(m["interrupted"])
        if m.get("node_uids_start") != m.get("node_uids_end"):
            return "V5 the GPU nodes at the end are not the nodes at the start"
        if self.clock_error:
            return self.clock_error
        if m["arm"] != "N" and str(m.get("stimulus_seen")) != str(m.get("value")):
            return f"V1 the injected value {m.get('value')} was never read back or exported (saw {m.get('stimulus_seen')})"
        starts = [r for r in self.load if r.get("start")]
        ends = [r for r in self.load if r.get("end") is True]
        recs = [r for r in self.load if "seq" in r]
        if len(starts) != 1 or len(ends) != 1:
            return "V3 the load run has no clean start and end"
        if len(recs) != ends[0]["scheduled"] or sorted(r["seq"] for r in recs) != list(range(ends[0]["scheduled"])):
            return f"V3 {ends[0]['scheduled']} requests were scheduled and {len(recs)} distinct records came back"
        late = [r["seq"] for r in recs if r["sent"] - r["sched"] > LATE_SEND_S]
        if late:
            return f"V3 {len(late)} requests were sent more than {LATE_SEND_S} s late, the first seq {late[0]}"
        t0 = m["t_inj0"]
        if starts[0]["t0"] > t0 - STEADY_S:
            return "V2 the load began less than the steady-state window before the injection"
        # Only requests that finished before the injection describe the baseline.
        # One still in flight at the injection, or sent after it, saw the treatment and is judged with it.
        # Whenever it was sent, one that ended inside the window shows the window's state.
        pre = [r for r in recs if t0 - STEADY_S <= r["end"] < t0]
        if not pre or not all(r["ok"] for r in pre):
            return "V2 the steady state did not hold: a request failed in the window before the injection"
        # The state is checked at the baseline's start and at every change inside it, so a blip that recovers before the
        # injection is seen; the watches must therefore cover the whole baseline.
        base = t0 - STEADY_S
        moments = [base] + [r["t"] for k in ("pod", "node") for r in events(self.w[k]) if base < r["t"] <= t0] + [t0]
        for t in sorted(moments):
            if self.ready_engine_at(t) != (m["old_pod"]["uid"], m["faulted"]):
                return f"V2 the engine was not one Ready Pod on the node to be faulted at {t - t0:+.1f} s"
            if self.tainted_at(m["faulted"], t) or self.tainted_at(m["other"], t):
                return f"V2 a GPU node was tainted at {t - t0:+.1f} s, inside the baseline"
        for kind, rows in (("pod", self.w["pod"]), ("node", self.w["node"]), ("endpointslice", self.w["endpoint"]),
                           ("nodehealth", self.w["nodehealth"])):
            why = watch_covers(rows, kind, base, m["t_window_end"])
            if why:
                return "V4 " + why
        return None

    # -- reading the streams --------------------------------------------------------------------------------------

    def engine_pods(self):
        """The engine's own Pods: its namespace and its instance label.

        The pod watch covers every namespace, for P6; another Pod in the engine's namespace is not the engine, so a
        helper there cannot void the baseline and another workload placed on the faulted node cannot fail P2.
        """
        ns, name = self.meta["engine_ns"], self.meta["engine"]
        return [r for r in events(self.w["pod"])
                if r.get("ns") == ns and (r.get("labels") or {}).get("app.kubernetes.io/instance") == name]

    def pod_states(self, t):
        """The last state of every engine Pod at receipt time t, by UID."""
        state = {}
        for r in self.engine_pods():
            if r["t"] > t:
                break
            if r["type"] == "DELETED":
                state.pop(r["uid"], None)
            else:
                state[r["uid"]] = r
        return state

    def ready_engine_at(self, t):
        """The UID and node of the only engine Pod at t, when it is Ready and not terminating; None otherwise.
        A second Pod counts even before it is Ready, because a replacement already starting is not the fault's doing."""
        states = self.pod_states(t)
        if len(states) != 1:
            return None
        (u, s), = states.items()
        return (u, s["node"]) if s["ready"] and not s["deleting"] else None

    def tainted_at(self, node, t):
        last = None
        for r in events(self.w["node"]):
            if r["t"] > t:
                break
            if r["name"] == node:
                last = r["gpu_fault_taint"]
        return bool(last)

    def first_taint(self, node, after):
        for r in events(self.w["node"]):
            if r["t"] >= after and r["name"] == node and r["gpu_fault_taint"]:
                return r["t"]
        return None

    def first_untaint(self, node, after):
        for r in events(self.w["node"]):
            if r["t"] >= after and r["name"] == node and not r["gpu_fault_taint"]:
                return r["t"]
        return None

    def old_gone(self, uid):
        for r in events(self.w["pod"]):
            if r["uid"] == uid and r["type"] == "DELETED":
                return r["t"]
        return None

    def old_left_endpoints(self, name, after):
        for r in events(self.w["endpoint"]):
            if r["t"] >= after and name not in r["ready_pods"]:
                return r["t"]
        return None

    def new_ready(self, old_uid, node, after):
        for r in self.engine_pods():
            if r["t"] >= after and r["uid"] != old_uid and r["node"] == node and r["ready"] and r["type"] != "DELETED":
                return r
        return None

    def bound_to(self, node, after, until, old_uid):
        """Engine Pods other than the old one that were placed on node while the fault was on it."""
        return sorted({r["name"] for r in self.engine_pods()
                       if after <= r["t"] <= until and r["uid"] != old_uid and r["node"] == node})

    def displaced_at(self, node):
        for r in events(self.w["nodehealth"]):
            if r["node"] == node and r["ann"].get("serving-displaced-at"):
                return r["t"]
        return None

    def reading_has(self, node, token, after, until):
        for r in events(self.w["nodehealth"]):
            # The operator writes each value as UUID/FIELD=VALUE, so the token is matched after the card's UUID.
            parts = (r["ann"].get("reading") or "").split(",")
            if after <= r["t"] <= until and r["node"] == node and any(p == token or p.endswith("/" + token) for p in parts):
                return True
        return False

    def deleted_others(self, after, until, old_uid):
        """Pods in any namespace deleted in the window, other than the old engine and the runner's own probes."""
        return sorted({f'{r.get("ns")}/{r["name"]}' for r in events(self.w["pod"])
                       if after <= r["t"] <= until and r["type"] == "DELETED" and r["uid"] != old_uid
                       and r.get("ns") != self.meta.get("runner_ns")})

    # -- the rules ------------------------------------------------------------------------------------------------

    def score(self):
        why = self.validity()
        if why:
            return {"verdict": "INVALID", "why": why}
        arm = self.meta["arm"]
        if arm in AUTOMATION:
            return self.score_automation()
        if arm == "C":
            return self.score_control()
        return self.score_quiet()

    def score_automation(self):
        m = self.meta
        t0, t1 = m["t_inj0"], m["t_inj1"]
        old = m["old_pod"]
        res = {"arm": m["arm"], "rep": m["rep"]}
        taint = self.first_taint(m["faulted"], t0)
        res["detect_s"] = None if taint is None else [round(taint - t1, 3), round(taint - t0, 3)]
        if taint is None or taint - t0 > DETECT_BOUND_S:
            return {**res, "verdict": "FAIL", "why": f"P1 no gpu-fault taint on the faulted node within {DETECT_BOUND_S} s"}
        gone = self.old_gone(old["uid"])
        new = self.new_ready(old["uid"], m["other"], t0)
        if gone is None or gone - t0 > MOVE_BOUND_S:
            return {**res, "verdict": "FAIL", "why": f"P2 the old engine Pod did not leave within {MOVE_BOUND_S} s"}
        if new is None or new["t"] - t0 > MOVE_BOUND_S:
            return {**res, "verdict": "FAIL", "why": "P2 no new engine became Ready on the other node in time"}
        strays = self.bound_to(m["faulted"], t0, m["t_clear0"] or m["t_window_end"], old["uid"])
        if strays:
            return {**res, "verdict": "FAIL", "why": f"P2 Pods were placed on the faulted node while it was tainted: {strays}"}
        res["displaced_s"] = None if self.displaced_at(m["faulted"]) is None else round(self.displaced_at(m["faulted"]) - t0, 3)
        res["new_ready_s"] = round(new["t"] - t0, 3)
        res["old_gone_s"] = round(gone - t0, 3)
        # Attribution: one replica, so every success sent after the old engine Pod was deleted is the new one's.
        # Leaving the ready endpoints is not enough, because the gateway's pooled connections can still reach an engine
        # that is draining in its preStop, so only the deletion bounds what the old engine could have answered.
        handoff = gone
        res["handoff_s"] = round(handoff - t0, 3)
        recs = sorted((r for r in self.load if "seq" in r), key=lambda r: r["seq"])
        # A send within the clock's uncertainty of the handoff may have reached the old engine, so it is not counted.
        after = [r for r in recs if r["sent"] >= handoff + self.clock_u]
        # The first one sent and not the first to complete: the run of 2026-12-13 was judged by this rule, and the other one
        # would turn its third eviction repetition from a failure into a pass after the fact.
        first = next((r for r in after if r["ok"]), None)
        if not after:
            # Nothing tried the new engine, so only a surge's own dropped request can still be judged.
            dropped = [r for r in exposed(recs, t0, handoff) if not r["ok"]]
            if m["arm"] == "S" and dropped:
                return {**res, "verdict": "FAIL", "why": f"P7 {len(dropped)} requests failed under make-before-break"}
            return {**res, "verdict": "INVALID", "why": "V3 the load ended before the old engine was gone"}
        if first is None:
            return {**res, "verdict": "FAIL", "why": "P4 no request sent after the handoff succeeded"}
        res["serving_again_s"] = round(first["end"] - t0, 3)
        # The window runs from the first success's end, which is the "serving again" reported, so a slow first answer
        # does not shorten the 120 s that follow it.
        until = first["end"] + SUSTAIN_S
        window = [r for r in recs if first["sent"] <= r["sent"] <= until]
        if not all(r["ok"] for r in window):
            return {**res, "verdict": "FAIL", "why": f"P4 the {SUSTAIN_S:.0f} s after the first success were not all successes"}
        # A load that ended early leaves the rest of the window unseen, which shows neither a failure nor a recovery.
        unseen = recs[-1]["sent"] < until
        judged = exposed(recs, t0, until)
        failed = [r for r in judged if not r["ok"]]
        res["requests"], res["failed"] = len(judged), len(failed)
        if failed:
            res["outage_client_s"] = round(max(r["end"] for r in failed) - min(r["sent"] for r in failed), 3)
        # What the client and the watches show is judged before the GPU evidence, whose absence only makes the rest INVALID.
        others = self.deleted_others(t0, m["t_window_end"], old["uid"])
        if others:
            return {**res, "verdict": "FAIL", "why": f"P6 other Pods were deleted in the window: {others}"}
        if self.first_taint(m["other"], t0) is not None:
            return {**res, "verdict": "FAIL", "why": "P6 the other node was tainted"}
        if m["arm"] == "S" and new["t"] > gone:
            return {**res, "verdict": "FAIL", "why": f"P7 the old engine was deleted {new['t'] - gone:.1f} s before the new one was Ready"}
        if m["arm"] == "S" and failed:
            return {**res, "verdict": "FAIL", "why": f"P7 {len(failed)} of {len(judged)} requests failed under make-before-break"}
        ret = self.score_return(res)
        if ret and ret["verdict"] == "FAIL":
            return ret
        if unseen:
            return {**res, "verdict": "INVALID", "why": f"V3 the load ended before the {SUSTAIN_S:.0f} s after the first success did"}
        if m.get("expect_gpu"):
            g = m.get("gpu") or {}
            unread = [k for k in ("new_pod_uuid", "other_card_uuid", "faulted_card_uuid", "success_before", "success_after")
                      if g.get(k) in (None, "")]
            if unread:
                # An identity or counter that could not be read is an instrument failure, not evidence of the wrong card.
                return {**res, "verdict": "INVALID", "why": f"V8 the GPU evidence was not read: {unread}"}
            if not g.get("new_pod_uuid") or g.get("new_pod_uuid") != g.get("other_card_uuid") or g.get("new_pod_uuid") == g.get("faulted_card_uuid"):
                return {**res, "verdict": "FAIL", "why": f"P3 the new engine's card is not the other node's card: {g}"}
            if not (g.get("new_pod_success_delta") or 0) >= 1:
                return {**res, "verdict": "FAIL", "why": "P3 the new engine's own success counter did not rise"}
            res["gpu"] = g
        if ret:
            return ret
        return {**res, "verdict": "PASS"}

    def score_return(self, res):
        m = self.meta
        if m.get("t_clear0") is None:
            return {**res, "verdict": "FAIL", "why": "P5 the fault was never cleared"}
        seen = [r for r in events(self.w["node"]) if r["name"] == m["faulted"] and r["t"] < m["t_clear0"]]
        if seen and not seen[-1]["gpu_fault_taint"]:
            return {**res, "verdict": "FAIL", "why": "P5 the taint was gone before the fault was cleared"}
        un = self.first_untaint(m["faulted"], m["t_clear0"])
        if un is None or un - m["t_clear0"] > CLEAR_BOUND_S:
            why = watch_covers(self.w["node"], "node", m["t_clear0"], m["t_clear0"] + CLEAR_BOUND_S)
            if why:
                return {**res, "verdict": "INVALID", "why": "V4 " + why}
            return {**res, "verdict": "FAIL", "why": f"P5 the taint did not come off within {CLEAR_BOUND_S} s of the clear"}
        res["clear_s"] = round(un - m["t_clear0"], 3)
        rp = m.get("return_probe") or {}
        if m["arm"] in AUTOMATION:
            if not rp.get("ok") or rp.get("node") != m["faulted"] or rp.get("elapsed_s") is None or rp["elapsed_s"] > RETURN_BOUND_S:
                return {**res, "verdict": "FAIL", "why": f"P5 the return probe did not run on the cleared node: {rp}"}
            res["return_probe_s"] = rp["elapsed_s"]
        return None

    def score_control(self):
        m = self.meta
        t0 = m["t_inj0"]
        res = {"arm": "C", "rep": m["rep"]}
        if m.get("mode") == "dcgm" and m["t_window_end"] - t0 < CONTROL_S:
            return {**res, "verdict": "INVALID", "why": f"V4 the control watched {m['t_window_end'] - t0:.0f} s, not the registered {CONTROL_S:.0f} s"}
        taint = self.first_taint(m["faulted"], t0)
        res["detect_s"] = None if taint is None else [round(taint - m["t_inj1"], 3), round(taint - t0, 3)]
        if taint is None or taint - t0 > DETECT_BOUND_S:
            return {**res, "verdict": "FAIL", "why": "Q1 no taint, so the stimulus is not shown to have been seen"}
        old = m["old_pod"]
        if self.old_gone(old["uid"]) is not None and self.old_gone(old["uid"]) <= m["t_window_end"]:
            return {**res, "verdict": "FAIL", "why": "Q2 the engine left the faulted node with serving eviction off"}
        st = self.pod_states(m["t_window_end"]).get(old["uid"])
        if not st or st["node"] != m["faulted"]:
            return {**res, "verdict": "FAIL", "why": "Q2 the engine is not on the faulted node at the window's end"}
        if self.displaced_at(m["faulted"]) is not None:
            return {**res, "verdict": "FAIL", "why": "Q2 serving-displaced-at was written with serving eviction off"}
        recs = [r for r in self.load if "seq" in r and t0 <= r["sent"] <= m["t_window_end"]]
        if not covers(recs, m["t_window_end"]):
            return {**res, "verdict": "INVALID", "why": "V3 the load did not run to the end of the control window"}
        recs = exposed([r for r in self.load if "seq" in r], t0, m["t_window_end"])
        res["requests"], res["failed"] = len(recs), sum(1 for r in recs if not r["ok"])
        res["on_flagged_card_s"] = round(m["t_window_end"] - (taint or t0), 3)
        ret = self.score_return(res)
        if ret:
            return ret
        return {**res, "verdict": "PASS"}

    def score_quiet(self):
        """N (no fault) and B (benign value): serving eviction on, and nothing may happen."""
        m = self.meta
        t0 = m["t_inj0"]
        res = {"arm": m["arm"], "rep": m["rep"]}
        end = t0 + QUIET_S
        if m["t_window_end"] < end:
            return {**res, "verdict": "INVALID", "why": f"V4 the quiet window is shorter than {QUIET_S} s"}
        if m["arm"] == "B" and not self.reading_has(m["faulted"], m["reading_token"], t0, end):
            return {**res, "verdict": "INVALID", "why": "V7 the operator's reading never carried the benign value, so quiet shows nothing"}
        for n in (m["faulted"], m["other"]):
            if self.first_taint(n, t0) is not None:
                return {**res, "verdict": "FAIL", "why": f"N1 node {n} was tainted with no fault"}
        if self.old_gone(m["old_pod"]["uid"]) is not None:
            return {**res, "verdict": "FAIL", "why": "N2 the engine was displaced with no fault"}
        recs = [r for r in self.load if "seq" in r and t0 <= r["sent"] <= end]
        if not covers(recs, end):
            return {**res, "verdict": "INVALID", "why": f"V3 the load did not run through the {QUIET_S:.0f} s quiet window"}
        recs = exposed([r for r in self.load if "seq" in r], t0, end)
        res["requests"], res["failed"] = len(recs), sum(1 for r in recs if not r["ok"])
        if res["failed"]:
            return {**res, "verdict": "FAIL", "why": "N3 requests failed with no fault"}
        return {**res, "verdict": "PASS"}


def exposed(recs, t0, until):
    """The requests the treatment could reach: still in flight at the injection or sent after it, up to until."""
    return [r for r in recs if r["end"] >= t0 and r["sent"] <= until]


def covers(recs, until):
    """Whether requests were scheduled up to the window's end, so a quiet window was watched and not merely waited out."""
    return bool(recs) and max(r["sched"] for r in recs) >= until - 2 * LATE_SEND_S


def arm_verdict(arm, results):
    valid = [r for r in results if r["verdict"] != "INVALID"]
    if any(r["verdict"] == "FAIL" for r in valid):
        return "FAIL"
    if len(valid) >= REPS.get(arm, REPS_DEFAULT):
        return "PASS"
    return "UNJUDGED"


def score_dir(root):
    if not os.path.isdir(root):
        return {"verdict": "REFUSED", "why": f"no repetitions directory {root}", "arms": {}}
    reps = sorted(d for d in os.listdir(root) if os.path.isdir(os.path.join(root, d)))
    if not any(os.path.isfile(os.path.join(root, d, "rep.json")) for d in reps):
        return {"verdict": "REFUSED", "why": "no repetition directory with a rep.json", "arms": {}}
    by_arm, rows, mode = {}, [], set()
    for d in reps:
        if not os.path.isfile(os.path.join(root, d, "rep.json")):
            # A repetition that began and stopped before writing rep.json is counted, not dropped.
            r, arm = {"verdict": "INVALID", "why": "the repetition stopped before it was recorded"}, d[:1]
            r["dir"] = d
            rows.append(r)
            by_arm.setdefault(arm, []).append(r)
            continue
        try:
            rep = Rep(os.path.join(root, d))
            r = rep.score()
            mode.add(rep.meta.get("mode"))
            arm = rep.meta["arm"]
        except (OSError, KeyError, ValueError, TypeError) as e:
            r, arm = {"verdict": "INVALID", "why": f"unreadable evidence: {type(e).__name__}: {e}"}, d.split("-")[0]
        r["dir"] = d
        rows.append(r)
        by_arm.setdefault(arm, []).append(r)
    arms = {a: arm_verdict(a, rs) for a, rs in sorted(by_arm.items())}
    label = "REHEARSAL" if mode != {"dcgm"} else "RESULT"
    for a in REGISTERED:
        arms.setdefault(a, "UNJUDGED")
    overall = "PASS" if all(v == "PASS" for v in arms.values()) else "NOT PASS"
    return {"verdict": overall, "label": label, "arms": arms, "reps": rows}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dir")
    ap.add_argument("--json")
    a = ap.parse_args()
    out = score_dir(a.dir)
    print(f"SERVING FAILOVER: {out['verdict']} ({out.get('label', '-')})" + (f" -- {out['why']}" if "why" in out else ""))
    for arm, v in out["arms"].items():
        print(f"  arm {arm}: {v}")
    for r in out.get("reps", []):
        print("  " + json.dumps(r, sort_keys=True))
    if a.json:
        with open(a.json, "w", encoding="utf-8") as f:
            json.dump(out, f, indent=1, sort_keys=True)
    return 0 if out["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
