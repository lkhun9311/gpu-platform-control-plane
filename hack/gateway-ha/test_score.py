"""Tests for score.py: a synthetic run that meets every rule, and one break of each rule.

    python3 -I -m unittest discover -s hack/gateway-ha -p 'test_*.py'

Each break names the rule it moves, so a test that stays green under a deliberate scorer mutation shows the rule is
not pinned.
"""

from __future__ import annotations

import json
import math
import os
import re
import shutil
import subprocess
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
    write_gate(d, name, True)


GATE_PODS = {"gw-a": {"restarts": 0, "ready": True, "last_reason": None},
             "gw-b": {"restarts": 0, "ready": True, "last_reason": None},
             "gw-c": {"restarts": 0, "ready": True, "last_reason": None}}


def write_gate(d, name, ok, pods=None):
    gate = {"ok": ok, "attempts": [{"pods_ok": ok, "probe_n": 100, "probe_errors": 0 if ok else 100}],
            "pods": GATE_PODS if pods is None else pods}
    with open(os.path.join(d, "runs", name + ".gate.json"), "w") as f:
        json.dump(gate, f)


def write_pods_after(d, name, pods=None):
    with open(os.path.join(d, "runs", name + ".pods-after.json"), "w") as f:
        json.dump({"pods": GATE_PODS if pods is None else pods}, f)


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


def write_events(d, name, events, ok=True):
    with open(os.path.join(d, "runs", name + ".events.jsonl"), "w") as f:
        for ev, before, after in events:
            f.write(json.dumps({"event": ev, "before_ms": before, "after_ms": after, "ok": ok, "detail": ""}) + "\n")


def write_gw_metrics(d, name, tenant, per_pod):
    """Each replica's request counter for the tenant, zero before the run and per_pod[pod] after it."""
    key = f'gpuaas_gateway_requests_total{{code="200",model="stubcap",tenant="{tenant}"}}'
    other = 'gpuaas_gateway_requests_total{code="200",model="stub",tenant="tenant-load"}'
    m = {"before": {p: {key: 0, other: 500} for p in per_pod},
         "after": {p: {key: n, other: 900} for p, n in per_pod.items()}}
    with open(os.path.join(d, "runs", name + ".gw-metrics.json"), "w") as f:
        json.dump(m, f)


def spread(arm, n):
    pods = ["gw-a"] if arm == "asis" else ["gw-a", "gw-b", "gw-c"]
    return {p: n // len(pods) for p in pods}


def paced_ratelimit_rows(start):
    """Thirty requests a second for 60 s, admitted as a 10-token bucket filled at 10 a second would admit them."""
    rows = drill_rows(start, 60, 30)
    for i, r in enumerate(rows):
        if not (i < score.RL_BURST or i % 3 == 0):
            r.update(outcome="http_429", status=429, code="rate_limited", ttft_ms=-1, done=False)
    return rows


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
                write_pods_after(d, name)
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
        # D: the rate-limit tenant is refused while Redis is down; the cap tenant then also through the hold.
        stop, back = 20, 23
        for test, errs in (
                ("rediskill", [(stop, back, "http_5xx", "rate_limit_unavailable")]),
                ("rediskillcap", [(stop, back, "http_5xx", "inflight_unavailable"),
                                  (back, back + score.LEASE_TTL_S, "http_5xx", "inflight_recovering")])):
            name = f"{test}-tobe-r{rep}"
            write_run(d, name, drill_rows(start, 90, 100, errs), [100], 90, start)
            write_events(d, name, [("redis_stop", start + stop * 1000, start + stop * 1000 + 100),
                                   ("redis_back", start + back * 1000 - 300, start + back * 1000)])
            start += 120_000
        # E: 15 s streams at the cap, one admitted every 0.75 s, the rest refused by it.
        name = f"capkill-tobe-r{rep}"
        rows = drill_rows(start, 90, 40)
        for i, r in enumerate(rows):
            if i % 30:
                r.update(outcome="http_429", status=429, code="inflight_limited", ttft_ms=-1, done=False)
            else:
                r.update(latency_ms=15_000.0)
        write_run(d, name, rows, [40], 90, start)
        write_events(d, name, [("redis_stop", start + 30_000, start + 30_100), ("redis_back", start + 33_000, start + 33_300)])
        write_stub(d, name, sum(r["outcome"] == "completed" for r in rows), 20)
        start += 120_000
        # F: freeze sent at 20 s, returned at 28.1 s, on each gate.
        for test, code in (("redisfreeze", "rate_limit_unavailable"), ("redisfreezecap", "inflight_unavailable")):
            name = f"{test}-tobe-r{rep}"
            write_run(d, name, drill_rows(start, 60, 100, [(20, 28.2, "http_5xx", code)]), [100], 60, start)
            write_events(d, name, [("freeze", start + 20_000, start + 28_100)])
            start += 120_000
        # G: the gateways admit as the bucket allows; the control admits everything.
        for arm in ("asis", "tobe", "control"):
            name = f"ratelimit-{arm}-r{rep}"
            rows = drill_rows(start, 60, 30) if arm == "control" else paced_ratelimit_rows(start)
            write_run(d, name, rows, [30], 60, start)
            write_stub(d, name, sum(r["outcome"] == "completed" for r in rows), 10)
            write_gw_metrics(d, name, "tenant-rl", spread(arm, len(rows)))
            start += 120_000
        # H: half of the requests are refused by the cap.
        for arm, peak in (("asis", 20), ("tobe", 20), ("control", 38)):
            name = f"cap-{arm}-r{rep}"
            rows = drill_rows(start, 60, 40)
            for i, r in enumerate(rows):
                if i % 2:
                    r.update(outcome="http_429", status=429, code="inflight_limited", ttft_ms=-1, done=False)
            write_run(d, name, rows, [40], 60, start)
            write_stub(d, name, sum(r["outcome"] == "completed" for r in rows), peak)
            write_gw_metrics(d, name, "tenant-cap", spread(arm, len(rows)))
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

    def test_a_run_without_a_passed_health_gate_is_refused(self):
        d = self.copy()
        os.remove(os.path.join(d, "runs", "podkill-asis-r1.gate.json"))
        write_gate(d, "rolling-tobe-r2", False)
        r = score.score(d)
        self.assertTrue(any("podkill-asis-r1" in x and "no health gate" in x for x in r["refusals"]), r["refusals"])
        self.assertTrue(any("rolling-tobe-r2" in x and "failed its health gate" in x for x in r["refusals"]), r["refusals"])

    def test_gateway_restarts_during_a_ramp_are_reported(self):
        d = self.copy()
        after = dict(GATE_PODS, **{"gw-a": {"restarts": 1, "ready": True, "last_reason": "OOMKilled"}})
        write_pods_after(d, "ramp-asis-r1", after)
        rr = score.score(d)["tests"]["A_ramp"]["reps"]
        self.assertEqual(rr["ramp-asis-r1"]["gateway_restarts"]["gw-a"], {"restarts": 1, "last_reason": "OOMKilled"})
        self.assertEqual(rr["ramp-asis-r2"]["gateway_restarts"]["gw-a"]["restarts"], 0)

    def test_restarts_are_counted_from_the_gate_not_from_zero(self):
        d = self.copy()
        write_gate(d, "ramp-tobe-r2", True, dict(GATE_PODS, **{"gw-b": {"restarts": 2, "ready": True, "last_reason": "Error"}}))
        write_pods_after(d, "ramp-tobe-r2", dict(GATE_PODS, **{"gw-b": {"restarts": 2, "ready": True, "last_reason": "Error"}}))
        rr = score.score(d)["tests"]["A_ramp"]["reps"]["ramp-tobe-r2"]
        self.assertEqual(rr["gateway_restarts"]["gw-b"]["restarts"], 0)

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

    def test_a_drill_shorter_than_registered_is_refused(self):
        # Counterexample 12: a consistent 10 s run whose restart lands after the load has ended.
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "rolling-tobe-r1.meta.json")))["start_unix_ms"]
        write_run(d, "rolling-tobe-r1", drill_rows(start, 10, 100), [100], 10, start)
        r = score.score(d)
        self.assertTrue(any("rolling-tobe-r1" in x and "registered 90 s" in x for x in r["refusals"]), r["refusals"])

    def test_an_event_too_late_for_the_load_is_refused(self):
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "podkill-tobe-r2.meta.json")))["start_unix_ms"]
        write_events(d, "podkill-tobe-r2", [("kill", start + 45_000, start + 45_100)])
        r = score.score(d)
        self.assertTrue(any("podkill-tobe-r2" in x and "after the event" in x for x in r["refusals"]), r["refusals"])

    def test_a_failed_injection_is_refused(self):
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "redisfreeze-tobe-r3.meta.json")))["start_unix_ms"]
        write_events(d, "redisfreeze-tobe-r3", [("freeze", start + 20_000, start + 28_100)], ok=False)
        r = score.score(d)
        self.assertTrue(any("redisfreeze-tobe-r3" in x and "taken effect" in x for x in r["refusals"]), r["refusals"])

    def test_rows_sharing_a_slot_are_refused(self):
        d = self.copy()
        rows = load(d, "podkill-asis-r3")
        rows[5]["seq"] = rows[4]["seq"]
        save(d, "podkill-asis-r3", rows)
        r = score.score(d)
        self.assertTrue(any("podkill-asis-r3" in x and "slot" in x for x in r["refusals"]), r["refusals"])

    def test_a_restart_across_the_warmup_boundary_has_no_resource_figure(self):
        # Counterexample 9: the sample before the fall is in the warm-up, so filtering first would hide the restart.
        d = self.copy()
        rows = load(d, "ramp-asis-r1")
        lo = min(x["sched_unix_ms"] for x in rows if x["step"] == 2)
        start, end = rows[0]["sched_unix_ms"], rows[-1]["sched_unix_ms"]
        with open(os.path.join(d, "runs", "ramp-asis-r1.samples.tsv"), "w") as f:
            f.write("unix_ms\tpod\tcpu_seconds\trss_bytes\n")
            t = start
            while t <= end:
                for p in ("gw-a", "gw-b", "gw-c"):
                    cpu = (t - start) / 1000 * 0.2
                    if p == "gw-a" and t > lo + 3000:
                        cpu = (t - lo - 3000) / 1000 * 0.2 + 0.01
                    f.write(f"{t}\t{p}\t{cpu}\t{50 * 2**20}\n")
                t += 2500
        rr = score.score(d)["tests"]["A_ramp"]["reps"]["ramp-asis-r1"]
        self.assertEqual([x["pod"] for x in rr["process_restarts"]], ["gw-a"])
        st = rr["steps"][2]
        self.assertIsNone(st["pods"]["gw-a"]["cpu_cores"])
        self.assertIn("restart", st["pods"]["gw-a"]["note"])
        self.assertIsNotNone(st["pods"]["gw-b"]["cpu_cores"])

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

    def test_a_direct_ramp_equal_to_to_be_still_shows_to_be_above_as_is(self):
        d = self.copy()
        for rep in (1, 2, 3):
            self._ramp_step_edit(d, f"ramp-direct-r{rep}", 4, lambda x: x.update(ttft_ms=900.0))
        a = score.score(d)["tests"]["A_ramp"]
        self.assertEqual(a["max_sustained"]["direct"]["per_rep"], [R[3]] * 3)
        # To-be's figure is then only a lower bound, which is still above every as-is ceiling.
        self.assertEqual(a["comparison"]["verdict"], "tobe better")
        self.assertTrue(any("bound by the stub" in n for n in a["comparison"]["notes"]))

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

    # The eligibility rule must reach every drill verdict it voids, E included, not only the list of reasons.
    # Mutation that turns this red: append the reason to the list without making the verdicts inconclusive.
    def test_an_ineligible_arm_makes_every_drill_verdict_inconclusive(self):
        d = self.copy()
        for rep in (1, 2, 3):
            self._ramp_step_edit(d, f"ramp-tobe-r{rep}", 2, lambda x: x.update(ttft_ms=400.0))
        r = score.score(d)
        t = r["tests"]
        self.assertEqual(t["B_podkill"]["comparison"]["failed"]["verdict"], "inconclusive")
        self.assertEqual(t["B_podkill"]["comparison"]["recovery_s"]["verdict"], "inconclusive")
        self.assertEqual(t["C_rolling"]["verdict"]["tobe"]["zero_downtime"], "inconclusive")
        for k in ("D_rediskill", "E_capkill", "F_redisfreeze"):
            self.assertEqual(t[k]["verdict"], "inconclusive", k)
            self.assertTrue(any(x.startswith(k + ": tobe") for x in r["inconclusive"]), (k, r["inconclusive"]))

    # A rerun of drills alone takes its eligibility from the scored run named for it, and says so.
    # Mutations that turn this red: ignore --ramp-score, or accept one whose ramp was not conclusive.
    def test_a_drill_only_rerun_takes_eligibility_from_the_named_ramp(self):
        d = self.copy()
        for f in os.listdir(os.path.join(d, "runs")):
            if f.startswith("ramp-"):
                os.remove(os.path.join(d, "runs", f))
        alone = score.score(d)
        self.assertEqual(alone["tests"]["D_rediskill"]["verdict"], "inconclusive")
        ramp = os.path.join(self.root, "ramp-score.json")
        with open(ramp, "w") as f:
            json.dump(self.base, f)
        borrowed = score.score(d, ramp)
        self.assertEqual(borrowed["tests"]["D_rediskill"]["verdict"], "pass")
        self.assertEqual(borrowed["drill_eligibility_from"]["medians"]["tobe"], R[3])
        self.assertFalse(any(x.startswith("D_rediskill") for x in borrowed["inconclusive"]), borrowed["inconclusive"])
        bad = dict(self.base, refusals=["ramp-asis-r1: missing ramp-asis-r1.jsonl"])
        with open(ramp, "w") as f:
            json.dump(bad, f)
        with self.assertRaises(score.Refused):
            score.score(d, ramp)

    # A source refused as a whole run cannot lend its ramp, while one whose drills had findings of their own can.
    # Mutation that turns this red: reject only ramp findings, as the first version did, or reject every finding.
    def test_a_ramp_source_with_a_run_wide_refusal_is_refused(self):
        d = self.copy()
        ramp = os.path.join(self.root, "ramp-score-wide.json")
        for extra, ok in ((["the run records 2 uncommitted change(s) under cmd/"], False),
                          (["podkill-asis-r1: missing podkill-asis-r1.jsonl"], True),
                          (["rediskillcap-tobe-r2: missing rediskillcap-tobe-r2.events.jsonl"], True)):
            with open(ramp, "w") as f:
                json.dump(dict(self.base, refusals=extra), f)
            if ok:
                self.assertEqual(score.score(d, ramp)["drill_eligibility_from"]["medians"]["tobe"], R[3], extra)
            else:
                with self.assertRaises(score.Refused, msg=extra):
                    score.score(d, ramp)
        with open(ramp, "w") as f:
            json.dump(dict(self.base, inconclusive=["2 repetition(s), under the registered 3: a rehearsal"]), f)
        with self.assertRaises(score.Refused):
            score.score(d, ramp)

    # Mutation that turns this red: rank the arms on the repetitions that did recover and drop the rest.
    def test_an_unrecovered_pod_kill_makes_the_comparison_inconclusive_and_reaches_the_exit(self):
        d = self.copy()
        rows = load(d, "podkill-tobe-r1")
        rows[-10].update(outcome="transport", status=0)
        save(d, "podkill-tobe-r1", rows)
        r = score.score(d)
        for metric in ("failed", "recovery_s"):
            self.assertEqual(r["tests"]["B_podkill"]["comparison"][metric]["verdict"], "inconclusive", metric)
        self.assertTrue(any(x.startswith("B_podkill: repetitions not recovered") for x in r["inconclusive"]))
        with open(os.devnull, "w") as null:
            old, sys.stdout = sys.stdout, null
            try:
                rc = score.main(["score.py", d])
            finally:
                sys.stdout = old
        self.assertEqual(rc, 1)

    # Mutation that turns this red: score participation from whatever replicas each snapshot happens to hold.
    def test_incomplete_replica_snapshots_are_refused(self):
        d = self.copy()
        m = json.load(open(os.path.join(d, "runs", "cap-tobe-r1.gw-metrics.json")))
        del m["before"]["gw-c"]
        with open(os.path.join(d, "runs", "cap-tobe-r1.gw-metrics.json"), "w") as f:
            json.dump(m, f)
        m = json.load(open(os.path.join(d, "runs", "ratelimit-tobe-r2.gw-metrics.json")))
        m["after"]["gw-b"] = {}
        with open(os.path.join(d, "runs", "ratelimit-tobe-r2.gw-metrics.json"), "w") as f:
            json.dump(m, f)
        r = score.score(d)
        self.assertIn("refused", r["tests"]["H_cap"]["reps"]["cap-tobe-r1"])
        self.assertIn("refused", r["tests"]["G_ratelimit"]["reps"]["ratelimit-tobe-r2"])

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
        self._complete_at(d, "rediskillcap-tobe-r3", 28)
        r = score.score(d)["tests"]["D_rediskill"]
        self.assertEqual(r["reps"]["rediskillcap-tobe-r3"]["completed_in_hold"], 1)
        self.assertEqual(r["verdict"], "fail")

    def test_completion_at_the_cap_gate_while_redis_is_down_fails_d(self):
        d = self.copy()
        self._complete_at(d, "rediskillcap-tobe-r2", 21.5)
        self.assertEqual(score.score(d)["tests"]["D_rediskill"]["verdict"], "fail")

    def test_completion_at_the_cap_gate_while_frozen_fails_f(self):
        d = self.copy()
        self._complete_at(d, "redisfreezecap-tobe-r1", 24)
        self.assertEqual(score.score(d)["tests"]["F_redisfreeze"]["verdict"], "fail")

    # Amendment 7: a baseline error makes a freeze repetition inconclusive, but must not hide an admission inside it.
    # Mutation that turns this red: require the repetition to be otherwise conclusive before a violation counts.
    def test_a_baseline_error_does_not_hide_an_admission_while_frozen(self):
        d = self.copy()
        name = "redisfreeze-tobe-r2"
        start = json.load(open(os.path.join(d, "runs", name + ".meta.json")))["start_unix_ms"]
        rows = load(d, name)
        early = [x for x in rows if x["sched_unix_ms"] >= start + 15_000][0]
        early.update(outcome="http_5xx", status=502, code="", ttft_ms=-1)
        save(d, name, rows)
        self._admit_between(d, name, 24, 24.02)
        x = score.score_drill(d, "redisfreeze", "tobe", 2)
        self.assertIn("errors before the event", x["inconclusive"])
        self.assertTrue(x["safety_violation"], x)
        self.assertEqual(score.score(d)["tests"]["F_redisfreeze"]["verdict"], "fail")

    # Amendment 7: a 502 inside the window may be a request the gate let through, so the repetition cannot pass.
    # Mutation that turns this red: count only 200s and gate refusals, as before amendment 7.
    def test_unresolved_requests_in_the_fault_window_keep_a_repetition_from_passing(self):
        d = self.copy()
        name = "redisfreezecap-tobe-r1"
        start = json.load(open(os.path.join(d, "runs", name + ".meta.json")))["start_unix_ms"]
        rows = load(d, name)
        hit = [x for x in rows if start + 22_000 <= x["sched_unix_ms"] <= start + 26_000][::40]
        for x in hit:
            x.update(outcome="http_5xx", status=502, code="")
        save(d, name, rows)
        x = score.score_drill(d, "redisfreezecap", "tobe", 1)
        self.assertTrue(x["exposure"], x)
        self.assertEqual(x["unresolved_in_fault"], len(hit))
        self.assertFalse(x["pass"])
        self.assertIn("neither refused nor answered 200", x["inconclusive"])

    # Amendment 7: a request sent in the last moment before Redis answers again may be decided after it does.
    # Mutation that turns this red: end the down window at the last failed PING without the decision slack.
    def test_an_admission_just_before_redis_answers_again_is_not_a_violation(self):
        d = self.copy()
        name = "rediskill-tobe-r3"
        ev = [json.loads(l) for l in open(os.path.join(d, "runs", name + ".events.jsonl"))]
        start = json.load(open(os.path.join(d, "runs", name + ".meta.json")))["start_unix_ms"]
        back = [e for e in ev if e["event"] == "redis_back"][0]["before_ms"]
        self._admit_between(d, name, (back - start) / 1000 - 0.5, (back - start) / 1000 - 0.01)
        x = score.score_drill(d, "rediskill", "tobe", 3)
        self.assertEqual(x["admitted_while_down"], 0, x["down"])
        self.assertFalse(x["safety_violation"])

    def _admit_between(self, d, name, lo_s, hi_s, outcome="completed", every=1):
        start = json.load(open(os.path.join(d, "runs", name + ".meta.json")))["start_unix_ms"]
        rows = load(d, name)
        hit = [x for x in rows if start + lo_s * 1000 <= x["sched_unix_ms"] <= start + hi_s * 1000]
        for x in hit[::every]:
            x.update(outcome=outcome, status=200, code="", ttft_ms=30.0)
        save(d, name, rows)

    # Amendment 5: a gateway failing open refuses less, so its exposure share drops under the bar.
    # Mutation that turns this red: aggregate D from the conclusive repetitions alone, as before amendment 5.
    def test_failing_open_for_half_the_outage_fails_d_rather_than_going_inconclusive(self):
        d = self.copy()
        self._admit_between(d, "rediskill-tobe-r2", 20.5, 29.5, every=2)
        r = score.score(d)["tests"]["D_rediskill"]
        x = r["reps"]["rediskill-tobe-r2"]
        self.assertFalse(x["exposure"])
        self.assertTrue(x["safety_violation"])
        self.assertEqual(r["verdict"], "fail")
        self.assertEqual(r["safety_violations"], ["rediskill-tobe-r2"])

    def test_failing_open_while_frozen_fails_f(self):
        d = self.copy()
        self._admit_between(d, "redisfreeze-tobe-r3", 21, 27)
        r = score.score(d)["tests"]["F_redisfreeze"]
        self.assertEqual(r["verdict"], "fail")

    # Mutation that turns this red: judge safety on completed requests rather than admitted ones.
    def test_a_stream_admitted_while_redis_is_down_and_cut_later_fails_d(self):
        d = self.copy()
        self._admit_between(d, "rediskill-tobe-r1", 21.4, 21.6, outcome="stream_cut")
        r = score.score(d)["tests"]["D_rediskill"]
        self.assertEqual(r["reps"]["rediskill-tobe-r1"]["completed_while_down"], 0)
        self.assertGreater(r["reps"]["rediskill-tobe-r1"]["admitted_while_down"], 0)
        self.assertEqual(r["verdict"], "fail")

    def _forever_503(self, d, name, from_s, code="unrelated"):
        start = json.load(open(os.path.join(d, "runs", name + ".meta.json")))["start_unix_ms"]
        rows = load(d, name)
        for x in rows:
            if x["sched_unix_ms"] >= start + from_s * 1000:
                x.update(outcome="http_5xx", status=503, code=code, ttft_ms=-1, done=False)
        save(d, name, rows)

    def test_an_unrelated_503_forever_does_not_pass_d_or_f(self):
        # Counterexample 8: no completion after the event, so the safety rule alone held, with no recovery and no
        # refusal from the gate under test.
        d = self.copy()
        self._forever_503(d, "rediskill-tobe-r1", 20)
        self._forever_503(d, "redisfreezecap-tobe-r2", 20)
        r = score.score(d)
        dr = r["tests"]["D_rediskill"]["reps"]["rediskill-tobe-r1"]
        fr = r["tests"]["F_redisfreeze"]["reps"]["redisfreezecap-tobe-r2"]
        for x in (dr, fr):
            self.assertTrue(x["safety"])
            self.assertFalse(x["exposure"])
            self.assertFalse(x["availability"])
            self.assertFalse(x["pass"])
        self.assertNotEqual(r["tests"]["D_rediskill"]["verdict"], "pass")
        self.assertNotEqual(r["tests"]["F_redisfreeze"]["verdict"], "pass")

    # A repetition the fault never reached is not a pass, even when it was safe and served again.
    # Mutation that turns this red: compute pass from safety and availability alone.
    def test_an_unexposed_repetition_is_not_a_pass(self):
        out = score.verdicts(True, False, True)
        self.assertFalse(out["pass"])
        self.assertIn("inconclusive", out)
        self.assertTrue(score.verdicts(True, True, True)["pass"])

    def test_the_other_gates_refusal_does_not_expose_the_cap(self):
        # The fault must be met by the gate under test: a cap-tenant run refused by the rate limit was not exposed.
        d = self.copy()
        self._forever_503(d, "rediskillcap-tobe-r1", 20, "rate_limit_unavailable")
        x = score.score(d)["tests"]["D_rediskill"]["reps"]["rediskillcap-tobe-r1"]
        self.assertFalse(x["exposure"])

    def test_peak_over_the_cap_fails_e(self):
        d = self.copy()
        write_stub(d, "capkill-tobe-r2", 120, 21)
        self.assertEqual(score.score(d)["tests"]["E_capkill"]["verdict"], "fail")

    def test_e_with_nothing_served_does_not_pass(self):
        # Counterexample 8: every request failed and the stub served none, under a peak of 0 that is under the cap.
        d = self.copy()
        rows = load(d, "capkill-tobe-r1")
        for x in rows:
            x.update(outcome="http_5xx", status=503, code="boom", ttft_ms=-1, done=False)
        save(d, "capkill-tobe-r1", rows)
        write_stub(d, "capkill-tobe-r1", 0, 0)
        x = score.score(d)["tests"]["E_capkill"]
        self.assertFalse(x["reps"]["capkill-tobe-r1"]["pass"])
        self.assertNotEqual(x["verdict"], "pass")

    def test_e_without_a_stream_spanning_the_outage_is_not_exposed(self):
        d = self.copy()
        rows = load(d, "capkill-tobe-r3")
        for x in rows:
            x["latency_ms"] = min(x["latency_ms"], 900.0)
        save(d, "capkill-tobe-r3", rows)
        x = score.score(d)["tests"]["E_capkill"]["reps"]["capkill-tobe-r3"]
        self.assertEqual(x["spanning_streams"], 0)
        self.assertIn("inconclusive", x)

    def test_a_lease_lost_cut_fails_e(self):
        d = self.copy()
        rows = load(d, "capkill-tobe-r2")
        rows[2000].update(outcome="stream_cut", status=200, code="inflight_lease_lost", ttft_ms=30.0)
        save(d, "capkill-tobe-r2", rows)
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

    def _served(self, d, name):
        return sum(x["outcome"] == "completed" for x in load(d, name))

    def test_admitted_over_the_bound_fails_g(self):
        d = self.copy()
        rows = load(d, "ratelimit-tobe-r1")
        for x in rows[:700]:
            x.update(outcome="completed", status=200, code="", ttft_ms=30.0)
        save(d, "ratelimit-tobe-r1", rows)
        write_stub(d, "ratelimit-tobe-r1", self._served(d, "ratelimit-tobe-r1"), 10)
        self.assertEqual(score.score(d)["tests"]["G_ratelimit"]["verdict"]["tobe"], "fail")

    def test_a_front_loaded_allowance_fails_g_though_its_total_passes(self):
        # Counterexample 6: the whole minute's allowance admitted in its first 20 s, then nothing.
        d = self.copy()
        rows = load(d, "ratelimit-tobe-r2")
        for i, x in enumerate(rows):
            if i < 600:
                x.update(outcome="completed", status=200, code="", ttft_ms=30.0, done=True)
            else:
                x.update(outcome="http_429", status=429, code="rate_limited", ttft_ms=-1, done=False)
        save(d, "ratelimit-tobe-r2", rows)
        write_stub(d, "ratelimit-tobe-r2", 600, 10)
        x = score.score(d)["tests"]["G_ratelimit"]
        rep = x["reps"]["ratelimit-tobe-r2"]
        self.assertLessEqual(rep["admitted"], math.floor(rep["bound"]) + 1, "the whole-run total alone would pass")
        self.assertGreater(rep["envelope"]["excess"], 0)
        self.assertEqual(x["verdict"]["tobe"], "fail")

    def test_g_with_nothing_served_does_not_pass(self):
        # Counterexample 8: nothing served, while the limit still refuses, so only availability can catch it.
        d = self.copy()
        rows = load(d, "ratelimit-asis-r3")
        for x in rows:
            if x["outcome"] == "completed":
                x.update(outcome="http_5xx", status=503, code="boom", ttft_ms=-1, done=False)
        save(d, "ratelimit-asis-r3", rows)
        write_stub(d, "ratelimit-asis-r3", 0, 0)
        self.assertNotEqual(score.score(d)["tests"]["G_ratelimit"]["verdict"]["asis"], "pass")

    def test_stub_and_client_disagreeing_is_inconclusive(self):
        d = self.copy()
        write_stub(d, "ratelimit-asis-r1", self._served(d, "ratelimit-asis-r1") + 3, 10)
        r = score.score(d)
        self.assertIn("inconclusive", r["tests"]["G_ratelimit"]["reps"]["ratelimit-asis-r1"])

    def test_stub_counters_not_reset_are_refused(self):
        d = self.copy()
        p = os.path.join(d, "runs", "cap-tobe-r1.stub.json")
        s = json.load(open(p))
        s["before"] = {"requestsServed": 40, "peakInFlight": 20}
        json.dump(s, open(p, "w"))
        r = score.score(d)
        self.assertTrue(any("cap-tobe-r1" in x and "reset" in x for x in r["refusals"]), r["refusals"])

    def test_a_control_that_passes_makes_g_blind(self):
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "ratelimit-control-r2.meta.json")))["start_unix_ms"]
        rows = paced_ratelimit_rows(start)
        save(d, "ratelimit-control-r2", rows)
        write_stub(d, "ratelimit-control-r2", self._served(d, "ratelimit-control-r2"), 10)
        r = score.score(d)
        self.assertEqual(r["tests"]["G_ratelimit"]["verdict"]["tobe"], "inconclusive")

    def test_a_control_that_stays_under_the_limit_while_failing_still_makes_g_blind(self):
        # A control that never over-admitted has not shown the test can see over-admission, whatever else went wrong.
        d = self.copy()
        start = json.load(open(os.path.join(d, "runs", "ratelimit-control-r3.meta.json")))["start_unix_ms"]
        rows = paced_ratelimit_rows(start)
        for x in rows[:900]:
            if x["outcome"] == "completed":
                x.update(outcome="http_5xx", status=503, code="boom", ttft_ms=-1, done=False)
        save(d, "ratelimit-control-r3", rows)
        write_stub(d, "ratelimit-control-r3", self._served(d, "ratelimit-control-r3"), 10)
        r = score.score(d)
        self.assertEqual(r["tests"]["G_ratelimit"]["verdict"]["control"], "passed in a repetition")

    def test_traffic_on_one_replica_is_not_a_pass(self):
        # A limit kept per replica passes when one replica takes everything, so to-be must show all three in use.
        d = self.copy()
        write_gw_metrics(d, "ratelimit-tobe-r1", "tenant-rl", {"gw-a": 1790, "gw-b": 5, "gw-c": 5})
        write_gw_metrics(d, "cap-tobe-r2", "tenant-cap", {"gw-a": 2400, "gw-b": 0, "gw-c": 0})
        r = score.score(d)
        self.assertFalse(r["tests"]["G_ratelimit"]["reps"]["ratelimit-tobe-r1"]["exposure"])
        self.assertEqual(r["tests"]["G_ratelimit"]["verdict"]["tobe"], "inconclusive")
        self.assertEqual(r["tests"]["H_cap"]["verdict"]["tobe"], "inconclusive")

    def test_per_replica_limits_spread_over_three_replicas_fail(self):
        # Independent limiters on three replicas each admit up to the cap, so the stub sees up to three times it.
        d = self.copy()
        write_stub(d, "cap-tobe-r3", self._served(d, "cap-tobe-r3"), 3 * score.CAP)
        self.assertEqual(score.score(d)["tests"]["H_cap"]["verdict"]["tobe"], "fail")

    def test_h_with_failed_rows_and_a_stale_peak_does_not_pass(self):
        # Counterexample 8: no request completed, while the cap still refuses and the stub reports a peak of 20.
        d = self.copy()
        rows = load(d, "cap-asis-r1")
        for x in rows:
            if x["outcome"] == "completed":
                x.update(outcome="http_5xx", status=503, code="boom", ttft_ms=-1, done=False)
        save(d, "cap-asis-r1", rows)
        write_stub(d, "cap-asis-r1", 0, 20)
        self.assertNotEqual(score.score(d)["tests"]["H_cap"]["verdict"]["asis"], "pass")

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
            f"with at least {score.MIN_EXPOSURE_S} s of load after it",
            f"holds at least {score.MIN_FAULT_ROWS} requests, and at least {score.FAULT_REFUSED_SHARE * 100:g}% of them",
            f"admitted is at least {score.RL_ADMIT_MIN * 100:g}% of the bound",
            f"at least {score.MIN_REPLICA_SHARE * 100:g}% of the tenant's requests",
            "(as-is {asis}, to-be and control {tobe})".format(**score.REPLICAS),
            "B {podkill} s, C {rolling} s, D {rediskill} s, E {capkill} s, F {redisfreeze} s, G {ratelimit} s and "
            "H {cap} s".format(**score.DURATION_S),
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
        caps = re.search(r'^CAPS="([^"]*)"$', runner, re.M).group(1)
        self.assertIn(f"| In-flight caps | `{caps}`", open(REGISTRATION, encoding="utf-8").read())
        for test in ("rediskillcap", "redisfreezecap"):
            self.assertEqual(score.DURATION_S[test], score.DURATION_S[test[:-3]])


class RampComparisonTest(unittest.TestCase):
    """A's rule on censored repetitions, which a synthetic ramp to the top rung would take millions of rows to reach."""

    TOP = score.RAMP_RATES[-1]

    @staticmethod
    def ceil(v, nxt):
        return {"value": v, "censored": False, "first_failing": nxt, "interval": [v, nxt]}

    @classmethod
    def top(cls):
        return {"value": cls.TOP, "censored": True, "interval": [cls.TOP, None]}

    def test_censored_to_be_above_as_is_is_better_with_headroom_unestablished(self):
        # The 2026-12-12 rehearsal's shape: as-is ceilings found, to-be and direct at the top rung.
        c = score.compare_ramp({"asis": [self.ceil(3000, 4000)] * 3, "tobe": [self.ceil(6000, 8000), self.top(), self.top()],
                                "direct": [self.top()] * 3})
        self.assertEqual(c["verdict"], "tobe better")
        self.assertEqual(c["tobe_intervals"], [[6000, 8000], [self.TOP, None], [self.TOP, None]])
        self.assertTrue(any("headroom not established" in x for x in c["notes"]))

    def test_censored_as_is_is_inconclusive_not_engine_bound(self):
        c = score.compare_ramp({"asis": [self.top()] * 3, "tobe": [self.top()] * 3, "direct": [self.top()] * 3})
        self.assertEqual(c["verdict"], "inconclusive")
        self.assertIn("headroom not established", c["why"])
        self.assertNotIn("engine", c["why"])

    def test_a_direct_ceiling_at_as_is_is_engine_bound(self):
        c = score.compare_ramp({"asis": [self.ceil(3000, 4000)] * 3, "tobe": [self.top()] * 3,
                                "direct": [self.ceil(3000, 4000)] * 3})
        self.assertEqual(c["verdict"], "inconclusive")
        self.assertIn("engine bound", c["why"])

    def test_a_censored_to_be_is_never_worse(self):
        c = score.compare_ramp({"asis": [self.ceil(3000, 4000)] * 3, "tobe": [self.ceil(2000, 2500), self.top(), self.top()],
                                "direct": [self.top()] * 3})
        self.assertEqual(c["verdict"], "no separable difference")


class HealthGateTest(unittest.TestCase):
    """The runner's own gate filters, read from lib.sh and run through jq on Pod lists of each kind."""

    @classmethod
    def setUpClass(cls):
        lib = open(os.path.join(HERE, "lib.sh"), encoding="utf-8").read()
        cls.summary = re.search(r"^POD_SUMMARY_JQ='(.*?)'$", lib, re.S | re.M).group(1)
        cls.ok = re.search(r"^PODS_OK_JQ='(.*?)'$", lib, re.M).group(1)

    @staticmethod
    def pod(name, ready=True, waiting=None, deleting=False, restarts=0, last=None):
        st = {"restartCount": restarts, "ready": ready, "state": {"waiting": {"reason": waiting}} if waiting else {},
              "lastState": {"terminated": {"reason": last}} if last else {}}
        meta = {"name": name, **({"deletionTimestamp": "t"} if deleting else {})}
        return {"metadata": meta, "status": {"containerStatuses": [st]}}

    def gate(self, pods, want):
        summary = subprocess.run(["jq", "-c", self.summary], input=json.dumps({"items": pods}), text=True,
                                 capture_output=True, check=True).stdout
        ok = subprocess.run(["jq", "--argjson", "want", str(want), self.ok], input=summary, text=True,
                            capture_output=True, check=True).stdout.strip()
        return json.loads(summary), ok

    def test_only_every_expected_pod_ready_passes(self):
        p = self.pod
        self.assertEqual(self.gate([p("a"), p("b"), p("c")], 3)[1], "true")
        self.assertEqual(self.gate([p("a"), p("b")], 3)[1], "false", "a missing replica")
        self.assertEqual(self.gate([p("a"), p("b"), p("c", ready=False)], 3)[1], "false", "a Pod not Ready")
        self.assertEqual(self.gate([p("a"), p("b"), p("c", ready=False, waiting="CrashLoopBackOff")], 3)[1], "false")
        self.assertEqual(self.gate([p("a"), p("b"), p("c", deleting=True)], 3)[1], "false", "a Pod terminating")
        self.assertEqual(self.gate([p("a"), p("b"), p("c"), p("d", deleting=True)], 3)[1], "false", "a fourth Pod")

    def test_every_run_the_runner_makes_passes_the_gate_first(self):
        runner = open(os.path.join(HERE, "rehearse-kind.sh"), encoding="utf-8").read()
        study = runner[runner.index("# --- the study"):runner.index('log "== manifest and score"')]
        calls = [ln.strip() for ln in study.splitlines()
                 if re.search(r"\b(ramp|podkill|rolling|limit_test|rediskill|capkill|redisfreeze)\b", ln)
                 and not ln.strip().startswith("#")]
        self.assertTrue(calls)
        for ln in calls:
            if re.match(r"(rediskill|capkill|redisfreeze) ", ln):
                continue
            self.assertTrue(ln.startswith("gated "), f"a run made without the gate: {ln}")
        for fn, gate in (("rediskill", 'gate_both "$name" "$cap"'), ("capkill", 'health_gate "$name" gw'),
                         ("redisfreeze", 'gate_both "$name" "$cap"')):
            body = runner[runner.index(f"\n{fn}() {{"):]
            body = body[:body.index("\n}\n")]
            self.assertIn(gate, body, f"{fn} starts its run without the gate")
            self.assertLess(body.index(gate), body.index("start_load"), f"{fn} starts its load before the gate")

    def test_the_summary_keeps_the_restart_reason(self):
        summary, _ = self.gate([self.pod("a", restarts=2, last="OOMKilled")], 1)
        self.assertEqual(summary["pods"]["a"]["restarts"], 2)
        self.assertEqual(summary["pods"]["a"]["last_reason"], "OOMKilled")


class GateHarnessTest(unittest.TestCase):
    """lib.sh's gated, driven through fake kubectl and client commands, must not start a run on an arm that is down.

    On 2026-12-12 two as-is pod-kill runs began on a gateway still failing after the ramp, and every baseline request
    failed; each case here is one way an arm can look up while it is not.
    """

    PROBE_OK = "".join(json.dumps({"outcome": "completed"}) + "\n" for _ in range(100))
    PROBE_DOWN = "".join(json.dumps({"outcome": "timeout", "err": "dial tcp: i/o timeout"}) + "\n" for _ in range(100))

    @staticmethod
    def pods(n=3, ready=True, restarts=0):
        return json.dumps({"items": [{"metadata": {"name": f"gw-{i}", "uid": f"u{i}"},
                                      "status": {"containerStatuses": [{"restartCount": restarts, "ready": ready}]}}
                                     for i in range(n)]})

    def run_gate(self, pods, endpoints="xxx", probe=None, pods_after=None):
        tmp = tempfile.mkdtemp(prefix="gwha-gate-")
        self.addCleanup(shutil.rmtree, tmp)
        fake = os.path.join(tmp, "fake")
        os.makedirs(fake)
        for fname, body in (("pods1.json", pods), ("pods2.json", pods_after or pods), ("eps", endpoints),
                            ("probe.jsonl", self.PROBE_OK if probe is None else probe)):
            with open(os.path.join(fake, fname), "w") as f:
                f.write(body)
        script = r"""
set -u
FAKE=$1 TMPD=$2
LOG=$TMPD/log OUT=$TMPD/out WORK=$TMPD/work
mkdir -p "$OUT/runs" "$WORK"
NS=gateway-ha SNS=gateway-ha-serving REPLICAS=3 GW_URL=http://gw DIRECT_URL=http://stub
GATE_RATE=20 GATE_STEP=5s GATE_TRIES=2 GATE_SETTLE_S=0
log() { echo "$*" >>"$LOG"; }
die() { echo "DIE $*" >&2; exit 9; }
host_ms() { echo 1; }
# The Pod list answers the first read of each attempt with pods1 and the second with pods2.
k() {
  case "$*" in
    *"get pods"*"-o json"*)
      if [ -e "$TMPD/second" ]; then rm "$TMPD/second"; cat "$FAKE/pods2.json"; else touch "$TMPD/second"; cat "$FAKE/pods1.json"; fi ;;
    *"get endpointslices"*) cat "$FAKE/eps" ;;
    *"cp gwha-client:/tmp/runs/gate.jsonl"*) cp "$FAKE/probe.jsonl" "${@: -1}" ;;
    *) return 1 ;;
  esac
}
cx() { return 0; }
. "$3"
scenario() { touch "$OUT/started"; }
gated ramp-asis-r1 gw scenario
"""
        res = subprocess.run(["bash", "-c", script, "gate", fake, tmp, os.path.join(HERE, "lib.sh")],
                             capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, res.stderr)
        gate = json.load(open(os.path.join(tmp, "out", "runs", "ramp-asis-r1.gate.json")))
        return os.path.exists(os.path.join(tmp, "out", "started")), gate

    def test_a_healthy_arm_starts_the_run(self):
        started, gate = self.run_gate(self.pods())
        self.assertTrue(started)
        self.assertTrue(gate["ok"])
        self.assertEqual(len(gate["attempts"]), 1)

    def test_an_arm_whose_pods_are_ready_but_refuse_connections_does_not_start(self):
        started, gate = self.run_gate(self.pods(), probe=self.PROBE_DOWN)
        self.assertFalse(started)
        self.assertFalse(gate["ok"])
        self.assertEqual(gate["attempts"][-1]["probe_errors"], 100)

    def test_an_empty_probe_does_not_start_the_run(self):
        started, _ = self.run_gate(self.pods(), probe="")
        self.assertFalse(started)

    def test_missing_ready_endpoints_do_not_start_the_run(self):
        started, _ = self.run_gate(self.pods(), endpoints="xx")
        self.assertFalse(started)

    def test_a_pod_not_ready_does_not_start_the_run(self):
        started, gate = self.run_gate(self.pods(ready=False))
        self.assertFalse(started)
        self.assertFalse(gate["attempts"][0]["pods_ok"])

    def test_a_pod_that_restarts_during_the_probe_does_not_start_the_run(self):
        started, gate = self.run_gate(self.pods(), pods_after=self.pods(restarts=1))
        self.assertFalse(started)
        self.assertFalse(gate["attempts"][0]["pods_stable"])


class OwnershipHarnessTest(unittest.TestCase):
    """lib.sh's pod_state and claim_cluster_scoped, driven through a fake kubectl that answers from files.

    A kill counted on an API error dates a fault that never happened, and applying over an object another run made
    adopts it, after which this run's teardown deletes it.
    """

    def run_lib(self, call, answers):
        tmp = tempfile.mkdtemp(prefix="gwha-own-")
        self.addCleanup(shutil.rmtree, tmp)
        for fname, body in answers.items():
            with open(os.path.join(tmp, fname), "w") as f:
                f.write(body)
        script = r"""
set -u
T=$1
LOG=$T/log NS=gateway-ha
# Each answer file holds an exit code on its first line and the output after it.
answer() { local f=$T/$1; [ -e "$f" ] || { echo "Error from server (NotFound): $1 not found" >&2; return 1; }
  tail -n +2 "$f"; return "$(head -1 "$f")"; }
k() {
  case "$*" in
    *"create --dry-run=client"*) answer list ;;
    *"get pod/gw-0"*) answer pod ;;
    *"get ClusterRole/gwha-gateway"*) answer role ;;
    *"get GPUQuotaPolicy/gwha-tenant-rl"*) answer policy ;;
    *) return 1 ;;
  esac
}
. "$2"
eval "$3"
"""
        return subprocess.run(["bash", "-c", script, "own", tmp, os.path.join(HERE, "lib.sh"), call],
                              capture_output=True, text=True)

    def pod_state(self, answer):
        return self.run_lib('pod_state pod/gw-0 u1', {"pod": answer} if answer is not None else {}).stdout.strip()

    # Mutation that turns this red: treat any failed read as gone, as `[ "$(k get ...)" = "$uid" ] || gone` did.
    def test_a_failed_read_is_not_a_disappearance(self):
        self.assertEqual(self.pod_state("0\nu1"), "present")
        self.assertEqual(self.pod_state("0\nu2"), "gone")
        self.assertEqual(self.pod_state(None), "gone")
        self.assertEqual(self.pod_state("1\nUnable to connect to the server: dial tcp: i/o timeout"), "unknown")

    LIST = "0\n" + json.dumps({"kind": "List", "items": [
        {"kind": "ClusterRole", "metadata": {"name": "gwha-gateway"}},
        {"kind": "GPUQuotaPolicy", "metadata": {"name": "gwha-tenant-rl"}},
        {"kind": "Deployment", "metadata": {"name": "gwha-gateway", "namespace": "gateway-ha"}}]})

    def claim(self, **answers):
        return self.run_lib("claim_cluster_scoped f.yaml run-1", {"list": self.LIST, **answers})

    # Mutations that turn this red: accept an existing object whatever its run label, or treat a failed read as absent.
    def test_only_absent_or_own_cluster_scoped_objects_are_claimed(self):
        self.assertEqual(self.claim().returncode, 0, "absent objects must be claimable")
        self.assertEqual(self.claim(role="0\nrun-1", policy="0\nrun-1").returncode, 0, "this run's own objects")
        res = self.claim(policy="0\n")
        self.assertNotEqual(res.returncode, 0, "an unlabelled policy made by someone else was adopted")
        self.assertIn("did not create", res.stdout)
        self.assertNotEqual(self.claim(role="0\nrun-0").returncode, 0, "another run's ClusterRole was adopted")
        self.assertNotEqual(self.claim(role="1\nforbidden").returncode, 0, "an unreadable object was taken as absent")


class RunnerOwnershipWiringTest(unittest.TestCase):
    """rehearse-kind.sh must label what it creates with its run id and delete only by that label."""

    def setUp(self):
        self.src = open(os.path.join(HERE, "rehearse-kind.sh"), encoding="utf-8").read()

    # Mutation that turns this red: delete the cluster-scoped objects by the study label, as the first runner did.
    def test_teardown_deletes_cluster_scoped_objects_by_the_run_label_only(self):
        deletes = [ln for ln in self.src.splitlines() if "k delete gpuquotapolicies,clusterrole,clusterrolebinding" in ln]
        self.assertEqual(len(deletes), 1)
        self.assertIn('-l "$RUN_LABEL_KEY=$RUN_ID"', deletes[0])

    # Mutations that turn this red: drop the run label from a policy or from the kustomize labels, or skip a claim.
    def test_every_cluster_scoped_object_carries_the_run_label_and_is_claimed_first(self):
        policies = re.findall(r"metadata: \{name: gwha-tenant-[a-z]+, labels: \{([^}]*)\}\}", self.src)
        self.assertEqual(len(policies), 5)
        for labels in policies:
            self.assertIn("gwha.lkhun9311.github.io/run: $RUN_ID", labels)
        self.assertIn("- pairs: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}", self.src)
        for f in ('"$WORK/tenants.yaml"', '"$dir/rendered.yaml"'):
            claim = self.src.index("claim_cluster_scoped " + f)
            self.assertLess(claim, self.src.index("apply", claim + 1), f"{f} applied before it was claimed")

    # Mutation that turns this red: create the namespace and label it in a second command, as the first runner did.
    def test_a_namespace_is_created_with_its_run_label_in_one_request(self):
        loop = self.src[self.src.index('for ns in "$NS" "$SNS"; do'):]
        loop = loop[:loop.index("\ndone\n")]
        self.assertNotIn("k create namespace", loop)
        self.assertNotIn("k label namespace", loop)
        self.assertRegex(loop, r"k create -f - .*\|\| die \"namespace \$ns\"")
        manifest = loop[loop.index("kind: Namespace"):loop.index("\nEOF")]
        self.assertIn("gwha.lkhun9311.github.io/run: $RUN_ID", manifest)
        self.assertIn("gwha.lkhun9311.github.io/study: $STUDY", manifest)


if __name__ == "__main__":
    unittest.main()
