"""Tests score_reproduce.py on a synthetic run built to pass every line, and on copies bent one rule at a time.

    python3 hack/eks-serve/holdcap-study/test_score_reproduce.py

The registered tolerance is a number, so one test also derives it again from the committed archives with combined.py
and fails if the two ever disagree.
"""

import hashlib
import json
import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import combined  # noqa: E402
import score  # noqa: E402
import score_reproduce  # noqa: E402
from test_score_capacity import HARNESS, Run, slow_premium, synthetic_traces  # noqa: E402

P = score.PREMIUM
HERE = os.path.dirname(os.path.abspath(__file__))
RUNS = os.path.join(HERE, "runs")


class ReproduceRun(Run):
    """The capacity fixture's Shared and SharedOff cells, restamped with the reproduction study."""

    def __init__(self, root, traces):
        self.traces = traces
        self.run = os.path.join(root, "run")
        os.makedirs(os.path.join(self.run, "cells"))
        self.identity = {"argo": {"gateway": "abc"}, "node": "aws:///ap-northeast-2c/i-1",
                         "pods": {"gateway": {"uid": "g", "restarts": 0}}}
        with open(os.path.join(self.run, "identity-start.json"), "w") as f:
            json.dump(self.identity, f)
        with open(os.path.join(self.run, "benchharness.sha256"), "w") as f:
            f.write(HARNESS + "\n")
        with open(os.path.join(self.run, "study-id.txt"), "w") as f:
            f.write(score_reproduce.STUDY + "\n")
        n = 0
        for seed in score_reproduce.SEEDS:
            for arm in score_reproduce.ORDER[seed]:
                n += 1
                name = f"{seed}-{arm}"
                self.cell(name, n)
                self.restamp(name)

    def restamp(self, name):
        self.edit_rows(name, lambda r, k: r.update(study=score_reproduce.STUDY))
        path = os.path.join(self.dir(name), "raw.jsonl.sender.json")
        with open(path) as f:
            sender = json.load(f)
        sender["study"] = score_reproduce.STUDY
        with open(path, "w") as f:
            json.dump(sender, f)

    def judge(self, report=None):
        for name in os.listdir(os.path.join(self.run, "cells")):
            self.sums(os.path.join(self.run, "cells", name))
        return score_reproduce.judge(self.run, self.traces, self.identity, report)


class ReproduceTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = ReproduceRun(self.tmp, os.path.join(self.tmp, "traces"))
        for seed in score_reproduce.SEEDS:
            # SharedOff's premium as every earlier Off cell had it: about 1,500 ms at the p99.
            self.r.edit_rows(f"{seed}-SharedOff", slow_premium(1500, 10))

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def verdict(self):
        verdict, lines = self.r.judge()
        return verdict, "\n".join(lines)

    def test_the_fixture_reproduces(self):
        verdict, text = self.verdict()
        self.assertEqual(verdict, "reproduced", text)
        self.assertIn("R3 Shared / SharedOff premium p99 400.0 / 1500.0 ms = 0.267", text)

    def test_a_shared_p99_over_the_tolerance_is_not_reproduced(self):
        self.r.edit_rows("852-Shared", slow_premium(560, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 852 BAD R2", text)
        self.assertIn("block 852 ok  R1", text)

    def test_a_shared_p99_at_the_tolerance_holds(self):
        self.r.edit_rows("852-Shared", slow_premium(541.7, 10))
        self.assertEqual(self.verdict()[0], "reproduced")

    def test_an_off_as_fast_as_holdcap_is_not_reproduced(self):
        # 400 / 700 ms is 0.57, inside the SLO for HoldCap but not half of Off's.
        self.r.edit_rows("853-SharedOff", slow_premium(700, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 853 BAD R3", text)

    def test_an_off_that_served_too_few_is_void_not_an_improvement(self):
        def fail(r, k):
            if r["tenant"] == P and k < 2:
                r["engineOutputTokens"] = 1
        self.r.edit_rows("851-SharedOff", fail)
        verdict, text = self.verdict()
        self.assertEqual(verdict, "inconclusive", text)
        self.assertIn("block 851 R3 unusable", text)

    def test_a_missing_cell_is_inconclusive(self):
        shutil.rmtree(self.r.dir("853-Shared"))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "inconclusive", text)
        self.assertIn("block 853 void: 853-Shared unscorable", text)

    def test_a_failure_beside_a_void_block_still_refutes(self):
        shutil.rmtree(self.r.dir("853-Shared"))
        self.r.edit_rows("851-Shared", slow_premium(650, 10))
        self.assertEqual(self.verdict()[0], "not reproduced")

    def test_the_order_is_the_registered_one(self):
        with open(os.path.join(HERE, "lib.sh")) as f:
            self.assertIn('"$REPRODUCE_STUDY_ID") echo "SharedOff Shared SharedOff Shared SharedOff Shared " ;;', f.read())
        for seed in score_reproduce.SEEDS:
            got = sorted(score_reproduce.ARMS, key=lambda a: hashlib.sha256(f"{seed}/{a}".encode()).hexdigest())
            self.assertEqual(tuple(got), score_reproduce.ORDER[seed])


@unittest.skipUnless(os.path.isdir(os.path.join(RUNS, "eks-session-20261211T161335Z")), "archives not present")
class ToleranceTest(unittest.TestCase):
    def test_the_registered_tolerance_is_the_one_the_archives_derive(self):
        names = ["20261021T021149Z", "eks-session-20261207T053855Z", "eks-session-20261207T073854Z",
                 "eks-session-20261208T142318Z", "eks-session-20261209T014315Z", "eks-session-20261211T161335Z"]
        sessions = [combined.read_session(os.path.join(RUNS, n), score.DEFAULT_TRACES) for n in names]
        line = combined.next_line(sessions)[0]
        self.assertTrue(line.endswith(f"= {score_reproduce.TOLERANCE_MS} ms"), line)


if __name__ == "__main__":
    unittest.main()
