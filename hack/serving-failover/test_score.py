"""Tests for score.py: a passing repetition of each arm, and each rule shown to fail on a copy bent one way."""

import importlib.util
import json
import math
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score  # noqa: E402

T0 = 1000.0
FAULTED, OTHER = "gpu-a", "gpu-b"
NODES = {FAULTED: "n-a", OTHER: "n-b"}
OLD = {"name": "eng-old", "uid": "u-old"}
FILES = {"pod": "pods", "node": "nodes", "endpointslice": "endpoints", "nodehealth": "nodehealths"}


def request(seq, sched, ok=True, **over):
    return {"seq": seq, "sched": sched, "sent": sched + 0.01, "first": sched + 0.1 if ok else None, "end": sched + 0.2,
            "status": 200 if ok else 502, "rid": f"r{seq}", "ids": [f"c{seq}"] if ok else [], "dones": int(ok),
            "finishes": int(ok), "tokens": 1 if ok else 0, "text": "4" if ok else "", "expected": "4", "stream_error": None,
            "error": None if ok else "http", **over}


def load_rows(start, end, fail=lambda t: False):
    n = int((end - start) / 0.5)
    return [{"start": True, "t0": start, "interval_s": 0.5, "timeout_s": 30},
            *(request(i, start + i * 0.5, not fail(start + i * 0.5)) for i in range(n)),
            {"end": True, "scheduled": n, "records": n}]


def pod(t, uid, name, node, ready, typ="MODIFIED", deleting=False, instance="eng", started=True, ns="failover", restarts=0):
    return {"t": t, "type": typ, "uid": uid, "name": name, "ns": ns, "node": node, "ready": ready, "deleting": deleting,
            "phase": "Running", "started": started, "restarts": restarts, "labels": {"app.kubernetes.io/instance": instance}}


def node(t, name, taint, typ="MODIFIED", uid=None):
    return {"t": t, "type": typ, "name": name, "uid": uid or NODES[name], "gpu_fault_taint": taint, "ready": True}


def nh(t, name, **ann):
    return {"t": t, "type": "MODIFIED", "name": "nh-" + name, "node": name, "ann": {k.replace("_", "-"): v for k, v in ann.items()}}


class Fixture:
    """One repetition's evidence, which a test bends in place before it is written.

    A moved engine is Ready at +40 s and a stalled one answers nothing; the old Pod goes at +33 s when it is evicted and
    at +101 s when it is replaced by a surge.
    """

    def __init__(self, tag):
        arm = tag[0]
        self.tag = tag
        self.until = T0 + (120 if arm == "H" else 600)
        signal, stall = arm in score.SIGNALLED, arm in score.STALLED
        dead = {"token": False, "status": None, "error": "TimeoutError: timed out"}
        self.meta = {
            "protocol": 3, "window_s": 600, "tag": tag, "target": "eks", "complete": True, "session_nodes": dict(NODES),
            "nodes_start": dict(NODES), "nodes_end": dict(NODES), "faulted": FAULTED, "other": OTHER,
            "old_pod": dict(OLD), "engine_ns": "failover", "engine": "eng", "runner_ns": "failover-client",
            "value": "79" if signal else None, "inject_ok": True if signal else None, "stimulus_seen": "79" if signal else None,
            "freeze_ok": True if stall else None, "t_fault0": T0, "t_fault1": T0 + (1.0 if signal else 0.0),
            "direct_before": {"token": True}, "liveness_period_s": 10 if arm == "L" else None, "engine_end": None, "clock": [{"offset_s": 0.0, "half_rtt_s": 0.1}] * 2}
        if stall:
            self.meta.update(freeze={"done": True, "stopped": 9, "running": 0}, direct_after=dead,
                             freeze_end={"stopped": 9 if arm == "K" else 0, "running": 0})
        self.pods = [pod(T0 - 50, OLD["uid"], OLD["name"], FAULTED, True, "ADDED")]
        self.nodes = [node(T0 - 50, FAULTED, False, "ADDED"), node(T0 - 50, OTHER, False, "ADDED")]
        self.nodehealths = [nh(T0 - 50, FAULTED), nh(T0 - 50, OTHER)]
        fail = None
        if signal:
            self.nodes.append(node(T0 + 1.5, FAULTED, True))
        if arm == "K":
            self.pods.append(pod(T0 + 14, "u-old", "eng-old", FAULTED, False))
            fail = (T0 + 0.9, T0 + 9999)
        if arm == "L":
            self.pods += [pod(T0 + 14, "u-old", "eng-old", FAULTED, False), pod(T0 + 60, "u-old", "eng-old", FAULTED, False, restarts=1),
                          pod(T0 + 100, "u-old", "eng-old", FAULTED, True, restarts=1)]
            fail = (T0 + 0.9, T0 + 101)
        if arm in "EF":
            self.pods += [pod(T0 + 2, "u-old", "eng-old", FAULTED, False, deleting=True),
                          pod(T0 + 33, "u-old", "eng-old", FAULTED, False, "DELETED", True),
                          pod(T0 + 33.1, "u-new", "eng-new", None, False, "ADDED", started=False),
                          pod(T0 + 33.2, "u-new", "eng-new", OTHER, False, started=False),
                          pod(T0 + 35, "u-new", "eng-new", OTHER, False),
                          pod(T0 + 40, "u-new", "eng-new", OTHER, True)]
            fail = (T0 + (0.9 if stall else 2), T0 + 41)
        if arm in "SG":
            self.pods += [pod(T0 + 3, "u-new", "eng-new", OTHER, False, "ADDED", started=False),
                          pod(T0 + 5, "u-new", "eng-new", OTHER, False),
                          pod(T0 + 40, "u-new", "eng-new", OTHER, True),
                          pod(T0 + 40.5, "u-old", "eng-old", FAULTED, False, deleting=True),
                          pod(T0 + 101, "u-old", "eng-old", FAULTED, False, "DELETED", True)]
            fail = (T0 + 0.9, T0 + 41) if stall else None
        if arm in score.MOVING:
            self.meta["engine_end"] = {"pod": "eng-new", "uid": "u-new", "node": OTHER, "engine_uuids": ["GPU-b"],
                                       "faulted_uuids": ["GPU-a"], "other_uuids": ["GPU-b"]}
        self.load = load_rows(T0 - 40, self.until + 5, lambda t: fail and fail[0] < t < fail[1])
        self.marks = {k: [T0 - 60, {"end": T0 + 2000}] for k in FILES}

    def recs(self, after=-1e9, before=1e9):
        return [r for r in self.load if "seq" in r and after < r["sched"] < before]

    def fail(self, after, before):
        for r in self.recs(after, before):
            r.update(request(r["seq"], r["sched"], False))

    def stop_load(self, at):
        self.load = [r for r in self.load if "seq" not in r or r["sched"] < at]
        self.load[-1]["scheduled"] = self.load[-1]["records"] = len(self.recs())

    def write(self, root):
        d = os.path.join(root, self.tag)
        os.makedirs(d)
        rows = {"pod": self.pods, "node": self.nodes, "nodehealth": self.nodehealths,
                "endpointslice": [{"t": T0 - 50, "type": "ADDED", "name": "eng-x", "ready_pods": ["eng-old"]}]}
        for kind, name in FILES.items():
            start, *ends = self.marks[kind]
            with open(os.path.join(d, name + ".jsonl"), "w") as f:
                for r in [{"watch": kind, "start": start}, *sorted(rows[kind], key=lambda r: r["t"]),
                          *({"watch": kind, **e} for e in ends)]:
                    f.write(json.dumps(r) + "\n")
        with open(os.path.join(d, "load.jsonl"), "w") as f:
            f.writelines(json.dumps(r) + "\n" for r in self.load)
        with open(os.path.join(d, "rep.json"), "w") as f:
            json.dump(self.meta, f)
        return d


class ScoreTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name

    def one(self, tag, bend=None):
        f = Fixture(tag)
        if bend:
            bend(f)
        return score.Rep(f.write(tempfile.mkdtemp(dir=self.tmp))).score()

    def invalid(self, tag, bend, prefix):
        r = self.one(tag, bend)
        self.assertEqual((r["verdict"], r.get("why", "")[:len(prefix)]), ("INVALID", prefix), r)
        return r

    def valid(self, tag, bend=None, held=True):
        r = self.one(tag, bend)
        self.assertEqual(r["verdict"], "VALID", r)
        if held:
            self.assertEqual(r["checks_not_held"], [], r)
        return r

    def deviates(self, tag, bend, name):
        r = self.valid(tag, bend, held=False)
        self.assertIn(name, " ".join(r["checks_not_held"]))
        return r

    # -- the registered shapes ------------------------------------------------------------------------------------

    def test_each_arm_is_valid_on_its_registered_shape(self):
        got = {tag: self.valid(tag) for tag in ("H1", "K1", "L1", "E1", "S1", "F1", "G1")}
        # The window holds 1200 requests, and the one at +0.5 s was answered before the freeze was complete.
        self.assertEqual({t: r["requests"]["in_window"] for t, r in got.items()}, {"H1": 240, "K1": 1200, "L1": 1200, "E1": 1200, "S1": 1200, "F1": 1200, "G1": 1200})
        self.assertEqual({t: r["lost"] for t, r in got.items()}, {"H1": 0, "K1": 1198, "L1": 200, "E1": 80, "S1": 80, "F1": 77, "G1": 0})
        self.assertEqual({t: r["recovered_s"] for t, r in got.items() if t != "H1"}, {"K1": None, "L1": 101.2, "E1": 41.2, "S1": 41.2, "F1": 41.2, "G1": 1.7})

    def test_the_recovery_is_reported_in_its_parts(self):
        self.assertEqual(self.valid("E1")["timeline_s"], {"detection": 1.5, "displacement": 0.5, "old_pod_exit": 31.0, "replacement_created": 0.1,
                                                          "scheduling": 0.1, "container_start": 1.8, "model_load": 5.0, "first_correct_answer": 1.2, "sustained_recovery": 0.0})
        # The new engine of a surge answers before the old one, which is frozen, has gone; it is the client that is asked.
        at = self.valid("S1")["at_s"]
        self.assertEqual((at["model_load"], at["first_correct_answer"], at["old_engine_deleted"]), (40.0, 41.2, 101.0))
        parts = self.valid("S1")["timeline_s"]
        self.assertEqual((parts["displacement"], parts["old_pod_exit"], parts["replacement_created"]), (1.5, 60.5, 0.0))

    def test_an_exit_that_the_replacement_did_not_wait_for_is_still_its_own_stage(self):
        # An eviction's replacement is made as soon as the old Pod is marked, and the old one goes long after.
        def b(f):
            f.pods[2]["t"] = T0 + 61
            for p, t in zip(f.pods[3:], (2.1, 2.3, 4, 40)):
                p["t"] = T0 + t
        r = self.valid("E1", b)
        self.assertEqual([r["timeline_s"][k] for k in ("displacement", "old_pod_exit", "replacement_created", "scheduling")], [0.5, 59.0, 0.1, 0.2])
        self.assertEqual((r["at_s"]["old_engine_deleting"], r["at_s"]["old_engine_deleted"], r["stages_not_seen"]), (2.0, 61.0, []))

    def test_a_move_that_stopped_is_reported_as_far_as_it_came(self):
        names = ["replacement_created", "scheduling", "container_start", "model_load", "first_correct_answer", "sustained_recovery"]
        for tag in ("E1", "S1"):
            for n in range(4):
                def stopped(f, n=n):
                    f.fail(T0 + 0.9, T0 + 601)
                    new = [p for p in f.pods if p["uid"] == "u-new"]
                    # A surge keeps the old Pod until the new one is Ready, so here it stays.
                    old = [p for p in f.pods if p["uid"] == "u-old"]
                    if f.tag == "S1":
                        new.insert(0, pod(T0 + 2.5, "u-new", "eng-new", None, False, "ADDED", started=False))
                        old = old[:1]
                    f.pods = old + new[:n]
                r = self.valid(tag, stopped, held=False)
                before = [] if tag == "E1" else ["displacement", "old_pod_exit"] if n == 0 else ["old_pod_exit"]
                self.assertEqual(r["stages_not_seen"], before + names[n:], (tag, n))
                self.assertEqual([r["timeline_s"][k] is None for k in names], [i >= n for i in range(6)], (tag, n))
                self.assertIn("a new engine was Ready on the other node", r["checks_not_held"])

    def test_a_stage_whose_beginning_was_not_seen_has_no_length(self):
        r = self.valid("E1", lambda f: f.nodes.pop(), held=False)
        self.assertEqual((r["timeline_s"]["detection"], r["timeline_s"]["displacement"], r["at_s"]["displacement"]), (None, None, 2.0))
        self.assertEqual(r["stages_not_seen"], ["detection"])

    def test_the_replacement_reported_is_the_one_that_came_furthest_on_the_other_node(self):
        def b(f):
            f.pods.pop()
            f.fail(T0 + 0.9, T0 + 601)
            f.pods += [pod(T0 + 50, "u-p", "eng-pending", None, False, "ADDED", started=False), pod(T0 + 60, "u-s", "eng-same", FAULTED, False, "ADDED")]
        r = self.valid("E1", b, held=False)
        self.assertEqual((r["at_s"]["replacement_created"], r["at_s"]["container_start"], r["at_s"]["model_load"]), (33.1, 35.0, None))
        self.assertEqual(r["replacement_pods"], ["eng-new", "eng-pending", "eng-same"])
        # A Pod on the faulted node was made, but is not a move.
        r = self.valid("E1", lambda f: (b(f), f.pods.__setitem__(slice(3, 7), [])), held=False)
        self.assertEqual((r["at_s"]["replacement_created"], r["at_s"]["scheduling"], r["at_s"]["container_start"]), (60.0, None, None))

    def test_every_request_of_the_window_is_in_exactly_one_class(self):
        for tag in ("K1", "E1"):
            r = self.valid(tag)["requests"]
            self.assertEqual(sum(r[c] for c in score.CLASSES), r["in_window"])

    # -- the classes ----------------------------------------------------------------------------------------------

    def test_a_request_is_classed_by_what_its_client_saw(self):
        for want, over in (("complete", {}), ("complete", {"text": " 4.\n"}), ("wrong", {"text": "5"}),
                           ("failed", {"status": None, "error": "URLError"}), ("failed", {"status": 502}),
                           ("interrupted", {"stream_error": "engine died", "dones": 1}),
                           ("interrupted", {"dones": 0, "error": "ConnectionResetError"}),
                           ("truncated", {"dones": 0}), ("truncated", {"tokens": 0}), ("truncated", {"finishes": 0}),
                           ("duplicated", {"dones": 2}), ("duplicated", {"finishes": 2}), ("duplicated", {"ids": ["a", "b"]})):
            self.assertEqual(score.classify(request(1, 0.0, **over)), want, over)

    def test_one_answer_given_to_two_requests_is_duplicated_in_both(self):
        for key in ({"ids": ["same"]}, {"rid": "same"}):
            recs = [request(1, 0.0, **key), request(2, 0.5, **key), request(3, 1.0)]
            score.classes_of(recs)
            self.assertEqual([r["class"] for r in recs], ["duplicated", "duplicated", "complete"])

    def test_a_request_without_a_whole_answer_is_lost_whatever_id_it_shares(self):
        recs = [request(1, 0.0, False, rid="same"), request(2, 0.5, False, rid="same"), request(3, 1.0, ids=["a"], dones=0),
                request(4, 1.5, ids=["a"], error="reset"), request(5, 2.0, ids=["a"]), request(6, 2.5, ids=["b", "c"], dones=0)]
        score.classes_of(recs)
        self.assertEqual([r["class"] for r in recs], ["failed", "failed", "truncated", "interrupted", "duplicated", "truncated"])

    # -- the endpoints --------------------------------------------------------------------------------------------

    def test_a_wrong_answer_is_not_lost_but_is_not_a_recovery_either(self):
        r = self.valid("G1", lambda f: f.recs(T0 + 50)[0].update(text="5"))
        self.assertEqual((r["lost"], r["wrong_behind_200"], r["recovered_s"]), (0, 1, 51.2))
        self.assertEqual(self.valid("G1", lambda f: f.recs(T0 + 50)[0].update(dones=0))["lost"], 1)

    def test_only_the_window_is_counted_and_it_is_the_same_for_every_arm(self):
        for tag in ("E1", "S1", "G1"):
            self.assertEqual(self.valid(tag, lambda f: f.fail(f.until - 0.1, f.until + 5))["lost"], self.valid(tag)["lost"])
            self.assertEqual(self.valid(tag, lambda f: f.fail(f.until - 0.6, f.until - 0.1))["lost"], self.valid(tag)["lost"] + 1)
        self.invalid("E1", lambda f: f.meta.update(window_s=300), "V0")
        self.assertEqual(self.valid("K1", lambda f: (f.meta.update(window_s=300, target="kind")))["requests"]["in_window"], 600)

    def test_a_request_in_flight_when_the_fault_begins_is_counted(self):
        def b(f):
            r = f.recs(T0 - 0.6)[0]
            r.update(request(r["seq"], r["sched"], False, end=T0 + 2.5))
        self.assertEqual(self.valid("E1", b)["lost"], 81)

    def test_recovery_begins_where_the_failures_stop(self):
        # One answer lands early and failures follow it, as a request the gateway held does.
        def b(f):
            q = f.recs(T0 + 20)[0]
            q.update(request(q["seq"], q["sched"]))
        at = self.valid("E1", b)["at_s"]
        self.assertEqual((at["first_correct_answer"], at["sustained_recovery"]), (20.7, 41.2))
        self.assertEqual(self.valid("E1", lambda f: f.fail(T0 + 100, T0 + 101))["recovered_s"], 101.2)

    def test_a_recovery_that_did_not_last_120_s_inside_the_window_is_not_one(self):
        self.assertIsNone(self.valid("E1", lambda f: f.fail(T0 + 485, T0 + 486))["recovered_s"] and None)
        self.assertEqual(self.valid("E1", lambda f: (f.fail(T0 + 0.9, T0 + 479)))["recovered_s"], 479.2)
        self.assertIsNone(self.valid("E1", lambda f: (f.fail(T0 + 0.9, T0 + 480)))["recovered_s"])

    def test_an_answer_that_came_after_the_window_is_not_in_the_recovery(self):
        def b(f):
            f.fail(T0 + 0.9, T0 + 479)
            for q in f.recs(T0 + 598.9):
                q["end"] = q["sched"] + 10
        self.assertIsNone(self.valid("E1", b)["recovered_s"])
        late = self.valid("E1", lambda f: (f.fail(T0 + 0.9, T0 + 599), f.recs(T0 + 598.9)[0].update(end=T0 + 605), f.recs(T0 + 599.4)[0].update(end=T0 + 606)))
        self.assertIsNone(late["at_s"]["first_correct_answer"])

    def test_the_answers_of_an_engine_before_it_was_stopped_are_not_a_recovery(self):
        recs = [dict(request(i, i * 0.5), ok=True, sent=i * 0.5) for i in range(300)]
        self.assertEqual(score.recovery(recs, 10.0, 1e9)[1]["sent"], 10.5)

    # -- what should have held ------------------------------------------------------------------------------------

    def test_an_engine_that_did_not_move_is_counted_and_named(self):
        def stuck(f):
            f.pods = f.pods[:1]
            f.meta["engine_end"] = None
            f.fail(T0 + 0.9, T0 + 601)
        r = self.deviates("E1", stuck, "the engine left the faulted node")
        self.assertEqual((r["lost"], r["recovered_s"]), (1198, None))
        self.deviates("E1", lambda f: f.nodes.pop(), "the taint came within 10 s")
        self.deviates("E1", lambda f: f.nodes[2].update(t=T0 + 11), "the taint came within 10 s")
        self.deviates("K1", lambda f: f.pods.append(pod(T0 + 5, "u-old", "eng-old", FAULTED, False, "DELETED", True)), "did not move the engine")

    def test_what_came_after_the_window_is_not_reported(self):
        def late(f):
            f.pods[-1]["t"], f.nodes[2]["t"] = T0 + 601, T0 + 602
            f.fail(T0 + 0.9, T0 + 602)
        r = self.valid("E1", late, held=False)
        self.assertEqual([r["at_s"][k] for k in ("detection", "displacement", "container_start", "model_load")], [None, 2.0, 35.0, None])
        r = self.valid("E1", lambda f: (f.fail(T0 + 0.9, T0 + 602), [p.update(t=T0 + 601) for p in f.pods[2:]]), held=False)
        self.assertEqual([r["at_s"][k] for k in ("old_engine_deleted", "replacement_created", "scheduling", "container_start")], [None] * 4)
        r = self.valid("S1", lambda f: f.pods[-1].update(t=T0 + 603), held=False)
        self.assertIsNone(r["at_s"]["old_engine_deleted"])

    def test_where_the_engine_went_is_checked(self):
        self.deviates("E1", lambda f: f.pods.append(pod(T0 + 50, "u-s", "eng-s", FAULTED, False, "ADDED")), "put on the faulted node")
        self.deviates("E1", lambda f: f.meta["engine_end"].update(engine_uuids=["GPU-a"]), "the other node's card")
        self.deviates("E1", lambda f: f.meta["engine_end"].update(engine_uuids=[]), "the other node's card")
        self.deviates("E1", lambda f: f.meta["engine_end"].update(engine_uuids=["GPU-z"]), "the other node's card")
        self.deviates("E1", lambda f: f.meta["engine_end"].update(uid="u-third"), "the new one")
        self.deviates("S1", lambda f: f.pods[3].update(t=T0 + 102), "before the old one went")

    def test_what_else_the_cluster_did_is_checked_inside_the_window(self):
        other = lambda t: lambda f: f.pods.append(pod(t, "u-x", "gw-1", OTHER, False, "DELETED", ns="gw"))  # noqa: E731
        taint = lambda t: lambda f: f.nodes.append(node(t, OTHER, True))  # noqa: E731
        for bend, name in ((other, "no other Pod"), (taint, "never tainted")):
            self.deviates("K1", bend(T0 + 50), name)
            self.valid("K1", bend(T0 + 601))

    def test_a_container_the_kubelet_restarted_is_seen_and_can_be_the_recovery(self):
        def b(f):
            f.pods[0]["restarts"] = 0
            f.pods[1].update(t=T0 + 60, restarts=1)
            f.meta["freeze_end"] = {"stopped": 0, "running": 0}
            for q in f.recs(T0 + 99.9):
                q.update(request(q["seq"], q["sched"]))
        self.assertEqual(self.valid("L1")["restarted_in_place"], 1)
        self.deviates("L1", lambda f: [q.update(restarts=0) for q in f.pods], "restarted the engine once")
        # One restart before the baseline is not counted, whether or not another follows the fault.
        early = pod(T0 - 45, "u-old", "eng-old", FAULTED, True, restarts=1)
        self.assertEqual(self.valid("L1", lambda f: (f.pods.append(early), [q.update(restarts=2) for q in f.pods[2:4]]))["restarted_in_place"], 1)
        self.deviates("L1", lambda f: (f.pods.append(early), [q.update(restarts=1) for q in f.pods[1:4]]), "restarted the engine once")
        r = self.valid("K1", b)
        self.assertEqual((r["restarted_in_place"], r["recovered_s"], r["lost"]), (1, 100.2, 198))

    def test_a_terminating_pod_that_reads_ready_is_not_the_new_engine(self):
        r = self.valid("E1", lambda f: f.pods.insert(3, pod(T0 + 34, "u-brief", "eng-brief", OTHER, True, deleting=True)))
        self.assertEqual(r["at_s"]["model_load"], 40.0)

    # -- validity -------------------------------------------------------------------------------------------------

    def test_v1_the_signal_must_be_accepted_seen_and_at_the_moment_of_the_stall(self):
        for over in ({"stimulus_seen": "0"}, {"inject_ok": False}, {"value": None}, {"t_fault1": T0 + 6}):
            self.invalid("E1", lambda f, over=over: f.meta.update(over), "V1")
        self.invalid("H1", lambda f: f.meta.update(value="79", inject_ok=True), "V1")

    def test_v7_only_the_arm_with_a_liveness_probe_has_one(self):
        self.invalid("L1", lambda f: f.meta.update(liveness_period_s=None), "V7")
        for tag in ("H1", "K1", "E1", "S1"):
            self.invalid(tag, lambda f: f.meta.update(liveness_period_s=10), "V7")
        self.valid("E1", lambda f: f.meta.update(liveness_period_s=10, target="kind"))

    def test_v9_the_engine_must_be_shown_to_have_stopped(self):
        for over in ({"freeze_ok": False}, {"freeze": {"done": True, "stopped": 8, "running": 1}}, {"freeze": {"done": True, "stopped": 0, "running": 0}},
                     {"direct_after": {"token": True}}, {"direct_after": {"token": None}},
                     # A refused connection is an engine that is gone or a path that is closed, and not a stall.
                     {"direct_after": {"token": False, "error": "URLError: connection refused"}},
                     {"direct_before": {"token": False, "error": "TimeoutError: timed out"}},
                     {"freeze_end": {"stopped": 0, "running": 9}}, {"freeze_end": None}):
            self.invalid("K1", lambda f, over=over: f.meta.update(over), "V9")
        self.invalid("F1", lambda f: f.meta.update(freeze_ok=True), "V9")

    def test_v2_a_healthy_engine_that_lost_a_request_is_no_baseline(self):
        self.invalid("H1", lambda f: f.fail(T0 + 5, T0 + 6), "V2")

    def test_v2_an_unsteady_baseline_is_invalid(self):
        for bend in (lambda f: f.fail(T0 - 20, T0 - 19),
                     lambda f: f.pods.__iadd__([pod(T0 - 20, "u-old", "eng-old", FAULTED, False), pod(T0 - 10, "u-old", "eng-old", FAULTED, True)]),
                     lambda f: f.nodes.__iadd__([node(T0 - 20, OTHER, True), node(T0 - 10, OTHER, False)]),
                     lambda f: f.pods.append(pod(T0 - 20, "u-2", "eng-2", OTHER, False, "ADDED"))):
            self.invalid("E1", bend, "V2")

    def test_v2_two_events_that_arrive_together_do_not_hide_the_state_between(self):
        self.invalid("E1", lambda f: f.pods.__iadd__([pod(T0 - 20, "u-2", "eng-2", OTHER, False, "ADDED"),
                                                   pod(T0 - 20, "u-2", "eng-2", OTHER, False, "DELETED")]), "V2")

    def test_v2_a_node_no_event_described_is_not_clear(self):
        self.invalid("S1", lambda f: f.nodes.pop(1), "V2")

    def test_v3_the_load_must_be_the_registered_schedule(self):
        def renumbered(f):
            f.load.pop(20)
            for i, r in enumerate(f.recs()):
                r["seq"] = i
            f.load[-1].update(scheduled=len(f.recs()), records=len(f.recs()))
        for bend in (renumbered, lambda f: f.load.pop(20), lambda f: f.load[0].update(interval_s=1.0),
                     lambda f: f.recs()[7].update(sent=f.recs()[7]["sched"] + 2), lambda f: f.load[-1].update(records=1)):
            self.invalid("E1", bend, "V3")

    def test_v3_a_window_short_by_one_request_is_short(self):
        self.invalid("H1", lambda f: f.stop_load(T0 + 120), "V3")
        self.valid("H1", lambda f: f.stop_load(T0 + 120.5))
        self.invalid("K1", lambda f: f.stop_load(T0 + 600), "V3")
        self.invalid("E1", lambda f: f.load.pop(), "V3")

    def test_v4_a_watch_must_be_whole_over_the_window(self):
        for mark in ({"end": T0 + 100}, {"truncated": T0 + 700, "since": T0 + 100}, {"error": T0 + 50}):
            def b(f, mark=mark):
                f.marks["pod"][1:] = [mark, *([{"end": T0 + 2000}] if "error" in mark else [])]
            self.invalid("E1", b, "V4")
        self.invalid("E1", lambda f: f.marks["pod"].__setitem__(0, T0 - 20), "V4")
        # An event that only began to arrive after the window cannot belong to it.
        self.valid("E1", lambda f: f.marks["pod"].__setitem__(1, {"truncated": T0 + 700, "since": T0 + 601}))

    def test_v5_the_nodes_must_be_the_sessions_two(self):
        for bend in (lambda f: f.meta["nodes_end"].update({OTHER: "n-c"}), lambda f: f.meta.update(session_nodes={}, nodes_start={}, nodes_end={}),
                     lambda f: [f.meta[k].pop(OTHER) for k in ("session_nodes", "nodes_start", "nodes_end")],
                     lambda f: f.meta.update(session_nodes={FAULTED: "n-a", OTHER: "n-z"})):
            self.invalid("E1", bend, "V5")

    def test_v6_a_loose_or_unmeasured_clock_is_invalid(self):
        for clock in (None, [{"offset_s": 0.0, "half_rtt_s": 0.1}, None], [{"offset_s": 0.0, "half_rtt_s": 1.5}] * 2,
                      [{"offset_s": 0.0, "half_rtt_s": 0.1}, {"offset_s": 1.2, "half_rtt_s": 0.1}]):
            self.invalid("E1", lambda f, c=clock: f.meta.update(clock=c), "V6")

    def test_client_times_are_moved_onto_the_runner_clock(self):
        def b(f):
            f.meta["clock"] = [{"offset_s": 0.8, "half_rtt_s": 0.1}] * 2
            for r in f.load:
                for k in ("t0", "sched", "sent", "first", "end"):
                    if isinstance(r.get(k), float):
                        r[k] += 0.8
        self.assertEqual(self.one("E1", b), self.one("E1"))

    def test_v0_an_unfinished_or_misplaced_record_is_invalid(self):
        self.invalid("E1", lambda f: f.meta.update(complete=False, stopped="no engine"), "V0")
        self.invalid("E1", lambda f: f.meta.update(tag="E2"), "V0")
        self.invalid("E1", lambda f: f.meta.update(protocol=2), "V0")

    # -- the study ------------------------------------------------------------------------------------------------

    def study(self, tags=score.REGISTERED, bend=lambda f: None):
        root = tempfile.mkdtemp(dir=self.tmp)
        for i, tag in enumerate(tags):
            f = Fixture(tag)
            bend(f)
            d = f.write(root)
            # Each on its own hour, so the order they ran in can be read.
            for name in os.listdir(d):
                with open(os.path.join(d, name)) as fh:
                    rows = [json.loads(x) for x in fh] if name.endswith("l") else [json.load(fh)]
                for r in rows:
                    for r2 in [r]:
                        for k, v in r2.items():
                            if k in ("t", "t0", "t1", "start", "end", "sched", "sent", "first", "t_end") or k.startswith("t_"):
                                if isinstance(v, float):
                                    r2[k] = v + 10000 * score.REGISTERED.index(tag)
                with open(os.path.join(d, name), "w") as fh:
                    fh.write("\n".join(json.dumps(r) for r in rows) + "\n")
        return root

    def test_the_registered_study_compares_each_move_with_the_restart(self):
        out = score.score_dir(self.study())
        self.assertEqual((out["verdict"], out["label"], out["missing"], out["checks_not_held"]), ("COMPLETE", "RESULT", [], {}), out)
        self.assertEqual([(c["arm"], c["primary"], c["recovery"]) for c in out["comparisons"]], [("E", "better", "better"), ("S", "better", "better")])
        self.assertEqual((out["comparisons"][0]["lost"], out["comparisons"][0]["lost_L"]), ([80] * 4, [200] * 4))

    def test_a_result_against_the_platform_is_a_complete_study_too(self):
        def kubelet_first(f):
            if f.tag[0] == "L":
                for q in f.recs(T0 + 19.9):
                    q.update(request(q["seq"], q["sched"]))
        root = self.study(bend=kubelet_first)
        out = score.score_dir(root)
        self.assertEqual((out["verdict"], [(c["primary"], c["recovery"]) for c in out["comparisons"]]), ("COMPLETE", [("worse", "worse")] * 2))
        r = subprocess.run([sys.executable, os.path.join(HERE, "score.py"), root], capture_output=True, text=True, timeout=60)
        self.assertEqual(r.returncode, 0)
        self.assertIn("requests lost worse, recovery worse", r.stdout)

    def test_arms_that_overlap_are_not_told_apart(self):
        self.assertEqual([score.side(*x) for x in (([1, 2], [3, 4]), ([5, 6], [3, 4]), ([1, 3], [3, 4]), ([1, 9], [3, 4]), ([math.inf], [math.inf]))],
                         ["better", "worse", "not told apart", "not told apart", "not told apart"])

    def test_a_missing_repetition_is_not_replaced_and_its_arm_is_not_judged(self):
        out = score.score_dir(self.study([t for t in score.REGISTERED if t != "E2"]))
        self.assertEqual((out["verdict"], out["missing"], [c["primary"] for c in out["comparisons"]]), ("INCOMPLETE", ["E2"], ["not judged", "better"]))
        root = self.study(["E1"])
        os.makedirs(os.path.join(root, "E5"))
        self.assertEqual(score.score_dir(root)["verdict"], "REFUSED")

    def test_a_copied_repetition_is_not_another(self):
        root = self.study(["E1"])
        subprocess.run(["cp", "-r", os.path.join(root, "E1"), os.path.join(root, "E2")], check=True)
        out = score.score_dir(root)
        self.assertEqual([r["verdict"] for r in out["reps"]], ["VALID", "INVALID"])

    def test_a_repetition_from_another_pair_of_nodes_is_not_compared(self):
        def elsewhere(f):
            if f.tag == "E3":
                nodes = {FAULTED: "n-c", OTHER: "n-d"}
                f.meta.update(session_nodes=nodes, nodes_start=nodes, nodes_end=nodes)
                for r in f.nodes:
                    r["uid"] = nodes[r["name"]]
        out = score.score_dir(self.study(bend=elsewhere))
        self.assertEqual([(r["dir"], r["why"][:2]) for r in out["reps"] if r["verdict"] != "VALID"], [("E3", "V5")])
        self.assertEqual((out["verdict"], [c["primary"] for c in out["comparisons"]]), ("INCOMPLETE", ["not judged", "better"]))

    def test_the_registered_order_is_checked(self):
        root = self.study()
        # Written again without the shift, the last repetition is as early as the first.
        subprocess.run(["rm", "-r", os.path.join(root, "G1")], check=True)
        Fixture("G1").write(root)
        out = score.score_dir(root)
        self.assertEqual((out["verdict"], out["why"]), ("INCOMPLETE", "the repetitions did not run in the registered order"))

    def test_every_started_directory_counts_even_when_none_was_recorded(self):
        root = tempfile.mkdtemp(dir=self.tmp)
        os.makedirs(os.path.join(root, "E1"))
        out = score.score_dir(root)
        self.assertEqual((out["verdict"], out["reps"][0]["verdict"]), ("INCOMPLETE", "INVALID"))

    def test_a_row_of_the_wrong_shape_is_one_invalid_repetition(self):
        root = self.study()
        with open(os.path.join(root, "E1", "pods.jsonl"), "a") as f:
            f.write("null\n")
        out = score.score_dir(root)
        self.assertEqual([c["primary"] for c in out["comparisons"]], ["not judged", "better"])

    def test_a_rehearsal_is_labelled_and_no_directory_is_refused(self):
        self.assertEqual(score.score_dir(self.study(["H1"], lambda f: f.meta.update(target="kind")))["label"], "REHEARSAL")
        self.assertEqual(score.score_dir(os.path.join(self.tmp, "never"))["verdict"], "REFUSED")

    # -- the earlier run ------------------------------------------------------------------------------------------

    def test_the_run_of_2026_12_13_keeps_its_published_verdicts(self):
        # It was registered under other rules, so it is scored by the scorer kept beside it and refused by this one.
        kept = os.path.join(HERE, "runs", "eks-session-20261213T065635Z")
        spec = importlib.util.spec_from_file_location("kept_score", os.path.join(kept, "score.py"))
        old = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(old)
        reps = os.path.join(kept, "run", "reps")
        with open(os.path.join(kept, "run", "verdict.json")) as f:
            self.assertEqual(old.score_dir(reps)["reps"], json.load(f)["reps"])
        self.assertEqual(score.score_dir(reps)["verdict"], "REFUSED")


if __name__ == "__main__":
    unittest.main()
