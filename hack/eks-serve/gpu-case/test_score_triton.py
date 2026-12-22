#!/usr/bin/env python3
"""Tests that score_triton.py refuses malformed parity evidence instead of reporting a comparison over less of it.

  python3 -I -m unittest discover -s hack/eks-serve/gpu-case -t hack/eks-serve/gpu-case -p 'test_score_triton.py'

hack/test/check-triton-score.sh covers the missing, incomplete and token-total cases from the shell.
These cases are the two that used to pass: absent input totals, which compared equal to each other, and generated-text
arrays that were equally short on both arms, which shrank the identical-text denominator without a word.
"""
import contextlib
import io
import json
import os
import re
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score_triton as st  # noqa: E402


def write_phase(d, sweeps=1, texts=True):
    """Writes every cell of a complete phase, as the real client writes them, and returns the file paths by cell."""
    paths = {}
    for r in st.ROUNDS:
        for label, prefix, _ in st.cells(r, sweeps):
            for t in st.TARGETS:
                for c in st.CONCURRENCY:
                    j = {"completed": st.PROMPTS, "failed": 0, "num_prompts": st.PROMPTS,
                         "total_input_tokens": 204800, "total_output_tokens": st.PROMPTS * st.OUTPUT_LEN,
                         "p50_ttft_ms": 30.0, "p99_ttft_ms": 60.0, "output_throughput": 900.0,
                         "mean_ttft_ms": 130.0 + (2.0 if t == "triton" else 0.0)}
                    if texts:
                        j["generated_texts"] = [f"text {i}" for i in range(st.PROMPTS)]
                    p = os.path.join(d, f"{prefix}-{t}-c{c}.json")
                    with open(p, "w") as f:
                        json.dump(j, f)
                    paths[(label, t, c)] = p
    return paths


def edit(path, **changes):
    """Sets keys of one result file; a value of None removes the key, as a client that never wrote it would."""
    with open(path) as f:
        j = json.load(f)
    for k, v in changes.items():
        if v is None:
            j.pop(k, None)
        else:
            j[k] = v
    with open(path, "w") as f:
        json.dump(j, f)


def score(d, sweeps=1):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = st.main(d, sweeps)
    return code, out.getvalue(), err.getvalue()


class Control(unittest.TestCase):
    """A well-formed phase must still score, or every refusal below could be a scorer that refuses everything."""

    def test_a_complete_single_sweep_phase_scores(self):
        with tempfile.TemporaryDirectory() as d:
            write_phase(d, texts=False)
            code, out, err = score(d)
        self.assertEqual(code, 0, out + err)

    def test_a_complete_sweep_phase_counts_every_text(self):
        with tempfile.TemporaryDirectory() as d:
            write_phase(d, sweeps=2)
            code, out, err = score(d, 2)
        self.assertEqual(code, 0, out + err)
        # Two rounds of two sweeps at concurrency 1 hold four pairs of 200 texts.
        self.assertRegex(out, r"(?m)^1 \| .* \| 800 of 800$")


class AbsentFigures(unittest.TestCase):
    def test_an_absent_quantile_prints_as_absent_not_nan(self):
        # The table judges nothing, but a printed nan reads as a measured figure.
        # Mutation that turns this red: format an absent figure from a NaN default again.
        with tempfile.TemporaryDirectory() as d:
            p = write_phase(d, texts=False)
            edit(p[("1", "vllm", 4)], p50_ttft_ms=None)
            _, out, err = score(d)
        row = next(x for x in out.splitlines() if x.startswith("1 | vllm | 4 |"))
        self.assertIsNone(re.search(r"\bnan\b", out), out + err)
        self.assertEqual(row.split(" | ")[7], "-", row)


class AbsentInputTotals(unittest.TestCase):
    def test_both_arms_without_an_input_total_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = write_phase(d, texts=False)
            edit(p[("1", "vllm", 4)], total_input_tokens=None)
            edit(p[("1", "triton", 4)], total_input_tokens=None)
            code, out, err = score(d)
        self.assertEqual(code, 2, out + err)
        self.assertRegex(out, r"(?m)^1 \| vllm \| 4 \| .*INPUT TOKENS NOT RECORDED")
        self.assertRegex(out, r"(?m)^1 \| triton \| 4 \| .*INPUT TOKENS NOT RECORDED")
        self.assertIn("missing or incomplete", err)

    def test_one_arm_without_an_input_total_is_refused_as_incomplete(self):
        with tempfile.TemporaryDirectory() as d:
            p = write_phase(d, texts=False)
            edit(p[("2", "triton", 16)], total_input_tokens=None)
            code, out, err = score(d)
        self.assertEqual(code, 2, out + err)
        self.assertRegex(out, r"(?m)^2 \| triton \| 16 \| .*INPUT TOKENS NOT RECORDED")
        # An absent total is not a value, so it is not reported as one that differs.
        self.assertNotIn("INPUT TOKENS DIFFER", out)


class GeneratedTextCounts(unittest.TestCase):
    def test_equally_short_arrays_on_both_arms_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = write_phase(d, sweeps=2)
            short = [f"text {i}" for i in range(150)]
            edit(p[("1.s1", "vllm", 1)], generated_texts=short)
            edit(p[("1.s1", "triton", 1)], generated_texts=short)
            code, out, err = score(d, 2)
        self.assertEqual(code, 2, out + err)
        self.assertRegex(out, r"(?m)^1\.s1 \| vllm \| 1 \| .*GENERATED TEXTS 150, completed 200")
        self.assertRegex(out, r"(?m)^1\.s1 \| triton \| 1 \| .*GENERATED TEXTS 150, completed 200")
        # The identical-text count must not be printed over 750 requests as if it were the phase's.
        self.assertNotRegex(out, r"\d+ of 750")
        self.assertRegex(out, r"(?m)^1 \| .* \| refused: a text array is not one per completed request$")

    def test_a_short_array_on_one_arm_at_higher_concurrency_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = write_phase(d, sweeps=2)
            edit(p[("2.s2", "triton", 16)], generated_texts=["x"] * 199)
            code, out, err = score(d, 2)
        self.assertEqual(code, 2, out + err)
        self.assertRegex(out, r"(?m)^2\.s2 \| triton \| 16 \| .*GENERATED TEXTS 199, completed 200")

    def test_a_long_array_is_refused_too(self):
        with tempfile.TemporaryDirectory() as d:
            p = write_phase(d)
            edit(p[("1", "vllm", 1)], generated_texts=["x"] * 201)
            code, out, err = score(d)
        self.assertEqual(code, 2, out + err)
        self.assertIn("GENERATED TEXTS 201, completed 200", out)


if __name__ == "__main__":
    unittest.main()
