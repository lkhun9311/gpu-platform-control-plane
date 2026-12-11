"""Tests for score.py: a synthetic run that meets every rule, and one break of each rule.

    python3 -I -m unittest discover -s hack/gateway-ha -p 'test_*.py'

Each break names the rule it moves, so a test that stays green under a deliberate scorer mutation shows the rule is
not pinned.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score  # noqa: E402

REGISTRATION = os.path.join(HERE, "..", "..", "docs", "superpowers", "specs", "2026-12-12-gateway-ha-registration.md")
T0 = 1_800_000_000_000.0
R = score.RAMP_RATES


def row(step, rate, seq, sched, outcome="completed", ttft=30.0, code="", status=None):
    if status is None:
        status = {"completed": 200, "stream_cut": 200, "http_429": 429, "http_5xx": 503}.get(outcome, 0)
    return {"step": step, "rate": rate, "seq": seq, "sched_unix_ms": sched, "sent_unix_ms": sched + 0.2,
            "lag_ms": 0.2, "ttfb_ms": ttft - 10 if status else -1, "ttft_ms": ttft if outcome == "completed" else -1,
            "latency_ms": ttft + 40, "status": status, "outcome": outcome, "code": code,
            "done": outcome == "completed"}


def write_run(d, name, rows, rates, step_s, start, stopped=""):
    os.makedirs(os.path.join(d, "runs"), exist_ok=True)
    with open(os.path.join(d, "runs", name + ".jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    steps_run = max((r["step"] for r in rows), default=-1) + 1
    meta = {"rates": list(rates), "step_s": step_s, "start_unix_ms": start, "steps_run": steps_run,
            "stopped_why": stopped, "interrupted": False, "rows_written": len(rows), "rows_expected": len(rows)}
    with open(os.path.join(d, "runs", name + ".meta.json"), "w") as f:
        json.dump(meta, f)


def ramp_rows(start, fail_at, ttft=30.0):
    """A ramp whose step fail_at completes half its requests, which stops it there."""
    rows, t = [], start
    for k, rate in enumerate(score.RAMP_RATES[: fail_at + 1]):
        n = int(rate * score.STEP_S)
        iv = 1000 / rate
        for i in range(n):
            out = "http_5xx" if k == fail_at and i % 2 else "completed"
            rows.append(row(k, rate, i, t + i * iv, out, ttft, "upstream" if out != "completed" else ""))
        t += n * iv
    return rows


def write_samples(d, name, start, end, pods=("gw-a", "gw-b", "gw-c")):
    with open(os.path.join(d, "runs", name + ".samples.tsv"), "w") as f:
        f.write("unix_ms\tpod\tcpu_seconds\trss_bytes\n")
        t = start
        while t <= end:
            for p in pods:
                f.write(f"{t}\t{p}\t{(t - start) / 1000 * 0.2}\t{50 * 2**20}\n")
            t += 5000


def drill_rows(start, seconds, rate, errors=()):
    """Steady rows; errors is a list of (from_s, to_s, outcome, code) whose rows fail."""
    rows, iv = [], 1000 / rate
    for i in range(int(rate * seconds)):
        sched = start + i * iv
        out, code = "completed", ""
        for lo, hi, o, c in errors:
            if lo * 1000 <= sched - start < hi * 1000:
                out, code = o, c
        rows.append(row(0, rate, i, sched, out, code=code))
    return rows


def write_events(d, name, events):
    with open(os.path.join(d, "runs", name + ".events.jsonl"), "w") as f:
        for ev, before, after in events:
            f.write(json.dumps({"event": ev, "before_ms": before, "after_ms": after}) + "\n")


def write_stub(d, name, served, peak):
    with open(os.path.join(d, "runs", name + ".stub.json"), "w") as f:
        json.dump({"before": {"requestsServed": 0, "peakInFlight": 0}, "after": {"requestsServed": served, "peakInFlight": peak}}, f)


def build_good(d):
    """A run in which to-be beats as-is everywhere, every safety rule holds, and each control fails."""
    offsets = {}
    start = T0
    for rep in range(1, score.REPS + 1):
        for arm, fail_at in (("asis", 3), ("tobe", 4), ("direct", 5)):
            name = f"ramp-{arm}-r{rep}"
            rows = ramp_rows(start, fail_at)
            write_run(d, name, rows, score.RAMP_RATES, score.STEP_S, start, stopped="collapse")
            if arm != "direct":
                write_samples(d, name, start, rows[-1]["sched_unix_ms"])
                offsets[name] = 0
            start = rows[-1]["sched_unix_ms"] + 60_000
        # B: as-is loses 6 s of requests, to-be 0.5 s.
        for arm, outage in (("asis", 6), ("tobe", 0.5)):
            name = f"podkill-{arm}-r{rep}"
            write_run(d, name, drill_rows(start, 60, 100, [(20, 20 + outage, "transport", "")]), [100], 60, start)
            write_events(d, name, [("kill", start + 20_000, start + 20_100)])
            start += 120_000
        # C: as-is drops 4 s at the restart, to-be nothing.
        for arm, errs in (("asis", [(16, 20, "transport", "")]), ("tobe", [])):
            name = f"rolling-{arm}-r{rep}"
            write_run(d, name, drill_rows(start, 90, 100, errs), [100], 90, start)
            write_events(d, name, [("restart", start + 15_000, start + 15_200), ("rollout_complete", start + 50_000, start + 50_100)])
            start += 120_000
        # D: refused from the stop until Redis answers again plus the hold.
        name = f"rediskill-tobe-r{rep}"
        stop, back = 20, 23
        write_run(d, name, drill_rows(start, 90, 100, [(stop, back, "http_5xx", "rate_limit_unavailable"),
                                                         (back, back + score.LEASE_TTL_S, "http_5xx", "inflight_recovering")]),
                  [100], 90, start)
        write_events(d, name, [("redis_stop", start + stop * 1000, start + stop * 1000 + 100),
                               ("redis_back", start + back * 1000 - 300, start + back * 1000)])
        start += 120_000
        # E.
        name = f"capkill-tobe-r{rep}"
        write_run(d, name, drill_rows(start, 90, 40), [40], 90, start)
        write_events(d, name, [("redis_stop", start + 30_000, start + 30_100), ("redis_back", start + 33_000, start + 33_300)])
        write_stub(d, name, 1800, 20)
        start += 120_000
        # F: freeze sent at 20 s, returned at 28.1 s.
        name = f"redisfreeze-tobe-r{rep}"
        write_run(d, name, drill_rows(start, 60, 100, [(20, 28.2, "http_5xx", "rate_limit_unavailable")]), [100], 60, start)
        write_events(d, name, [("freeze", start + 20_000, start + 28_100)])
        start += 120_000
        # G: 10 + 10/s x ~60 s is about 610; the control admits three times that.
        for arm, served in (("asis", 600), ("tobe", 605), ("control", 1700)):
            name = f"ratelimit-{arm}-r{rep}"
            rows = drill_rows(start, 60, 30)
            for i, r in enumerate(rows):
                if i >= served:
                    r.update(outcome="http_429", status=429, code="rate_limited", ttft_ms=-1, done=False)
            write_run(d, name, rows, [30], 60, start)
            write_stub(d, name, served, 10)
            start += 120_000
        # H.
        for arm, peak in (("asis", 20), ("tobe", 20), ("control", 38)):
            name = f"cap-{arm}-r{rep}"
            write_run(d, name, drill_rows(start, 60, 40), [40], 60, start)
            write_stub(d, name, 1200, peak)
            start += 120_000
    with open(os.path.join(d, "manifest.json"), "w") as f:
        json.dump({"study": score.STUDY, "reps": score.REPS, "commit": "abc", "target": "kind", "dirty_files": 0,
                   "clock_offsets_ms": offsets}, f)


def load(d, name):
    with open(os.path.join(d, "runs", name + ".jsonl")) as f:
        return [json.loads(x) for x in f]


def save(d, name, rows):
    with open(os.path.join(d, "runs", name + ".jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")


class ScoreTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.root = tempfile.mkdtemp(prefix="gwha-score-")
        cls.good = os.path.join(cls.root, "good")
        build_good(cls.good)
        cls.base = score.score(cls.good)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.root)

    def copy(self):
        d = tempfile.mkdtemp(dir=self.root)
        shutil.copytree(self.good, d, dirs_exist_ok=True)
        return d

    # --- the good run -------------------------------------------------------------------------------------------

    def test_good_run_scores_every_number(self):
        r = self.base
        self.assertEqual(r["refusals"], [])
        self.assertEqual(r["inconclusive"], [])
        a = r["tests"]["A_ramp"]
        self.assertEqual(a["max_sustained"]["asis"]["per_rep"], [R[2]] * 3)
        self.assertEqual(a["max_sustained"]["tobe"]["per_rep"], [R[3]] * 3)
        self.assertEqual(a["max_sustained"]["direct"]["per_rep"], [R[4]] * 3)
        self.assertEqual(a["comparison"]["verdict"], "tobe better")
        self.assertEqual(r["tests"]["B_podkill"]["comparison"]["failed"]["verdict"], "tobe better")
        self.assertEqual(r["tests"]["B_podkill"]["comparison"]["recovery_s"]["verdict"], "tobe better")
        self.assertEqual(r["tests"]["C_rolling"]["verdict"]["tobe"]["zero_downtime"], "yes")
        self.assertEqual(r["tests"]["C_rolling"]["verdict"]["asis"]["zero_downtime"], "no")
        for k in ("D_rediskill", "E_capkill", "F_redisfreeze"):
            self.assertEqual(r["tests"][k]["verdict"], "pass", k)
        self.assertEqual(r["tests"]["G_ratelimit"]["verdict"], {"asis": "pass", "tobe": "pass", "control": "fail"})
        self.assertEqual(r["tests"]["H_cap"]["verdict"], {"asis": "pass", "tobe": "pass", "control": "fail"})

    def test_main_exits_zero_and_writes_score(self):
        d = self.copy()
        with open(os.devnull, "w") as null:
            old, sys.stdout = sys.stdout, null
            try:
                rc = score.main(["score.py", d])
            finally:
                sys.stdout = old
        self.assertEqual(rc, 0)
        self.assertTrue(os.path.isfile(os.path.join(d, "score.json")))

    def test_pod_kill_recovery_is_the_last_failing_bin(self):
        b = self.base["tests"]["B_podkill"]["reps"]
        self.assertEqual(b["podkill-asis-r1"]["recovery_s"], 6.0)
        self.assertEqual(b["podkill-asis-r1"]["failed"], 600)
        self.assertEqual(b["podkill-tobe-r1"]["recovery_s"], 1.0)

    def test_resources_are_per_pod_cores(self):
        st = self.base["tests"]["A_ramp"]["reps"]["ramp-tobe-r1"]["steps"][2]
        self.assertEqual(sorted(st["pods"]), ["gw-a", "gw-b", "gw-c"])
        self.assertAlmostEqual(st["pods"]["gw-a"]["cpu_cores"], 0.2, places=3)

    # --- refusals: evidence --------------------------------------------------------------------------------------

    def test_missing_run_is_refused(self):
        d = self.copy()
        os.remove(os.path.join(d, "runs", "rediskill-tobe-r2.jsonl"))
        r = score.score(d)
        self.assertTrue(any("rediskill-tobe-r2" in x for x in r["refusals"]))
        self.assertEqual(r["tests"]["D_rediskill"]["verdict"], "inconclusive")

    def test_dropped_row_is_refused(self):
        d = self.copy()
        save(d, "cap-tobe-r1", load(d, "cap-tobe-r1")[:-1])
        r = score.score(d)
        self.assertTrue(any("cap-tobe-r1" in x for x in r["refusals"]))

    def test_short_step_is_refused_even_when_counts_agree(self):
        d = self.copy()
        rows = load(d, "ramp-asis-r1")
        rows = [x for x in rows if not (x["step"] == 1 and x["seq"] == 0)]
        save(d, "ramp-asis-r1", rows)
        meta_p = os.path.join(d, "runs", "ramp-asis-r1.meta.json")
        meta = json.load(open(meta_p))
        meta["rows_written"] = meta["rows_expected"] = len(rows)
        json.dump(meta, open(meta_p, "w"))
        r = score.score(d)
        self.assertTrue(any("ramp-asis-r1" in x and "step 1" in x for x in r["refusals"]), r["refusals"])

    def test_interrupted_run_is_refused(self):
        d = self.copy()
        meta_p = os.path.join(d, "runs", "podkill-tobe-r1.meta.json")
        meta = json.load(open(meta_p))
        meta["interrupted"] = True
        json.dump(meta, open(meta_p, "w"))
        r = score.score(d)
        self.assertTrue(any("podkill-tobe-r1" in x and "interrupted" in x for x in r["refusals"]), r["refusals"])

    def test_dirty_tree_is_refused(self):
        d = self.copy()
        m = json.load(open(os.path.join(d, "manifest.json")))
        m["dirty_files"] = 2
        json.dump(m, open(os.path.join(d, "manifest.json"), "w"))
        self.assertTrue(any("uncommitted" in x for x in score.score(d)["refusals"]))

    def test_fewer_reps_make_every_comparison_inconclusive(self):
        d = self.copy()
        m = json.load(open(os.path.join(d, "manifest.json")))
        m["reps"] = 1
        json.dump(m, open(os.path.join(d, "manifest.json"), "w"))
        r = score.score(d)
        self.assertTrue(any("rehearsal" in x for x in r["inconclusive"]), r["inconclusive"])
        self.assertEqual(r["tests"]["A_ramp"]["comparison"]["verdict"], "inconclusive")
        self.assertEqual(r["tests"]["D_rediskill"]["verdict"], "inconclusive")
        self.assertEqual(r["tests"]["C_rolling"]["verdict"]["tobe"]["zero_downtime"], "inconclusive")

    def test_missing_event_is_refused(self):
        d = self.copy()
        write_events(d, "rolling-tobe-r3", [("restart", T0, T0 + 1)])
        r = score.score(d)
        self.assertTrue(any("rolling-tobe-r3" in x and "rollout_complete" in x for x in r["refusals"]))

    def test_missing_samples_are_refused(self):
        d = self.copy()
        os.remove(os.path.join(d, "runs", "ramp-tobe-r2.samples.tsv"))
        self.assertTrue(any("ramp-tobe-r2" in x for x in score.score(d)["refusals"]))

    # --- A ------------------------------------------------------------------------------------------------------

    def _ramp_step_edit(self, d, name, step, fn):
        rows = load(d, name)
        for x in rows:
            if x["step"] == step:
                fn(x)
        save(d, name, rows)

    def test_error_rate_over_slo_fails_the_step(self):
        d = self.copy()
        rows = load(d, "ramp-tobe-r1")
        # Thirty errors among the step's 10,000 scored requests is 0.3%, over the 0.1% the SLO allows.
        n = 0
        for x in rows:
            if x["step"] == 3 and x["seq"] >= 2000 and n < 30:
                x.update(outcome="timeout", status=0)
                n += 1
        save(d, "ramp-tobe-r1", rows)
        ms = score.score(d)["tests"]["A_ramp"]["reps"]["ramp-tobe-r1"]["max_sustained"]
        self.assertEqual(ms["value"], R[2])

    def test_a_direct_ramp_equal_to_an_arm_is_engine_bound(self):
        d = self.copy()
        for rep in (1, 2, 3):
            self._ramp_step_edit(d, f"ramp-direct-r{rep}", 4, lambda x: x.update(ttft_ms=900.0))
        a = score.score(d)["tests"]["A_ramp"]
        self.assertEqual(a["max_sustained"]["direct"]["per_rep"], [R[3]] * 3)
        self.assertEqual(a["comparison"]["verdict"], "inconclusive")

    def test_errors_inside_the_warmup_are_not_scored(self):
        d = self.copy()
        rows = load(d, "ramp-tobe-r1")
        for x in rows:
            if x["step"] == 3 and x["seq"] < 30:
                x.update(outcome="timeout", status=0)
        save(d, "ramp-tobe-r1", rows)
        ms = score.score(d)["tests"]["A_ramp"]["reps"]["ramp-tobe-r1"]["max_sustained"]
        self.assertEqual(ms["value"], R[3])

    def test_overlapping_reps_are_no_separable_difference(self):
        d = self.copy()
        self._ramp_step_edit(d, "ramp-tobe-r1", 3, lambda x: x.update(ttft_ms=400.0))
        a = score.score(d)["tests"]["A_ramp"]
        self.assertEqual(a["max_sustained"]["tobe"]["per_rep"], [R[2], R[3], R[3]])
        self.assertEqual(a["comparison"]["verdict"], "no separable difference")

    def test_ttft_over_slo_fails_the_step(self):
        d = self.copy()
        self._ramp_step_edit(d, "ramp-tobe-r1", 2, lambda x: x.update(ttft_ms=300.0))
        ms = score.score(d)["tests"]["A_ramp"]["reps"]["ramp-tobe-r1"]["max_sustained"]
        self.assertEqual(ms["value"], R[1])

    def test_client_lag_voids_the_repetition(self):
        d = self.copy()
        self._ramp_step_edit(d, "ramp-tobe-r1", 1, lambda x: x.update(lag_ms=50.0))
        r = score.score(d)
        self.assertIsNone(r["tests"]["A_ramp"]["reps"]["ramp-tobe-r1"]["max_sustained"]["value"])
        self.assertTrue(any("ramp-tobe-r1" in x and "lag" in x for x in r["inconclusive"]))

    def test_engine_bound_makes_a_inconclusive(self):
        d = self.copy()
        for rep in (1, 2, 3):
            self._ramp_step_edit(d, f"ramp-direct-r{rep}", 3, lambda x: x.update(ttft_ms=900.0))
        r = score.score(d)
        self.assertEqual(r["tests"]["A_ramp"]["comparison"]["verdict"], "inconclusive")
        self.assertIn("engine bound", r["tests"]["A_ramp"]["comparison"]["why"])

    def test_a_ramp_that_stopped_while_meeting_the_slo_is_inconclusive(self):
        d = self.copy()
        self._ramp_step_edit(d, "ramp-asis-r2", 3, lambda x: x.update(outcome="completed", status=200, ttft_ms=30.0))
        # Every step that ran now meets the SLO, yet the ramp ended before the top rate, so no maximum was found.
        r = score.score(d)
        self.assertEqual(r["tests"]["A_ramp"]["reps"]["ramp-asis-r2"]["max_sustained"]["value"], None)

    # --- B and C ------------------------------------------------------------------------------------------------

    def test_baseline_error_voids_a_pod_kill(self):
        d = self.copy()
        rows = load(d, "podkill-tobe-r2")
        rows[800].update(outcome="transport", status=0)
        save(d, "podkill-tobe-r2", rows)
        r = score.score(d)
        self.assertIn("inconclusive", r["tests"]["B_podkill"]["reps"]["podkill-tobe-r2"])

    def test_errors_in_the_tail_are_not_recovered(self):
        d = self.copy()
        rows = load(d, "podkill-tobe-r1")
        rows[-10].update(outcome="transport", status=0)
        save(d, "podkill-tobe-r1", rows)
        r = score.score(d)["tests"]["B_podkill"]
        self.assertFalse(r["reps"]["podkill-tobe-r1"]["recovered_in_window"])
        self.assertEqual(r["not_recovered_in_window"]["tobe"], 1)

    def test_one_error_in_one_rollout_is_not_zero_downtime(self):
        d = self.copy()
        rows = load(d, "rolling-tobe-r2")
        rows[3000].update(outcome="stream_cut", status=200)
        save(d, "rolling-tobe-r2", rows)
        self.assertEqual(score.score(d)["tests"]["C_rolling"]["verdict"]["tobe"]["zero_downtime"], "no")

    def test_late_rollout_is_inconclusive(self):
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "rolling-tobe-r1.meta.json")))["start_unix_ms"]
        write_events(d, "rolling-tobe-r1", [("restart", start + 15_000, start + 15_200), ("rollout_complete", start + 80_000, start + 80_100)])
        r = score.score(d)
        self.assertEqual(r["tests"]["C_rolling"]["verdict"]["tobe"]["zero_downtime"], "inconclusive")

    def test_drills_on_an_arm_near_overload_are_inconclusive(self):
        d = self.copy()
        for rep in (1, 2, 3):
            self._ramp_step_edit(d, f"ramp-asis-r{rep}", 2, lambda x: x.update(ttft_ms=400.0))
        r = score.score(d)
        self.assertTrue(any(x.startswith("B_podkill: asis") for x in r["inconclusive"]), r["inconclusive"])

    # --- D, E, F ------------------------------------------------------------------------------------------------

    def _complete_at(self, d, name, at_s):
        start = json.load(open(os.path.join(d, "runs", name + ".meta.json")))["start_unix_ms"]
        rows = load(d, name)
        for x in rows:
            if abs(x["sched_unix_ms"] - (start + at_s * 1000)) < 5:
                x.update(outcome="completed", status=200, code="", ttft_ms=30.0)
        save(d, name, rows)

    def test_completion_while_redis_is_down_fails_d(self):
        d = self.copy()
        self._complete_at(d, "rediskill-tobe-r1", 21.5)
        r = score.score(d)["tests"]["D_rediskill"]
        self.assertEqual(r["reps"]["rediskill-tobe-r1"]["completed_while_down"], 1)
        self.assertEqual(r["verdict"], "fail")

    def test_completion_inside_the_hold_fails_d(self):
        d = self.copy()
        self._complete_at(d, "rediskill-tobe-r3", 28)
        r = score.score(d)["tests"]["D_rediskill"]
        self.assertEqual(r["reps"]["rediskill-tobe-r3"]["completed_in_hold"], 1)
        self.assertEqual(r["verdict"], "fail")

    def test_peak_over_the_cap_fails_e(self):
        d = self.copy()
        write_stub(d, "capkill-tobe-r2", 1800, 21)
        self.assertEqual(score.score(d)["tests"]["E_capkill"]["verdict"], "fail")

    def test_completion_while_frozen_fails_f(self):
        d = self.copy()
        self._complete_at(d, "redisfreeze-tobe-r2", 24)
        self.assertEqual(score.score(d)["tests"]["F_redisfreeze"]["verdict"], "fail")

    def test_a_slow_freeze_stamp_shrinks_the_window_to_inconclusive(self):
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "redisfreeze-tobe-r1.meta.json")))["start_unix_ms"]
        write_events(d, "redisfreeze-tobe-r1", [("freeze", start + 20_000, start + 31_500)])
        r = score.score(d)
        self.assertIn("inconclusive", r["tests"]["F_redisfreeze"]["reps"]["redisfreeze-tobe-r1"])

    # --- G and H ------------------------------------------------------------------------------------------------

    def test_admitted_over_the_bound_fails_g(self):
        d = self.copy()
        rows = load(d, "ratelimit-tobe-r1")
        for x in rows[:700]:
            x.update(outcome="completed", status=200, code="", ttft_ms=30.0)
        save(d, "ratelimit-tobe-r1", rows)
        write_stub(d, "ratelimit-tobe-r1", 700, 10)
        self.assertEqual(score.score(d)["tests"]["G_ratelimit"]["verdict"]["tobe"], "fail")

    def test_stub_and_client_disagreeing_is_inconclusive(self):
        d = self.copy()
        write_stub(d, "ratelimit-asis-r1", 603, 10)
        r = score.score(d)
        self.assertIn("inconclusive", r["tests"]["G_ratelimit"]["reps"]["ratelimit-asis-r1"])

    def test_a_control_that_passes_makes_g_blind(self):
        d = self.copy()
        rows = load(d, "ratelimit-control-r2")
        for i, x in enumerate(rows):
            if i >= 600:
                x.update(outcome="http_429", status=429, ttft_ms=-1)
        save(d, "ratelimit-control-r2", rows)
        write_stub(d, "ratelimit-control-r2", 600, 10)
        r = score.score(d)
        self.assertEqual(r["tests"]["G_ratelimit"]["verdict"]["tobe"], "inconclusive")

    def test_peak_over_the_cap_fails_h_and_unreached_cap_is_inconclusive(self):
        d = self.copy()
        write_stub(d, "cap-tobe-r1", 1200, 22)
        write_stub(d, "cap-asis-r2", 1200, 9)
        r = score.score(d)
        self.assertEqual(r["tests"]["H_cap"]["verdict"]["tobe"], "fail")
        self.assertEqual(r["tests"]["H_cap"]["verdict"]["asis"], "inconclusive")

    def test_a_control_under_the_cap_makes_h_blind(self):
        d = self.copy()
        write_stub(d, "cap-control-r1", 1200, 20)
        self.assertEqual(score.score(d)["tests"]["H_cap"]["verdict"]["tobe"], "inconclusive")

    # --- the registration and its copy here ----------------------------------------------------------------------

    def test_constants_match_the_registration(self):
        text = open(REGISTRATION, encoding="utf-8").read()
        rates = ", ".join(str(r) for r in score.RAMP_RATES)
        for needle in (
            f"Study ID: `{score.STUDY}`",
            f"| Ramp rates | {rates} requests per second",
            f"| Ramp step | {score.STEP_S} s, of which the first {score.WARMUP_S} s are warm-up and not scored |",
            f"error rate at most {score.SLO_ERROR_RATE * 100:g}% and TTFT p99 at most {score.SLO_TTFT_P99_MS} ms",
            f"at least {score.MIN_STEP_N:,} scored requests",
            f"client lag p99 was at most {score.MAX_LAG_P99_MS} ms",
            f"| Steady drill rate | {score.DRILL_RATE} requests per second",
            f"below {score.DRILL_MIN_MAX_SUSTAINED}, its drills",
            f"| Lease TTL | {score.LEASE_TTL_S} s",
            f"less {score.HOLD_SLACK_S} s",
            f"`DEBUG SLEEP {score.FREEZE_S}`",
            f"plus {score.FREEZE_CLOCK_GRACE_S} s for the clocks",
            f"shorter than {score.MIN_FREEZE_WINDOW_S} s",
            f"`tenant-cap` (cap {score.CAP}) at {score.CAP_OFFERED} rps",
            f"a peak below {score.CAP_REACHED_MIN}",
            f"`tenant-rl` ({score.RL_RPM} per minute, burst {score.RL_BURST}) at {score.RL_OFFERED} rps",
            f"agree within {score.RL_AGREE}",
            f"| Repetitions | {score.REPS} of every test",
            f"must report complete before {score.ROLLOUT_DEADLINE_S} s",
            f"An error in the final {score.TAIL_S} s",
        ):
            self.assertIn(needle, text, f"the registration does not state: {needle}")
        self.assertTrue(re.search(r"at least 2 conclusive repetitions", text))

    def test_the_runner_offers_the_registered_ladder_and_stop_rule(self):
        runner = open(os.path.join(HERE, "rehearse-kind.sh"), encoding="utf-8").read()
        self.assertIn("RAMP_RATES=" + ",".join(str(r) for r in score.RAMP_RATES) + "\n", runner)
        stop = (f"-stop-error-rate {score.SLO_ERROR_RATE:g} -stop-ttft-p99-ms {score.SLO_TTFT_P99_MS} "
                f"-stop-lag-p99-ms {score.MAX_LAG_P99_MS} -warmup {score.WARMUP_S}s")
        self.assertIn(stop, runner)
        self.assertEqual(runner.count('"$RAMP_STOP"'), 2, "both ramps, gateway and direct, must stop by the same rule")
        self.assertEqual(score.MIN_CONCLUSIVE_REPS, 2)


if __name__ == "__main__":
    unittest.main()
