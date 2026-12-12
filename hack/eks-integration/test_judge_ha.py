#!/usr/bin/env python3
"""Offline tests of judge_ha.py.

    python3 -I hack/eks-integration/test_judge_ha.py

The fixtures are hand-made with hack/gateway-ha/test_score.py's own builders, which write the loadgen's row and
metadata format and the runner's gate and event records; the drills' row files of the study's kind run were not
committed, so no real drill rows exist in the repository to start from.
"""
import os
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(HERE, "..", "gateway-ha"))
import judge_ha  # noqa: E402
import test_score as ts  # noqa: E402

RATE = 20
START = 1_800_000_000_000


def write_drill(d, test, arm, rep, errors=(), events=None):
    name = "%s-%s-r%d" % (test, arm, rep)
    seconds = 60 if test == "podkill" else 90
    ts.write_run(d, name, ts.drill_rows(START, seconds, RATE, errors), [RATE], seconds, START)
    if events is None:
        if test == "podkill":
            events = [("kill", START + 20_000, START + 20_400)]
        else:
            events = [("restart", START + 15_000, START + 15_200), ("rollout_complete", START + 40_000, START + 40_300)]
    ts.write_events(d, name, events)


class JudgeHA(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(prefix="judge-ha-", dir=os.environ.get("TMPDIR"))
        with open(os.path.join(self.d, "settings.json"), "w") as f:
            f.write('{"engine": "vllm", "drill_rate": %d}' % RATE)

    def tearDown(self):
        shutil.rmtree(self.d)

    def build(self, skip=(), errors=None):
        for arm, n in (("tobe", 3), ("asis", 1)):
            for test in ("podkill", "rolling"):
                for rep in range(1, n + 1):
                    name = "%s-%s-r%d" % (test, arm, rep)
                    if name in skip:
                        continue
                    write_drill(self.d, test, arm, rep, (errors or {}).get(name, ()))

    def test_clean_drills_pass(self):
        self.build(errors={"podkill-tobe-r2": [(20.0, 21.0, "http_5xx", "upstream")],
                           "podkill-asis-r1": [(20.0, 26.0, "http_5xx", "upstream")]})
        r = judge_ha.judge(self.d)
        self.assertEqual(r["verdict"], "PASS", r["reasons"])
        self.assertEqual(r["rolling_errors_after_warmup"], [0, 0, 0])
        self.assertEqual(r["podkill_failed"], [0, 20, 0])

    def test_a_rolling_restart_that_failed_requests_fails_h2(self):
        self.build(errors={"rolling-tobe-r3": [(16.0, 17.0, "http_5xx", "upstream")]})
        r = judge_ha.judge(self.d)
        self.assertEqual(r["verdict"], "FAIL")
        self.assertIn("H2", r["reasons"][0])

    def test_a_pod_kill_still_failing_at_the_end_fails_h3(self):
        self.build(errors={"podkill-tobe-r1": [(20.0, 60.0, "http_5xx", "upstream")]})
        r = judge_ha.judge(self.d)
        self.assertEqual(r["verdict"], "FAIL")
        self.assertIn("H3", " ".join(r["reasons"]))

    def test_a_missing_repetition_is_inconclusive_not_a_pass(self):
        self.build(skip=("podkill-tobe-r3",))
        r = judge_ha.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")

    def test_a_run_at_another_rate_is_refused(self):
        self.build()
        with open(os.path.join(self.d, "settings.json"), "w") as f:
            f.write('{"engine": "vllm", "drill_rate": 100}')
        r = judge_ha.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertIn("not the registered 100/s", r["reasons"][0])

    def test_errors_before_the_kill_make_the_repetition_inconclusive(self):
        self.build(errors={"podkill-tobe-r1": [(6.0, 7.0, "http_5xx", "upstream")]})
        r = judge_ha.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")

    def test_the_single_replica_arm_never_decides_the_verdict(self):
        self.build(errors={"rolling-asis-r1": [(16.0, 30.0, "http_5xx", "upstream")]})
        self.assertEqual(judge_ha.judge(self.d)["verdict"], "PASS")


if __name__ == "__main__":
    unittest.main()
