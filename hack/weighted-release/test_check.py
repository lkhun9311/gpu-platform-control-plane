"""The scenario checks, on runs written here: a result that is missing or short must never read as a pass."""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import check  # noqa: E402

T0 = 1798500000.0


def at(seconds):
    from datetime import datetime, timezone
    return datetime.fromtimestamp(T0 + seconds, timezone.utc).isoformat().replace("+00:00", "Z")


def write(d, name, value):
    with open(os.path.join(d, name), "w") as f:
        if name.endswith(".jsonl"):
            f.writelines(json.dumps(v) + "\n" for v in value)
        else:
            json.dump(value, f)


def failing_run(d, failed_every=10, late_failures=0, weight=0, phase="rolled-back", affected=None, rollback_at=9.0, seen_at_zero=True, write_took=0.3):
    """A failing candidate at weight 10 until the rollback, at 20 requests a second for 40 seconds."""
    rows = []
    for i in range(800):
        sent = T0 + i * 0.05
        bad = (sent < T0 + rollback_at and i % failed_every == failed_every - 1) or (sent >= T0 + 25 and i < 500 + late_failures)
        rows.append({"sent": sent, "ended": sent + 0.01, "status": 503 if bad else 200, "said": "" if bad else "stable"})
    failed = sum(1 for r in rows if r["status"] == 503)
    plan = {"steps": [{"weight": 10, "observe": 1}, {"weight": 50, "observe": 1}, {"weight": 100, "observe": 1}]}
    record = {"plan": plan, "phase": phase, "step": 0, "stepSince": at(0), "since": at(rollback_at),
              "verdicts": [{"step": 0, "epoch": "failing.1", "verdict": "fail", "reason": "error-rate"}]}
    write(d, "status-final.json", {"weight": weight, "affected": failed if affected is None else affected, "record": record})
    write(d, "rows.jsonl", rows)
    write(d, "timeline.jsonl", [{"at": T0 + 1, "weight": "10/d/failing.1"}] +
          ([{"at": T0 + rollback_at + write_took, "weight": "0/d/failing.2"}] if seen_at_zero else []))
    write(d, "driver-events.jsonl", [{"action": "roll-back", "epoch": "failing.2", "process": "a"}])


class CheckTest(unittest.TestCase):
    def judge(self, scenario, **kw):
        with tempfile.TemporaryDirectory() as d:
            failing_run(d, **kw)
            return check.judge(scenario, d)

    def failed(self, out):
        return [c["check"] for c in out["checks"] if not c["ok"]]

    def test_a_rollback_after_the_first_step_passes(self):
        out = self.judge("failing")
        self.assertEqual(out["result"], "pass", self.failed(out))
        self.assertEqual(out["figures"]["failedShareBeforeRollback"]["of"], 180)
        self.assertAlmostEqual(out["figures"]["failedShareBeforeRollback"]["share"], 0.10)

    def test_a_larger_share_than_the_weight_allows_fails(self):
        name = "before the rollback the client's failed answers are at most the first weight's share of its requests, and one for each gateway process"
        self.assertIn(name, self.failed(self.judge("failing", failed_every=7)))
        self.assertIn(name, self.failed(self.judge("failing", failed_every=100000)))

    def test_a_rollback_after_two_failures_passes(self):
        out = self.judge("failing", rollback_at=2.0)
        self.assertEqual(out["result"], "pass", self.failed(out))
        self.assertEqual(out["figures"]["failedShareBeforeRollback"]["of"], 40)

    def test_a_slow_rollback_fails(self):
        name = "the weight was seen at 0 within 10 seconds of the first failed answer"
        self.assertIn(name, self.failed(self.judge("failing", rollback_at=10.5)))
        # The record's time alone is no evidence that the weight changed: the object has to have been seen at 0.
        self.assertIn(name, self.failed(self.judge("failing", seen_at_zero=False)))
        self.assertIn(name, self.failed(self.judge("failing", rollback_at=9.0, write_took=2.0)))

    def test_a_failure_after_the_rollback_fails(self):
        self.assertIn("from three seconds after the rollback every answer is the old revision's", self.failed(self.judge("failing", late_failures=1)))

    def test_a_weight_that_stayed_fails(self):
        self.assertIn("the candidate was rolled back", self.failed(self.judge("failing", weight=10, phase="frozen")))

    def test_a_record_that_counts_other_than_the_client_fails(self):
        self.assertIn("the record's count of touched requests is the client's count of failed answers", self.failed(self.judge("failing", affected=3)))

    def test_a_missing_file_is_a_failure(self):
        with tempfile.TemporaryDirectory() as d:
            failing_run(d)
            os.remove(os.path.join(d, "rows.jsonl"))
            with self.assertRaises(FileNotFoundError):
                check.judge("failing", d)

    def test_no_rows_is_no_share(self):
        self.assertEqual(check.share([], lambda r: True), (None, 0))

    def test_steps_once(self):
        v = [{"step": 0, "epoch": "r.1", "verdict": "pass"}, {"step": 1, "epoch": "r.3", "verdict": "pass"}, {"step": 2, "epoch": "r.5", "verdict": "pass"}]
        self.assertTrue(check.steps_once(v, 3))
        self.assertFalse(check.steps_once(v[:2], 3))
        self.assertFalse(check.steps_once(v + [v[2]], 3))
        self.assertFalse(check.steps_once([v[0], v[2], v[1]], 3))

    def test_a_decision_written_twice_is_seen(self):
        e = [{"action": "advance", "epoch": "r.3", "process": "a"}, {"action": "wait", "epoch": "r.3", "process": "a"}]
        self.assertTrue(check.writes_once(e)[0])
        self.assertFalse(check.writes_once(e + [{"action": "advance", "epoch": "r.3", "process": "b"}])[0])

    def test_the_drivers_time_is_read_to_the_microsecond(self):
        self.assertAlmostEqual(check.stamp("2026-12-29T00:00:01.123456789Z") - check.stamp("2026-12-29T00:00:00Z"), 1.123456, places=5)
        self.assertAlmostEqual(check.stamp("2026-12-29T09:00:00.5+09:00"), check.stamp("2026-12-29T00:00:00.5Z"))


if __name__ == "__main__":
    unittest.main()
