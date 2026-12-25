"""Offline tests of the sustained capacity scorer: each gate is shown to fail on rows built to break it."""

import json
import os
import shutil
import tempfile
import unittest

import ladder

HERE = os.path.dirname(os.path.abspath(__file__))
A10G = os.path.join(HERE, "..", "a10g-capacity", "kit", "contract.json")
FULL = os.path.join(HERE, "contract.json")
REDUCED = os.path.join(HERE, "contract-reduced.json")


def contract():
    c = ladder.load(os.path.join(HERE, "contract.json"))
    # Short holds keep the fixtures small; every rule reads these values from the contract, never a constant.
    c["ladder"]["hold_s"] = 90
    c["ladder"]["hold_warmup_s"] = 6
    return c


def row(c, i, tenant, off_ms, ttft=200.0, status=200, done=True, lag=0.0):
    base = 1_000_000_000_000
    intended = off_ms * 1_000_000
    send = intended + int(lag * 1e6)
    r = {"index": i, "tenant": tenant, "scheduledOffsetMs": off_ms, "disposition": "completed" if done else "failed",
         "httpStatus": status, "clock": {"intendedNanos": intended, "sendNanos": send}}
    if status == 200 and done:
        r.update({"streamTerminated": True, "engineUsageReported": True,
                  "engineInputTokens": c["workload"]["input_tokens"], "engineOutputTokens": c["workload"]["output_tokens"],
                  "finishReason": "length"})
        r["clock"]["firstContentNanos"] = send + int(ttft * 1e6)
        r["clock"]["doneNanos"] = send + int((ttft + 1500) * 1e6)
    elif status == 200:
        r.update({"errorKind": "timeout"})
    del base
    return r


def write_stage(d, c, segments, ttft=lambda name, off: 200.0, status=lambda name, off: 200, lag=lambda name, off: 0.0,
                contract_id=None):
    """segments: [(name, rate, seconds)]; rows evenly spaced at the rate, so a test controls exactly what each window holds."""
    os.makedirs(d, exist_ok=True)
    rows, segs, t0 = [], [], 0
    for name, rate, secs in segments:
        n = int(round(rate * secs))
        start, end = t0, t0 + secs * 1000
        for k in range(n):
            off = start + int(k * 1000 / rate)
            rows.append(row(c, len(rows), name, off, ttft(name, off), status(name, off), lag=lag(name, off)))
        segs.append({"name": name, "rateRps": rate, "planned": n, "startMs": start, "endMs": end})
        t0 = end
    meta = {"contract": contract_id or c["contract"], "reconciled": True, "rows": len(rows), "segments": segs,
            "seed": 1, "target": "http://x", "originUnixNanos": 1_700_000_000 * 10**9}
    with open(os.path.join(d, "meta.json"), "w") as f:
        json.dump(meta, f)
    with open(os.path.join(d, "raw.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    with open(os.path.join(d, "trace.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps({"index": r["index"], "tenant": r["tenant"], "offsetMs": r["scheduledOffsetMs"]}) + "\n")
    return d


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.c = contract()

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def hold(self, rate, **kw):
        return ladder.hold_verdict(self.c, write_stage(os.path.join(self.tmp, f"h{rate}"), self.c,
                                                       [("hold", rate, self.c["ladder"]["hold_s"])], **kw))


class ContractTest(unittest.TestCase):
    def test_workload_and_rules_are_the_a10g_studys(self):
        # The cell claims its holds are judged like the A10G rungs, so a drifted copy would make that claim false.
        mine, theirs = ladder.load(os.path.join(HERE, "contract.json")), ladder.load(A10G)
        for k in ("workload", "metrics", "stability", "recovery"):
            self.assertEqual(mine[k], theirs[k], k)


class HoldTest(Base):
    def test_a_clean_hold_holds(self):
        v = self.hold(5)
        self.assertTrue(v["valid"])
        self.assertTrue(v["held"], v["reasons"])
        self.assertEqual(v["goodput"], 1.0)

    def test_slow_requests_count_against_goodput(self):
        lim = self.c["stability"]["max_p99_ttft_ms"]
        v = self.hold(5, ttft=lambda n, off: lim + 1 if off % 10_000 < 200 else 200.0)
        self.assertFalse(v["held"])
        self.assertTrue(any(r.startswith("goodput") for r in v["reasons"]), v["reasons"])
        self.assertLess(v["goodput"], self.c["ladder"]["min_goodput_fraction"])

    def test_one_bad_subwindow_fails_the_hold(self):
        # 3% of the whole window fails, but all of it in the last third, so only the sub-window rule can see it.
        end = self.c["ladder"]["hold_s"] * 1000
        v = self.hold(10, status=lambda n, off: 503 if off >= end - 2500 else 200)
        self.assertFalse(v["held"])
        self.assertTrue(any("sub-window 3" in r for r in v["reasons"]), v["reasons"])

    def test_a_rising_trend_fails_the_hold(self):
        end = self.c["ladder"]["hold_s"] * 1000
        v = self.hold(5, ttft=lambda n, off: 100.0 if off < end * 2 / 3 else 900.0)
        self.assertFalse(v["held"])
        self.assertTrue(any(r.startswith("S3") for r in v["reasons"]), v["reasons"])

    def test_a_late_client_voids_the_hold(self):
        v = self.hold(5, lag=lambda n, off: 500.0 if off % 3000 == 0 else 0.0)
        self.assertFalse(v["valid"])
        self.assertFalse(v["held"])

    def test_another_contracts_rows_are_refused(self):
        d = write_stage(os.path.join(self.tmp, "x"), self.c, [("hold", 5, self.c["ladder"]["hold_s"])], contract_id="other")
        with self.assertRaises(ladder.Refused):
            ladder.hold_verdict(self.c, d)

    def test_a_short_hold_is_refused(self):
        d = write_stage(os.path.join(self.tmp, "s"), self.c, [("hold", 5, self.c["ladder"]["hold_s"] - 1)])
        with self.assertRaises(ladder.Refused):
            ladder.hold_verdict(self.c, d)


class SearchTest(unittest.TestCase):
    grid = [5, 6, 7, 8]

    def test_up_until_a_failure(self):
        self.assertEqual(ladder.search_next([], self.grid, 6), 6)
        self.assertEqual(ladder.search_next([(6, True)], self.grid, 6), 7)
        self.assertIsNone(ladder.search_next([(6, True), (7, False)], self.grid, 6))

    def test_down_until_a_hold(self):
        self.assertEqual(ladder.search_next([(6, False)], self.grid, 6), 5)
        self.assertIsNone(ladder.search_next([(6, False), (5, True)], self.grid, 6))
        self.assertIsNone(ladder.search_next([(6, False), (5, False)], self.grid, 6))

    def test_top_of_grid_stops(self):
        self.assertIsNone(ladder.search_next([(6, True), (7, True), (8, True)], self.grid, 6))

    def test_non_monotone_stops(self):
        self.assertIsNone(ladder.search_next([(7, True), (6, False)], self.grid, 6))

    def test_cap(self):
        self.assertIsNone(ladder.search_next([(6, True), (7, True)], self.grid, 6, cap=2))


class DriverTest(Base):
    def put(self, rep, path, rate, held):
        d = os.path.join(self.tmp, "holds", f"r{rep}-{path}-{rate:g}")
        os.makedirs(d)
        ladder.dump({"rate_rps": rate, "held": held, "valid": True, "invalid_reasons": [], "reasons": [],
                     "goodput": 1.0 if held else 0.5, "ttft": {"p99": 1, "p50": 1, "n": 1}}, os.path.join(d, "verdict.json"))

    def test_paths_alternate_and_share_seeds(self):
        n1 = ladder.next_step(self.c, self.tmp)
        self.assertEqual((n1["kind"], n1["path"], n1["rate_rps"]), ("hold", "direct", 6))
        self.put(1, "direct", 6, True)
        n2 = ladder.next_step(self.c, self.tmp)
        self.assertEqual((n2["path"], n2["rate_rps"]), ("gateway", 6))
        self.assertEqual(n1["seed"], n2["seed"])

    def test_cycle_after_search_then_rep2_starts_at_rep1s_hold(self):
        for p in ("direct", "gateway"):
            self.put(1, p, 6, True)
            self.put(1, p, 7, False)
        n = ladder.next_step(self.c, self.tmp)
        self.assertEqual((n["kind"], n["path"], n["sat_rps"]), ("cycle", "direct", 6))
        for p in ("direct", "gateway"):
            os.makedirs(os.path.join(self.tmp, "cycles", f"r1-{p}"))
            ladder.dump({}, os.path.join(self.tmp, "cycles", f"r1-{p}", "verdict.json"))
        n = ladder.next_step(self.c, self.tmp)
        self.assertEqual((n["kind"], n["rep"], n["path"], n["rate_rps"]), ("hold", 2, "gateway", 6))

    def test_no_cycle_without_a_holding_rate(self):
        for p in ("direct", "gateway"):
            self.put(1, p, 6, False)
            self.put(1, p, 5, False)
        n = ladder.next_step(self.c, self.tmp)
        self.assertNotEqual(n["kind"], "cycle")

    def test_an_invalid_hold_stops_the_cell(self):
        d = os.path.join(self.tmp, "holds", "r1-direct-6")
        os.makedirs(d)
        ladder.dump({"rate_rps": 6, "held": False, "valid": False, "invalid_reasons": ["x"], "reasons": [], "goodput": 0,
                     "ttft": {"p99": None, "p50": None, "n": 0}}, os.path.join(d, "verdict.json"))
        self.assertEqual(ladder.next_step(self.c, self.tmp)["kind"], "done")
        self.assertFalse(ladder.report(self.c, self.tmp)["complete"])

    def test_an_invalid_hold_is_no_limit_and_no_pair(self):
        # The client that sent late says nothing about the server, so the rate must not become the lowest one that failed.
        self.put(1, "gateway", 6, True)
        self.put(1, "direct", 5, True)
        d = os.path.join(self.tmp, "holds", "r1-direct-6")
        os.makedirs(d)
        ladder.dump({"rate_rps": 6, "held": False, "valid": False, "invalid_reasons": ["sent late"], "reasons": [], "goodput": 0,
                     "ttft": {"p99": None, "p50": None, "n": 0}}, os.path.join(d, "verdict.json"))
        r = ladder.report(self.c, self.tmp)
        self.assertEqual((r["paths"]["r1-direct"]["lowest_failed"], r["paths"]["r1-direct"]["highest_held"]), (None, 5))
        self.assertEqual(r["paired"], [])
        self.assertEqual(r["invalid"], ["r1-direct-6: sent late"])

    def test_a_path_with_only_an_invalid_hold_says_so(self):
        d = os.path.join(self.tmp, "holds", "r1-direct-6")
        os.makedirs(d)
        ladder.dump({"rate_rps": 6, "held": False, "valid": False, "invalid_reasons": ["sent late"], "reasons": [], "goodput": 0,
                     "ttft": {"p99": None, "p50": None, "n": 0}}, os.path.join(d, "verdict.json"))
        self.assertEqual(ladder.report(self.c, self.tmp)["paths"]["r1-direct"]["result"], "no valid hold")

    def test_report_states_brackets(self):
        self.put(1, "direct", 6, True)
        self.put(1, "direct", 7, False)
        r = ladder.report(self.c, self.tmp)
        self.assertEqual(r["paths"]["r1-direct"]["result"], "6 req/s held, 7 did not")
        self.assertEqual(r["paths"]["r2-gateway"]["result"], "not run")
        self.assertFalse(r["complete"])

    def test_one_repetition_finishes_without_planning_rep_two(self):
        self.c["ladder"]["repetitions"] = 1
        for p in ("direct", "gateway"):
            self.put(1, p, 6, True)
            self.put(1, p, 7, False)
            os.makedirs(os.path.join(self.tmp, "cycles", f"r1-{p}"))
            ladder.dump({}, os.path.join(self.tmp, "cycles", f"r1-{p}", "verdict.json"))
        self.assertEqual(ladder.next_step(self.c, self.tmp)["kind"], "done")
        report = ladder.report(self.c, self.tmp)
        self.assertEqual(report["repetitions"], 1)
        self.assertNotIn("repetitions_are", report)
        self.assertFalse(any(key.startswith("r2-") for key in report["paths"]))


class ReducedContractTest(unittest.TestCase):
    def test_reduced_contract_changes_only_the_registered_reduction(self):
        full = ladder.load(FULL)
        reduced = ladder.load(REDUCED)
        self.assertEqual(reduced["contract"], full["contract"] + "-reduced")
        self.assertEqual(reduced["ladder"]["repetitions"], 1)
        self.assertEqual(reduced["ladder"]["budget_s"], 8000)
        reduced["contract"] = full["contract"]
        reduced["ladder"]["repetitions"] = full["ladder"]["repetitions"]
        reduced["ladder"]["budget_s"] = full["ladder"]["budget_s"]
        self.assertEqual(reduced, full)


class CycleTest(Base):
    def test_overload_and_recovery(self):
        c = self.c
        o = c["overload"]
        plan = ladder.cycle_plan(c, 6)
        end_over = (o["baseline_s"] + o["overload_s"]) * 1000

        def ttft(name, off):
            if name == "overload":
                return 5000.0
            if name == "recovery" and off < end_over + 30_000:
                return 3000.0
            return 200.0
        d = write_stage(os.path.join(self.tmp, "cyc"), c,
                        [("baseline", plan["low_rps"], o["baseline_s"]), ("overload", plan["over_rps"], o["overload_s"]),
                         ("recovery", plan["low_rps"], o["recovery_s"])], ttft=ttft)
        v = ladder.cycle_verdict(c, d)
        self.assertEqual(v["overload"], "established")
        self.assertTrue(v["recovery"]["recovered"], v["recovery"])
        self.assertEqual(v["recovery"]["recovery_s"], 40)

    def test_a_high_stage_that_was_not_overload_says_so(self):
        c = self.c
        o = c["overload"]
        plan = ladder.cycle_plan(c, 6)
        d = write_stage(os.path.join(self.tmp, "cyc2"), c,
                        [("baseline", plan["low_rps"], o["baseline_s"]), ("overload", plan["over_rps"], o["overload_s"]),
                         ("recovery", plan["low_rps"], o["recovery_s"])])
        self.assertEqual(ladder.cycle_verdict(c, d)["overload"], "higher-rate stage, overload not established")

    def test_a_cycle_whose_client_left_late_is_refused_not_scored_as_overload(self):
        # Mutation that turns this red: drop the client check from cycle_verdict, which then reads the slow TTFT as overload.
        c = self.c
        o = c["overload"]
        plan = ladder.cycle_plan(c, 6)
        late = c["metrics"]["max_dispatch_lag_ms"] + 1
        d = write_stage(os.path.join(self.tmp, "cyc3"), c,
                        [("baseline", plan["low_rps"], o["baseline_s"]), ("overload", plan["over_rps"], o["overload_s"]),
                         ("recovery", plan["low_rps"], o["recovery_s"])],
                        ttft=lambda name, off: 5000.0 if name == "overload" else 200.0,
                        lag=lambda name, off: late if name == "overload" else 0.0)
        with self.assertRaisesRegex(ladder.Refused, "fell short in the overload stage"):
            ladder.cycle_verdict(c, d)


class ScaledTest(unittest.TestCase):
    def test_counts_are_kept(self):
        c = ladder.load(os.path.join(HERE, "contract.json"))
        s = ladder.scaled(c, 0.1)
        self.assertAlmostEqual(s["ladder"]["grid_rps"][0] * s["ladder"]["hold_s"], c["ladder"]["grid_rps"][0] * c["ladder"]["hold_s"])
        self.assertNotEqual(s["contract"], c["contract"])
        tl, stl = c["timeline"], s["timeline"]
        self.assertAlmostEqual(stl["rates_rps"]["burst"] * stl["phase_s"], tl["rates_rps"]["burst"] * tl["phase_s"])


if __name__ == "__main__":
    unittest.main()
