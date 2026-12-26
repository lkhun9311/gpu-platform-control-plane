"""Tests for client_keeps_up.py: a starved client is caught by its lag or by its stretched sends."""

import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import client_keeps_up as ku  # noqa: E402


def rows(rate, step_s, lag_ms=lambda i: 0.5, step=0, t0=1_000_000.0):
    out = []
    for i in range(int(rate * step_s)):
        sched = t0 + i * 1000.0 / rate
        lag = lag_ms(i)
        out.append({"step": step, "rate": rate, "seq": i, "sched_unix_ms": sched, "sent_unix_ms": sched + lag,
                    "lag_ms": lag, "outcome": "completed"})
    return out


def meta(rate, step_s, **kw):
    m = {"rates": [rate], "step_s": step_s, "steps_run": 1, "interrupted": False}
    m.update(kw)
    return m


class CheckRun(unittest.TestCase):
    def test_a_client_on_schedule_keeps_up(self):
        r = ku.check_run(rows(20, 60), meta(20, 60))
        self.assertEqual(r["short"], [])
        self.assertEqual(r["steps"][0]["achieved_per_s"], 20.0)

    def test_a_late_tail_over_the_lag_bound_fails(self):
        # Two in a hundred sent 50 ms late put the p99 over 20 ms although the rate barely moves.
        r = ku.check_run(rows(20, 60, lag_ms=lambda i: 50.0 if i % 50 == 0 else 0.5), meta(20, 60))
        self.assertTrue(any("lag p99" in w for w in r["short"]), r)

    def test_a_lag_at_the_bound_passes(self):
        r = ku.check_run(rows(20, 60, lag_ms=lambda i: 20.0), meta(20, 60))
        self.assertEqual(r["short"], [])

    def test_sends_stretched_past_the_step_fail_on_rate(self):
        # Lag grows by 0.1 ms a request, so the last of 1200 leaves 120 s after its slot: the step took 180 s.
        # The lag check is set aside here so the rate check is what must catch it.
        orig = ku.MAX_LAG_P99_MS
        ku.MAX_LAG_P99_MS = 1e9
        try:
            r = ku.check_run(rows(20, 60, lag_ms=lambda i: i * 100.0), meta(20, 60))
        finally:
            ku.MAX_LAG_P99_MS = orig
        self.assertTrue(any("achieved" in w for w in r["short"]), r)
        self.assertLess(r["steps"][0]["achieved_per_s"], 19.6)

    def test_unsent_rows_do_not_count_as_sent(self):
        rs = rows(20, 60)
        for r in rs[600:]:
            r["outcome"] = "unsent"
        r = ku.check_run(rs, meta(20, 60))
        self.assertTrue(any("achieved" in w for w in r["short"]), r)

    def test_an_interrupted_run_is_not_held_to_its_rate(self):
        r = ku.check_run(rows(20, 30), meta(20, 60, interrupted=True))
        self.assertEqual(r["short"], [])
        self.assertTrue(r["interrupted"])

    def test_a_step_never_reached_is_not_held_to_its_rate(self):
        r = ku.check_run(rows(20, 60), meta(20, 60, rates=[20, 40], steps_run=1))
        self.assertEqual(r["short"], [])
        self.assertEqual(len(r["steps"]), 1)

    def test_nothing_sent_fails(self):
        self.assertIn("no request was sent", ku.check_run([], meta(20, 60))["short"])


class Main(unittest.TestCase):
    def write(self, d, name, rs, m):
        with open(os.path.join(d, name + ".jsonl"), "w", encoding="utf-8") as f:
            f.writelines(json.dumps(r) + "\n" for r in rs)
        with open(os.path.join(d, name + ".meta.json"), "w", encoding="utf-8") as f:
            json.dump(m, f)

    def test_exit_codes(self):
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "out.json")
            self.assertEqual(ku.main(["x", d, out]), 2)
            self.write(d, "a.chat", rows(4, 60), meta(4, 60))
            self.write(d, "a.probe", rows(50, 60), meta(50, 60))
            self.assertEqual(ku.main(["x", d, out]), 0)
            self.write(d, "b", rows(20, 60, lag_ms=lambda i: 30.0), meta(20, 60))
            self.assertEqual(ku.main(["x", d, out]), 1)
            with open(out, encoding="utf-8") as f:
                self.assertEqual(set(json.load(f)), {"a.chat", "a.probe", "b"})

    def test_a_meta_without_rows_fails(self):
        with tempfile.TemporaryDirectory() as d:
            with open(os.path.join(d, "lost.meta.json"), "w", encoding="utf-8") as f:
                json.dump(meta(20, 60), f)
            self.assertEqual(ku.main(["x", d, os.path.join(d, "out.json")]), 1)


if __name__ == "__main__":
    unittest.main()
