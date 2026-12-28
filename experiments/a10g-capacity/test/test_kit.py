"""Unit tests of the A10G capacity kit's analysis: each contract rule, its passing case and its must-fail case.

    python3 -m unittest -q test_kit

A10G_KIT points at the kit directory to test (default ../kit), so mutate.py can run these tests on a broken copy.
"""

import atexit
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

# Every mkdtemp below lands in one directory that is removed at exit, so the mutants' many runs do not fill /tmp.
tempfile.tempdir = tempfile.mkdtemp(prefix="a10g-test-")
atexit.register(shutil.rmtree, tempfile.tempdir, True)

HERE = os.path.dirname(os.path.abspath(__file__))
KIT = os.environ.get("A10G_KIT", os.path.join(HERE, "..", "kit"))
sys.path.insert(0, HERE)
import fixtures  # noqa: E402

spec = importlib.util.spec_from_file_location("analysis", os.path.join(KIT, "analysis.py"))
A = importlib.util.module_from_spec(spec)
spec.loader.exec_module(A)
CONTRACT = os.path.join(HERE, "..", "kit", "contract.json")
C = A.load_contract(CONTRACT)


class Fixtures(unittest.TestCase):
    """Every fixture gives the exit status its manifest records, through the same command line the kit runs."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp(prefix="a10g-fixtures-")
        cls.manifest = fixtures.build(cls.tmp)

    def test_each_fixture_gives_its_verdict(self):
        for f in self.manifest:
            target = {"rung": f"{f['name']}/rung-01", "cycle": f"{f['name']}/cycle", "report": f["name"]}[f["cmd"]]
            p = subprocess.run([sys.executable, "-I", os.path.join(KIT, "analysis.py"), f["cmd"], CONTRACT, os.path.join(self.tmp, target)],
                               capture_output=True, text=True)
            with self.subTest(fixture=f["name"]):
                self.assertEqual(p.returncode, f["want_exit"], f"{f['why']}\n{p.stdout[-600:]}\n{p.stderr[-600:]}")
                if f.get("want_text"):
                    self.assertIn(f["want_text"], p.stdout)

    def test_every_rule_has_a_must_fail_fixture(self):
        why = " ".join(f["why"] for f in self.manifest if f["want_exit"] != 0)
        for rule in ("S1", "S2", "S3", "recovery rule", "ledger mismatch", "too few samples", "X3", "X5"):
            self.assertIn(rule, why)


class Ledger(unittest.TestCase):
    def test_http_and_stream_are_separate_axes(self):
        r = fixtures.row(0, "x", 0, outcome="timeout")
        self.assertEqual(A.classify(r, C, 128), ("failed", "200", "timeout"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0, outcome="429"), C, 128), ("rejected", "429", "not-read"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0, outcome="transport"), C, 128), ("failed", "none", "transport"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0, completion=127), C, 128), ("failed", "200", "contract"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0, finish="stop"), C, 128), ("failed", "200", "contract"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0, prompt=511), C, 128), ("failed", "200", "contract"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0), C, 128), ("completed", "200", "done"))

    def test_identities_and_cross_table(self):
        rows = [fixtures.row(i, "x", i, outcome=o) for i, o in enumerate(["done", "done", "timeout", "429", "unsent", "transport"])]
        led = A.ledger(rows, C, 128)
        self.assertEqual((led["planned"], led["unsent"], led["sent"]), (6, 1, 5))
        self.assertEqual((led["completed"], led["rejected"], led["failed"]), (2, 1, 2))
        self.assertEqual(led["cross"], {"200/done": 2, "200/timeout": 1, "429/not-read": 1, "none/transport": 1})

    def test_a_row_without_disposition_is_refused(self):
        r = fixtures.row(0, "x", 0)
        del r["disposition"]
        with self.assertRaises(A.Refused):
            A.ledger([r], C, 128)


class Quantiles(unittest.TestCase):
    def test_nearest_rank(self):
        v = list(range(1, 101))
        self.assertEqual(A.quantile(v, 0.99), 99)
        self.assertEqual(A.quantile(v, 0.5), 50)
        self.assertEqual(A.quantile([7], 0.99), 7)

    def test_p99_needs_the_minimum(self):
        self.assertIsNone(A.quantiles(list(range(99)), 100)["p99"])
        self.assertEqual(A.quantiles(list(range(100)), 100)["p99"], 98)


def v(rate, stable, rung):
    return {"rate_rps": rate, "stable": stable, "rung": rung}


class Saturation(unittest.TestCase):
    def test_highest_stable_below_the_first_unstable(self):
        s = A.saturation([v(3, True, 1), v(4, True, 2), v(5, False, 3)], C)
        self.assertEqual((s["status"], s["r_sat"], s["first_unstable"]), ("saturated", 4, 5))

    def test_first_rung_unstable(self):
        s = A.saturation([v(3, False, 1)], C)
        self.assertEqual((s["status"], s["r_sat"]), ("saturation below the ladder", None))
        self.assertFalse(A.cycle_plan(s, C)["run"])

    def test_every_rung_stable(self):
        ladder = C["pilot"]["rungs_rps"]
        s = A.saturation([v(r, True, i + 1) for i, r in enumerate(ladder)], C)
        self.assertEqual(s["r_sat"], ladder[-1])
        self.assertIn("at or above", s["status"])
        self.assertFalse(A.cycle_plan(s, C)["overload_is_overload"])

    def test_budget_exhausted(self):
        s = A.saturation([v(3, True, 1), v(4, True, 2)], C)
        self.assertEqual((s["status"], s["r_sat"]), ("pilot budget exhausted", 4))

    def test_refusals(self):
        with self.assertRaises(A.Refused):
            A.saturation([v(4, True, 1)], C)
        with self.assertRaises(A.Refused):
            A.saturation([v(3, False, 1), v(4, False, 2)], C)
        with self.assertRaises(A.Refused):
            A.saturation([], C)

    def test_cycle_rates(self):
        p = A.cycle_plan({"status": "saturated", "r_sat": 12, "first_unstable": 14}, C)
        self.assertEqual((p["r_low"], p["r_over"]), (3.0, 18.0))
        self.assertEqual(p["segments"], "baseline:3:150,saturation:12:150,overload:18:90,recovery:3:240")
        p = A.cycle_plan({"status": "saturated", "r_sat": 4, "first_unstable": 5}, C)
        self.assertEqual(p["r_low"], 1.5)
        p = A.cycle_plan({"status": "saturated", "r_sat": 2.9, "first_unstable": 3}, C)
        self.assertFalse(p["run"])


class Recovery(unittest.TestCase):
    def test_recovery_time_is_the_first_of_three_windows(self):
        tmp = tempfile.mkdtemp()
        fixtures.cycle(f"{tmp}/cycle", recover_after_s=40)
        meta, rows = A.read_stage(f"{tmp}/cycle")
        segs = {s["name"]: s for s in meta["segments"]}
        base = A.stage_summary(rows, segs["baseline"], 15_000, C, 128)
        rec = A.recovery(rows, base, segs["recovery"], C, 128)
        self.assertTrue(rec["recovered"])
        self.assertEqual(rec["recovery_s"], 40)
        self.assertEqual(len(rec["windows"]), 12)

    def test_an_insufficient_window_is_not_recovered(self):
        tmp = tempfile.mkdtemp()
        fixtures.cycle(f"{tmp}/cycle", recover_after_s=0, baseline_rate=0.95)
        meta, rows = A.read_stage(f"{tmp}/cycle")
        segs = {s["name"]: s for s in meta["segments"]}
        base = A.stage_summary(rows, segs["baseline"], 15_000, C, 128)
        rec = A.recovery(rows, base, segs["recovery"], C, 128)
        thin = [w for w in rec["windows"] if w["sent"] < 15]
        # At 0.95 req/s a 20 s window expects 19 requests, so this seed's draw has thin windows to check.
        self.assertTrue(thin, "the fixture's draw has no thin window")
        self.assertTrue(all(w["state"] == "insufficient" for w in thin))


class Reporting(unittest.TestCase):
    def test_tpot(self):
        r = fixtures.row(0, "x", 0, ttft_ms=100.0, e2e_ms=1371.0)
        self.assertAlmostEqual(A.tpot_ms(r), (1371.0 - 1 - 100.0) / 127)

    def test_gpu_samples_are_parsed_and_assigned(self):
        tmp = tempfile.mkdtemp()
        with open(f"{tmp}/g.csv", "w") as f:
            f.write("timestamp, utilization.gpu [%], memory.used [MiB], memory.total [MiB]\n")
            f.write("2026/11/24 03:00:00.500, 87 %, 21000 MiB, 23028 MiB\n")
            f.write("2026/11/24 03:00:09.500, 12 %, 21010 MiB, 23028 MiB\n")
        g = A.read_gpu_samples(f"{tmp}/g.csv")
        self.assertEqual(len(g), 2)
        origin = g[0]["t"] - 0.5
        p = A.gpu_peaks(g, origin, {"startMs": 0, "endMs": 5000})
        self.assertEqual((p["samples"], p["util_pct"], p["mem_mib"]), (1, 87.0, 21000.0))
        self.assertEqual(A.gpu_peaks(g, origin, {"startMs": 20000, "endMs": 30000})["util_pct"], "not recorded")

    def test_overload_is_named_only_when_saturation_was_found(self):
        # The label follows the plan rebuilt from the rungs, and a stored plan claiming the opposite does not move it.
        for saturated, word in ((False, "not established as overload"), (True, "  overload: planned")):
            tmp = tempfile.mkdtemp()
            fixtures.results_dir(tmp)
            if not saturated:
                import shutil

                shutil.rmtree(f"{tmp}/pilot/rung-02")
            with open(f"{tmp}/pilot/cycle-plan.json", "w") as f:
                json.dump({"overload_is_overload": not saturated, "status": "x"}, f)
            text = A.render(A.report(C, tmp))
            with self.subTest(saturated=saturated):
                self.assertIn(word, text)
                if not saturated:
                    self.assertNotIn("  overload:", text)


def cli(*args):
    """The analysis through the command line the kit runs, isolated, with no bytecode written."""
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")
    return subprocess.run([sys.executable, "-I", os.path.join(KIT, "analysis.py"), *args], capture_output=True, text=True, env=env)


def tree_hashes(root):
    import hashlib

    out = {}
    for d, _, files in os.walk(root):
        for n in files:
            p = os.path.join(d, n)
            with open(p, "rb") as f:
                out[os.path.relpath(p, root)] = hashlib.sha256(f.read()).hexdigest()
    return out


def store_pilot(res):
    """Writes the rung verdicts and the cycle plan the way run.sh does, from the analysis under test."""
    for n in ("01", "02"):
        with open(f"{res}/pilot/rung-{n}.verdict.json", "w") as f:
            json.dump(A.rung_verdict(C, f"{res}/pilot/rung-{n}"), f)
    with open(f"{res}/pilot/cycle-plan.json", "w") as f:
        json.dump(A.plan_command(C, f"{res}/pilot"), f)


class StageLag(unittest.TestCase):
    """X5 is a per-stage rule: more than 1% of one stage's sent requests more than 100 ms late excludes the session."""

    def report_of(self, **kw):
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle", **kw)
        return A.report(C, tmp), tmp

    def x5(self, rep):
        return [e for e in rep["exclusions"] if e.startswith("X5")]

    def test_four_late_baseline_sends_exclude_although_the_pooled_cycle_is_under_one_percent(self):
        # 4/286 is 1.40% of the baseline stage and 4/3066 is 0.13% of the whole replay.
        rep, tmp = self.report_of(lagged={("baseline", j) for j in (100, 120, 140, 160)})
        self.assertEqual(len(self.x5(rep)), 1, rep["exclusions"])
        self.assertIn("X5 cycle/baseline", self.x5(rep)[0])
        self.assertIn("4 of 286", self.x5(rep)[0])
        lag = rep["stages"]["cycle"]["lag"]["baseline"]
        self.assertEqual((lag["lagged"], lag["sent"], lag["ok"]), (4, 286, False))
        self.assertTrue(rep["stages"]["cycle"]["lag"]["saturation"]["ok"])
        self.assertFalse(rep["included_by_x3_x5"])
        p = cli("report", CONTRACT, tmp)
        self.assertEqual(p.returncode, 3, p.stderr)
        self.assertIn("X5 cycle/baseline", p.stdout)
        self.assertIn("baseline 4 of 286", p.stdout)

    def test_exactly_100_ms_is_on_time_and_one_nanosecond_more_is_late(self):
        lagged = {("baseline", j) for j in range(10, 14)}
        rep, _ = self.report_of(lagged=lagged, lag_ns=100_000_000)
        self.assertEqual(self.x5(rep), [])
        rep, _ = self.report_of(lagged=lagged, lag_ns=100_000_001)
        self.assertEqual(len(self.x5(rep)), 1)

    def test_exactly_one_percent_passes_and_one_more_fails(self):
        counts = [300, 1220, 1083, 477]
        rep, _ = self.report_of(lagged={("baseline", j) for j in range(3)}, counts=counts)
        self.assertEqual(self.x5(rep), [])
        self.assertEqual(rep["stages"]["cycle"]["lag"]["baseline"]["fraction"], 0.01)
        rep, _ = self.report_of(lagged={("baseline", j) for j in range(4)}, counts=counts)
        self.assertIn("X5 cycle/baseline", self.x5(rep)[0])

    def test_late_sends_inside_the_latency_warm_up_still_count(self):
        # The first 15 s of the baseline are left out of its latency, but X5 is over the whole stage.
        rep, _ = self.report_of(lagged={("baseline", j) for j in range(5)})
        self.assertTrue(all(fixtures.S2_CYCLE[0][3] * j // 286 < 15_000 for j in range(5)))
        self.assertIn("X5 cycle/baseline", self.x5(rep)[0])

    def test_late_rejected_sends_count_and_unsent_rows_do_not(self):
        late = {("overload", j) for j in range(12)}
        rep, _ = self.report_of(lagged=late, outcome=lambda k: "429" if k in late else "done")
        self.assertIn("X5 cycle/overload: 12 of 1083", self.x5(rep)[0])
        # 3 late of 250 sent is 1.2%; counting the 50 unsent rows would make it exactly 1% and pass.
        rep, _ = self.report_of(lagged={("baseline", j) for j in range(3)}, unsent={("baseline", j) for j in range(250, 300)},
                                counts=[300, 1220, 1083, 477])
        self.assertIn("3 of 250", self.x5(rep)[0])


class Clocks(unittest.TestCase):
    """A sent row without its intended or send instant cannot be scored, which is neither on time nor an observed breach."""

    def cycle_with(self, mutate):
        tmp = tempfile.mkdtemp()
        rows = fixtures.lag_cycle(f"{tmp}/cycle")
        mutate(rows)
        shutil.rmtree(f"{tmp}/cycle")
        fixtures.write_stage(f"{tmp}/cycle", [(n, r, a, b) for n, r, a, b, _ in fixtures.S2_CYCLE], rows)
        return tmp

    def assert_not_scorable(self, tmp, row_index, field):
        for cmd, target in (("report", tmp), ("cycle", f"{tmp}/cycle")):
            p = cli(cmd, CONTRACT, target)
            with self.subTest(cmd=cmd):
                self.assertNotIn("Traceback", p.stderr)
                self.assertEqual(p.returncode, 2, p.stdout[-300:] + p.stderr[-300:])
                self.assertIn("not scorable", (p.stdout + p.stderr).lower())
                self.assertIn(f"row {row_index}", p.stdout + p.stderr)
        os.remove(f"{tmp}/report.json")
        os.remove(f"{tmp}/report.txt")
        rep = A.report(C, tmp)
        self.assertEqual(rep["verdict"], "not scorable", rep["exclusions"])
        self.assertFalse(rep["included_by_x3_x5"])
        self.assertEqual([e for e in rep["exclusions"] if e.startswith("X5")], [])
        self.assertTrue(any(f"row {row_index}" in n and field in n and "cycle/baseline" in n for n in rep["not_scorable"]), rep["not_scorable"])

    def test_missing_intended_instant(self):
        self.assert_not_scorable(self.cycle_with(lambda rows: rows[7]["clock"].pop("intendedNanos")), 7, "intendedNanos")

    def test_missing_send_instant(self):
        self.assert_not_scorable(self.cycle_with(lambda rows: rows[8]["clock"].pop("sendNanos")), 8, "sendNanos")

    def test_missing_clock(self):
        self.assert_not_scorable(self.cycle_with(lambda rows: rows[9].pop("clock")), 9, "clock")

    def test_a_rung_with_a_missing_clock_is_not_scored(self):
        tmp = tempfile.mkdtemp()
        rows = fixtures.rung(f"{tmp}/rung-01", 5)
        rows[4]["clock"].pop("sendNanos")
        import shutil

        shutil.rmtree(f"{tmp}/rung-01")
        fixtures.write_stage(f"{tmp}/rung-01", [("rung", 5, 0, 60_000)], rows)
        p = cli("rung", CONTRACT, f"{tmp}/rung-01")
        self.assertEqual(p.returncode, 2, p.stdout[-300:] + p.stderr[-300:])
        self.assertNotIn("Traceback", p.stderr)
        self.assertIn("row 4", p.stderr)

    def test_a_real_zero_lag_and_unsent_rows_without_instants_are_valid(self):
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle", lagged={("baseline", j) for j in range(286)}, lag_ns=0, unsent={("recovery", 3)})
        rep = A.report(C, tmp)
        # The fixture's cycle rates are S2's and its pilot's plan is another, so only the clock outcome is this test's.
        self.assertEqual([n for n in rep["not_scorable"] if "row" in n], [])
        self.assertEqual(rep["exclusions"], [])
        self.assertTrue(all(lg["ok"] for lg in rep["stages"]["cycle"]["lag"].values()))
        self.assertEqual(rep["stages"]["cycle"]["lag"]["recovery"]["sent"], 476)


def probe(ok, completion=16, status=200, terminated=True, kind=None):
    p = {"sentMs": 1.0, "returnedMs": 2.0, "endMs": 2.0, "httpStatus": status, "streamTerminated": terminated,
         "promptTokens": 512 if status == 200 else 0, "completionTokens": completion, "ok": ok}
    if status == 200:
        p["finishReason"] = "length"
    if kind:
        p["errorKind"] = kind
    return p


class TokenContract(unittest.TestCase):
    """The expected lengths are the contract's workload, 512/128 and 512/16 on a probe, never what the recording declares."""

    def test_meta_and_rows_both_at_64_tokens_are_excluded(self):
        tmp = tempfile.mkdtemp()
        fixtures.cycle(f"{tmp}/cycle", tokens=lambda i: (512, 64))
        with open(f"{tmp}/cycle/meta.json") as f:
            meta = json.load(f)
        meta["outputTokens"] = 64
        with open(f"{tmp}/cycle/meta.json", "w") as f:
            json.dump(meta, f)
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X3 cycle") for e in rep["exclusions"]), rep["exclusions"])
        # The declared length is a property of the recording and is reported apart from the rows that broke the contract.
        self.assertTrue(any("cycle" in m and "64" in m and "128" in m for m in rep["declared_mismatches"]), rep)
        self.assertFalse(any("declares" in e for e in rep["exclusions"]))
        self.assertEqual(rep["verdict"], "excluded")
        p = cli("cycle", CONTRACT, f"{tmp}/cycle")
        self.assertEqual(p.returncode, 2, p.stdout[-300:])
        self.assertIn("declares", p.stderr)

    def test_a_rung_declaring_64_tokens_is_not_judged(self):
        tmp = tempfile.mkdtemp()
        rng_rows = fixtures.rung(f"{tmp}/a/rung-01", 5)
        rows = [fixtures.row(r["index"], "rung", r["scheduledOffsetMs"], completion=64) for r in rng_rows]
        fixtures.write_stage(f"{tmp}/rung-01", [("rung", 5, 0, 60_000)], rows, output_tokens=64)
        p = cli("rung", CONTRACT, f"{tmp}/rung-01")
        self.assertEqual(p.returncode, 2, p.stdout[-300:])

    def test_usage_false_on_normal_counts_is_a_contract_break(self):
        r = fixtures.row(0, "x", 0, usage=False)
        self.assertEqual(A.classify(r, C, 128), ("failed", "200", "contract"))
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle")
        with open(f"{tmp}/cycle/raw.jsonl") as f:
            rows = [json.loads(line) for line in f]
        rows[40]["engineUsageReported"] = False
        with open(f"{tmp}/cycle/raw.jsonl", "w") as f:
            f.writelines(json.dumps(r) + "\n" for r in rows)
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X3 cycle") and "rows [40]" in e for e in rep["exclusions"]), rep["exclusions"])

    def test_a_missing_usage_flag_is_unknown_not_false(self):
        r = fixtures.row(0, "x", 0, usage=None)
        self.assertEqual(A.classify(r, C, 128), ("completed", "200", "done"))
        led = A.ledger([r, fixtures.row(1, "x", 1)], C, 128)
        self.assertEqual(led["usage_unknown"], 1)

    def test_a_normal_row_and_a_normal_probe_pass(self):
        self.assertEqual(A.classify(fixtures.row(0, "x", 0), C, 128), ("completed", "200", "done"))
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, probes=[probe(False, completion=0, status=0, terminated=False, kind="transport"), probe(True)])
        rep = A.report(C, tmp)
        self.assertEqual([e for e in rep["exclusions"] if e.startswith("X3")], [])

    def test_a_probe_marked_ok_with_the_wrong_length_is_excluded(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, probes=[probe(True, completion=15)])
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X3 restart-1.json") for e in rep["exclusions"]), rep["exclusions"])


class Rescore(unittest.TestCase):
    """Rescoring rebuilds every verdict from raw into a new directory and leaves the session's evidence byte-identical."""

    def setUp(self):
        # The session's layout: results under run/, and the outcome the launcher wrote beside run/.
        self.tmp = tempfile.mkdtemp()
        self.res = f"{self.tmp}/run/results"
        fixtures.results_dir(self.res)
        with open(f"{self.tmp}/outcome.txt", "w") as f:
            f.write("evidence=returned\ntermination=confirmed\n")
        store_pilot(self.res)
        with open(f"{self.res}/report.json", "w") as f:
            f.write('{"original": true}\n')
        with open(f"{self.res}/report.txt", "w") as f:
            f.write("the original report\n")

    def test_writes_a_new_directory_and_changes_nothing_it_read(self):
        before = tree_hashes(self.tmp)
        out = f"{self.tmp}/rescored"
        p = cli("rescore", CONTRACT, self.res, out)
        self.assertEqual(p.returncode, 0, p.stdout[-300:] + p.stderr[-300:])
        self.assertEqual(tree_hashes(self.res), before_results(before))
        with open(f"{out}/report.json") as f:
            rep = json.load(f)
        prov = rep["provenance"]
        self.assertEqual(prov["scorer_version"], A.SCORER_VERSION)
        self.assertEqual(prov["contract"], "a10g-capacity-673-v1")
        hashes = tree_hashes(self.res)
        self.assertEqual(prov["inputs"]["cycle/raw.jsonl"], hashes["cycle/raw.jsonl"])
        self.assertEqual(prov["inputs"]["pilot/rung-02/raw.jsonl"], hashes["pilot/rung-02/raw.jsonl"])
        self.assertEqual(prov["inputs"]["restart-1.json"], hashes["restart-1.json"])
        self.assertEqual(prov["original_reports"]["report.json"], hashes["report.json"])
        self.assertTrue(os.path.isfile(f"{out}/report.txt"))

    def test_reproducing_with_the_deployed_scorer_leaves_it_untouched(self):
        import shutil

        deployed = f"{self.tmp}/in/kit"
        os.makedirs(deployed)
        shutil.copy(os.path.join(HERE, "..", "runs", "s2", "in", "kit", "analysis.py"), deployed)
        # The deployed scorer read the stored plan, so the reproduction needs one; the rescore must not need it.
        before = tree_hashes(self.tmp)
        out = f"{self.tmp}/rescored"
        p = cli("rescore", CONTRACT, self.res, out, f"{deployed}/analysis.py")
        self.assertEqual(p.returncode, 0, p.stderr[-300:])
        # Importing a module writes its bytecode beside it unless told not to, and -I ignores PYTHONDONTWRITEBYTECODE.
        after = {k: v for k, v in tree_hashes(self.tmp).items() if not k.startswith("rescored/")}
        self.assertEqual(after, before)
        self.assertTrue(os.path.isfile(f"{out}/original-reproduced.txt"))

    def test_refuses_to_write_inside_the_results_or_into_a_used_directory(self):
        before = tree_hashes(self.res)
        p = cli("rescore", CONTRACT, self.res, f"{self.res}/rescored")
        self.assertEqual(p.returncode, 2)
        self.assertIn("inside the results", p.stderr)
        used = f"{self.tmp}/used"
        os.makedirs(used)
        open(f"{used}/x", "w").close()
        p = cli("rescore", CONTRACT, self.res, used)
        self.assertEqual(p.returncode, 2)
        self.assertIn("not empty", p.stderr)
        self.assertEqual(tree_hashes(self.res), before)

    def test_report_does_not_overwrite_an_existing_report(self):
        before = tree_hashes(self.res)
        p = cli("report", CONTRACT, self.res)
        self.assertEqual(p.returncode, 2, p.stdout[-200:])
        self.assertEqual(tree_hashes(self.res), before)

    def test_the_plan_is_rebuilt_from_raw_not_read_back(self):
        with open(f"{self.res}/pilot/cycle-plan.json") as f:
            stored = json.load(f)
        with open(f"{self.res}/pilot/cycle-plan.json", "w") as f:
            json.dump(dict(stored, r_sat=99, status="tampered"), f)
        with open(f"{self.res}/pilot/rung-02.verdict.json") as f:
            v2 = json.load(f)
        with open(f"{self.res}/pilot/rung-02.verdict.json", "w") as f:
            json.dump(dict(v2, stable=True), f)
        out = f"{self.tmp}/rescored"
        cli("rescore", CONTRACT, self.res, out)
        with open(f"{out}/report.json") as f:
            rep = json.load(f)
        self.assertEqual((rep["plan"]["status"], rep["plan"]["r_sat"], rep["plan"]["r_over"]), ("saturated", 3, 4.5))
        self.assertIn("r_sat", rep["plan_check"]["stored_plan_differs"])
        self.assertEqual(rep["plan_check"]["stored_verdicts_differ"], ["rung-02"])
        self.assertEqual(rep["plan_check"]["cycle_rates_run"], {"baseline": 1.5, "saturation": 3, "overload": 4.5, "recovery": 1.5})
        self.assertTrue(rep["plan_check"]["cycle_matches_plan"])


def read_rows(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def write_rows(path, rows):
    with open(path, "w") as f:
        f.writelines(json.dumps(r) + "\n" for r in rows)


class RoundTwo(unittest.TestCase):
    """The counterexamples of the first adversarial review of #704, each on the rule it found unapplied."""

    def test_a_session_with_no_pilot_rung_is_x2_not_included(self):
        tmp = tempfile.mkdtemp()
        open(f"{tmp}/settings.txt", "w").close()
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X2") for e in rep["exclusions"]), rep["exclusions"])
        self.assertEqual(rep["verdict"], "excluded")
        s1 = os.path.join(HERE, "..", "runs", "s1", "run", "results")
        self.assertTrue(any(e.startswith("X2") for e in A.report(C, s1)["exclusions"]))

    def test_a_row_moved_off_its_trace_is_x4(self):
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle")
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        # Row 0 moves from 0 ms into the baseline's measured window, still inside its segment.
        rows[0]["scheduledOffsetMs"] = 50_000
        rows[0]["clock"]["intendedNanos"] = 50_000 * fixtures.MS
        rows[0]["clock"]["sendNanos"] = 50_000 * fixtures.MS
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X4") and "trace" in e for e in rep["exclusions"]), rep["exclusions"])
        self.assertEqual(cli("cycle", CONTRACT, f"{tmp}/cycle").returncode, 2)
        # The offset alone moves, and the intended instant stays the trace's, so only the offset comparison can see it.
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle")
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        rows[0]["scheduledOffsetMs"] = 50_000
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        self.assertTrue(any(e.startswith("X4") and "trace row baseline at 0 ms" in e for e in A.report(C, tmp)["exclusions"]))

    def test_a_missing_ttft_instant_elsewhere_does_not_hide_an_observed_x5(self):
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle", lagged={("baseline", j) for j in (100, 120, 140, 160)})
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        rows[-1]["clock"].pop("firstContentNanos")
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X5 cycle/baseline: 4 of 286") for e in rep["exclusions"]), rep["exclusions"])
        self.assertEqual(rep["verdict"], "excluded")
        self.assertTrue(any(f"row {rows[-1]['index']}" in n for n in rep["not_scorable"]))

    def test_the_restart_window_is_rebuilt_from_its_probes(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, probes=[probe(False, completion=0, status=0, terminated=False, kind="transport")])
        rep = A.report(C, tmp)
        self.assertIsNone(rep["restarts"][0]["window_s"])
        self.assertTrue(any("restart-1.json" in n for n in rep["not_scorable"]), rep["not_scorable"])
        self.assertNotEqual(rep["verdict"], "included")
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp)
        rep = A.report(C, tmp)
        self.assertEqual((rep["restarts"][0]["window_s"], rep["restarts"][0]["outcome"]), (30.4, "serving"))
        self.assertEqual(rep["verdict"], "included")

    def test_a_cycle_not_run_at_the_plans_rates_is_not_called_overload(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, cycle_kw={"over": 6})
        rep = A.report(C, tmp)
        self.assertFalse(rep["plan_check"]["cycle_matches_plan"])
        text = A.render(rep)
        self.assertIn("not established as overload", text)
        self.assertNotIn("  overload:", text)

    def test_done_after_the_timeout_is_failed(self):
        r = fixtures.row(0, "x", 0, e2e_ms=60_001.0)
        self.assertEqual(A.classify(r, C, 128), ("failed", "200", "timeout"))
        self.assertEqual(A.classify(fixtures.row(0, "x", 0, e2e_ms=60_000.0), C, 128)[0], "completed")

    def test_rescore_refuses_to_write_inside_the_deployed_kit(self):
        import shutil

        tmp = tempfile.mkdtemp()
        fixtures.results_dir(f"{tmp}/results")
        store_pilot(f"{tmp}/results")
        os.makedirs(f"{tmp}/in/kit")
        shutil.copy(os.path.join(HERE, "..", "runs", "s2", "in", "kit", "analysis.py"), f"{tmp}/in/kit")
        before = tree_hashes(tmp)
        p = cli("rescore", CONTRACT, f"{tmp}/results", f"{tmp}/in/kit/out", f"{tmp}/in/kit/analysis.py")
        self.assertEqual(p.returncode, 2)
        self.assertIn("deployed", p.stderr)
        self.assertEqual(tree_hashes(tmp), before)


class RoundThree(unittest.TestCase):
    """The counterexamples of the second adversarial review of #704."""

    def cycle_dir(self, **kw):
        tmp = tempfile.mkdtemp()
        fixtures.lag_cycle(f"{tmp}/cycle", **kw)
        return tmp

    def test_a_missing_trace_is_x4(self):
        tmp = self.cycle_dir()
        os.remove(f"{tmp}/cycle/trace.jsonl")
        # Through the command line, so a traceback fails the assertion rather than erroring the test.
        p = cli("report", CONTRACT, tmp)
        self.assertEqual(p.returncode, 3, p.stderr[-300:])
        self.assertIn("X4", p.stdout)
        self.assertIn("no trace.jsonl", p.stdout)

    def test_an_intended_instant_off_its_trace_is_x4(self):
        # Moving the send and the recorded intended instant together hides the lag unless the trace is the reference.
        tmp = self.cycle_dir()
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        for r in rows[100:104]:
            r["clock"]["intendedNanos"] += 200 * fixtures.MS
            r["clock"]["sendNanos"] += 200 * fixtures.MS
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        self.assertTrue(any(e.startswith("X4") and "row 100" in e for e in A.report(C, tmp)["exclusions"]))

    def test_a_late_done_with_the_wrong_length_is_still_x3(self):
        tmp = self.cycle_dir()
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        c = rows[50]["clock"]
        c["doneNanos"] = c["sendNanos"] + 60_001 * fixtures.MS
        rows[50]["engineOutputTokens"] = 127
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X3 cycle") and "rows [50]" in e for e in rep["exclusions"]), rep["exclusions"])

    def test_a_probe_longer_than_its_timeout_is_not_a_success(self):
        slow = dict(probe(True), sentMs=1_000.0, endMs=16_000.0, returnedMs=16_000.0)
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, probes=[slow])
        rep = A.report(C, tmp)
        self.assertEqual(rep["restarts"][0]["outcome"], "not serving within 240 s")
        self.assertNotEqual(rep["verdict"], "included")

    def test_a_success_with_no_outage_before_it_is_not_a_window(self):
        away = probe(False, completion=0, status=0, terminated=False, kind="transport")
        refused = probe(False, completion=0, status=503, terminated=False, kind="http")
        none = ("no outage before the first successful probe", None)
        self.assertEqual(A.restart_from_probes([probe(True)], C), none)
        # A refusal is an answer, so the engine was still there.
        self.assertEqual(A.restart_from_probes([refused, probe(True)], C), none)
        self.assertEqual(A.restart_from_probes([away, probe(True)], C), ("serving", 0.002))
        # A record that kept a window over such probes is not scorable.
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, probes=[probe(True)])
        rep = A.report(C, tmp)
        self.assertIsNone(rep["restarts"][0]["window_s"])
        self.assertTrue(any(m.startswith("restart-1.json") for m in rep["not_scorable"]), rep["not_scorable"])

    def test_partial_evidence_is_x1_not_x2(self):
        tmp = tempfile.mkdtemp()
        os.makedirs(f"{tmp}/run/results")
        with open(f"{tmp}/outcome.txt", "w") as f:
            f.write("evidence=partial\ntermination=confirmed\n")
        p = cli("rescore", CONTRACT, f"{tmp}/run/results", f"{tmp}/out")
        with open(f"{tmp}/out/report.json") as f:
            rep = json.load(f)
        self.assertTrue(any(e.startswith("X1") for e in rep["exclusions"]), rep["exclusions"])
        self.assertFalse(any(e.startswith("X2") for e in rep["exclusions"]))
        self.assertEqual(p.returncode, 3)
        s1 = os.path.join(HERE, "..", "runs", "s1")
        self.assertTrue(any(e.startswith("X1") for e in A.report(C, f"{s1}/run/results", outcome=f"{s1}/outcome.txt")["exclusions"]))

    def test_a_cycle_whose_stage_lengths_are_not_the_contracts_is_not_scored(self):
        tmp = self.cycle_dir()
        with open(f"{tmp}/cycle/meta.json") as f:
            meta = json.load(f)
        meta["segments"][3]["endMs"] = 870_000
        with open(f"{tmp}/cycle/meta.json", "w") as f:
            json.dump(meta, f)
        rep = A.report(C, tmp)
        self.assertTrue(any("cycle" in m and "recovery" in m for m in rep["declared_mismatches"]), rep["declared_mismatches"])
        self.assertNotEqual(rep["verdict"], "included")

    def test_a_plan_that_cannot_be_rebuilt_is_not_scorable(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp)
        with open(f"{tmp}/pilot/rung-01/meta.json") as f:
            meta = json.load(f)
        meta["segments"][0]["rateRps"] = 4
        with open(f"{tmp}/pilot/rung-01/meta.json", "w") as f:
            json.dump(meta, f)
        rep = A.report(C, tmp)
        self.assertIn("not_rebuilt", rep["plan_check"])
        self.assertTrue(any(n.startswith("the pilot plan cannot be rebuilt") for n in rep["not_scorable"]), rep["not_scorable"])
        self.assertEqual(rep["verdict"], "not scorable")

    def test_a_pilot_stopped_by_drain_is_not_budget_exhausted(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp)
        import shutil

        shutil.rmtree(f"{tmp}/pilot/rung-02")
        with open(f"{tmp}/status.txt", "w") as f:
            f.write("rung-01 verdict=0 rate=3\nSTOPPED the engine did not drain after rung 02\n")
        rep = A.report(C, tmp)
        self.assertEqual(rep["plan"]["status"], "not drained")
        self.assertFalse(rep["plan"]["overload_is_overload"])

    def test_a_proven_x5_survives_a_missing_instant_in_the_same_stage(self):
        tmp = self.cycle_dir(lagged={("baseline", j) for j in (100, 120, 140, 160)})
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        rows[200]["clock"].pop("sendNanos")
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X5 cycle/baseline: at least 4 of 286") for e in rep["exclusions"]), rep["exclusions"])
        # One known late send of 286 with one instant missing is under 1% either way it fell, so it stays not scorable.
        tmp = self.cycle_dir(lagged={("baseline", 100)})
        rows = read_rows(f"{tmp}/cycle/raw.jsonl")
        rows[200]["clock"].pop("sendNanos")
        write_rows(f"{tmp}/cycle/raw.jsonl", rows)
        rep = A.report(C, tmp)
        self.assertEqual(rep["exclusions"], [])
        self.assertEqual(rep["verdict"], "not scorable")


class RoundFour(unittest.TestCase):
    """The counterexamples of the third adversarial review of #704."""

    def session(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp)
        return tmp

    def test_a_first_content_before_the_send_is_not_scorable(self):
        tmp = self.session()
        rows = read_rows(f"{tmp}/pilot/rung-02/raw.jsonl")
        # Row 101 is completed in this fixture; every 50th row of the 4 req/s rung times out.
        self.assertEqual(rows[101]["disposition"], "completed")
        c = rows[101]["clock"]
        c["firstContentNanos"] = c["sendNanos"] - fixtures.MS
        write_rows(f"{tmp}/pilot/rung-02/raw.jsonl", rows)
        rep = A.report(C, tmp)
        self.assertTrue(any("row 101" in n and "order" in n for n in rep["not_scorable"]), rep["not_scorable"])
        self.assertEqual(cli("rung", CONTRACT, f"{tmp}/pilot/rung-02").returncode, 2)

    def test_a_duplicated_trace_row_is_x4(self):
        tmp = self.session()
        with open(f"{tmp}/cycle/trace.jsonl") as f:
            first = f.readline()
        with open(f"{tmp}/cycle/trace.jsonl", "a") as f:
            f.write(first)
        self.assertTrue(any(e.startswith("X4") and "cycle" in e for e in A.report(C, tmp)["exclusions"]))

    def test_rows_without_their_meta_are_x4(self):
        tmp = self.session()
        os.remove(f"{tmp}/cycle/meta.json")
        rep = A.report(C, tmp)
        self.assertTrue(any(e.startswith("X4") and "cycle" in e and "meta.json" in e for e in rep["exclusions"]), rep["exclusions"])

    def test_a_rescore_without_the_outcome_is_not_included(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(f"{tmp}/run/results")
        p = cli("rescore", CONTRACT, f"{tmp}/run/results", f"{tmp}/out")
        self.assertEqual(p.returncode, 2, p.stdout[-300:])
        with open(f"{tmp}/out/report.json") as f:
            self.assertEqual(json.load(f)["verdict"], "not scorable")

    def test_a_cycle_not_at_the_plans_rates_is_not_scored(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, cycle_kw={"sat": 2})
        rep = A.report(C, tmp)
        self.assertFalse(rep["plan_check"]["cycle_matches_plan"])
        self.assertEqual(rep["verdict"], "not scorable")
        self.assertNotIn("saturation held", A.render(rep))

    def test_a_stage_recorded_under_another_contract_seed_or_timeout_is_not_scored(self):
        for field, value in (("contract", "other-v9"), ("seed", 0), ("timeoutS", 1)):
            tmp = self.session()
            with open(f"{tmp}/cycle/meta.json") as f:
                meta = json.load(f)
            meta[field] = value
            with open(f"{tmp}/cycle/meta.json", "w") as f:
                json.dump(meta, f)
            rep = A.report(C, tmp)
            with self.subTest(field=field):
                self.assertTrue(any(m.startswith("cycle:") and field in m for m in rep["declared_mismatches"]), rep["declared_mismatches"])
                self.assertEqual(cli("cycle", CONTRACT, f"{tmp}/cycle").returncode, 2)

    def test_the_cycle_command_checks_stage_lengths_and_renamed_stages_do_not_crash(self):
        tmp = self.session()
        with open(f"{tmp}/cycle/meta.json") as f:
            meta = json.load(f)
        meta["segments"][3]["endMs"] = 870_000
        with open(f"{tmp}/cycle/meta.json", "w") as f:
            json.dump(meta, f)
        p = cli("cycle", CONTRACT, f"{tmp}/cycle")
        self.assertEqual(p.returncode, 2, p.stdout[-200:])
        self.assertIn("recovery spans", p.stderr)
        tmp = self.session()
        for name in ("raw.jsonl", "trace.jsonl"):
            rows = read_rows(f"{tmp}/cycle/{name}")
            for r in rows:
                r["tenant"] = r["tenant"].upper()
            write_rows(f"{tmp}/cycle/{name}", rows)
        with open(f"{tmp}/cycle/meta.json") as f:
            meta = json.load(f)
        for s in meta["segments"]:
            s["name"] = s["name"].upper()
        with open(f"{tmp}/cycle/meta.json", "w") as f:
            json.dump(meta, f)
        rep = A.report(C, tmp)
        self.assertTrue(any(m.startswith("cycle:") for m in rep["declared_mismatches"]))

    def test_a_probe_is_x3_only_for_a_recorded_contract_break(self):
        tmp = tempfile.mkdtemp()
        fixtures.results_dir(tmp, probes=[probe(False), probe(True)])
        self.assertEqual([e for e in A.report(C, tmp)["exclusions"] if e.startswith("X3")], [])
        backwards = dict(probe(True), sentMs=2_000.0, endMs=1_000.0, returnedMs=1_000.0)
        self.assertEqual(A.restart_from_probes([backwards], C), ("not serving within 240 s", None))

    def test_the_stop_status_is_an_input(self):
        tmp = self.session()
        open(f"{tmp}/status.txt", "w").close()
        self.assertIn("status.txt", A.input_files(tmp))

    def test_a_stored_verdict_is_compared_on_its_numbers(self):
        tmp = self.session()
        store_pilot(tmp)
        with open(f"{tmp}/pilot/rung-01.verdict.json") as f:
            v = json.load(f)
        v["ttft"]["p99"] = 999999
        with open(f"{tmp}/pilot/rung-01.verdict.json", "w") as f:
            json.dump(v, f)
        self.assertEqual(A.report(C, tmp)["plan_check"]["stored_verdicts_differ"], ["rung-01"])


class CommittedRescore(unittest.TestCase):
    """The committed S2 and S3 rescore is what this scorer gives on the committed raw rows, so an edit to either is caught."""

    def test_s2_and_s3(self):
        root = os.path.join(HERE, "..")
        for s in ("s2", "s3"):
            with self.subTest(session=s):
                with open(os.path.join(root, "rescore", s, "report.json")) as f:
                    committed = json.load(f)
                rep = json.loads(json.dumps(A.report(C, os.path.join(root, "runs", s, "run", "results"), outcome=os.path.join(root, "runs", s, "outcome.txt"))))
                prov = committed.pop("provenance")
                self.assertEqual(rep, committed)
                with open(os.path.join(root, "rescore", s, "report.txt")) as f:
                    self.assertEqual(f.read(), A.render(dict(committed, provenance=prov)) + "\n")
                with open(os.path.join(root, "kit", "analysis.py"), "rb") as f:
                    import hashlib

                    self.assertEqual(prov["scorer_sha256"], hashlib.sha256(f.read()).hexdigest(), "regenerate rescore/ with this scorer")
                # The published input hashes are the bytes the rescore read, every file of them and no other.
                results = os.path.join(root, "runs", s, "run", "results")
                self.assertEqual(sorted(prov["inputs"]), A.input_files(results))
                for p, digest in prov["inputs"].items():
                    self.assertEqual(digest, A.sha256_file(os.path.join(results, p)), p)
                for p, digest in prov["original_reports"].items():
                    self.assertEqual(digest, A.sha256_file(os.path.join(results, p)), p)
                self.assertEqual(prov["contract_sha256"], A.sha256_file(CONTRACT))
                with open(os.path.join(root, "runs", s, "run", "results", "report.json")) as f:
                    stored = json.load(f)
                with open(os.path.join(root, "rescore", s, "original-reproduced.json")) as f:
                    self.assertEqual(json.load(f), stored)
                with open(os.path.join(root, "runs", s, "run", "results", "report.txt")) as f, \
                        open(os.path.join(root, "rescore", s, "original-reproduced.txt")) as g:
                    self.assertEqual(f.read(), g.read())


def before_results(before):
    return {k[len("run/results/"):]: v for k, v in before.items() if k.startswith("run/results/")}


class Evidence(unittest.TestCase):
    """The v1 contract and the scorer each session ran are the bytes the session's manifest recorded."""

    def test_deployed_kits_and_original_results_are_unchanged(self):
        runs = os.path.join(HERE, "..", "runs")
        for s in ("s2", "s3"):
            with self.subTest(session=s):
                with open(os.path.join(runs, s, "kit-manifest.sha256")) as f:
                    manifest = dict(reversed(line.split()) for line in f if line.strip())
                deployed = tree_hashes(os.path.join(runs, s, "in", "kit"))
                self.assertEqual({f"./{k}": v for k, v in deployed.items()}, manifest)
                with open(os.path.join(runs, s, "run", "results", "SHA256SUMS")) as f:
                    sums = dict(reversed(line.split()) for line in f if line.strip())
                results = tree_hashes(os.path.join(runs, s, "run", "results"))
                for path, digest in sums.items():
                    self.assertEqual(results[path[2:]], digest, path)
                self.assertEqual(manifest["./contract.json"], tree_hashes(os.path.join(HERE, "..", "kit"))["contract.json"])


class Contract(unittest.TestCase):
    def test_document_and_json_agree_on_every_threshold(self):
        with open(os.path.join(HERE, "..", "CONTRACT.md")) as f:
            md = f.read()
        rows = re.findall(r"^\| `([a-z_]+\.[a-z_0-9]+)` \| ([^|]+) \|$", md, re.M)
        self.assertGreater(len(rows), 30)
        for key, value in rows:
            group, name = key.split(".")
            with self.subTest(key=key):
                self.assertEqual(float(value), float(C[group][name]))

    def test_rehearsal_scale_keeps_every_count(self):
        s = A.scaled(C, 0.1)
        for a, b in ((C["pilot"]["rungs_rps"][0] * C["pilot"]["rung_s"], s["pilot"]["rungs_rps"][0] * s["pilot"]["rung_s"]),
                     (C["cycle"]["low_min_rps"] * C["recovery"]["window_s"], s["cycle"]["low_min_rps"] * s["recovery"]["window_s"])):
            self.assertAlmostEqual(a, b, places=6)
        self.assertEqual(s["metrics"]["min_samples_p99"], C["metrics"]["min_samples_p99"])
        self.assertIsInstance(s["workload"]["request_timeout_s"], int)

    def test_seeds_follow_the_ladder(self):
        p = C["pilot"]
        self.assertEqual(p["rung_seeds"], [6730 + k for k in range(1, len(p["rungs_rps"]) + 1)])


if __name__ == "__main__":
    unittest.main()
