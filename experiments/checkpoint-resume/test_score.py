"""Tests for score.py on the committed run, and on that run with the resume arm replaced by a restart.

    python3 -m unittest experiments/checkpoint-resume/test_score.py
"""

import io
import json
import os
import shutil
import sys
import tempfile
import unittest
from contextlib import redirect_stdout

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score  # noqa: E402

RUN = os.path.join(HERE, "..", "..", "hack", "checkpoint-resume-20261009T020455Z")


def run_score(run):
    buf, argv = io.StringIO(), sys.argv
    sys.argv = ["score.py", run]
    try:
        with redirect_stdout(buf):
            rc = score.main()
    finally:
        sys.argv = argv
    return rc, buf.getvalue()


class Score(unittest.TestCase):
    def test_the_committed_run_is_valid_with_every_reading_held(self):
        rc, out = run_score(RUN)
        self.assertEqual(rc, 0, out)
        self.assertIn("\nVALID\n", out)
        self.assertIn("READINGS HELD", out)
        self.assertNotIn("MISSED", out)

    def test_a_resume_arm_that_began_again_misses_its_readings(self):
        # A restart from step 0 ends at the reference parameters too, so diff 0 alone cannot show a resume.
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        run = os.path.join(tmp, "run")
        shutil.copytree(RUN, run)
        for rep in (1, 2, 3):
            for ext in (".jsonl", ".pods"):
                shutil.copyfile(os.path.join(run, f"restart-{rep}{ext}"), os.path.join(run, f"resume-{rep}{ext}"))
        rc, out = run_score(run)
        self.assertEqual(rc, 3, out)
        self.assertIn("\nVALID\n", out)
        self.assertIn("MISSED: resume-1 ran 64 steps, registered 40", out)
        self.assertIn("MISSED: resume-3 resumed from [0]", out)
        self.assertIn("READINGS MISSED: 6", out)

    def test_a_final_record_cut_short_is_void(self):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        run = os.path.join(tmp, "run")
        shutil.copytree(RUN, run)
        path = os.path.join(run, "resume-1.jsonl")
        out = []
        with open(path) as f:
            for line in f:
                if line.startswith("{"):
                    r = json.loads(line)
                    if r.get("event") == "step" and r.get("step") == score.STEPS:
                        r["params"] = r["params"][:-1]
                    line = json.dumps(r) + "\n"
                out.append(line)
        with open(path, "w") as f:
            f.writelines(out)
        rc, text = run_score(run)
        self.assertEqual(rc, 1, text)
        self.assertIn("INVALID: resume-1 ended with", text)

    # Mutation that turns it red: drop the isfinite check.
    def test_a_parameter_that_is_not_finite_is_void(self):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        run = os.path.join(tmp, "run")
        shutil.copytree(RUN, run)
        path = os.path.join(run, "resume-1.jsonl")
        out = []
        with open(path) as f:
            for line in f:
                if line.startswith("{"):
                    r = json.loads(line)
                    if r.get("event") == "step" and r.get("step") == score.STEPS:
                        r["params"][-1] = float("nan")
                    line = json.dumps(r) + "\n"
                out.append(line)
        with open(path, "w") as f:
            f.writelines(out)
        rc, text = run_score(run)
        self.assertEqual(rc, 1, text)
        self.assertIn("not finite", text)

    def test_a_void_run_is_still_void(self):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        run = os.path.join(tmp, "run")
        shutil.copytree(RUN, run)
        os.remove(os.path.join(run, "resume-2.jsonl"))
        rc, out = run_score(run)
        self.assertEqual(rc, 1, out)
        self.assertIn("VOID", out)


if __name__ == "__main__":
    unittest.main()
