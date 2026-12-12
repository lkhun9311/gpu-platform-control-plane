"""Tests for the runner's shell parts that decide before or without a cluster, driven through a fake kubectl."""

import os
import stat
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))

FAKE_KUBECTL = """#!/bin/sh
echo "$*" >>"$FAKE_LOG"
case "$*" in
  *" exec "*) printf '%s' "$FAKE_EXEC_OUT"; exit "${FAKE_EXEC_RC:-0}" ;;
  *"get --raw"*) exit 1 ;;
esac
exit 1
"""


class Runner(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        bin_dir = os.path.join(self.tmp, "bin")
        os.makedirs(bin_dir)
        k = os.path.join(bin_dir, "kubectl")
        with open(k, "w") as f:
            f.write(FAKE_KUBECTL)
        os.chmod(k, os.stat(k).st_mode | stat.S_IEXEC)
        self.log = os.path.join(self.tmp, "calls")
        self.env = {**os.environ, "PATH": bin_dir + os.pathsep + os.environ["PATH"], "FAKE_LOG": self.log}

    def calls(self):
        if not os.path.exists(self.log):
            return []
        with open(self.log) as f:
            return f.read().splitlines()

    def run_sh(self, out, **env):
        e = {**self.env, "TARGET": "kind", "CONTEXT": "kind-x", "DEADLINE": "9999999999", **env}
        return subprocess.run(["bash", os.path.join(HERE, "run.sh"), out], env=e, capture_output=True, text=True, timeout=60)

    def test_a_used_output_directory_is_refused_before_the_cluster(self):
        out = os.path.join(self.tmp, "out")
        os.makedirs(os.path.join(out, "saved"))
        open(os.path.join(out, "saved", "injected"), "w").close()
        r = self.run_sh(out)
        self.assertEqual(r.returncode, 2, r.stderr)
        self.assertIn("not empty", r.stderr)
        self.assertEqual(self.calls(), [], "the cluster was touched before the refusal")

    def test_a_short_paid_control_is_refused(self):
        r = self.run_sh(os.path.join(self.tmp, "fresh"), TARGET="eks", CONTEXT="c", CONFIRM_CONTEXT="c",
                        OPERATOR_IMAGE="x", CTRL_WINDOW="60")
        self.assertEqual(r.returncode, 2, r.stderr)
        self.assertIn("300", r.stderr)
        self.assertEqual(self.calls(), [])

    def counter(self, exec_out, rc=0):
        env = {**self.env, "FAKE_EXEC_OUT": exec_out, "FAKE_EXEC_RC": str(rc)}
        return subprocess.run(["bash", os.path.join(HERE, "engine-success.sh"), "c", "ns", "pod", "8000"],
                              env=env, capture_output=True, text=True, timeout=30)

    def test_the_counter_is_read_inside_the_engine(self):
        r = self.counter('vllm:request_success_total{finished_reason="stop"} 3.0\n'
                         'vllm:request_success_total{finished_reason="length"} 4.0\nother 9\n')
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "7"), r.stderr)
        self.assertTrue(all(" exec " in c for c in self.calls()), self.calls())

    def test_the_runner_reads_the_counter_through_the_reader(self):
        # The reader's tests say nothing if the runner goes back to the Pod proxy for the engine's port.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertIn('engine-success.sh" "$CONTEXT" "$NS" "$pod" "$PORT"', src)
        self.assertNotIn("$pod:$PORT/proxy", src)

    def test_node_identity_covers_the_study_nodes_only(self):
        # V5 compares these snapshots, so a CPU node joining the cluster must not appear in them.
        with open(os.path.join(HERE, "run.sh")) as f:
            line = next(x for x in f if x.startswith("node_uids()"))
        self.assertIn("node_selector", line)
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertIn('eks) echo "-l $GPU_LABEL=true"', src)

    def test_the_exporter_is_restored_from_what_was_saved(self):
        # The cleanup must not assume which exporter configuration the cluster ran before the study.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertNotIn("kubectl kustomize config/dcgm-exporter |", src)
        self.assertIn('k create -f "$SAVED/exporter-before.json"', src)

    def test_a_missing_counter_is_not_zero(self):
        for out, rc in (("other 9\n", 0), ("", 1)):
            r = self.counter(out, rc)
            self.assertEqual((r.returncode, r.stdout), (1, ""), (out, rc))


if __name__ == "__main__":
    unittest.main()
