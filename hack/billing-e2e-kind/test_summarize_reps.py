#!/usr/bin/env python3
"""Checks hack/billing-e2e-kind/summarize_reps.py on run directories in the shapes score_cells.py writes.

    python3 hack/billing-e2e-kind/test_summarize_reps.py
"""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import summarize_reps  # noqa: E402

CUTS = ("engine-cut", "client-cancel")


def run(base, name, cells, targets=8):
    """One harness run: verdict.json and each cell's cell-verdict.json; cells maps a cell to its verdict."""
    d = os.path.join(base, name)
    for cell, verdict in cells.items():
        os.makedirs(os.path.join(d, "cells", cell))
        checks = {"cut": {"targets": targets if verdict == "PASS" else 0}} if cell in CUTS else {}
        with open(os.path.join(d, "cells", cell, "cell-verdict.json"), "w") as fh:
            json.dump({"cell": cell, "verdict": verdict, "checks": checks}, fh)
    run_verdict = "PASS" if all(v == "PASS" for v in cells.values()) else "FAIL"
    with open(os.path.join(d, "verdict.json"), "w") as fh:
        json.dump({"verdict": run_verdict, "cells": cells}, fh)


def full(**over):
    cells = {c: "PASS" for c in ("baseline", "dup-id", "engine-cut", "client-cancel", "after-gap")}
    cells.update({k.replace("_", "-"): v for k, v in over.items()})
    return cells


class SummarizeRepsTest(unittest.TestCase):

    def summarize(self, build, reps):
        with tempfile.TemporaryDirectory() as base:
            build(base)
            rc = summarize_reps.main(base, reps)
            with open(os.path.join(base, "summary.json")) as fh:
                return rc, json.load(fh)

    def test_every_run_passing_passes_and_counts_the_cut_streams(self):
        def build(base):
            run(base, "full", full())
            for i in (1, 2):
                run(base, "cuts-%02d" % i, {c: "PASS" for c in CUTS})
        rc, s = self.summarize(build, 2)
        self.assertEqual((rc, s["verdict"]), (0, "PASS"))
        self.assertEqual(s["cells"]["engine-cut"], {"runs": 3, "PASS": 3, "cut_streams": 24})
        self.assertEqual(s["cells"]["client-cancel"]["cut_streams"], 24)

    def test_a_missing_repetition_is_not_a_pass(self):
        # A run that never wrote its directory is absent, and absent is not the same as passed.
        def build(base):
            run(base, "full", full())
            run(base, "cuts-01", {c: "PASS" for c in CUTS})
        rc, s = self.summarize(build, 2)
        self.assertEqual((rc, s["verdict"]), (3, "NO_RESULT"))
        self.assertIn("cuts-02", " ".join(s["problems"]))

    def test_a_missing_full_run_is_not_a_pass(self):
        def build(base):
            for i in (1, 2):
                run(base, "cuts-%02d" % i, {c: "PASS" for c in CUTS})
        rc, s = self.summarize(build, 2)
        self.assertEqual((rc, s["verdict"]), (3, "NO_RESULT"))

    def test_one_harness_error_among_passes_makes_the_set_no_result(self):
        def build(base):
            run(base, "full", full())
            run(base, "cuts-01", {"engine-cut": "PASS", "client-cancel": "HARNESS_ERROR"})
            run(base, "cuts-02", {c: "PASS" for c in CUTS})
        rc, s = self.summarize(build, 2)
        self.assertEqual((rc, s["verdict"]), (3, "NO_RESULT"))
        self.assertEqual(s["cells"]["client-cancel"], {"runs": 3, "PASS": 2, "HARNESS_ERROR": 1, "cut_streams": 16})

    def test_a_repetition_missing_a_cut_cell_is_not_a_pass(self):
        def build(base):
            run(base, "full", full())
            run(base, "cuts-01", {"engine-cut": "PASS"})
        rc, s = self.summarize(build, 1)
        self.assertEqual((rc, s["verdict"]), (3, "NO_RESULT"))
        self.assertIn("client-cancel", " ".join(s["problems"]))

    def test_a_run_whose_cell_verdict_is_missing_or_not_pass_is_not_a_pass(self):
        # verdict.json alone says PASS; the cell's own record is what the claim rests on.
        for damage, want in (("missing", (3, "NO_RESULT")), ("FAIL", (1, "FAIL"))):
            def build(base, damage=damage):
                run(base, "full", full())
                run(base, "cuts-01", {c: "PASS" for c in CUTS})
                f = os.path.join(base, "cuts-01", "cells", "engine-cut", "cell-verdict.json")
                if damage == "missing":
                    os.remove(f)
                else:
                    json.dump({"verdict": "FAIL", "checks": {}}, open(f, "w"))
            rc, s = self.summarize(build, 1)
            self.assertEqual((rc, s["verdict"]), want, damage)
            self.assertIn("cuts-01: engine-cut", " ".join(s["problems"]), damage)


if __name__ == "__main__":
    unittest.main()
