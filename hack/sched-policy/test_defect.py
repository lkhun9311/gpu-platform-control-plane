#!/usr/bin/env python3
"""Tests defect.py on the kind study's own recordings, where `topology` on v0.18.3 shows the defect."""
import io
import os
import shutil
import tempfile
import unittest
from contextlib import redirect_stdout
from unittest import mock

import defect

RUN = os.path.join(os.path.dirname(os.path.abspath(__file__)), "runs/20261224-run1")


class Defect(unittest.TestCase):
    def judge(self, patched, missing=None):
        with tempfile.TemporaryDirectory() as top:
            for build, policy in (("release", "topology"), ("patched", patched)):
                for rep in (1, 2, 3):
                    d = os.path.join(top, f"{build}-{rep}", "topology")
                    os.makedirs(d)
                    if (build, rep) == missing:
                        continue
                    with open(os.path.join(RUN, policy, "give-back-singles.jsonl"), encoding="utf-8") as f, \
                            open(os.path.join(d, "give-back-singles.jsonl"), "w", encoding="utf-8") as g:
                        g.write(f.readline().replace(f'"policy": "{policy}"', '"policy": "topology"'))
                        shutil.copyfileobj(f, g)
            out = io.StringIO()
            with redirect_stdout(out):
                return defect.main(top), out.getvalue()

    def test_the_recorded_defect_and_a_build_that_serves_the_owner(self):
        real = defect.read
        # No patched build was ever recorded, so its figures are given: four jobs ended and an owner that ran at once.
        with mock.patch.object(defect, "read", lambda run: real(run) if "release" in run else (4.0, 4, 125)):
            code, out = self.judge("topology")
        self.assertEqual(code, 0, out)
        self.assertIn("release 1: the owner ran after 67.", out)

    def test_the_bounds_are_met_by_the_measured_wait_and_not_by_a_rounded_one(self):
        for wait, evicted, want in ((8.04, 4, "neither"), (8.0, 4, "served"), (30.04, 0, "defect"), (30.0, 0, "neither")):
            fake = mock.Mock(jobs={i: {"evicted": 1.0 if i < evicted else None} for i in range(8)}, pods={}, runs_after=lambda job, w=wait: w)
            with mock.patch.object(defect.score, "Segment", return_value=fake):
                self.assertEqual(defect.judge(*defect.read("x")[:2]), want, wait)

    def test_ending_jobs_without_serving_the_owner_is_no_fix(self):
        # This is what `quota` did on the release: jobs were ended and the cards lay on both nodes.
        code, out = self.judge("quota")
        self.assertEqual((code, out.count(": neither")), (1, 3), out)

    def test_a_patch_that_changes_nothing_is_not_a_fix(self):
        self.assertEqual(self.judge("topology")[0], 1)

    def test_a_run_that_is_missing_is_no_result(self):
        self.assertEqual(self.judge("quota", ("patched", 2))[0], 2)


if __name__ == "__main__":
    unittest.main()
