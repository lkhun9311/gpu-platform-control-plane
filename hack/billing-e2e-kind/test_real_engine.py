#!/usr/bin/env python3
"""Checks the paid plan's driver, the two scripts its Pods run, and its precheck, with no cluster.

    python3 hack/billing-e2e-kind/test_real_engine.py
"""
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
sys.path.insert(0, HERE)
import test_long_streams  # noqa: E402  the busybox PATH of the client Pod
import test_score_cells as cells  # noqa: E402  the cell builder

CHUNK = 'data: {"choices":[{"index":0,"delta":{"content":"a"}}]}\n\n'

# The harness as the driver sees it: it records its cells, writes a verdict, and exits as a run of its kind does.
STUB = r'''#!/usr/bin/env bash
r=${OUT##*/}
echo "$r stop=$STOP_ON_NO_RESULT cells=$CELLS" >>"$CALLS"
case $r in
  "${SLOW:-}") printf '{"verdict": "PASS"}' >"$OUT/verdict.json"; sleep 30 ;;
  "${NO_RESULT:-}") printf '{"verdict": "HARNESS_ERROR"}' >"$OUT/verdict.json"; exit 3 ;;
  "${DIES:-}") exit 1 ;;
  "${MISSED_AND_FAILED:-}") printf '{"verdict": "FAIL"}' >"$OUT/verdict.json"; exit 3 ;;
  "${DIES_AFTER_PASS:-}") printf '{"verdict": "PASS"}' >"$OUT/verdict.json"; exit 1 ;;
  "${UNANSWERED:-}") printf '{"verdict": "NO_RESULT", "cells": {"engine-cut": "PASS"}}' >"$OUT/verdict.json"; exit 1 ;;
  "${FAILS:-}") printf '{"verdict": "FAIL"}' >"$OUT/verdict.json"; exit 1 ;;
esac
printf '{"verdict": "PASS"}' >"$OUT/verdict.json"
'''


class DriverTest(unittest.TestCase):

    def go(self, compared="PASS", rep_s=None, **env):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        os.makedirs(os.path.join(root, "hack", "billing-e2e-kind"))
        for name in ("real-engine.sh", "decide.py"):
            shutil.copy(os.path.join(HERE, name), os.path.join(root, "hack", "billing-e2e-kind"))
        if rep_s:
            driver = os.path.join(root, "hack", "billing-e2e-kind", "real-engine.sh")
            text = open(driver).read()
            self.assertIn("REP_S=900", text)
            open(driver, "w").write(text.replace("REP_S=900", "REP_S=%d" % rep_s))
        # Without a verdict it is a comparison that died, which exits 1 as one that disagrees does.
        compare = "import sys\nif %r:\n    open(sys.argv[2], 'w').write('{\"verdict\": \"%s\"}')\nsys.exit(1)\n" % (compared, compared)
        for name, text in (("billing-e2e-kind.sh", STUB), ("billing-e2e-kind/compare_class.py", compare)):
            with open(os.path.join(root, "hack", name), "w") as fh:
                fh.write(text)
        calls, base = os.path.join(root, "calls"), os.path.join(root, "set")
        clean = {k: v for k, v in os.environ.items() if k not in ("REPS", "KILLS", "BUDGET_S")}
        p = subprocess.run(["bash", os.path.join(root, "hack", "billing-e2e-kind", "real-engine.sh")],
                           env=dict(clean, BASE=base, CALLS=calls, **env), capture_output=True, text=True, timeout=60)
        lines = open(calls).read().splitlines() if os.path.exists(calls) else []
        state = open(os.path.join(base, "set.txt")).read() if os.path.exists(os.path.join(base, "set.txt")) else p.stderr
        return p.returncode, lines, state

    def test_the_registered_plan(self):
        rc, calls, state = self.go()
        self.assertEqual(rc, 0, state)
        self.assertIn("set=PASS", state)
        self.assertEqual(calls[0], "run-01 stop=1 cells=baseline redelivery ingest-lag mixed-late engine-cut gw-killed after-gap")
        self.assertEqual(calls[1:3], ["run-%02d stop=1 cells=engine-cut gw-killed" % i for i in (2, 3)])
        self.assertEqual(calls[3:], ["run-%02d stop=1 cells=engine-cut" % i for i in range(4, 11)])

    def test_nothing_runs_after_a_cell_that_is_no_result(self):
        for how in ("NO_RESULT", "DIES", "DIES_AFTER_PASS", "UNANSWERED", "MISSED_AND_FAILED"):
            rc, calls, state = self.go(**{how: "run-02"})
            self.assertEqual((rc, len(calls)), (3, 2), state)
            self.assertIn("set=NO RESULT", state)

    def test_a_refuted_cell_is_a_result_and_the_plan_goes_on(self):
        rc, calls, state = self.go(FAILS="run-02")
        self.assertEqual((rc, len(calls)), (1, 10), state)
        self.assertIn("set=FAIL", state)

    def test_an_invoice_the_records_contradict_fails_the_set(self):
        rc, calls, state = self.go(compared="FAIL")
        self.assertEqual((rc, len(calls)), (1, 10))
        self.assertIn("set=FAIL", state)

    def test_a_comparison_without_its_evidence_is_no_result(self):
        for env in ({"compared": "NO_RESULT"}, {"compared": ""}, {"compared": "NO_RESULT", "FAILS": "run-02"}):
            rc, calls, state = self.go(**env)
            self.assertEqual((rc, len(calls)), (3, 10), state)
            self.assertIn("set=NO RESULT", state)
            self.assertIn("stopped=the evidence", state)

    def test_a_stop_after_a_failure_is_no_result(self):
        rc, calls, state = self.go(FAILS="run-02", NO_RESULT="run-03")
        self.assertEqual((rc, len(calls)), (3, 3), state)
        self.assertIn("set=NO RESULT", state)

    def test_a_run_that_may_not_fit_is_not_started(self):
        rc, calls, state = self.go(BUDGET_S="2399")
        self.assertEqual((rc, calls), (3, []), state)
        self.assertIn("run 1 was not started", state)

    def test_a_run_that_outlasts_its_allowance_is_stopped_and_is_no_result(self):
        # Its cells had passed, and a set that took longer than was paid for would read as one.
        rc, calls, state = self.go(rep_s=1, SLOW="run-02")
        self.assertEqual((rc, len(calls)), (3, 2), state)
        self.assertIn("run 2 was stopped after its 1s", state)

    def test_bad_numbers_are_refused(self):
        for env in ({"REPS": "0"}, {"KILLS": "x"}, {"REPS": "2", "KILLS": "3"}):
            self.assertEqual(self.go(**env)[0], 2, env)


class PodScriptsTest(unittest.TestCase):

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tmp)
        self.bb = test_long_streams.Busybox(self.tmp)
        for applet in ("sed", "kill"):
            os.symlink(shutil.which("busybox"), os.path.join(self.bb.bin, applet))

    def sh(self, script, *args, env=None):
        p = subprocess.run([os.path.join(self.bb.bin, "sh"), os.path.join(HERE, script), *args],
                           env=dict(self.bb.env, **(env or {})), capture_output=True, text=True, timeout=30)
        return p.returncode, p.stdout.strip(), p.stderr

    def test_only_a_stream_whose_content_rose_is_growing(self):
        d = os.path.join(self.tmp, "out")
        os.mkdir(d)
        for i in range(12):
            with open(os.path.join(d, "%d.body" % i), "w") as fh:
                fh.write(CHUNK)

        def feed():
            time.sleep(0.7)
            for i in (1, 11):
                with open(os.path.join(d, "%d.body" % i), "a") as fh:
                    fh.write(CHUNK)
            # A role chunk carries no token.
            with open(os.path.join(d, "2.body"), "a") as fh:
                fh.write('data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}\n\n')
        t = threading.Thread(target=feed)
        t.start()
        rc, out, err = self.sh("streams-growing.sh", d, "2")
        t.join()
        self.assertEqual((rc, out), (0, "2"), err)

    def test_the_kill_reaches_the_one_process_of_the_container_and_nothing_else(self):
        cid = "a" * 64
        ours, other = (subprocess.Popen(["sleep", "60"]) for _ in range(2))
        self.addCleanup(other.kill)
        self.addCleanup(ours.kill)
        proc = os.path.join(self.tmp, "proc")
        for p, name in ((ours, cid), (other, "b" * 64)):
            os.makedirs(os.path.join(proc, str(p.pid)))
            with open(os.path.join(proc, str(p.pid), "cgroup"), "w") as fh:
                fh.write("0::/../../cri-containerd-%s.scope\n" % name)
        rc, out, err = self.sh("kill-process.sh", cid, env={"PROC": proc})
        self.assertEqual((rc, out), (0, str(ours.pid)), err)
        self.assertEqual(ours.wait(timeout=5), -9)
        self.assertIsNone(other.poll())
        # No process, an id too short to name one container, or a second process: nothing is killed.
        self.assertNotEqual(self.sh("kill-process.sh", "c" * 64, env={"PROC": proc})[0], 0)
        self.assertNotEqual(self.sh("kill-process.sh", "b" * 12, env={"PROC": proc})[0], 0)
        self.assertIsNone(other.poll())
        third = subprocess.Popen(["sleep", "60"])
        self.addCleanup(third.kill)
        os.makedirs(os.path.join(proc, str(third.pid)))
        with open(os.path.join(proc, str(third.pid), "cgroup"), "w") as fh:
            fh.write("0::/cri-containerd-%s.scope\n" % ("b" * 64))
        self.assertNotEqual(self.sh("kill-process.sh", "b" * 64, env={"PROC": proc})[0], 0)
        time.sleep(0.2)
        self.assertEqual((other.poll(), third.poll()), (None, None))


class PrecheckTest(unittest.TestCase):
    """fault_due, taken from the harness: a fault is due only when every stream is in flight and receiving tokens."""

    def due(self, live, grew):
        with open(os.path.join(ROOT, "hack", "billing-e2e-kind.sh")) as fh:
            body = re.search(r"^fault_due\(\) \{\n.*?^\}\n", fh.read(), re.S | re.M).group(0)
        script = "%s\nCN=8 CELL=c\nlog() { :; }\nfact() { echo \"$1=$2\"; }\nstreams_growing() { echo %s; }\nstreams_in_flight() { echo %s; }\nfault_due" % (body, grew, live)
        p = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
        return p.returncode, p.stdout

    def test_the_fault_waits_for_every_stream(self):
        rc, facts = self.due(8, 8)
        self.assertEqual(rc, 0)
        self.assertIn("streams_growing_at_fault=8\nstreams_in_flight_at_fault=8", facts)
        self.assertNotIn("harness_error", facts)
        for live, grew in ((7, 8), (8, 7), (0, 0), ("''", "''")):
            rc, facts = self.due(live, grew)
            self.assertNotEqual(rc, 0, (live, grew))
            self.assertIn("harness_error", facts)


class PerCellStopTest(unittest.TestCase):
    """The harness's own stop after a cell, taken from it and run on real cell records with the real programs."""

    def stopped(self, d):
        with open(os.path.join(ROOT, "hack", "billing-e2e-kind.sh")) as fh:
            block = re.search(r'^  if \[ "\$STOP_ON_NO_RESULT" = 1 \]; then\n.*?^  fi\n', fh.read(), re.S | re.M).group(0)
        script = 'log() { :; }\nSTOPPED=""\nfor cell in one two; do\n%sdone\necho "$cell ${STOPPED:-no}"' % block
        p = subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True,
                           env=dict(os.environ, STOP_ON_NO_RESULT="1", CD=d, LOG=os.devnull))
        return p.stdout.split()

    def test_it_stops_at_no_result_by_either_program_and_goes_on_after_a_failure(self):
        def other(d):
            with open(os.path.join(d, "client-raw", "out", "1.hdr"), "w") as fh:
                fh.write("  HTTP/1.1 200 X\n  X-Request-Id: another\n")

        def unreadable(d):
            # A time that cannot be read makes the scorer die with exit 1, and it writes no verdict.
            with open(os.path.join(d, "settings.json")) as fh:
                text = fh.read().replace(cells.FROM, "no time")
            with open(os.path.join(d, "settings.json"), "w") as fh:
                fh.write(text)
        for c, change, want in ((cells.cut(), None, ["two", "no"]), (cells.cut(final=True), None, ["two", "no"]),
                                (cells.cut(), other, ["one", "one"]), (cells.cut(), unreadable, ["one", "one"])):
            with tempfile.TemporaryDirectory() as root:
                d = c.save(root)
                if change:
                    change(d)
                self.assertEqual(self.stopped(d), want, change)


if __name__ == "__main__":
    unittest.main()
