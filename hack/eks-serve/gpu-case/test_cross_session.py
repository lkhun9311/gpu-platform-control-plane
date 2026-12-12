#!/usr/bin/env python3
"""Pins the cross-session table to the figures the result pages publish, from archived rows whose traces are the frozen ones.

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

    def test_every_figure_the_page_prints_is_pinned(self):
        # results/2026-12-08-prefix-routing-gpu/README.md, "The same cells in three sessions": p50, p99 and the p99
        # without compulsory misses for each policy, in that order, LeastQueue first.
        want = {
            ("2026-10-28-run2", "shared-941"): (208.5, 80.3, 2279.5, 1314.4, 2202.8, 1007.8),
            ("2026-12-06-gpu-case", "shared-941"): (139.5, 79.0, 2039.4, 1315.7, 2015.7, 1005.3),
            ("2026-12-08-gpu-case", "shared-941"): (137.9, 80.5, 2058.5, 1384.4, 2012.6, 749.7),
            ("2026-10-28-run2", "shared-942"): (194.0, 79.5, 3129.2, 3139.0, 1997.9, 1115.0),
            ("2026-12-06-gpu-case", "shared-942"): (201.1, 78.5, 3153.6, 3150.6, 1840.9, 1115.0),
            ("2026-12-08-gpu-case", "shared-942"): (201.9, 81.2, 3142.6, 3165.0, 1996.2, 1114.3),
        }
        for (s, b), v in want.items():
            lq, pa = self.t[(s, b, "LeastQueue")], self.t[(s, b, "PrefixAffinity")]
            got = tuple(round(x, 1) for x in (lq["p50"], pa["p50"], lq["p99"], pa["p99"], lq["warm_p99"], pa["warm_p99"]))
            self.assertEqual(got, v, f"{s} {b}")

    def test_a_trace_that_is_not_the_frozen_one_is_refused(self):
        saved = dict(cs.FROZEN)
        cs.FROZEN["shared-941"] = "0" * 64
        try:
            with self.assertRaisesRegex(ValueError, "is not the frozen"):
                cs.cell_stats(os.path.join(ROOT, cs.SESSIONS[0], "prefix-route-study"), "shared-941", "LeastQueue")
        finally:
            cs.FROZEN.clear()
            cs.FROZEN.update(saved)

    def test_a_cell_missing_a_row_is_refused(self):
        saved = cs.study.read_jsonl

        def drop_one(path):
            rows = saved(path)
            return rows[1:] if path.endswith("raw.jsonl") else rows
        cs.study.read_jsonl = drop_one
        try:
            with self.assertRaisesRegex(ValueError, "one per trace request"):
                cs.cell_stats(os.path.join(ROOT, cs.SESSIONS[0], "prefix-route-study"), "shared-941", "LeastQueue")
        finally:
            cs.study.read_jsonl = saved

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
