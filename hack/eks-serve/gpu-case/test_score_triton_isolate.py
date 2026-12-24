#!/usr/bin/env python3
"""Tests that score_triton_isolate.py refuses every way the two arms could differ by more than the serving path.

  python3 -m unittest hack/eks-serve/gpu-case/test_score_triton_isolate.py

Each test writes a complete made-up phase directory, breaks one thing, and checks the exit status and the line that
names it, so a gate that stops reading its input turns a test red instead of passing silently.
"""
import contextlib
import hashlib
import io
import itertools
import json
import os
import re
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score_triton_isolate as si  # noqa: E402

PIN = "nvcr.io/nvidia/tritonserver@sha256:" + "a" * 64
CONFIG = "Initializing a V1 LLM engine (v0.31.0+88641915.dev) with config: model='Qwen/Qwen2.5-3B-Instruct', seed=0"
ROUNDS, SWEEPS = 4, 1
# A distinct start time for every result written, as vllm bench serve stamps each run.
STAMP = itertools.count()


def resolved():
    """A resolved configuration holding every registered value and every setting both arms must share."""
    cfg = {"log_stats": True, "env": {"VLLM_VERSION": "0.31.0+88641915"}}
    for (section, key), v in si.REGISTERED.items():
        cfg.setdefault(section, {})[key] = v
    for section, key in si.SAME_SETTINGS:
        cfg.setdefault(section, {})[key] = 1
    return cfg


def write_resolved(d, r, t, cfg):
    with open(os.path.join(d, f"round{r}-{t}-resolved-config.txt"), "w") as f:
        f.write(f"(EngineCore pid=7) {si.HOOK_MARK}{json.dumps(cfg)}\n")


def write_phase(d, gap_pct=-1.0, e2e_gap=lambda out: 3.0 + 0.3 * out, rounds=ROUNDS, sweeps=SWEEPS):
    """A complete phase in which Triton's output throughput is gap_pct below vLLM's in every cell, with a little noise.

    e2e_gap(output tokens) is Triton's extra mean E2E latency, in ms, in the output-length series.
    """
    with open(os.path.join(d, "pinned-image.txt"), "w") as f:
        f.write(PIN + "\n")
    for r in range(1, rounds + 1):
        with open(os.path.join(d, f"round{r}-image-ids.txt"), "w") as f:
            f.write(f"vllm {PIN}\ntriton {PIN}\n")
        for t in si.TARGETS:
            with open(os.path.join(d, f"round{r}-{t}-engine-config.txt"), "w") as f:
                f.write(f"(EngineCore pid={100 + r}) INFO 12-13 04:00:0{r} [core.py:133] {CONFIG}\n")
            write_resolved(d, r, t, resolved())
    for i, (label, prefix, _) in enumerate(si.sweeps_of(rounds, sweeps)):
        noise = 0.02 if i % 2 else -0.02
        for shape, (inp, outp, prompts) in si.SHAPES.items():
            for c, n in prompts.items():
                for t in si.TARGETS:
                    tput = 500.0 * (1.0 + (gap_pct + noise) / 100.0 if t == "triton" else 1.0)
                    extra = e2e_gap(outp) + noise if t == "triton" and shape in si.SERIES else 0.0
                    j = {"completed": n, "failed": 0, "num_prompts": n, "max_concurrency": c, "output_throughput": tput,
                         "total_output_tokens": n * outp, "duration": n * outp / tput, "errors": [""] * n,
                         "mean_ttft_ms": 100.0 + (3.0 if t == "triton" else 0.0) + noise,
                         "mean_tpot_ms": 16.0 + (0.3 + noise / 10 if t == "triton" else 0.0),
                         "p99_ttft_ms": 150.0, "mean_e2el_ms": 2100.0 + extra,
                         "input_lens": [inp] * n, "output_lens": [outp] * n,
                         "latencies": [(2100.0 + extra) / 1000.0] * n,
                         "model_id": si.MODEL_IDS[t], "date": f"cell-{next(STAMP)}",
                         "itls": [[0.016] * (outp - 1)] * n,
                         "generated_texts": [f"text {k}" for k in range(n)]}
                    base = os.path.join(d, f"{prefix}-{t}-{shape}-c{c}")
                    with open(base + ".json", "w") as f:
                        json.dump(j, f)
                    with open(base + ".prompts", "w") as f:
                        for k in range(n):
                            # The series sends the same prompts at its three output lengths.
                            key = "series" if shape in si.SERIES else shape
                            f.write(hashlib.sha256(f"{key} {k}".encode()).hexdigest() + f" {inp}\n")


def edit(d, name, **changes):
    p = os.path.join(d, name)
    with open(p) as f:
        j = json.load(f)
    j.update(changes)
    with open(p, "w") as f:
        json.dump(j, f)


def score(d, rounds=ROUNDS, sweeps=SWEEPS):
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = si.main(d, rounds, sweeps)
    return code, out.getvalue(), err.getvalue()


def line_of(out, prefix):
    return [x for x in out.splitlines() if x.startswith(prefix)][0]


class ScoreTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        write_phase(self.d)

    def tearDown(self):
        shutil.rmtree(self.d)

    def test_complete_phase_passes_and_reads_a_difference(self):
        code, out, err = score(self.d)
        self.assertEqual(code, 0, out + err)
        line = line_of(out, "i1024o128 | 16 (primary) |")
        self.assertIn("-1.000%", line)
        self.assertIn("Triton's serving path changes output throughput by -1.00%", line)
        self.assertNotIn("less than", line)
        self.assertIn("384 of 384", line_of(out, "i1024o128 | 1 |"))

    def test_no_difference_inside_the_margin(self):
        write_phase(self.d, gap_pct=0.0)
        code, out, _ = score(self.d)
        self.assertEqual(code, 0)
        self.assertIn("no difference of 0.5 pp or more", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_small_difference_is_named_and_bounded(self):
        write_phase(self.d, gap_pct=-0.2)
        _, out, _ = score(self.d)
        self.assertIn("by -0.20%, less than 0.5 pp", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_wide_spread_is_inconclusive_and_the_margin_does_not_widen(self):
        # One sweep 2 pp away from the others: the interval crosses zero and the fixed 0.5 pp margin.
        tput = 500.0 * (1.0 + 1.0 / 100.0)
        edit(self.d, "round2-s1-triton-i1024o128-c16.json", output_throughput=tput, duration=600 * 128 / tput)
        code, out, _ = score(self.d)
        self.assertEqual(code, 0)
        self.assertRegex(line_of(out, "i1024o128 | 16 (primary) |"), r"\| inconclusive \|")

    def test_order_balances_node_assignment_and_first_engine(self):
        firsts = [f for _, _, f in si.sweeps_of(4, 1)]
        self.assertEqual(firsts, ["vllm", "vllm", "triton", "triton"])
        # Odd rounds put vLLM on the first node, so each assignment runs once with each engine first.
        self.assertEqual({(r % 2, f) for r, f in zip((1, 2, 3, 4), firsts)},
                         {(1, "vllm"), (0, "vllm"), (1, "triton"), (0, "triton")})

    def test_series_reads_a_per_token_and_a_per_request_part(self):
        _, out, _ = score(self.d)
        line = line_of(out, "output-length series")
        self.assertRegex(line, r"b = \+0\.300 ms/token")
        self.assertRegex(line, r"a = \+3\.000 ms")
        self.assertIn("fitted per-output-token component: present", out)
        self.assertIn("fitted per-request component: present", out)

    def test_series_without_a_per_token_part(self):
        write_phase(self.d, e2e_gap=lambda out: 5.0)
        _, out, _ = score(self.d)
        self.assertIn("fitted per-output-token component: not shown", out)
        self.assertIn("fitted per-request component: present", out)

    def test_series_sweep_with_other_prompts_is_left_out(self):
        for t in si.TARGETS:
            p = os.path.join(self.d, f"round2-s1-{t}-len512-c1.prompts")
            with open(p, "w") as f:
                for k in range(32):
                    f.write(hashlib.sha256(f"other {k}".encode()).hexdigest() + " 1024\n")
        _, out, _ = score(self.d)
        self.assertIn("output-length series: left out 2.s1, whose prompts were not the same at the three lengths", out)
        self.assertRegex(line_of(out, "output-length series, concurrency 1"), r"b = \+0\.300 ms/token")

    def test_sweeps_are_averaged_within_their_round(self):
        # Two rounds of two sweeps: the interval has one degree of freedom, as two deployments give, not three.
        shutil.rmtree(self.d)
        self.d = tempfile.mkdtemp()
        write_phase(self.d, rounds=2, sweeps=2)
        # Sweep 1 of round 1 and sweep 2 of round 2 are 1 pp further down, so the round means are -1.49 and -1.51.
        # Over rounds, t at 1 degree of freedom gives +-0.127; over the four sweeps it would be about +-0.92.
        for name in ("round1-s1", "round2-s2"):
            tput = 500.0 * (1.0 - 2.0 / 100.0)
            edit(self.d, f"{name}-triton-i1024o128-c16.json", output_throughput=tput, duration=600 * 128 / tput)
        code, out, _ = score(self.d, 2, 2)
        self.assertEqual(code, 0, out)
        self.assertIn("| -1.500% (-1.627 to -1.373) |", line_of(out, "i1024o128 | 16 (primary) |"))
        self.assertEqual(si.round_means([("1.s1", 1.0), ("1.s2", 3.0), ("2.s1", 5.0)]), [2.0, 5.0])

    def test_more_sweeps_than_the_t_table_reaches(self):
        # Four rounds of four sweeps is sixteen sweeps but four replicates, so the interval needs t at 3 degrees.
        shutil.rmtree(self.d)
        self.d = tempfile.mkdtemp()
        write_phase(self.d, rounds=4, sweeps=4)
        code, out, _ = score(self.d, 4, 4)
        self.assertEqual(code, 0)
        self.assertIn("-1.000%", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_cell_with_every_request_failed_is_refused_not_divided(self):
        edit(self.d, "round2-s1-vllm-i1024o128-c4.json", completed=0, failed=200, output_throughput=0.0,
             total_output_tokens=0, duration=1.0)
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("INCOMPLETE: 0 of 200 completed", out)

    def test_an_absent_figure_is_refused_and_printed_as_absent_not_nan(self):
        # The row already carries the refusal, and a nan beside it would still read as a measured figure.
        # Mutation that turns this red: format an absent figure from a NaN default again.
        with open(os.path.join(self.d, "round2-s1-vllm-i1024o128-c4.json")) as f:
            j = json.load(f)
        j.pop("mean_tpot_ms")
        with open(os.path.join(self.d, "round2-s1-vllm-i1024o128-c4.json"), "w") as f:
            json.dump(j, f)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("NOT A FINITE POSITIVE NUMBER: mean_tpot_ms", out)
        self.assertIsNone(re.search(r"\bnan\b", out), out)

    def test_idle_engine_cpu_is_summarised(self):
        with open(os.path.join(self.d, "round1-s1-triton-i1024o128-c4.idle-cpu.txt"), "w") as f:
            f.write("vllm 1000000 3500000\n")
        _, out, _ = score(self.d)
        self.assertIn("idle vllm engine while triton was measured: 2.50 CPU s per cell (max 2.50, 1 cells)", out)
        self.assertIn("idle triton engine while vllm was measured: not recorded", out)

    def test_missing_cell(self):
        os.remove(os.path.join(self.d, "round2-s1-triton-i256o512-c4.json"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("2.s1 | triton | i256o512 | 4 | MISSING", out)

    def test_a_missing_primary_round_gives_no_reading(self):
        os.remove(os.path.join(self.d, "round3-s1-triton-i1024o128-c16.json"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("| not read, a gate failed |", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_result_filed_under_the_other_arm(self):
        shutil.copy(os.path.join(self.d, "round1-s1-vllm-i1024o128-c4.json"),
                    os.path.join(self.d, "round1-s1-triton-i1024o128-c4.json"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("MODEL 'Qwen/Qwen2.5-3B-Instruct' IS NOT THE triton ARM'S 'qwen'", out)
        self.assertIn("SAME RESULT DATE", out)

    def test_one_result_copied_to_another_round(self):
        shutil.copy(os.path.join(self.d, "round1-s1-vllm-i1024o128-c4.json"),
                    os.path.join(self.d, "round3-s1-vllm-i1024o128-c4.json"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("3.s1 | vllm | i1024o128 | 4 |", out)
        self.assertRegex(out, r"SAME RESULT DATE cell-\d+ AS 1\.s1 vllm i1024o128 c4")

    def test_a_duration_that_is_not_a_number(self):
        edit(self.d, "round2-s1-vllm-i256o512-c16.json", duration=float("nan"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("NOT A FINITE POSITIVE NUMBER: duration", out)

    def test_a_zero_tpot_from_one_chunk_is_not_refused(self):
        # A response streamed in one chunk leaves the pinned client a TPOT of zero, which is a delivery, not a fault.
        edit(self.d, "round2-s1-triton-len256-c1.json", mean_tpot_ms=0.0)
        _, out, _ = score(self.d)
        self.assertNotIn("NOT A FINITE POSITIVE NUMBER", out)

    def test_a_negative_tpot_is_refused(self):
        edit(self.d, "round2-s1-triton-len256-c1.json", mean_tpot_ms=-1.0)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("NOT A FINITE POSITIVE NUMBER: mean_tpot_ms", out)

    def test_a_zero_ttft_is_still_refused(self):
        edit(self.d, "round2-s1-triton-len256-c1.json", mean_ttft_ms=0.0)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("NOT A FINITE POSITIVE NUMBER: mean_ttft_ms", out)

    def test_a_mean_e2e_that_is_not_its_latencies(self):
        edit(self.d, "round2-s1-triton-len256-c1.json", mean_e2el_ms=1e9)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("MEAN E2E 1000000000.0 MS IS NOT THE MEAN OF ITS 32 LATENCIES", out)

    def test_a_nan_p99_ttft_is_refused(self):
        edit(self.d, "round1-s1-triton-i1024o128-c16.json", p99_ttft_ms=float("nan"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("NOT A FINITE POSITIVE NUMBER: p99_ttft_ms", out)
        self.assertIn("not read, a gate failed", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_nan_latency_is_refused(self):
        with open(os.path.join(self.d, "round1-s1-triton-i1024o128-c16.json")) as f:
            lat = json.load(f)["latencies"]
        edit(self.d, "round1-s1-triton-i1024o128-c16.json", latencies=[float("nan")] + lat[1:])
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("A PER-REQUEST LATENCY IS NOT A FINITE POSITIVE NUMBER", out)
        self.assertIn("not read, a gate failed", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_result_without_a_start_time_is_refused(self):
        p = os.path.join(self.d, "round1-s1-triton-i1024o128-c16.json")
        with open(p) as f:
            j = json.load(f)
        del j["date"]
        with open(p, "w") as f:
            json.dump(j, f)
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("NO RESULT DATE", out)
        self.assertIn("not read, a gate failed", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_blank_or_non_string_start_time_is_refused(self):
        for bad in ("   ", [], 20261213):
            with self.subTest(date=bad):
                edit(self.d, "round1-s1-triton-i1024o128-c16.json", date=bad)
                code, out, _ = score(self.d)
                self.assertEqual(code, 2)
                self.assertIn("NO RESULT DATE", out)
                self.assertIn("not read, a gate failed", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_timing_records_missing_for_some_requests(self):
        edit(self.d, "round1-s1-vllm-i1024o128-c16.json", itls=[[0.016] * 127])
        _, out, _ = score(self.d)
        self.assertIn("| withheld, G6 | withheld, G6 |", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_a_gated_setting_neither_arm_recorded(self):
        cfg = resolved()
        del cfg["cache_config"]["block_size"]
        for t in si.TARGETS:
            write_resolved(self.d, 2, t, cfg)
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("G2: round 2: cache_config.block_size is not recorded", out)

    def test_missing_series_cell(self):
        os.remove(os.path.join(self.d, "round3-s1-vllm-len256-c1.json"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("3.s1 | vllm | len256 | 1 | MISSING", out)

    def test_short_cell(self):
        edit(self.d, "round1-s1-vllm-i256o512-c1.json", completed=23, failed=1)
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("INCOMPLETE: 23 of 24 completed", out)

    def test_a_cell_copied_under_another_name(self):
        shutil.copy(os.path.join(self.d, "round1-s1-vllm-i1024o128-c1.json"),
                    os.path.join(self.d, "round1-s1-vllm-i1024o128-c16.json"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("CELL IS num_prompts 96, max_concurrency 1", out)

    def test_throughput_that_is_not_tokens_over_duration(self):
        p = os.path.join(self.d, "round2-s1-triton-i256o512-c4.json")
        with open(p) as f:
            tput = json.load(f)["output_throughput"]
        edit(self.d, "round2-s1-triton-i256o512-c4.json", output_throughput=tput * 1.02)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("IS NOT 49152 TOKENS OVER", out)

    def test_a_failed_request_shows_the_patched_clients_reason(self):
        errors = [""] * 96
        errors[9] = "prompt_tokens 1025 from the server, 1024 counted by the client"
        edit(self.d, "round1-s1-triton-i1024o128-c1.json", completed=95, failed=1, errors=errors)
        code, out, _ = score(self.d)
        self.assertEqual(code, 2)
        self.assertIn("first error: prompt_tokens 1025 from the server", out)

    def test_output_count_off_by_one_request(self):
        outs = [128] * 200
        outs[17] = 127
        edit(self.d, "round1-s1-triton-i1024o128-c4.json", output_lens=outs)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("TOKENS: 0 inputs not 1024, 1 outputs not 128", out)

    def test_input_lists_that_differ_between_the_arms(self):
        ins = [1024] * 600
        ins[3] = 1023
        edit(self.d, "round2-s1-triton-i1024o128-c16.json", input_lens=ins)
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("INPUT TOKENS DIFFER BETWEEN THE ARMS", out)

    def test_prompts_of_the_same_length_but_different_text(self):
        p = os.path.join(self.d, "round4-s1-triton-i1024o128-c4.prompts")
        lines = open(p).read().splitlines()
        lines[0] = hashlib.sha256(b"rewritten").hexdigest() + " 1024"
        open(p, "w").write("\n".join(lines) + "\n")
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("4.s1 | both | i1024o128 | 4 | THE ARMS WERE SENT DIFFERENT PROMPTS", out)

    def test_missing_prompt_log(self):
        os.remove(os.path.join(self.d, "round1-s1-vllm-len512-c1.prompts"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("PROMPT LOG HOLDS None of 32 prompts", out)

    def test_cell_mode_as_triton_sh_runs_it(self):
        p = os.path.join(self.d, "round1-s1-triton-i256o512-c16.json")
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(si.check_cell(p, 192, 256, 512, 16), 0)
            self.assertEqual(si.check_cell(p, 192, 256, 512, 4), 2)
            self.assertEqual(si.check_cell(p, 192, 256, 128, 16), 3)
            edit(self.d, "round1-s1-triton-i256o512-c16.json", completed=191, failed=1)
            self.assertEqual(si.check_cell(p, 192, 256, 512, 16), 2)

    def test_cell_mode_refuses_a_result_without_a_start_time(self):
        p = os.path.join(self.d, "round1-s1-triton-i256o512-c16.json")
        edit(self.d, "round1-s1-triton-i256o512-c16.json", date="")
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(si.check_cell(p, 192, 256, 512, 16), 2)
        self.assertIn("NO RESULT DATE", out.getvalue())

    def test_a_nan_throughput_in_one_round_is_refused_without_reading(self):
        edit(self.d, "round2-s1-triton-i1024o128-c16.json", output_throughput=float("nan"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 3)
        self.assertIn("not read, a gate failed", line_of(out, "i1024o128 | 16 (primary) |"))

    def test_cell_mode_counts_the_prompt_log_and_the_arm(self):
        p = os.path.join(self.d, "round1-s1-triton-i256o512-c16.json")
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            os.remove(p[: -len(".json")] + ".prompts")
            self.assertEqual(si.check_cell(p, 192, 256, 512, 16), 3)
            shutil.copy(os.path.join(self.d, "round1-s1-vllm-i256o512-c16.json"), p)
            self.assertEqual(si.check_cell(p, 192, 256, 512, 16), 2)
        self.assertIn("PROMPT LOG HOLDS None of 192 prompts", out.getvalue())
        self.assertIn("IS NOT THE triton ARM'S 'qwen'", out.getvalue())

    def test_pair_mode_as_triton_sh_runs_it(self):
        v = os.path.join(self.d, "round2-s1-vllm-len128-c1.json")
        t = os.path.join(self.d, "round2-s1-triton-len128-c1.json")
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(si.check_pair(v, t, 1), 0)
            texts = ["other"] + [f"text {k}" for k in range(1, 32)]
            edit(self.d, "round2-s1-triton-len128-c1.json", generated_texts=texts)
            self.assertEqual(si.check_pair(v, t, 1), 5)
            with open(t[: -len(".json")] + ".prompts", "w") as f:
                f.write("0" * 64 + " 1024\n")
            self.assertEqual(si.check_pair(v, t, 1), 3)
        self.assertIn("G5: 31 of 32 texts identical", out.getvalue())
        self.assertIn("THE ARMS WERE SENT DIFFERENT PROMPTS", out.getvalue())

    def test_identity_mode_reads_one_round(self):
        cfg = resolved()
        cfg["scheduler_config"]["async_scheduling"] = True
        write_resolved(self.d, 2, "triton", cfg)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(si.check_round(self.d, 1), 0)
            self.assertEqual(si.check_round(self.d, 2), 4)
        self.assertIn("triton resolved scheduler_config.async_scheduling = True, registered False", out.getvalue())

    def test_both_arms_identically_wrong(self):
        # Equal is not enough: both arms resolving max_num_seqs 256 would pass a comparison of one with the other.
        cfg = resolved()
        cfg["scheduler_config"]["max_num_seqs"] = 256
        for t in si.TARGETS:
            write_resolved(self.d, 3, t, cfg)
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("G2: round 3: vllm resolved scheduler_config.max_num_seqs = 256, registered 64", out)

    def test_unregistered_setting_that_differs(self):
        cfg = resolved()
        cfg["cache_config"]["block_size"] = 32
        write_resolved(self.d, 1, "vllm", cfg)
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("G2: round 1: cache_config.block_size is 32 for vllm and 1 for triton", out)

    def test_a_setting_outside_the_gate_is_reported_not_gated(self):
        cfg = resolved()
        cfg["model_config"]["served_model_name"] = "qwen"
        write_resolved(self.d, 1, "triton", cfg)
        code, out, _ = score(self.d)
        self.assertEqual(code, 0)
        self.assertIn("not gated, differs: round 1: model_config.served_model_name: vllm None, triton 'qwen'", out)

    def test_hook_line_missing(self):
        os.remove(os.path.join(self.d, "round4-triton-resolved-config.txt"))
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("G2: round 4: no resolved configuration recorded for triton", out)

    def test_different_image_in_one_round(self):
        with open(os.path.join(self.d, "round2-image-ids.txt"), "w") as f:
            f.write(f"vllm docker.io/vllm/vllm-openai@sha256:{'c' * 64}\ntriton {PIN}\n")
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("G1: round 2: vllm ran", out)
        self.assertIn("G1: round 2: the two arms ran different images", out)

    def test_unpinned_image_on_both_arms(self):
        other = "nvcr.io/nvidia/tritonserver@sha256:" + "b" * 64
        with open(os.path.join(self.d, "round1-image-ids.txt"), "w") as f:
            f.write(f"vllm {other}\ntriton {other}\n")
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("not the pinned", out)

    def test_engine_line_differs(self):
        with open(os.path.join(self.d, "round2-triton-engine-config.txt"), "w") as f:
            f.write(CONFIG.replace("seed=0", "seed=1") + "\n")
        code, out, _ = score(self.d)
        self.assertEqual(code, 4)
        self.assertIn("G2: round 2: the engines logged different configuration lines", out)

    def test_different_text_at_concurrency_one(self):
        p = os.path.join(self.d, "round1-s1-triton-i256o512-c1.json")
        with open(p) as f:
            texts = json.load(f)["generated_texts"]
        texts[5] = "other"
        edit(self.d, "round1-s1-triton-i256o512-c1.json", generated_texts=texts)
        code, out, err = score(self.d)
        self.assertEqual(code, 5)
        self.assertIn("G5: 1.s1 i256o512: 23 of 24 texts identical", out)
        self.assertIn("no difference is attributed to the serving path", err)
        # The figures stay, but no reading is printed beside a failed gate.
        self.assertIn("| not read, a gate failed |", line_of(out, "i1024o128 | 16 (primary) |"))
        self.assertNotIn("Triton's serving path changes", out)
        self.assertIn("components not read, a gate failed", out)

    def test_chunked_stream_withholds_token_timing(self):
        edit(self.d, "round3-s1-triton-i1024o128-c4.json", itls=[[0.016] * 63] * 200)
        code, out, _ = score(self.d)
        self.assertEqual(code, 0)
        self.assertIn("G6: chunk count is not the token count", out)
        self.assertIn("| withheld, G6 | withheld, G6 |", line_of(out, "i1024o128 | 4 |"))

    def test_shapes_mirror_the_runner(self):
        src = open(os.path.join(HERE, "triton.sh")).read()
        m = re.search(r'^SHAPES="([^"]+)"$', src, re.M)
        self.assertIsNotNone(m, "triton.sh has no SHAPES line")
        got = {}
        for spec in m.group(1).split():
            name, inp, outp, counts = spec.split(":")
            got[name] = (int(inp), int(outp), {int(c): int(n) for c, n in (x.split("=") for x in counts.split(","))})
        self.assertEqual(got, si.SHAPES)


if __name__ == "__main__":
    unittest.main()
