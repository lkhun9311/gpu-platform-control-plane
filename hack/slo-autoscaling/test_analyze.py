"""Tests for analyze.py on the committed runs, each with the evidence of one criterion taken away.

    python3 -m unittest hack/slo-autoscaling/test_analyze.py
"""

import io
import os
import shutil
import sys
import tempfile
import unittest
from contextlib import redirect_stdout

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import analyze  # noqa: E402

RUNS = os.path.join(HERE, "runs")


def score(run):
    buf = io.StringIO()
    with redirect_stdout(buf):
        rc = analyze.run_main(run)
    return rc, buf.getvalue()


class Analyze(unittest.TestCase):
    def copy(self, name, as_name=None):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, True)
        dst = os.path.join(tmp, as_name or name)
        shutil.copytree(os.path.join(RUNS, name), dst)
        return dst

    def test_committed_runs_print_their_committed_summaries(self):
        want = {"20261204T122551Z-step": 1, "20261204T123252Z-step": 0, "20261204T123840Z-outage": 0,
                "20261204T124429Z-control": 0, "20261204T124947Z-step-nokeepalive": 0}
        for name, rc_want in want.items():
            rc, out = score(os.path.join(RUNS, name))
            with open(os.path.join(RUNS, name, "summary.txt")) as f:
                self.assertEqual(out, f.read(), name)
            # A run that printed FAIL exits non-zero, so a caller cannot take it for a pass.
            self.assertEqual(rc, rc_want, name)
            self.assertEqual(rc != 0, ": FAIL" in out or "NO EVIDENCE" in out, name)

    def test_an_empty_log_is_no_evidence_of_no_decision(self):
        run = self.copy("20261204T123840Z-outage")
        open(os.path.join(run, "reconciler.log"), "w").close()
        rc, out = score(run)
        self.assertIn("B1 NO EVIDENCE: reconciler.log holds no line", out)
        self.assertNotIn("B1 replicas", out)
        self.assertEqual(rc, 1)

    def test_decisions_in_another_encoding_are_not_zero_decisions(self):
        for name, mark in (("20261204T123840Z-outage", "B1 NO EVIDENCE"), ("20261204T122551Z-step", "A1 NO EVIDENCE")):
            run = self.copy(name)
            path = os.path.join(run, "reconciler.log")
            with open(path) as f:
                text = f.read()
            with open(path, "w") as f:
                f.write(text.replace("\tINFO\t", "\tinfo\t"))
            rc, out = score(run)
            self.assertIn(mark, out, name)
            self.assertIn("Autoscaling line(s) this scorer cannot read", out, name)
            self.assertEqual(rc, 1, name)

    def test_the_control_rests_on_the_replica_timeline(self):
        rc, out = score(os.path.join(RUNS, "20261204T124429Z-control"))
        self.assertIn("spec replicas seen [1] over 283 timeline samples", out)
        self.assertEqual(rc, 0)
        run = self.copy("20261204T124429Z-control")
        with open(os.path.join(run, "timeline.tsv")) as f:
            head = f.readline()
        with open(os.path.join(run, "timeline.tsv"), "w") as f:
            f.write(head)
        rc, out = score(run)
        self.assertIn("control NO EVIDENCE", out)
        self.assertEqual(rc, 1)

    def test_a_control_whose_replicas_moved_fails(self):
        run = self.copy("20261204T123252Z-step", "20261204T123252Z-control")
        rc, out = score(run)
        self.assertRegex(out, r"control: fixed replicas, spec replicas seen \[\d+(, \d+)+\].*: FAIL")
        self.assertEqual(rc, 1)

    def test_an_unknown_run_name_is_refused(self):
        for suffix in ("soak", "control-copy", "outage-2"):
            run = self.copy("20261204T124429Z-control", "20261204T124429Z-" + suffix)
            with self.assertRaises(SystemExit) as e:
                score(run)
            self.assertIn("not step, outage or control", str(e.exception), suffix)

    def test_a_log_that_stops_before_the_outage_ends_is_no_evidence(self):
        run = self.copy("20261204T123840Z-outage")
        path = os.path.join(run, "reconciler.log")
        with open(path) as f:
            first = f.readline()
        with open(path, "w") as f:
            f.write(first)
        rc, out = score(run)
        self.assertIn("B1 NO EVIDENCE: the timestamped lines of reconciler.log do not span the outage", out)
        self.assertEqual(rc, 1)

    def test_a_control_timeline_that_does_not_span_the_load_is_no_evidence(self):
        run = self.copy("20261204T124429Z-control")
        path = os.path.join(run, "timeline.tsv")
        with open(path) as f:
            lines = f.readlines()
        with open(path, "w") as f:
            f.writelines(lines[:2])
        rc, out = score(run)
        self.assertIn("control NO EVIDENCE: the timeline's 1 sample(s) do not span the load", out)
        self.assertEqual(rc, 1)

    # Mutation that turns it red: ask only that some sample lies in the outage.
    def test_an_outage_seen_in_one_sample_is_no_evidence(self):
        run = self.copy("20261204T123840Z-outage")
        path = os.path.join(run, "timeline.tsv")
        with open(os.path.join(run, "metrics_down_at")) as f:
            down = float(f.read())
        with open(path) as f:
            lines = f.readlines()
        before = [x for x in lines[1:] if float(x.split("\t")[0]) < down]
        inside = [x for x in lines[1:] if float(x.split("\t")[0]) > down + 20]
        with open(path, "w") as f:
            f.writelines([lines[0], before[-1], inside[0]])
        rc, out = score(run)
        self.assertIn("B1 NO EVIDENCE: the timeline leaves more than 5s of the outage", out)
        self.assertEqual(rc, 1)

    # Mutation that turns it red: check only the ends of the timeline.
    def test_a_control_timeline_with_a_gap_is_no_evidence(self):
        run = self.copy("20261204T124429Z-control")
        path = os.path.join(run, "timeline.tsv")
        with open(path) as f:
            lines = f.readlines()
        with open(path, "w") as f:
            f.writelines(lines[:2] + lines[-1:])
        rc, out = score(run)
        self.assertIn("control NO EVIDENCE: the timeline's 2 sample(s) leave a gap", out)
        self.assertEqual(rc, 1)


if __name__ == "__main__":
    unittest.main()
