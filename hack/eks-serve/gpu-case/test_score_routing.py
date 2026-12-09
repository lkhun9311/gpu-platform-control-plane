#!/usr/bin/env python3
"""Tests of the routing verdict's wording and of the p99 tail it rests on, with no evidence directory needed.

  python3 -m unittest hack/eks-serve/gpu-case/test_score_routing.py
"""
import contextlib
import io
import math
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score_routing as sr  # noqa: E402


def tail(indexes, qmin=5, qmax=None, p99=1000.0):
    return {"p99": p99, "rank": 481, "size": 5, "above": list(indexes[:4]), "tied": list(indexes[4:]),
            "qualify_min": qmin, "qualify_max": qmin if qmax is None else qmax}


def cell(H, warm_p99, goodput, cold=5, indexes=(1, 2, 3, 4, 5), p99=1000.0, qmax=None):
    t = tail(list(indexes), cold, qmax, p99)
    return {"n": 485, "H": H, "p50": 80.0, "p99": p99, "warm_p99": warm_p99, "goodput": goodput,
            "tail": t, "rows": {i: (p99, "a", 1.0, True) for i in indexes}, "gw_p50": None, "gw_p99": None}


def run(cells):
    saved = sr.validate, sr.cell
    sr.validate = lambda *a, **k: []
    sr.cell = lambda study_dir, b, a: cells[(b, a)]
    out = io.StringIO()
    try:
        with contextlib.redirect_stdout(out):
            code = sr.main(["unused"])
    finally:
        sr.validate, sr.cell = saved
    return code, out.getvalue().splitlines()


def passing():
    # The two arms' tails are different requests unless a test says otherwise.
    return {(b, "LeastQueue"): cell(0.55, 2000.0, 0.79, indexes=(11, 12, 13, 14, 15), p99=2000.0) for b in sr.BLOCKS} | \
           {(b, "PrefixAffinity"): cell(0.82, 1000.0, 0.80) for b in sr.BLOCKS}


def p5(lines, block):
    return next(l for l in lines if l.startswith("P5 ") and block in l)


class VerdictWording(unittest.TestCase):
    def test_a_pass_names_the_one_block_p3_is_judged_in(self):
        code, lines = run(passing())
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: P1, P2 and P4 held in both blocks, and P3 in shared-942")
        # P3 is judged once, for shared-942, so the summary must not claim it for shared-941.
        self.assertEqual([l.split(":")[0] for l in lines if l.startswith("P3 ")], ["P3 tail set by cold misses shared-942"])

    def test_a_failed_p3_is_not_met(self):
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.55, 2000.0, 0.79, cold=1, indexes=(11, 12, 13, 14, 15))
        code, lines = run(cells)
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: not met, P3 tail set by cold misses shared-942")

    def test_a_p3_a_boundary_tie_leaves_undecided_is_refused(self):
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.55, 2000.0, 0.79, cold=3, qmax=5, indexes=(11, 12, 13, 14, 15))
        code, lines = run(cells)
        self.assertEqual(code, 2)
        self.assertEqual(lines[0], "verdict: incomplete, P3 shared-942: a tie at the p99 boundary leaves LeastQueue undecided")
        self.assertFalse([l for l in lines if l.startswith("P3 tail")])


class FullP99Comparability(unittest.TestCase):
    def test_the_same_tail_rows_print_no_direction(self):
        # 2026-12-08 shared-942: both arms' p99 was index 6, 3165.0 against 3142.6 ms.
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.53, 1996.2, 0.779, indexes=(13, 17, 12, 16, 6), p99=3142.6)
        cells[("shared-942", "PrefixAffinity")] = cell(0.82, 1114.3, 0.789, indexes=(13, 17, 12, 16, 6), p99=3165.0)
        code, lines = run(cells)
        self.assertEqual(code, 0)
        self.assertEqual(p5(lines, "shared-942"),
                         "P5 full p99 (reported, predicted unreliable) shared-942: same requests in both arms, not comparable  3165.0 against 3142.6 ms")
        # The other block's tails differ, so its direction is still printed.
        self.assertIn(": lower  1000.0 against 2000.0 ms", p5(lines, "shared-941"))

    def test_the_same_tail_with_a_different_boundary_request_keeps_the_direction(self):
        # The same five rows, but the p99 is index 5 in one arm and index 4 in the other.
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.53, 2000.0, 0.79, indexes=(1, 2, 3, 5, 4), p99=2000.0)
        cells[("shared-942", "PrefixAffinity")] = cell(0.82, 1000.0, 0.80, indexes=(1, 2, 3, 4, 5), p99=1900.0)
        code, lines = run(cells)
        self.assertIn(": lower  1900.0 against 2000.0 ms", p5(lines, "shared-942"))

    def test_different_tail_rows_keep_the_direction(self):
        cells = passing()
        cells[("shared-942", "PrefixAffinity")] = cell(0.82, 1000.0, 0.80, p99=2500.0)
        code, lines = run(cells)
        self.assertIn(": not lower  2500.0 against 2000.0 ms", p5(lines, "shared-942"))

    def test_the_tail_rows_are_printed_per_cell(self):
        code, lines = run(passing())
        rows = [l for l in lines if l.startswith("tail | ")]
        self.assertTrue(rows[0].startswith("tail | arm | block | "))
        self.assertEqual(len(rows), 5)
        self.assertIn("tail | LeastQueue | shared-941 | 481 of 485 | 4, 1 | 11 2000.0 a 1.00 yes;", rows[1])


class P99Tail(unittest.TestCase):
    def qualifies(self, yes):
        return lambda i: i in yes

    def test_482_rows_put_four_above_and_one_at_p99(self):
        ttft = {i: float(i) for i in range(482)}
        t = sr.p99_tail(ttft, self.qualifies({481, 480, 479, 478, 477}))
        self.assertEqual((t["rank"], t["size"], t["p99"]), (478, 5, 477.0))
        self.assertEqual((t["above"], t["tied"]), ([481, 480, 479, 478], [477]))
        self.assertEqual((t["qualify_min"], t["qualify_max"]), (5, 5))

    def test_ties_at_the_boundary_bound_the_qualifying_count(self):
        # 500 rows put six at or above p99: two above it, and eight tied at it for the four remaining places.
        ttft ={i: 1.0 for i in range(490)} | {490 + j: 9.0 for j in range(8)} | {498: 20.0, 499: 30.0}
        t = sr.p99_tail(ttft, self.qualifies({498, 499, 490}))
        self.assertEqual((t["rank"], t["size"], t["p99"]), (495, 6, 9.0))
        self.assertEqual(t["above"], [499, 498])
        self.assertEqual(len(t["tied"]), 8)
        # Only one tied row qualifies, so the four places hold at most one qualifying row and possibly none.
        self.assertEqual((t["qualify_min"], t["qualify_max"]), (2, 3))

    def test_failed_requests_tie_at_infinity(self):
        ttft = {i: float(i) for i in range(98)} | {98: math.inf, 99: math.inf}
        t = sr.p99_tail(ttft, self.qualifies({98}))
        self.assertEqual((t["p99"], t["size"]), (math.inf, 2))
        self.assertEqual((t["above"], t["tied"]), ([], [98, 99]))
        self.assertEqual((t["qualify_min"], t["qualify_max"]), (1, 1))


if __name__ == "__main__":
    unittest.main()
