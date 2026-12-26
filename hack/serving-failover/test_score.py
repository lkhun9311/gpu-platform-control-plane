"""Tests for score.py: a passing repetition of each arm, and each rule shown to fail on a copy bent one way."""

import copy
import glob
import json
import os
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402

T0 = 1000.0
HERE = os.path.dirname(os.path.abspath(__file__))
FAULTED, OTHER = "gpu-a", "gpu-b"
OLD = {"name": "eng-old", "uid": "u-old"}


def load_rows(start, end, interval, fail=lambda t: False):
    rows = [{"start": True, "t0": start, "interval_s": interval, "timeout_s": 30}]
    n = int((end - start) / interval)
    for i in range(n):
        s = start + i * interval
        ok = not fail(s)
        rows.append({"seq": i, "sched": s, "sent": s + 0.01, "end": s + 0.2, "ok": ok,
                     "status": 200 if ok else 502, "tokens": 1 if ok else 0, "error": None if ok else "http"})
    rows.append({"end": True, "scheduled": n, "records": n})
    return rows


def pod(t, uid, name, node, ready, typ="MODIFIED", deleting=False, instance="eng"):
    return {"t": t, "type": typ, "uid": uid, "name": name, "ns": "failover", "node": node, "ready": ready, "deleting": deleting,
            "phase": "Running", "labels": {"app.kubernetes.io/instance": instance}}


def node(t, name, taint):
    return {"t": t, "type": "MODIFIED", "name": name, "uid": "n-" + name, "gpu_fault_taint": taint}


def eps(t, pods):
    return {"t": t, "type": "MODIFIED", "name": "eng-x", "ready_pods": pods}


def nh(t, nodename, **ann):
    return {"t": t, "type": "MODIFIED", "name": "nh-" + nodename, "node": nodename, "ann": ann, "conditions": {}}


def watch(kind, rows, start=T0 - 60, end=T0 + 1200):
    return [{"watch": kind, "start": start}] + rows + [{"watch": kind, "end": end}]


def evict_rep(arm="E", rep=1):
    """A passing E repetition: taint at +1.5 s, eviction at +2 s, new engine Ready at +40 s, served from +41 s."""
    old_ready = pod(T0 - 50, OLD["uid"], OLD["name"], FAULTED, True, "ADDED")
    rows = {
        "pod": [old_ready, pod(T0 + 2.0, OLD["uid"], OLD["name"], FAULTED, False, deleting=True),
                pod(T0 + 3.0, OLD["uid"], OLD["name"], FAULTED, False, "DELETED", True),
                pod(T0 + 3.0, "u-new", "eng-new", OTHER, False, "ADDED"),
                pod(T0 + 40.0, "u-new", "eng-new", OTHER, True)],
        "node": [node(T0 - 50, FAULTED, False), node(T0 - 50, OTHER, False), node(T0 + 1.5, FAULTED, True),
                 node(T0 + 300, FAULTED, False)],
        "endpoint": [eps(T0 - 50, [OLD["name"]]), eps(T0 + 2.1, []), eps(T0 + 40.1, ["eng-new"])],
        "nodehealth": [nh(T0 + 2.0, FAULTED, **{"serving-displaced-at": "x"})],
    }
    fail = (lambda s: T0 + 1.9 < s < T0 + 40.5) if arm == "E" else (lambda s: False)
    meta = {"arm": arm, "rep": rep, "mode": "dcgm", "faulted": FAULTED, "other": OTHER, "value": "79", "stimulus_seen": "79",
            "t_inj0": T0, "t_inj1": T0 + 0.2, "t_window_end": T0 + 200 if arm != "C" else T0 + 300, "t_clear0": T0 + 299.0, "t_clear1": T0 + 299.2,
            "old_pod": dict(OLD), "engine_ns": "failover", "engine": "eng", "runner_ns": "failover-client", "node_uids_start": {"a": 1}, "node_uids_end": {"a": 1},
            "return_probe": {"ok": True, "node": FAULTED, "elapsed_s": 20.0},
            "clock": [{"offset_s": 0.0, "half_rtt_s": 0.1}, {"offset_s": 0.0, "half_rtt_s": 0.1}]}
    return meta, rows, load_rows(T0 - 40, T0 + 200, 0.5, fail)


def surge_rep(rep=1):
    meta, rows, _ = evict_rep("S", rep)
    rows["pod"] = [pod(T0 - 50, OLD["uid"], OLD["name"], FAULTED, True, "ADDED"),
                   pod(T0 + 3.0, "u-new", "eng-new", OTHER, False, "ADDED"),
                   pod(T0 + 40.0, "u-new", "eng-new", OTHER, True),
                   pod(T0 + 40.5, OLD["uid"], OLD["name"], FAULTED, True, deleting=True),
                   pod(T0 + 71.0, OLD["uid"], OLD["name"], FAULTED, False, "DELETED", True)]
    rows["endpoint"] = [eps(T0 - 50, [OLD["name"]]), eps(T0 + 40.1, [OLD["name"], "eng-new"]), eps(T0 + 40.6, ["eng-new"])]
    return meta, rows, load_rows(T0 - 40, T0 + 200, 0.5)


def control_rep(rep=1):
    meta, rows, _ = evict_rep("C", rep)
    rows["pod"] = [pod(T0 - 50, OLD["uid"], OLD["name"], FAULTED, True, "ADDED")]
    rows["endpoint"] = [eps(T0 - 50, [OLD["name"]])]
    rows["nodehealth"] = [nh(T0 + 1.5, FAULTED, fingerprint="x")]
    meta["return_probe"] = None
    return meta, rows, load_rows(T0 - 40, T0 + 300, 0.5)


def quiet_rep(arm="B", rep=1):
    meta, rows, _ = control_rep(rep)
    meta["arm"] = arm
    meta["value"] = "1" if arm == "B" else None
    meta["stimulus_seen"] = meta["value"]
    meta["reading_token"] = "DCGM_FI_DEV_ECC_SBE_VOL_TOTAL=1"
    rows["node"] = [node(T0 - 50, FAULTED, False), node(T0 - 50, OTHER, False)]
    rows["nodehealth"] = [nh(T0 + 1.2, FAULTED, reading="GPU-a/DCGM_FI_DEV_XID_ERRORS=0,GPU-a/DCGM_FI_DEV_ECC_SBE_VOL_TOTAL=1")]
    return meta, rows, load_rows(T0 - 40, T0 + 200, 0.5)


def write(root, name, fixture):
    meta, rows, load = fixture
    d = os.path.join(root, name)
    os.makedirs(d)
    with open(os.path.join(d, "rep.json"), "w") as f:
        json.dump(meta, f)
    kinds = {"pod": "pod", "node": "node", "endpoint": "endpointslice", "nodehealth": "nodehealth"}
    for k, rs in rows.items():
        with open(os.path.join(d, k + "s.jsonl"), "w") as f:
            for r in watch(kinds[k], rs):
                f.write(json.dumps(r) + "\n")
    with open(os.path.join(d, "load.jsonl"), "w") as f:
        for r in load:
            f.write(json.dumps(r) + "\n")
    return d


class ScoreTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()

    def one(self, fixture):
        d = write(self.tmp, f"r{len(os.listdir(self.tmp))}", fixture)
        return score.Rep(d).score()

    def test_each_arm_passes_on_its_registered_shape(self):
        for fx in (evict_rep(), surge_rep(), control_rep(), quiet_rep("B"), quiet_rep("N")):
            r = self.one(fx)
            self.assertEqual(r["verdict"], "PASS", r)

    def test_evict_reports_its_outage_and_detect_interval(self):
        r = self.one(evict_rep())
        self.assertGreater(r["failed"], 0)
        self.assertEqual(r["detect_s"], [1.3, 1.5])

    def bent(self, fixture, bend):
        meta, rows, load = copy.deepcopy(fixture)
        bend(meta, rows, load)
        return self.one((meta, rows, load))

    def assertRule(self, r, verdict, prefix):
        self.assertEqual(r["verdict"], verdict, r)
        self.assertTrue(r["why"].startswith(prefix), r["why"])

    def test_p1_late_taint_fails(self):
        def b(m, rows, _):
            rows["node"][2]["t"] = T0 + 11
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P1")

    def test_p2_old_engine_never_leaves_fails(self):
        def b(m, rows, _):
            rows["pod"] = [p for p in rows["pod"] if p["type"] != "DELETED"]
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P2")

    def test_a_pod_in_another_namespace_is_not_the_engine(self):
        def b(m, rows, _):
            p = pod(T0 - 40, "u-gw", "gateway-1", FAULTED, True, "ADDED")
            p["ns"] = "gpu-platform-control-plane-system"
            rows["pod"].append(p)
        self.assertEqual(self.bent(evict_rep(), b)["verdict"], "PASS")

    def test_p2_replacement_on_the_faulted_node_fails(self):
        def b(m, rows, _):
            rows["pod"].append(pod(T0 + 5, "u-stray", "eng-stray", FAULTED, False, "ADDED"))
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P2")

    def test_a_pod_placed_on_the_node_after_the_fault_was_cleared_is_not_a_stray(self):
        # The clear begins at T0+299, and a cleared node is open to any engine again.
        def b(m, rows, _):
            rows["pod"].append(pod(T0 + 310, "u-later", "eng-later", FAULTED, False, "ADDED"))
        self.assertEqual(self.bent(evict_rep(), b)["verdict"], "PASS")

    def test_p3_the_other_card_with_a_rising_counter_passes(self):
        def b(m, rows, _):
            m["expect_gpu"] = True
            m["gpu"] = {"new_pod_uuid": "GPU-b", "other_card_uuid": "GPU-b", "faulted_card_uuid": "GPU-a",
                        "success_before": 1.0, "success_after": 6.0, "new_pod_success_delta": 5.0}
        self.assertEqual(self.bent(evict_rep(), b)["verdict"], "PASS")

    def test_p3_wrong_card_fails(self):
        def b(m, rows, _):
            m["expect_gpu"] = True
            m["gpu"] = {"new_pod_uuid": "GPU-a", "other_card_uuid": "GPU-b", "faulted_card_uuid": "GPU-a", "success_before": 1.0, "success_after": 6.0, "new_pod_success_delta": 5}
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P3")

    def test_p3_no_counter_rise_fails(self):
        def b(m, rows, _):
            m["expect_gpu"] = True
            m["gpu"] = {"new_pod_uuid": "GPU-b", "other_card_uuid": "GPU-b", "faulted_card_uuid": "GPU-a", "success_before": 3.0, "success_after": 3.0, "new_pod_success_delta": 0}
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P3")

    def test_p4_a_failure_after_recovery_fails(self):
        def b(m, rows, load):
            for r in load:
                if r.get("seq") is not None and T0 + 100 < r["sent"] < T0 + 101:
                    r["ok"] = False
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P4")

    def test_v3_load_that_stops_before_the_sustain_window_is_invalid(self):
        def b(m, rows, load):
            keep = [r for r in load if "seq" not in r or r["sent"] < T0 + 120]
            n = sum(1 for r in keep if "seq" in r)
            keep[-1] = {"end": True, "scheduled": n, "records": n}
            load[:] = keep
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V3")

        def failed_too(m, rows, load):
            b(m, rows, load)
            for r in load:
                if r.get("seq") is not None and T0 + 100 < r["sent"] < T0 + 101:
                    r["ok"] = False
        self.assertRule(self.bent(evict_rep(), failed_too), "FAIL", "P4")

    def test_p5_no_return_probe_fails(self):
        def b(m, rows, _):
            m["return_probe"] = {"ok": False}
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P5")

    def test_p5_taint_that_stays_fails(self):
        def b(m, rows, _):
            rows["node"] = rows["node"][:-1]
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P5")

    def test_p5_missing_untaint_is_invalid_when_the_node_watch_ends_before_the_clear_deadline(self):
        meta, rows, load = copy.deepcopy(evict_rep())
        rows["node"] = rows["node"][:-1]
        d = write(self.tmp, f"r{len(os.listdir(self.tmp))}", (meta, rows, load))
        path = os.path.join(d, "nodes.jsonl")
        with open(path) as f:
            watched = [json.loads(line) for line in f]
        watched[-1]["end"] = T0 + 250
        with open(path, "w") as f:
            for row in watched:
                f.write(json.dumps(row) + "\n")
        self.assertRule(score.Rep(d).score(), "INVALID", "V4")

    def test_p5_a_taint_that_went_before_the_clear_fails(self):
        # A later update of a node that was already clear is not the clear's doing.
        def b(m, rows, _):
            rows["node"].insert(3, node(T0 + 200, FAULTED, False))
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P5")

    def test_p6_another_pod_deleted_fails(self):
        def b(m, rows, _):
            p = pod(T0 + 50, "u-x", "gateway-1", OTHER, False, "DELETED")
            p["ns"] = "gpu-platform-control-plane-system"
            rows["pod"].append(p)
        self.assertRule(self.bent(evict_rep(), b), "FAIL", "P6")

    def test_p7_a_failure_under_surge_fails(self):
        def b(m, rows, load):
            for r in load:
                if r.get("seq") is not None and T0 + 10 < r["sent"] < T0 + 10.6:
                    r["ok"] = False
        self.assertRule(self.bent(surge_rep(), b), "FAIL", "P7")

    def test_q2_control_that_moved_fails(self):
        def b(m, rows, _):
            rows["pod"].append(pod(T0 + 5, OLD["uid"], OLD["name"], FAULTED, False, "DELETED", True))
        self.assertRule(self.bent(control_rep(), b), "FAIL", "Q2")

    def test_q1_control_without_taint_fails(self):
        def b(m, rows, _):
            rows["node"] = rows["node"][:2]
        self.assertRule(self.bent(control_rep(), b), "FAIL", "Q1")

    def test_n1_taint_with_no_fault_fails(self):
        def b(m, rows, _):
            rows["node"].append(node(T0 + 5, OTHER, True))
        self.assertRule(self.bent(quiet_rep("N"), b), "FAIL", "N1")

    def test_p7_a_surge_that_broke_before_it_made_fails(self):
        # One second without an engine is an eviction's shape, whatever the client happened to send in it.
        def b(m, rows, _):
            next(r for r in rows["pod"] if r["uid"] == "u-new" and r["ready"])["t"] = T0 + 72.0
        self.assertRule(self.bent(surge_rep(), b), "FAIL", "P7")

    def test_v3_load_that_stops_before_the_handoff_is_invalid(self):
        # No request was sent once the old engine was gone, so nothing tried the new one.
        def b(m, rows, load):
            keep = [r for r in load if "seq" not in r or r["sent"] < T0 + 60]
            n = sum(1 for r in keep if "seq" in r)
            keep[-1] = {"end": True, "scheduled": n, "records": n}
            load[:] = keep
        self.assertRule(self.bent(surge_rep(), b), "INVALID", "V3")

        def failed_too(m, rows, load):
            b(m, rows, load)
            next(r for r in load if r.get("seq") is not None and r["sent"] > T0 + 10)["ok"] = False
        self.assertRule(self.bent(surge_rep(), failed_too), "FAIL", "P7")

    def test_the_paid_run_keeps_its_published_verdicts(self):
        run = os.path.join(HERE, "runs", "eks-session-20261213T065635Z", "run")
        with open(os.path.join(run, "verdict.json")) as f:
            published = {r["dir"]: (r["verdict"], r.get("serving_again_s")) for r in json.load(f)["reps"]}
        now = {os.path.basename(d): score.Rep(d).score() for d in glob.glob(os.path.join(run, "reps", "*"))}
        self.assertEqual({k: (r["verdict"], r.get("serving_again_s")) for k, r in now.items()}, published)

    def test_v7_benign_read_after_the_quiet_window_is_invalid(self):
        # A value first read during the clear says nothing about the 120 s before it.
        def b(m, rows, _):
            rows["nodehealth"][0]["t"] = T0 + 150
        self.assertRule(self.bent(quiet_rep("B"), b), "INVALID", "V7")

    def test_v7_benign_never_read_is_invalid(self):
        def b(m, rows, _):
            rows["nodehealth"] = []
        self.assertRule(self.bent(quiet_rep("B"), b), "INVALID", "V7")

    def test_v1_stimulus_not_seen_is_invalid(self):
        def b(m, rows, _):
            m["stimulus_seen"] = "0"
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V1")

    def test_v2_failure_before_the_injection_is_invalid(self):
        def b(m, rows, load):
            next(r for r in load if r.get("seq") == 30)["ok"] = False
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V2")

    def test_a_request_in_flight_at_the_injection_is_judged_not_baseline(self):
        # Sent before the injection and failed after it, the request saw the treatment, not an unsteady baseline.
        def in_flight(sent_after):
            def b(m, rows, load):
                r = next(r for r in load if r.get("sched") == T0 - 0.5)
                r["sent"] = T0 + 0.3 if sent_after else T0 - 0.49
                r["end"], r["ok"] = T0 + 2.5, False
            return b
        base = self.one(evict_rep())
        r = self.bent(evict_rep(), in_flight(False))
        self.assertEqual((r["verdict"], r["failed"]), ("PASS", base["failed"] + 1), r)
        for sent_after in (False, True):
            self.assertRule(self.bent(surge_rep(), in_flight(sent_after)), "FAIL", "P7")

    def test_v2_a_request_failing_inside_the_baseline_counts_whenever_it_was_sent(self):
        # Sent before the baseline opened, it failed inside it, so the baseline was not clean.
        def b(m, rows, load):
            r = next(r for r in load if r.get("sched") == T0 - 35)
            r["end"], r["ok"] = T0 - 5, False
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V2")

    def test_v2_a_second_engine_pod_started_in_the_baseline_is_invalid(self):
        # A replacement already starting before the fault would be credited as the failover it did not cause.
        def b(m, rows, load):
            for r in rows["pod"]:
                if r["uid"] == "u-new" and r["type"] == "ADDED":
                    r["t"] = T0 - 20
            rows["pod"].sort(key=lambda r: r["t"])
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V2")

    def test_a_truncated_watch_is_not_a_clean_end(self):
        # An event cut off mid-object may be the deletion or the taint the verdict turns on.
        r = subprocess.run([sys.executable, os.path.join(os.path.dirname(os.path.abspath(__file__)), "watch.py"), "pod"],
                           input='{"type": "ADDED", "object": {"metadata": {"name": "a"', capture_output=True, text=True,
                           timeout=30)
        rows = [json.loads(x) for x in r.stdout.splitlines()]
        self.assertFalse(any("end" in x for x in rows), rows)
        self.assertTrue(any("truncated" in x for x in rows), rows)
        truncated = next(x["truncated"] for x in rows if "truncated" in x)
        self.assertIn("truncated", score.watch_covers(rows, "pod", 0, truncated + 1))

    def test_a_truncation_at_or_after_the_window_end_covers_the_window(self):
        rows = [{"watch": "pod", "start": 0}, {"watch": "pod", "truncated": 10}]
        self.assertIsNone(score.watch_covers(rows, "pod", 0, 9))
        self.assertIsNone(score.watch_covers(rows, "pod", 0, 10))
        self.assertIn("truncated", score.watch_covers(rows, "pod", 0, 11))

    def test_v2_an_unsteady_baseline_that_recovers_is_invalid(self):
        # The engine loses readiness and a node is tainted between -20 s and -10 s, both back before the injection.
        def engine_blip(m, rows, load):
            rows["pod"] += [pod(T0 - 20, OLD["uid"], OLD["name"], FAULTED, False), pod(T0 - 10, OLD["uid"], OLD["name"], FAULTED, True)]
            rows["pod"].sort(key=lambda r: r["t"])
        def taint_blip(m, rows, load):
            rows["node"] += [node(T0 - 20, OTHER, True), node(T0 - 10, OTHER, False)]
            rows["node"].sort(key=lambda r: r["t"])
        for bend in (engine_blip, taint_blip):
            r = self.bent(evict_rep(), bend)
            self.assertEqual(r["verdict"], "INVALID", (bend.__name__, r))
            self.assertIn("V2", r["why"])

    def test_v4_a_watch_that_began_inside_the_baseline_is_invalid(self):
        meta, rows, load = evict_rep()
        d = write(self.tmp, "late", (meta, rows, load))
        with open(os.path.join(d, "pods.jsonl")) as f:
            lines = f.readlines()
        lines[0] = json.dumps({"watch": "pod", "start": T0 - 20}) + "\n"
        with open(os.path.join(d, "pods.jsonl"), "w") as f:
            f.writelines(lines)
        r = score.Rep(d).score()
        self.assertEqual(r["verdict"], "INVALID", r)

    def test_another_pod_in_the_engine_namespace_is_not_the_engine(self):
        # A Ready helper Pod beside the engine, and another workload placed on the faulted node, are neither engine.
        def b(m, rows, load):
            rows["pod"] += [pod(T0 - 55, "u-helper", "helper", OTHER, True, "ADDED", instance="helper"),
                            pod(T0 + 5, "u-other", "other-job", FAULTED, False, "ADDED", instance="batch")]
            rows["pod"].sort(key=lambda r: r["t"])
        self.assertEqual(self.bent(evict_rep(), b)["verdict"], "PASS")

    def test_the_sustain_window_runs_from_the_first_success_ending(self):
        # The first success after the handoff takes 25 s, and a request fails 130 s after it was sent, which is
        # 105 s after recovery was reported, so inside the registered 120 s.
        def b(m, rows, load):
            gone = T0 + 3.0
            first = next(r for r in load if "seq" in r and r["sent"] >= gone and r["ok"])
            first["end"] = first["sent"] + 25.0
            late = next(r for r in load if "seq" in r and r["sent"] >= first["sent"] + 130)
            late.update(ok=False, status=502, tokens=0, error="http")
        r = self.bent(evict_rep(), b)
        self.assertEqual(r["verdict"], "FAIL", r)
        self.assertIn("P4", r["why"])

    def test_v3_missing_record_is_invalid(self):
        def b(m, rows, load):
            load.remove(next(r for r in load if r.get("seq") == 7))
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V3")

    def test_v3_late_sends_are_invalid(self):
        def b(m, rows, load):
            next(r for r in load if r.get("seq") == 7)["sent"] += 2
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V3")

    def test_v4_watch_started_late_is_invalid(self):
        def b(m, rows, _):
            m["t_window_end"] = T0 + 5000
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V4")

    def test_v5_replaced_node_is_invalid(self):
        def b(m, rows, _):
            m["node_uids_end"] = {"a": 2}
        self.assertRule(self.bent(evict_rep(), b), "INVALID", "V5")

    def test_arm_verdicts(self):
        p, f, i = {"verdict": "PASS"}, {"verdict": "FAIL"}, {"verdict": "INVALID"}
        self.assertEqual(score.arm_verdict("E", [p, p, p]), "PASS")
        self.assertEqual(score.arm_verdict("E", [p, p, i]), "UNJUDGED")
        self.assertEqual(score.arm_verdict("E", [p, f, i]), "FAIL")
        # N and B are registered as one repetition each.
        self.assertEqual(score.arm_verdict("N", [p]), "PASS")
        self.assertEqual(score.arm_verdict("B", [i]), "UNJUDGED")

    def test_the_registered_order_can_pass(self):
        fixtures = [("N1", quiet_rep("N")), ("B1", quiet_rep("B"))]
        for i in range(1, 4):
            fixtures += [(f"C{i}", control_rep(i)), (f"E{i}", evict_rep("E", i)), (f"S{i}", surge_rep(i))]
        for name, fx in fixtures:
            write(self.tmp, name, fx)
        out = score.score_dir(self.tmp)
        self.assertEqual(out["verdict"], "PASS", out)

    def test_quiet_load_that_stops_early_is_invalid(self):
        def bend(m, rows, load):
            load[:] = [r for r in load if r.get("start") or ("seq" in r and r["sched"] < T0 + 10)] + [load[-1]]
            load[-1]["scheduled"] = load[-1]["records"] = len([r for r in load if "seq" in r])
        r = self.bent(quiet_rep("N"), bend)
        self.assertEqual(r["verdict"], "INVALID", r)

    def test_control_load_that_stops_early_is_invalid(self):
        def bend(m, rows, load):
            load[:] = [r for r in load if r.get("start") or ("seq" in r and r["sched"] < T0 + 10)] + [load[-1]]
            load[-1]["scheduled"] = load[-1]["records"] = len([r for r in load if "seq" in r])
        r = self.bent(control_rep(), bend)
        self.assertEqual(r["verdict"], "INVALID", r)

    def test_a_paid_control_shorter_than_registered_is_invalid(self):
        def bend(m, rows, load):
            m["t_window_end"] = T0 + 10
        r = self.bent(control_rep(), bend)
        self.assertEqual(r["verdict"], "INVALID", r)
        # A rehearsal may shorten it.
        def rehearsal(m, rows, load):
            bend(m, rows, load)
            m["mode"] = "fake"
        self.assertEqual(self.bent(control_rep(), rehearsal)["verdict"], "PASS")

    def test_v8_unread_gpu_evidence_is_invalid_not_a_failure(self):
        def bend(m, rows, load):
            m["expect_gpu"] = True
            m["gpu"] = {"new_pod_uuid": "GPU-b", "other_card_uuid": "GPU-b", "faulted_card_uuid": "GPU-a",
                        "success_before": None, "success_after": 5.0}
        r = self.bent(evict_rep(), bend)
        self.assertEqual(r["verdict"], "INVALID", r)
        self.assertIn("V8", r["why"])

    def test_a_shown_failure_stands_when_the_gpu_evidence_was_not_read(self):
        # The client saw the failure and the watches saw the rest; a counter nobody read cannot take any of it back.
        def dropped(m, rows, load):
            m["expect_gpu"], m["gpu"] = True, {}
            for r in load:
                if r.get("seq") is not None and T0 + 10 < r["sent"] < T0 + 10.6:
                    r["ok"] = False

        def no_return(m, rows, load):
            m["expect_gpu"], m["gpu"] = True, {}
            m["return_probe"] = None

        self.assertRule(self.bent(surge_rep(), dropped), "FAIL", "P7")
        self.assertRule(self.bent(surge_rep(), no_return), "FAIL", "P5")

    def test_v6_an_unmeasured_or_loose_clock_is_invalid(self):
        r = self.bent(evict_rep(), lambda m, rows, load: m.pop("clock"))
        self.assertEqual(r["verdict"], "INVALID", r)
        self.assertIn("V6", r["why"])
        r = self.bent(evict_rep(), lambda m, rows, load: m.update(clock=[{"offset_s": 0.0, "half_rtt_s": 1.5}] * 2))
        self.assertIn("V6", r["why"])
        r = self.bent(evict_rep(), lambda m, rows, load: m.update(clock=[{"offset_s": 0.0, "half_rtt_s": 0.1},
                                                                       {"offset_s": 1.2, "half_rtt_s": 0.1}]))
        self.assertIn("V6", r["why"])

    def test_client_times_are_moved_onto_the_runner_clock(self):
        # The client's clock runs 0.8 s ahead; shifted back, the same requests score as on one clock.
        def bend(m, rows, load):
            m["clock"] = [{"offset_s": 0.8, "half_rtt_s": 0.05}] * 2
            for r in load:
                for k in ("sched", "sent", "t0"):
                    if isinstance(r.get(k), float):
                        r[k] += 0.8
                if isinstance(r.get("end"), float):
                    r["end"] += 0.8
        self.assertEqual(self.bent(evict_rep(), bend), self.one(evict_rep()))

    def test_a_success_from_the_draining_old_engine_is_not_the_new_ones(self):
        # Under surge the old engine leaves the endpoints at +40.6 s but is deleted only at +71 s; a success sent in
        # between may be the old engine's over a pooled connection, so serving again is counted from the deletion.
        r = self.one(surge_rep())
        self.assertEqual(r["verdict"], "PASS", r)
        self.assertGreaterEqual(r["serving_again_s"], 71.0)

    def test_handoff_attribution_allows_for_the_clock(self):
        # A request sent within the clock's uncertainty after the handoff is not counted as the new engine's.
        def bend(m, rows, load):
            m["clock"] = [{"offset_s": 0.0, "half_rtt_s": 0.9}] * 2
        r = self.bent(evict_rep(), bend)
        self.assertEqual(r["verdict"], "PASS", r)
        self.assertGreaterEqual(r["serving_again_s"], self.one(evict_rep())["serving_again_s"])

    def test_score_dir_refuses_nothing_and_labels_a_rehearsal(self):
        self.assertEqual(score.score_dir(self.tmp)["verdict"], "REFUSED")
        for i in range(3):
            meta, rows, load = evict_rep(rep=i)
            meta["mode"] = "fake"
            write(self.tmp, f"E-{i}", (meta, rows, load))
        out = score.score_dir(self.tmp)
        self.assertEqual(out["label"], "REHEARSAL")
        self.assertEqual(out["arms"]["E"], "PASS")
        # The other registered arms never ran, so the study does not pass on E alone.
        self.assertEqual((out["verdict"], out["arms"]["N"]), ("NOT PASS", "UNJUDGED"))

    def test_a_study_with_no_repetitions_directory_is_refused_not_raised(self):
        out = score.score_dir(os.path.join(self.tmp, "never-made"))
        self.assertEqual(out["verdict"], "REFUSED", out)

    def test_a_stopped_repetition_counts_against_its_arm(self):
        fixtures = [("N1", quiet_rep("N")), ("B1", quiet_rep("B"))]
        for i in range(1, 4):
            fixtures += [(f"C{i}", control_rep(i)), (f"S{i}", surge_rep(i))]
        for name, fx in fixtures:
            write(self.tmp, name, fx)
        for i in range(1, 4):
            os.makedirs(os.path.join(self.tmp, f"E{i}"))
        out = score.score_dir(self.tmp)
        self.assertEqual((out["verdict"], out["arms"]["E"]), ("NOT PASS", "UNJUDGED"), out)


if __name__ == "__main__":
    unittest.main()
