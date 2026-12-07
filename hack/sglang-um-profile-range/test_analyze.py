"""Offline checks of analyze.py's rule on written bench results: python3 -m unittest test_analyze (from this directory)."""

import json
import os
import tempfile
import unittest

import analyze


def write(out, arm, c, r, itl, completed=None):
    d = os.path.join(out, arm, f"c{c}")
    os.makedirs(d, exist_ok=True)
    rec = {"completed": analyze.nprompts(c) if completed is None else completed, "mean_itl_ms": itl, "p99_itl_ms": itl * 1.1,
           "mean_tpot_ms": itl, "output_throughput": 1000 / itl}
    with open(os.path.join(d, f"rep{r}.json"), "w") as f:
        f.write(json.dumps(rec) + "\n")


def fill(out, u0, u1):
    for c in analyze.CS:
        for r, (a, b) in enumerate(zip(u0[c], u1[c]), 1):
            write(out, "U0", c, r, a)
            write(out, "U1", c, r, b)


class Rule(unittest.TestCase):
    def setUp(self):
        self.out = tempfile.mkdtemp()

    def test_lower_by_more_than_spread_improves(self):
        fill(self.out, {1: [3.00, 3.02, 3.01], 64: [5, 5, 5]}, {1: [2.90, 2.91, 2.92], 64: [5, 5, 5]})
        found, v = analyze.judge(self.out)
        self.assertEqual(v, "improves")
        self.assertAlmostEqual(found[1]["spread_u0"], 0.02)

    def test_lower_by_less_than_spread_is_noise(self):
        fill(self.out, {1: [3.00, 3.10, 3.05], 64: [5.0, 5.2, 5.1]}, {1: [3.00, 3.02, 3.04], 64: [5.0, 5.1, 5.1]})
        self.assertEqual(analyze.judge(self.out)[1], "within noise")

    def test_higher_u1_is_noise_not_improves(self):
        fill(self.out, {1: [3.0, 3.0, 3.0], 64: [5, 5, 5]}, {1: [3.5, 3.5, 3.5], 64: [6, 6, 6]})
        self.assertEqual(analyze.judge(self.out)[1], "within noise")

    def test_missing_rep_is_incomplete(self):
        fill(self.out, {1: [3.0, 3.0, 3.0], 64: [5, 5, 5]}, {1: [3.0, 3.0, 3.0], 64: [5, 5, 5]})
        os.remove(os.path.join(self.out, "U1", "c64", "rep3.json"))
        self.assertEqual(analyze.judge(self.out)[1], "incomplete")

    def test_short_rep_is_incomplete(self):
        fill(self.out, {1: [3.0, 3.0, 3.0], 64: [5, 5, 5]}, {1: [3.0, 3.0, 3.0], 64: [5, 5, 5]})
        write(self.out, "U0", 1, 2, 3.0, completed=63)
        self.assertEqual(analyze.judge(self.out)[1], "incomplete")

    def test_improvement_at_one_c_counts_even_if_other_is_incomplete(self):
        fill(self.out, {1: [3.0, 3.01, 3.0], 64: [5, 5, 5]}, {1: [2.5, 2.5, 2.5], 64: [5, 5, 5]})
        os.remove(os.path.join(self.out, "U0", "c64", "rep1.json"))
        self.assertEqual(analyze.judge(self.out)[1], "improves")


if __name__ == "__main__":
    unittest.main()
