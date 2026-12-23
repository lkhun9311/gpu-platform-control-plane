"""Tests of cost/cost_per_token.py: each computation on rows built here, and the committed report against the evidence archives.

    python3 -m unittest -q test_cost
"""

import importlib.util
import json
import os
import shutil
import sys
import tarfile
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.join(HERE, "..")
sys.path.insert(0, HERE)
import fixtures  # noqa: E402

spec = importlib.util.spec_from_file_location("cost_per_token", os.path.join(ROOT, "cost", "cost_per_token.py"))
K = importlib.util.module_from_spec(spec)
spec.loader.exec_module(K)
A = K.A
CONTRACT = os.path.join(ROOT, "kit", "contract.json")
C = A.load_contract(CONTRACT)
RUNS = [os.path.join(ROOT, "runs", s) for s in ("s2", "s3")]

# One dollar an hour makes the expected cost of a window its length in hours.
PRICE = {"spot_usd_per_h": 1.0, "all_in_cap_usd_per_h": 2.0}


def write(path, text):
    with open(path, "w") as f:
        f.write(text)


class StepCost(unittest.TestCase):
    """The tokens, the TTFT filter, the window and the price arithmetic, on rows whose answer is known."""

    def rows(self):
        return [
            fixtures.row(0, "rung", 9_999, ttft_ms=10.0),  # before the window
            fixtures.row(1, "rung", 10_000, ttft_ms=1999.0),  # first instant of the window
            fixtures.row(2, "rung", 20_000, ttft_ms=2000.0),  # exactly the target
            fixtures.row(3, "rung", 30_000, ttft_ms=2001.0),  # just over the target
            fixtures.row(4, "rung", 40_000, outcome="transport"),  # failed: no tokens
            fixtures.row(5, "rung", 45_000, completion=127),  # breaks the token contract: not completed
            fixtures.row(6, "rung", 46_000, ttft_ms=50.0),
            fixtures.row(7, "rung", 46_000 + 4_000, ttft_ms=10.0),  # the window's end is excluded
        ]

    def test_counts(self):
        s = K.step_cost(self.rows(), 10_000, 50_000, C, PRICE)
        self.assertEqual(s["window_s"], 40.0)
        self.assertEqual(s["arrivals"], 6)
        self.assertEqual(s["completed"], 4)
        self.assertEqual(s["output_tokens"], 4 * 128)
        self.assertEqual(s["met_ttft"], 3)
        self.assertEqual(s["met_ttft_output_tokens"], 3 * 128)

    def test_ttft_target_is_inclusive_and_from_the_contract(self):
        s = K.step_cost(self.rows()[2:4], 0, 60_000, C, PRICE)
        self.assertEqual((s["completed"], s["met_ttft"]), (2, 1))
        lower = json.loads(json.dumps(C))
        lower["stability"]["max_p99_ttft_ms"] = 1000
        self.assertEqual(K.step_cost(self.rows()[2:4], 0, 60_000, lower, PRICE)["met_ttft"], 0)

    def test_tokens_are_the_engine_count(self):
        r = fixtures.row(0, "rung", 0)
        r["engineOutputTokens"] = 128
        self.assertEqual(K.step_cost([r], 0, 1_000, C, PRICE)["output_tokens"], 128)
        r["engineOutputTokens"] = 129
        self.assertEqual(K.step_cost([r], 0, 1_000, C, PRICE)["output_tokens"], 0)

    def test_price_over_the_window(self):
        s = K.step_cost(self.rows(), 10_000, 50_000, C, PRICE)
        self.assertAlmostEqual(s["spot_window_usd"], 40 / 3600)
        self.assertAlmostEqual(s["spot_usd_per_1m"], 40 / 3600 / 512 * 1e6)
        self.assertAlmostEqual(s["spot_usd_per_1m_met_ttft"], 40 / 3600 / 384 * 1e6)
        self.assertAlmostEqual(s["all_in_cap_usd_per_1m"], 2 * 40 / 3600 / 512 * 1e6)
        self.assertAlmostEqual(s["all_in_cap_usd_per_1m_met_ttft"], 2 * 40 / 3600 / 384 * 1e6)

    def test_no_token_gives_no_price(self):
        s = K.step_cost([fixtures.row(0, "rung", 0, ttft_ms=5000.0)], 0, 1_000, C, PRICE)
        self.assertEqual(s["met_ttft_output_tokens"], 0)
        self.assertIsNone(s["spot_usd_per_1m_met_ttft"])
        self.assertIsNotNone(s["spot_usd_per_1m"])

    def test_completed_row_without_ttft_is_refused(self):
        r = fixtures.row(0, "rung", 0)
        del r["clock"]["firstContentNanos"]
        with self.assertRaises(K.Refused):
            K.step_cost([r], 0, 1_000, C, PRICE)


class Emitted(unittest.TestCase):
    """The tokens emitted inside a window, which is what the card produced there, against the tokens of the window's arrivals."""

    def test_a_request_that_finishes_after_the_window_is_split(self):
        # 128 tokens from 1,000 ms to 2,270 ms, one every 10 ms: the tokens at 1,000 to 1,990 ms are inside [0, 2,000).
        r = fixtures.row(0, "rung", 0, ttft_ms=999.5, e2e_ms=2270.5)
        self.assertEqual(K.emitted_tokens([r], 0, 2_000), (100, 0, 128))
        self.assertEqual(K.emitted_tokens([r], 2_000, 4_000), (28, 0, 128))
        self.assertEqual(K.emitted_tokens([r], 0, 4_000), (128, 128, 128))
        self.assertEqual(K.emitted_tokens([r], 4_000, 8_000), (0, 0, 0))

    def test_overload_is_not_counted_as_output(self):
        # Ten requests arrive in the first second and the engine serves them one after another, 1,270 ms each.
        # By arrival the first second holds all 1,280 tokens; the card emitted 100 of the first request's 128 in it.
        rows = [fixtures.row(i, "rung", i * 100, ttft_ms=i * 1270 - i * 100 + 0.5, e2e_ms=(i + 1) * 1270 - i * 100 + 0.5) for i in range(10)]
        s = K.step_cost(rows, 0, 1_000, C, PRICE)
        self.assertEqual(s["output_tokens"], 1280)
        self.assertEqual(s["arrival_output_tokens_per_s"], 1280.0)
        self.assertEqual(s["emitted_output_tokens"], 100)
        self.assertEqual(s["emitted_output_tokens_per_s"], 100.0)
        self.assertAlmostEqual(s["spot_usd_per_1m_emitted"], 1 / 3600 / 100 * 1e6)
        self.assertGreater(s["spot_usd_per_1m_emitted"], s["spot_usd_per_1m"])

    def test_a_request_from_before_the_window_counts_where_it_was_emitted(self):
        early = fixtures.row(0, "rung", 0, ttft_ms=999.5, e2e_ms=2270.5)
        s = K.step_cost([early], 2_000, 4_000, C, PRICE)
        self.assertEqual((s["arrivals"], s["output_tokens"], s["emitted_output_tokens"]), (0, 0, 28))

    def test_no_emitted_token_gives_no_price(self):
        late = fixtures.row(0, "rung", 0, ttft_ms=5000.0)
        s = K.step_cost([late], 0, 1_000, C, PRICE)
        self.assertEqual(s["emitted_output_tokens"], 0)
        self.assertIsNone(s["spot_usd_per_1m_emitted"])

    def test_completed_row_without_last_content_is_refused(self):
        r = fixtures.row(0, "rung", 0)
        del r["clock"]["lastContentNanos"]
        with self.assertRaises(K.Refused):
            K.emitted_tokens([r], 0, 1_000)


class Window(unittest.TestCase):
    """The measured window of each step, as kit/analysis.py measures it."""

    def test_rung_skips_the_pilot_warmup(self):
        self.assertEqual(K.measured_start_ms("pilot/rung-05", {"name": "rung", "startMs": 0, "endMs": 60_000}, C), 10_000)

    def test_cycle_stages(self):
        cases = [("baseline", 0, 150_000, 15_000), ("saturation", 150_000, 300_000, 165_000),
                 ("overload", 300_000, 390_000, 300_000), ("recovery", 390_000, 630_000, 390_000)]
        for name, start, end, want in cases:
            self.assertEqual(K.measured_start_ms("cycle", {"name": name, "startMs": start, "endMs": end}, C), want, name)

    def test_warmup_is_not_a_step(self):
        self.assertIsNone(K.measured_start_ms("warmup", {"name": "warmup", "startMs": 0, "endMs": 60_000}, C))
        short = {"name": "rung", "startMs": 0, "endMs": 10_000}
        self.assertIsNone(K.measured_start_ms("pilot/rung-01", short, C))


class Inputs(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(prefix="a10g-cost-test-")
        self.addCleanup(shutil.rmtree, self.d, True)
        write(os.path.join(self.d, "zone.txt"), "zone-b\n")
        write(os.path.join(self.d, "launch-time.txt"), "2026-11-23T00:01:38+00:00\n")
        write(os.path.join(self.d, "session-provenance.txt"), "instance_type=g5.xlarge\nregion=r\nall_in_rate=0.7683\n")
        write(os.path.join(self.d, "spot-prices.txt"), "zone-a\t0.6000\nzone-b\t0.5000\n")

    def test_price_is_the_zone_the_instance_ran_in(self):
        p = K.read_price(self.d)
        self.assertEqual((p["spot_usd_per_h"], p["all_in_cap_usd_per_h"], p["zone"]), (0.5, 0.7683, "zone-b"))
        self.assertIn("2026-11-23T00:01:38+00:00", p["read_at"])

    def test_price_missing_or_twice_is_refused(self):
        for text in ("zone-a\t0.6000\n", "zone-b\t0.5\nzone-b\t0.6\n"):
            write(os.path.join(self.d, "spot-prices.txt"), text)
            with self.assertRaises(K.Refused):
                K.read_price(self.d)

    def test_no_all_in_rate_is_refused(self):
        write(os.path.join(self.d, "session-provenance.txt"), "instance_type=g5.xlarge\nregion=r\n")
        with self.assertRaises(K.Refused):
            K.read_price(self.d)

    def test_no_archive_is_refused(self):
        with self.assertRaises(K.Refused):
            K.extract_results(self.d, os.path.join(self.d, "x"))

    def test_archive_escaping_its_directory_is_refused(self):
        src = os.path.join(self.d, "evil")
        write(src, "x")
        with tarfile.open(os.path.join(self.d, "evidence.tgz"), "w:gz") as t:
            t.add(src, arcname="../escaped")
        with self.assertRaises(tarfile.FilterError):
            K.extract_results(self.d, os.path.join(self.d, "x"))
        self.assertFalse(os.path.exists(os.path.join(self.d, "escaped")))


class RealSessions(unittest.TestCase):
    """S2 and S3 from their evidence archives: the same population as the rescored reports, and the committed report regenerated."""

    @classmethod
    def setUpClass(cls):
        cls.rep = K.build(CONTRACT, RUNS)

    def test_every_step_matches_the_rescored_report(self):
        for s in self.rep["sessions"]:
            with open(os.path.join(ROOT, "rescore", s["run"], "report.json")) as f:
                stages = json.load(f)["stages"]
            want = sum(len(v.get("segments", {})) for k, v in stages.items() if k != "warmup")
            self.assertEqual(len(s["steps"]), want, s["run"])
            for t in s["steps"]:
                seg = stages[t["stage"]]["segments"][t["segment"]]
                where = f"{s['run']} {t['stage']}/{t['segment']}"
                self.assertEqual(t["measured_from_ms"], seg["measured_from_ms"], where)
                self.assertEqual(t["completed"], seg["ledger"]["completed"], where)
                self.assertAlmostEqual(t["output_tokens"], seg["output_tokens_per_s"] * t["window_s"], places=6, msg=where)

    def test_the_steps_the_issue_names(self):
        for s in self.rep["sessions"]:
            steps = {(t["stage"], t["segment"]): t for t in s["steps"]}
            rung = steps[("pilot/rung-05", "rung")]
            sat = steps[("cycle", "saturation")]
            self.assertEqual((rung["rate_rps"], rung["window_s"], rung["held"]), (8, 50.0, True), s["run"])
            self.assertEqual((sat["rate_rps"], sat["step_s"], sat["window_s"], sat["held"]), (8, 150.0, 135.0, False), s["run"])
            self.assertLess(sat["met_ttft"], sat["completed"], s["run"])

    def test_s2_figures(self):
        s2 = {(t["stage"], t["segment"]): t for t in self.rep["sessions"][0]["steps"]}
        self.assertEqual(self.rep["sessions"][0]["price"]["spot_usd_per_h"], 0.5895)
        # The baseline and saturation figures at the Spot price are the ones docs/17 published from stage arrivals.
        self.assertEqual(round(s2[("cycle", "baseline")]["spot_usd_per_1m"], 4), 0.6617)
        self.assertEqual(round(s2[("cycle", "saturation")]["spot_usd_per_1m"], 4), 0.1577)
        self.assertEqual(s2[("cycle", "saturation")]["met_ttft_output_tokens"], 849 * 128)
        self.assertEqual(round(s2[("cycle", "saturation")]["spot_usd_per_1m_met_ttft"], 4), 0.2034)

    def test_emitted_tokens_of_the_real_steps(self):
        for s in self.rep["sessions"]:
            steps = {(t["stage"], t["segment"]): t for t in s["steps"]}
            for t in s["steps"]:
                where = f"{s['run']} {t['stage']}/{t['segment']}"
                self.assertLessEqual(t["emitted_output_tokens_lower"], t["emitted_output_tokens"], where)
                self.assertLessEqual(t["emitted_output_tokens"], t["emitted_output_tokens_upper"], where)
            over, rec, sat = steps[("cycle", "overload")], steps[("cycle", "recovery")], steps[("cycle", "saturation")]
            # The overload's arrivals carry 1,540 tok/s and every one completed, but the card cannot have emitted more than it did at saturation.
            self.assertEqual(round(over["arrival_output_tokens_per_s"], 1), 1540.3, s["run"])
            self.assertLess(over["emitted_output_tokens_upper"] / over["window_s"], 1200, s["run"])
            self.assertLess(abs(over["emitted_output_tokens_per_s"] - sat["emitted_output_tokens_per_s"]), 50, s["run"])
            # The recovery window emitted the overload's backlog, so its by-arrival rate is under what the card produced.
            self.assertGreater(rec["emitted_output_tokens_lower"], rec["output_tokens"], s["run"])
            # Each replay's tokens are emitted somewhere: the cycle's four steps and its skipped warm-ups cannot emit more than its completed rows carry.
            cycle = [t for t in s["steps"] if t["stage"] == "cycle"]
            self.assertLessEqual(sum(t["emitted_output_tokens"] for t in cycle), 3066 * 128, s["run"])

    def test_committed_report_is_current(self):
        with open(os.path.join(ROOT, "cost", "report.json")) as f:
            self.assertEqual(json.load(f), json.loads(json.dumps(self.rep)))
        with open(os.path.join(ROOT, "cost", "REPORT.md")) as f:
            self.assertEqual(f.read(), K.render(self.rep))


if __name__ == "__main__":
    unittest.main()
