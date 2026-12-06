"""Runs test_harness.sh, so the shell checks run with the Python suite in hack/python-ci.sh."""

import os
import subprocess
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))


class HarnessShellTest(unittest.TestCase):
    def test_harness_shell_checks_pass(self):
        r = subprocess.run(["bash", os.path.join(HERE, "test_harness.sh")], capture_output=True, text=True, check=False)
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertIn("all passed", r.stdout)
        self.assertNotIn("FAIL", r.stdout)


if __name__ == "__main__":
    unittest.main()
