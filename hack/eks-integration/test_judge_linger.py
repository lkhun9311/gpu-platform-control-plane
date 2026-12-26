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
PAIRS = 8
LINGER = "--shutdown-linger=5s"


def write_client(d, name, rate, fail_at=(), reused=True, latency_ms=None):
    """Rows in the loadgen's own field names; reused is True, False, or a (from_ms, to_ms) range of send times."""
    rows = ts.drill_rows(START, STEP, rate)
    for r in rows:
        r["conn_reused"] = reused if isinstance(reused, bool) else reused[0] <= r["sent_unix_ms"] <= reused[1]
    for t in fail_at:
        i = int((t - START) / (1000 / rate))
        rows[i].update({"outcome": "transport", "status": 0, "err_phase": "request"})
        if latency_ms is not None:
            rows[i]["latency_ms"] = latency_ms
    ts.write_run(d, name, rows, [rate], STEP, START)


def write_unit(d, unit, arm, chat_fail=(), probe_fail=(), events=None, reused=True, linger=None, gate=True,
               chat_latency_ms=None):
    write_client(d, unit + ".chat", 4, chat_fail, latency_ms=chat_latency_ms)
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

    # The registered pass: no linger unit failed, and only the control failed in 5 pairs, p 1/32.
    def test_a_quiet_linger_against_a_failing_control_passes(self):
        self.build(control_failing=5)
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "PASS", r["reasons"])
        self.assertAlmostEqual(r["sign_test_one_sided_p"], 1 / 32)

    # 4 discordant pairs is p 1/16, which an unpaired Fisher test of 4 of 8 against 0 of 8 would have called 0.038.
    def test_four_control_only_pairs_are_inconclusive(self):
        self.build(control_failing=4)
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertAlmostEqual(r["sign_test_one_sided_p"], 1 / 16)

    def test_a_control_that_rarely_fails_is_inconclusive(self):
        self.build(control_failing=2)
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertIn("cannot tell the arms apart", " ".join(r["reasons"]))

    # One failed request in one linger unit refutes the claim, whatever the control did.
    def test_one_failed_stream_under_the_linger_fails(self):
        self.build(**{"p3-tobe": {"chat_fail": [RESTART + 40_000]}})
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "FAIL", r["reasons"])
        self.assertEqual(r["failed_units"]["tobe"], 1)

    # A stream sent before the restart and cut after it by the drain is a failure of the unit, not a void.
    # Mutation that turns this red: place requests by their scheduled time rather than when they ended.
    def test_a_stream_sent_before_the_restart_and_cut_after_it_fails_the_unit(self):
        self.build(**{"p3-tobe": {"chat_fail": [START + 20_000], "chat_latency_ms": 60_000}})
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "FAIL", r["reasons"])
        self.assertEqual(r["units"]["p3-tobe"]["failed_chat"], 1)

    # A failure that ended before the restart is the arm failing already, so the unit counts for neither arm.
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

    # Reuse only after every old Pod was gone cannot meet the race either.
    def test_reuse_only_after_the_old_pods_went_voids_the_unit(self):
        self.build(**{"p2-tobe": {"reused": (GONE + 1, START + STEP * 1000)}})
        self.assertIn("V7", judge_linger.judge(self.d)["units"]["p2-tobe"]["void"])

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

    # The engine failing streams with no rollout means a failure under a rollout cannot be charged to the gateway,
    # so the baseline is judged before a linger unit's failure.
    def test_a_failing_baseline_is_inconclusive_even_when_a_linger_unit_failed(self):
        self.build(**{"p1-tobe": {"chat_fail": [RESTART + 40_000]}})
        write_client(self.d, "baseline.chat", 4, [START + 60_000])
        r = judge_linger.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertTrue(r["units"]["baseline"]["failed"])

    # The test's arithmetic, checked against values worked by hand.
    def test_sign_test_one_sided(self):
        self.assertAlmostEqual(judge_linger.sign_test_one_sided(5, 0), 1 / 32)
        self.assertAlmostEqual(judge_linger.sign_test_one_sided(4, 0), 1 / 16)
        self.assertAlmostEqual(judge_linger.sign_test_one_sided(5, 1), 7 / 64)
        self.assertAlmostEqual(judge_linger.sign_test_one_sided(0, 0), 1.0)


class LoadgenContract(unittest.TestCase):
    # The fixtures above are hand-made, so they cannot catch a field the judge reads under a name the loadgen never
    # writes; a judge reading "reused" when the loadgen wrote "conn_reused" once voided every unit this way.
    # Mutation that turns this red: read a row field under any name the loadgen's JSON tags do not carry.
    def test_every_field_the_judge_reads_is_one_the_loadgen_writes(self):
        import re
        src = open(os.path.join(HERE, "..", "..", "experiments", "gateway-ha", "loadgen", "main.go")).read()
        tags = set(re.findall(r'json:"([a-z_]+)', src))
        judge_src = open(os.path.join(HERE, "judge_linger.py")).read()
        read = set(re.findall(r'(?:r|meta|chat_meta|probe_meta)(?:\.get\(|\[)"([a-z_]+)"', judge_src))
        self.assertTrue(read, "the pattern found no field reads in the judge")
        self.assertEqual(read - tags, set())


if __name__ == "__main__":
    unittest.main()
