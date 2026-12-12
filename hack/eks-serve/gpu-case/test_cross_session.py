#!/usr/bin/env python3
"""Pins the cross-session table to the archived rows and to the figures the result pages publish.

  python3 -m unittest hack/eks-serve/gpu-case/test_cross_session.py
"""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cross_session as cs  # noqa: E402

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "prefix-route")


class CrossSessionTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.t = cs.table(ROOT)

    def test_it_reproduces_the_published_2026_12_08_cells(self):
        # The figures of results/2026-12-08-prefix-routing-gpu/README.md, so the definitions here are the scorer's.
        want = {("shared-941", "LeastQueue"): (137.9, 2058.5, 2012.6),
                ("shared-941", "PrefixAffinity"): (80.5, 1384.4, 749.7),
                ("shared-942", "LeastQueue"): (201.9, 3142.6, 1996.2),
                ("shared-942", "PrefixAffinity"): (81.2, 3165.0, 1114.3)}
        for (b, a), (p50, p99, warm) in want.items():
            got = self.t[("2026-12-08-gpu-case", b, a)]
            self.assertEqual((round(got["p50"], 1), round(got["p99"], 1), round(got["warm_p99"], 1)), (p50, p99, warm),
                             f"{b} {a}")

    def test_the_spread_the_2x2_registered_is_the_widest_range_here(self):
        # The routing 2×2 took 240.1 ms from these three sessions; a change to the rows or the definitions moves it.
        ranges = {}
        for b in cs.BLOCKS:
            for a in cs.ARMS:
                v = [self.t[(s, b, a)]["p99"] for s in cs.SESSIONS]
                ranges[(b, a)] = round(max(v) - min(v), 1)
        self.assertEqual(ranges, {("shared-941", "LeastQueue"): 240.1, ("shared-941", "PrefixAffinity"): 70.0,
                                  ("shared-942", "LeastQueue"): 24.4, ("shared-942", "PrefixAffinity"): 26.0})

    def test_the_941_gap_and_the_942_tie_hold_in_every_session(self):
        # The page's cross-session paragraph states both, so both are checked against every session.
        for s in cs.SESSIONS:
            lq, pa = self.t[(s, "shared-941", "LeastQueue")], self.t[(s, "shared-941", "PrefixAffinity")]
            self.assertGreater(lq["p99"] - pa["p99"], 674.0, s)
            lq, pa = self.t[(s, "shared-942", "LeastQueue")], self.t[(s, "shared-942", "PrefixAffinity")]
            self.assertLess(abs(lq["p99"] - pa["p99"]), 25.0, s)

    def test_no_request_failed(self):
        for k, v in self.t.items():
            self.assertEqual(v["failed"], 0, k)


if __name__ == "__main__":
    unittest.main()
