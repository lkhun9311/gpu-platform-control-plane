"""Tests reliability.py: its factors against the published tables, its rules on synthetic sessions, and one real fixture.

    python3 hack/eks-serve/holdcap-study/test_reliability.py
"""

import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import reliability  # noqa: E402
from test_score_capacity import slow_premium, synthetic_traces  # noqa: E402
from test_score_reproduce import ReproduceRun  # noqa: E402


def session(name, verdict="reproduced", p99=447.0, ratio=0.29):
    return {"session": name, "verdict": verdict, "p99": p99, "ratio": ratio}


class FactorTest(unittest.TestCase):
    # One-sided normal tolerance factors for 99% coverage at 95% confidence, as NIST/SEMATECH 7.2.6.3 tabulates them.
    def test_the_tolerance_factor_matches_the_published_table(self):
        for n, k in ((10, 3.981), (15, 3.520), (20, 3.295)):
            self.assertAlmostEqual(reliability.tolerance_factor(n), k, places=2, msg=n)

    def test_the_binomial_bound_after_no_failure_is_the_rule_of_three_exact_form(self):
        self.assertAlmostEqual(reliability.binomial_upper(0, 20), 1 - 0.05 ** (1 / 20), places=4)
        self.assertAlmostEqual(reliability.binomial_upper(1, 20), 0.2161, places=3)


class JudgeTest(unittest.TestCase):
    def twenty(self, spread=15.0):
        # Twenty sessions about 447 ms with the historical session-to-session spread.
        return [session(f"s{i}", p99=447.0 + spread * ((i % 5) - 2) / 1.5, ratio=0.29 + 0.002 * (i % 3))
                for i in range(20)]

    def test_twenty_sessions_like_the_earlier_six_are_reliable(self):
        verdict, lines = reliability.judge(self.twenty())
        self.assertEqual(verdict, "reliable", lines)
        self.assertTrue(any(line.startswith("ok  worst-block p99 tolerance bound") for line in lines), lines)

    def test_a_spread_too_wide_for_the_line_is_not_reliable(self):
        verdict, lines = reliability.judge(self.twenty(spread=40.0))
        self.assertEqual(verdict, "not reliable", lines)
        self.assertTrue(any(line.startswith("BAD worst-block p99") for line in lines), lines)

    def test_one_session_that_did_not_reproduce_refutes(self):
        figures = self.twenty()
        figures[3]["verdict"] = "not reproduced"
        self.assertEqual(reliability.judge(figures)[0], "not reliable")

    def test_too_few_complete_sessions_is_inconclusive(self):
        figures = self.twenty()
        for f in figures[:6]:
            f.update(verdict="inconclusive", p99=None, ratio=None)
        verdict, lines = reliability.judge(figures)
        self.assertEqual(verdict, "inconclusive", lines)
        self.assertIn("per-session failure probability, every launched session counted, an incomplete one as a "
                      "failure: 6 of 20", "\n".join(lines))

    # Every launched session must be passed; a set short of the registered twenty cannot be read as the result.
    def test_a_set_short_of_the_registered_sessions_is_inconclusive(self):
        verdict, lines = reliability.judge(self.twenty()[:19])
        self.assertEqual(verdict, "inconclusive", lines)

    def test_a_short_set_with_a_refutation_still_refutes(self):
        figures = self.twenty()[:12]
        figures[0]["verdict"] = "not reproduced"
        self.assertEqual(reliability.judge(figures)[0], "not reliable")


class SessionFiguresTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = ReproduceRun(self.tmp, os.path.join(self.tmp, "traces"))
        for seed in (851, 852, 853):
            self.r.edit_rows(f"{seed}-Off", slow_premium(1500, 10))
        self.r.edit_rows("852-HoldCap", slow_premium(450, 10))
        for name in os.listdir(os.path.join(self.r.run, "cells")):
            self.r.sums(os.path.join(self.r.run, "cells", name))

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def test_the_worst_block_is_taken(self):
        f = reliability.session_figures(self.r.run, os.path.join(self.tmp, "traces"))
        self.assertEqual(f["verdict"], "reproduced")
        self.assertEqual(f["p99"], 450.0)
        self.assertAlmostEqual(f["ratio"], 0.3, places=3)

    def test_the_cards_a_session_ran_on_are_read_from_its_cells(self):
        for name, uuid in (("851-HoldCap", "GPU-a"), ("852-Off", "GPU-a"), ("853-Off", "GPU-b")):
            with open(os.path.join(self.r.dir(name), "gpu.txt"), "w") as f:
                f.write(f"{uuid}, NVIDIA A10G, 570.1\n")
        f = reliability.session_figures(self.r.run, os.path.join(self.tmp, "traces"))
        self.assertEqual(f["cards"], ["GPU-a", "GPU-b"])

    def test_the_distinct_cards_across_sessions_are_counted(self):
        figures = JudgeTest().twenty()
        for i, f in enumerate(figures):
            f["cards"] = [f"GPU-{i % 18}"]
        _, lines = reliability.judge(figures)
        self.assertIn("distinct card UUIDs across the sessions: 18", "\n".join(lines))

    def test_a_session_with_a_missing_cell_is_not_complete(self):
        shutil.rmtree(self.r.dir("853-Off"))
        f = reliability.session_figures(self.r.run, os.path.join(self.tmp, "traces"))
        self.assertIsNone(f["p99"])


if __name__ == "__main__":
    unittest.main()
