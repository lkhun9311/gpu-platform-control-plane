"""Tests cell_check.py against what each study's own scorer voids, so the runner never buys a cell after one that cannot count.

    python3 hack/eks-serve/holdcap-study/test_cell_check.py
"""

import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cell_check  # noqa: E402
import score  # noqa: E402
from test_score import Run  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
SAVED_RUN = os.path.join(HERE, "runs", "eks-session-20261211T161335Z", "holdcap-study")


class ProductOffTest(unittest.TestCase):
    """The product study voids a block whose Off cell lost premium requests, so the check must too."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.r = Run(self.tmp)

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def check(self, seed, arm):
        for s in score.SEEDS:
            for a in score.ARMS:
                self.r.sums(s, a)
        return cell_check.check(self.r.run, score.cell_name(seed, arm), self.r.traces)

    def test_the_fixture_off_cell_is_valid(self):
        self.assertEqual(self.check(851, "Off"), [])

    def test_an_off_cell_that_lost_premium_requests_is_invalid(self):
        self.r.edit_rows(851, "Off", lambda r: r.update(httpStatus=0, errorKind="timeout")
                         if r["tenant"] == score.PREMIUM and r["index"] < 5 else None)
        verdict, lines = self.r.score()
        self.assertEqual(verdict, "inconclusive", lines)
        why = self.check(851, "Off")
        self.assertTrue(any(w.startswith("Off premium loss") for w in why), why)


@unittest.skipUnless(os.path.isdir(SAVED_RUN), "archives not present")
class DerivedTracesTest(unittest.TestCase):
    """A saved-study archive without its copied traces still scores, so the check derives them as the scorer does."""

    def test_the_dedicated_cells_are_valid_without_the_archived_trace_copies(self):
        tmp = tempfile.mkdtemp()
        try:
            run = os.path.join(tmp, "holdcap-study")
            shutil.copytree(SAVED_RUN, run, ignore=shutil.ignore_patterns("traces"))
            self.assertFalse(os.path.exists(os.path.join(run, "traces")))
            for name in ("851-DedicatedPremium", "852-DedicatedContender", "853-Shared"):
                self.assertEqual(cell_check.check(run, name), [], name)
        finally:
            shutil.rmtree(tmp)


if __name__ == "__main__":
    unittest.main()
