"""Keeps the shell follower and scorer on the same collector-log line rule."""

import ast
import os
import re
import subprocess
import unittest


HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
SHELL_PATH = os.path.join(ROOT, "hack", "otel-load-kind.sh")
SCORE_PATH = os.path.join(HERE, "score.py")


def shell_pattern():
    with open(SHELL_PATH) as f:
        source = f.read()
    raw = re.search(r"^COLLECTOR_LOG_ERE=\$'([^']+)'$", source, re.MULTILINE).group(1)
    return bytes(raw, "utf-8").decode("unicode_escape")


def python_pattern():
    with open(SCORE_PATH) as f:
        tree = ast.parse(f.read())
    for node in tree.body:
        if isinstance(node, ast.Assign) and any(isinstance(t, ast.Name) and t.id == "COLLECTOR_LOG_PATTERN"
                                                 for t in node.targets):
            return ast.literal_eval(node.value)
    raise AssertionError("COLLECTOR_LOG_PATTERN is not declared")


class CollectorLogPatternTest(unittest.TestCase):
    def test_shell_and_scorer_classify_the_same_lines(self):
        lines = [
            "2026-12-12T14:30:32.203Z\tinfo\totelcol@v0.140.0/collector.go:363\tStarted",
            "2026-12-12T14:30:32.203Z info otelcol@v0.140.0/collector.go:363 Started",
            "Timestamp: 2026-12-12 14:30:29.459836775 +0000 UTC",
            'Error from server (NotFound): pods "x" not found',
            "",
            'Body: Str("debug exporter payload")',
        ]
        expected = [True, False, True, False, False, False]
        shell_rule = shell_pattern()
        scorer_rule = python_pattern()
        shell = [subprocess.run(["grep", "-Eq", shell_rule], input=line + "\n", text=True).returncode == 0
                 for line in lines]
        scorer = [bool(re.search(scorer_rule, line, re.MULTILINE)) for line in lines]
        self.assertEqual(shell, expected)
        self.assertEqual(scorer, expected)
        self.assertEqual(shell, scorer)


if __name__ == "__main__":
    unittest.main()
