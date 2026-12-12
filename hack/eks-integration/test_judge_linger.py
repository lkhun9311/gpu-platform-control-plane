#!/usr/bin/env python3
"""Offline tests of judge_linger.py.

    python3 -I hack/eks-integration/test_judge_linger.py

The fixtures are hand-made with hack/gateway-ha/test_score.py's builders, because no linger unit has run yet.
"""
import json
import os
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(HERE, "..", "gateway-ha"))
import judge_linger  # noqa: E402
import test_score as ts  # noqa: E402

START = 1_800_000_000_000
STEP = 150
RESTART = START + 30_000
GONE = START + 110_000
PAIRS = 6
LINGER = "--shutdown-linger=5s"


def write_client(d, name, rate, fail_at=(), reused=True):
    rows = ts.drill_rows(START, STEP, rate)
    for r in rows:
        r["reused"] = reused
    for t in fail_at:
        i = int((t - START) / (1000 / rate))
        rows[i].update({"outcome": "transport", "status": 0, "err_phase": "request"})
    ts.write_run(d, name, rows, [rate], STEP, START)


def write_unit(d, unit, arm, chat_fail=(), probe_fail=(), events=None, reused=True, linger=None, gate=True):
    write_client(d, unit + ".chat", 4, chat_fail)
    write_client(d, unit + ".probe", 50, probe_fail, reused)
    ts.write_gate(d, unit, gate)
    if events is None:
        ran = linger or (LINGER if arm == "tobe" else judge_linger.ZERO_LINGER)
        events = [{"event": "restart", "before_ms": RESTART, "after_ms": RESTART + 300, "ok": True,
                   "detail": "%s %s" % (arm, ran)},
                  {"event": "old_pods_gone", "before_ms": GONE - 500, "after_ms": GONE, "ok": True, "detail": ""}]
    with open(os.path.join(d, "runs", unit + ".events.jsonl"), "w") as f:
        for e in events:
            f.write(json.dumps(e) + "\n")


class JudgeLinger(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(prefix="judge-linger-", dir=os.environ.get("TMPDIR"))
        with open(os.path.join(self.d, "settings.json"), "w") as f:
            json.dump({"pairs": PAIRS, "tobe_linger": LINGER, "engine": "vllm"}, f)
        with open(os.path.join(self.d, "order.tsv"), "w") as f:
            f.write("pair\tfirst\tsecond\n" + "".join("%d\ttobe0\ttobe\n" % p for p in range(1, PAIRS + 1)))

    def tearDown(self):
        shutil.rmtree(self.d)

    def build(self, control_failing=PAIRS, skip=(), **over):
        os.makedirs(os.path.join(self.d, "runs"), exist_ok=True)
        write_client(self.d, "baseline.chat", 4)
        write_client(self.d, "baseline.probe", 50)
        ts.write_gate(self.d, "baseline", True)
        for p in range(1, PAIRS + 1):
            for arm in ("tobe", "tobe0"):
                unit = "p%d-%s" % (p, arm)
                if unit in skip:
                    continue
                kw = {}
                if arm == "tobe0" and p <= control_failing:
                    kw["probe_fail"] = [RESTART + 6_000]
                kw.update(over.get(unit, {}))
                write_unit(self.d, unit, arm, **kw)

    # The registered pass: no linger unit failed, and the control failed often enough for p <= 0.05.
    def test_a_quiet_linger_against_a_failing_control_passes(self):
        self.build(control_failing=4)
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "PASS", r["reasons"])
        self.assertAlmostEqual(r["fisher_one_sided_p"], 15 / 495)

    # 3 of 6 is p 0.09, so the control did not show the race often enough to tell the arms apart.
    def test_a_control_that_rarely_fails_is_inconclusive(self):
        self.build(control_failing=3)
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertIn("cannot tell the arms apart", " ".join(r["reasons"]))

    # One failed request in one linger unit refutes the claim, whatever the control did.
    def test_one_failed_stream_under_the_linger_fails(self):
        self.build(**{"p3-tobe": {"chat_fail": [RESTART + 40_000]}})
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "FAIL", r["reasons"])
        self.assertEqual(r["failed_units"]["tobe"], 1)

    # A failure before the restart is the arm failing already, so the unit counts for neither arm.
    def test_a_failure_before_the_restart_voids_the_unit(self):
        self.build(**{"p2-tobe0": {"probe_fail": [START + 10_000]}})
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertIn("V5", r["units"]["p2-tobe0"]["void"])

    # A control unit whose Pods carried the overlay's linger is not a control.
    def test_a_unit_that_ran_the_wrong_linger_is_void(self):
        self.build(**{"p1-tobe0": {"linger": LINGER}})
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertIn("V4", r["units"]["p1-tobe0"]["void"])

    # Without a reused connection the probe cannot meet the race, so a quiet unit proves nothing.
    def test_a_probe_that_never_reused_a_connection_voids_the_unit(self):
        self.build(**{"p4-tobe": {"reused": False}})
        r = judge_linger.judge(self.d)
        self.assertIn("V7", r["units"]["p4-tobe"]["void"])
        self.assertEqual(r["verdict"], "INCONCLUSIVE")

    # A unit whose clients ended too soon after the old Pods went could have missed the last of them.
    def test_old_pods_gone_too_close_to_the_end_voids_the_unit(self):
        late = [{"event": "restart", "before_ms": RESTART, "after_ms": RESTART + 300, "ok": True, "detail": "tobe " + LINGER},
                {"event": "old_pods_gone", "before_ms": START + 140_000, "after_ms": START + 145_000, "ok": True}]
        self.build(**{"p5-tobe": {"events": late}})
        self.assertIn("V6", judge_linger.judge(self.d)["units"]["p5-tobe"]["void"])

    # An old Pod the runner could not see leave is recorded as an event that did not take effect.
    def test_a_pod_not_seen_gone_voids_the_unit(self):
        ev = [{"event": "restart", "before_ms": RESTART, "after_ms": RESTART + 300, "ok": True, "detail": "tobe " + LINGER},
              {"event": "note", "before_ms": GONE, "after_ms": GONE, "ok": False, "detail": "pod x not gone"},
              {"event": "old_pods_gone", "before_ms": GONE - 500, "after_ms": GONE, "ok": True}]
        self.build(**{"p6-tobe": {"events": ev}})
        self.assertIn("V3", judge_linger.judge(self.d)["units"]["p6-tobe"]["void"])

    # A missing unit leaves an arm short of its registered pairs.
    def test_a_missing_unit_is_inconclusive(self):
        self.build(skip=("p6-tobe",))
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")

    # A failed gate voids the unit.
    def test_a_failed_gate_voids_the_unit(self):
        self.build(**{"p1-tobe": {"gate": False}})
        self.assertIn("V1", judge_linger.judge(self.d)["units"]["p1-tobe"]["void"])

    # The engine failing streams with no rollout means a failure under a rollout cannot be charged to the gateway.
    def test_a_failing_baseline_is_inconclusive(self):
        self.build()
        write_client(self.d, "baseline.chat", 4, [START + 60_000])
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertTrue(r["units"]["baseline"]["failed"])

    # The test's arithmetic, checked against values worked by hand.
    def test_fisher_one_sided(self):
        self.assertAlmostEqual(judge_linger.fisher_one_sided(4, 6, 0, 6), 15 / 495)
        self.assertAlmostEqual(judge_linger.fisher_one_sided(3, 6, 0, 6), 20 / 220)
        self.assertAlmostEqual(judge_linger.fisher_one_sided(0, 6, 0, 6), 1.0)
        self.assertAlmostEqual(judge_linger.fisher_one_sided(6, 6, 0, 6), 1 / 924)


if __name__ == "__main__":
    unittest.main()
