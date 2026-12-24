#!/usr/bin/env python3
"""Offline tests of judge_redis.py.

    python3 -I hack/eks-integration/test_judge_redis.py

The fixtures are hand-made with hack/gateway-ha/test_score.py's builders, at this phase's 20/s and 10 s outage.
"""
import json
import os
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(HERE, "..", "gateway-ha"))
import judge_redis  # noqa: E402
import score  # noqa: E402
import test_score as ts  # noqa: E402

RATE = 20
REPS = 3
START = 1_800_000_000_000
STOP, BACK = 20, 32


def write_rep(d, test, rep, admit=None, refuse_window=True, ok=True):
    name = "%s-tobe-r%d" % (test, rep)
    start = START + rep * 1_000_000
    if test.startswith("rediskill"):
        code = "rate_limit_unavailable" if test == "rediskill" else "inflight_unavailable"
        errs = [(STOP, BACK, "http_5xx", code)] if refuse_window else []
        if test == "rediskillcap" and refuse_window:
            errs.append((BACK, BACK + score.LEASE_TTL_S, "http_5xx", "inflight_recovering"))
        rows = ts.drill_rows(start, 90, RATE, errs)
        events = [("redis_stop", start + STOP * 1000, start + STOP * 1000 + 100),
                  ("redis_back", start + BACK * 1000 - 300, start + BACK * 1000)]
        seconds = 90
    else:
        code = "rate_limit_unavailable" if test == "redisfreeze" else "inflight_unavailable"
        rows = ts.drill_rows(start, 60, RATE, [(20, 28.2, "http_5xx", code)] if refuse_window else [])
        events = [("freeze", start + 20_000, start + 28_100)]
        seconds = 60
    if admit:
        lo, hi = admit
        for r in rows:
            if start + lo * 1000 <= r["sched_unix_ms"] <= start + hi * 1000:
                r.update(outcome="completed", status=200, code="", ttft_ms=30.0)
    ts.write_run(d, name, rows, [RATE], seconds, start)
    ts.write_events(d, name, events, ok=ok)


class JudgeRedis(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(prefix="judge-redis-", dir=os.environ.get("TMPDIR"))
        with open(os.path.join(self.d, "settings.json"), "w") as f:
            json.dump({"drill_rate": RATE, "reps": REPS, "redis_down_s": 10, "engine": "vllm"}, f)

    def tearDown(self):
        shutil.rmtree(self.d)

    def build(self, skip=(), **over):
        for test in judge_redis.TESTS:
            for rep in range(1, REPS + 1):
                name = "%s-tobe-r%d" % (test, rep)
                if name not in skip:
                    write_rep(self.d, test, rep, **over.get(name, {}))

    def test_every_gate_refusing_through_its_fault_passes(self):
        self.build()
        r = judge_redis.judge(self.d)
        self.assertEqual(r["verdict"], "PASS", r["reasons"])

    # The cap admitting inside the lease hold is the over-admission the hold exists to stop.
    def test_the_cap_admitting_inside_the_hold_fails(self):
        self.build(**{"rediskillcap-tobe-r2": {"admit": (BACK + 1, BACK + 3)}})
        r = judge_redis.judge(self.d)
        self.assertEqual(r["verdict"], "FAIL", r["reasons"])
        self.assertIn("R1", r["reasons"][0])

    # Half the outage admitted lowers the refused share under the bar; it must fail, not go inconclusive.
    def test_a_rate_limit_failing_open_for_half_the_outage_fails(self):
        self.build(**{"rediskill-tobe-r1": {"admit": (STOP + 1, STOP + 6)}})
        self.assertEqual(judge_redis.judge(self.d)["verdict"], "FAIL")

    # A freeze the gate let through fails F.
    def test_admitting_while_frozen_fails(self):
        self.build(**{"redisfreezecap-tobe-r3": {"admit": (21, 26)}})
        self.assertEqual(judge_redis.judge(self.d)["verdict"], "FAIL")

    # A missing repetition leaves the phase short of what it registered.
    def test_a_missing_repetition_is_inconclusive(self):
        self.build(skip=("redisfreeze-tobe-r2",))
        r = judge_redis.judge(self.d)
        self.assertEqual(r["verdict"], "INCONCLUSIVE")
        self.assertIn("redisfreeze-tobe-r2", " ".join(r["reasons"]))

    # A fault not known to have taken effect is refused, not passed.
    def test_a_freeze_not_known_to_have_happened_is_inconclusive(self):
        self.build(**{"redisfreeze-tobe-r1": {"ok": False}})
        self.assertEqual(judge_redis.judge(self.d)["verdict"], "INCONCLUSIVE")

    # The offered rate is this phase's, so the study's 100/s would refuse every run.
    def test_the_rate_comes_from_the_settings(self):
        self.build()
        with open(os.path.join(self.d, "settings.json"), "w") as f:
            json.dump({"drill_rate": 100, "reps": REPS}, f)
        self.assertEqual(judge_redis.judge(self.d)["verdict"], "INCONCLUSIVE")


if __name__ == "__main__":
    unittest.main()
