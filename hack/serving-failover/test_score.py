"""Tests for score.py: a passing repetition of each arm, and each rule shown to fail on a copy bent one way."""

import importlib.util
import json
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


def pod(t, uid, name, node, ready, typ="MODIFIED", deleting=False, instance="eng", started=True, ns="failover"):
    return {"t": t, "type": typ, "uid": uid, "name": name, "ns": ns, "node": node, "ready": ready, "deleting": deleting,
            "phase": "Running", "started": started, "labels": {"app.kubernetes.io/instance": instance}}


def node(t, name, taint, typ="MODIFIED", uid=None):
    return {"t": t, "type": typ, "name": name, "uid": uid or NODES[name], "gpu_fault_taint": taint, "ready": True}


def nh(t, name, **ann):
    return {"t": t, "type": "MODIFIED", "name": "nh-" + name, "node": name, "ann": {k.replace("_", "-"): v for k, v in ann.items()}}


class Fixture:
    """One repetition's evidence, which a test bends in place before it is written."""

    def __init__(self, tag):
        arm = tag[0]
        self.tag = tag
        self.end = T0 + {"N": 131, "B": 131, "C": 601, "D": 601}.get(arm, 170 if arm == "E" else 200)
        clear = self.end + 1
        stop = clear + 30
        self.meta = {
            "protocol": 2, "tag": tag, "target": "eks", "complete": True, "session_nodes": dict(NODES),
            "nodes_start": dict(NODES), "nodes_end": dict(NODES), "faulted": FAULTED, "other": OTHER,
            "cards": {FAULTED: "GPU-a", OTHER: "GPU-b"}, "old_pod": dict(OLD), "engine_ns": "failover", "engine": "eng",
            "runner_ns": "failover-client", "value": score.VALUES[arm], "inject_ok": True, "stimulus_seen": score.VALUES[arm],
            "t_inj0": T0, "t_inj1": T0 + 0.2, "t_window_end": self.end, "t_clear0": clear, "clear_ok": True,
            "clock": [{"offset_s": 0.0, "half_rtt_s": 0.1}] * 2}
        self.pods = [pod(T0 - 50, OLD["uid"], OLD["name"], FAULTED, True, "ADDED")]
        self.nodes = [node(T0 - 50, FAULTED, False, "ADDED"), node(T0 - 50, OTHER, False, "ADDED")]
        self.nodehealths = [nh(T0 - 50, FAULTED, reading="GPU-a/DCGM_FI_DEV_ECC_SBE_VOL_TOTAL=0", reading_at="1"), nh(T0 - 50, OTHER)]
        fail = None
        if arm in "CDES":
            self.nodes += [node(T0 + 1.5, FAULTED, True), node(clear + 1.5, FAULTED, False)]
        if arm == "B":
            self.nodehealths.append(nh(T0 + 1.2, FAULTED, reading="GPU-a/DCGM_FI_DEV_XID_ERRORS=0,GPU-a/DCGM_FI_DEV_ECC_SBE_VOL_TOTAL=1", reading_at="2"))
        if arm in "ES":
            self.nodehealths.append(nh(T0 + 2, FAULTED, serving_displaced_at="x"))
            self.meta["return_probe"] = {"ok": True, "node": FAULTED, "phase": "Succeeded", "t_end": clear + 20}
        if arm == "E":
            self.pods += [pod(T0 + 2, "u-old", "eng-old", FAULTED, False, deleting=True),
                          pod(T0 + 3, "u-old", "eng-old", FAULTED, False, "DELETED", True),
                          pod(T0 + 3.1, "u-new", "eng-new", None, False, "ADDED", started=False),
                          pod(T0 + 3.2, "u-new", "eng-new", OTHER, False, started=False),
                          pod(T0 + 5, "u-new", "eng-new", OTHER, False),
                          pod(T0 + 40, "u-new", "eng-new", OTHER, True)]
            fail = (T0 + 1.9, T0 + 41)
        if arm == "S":
            self.pods += [pod(T0 + 3, "u-new", "eng-new", OTHER, False, "ADDED", started=False),
                          pod(T0 + 5, "u-new", "eng-new", OTHER, False),
                          pod(T0 + 40, "u-new", "eng-new", OTHER, True),
                          pod(T0 + 40.5, "u-old", "eng-old", FAULTED, True, deleting=True),
                          pod(T0 + 71, "u-old", "eng-old", FAULTED, False, "DELETED", True)]
        if arm in "ES":
            a = 45 if arm == "E" else 73
            self.meta["gpu_samples"] = [self.sample(T0 + a, 10), self.sample(self.end - 2, 10 + 2 * (self.end - 2 - T0 - a))]
        self.load = load_rows(T0 - 40, stop, lambda t: fail and fail[0] < t < fail[1])
        self.marks = {k: [T0 - 60, {"end": T0 + 2000}] for k in FILES}

    @staticmethod
    def sample(t, success):
        return {"pod": "eng-new", "pod_uid": "u-new", "t0": t, "t1": t + 0.5, "success": float(success),
                "engine_uuids": ["GPU-b"], "faulted_uuids": ["GPU-a"], "other_uuids": ["GPU-b"]}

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

    def rule(self, tag, bend, verdict, prefix):
        r = self.one(tag, bend)
        self.assertEqual((r["verdict"], r.get("why", "")[:len(prefix)]), (verdict, prefix), r)
        return r

    def passes(self, tag, bend=None):
        r = self.one(tag, bend)
        self.assertEqual(r["verdict"], "PASS", r)
        return r

    # -- the registered shapes ------------------------------------------------------------------------------------

    def test_each_arm_passes_on_its_registered_shape(self):
        for tag in ("N1", "B1", "C1", "E1", "D1", "S1"):
            self.passes(tag)

    def test_the_recovery_is_reported_in_its_five_parts(self):
        r = self.passes("E1")
        self.assertEqual(r["detect_s"], [1.3, 1.5])
        self.assertEqual(r["timeline_s"], {"detection": 1.5, "displacement": 1.6, "scheduling": 0.1, "container_start": 1.8,
                                           "model_load": 35.0, "first_correct_answer": 1.2, "sustained_recovery": 0.0})
        # Ready was at 40 s, and neither the first answer nor the recovery is counted from it.
        self.assertEqual((r["at_s"]["model_load"], r["at_s"]["first_correct_answer"]), (40.0, 41.2))

    def test_every_request_of_the_window_is_in_exactly_one_class(self):
        r = self.passes("E1")["requests"]
        self.assertEqual(sum(r[c] for c in score.CLASSES), r["in_window"])
        self.assertEqual(r["failed"], 78)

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

    def test_a_truncated_or_wrong_answer_is_not_a_recovery(self):
        for over in ({"dones": 0}, {"text": "5"}):
            self.rule("S1", lambda f: f.recs(T0 + 10)[0].update(over), "FAIL", "P7")

    # -- E and S --------------------------------------------------------------------------------------------------

    def test_p1_a_late_or_missing_taint_fails(self):
        self.rule("E1", lambda f: f.nodes[2].update(t=T0 + 11), "FAIL", "P1")
        self.rule("E1", lambda f: f.nodes.pop(2), "FAIL", "P1")

    def test_p2_an_engine_that_never_leaves_fails(self):
        def b(f):
            f.pods = f.pods[:1]
            f.end = f.meta["t_window_end"] = T0 + 1050
            f.load = load_rows(T0 - 40, T0 + 1080)
        self.rule("E1", b, "FAIL", "P2")

    def test_p2_a_replacement_on_the_faulted_node_fails_until_the_taint_is_gone(self):
        stray = lambda t: lambda f: f.pods.append(pod(t, "u-stray", "eng-stray", FAULTED, False, "ADDED"))  # noqa: E731
        self.rule("E1", stray(T0 + 5), "FAIL", "P2")
        # The clear is asked for at +171 s and the taint goes at +172.5 s; the node is quarantined in between.
        self.rule("E1", stray(T0 + 172), "FAIL", "P2")
        self.passes("E1", stray(T0 + 173))

    def test_p2_needs_the_pods_to_have_been_watched_until_the_taint_was_gone(self):
        self.rule("E1", lambda f: f.marks["pod"].__setitem__(1, {"end": T0 + 172}), "INVALID", "V4")
        self.passes("E1", lambda f: f.marks["pod"].__setitem__(1, {"end": T0 + 173}))

    def test_p2_a_terminating_pod_that_reads_ready_is_not_the_new_engine(self):
        def b(f):
            f.pods.insert(3, pod(T0 + 4, "u-brief", "eng-brief", OTHER, True, deleting=True))
        self.assertEqual(self.passes("E1", b)["at_s"]["model_load"], 40.0)

    def test_another_pod_beside_the_engine_is_not_the_engine(self):
        def b(f):
            f.pods += [pod(T0 - 55, "u-h", "helper", OTHER, True, "ADDED", instance="helper"),
                       pod(T0 + 5, "u-j", "job", FAULTED, False, "ADDED", instance="batch"),
                       pod(T0 - 40, "u-g", "gateway", FAULTED, True, "ADDED", ns="gw")]
        self.passes("E1", b)

    def test_p4_recovery_begins_where_the_failures_stop(self):
        # One answer lands early and failures follow it, as a request the gateway held does.
        def b(f):
            r = f.recs(T0 + 20)[0]
            r.update(request(r["seq"], r["sched"]))
        r = self.passes("E1", b)
        self.assertEqual((r["at_s"]["first_correct_answer"], r["at_s"]["sustained_recovery"]), (20.7, 41.2))

    def test_p4_a_failure_after_the_first_answer_moves_the_recovery(self):
        r = self.rule("E1", lambda f: f.fail(T0 + 100, T0 + 101), "INVALID", "V3")
        # The load ended before 120 s had passed again, and the count of what failed is still there.
        self.assertEqual(r["requests"]["failed"], 79)

    def test_p4_no_recovery_in_a_whole_window_fails(self):
        def b(f):
            f.end = f.meta["t_window_end"] = T0 + 1050
            f.load = load_rows(T0 - 40, T0 + 1080, lambda t: t > T0 + 1.9)
        self.rule("E1", b, "FAIL", "P4")

    def test_p4_the_recovery_begins_when_its_first_answer_is_there(self):
        # Sent at 899 s and answered at 915 s, the first answer is not there within 900 s.
        def b(f, took):
            f.end = f.meta["t_window_end"] = T0 + 1050
            f.meta.update(t_clear0=f.end + 1, target="kind")
            f.meta["return_probe"]["t_end"] = f.end + 20
            f.nodes[3]["t"] = f.end + 2
            f.load = load_rows(T0 - 40, T0 + 1100, lambda t: T0 + 1.9 < t < T0 + 899)
            f.recs(T0 + 898.9)[0]["end"] = T0 + 899 + took
        self.rule("E1", lambda f: b(f, 16), "FAIL", "P4")
        self.passes("E1", lambda f: b(f, 0.5))

    def test_p4_a_missing_record_is_not_a_late_recovery(self):
        def b(f):
            f.end = f.meta["t_window_end"] = T0 + 1050
            f.meta["t_clear0"] = f.end + 1
            f.load = load_rows(T0 - 40, T0 + 1100, lambda t: T0 + 1.9 < t < T0 + 910)
        self.rule("E1", b, "FAIL", "P4")
        self.rule("E1", lambda f: (b(f), f.load.pop(1000)), "INVALID", "V3")

    def test_p4_a_load_that_stopped_before_the_handoff_shows_nothing(self):
        self.rule("E1", lambda f: f.stop_load(T0 + 2), "INVALID", "V3")
        self.rule("S1", lambda f: f.stop_load(T0 + 60), "INVALID", "V3")

    def test_the_handoff_boundary_is_strict(self):
        # A request sent at the very moment the old Pod went may still have been its.
        recs = [dict(request(i, i * 0.5), ok=True, sent=i * 0.5) for i in range(300)]
        self.assertEqual(score.recovery(recs, 10.0)[1]["sent"], 10.5)

    def test_p3_the_card_and_the_engines_own_count(self):
        gpu = lambda **over: lambda f: f.meta["gpu_samples"][1].update(over)  # noqa: E731
        self.rule("E1", gpu(engine_uuids=["GPU-a"]), "FAIL", "P3")
        # The counter rose, but by fewer answers than the client got from it.
        self.rule("E1", gpu(success=20.0), "FAIL", "P3")
        for over in ({"success": None}, {"success": float("nan")}, {"engine_uuids": []}, {"other_uuids": ["GPU-b", "GPU-c"]},
                     {"pod_uid": "u-old"}, {"t1": T0 + 171}):
            self.rule("E1", gpu(**over), "INVALID", "V8")
        self.rule("E1", lambda f: f.meta["gpu_samples"][0].update(t0=T0 + 2), "INVALID", "V8")

    def test_p3_is_asked_of_every_paid_repetition(self):
        self.rule("S1", lambda f: f.meta.pop("gpu_samples"), "INVALID", "V8")
        self.passes("S1", lambda f: (f.meta.pop("gpu_samples"), f.meta.update(target="kind")))
        self.rule("S1", lambda f: f.meta.pop("target"), "INVALID", "V0")

    def test_p5_the_clear_must_be_what_took_the_taint_off(self):
        self.rule("E1", lambda f: f.nodes.pop(), "FAIL", "P5")
        self.rule("E1", lambda f: f.nodes.insert(3, node(T0 + 100, FAULTED, False)), "FAIL", "P5")
        self.rule("E1", lambda f: f.meta.update(clear_ok=False), "INVALID", "V1")
        # A node that was deleted has no taint either, and that is not a clear.
        self.rule("E1", lambda f: f.nodes[3].update(type="DELETED"), "FAIL", "P5")

    def test_p5_the_probe_is_timed_from_the_clear(self):
        self.rule("E1", lambda f: f.meta["return_probe"].update(t_end=T0 + 171 + 125), "FAIL", "P5")
        self.rule("E1", lambda f: f.meta.update(return_probe={"ok": False}), "FAIL", "P5")

    def test_p5_a_watch_that_ended_before_the_clear_deadline_is_invalid(self):
        def b(f):
            f.nodes.pop()
            f.marks["node"][1] = {"end": T0 + 175}
        self.rule("E1", b, "INVALID", "V4")

    def test_p6_is_judged_inside_the_window_only(self):
        other = lambda t: lambda f: f.pods.append(pod(t, "u-x", "gw-1", OTHER, False, "DELETED", ns="gw"))  # noqa: E731
        taint = lambda t: lambda f: f.nodes.append(node(t, OTHER, True))  # noqa: E731
        for bend in (other, taint):
            self.rule("S1", bend(T0 + 50), "FAIL", "P6")
            self.passes("S1", bend(T0 + 201))

    def test_p7_a_surge_that_drops_or_breaks_first_fails(self):
        self.rule("S1", lambda f: f.fail(T0 + 10, T0 + 10.6), "FAIL", "P7")
        self.rule("S1", lambda f: f.pods[3].update(t=T0 + 72), "FAIL", "P7")

    def test_a_shown_failure_stands_when_the_end_of_the_evidence_is_lost(self):
        def b(f):
            f.fail(T0 + 10, T0 + 10.6)
            f.load.pop()
            f.meta.pop("gpu_samples")
        self.rule("S1", b, "FAIL", "P7")
        self.rule("S1", lambda f: f.load.pop(), "INVALID", "V3")

    def test_a_request_in_flight_at_the_injection_is_judged_not_baseline(self):
        def b(f):
            r = f.recs(T0 - 0.6)[0]
            r.update(request(r["seq"], r["sched"], False, end=T0 + 2.5))
        self.assertEqual(self.passes("E1", b)["requests"]["failed"], 79)
        self.rule("S1", b, "FAIL", "P7")

    # -- C and D --------------------------------------------------------------------------------------------------

    def test_q1_and_q2(self):
        self.rule("C1", lambda f: f.nodes.pop(2), "FAIL", "Q1")
        self.rule("D1", lambda f: f.pods.append(pod(T0 + 5, "u-old", "eng-old", FAULTED, False, "DELETED", True)), "FAIL", "Q2")
        self.rule("C1", lambda f: f.nodehealths.append(nh(T0 + 5, FAULTED, serving_displaced_at="now")), "FAIL", "Q2")

    def test_q2_a_mark_left_from_before_or_after_the_window_is_not_this_one(self):
        def b(f):
            f.nodehealths[0]["ann"]["serving-displaced-at"] = "earlier"
            f.nodehealths += [nh(T0 + 5, FAULTED, serving_displaced_at="earlier"), nh(T0 + 700, FAULTED, serving_displaced_at="later")]
        self.passes("C1", b)

    def test_a_paid_control_is_never_shorter_than_registered(self):
        short = lambda f: f.meta.update(t_window_end=T0 + 300, t_clear0=T0 + 602)  # noqa: E731
        self.rule("C1", short, "INVALID", "V4")
        self.passes("C1", lambda f: (short(f), f.meta.update(target="kind")))

    def test_the_control_reports_what_the_client_saw(self):
        r = self.passes("C1", lambda f: f.fail(T0 + 10, T0 + 11.4))
        self.assertEqual((r["requests"]["failed"], r["on_flagged_card_s"]), (2, 599.5))

    # -- N and B --------------------------------------------------------------------------------------------------

    def test_a_quiet_arm_that_was_not_quiet_fails(self):
        self.rule("N1", lambda f: f.nodes.append(node(T0 + 5, OTHER, True)), "FAIL", "N1")
        self.rule("N1", lambda f: f.pods.append(pod(T0 + 5, "u-old", "eng-old", FAULTED, False, "DELETED", True)), "FAIL", "N2")
        self.rule("N1", lambda f: f.fail(T0 + 5, T0 + 6), "FAIL", "N3")
        # What happens after the 120 s that are judged is not in them.
        self.passes("N1", lambda f: (f.nodes.append(node(T0 + 125, OTHER, True)), f.fail(T0 + 121, T0 + 122)))

    def test_v7_the_benign_value_must_be_read_afresh_from_the_faulted_card(self):
        self.rule("B1", lambda f: f.nodehealths.pop(), "INVALID", "V7")
        self.rule("B1", lambda f: f.nodehealths[2].update(t=T0 + 125), "INVALID", "V7")
        self.rule("B1", lambda f: f.nodehealths[2]["ann"].update(reading="GPU-z/" + score.BENIGN), "INVALID", "V7")
        self.rule("B1", lambda f: f.nodehealths[2]["ann"].update({"reading-at": "1"}), "INVALID", "V7")
        self.rule("B1", lambda f: f.nodehealths[0]["ann"].update(reading="GPU-a/" + score.BENIGN), "INVALID", "V7")

    # -- validity -------------------------------------------------------------------------------------------------

    def test_v1_the_stimulus_must_be_accepted_and_seen(self):
        self.rule("E1", lambda f: f.meta.update(stimulus_seen="0"), "INVALID", "V1")
        self.rule("E1", lambda f: f.meta.update(inject_ok=False), "INVALID", "V1")
        self.rule("E1", lambda f: (f.meta.pop("value"), f.meta.pop("stimulus_seen")), "INVALID", "V1")

    def test_v2_an_unsteady_baseline_is_invalid(self):
        for bend in (lambda f: f.fail(T0 - 20, T0 - 19),
                     lambda f: f.pods.__iadd__([pod(T0 - 20, "u-old", "eng-old", FAULTED, False), pod(T0 - 10, "u-old", "eng-old", FAULTED, True)]),
                     lambda f: f.nodes.__iadd__([node(T0 - 20, OTHER, True), node(T0 - 10, OTHER, False)]),
                     lambda f: f.pods.append(pod(T0 - 20, "u-2", "eng-2", OTHER, False, "ADDED"))):
            self.rule("E1", bend, "INVALID", "V2")

    def test_v2_two_events_that_arrive_together_do_not_hide_the_state_between(self):
        self.rule("E1", lambda f: f.pods.__iadd__([pod(T0 - 20, "u-2", "eng-2", OTHER, False, "ADDED"),
                                                   pod(T0 - 20, "u-2", "eng-2", OTHER, False, "DELETED")]), "INVALID", "V2")

    def test_v2_a_node_no_event_described_is_not_clear(self):
        self.rule("S1", lambda f: f.nodes.pop(1), "INVALID", "V2")

    def test_v3_the_load_must_be_the_registered_schedule(self):
        def renumbered(f):
            f.load.pop(20)
            for i, r in enumerate(f.recs()):
                r["seq"] = i
            f.load[-1].update(scheduled=len(f.recs()), records=len(f.recs()))
        for bend in (renumbered, lambda f: f.load.pop(20), lambda f: f.load[0].update(interval_s=1.0),
                     lambda f: f.recs()[7].update(sent=f.recs()[7]["sched"] + 2), lambda f: f.load[-1].update(records=1)):
            self.rule("E1", bend, "INVALID", "V3")

    def test_v3_a_window_short_by_one_request_is_short(self):
        self.rule("N1", lambda f: f.stop_load(T0 + 120), "INVALID", "V3")
        self.passes("N1", lambda f: f.stop_load(T0 + 120.5))
        self.rule("C1", lambda f: f.stop_load(T0 + 600), "INVALID", "V3")

    def test_v4_a_watch_must_be_whole_over_the_window(self):
        for mark in ({"end": T0 + 100}, {"truncated": T0 + 300, "since": T0 + 100}, {"error": T0 + 50}):
            def b(f, mark=mark):
                f.marks["pod"][1:] = [mark, *([{"end": T0 + 2000}] if "error" in mark else [])]
            self.rule("E1", b, "INVALID", "V4")
        self.rule("E1", lambda f: f.marks["pod"].__setitem__(0, T0 - 20), "INVALID", "V4")
        # An event that only began to arrive after the window cannot belong to it.
        self.passes("E1", lambda f: f.marks["pod"].__setitem__(1, {"truncated": T0 + 300, "since": T0 + 299}))

    def test_v5_the_nodes_must_be_the_sessions_two(self):
        for bend in (lambda f: f.meta["nodes_end"].update({OTHER: "n-c"}), lambda f: f.meta.update(session_nodes={}, nodes_start={}, nodes_end={}),
                     lambda f: [f.meta[k].pop(OTHER) for k in ("session_nodes", "nodes_start", "nodes_end")],
                     lambda f: f.meta.update(session_nodes={FAULTED: "n-a", OTHER: "n-z"})):
            self.rule("E1", bend, "INVALID", "V5")

    def test_v6_a_loose_or_unmeasured_clock_is_invalid(self):
        for clock in (None, [{"offset_s": 0.0, "half_rtt_s": 0.1}, None], [{"offset_s": 0.0, "half_rtt_s": 1.5}] * 2,
                      [{"offset_s": 0.0, "half_rtt_s": 0.1}, {"offset_s": 1.2, "half_rtt_s": 0.1}]):
            self.rule("E1", lambda f, c=clock: f.meta.update(clock=c), "INVALID", "V6")

    def test_client_times_are_moved_onto_the_runner_clock(self):
        def b(f):
            f.meta["clock"] = [{"offset_s": 0.8, "half_rtt_s": 0.1}] * 2
            for r in f.load:
                for k in ("t0", "sched", "sent", "first", "end"):
                    if isinstance(r.get(k), float):
                        r[k] += 0.8
        self.assertEqual(self.one("E1", b), self.one("E1"))

    def test_v0_an_unfinished_or_misplaced_record_is_invalid(self):
        self.rule("E1", lambda f: f.meta.update(complete=False, stopped="no engine"), "INVALID", "V0")
        self.rule("E1", lambda f: f.meta.update(tag="E2"), "INVALID", "V0")
        self.rule("E1", lambda f: f.meta.update(protocol=1), "INVALID", "V0")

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
                    for r2 in [r, r.get("return_probe") or {}, *(r.get("gpu_samples") or [])]:
                        for k, v in r2.items():
                            if k in ("t", "t0", "t1", "start", "end", "sched", "sent", "first", "t_end") or k.startswith("t_"):
                                if isinstance(v, float):
                                    r2[k] = v + 10000 * score.REGISTERED.index(tag)
                with open(os.path.join(d, name), "w") as fh:
                    fh.write("\n".join(json.dumps(r) for r in rows) + "\n")
        return root

    def test_the_registered_study_can_pass_and_pairs_each_baseline(self):
        out = score.score_dir(self.study())
        self.assertEqual((out["verdict"], out["label"], out["missing"]), ("PASS", "RESULT", []), out)
        self.assertEqual([p["pair"] for p in out["pairs"]], ["C1-E1", "C2-E2", "C3-E3", "D1-S1", "D2-S2", "D3-S3"])
        self.assertTrue(all(p["usable"] for p in out["pairs"]))
        self.assertEqual((out["pairs"][0]["on_not_complete"], out["pairs"][0]["off_not_complete"]), (78, 0))

    def test_a_missing_repetition_is_not_replaced(self):
        out = score.score_dir(self.study([t for t in score.REGISTERED if t != "E2"]))
        self.assertEqual((out["verdict"], out["arms"]["E"], out["missing"]), ("NOT PASS", "UNJUDGED", ["E2"]))
        root = self.study(["E1"])
        os.makedirs(os.path.join(root, "E4"))
        self.assertEqual(score.score_dir(root)["verdict"], "REFUSED")

    def test_a_copied_repetition_is_not_another(self):
        root = self.study(["E1"])
        subprocess.run(["cp", "-r", os.path.join(root, "E1"), os.path.join(root, "E2")], check=True)
        out = score.score_dir(root)
        self.assertEqual([r["verdict"] for r in out["reps"]], ["PASS", "INVALID"])

    def test_the_registered_order_is_checked(self):
        root = self.study()
        # Written again without the shift, the last repetition is as early as the first.
        subprocess.run(["rm", "-r", os.path.join(root, "S3")], check=True)
        Fixture("S3").write(root)
        out = score.score_dir(root)
        self.assertEqual((out["verdict"], out["why"]), ("NOT PASS", "the repetitions did not run in the registered order"))

    def test_every_started_directory_counts_even_when_none_was_recorded(self):
        root = tempfile.mkdtemp(dir=self.tmp)
        os.makedirs(os.path.join(root, "E1"))
        out = score.score_dir(root)
        self.assertEqual((out["verdict"], out["arms"]["E"], out["reps"][0]["verdict"]), ("NOT PASS", "UNJUDGED", "INVALID"))

    def test_a_row_of_the_wrong_shape_is_one_invalid_repetition(self):
        root = self.study()
        with open(os.path.join(root, "E1", "pods.jsonl"), "a") as f:
            f.write("null\n")
        out = score.score_dir(root)
        self.assertEqual((out["arms"]["E"], out["arms"]["S"]), ("UNJUDGED", "PASS"))

    def test_a_rehearsal_is_labelled_and_no_directory_is_refused(self):
        self.assertEqual(score.score_dir(self.study(["N1"], lambda f: f.meta.update(target="kind")))["label"], "REHEARSAL")
        self.assertEqual(score.score_dir(os.path.join(self.tmp, "never"))["verdict"], "REFUSED")

    # -- the runner's own question ---------------------------------------------------------------------------------

    def progress(self, rows, after, tail=""):
        path = os.path.join(self.tmp, "live.jsonl")
        with open(path, "w") as f:
            f.write("".join(json.dumps(r) + "\n" for r in rows) + tail)
        r = subprocess.run([sys.executable, os.path.join(HERE, "score.py"), "--progress", path, "--after", str(after)],
                           capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 0, r.stderr)
        return r.stdout.strip()

    def test_progress_needs_120_s_with_every_request_accounted_for(self):
        rows = load_rows(0.0, 200.0, lambda t: t < 20)[:-1]
        self.assertEqual(self.progress(rows[:41], 0.0), "waiting")
        self.assertEqual(self.progress(rows[:100], 0.0, '{"seq": 9'), "answered")
        self.assertEqual(self.progress(rows[:282], 0.0), "sustained")
        # One request is still in flight, and it may yet fail.
        self.assertEqual(self.progress(rows[:100] + rows[101:282], 0.0), "answered")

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
        self.assertEqual({r["verdict"] for r in score.score_dir(reps)["reps"]}, {"INVALID"})


if __name__ == "__main__":
    unittest.main()
