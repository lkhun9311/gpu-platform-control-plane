#!/usr/bin/env python3
"""Tests of the routing verdict's wording, with the cells stubbed so no evidence directory is needed.

  python3 -m unittest hack/eks-serve/gpu-case/test_score_routing.py
"""
import contextlib
import io
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score_routing as sr  # noqa: E402


def cell(H, warm_p99, goodput, cold=5):
    return {"n": 485, "H": H, "p50": 80.0, "p99": 1000.0, "warm_p99": warm_p99, "goodput": goodput,
            "cold_early_tail": cold, "tail": 5, "gw_p50": None, "gw_p99": None}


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
    return {(b, "LeastQueue"): cell(0.55, 2000.0, 0.79) for b in sr.BLOCKS} | \
           {(b, "PrefixAffinity"): cell(0.82, 1000.0, 0.80) for b in sr.BLOCKS}


class VerdictWording(unittest.TestCase):
    def test_a_pass_names_the_one_block_p3_is_judged_in(self):
        code, lines = run(passing())
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: P1, P2 and P4 held in both blocks, and P3 in shared-942")
        # P3 is judged once, for shared-942, so the summary must not claim it for shared-941.
        self.assertEqual([l.split(":")[0] for l in lines if l.startswith("P3 ")], ["P3 tail set by cold misses shared-942"])

    def test_a_failed_p3_is_not_met(self):
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.55, 2000.0, 0.79, cold=1)
        code, lines = run(cells)
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: not met, P3 tail set by cold misses shared-942")


if __name__ == "__main__":
    unittest.main()
