#!/usr/bin/env python3
"""Checks hack/billing-e2e-kind/repeat.sh with the harness replaced by a stub that records each call.

    python3 hack/billing-e2e-kind/test_repeat.py
"""
import json
import os
import shutil
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))

# The stub writes the verdict files a scored run leaves, PASS unless FAIL_RUN names this run's directory.
STUB = r'''#!/usr/bin/env bash
echo "${OUT##*/} cells=${CELLS:-all}" >>"$CALLS"
mkdir -p "$OUT"
cells=${CELLS:-baseline engine-cut client-cancel after-gap}
v=PASS; [ "${OUT##*/}" = "${FAIL_RUN:-}" ] && v=FAIL
for c in $cells; do
  mkdir -p "$OUT/cells/$c"
  printf '{"verdict": "%s", "checks": {"cut": {"targets": 8}}}' "$v" >"$OUT/cells/$c/cell-verdict.json"
done
printf '{"verdict": "%s", "cells": {%s}}' "$v" "$(for c in $cells; do printf '"%s": "%s",' "$c" "$v"; done | sed 's/,$//')" >"$OUT/verdict.json"
[ "$v" = PASS ]
'''


class RepeatTest(unittest.TestCase):

    def go(self, reps, fail_run="", cells=None):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        os.makedirs(os.path.join(root, "hack", "billing-e2e-kind"))
        for f in ("repeat.sh", "summarize_reps.py", "decide.py"):
            shutil.copy(os.path.join(HERE, f), os.path.join(root, "hack", "billing-e2e-kind", f))
        with open(os.path.join(root, "hack", "billing-e2e-kind.sh"), "w") as fh:
            fh.write(STUB)
        calls, base = os.path.join(root, "calls"), os.path.join(root, "out")
        env = dict(os.environ, CALLS=calls, BASE=base, REPS=str(reps), FAIL_RUN=fail_run)
        env.pop("CELLS", None)
        if cells is not None:
            env["CELLS"] = cells
        p = subprocess.run(["bash", os.path.join(root, "hack", "billing-e2e-kind", "repeat.sh")], env=env,
                           capture_output=True, text=True, timeout=60)
        with open(calls) as fh:
            return p.returncode, fh.read().split("\n")[:-1], json.load(open(os.path.join(base, "summary.json")))

    def test_the_full_set_once_then_the_cut_cells_reps_times(self):
        rc, calls, s = self.go(3)
        self.assertEqual(calls, ["full cells=all"] + ["cuts-%02d cells=engine-cut client-cancel" % i for i in (1, 2, 3)])
        self.assertEqual((rc, s["verdict"]), (0, "PASS"))
        self.assertEqual(s["cells"]["engine-cut"]["cut_streams"], 32)

    def test_a_failed_run_does_not_stop_the_rest_and_fails_the_set(self):
        rc, calls, s = self.go(3, fail_run="cuts-02")
        self.assertEqual(len(calls), 4)
        self.assertEqual((rc, s["verdict"]), (1, "FAIL"))

    def test_an_inherited_cells_does_not_narrow_the_full_set(self):
        rc, calls, s = self.go(1, cells="baseline")
        self.assertEqual(calls[0], "full cells=all")

    def test_a_base_holding_earlier_runs_is_refused_before_anything_runs(self):
        # An earlier PASS left in place would be summarized as this session's if every new run failed before scoring.
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        os.makedirs(os.path.join(root, "full"))
        open(os.path.join(root, "full", "verdict.json"), "w").write('{"verdict": "PASS"}')
        calls = os.path.join(root, "calls")
        p = subprocess.run(["bash", os.path.join(HERE, "repeat.sh")], env=dict(os.environ, BASE=root, REPS="1", CALLS=calls),
                           capture_output=True, text=True, timeout=60)
        self.assertEqual(p.returncode, 2, p.stderr)
        self.assertFalse(os.path.exists(calls))

    def test_reps_must_be_positive(self):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        p = subprocess.run(["bash", os.path.join(HERE, "repeat.sh")], env=dict(os.environ, BASE=root, REPS="0"),
                           capture_output=True, text=True, timeout=60)
        self.assertEqual(p.returncode, 2, p.stderr)


if __name__ == "__main__":
    unittest.main()
