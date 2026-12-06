"""Tests report.py, the contender metrics reported beside the verdict, on the scorer's own passing fixture.

    python3 hack/eks-serve/holdcap-study/test_report.py

Every expected value is worked out by hand from the fixture's construction, not read back from report.py.
"""

import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import report  # noqa: E402
import score  # noqa: E402
import test_score  # noqa: E402

# The fixture's contender: first token 2,000 ms after its scheduled instant, then 15 gaps of 30,000 us.
# Its end is 2,000 + 15 x 30 ms, plus the 15 truncated microseconds the registration adds back.
CONTENDER_LATENCY_MS = 2000 + 15 * 30 + 15 / 1000
CONTENDER_TTFT_MS = 2000.0


class ReportTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.r = test_score.Run(self.tmp)

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def cell(self, seed=851, arm="Off"):
        self.r.score()
        return score.Cell(self.r.run, seed, arm, self.r.traces)

    def test_contender_latency_and_ttft(self):
        m = report.contender_metrics(self.cell())
        self.assertEqual(m["n"], test_score.N_CONTENDER)
        self.assertEqual(m["completion"], 1.0)
        for q in ("p50", "p95", "p99", "max"):
            self.assertAlmostEqual(m["latency_" + q], CONTENDER_LATENCY_MS, places=6)
        self.assertAlmostEqual(m["ttft_p50"], CONTENDER_TTFT_MS, places=6)
        self.assertAlmostEqual(m["ttft_p95"], CONTENDER_TTFT_MS, places=6)

    def test_throughput_is_completions_over_the_replay(self):
        # The fixture's replay runs from its origin to the last return: 329 x 100 ms of offsets plus 5 s.
        span_s = ((test_score.N_PREMIUM + test_score.N_CONTENDER - 1) * 100) / 1000 + 5
        m = report.contender_metrics(self.cell())
        self.assertAlmostEqual(m["completed_per_min"], test_score.N_CONTENDER / span_s * 60, places=6)

    def test_errors_and_starvation_are_counted_by_kind(self):
        def bend(r):
            if r["tenant"] != score.CONTENDER:
                return
            if r["index"] == 10:
                r.update(httpStatus=0, errorKind="timeout")
            elif r["index"] == 21:
                r.update(httpStatus=429, admissionReason="serial_prefill_hold_timeout", outputTokens=0)
            elif r["index"] == 32:
                # Complete but later than 30 s, which the registration counts as not completed.
                r.update(contentGapsMicros=[2_100_000] * 15)
        self.r.edit_rows(852, "HoldCap", bend)
        m = report.contender_metrics(self.cell(852, "HoldCap"))
        self.assertEqual(m["errors"], {"timeout": 1, "http 429": 1})
        self.assertEqual(m["not_completed"], 3)
        self.assertEqual(m["hold_timeouts"], 1)
        self.assertAlmostEqual(m["completion"], (test_score.N_CONTENDER - 3) / test_score.N_CONTENDER)
        self.assertEqual(m["latency_max"], float("inf"))

    def test_engine_tokens_per_second_need_the_counter(self):
        # Absent from both reads, the figure is not reported rather than reported as zero.
        self.assertIsNone(report.contender_metrics(self.cell())["engine_tokens_per_s"])
        d = self.r.dir(851, "Off")
        for side, value in (("before", 100.0), ("after", 100.0 + 33_000)):
            with open(os.path.join(d, "metrics-engine-%s.prom" % side), "a") as f:
                f.write('vllm:generation_tokens_total{model_name="m"} %s\n' % value)
        span_s = ((test_score.N_PREMIUM + test_score.N_CONTENDER - 1) * 100) / 1000 + 5
        self.assertAlmostEqual(report.contender_metrics(self.cell())["engine_tokens_per_s"], 33_000 / span_s, places=6)

    def test_a_counter_that_fell_is_not_a_throughput(self):
        # A counter only falls when the engine restarted, so the cell's own count is unknown, not negative.
        d = self.r.dir(851, "Off")
        for side, value in (("before", 1000.0), ("after", 10.0)):
            with open(os.path.join(d, "metrics-engine-%s.prom" % side), "a") as f:
                f.write('vllm:generation_tokens_total{model_name="m"} %s\n' % value)
        self.assertIsNone(report.contender_metrics(self.cell())["engine_tokens_per_s"])

    def test_premium_p99_by_engine_count_takes_a_short_frame_count(self):
        # Five premium rows one content event short with the engine reporting all 64 tokens: the registered p99
        # counts them as failures, the engine-count figure as the successes they were.
        # The engine reports its count on every row, as the harness records it.
        def bend(r):
            if r["tenant"] == score.PREMIUM:
                r.update(engineOutputTokens=64)
                if r["index"] < 6:
                    r.update(outputTokens=63, contentGapsMicros=[30_000] * 62)
        self.r.edit_rows(853, "HoldCap", bend)
        cell = self.cell(853, "HoldCap")
        self.assertEqual(cell.premium_ttft_p99_ms(), float("inf"))
        self.assertAlmostEqual(report.premium_p99_engine_count_ms(cell), 40.0, places=6)

    def test_the_report_is_one_line_per_cell_and_ratios_per_block(self):
        out = report.render(self.r.run, self.r.traces)
        lines = [ln for ln in out.splitlines() if ln.startswith("| 85")]
        self.assertEqual(len(lines), 9, out)
        self.assertIn("HoldCap / Off", out)

    def test_an_unscorable_cell_is_named_not_reported(self):
        os.remove(os.path.join(self.r.dir(852, "Off"), "metrics-engine-after.prom"))
        out = report.render(self.r.run, self.r.traces)
        self.assertIn("852-Off unscorable", out)
        self.assertNotIn("| 852 | Off |", out)


if __name__ == "__main__":
    unittest.main()
