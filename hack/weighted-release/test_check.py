"""The scenario checks, on runs written here: a result that is missing or short must never read as a pass."""
import json
import os
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import check  # noqa: E402
import loadgen  # noqa: E402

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


def failing_run(d, failed_every=10, late_failures=0, weight=0, phase="rolled-back", affected=None, rollback_at=9.0, seen_at_zero=True, write_took=0.3, client_exit=0,
                silent=(0, 0)):
    """A failing candidate at weight 10 until the rollback, at 20 requests a second for 40 seconds."""
    rows = []
    for i in range(800):
        sent = T0 + i * 0.05
        bad = (sent < T0 + rollback_at and i % failed_every == failed_every - 1) or (sent >= T0 + 25 and i < 500 + late_failures)
        rows.append({"sent": sent, "ended": sent + 0.01, "status": 503 if bad else 200, "said": "" if bad else "stable"})
    rows = [r for r in rows if not T0 + silent[0] <= r["sent"] < T0 + silent[1]]
    failed = sum(1 for r in rows if r["status"] == 503)
    plan = {"steps": [{"weight": 10, "observe": 1}, {"weight": 50, "observe": 1}, {"weight": 100, "observe": 1}]}
    record = {"plan": plan, "phase": phase, "step": 0, "stepSince": at(0), "since": at(rollback_at),
              "verdicts": [{"step": 0, "epoch": "failing.1", "verdict": "fail", "reason": "error-rate"}]}
    write(d, "status-final.json", {"weight": weight, "affected": failed if affected is None else affected, "record": record})
    write(d, "rows.jsonl", rows)
    write(d, "start.json", {"record": {"stepSince": at(0)}})
    after = "0/d/failing.2" if seen_at_zero else "10/d/failing.1"
    write(d, "timeline.jsonl", [{"at": T0 + 1, "weight": "10/d/failing.1"}, {"at": T0 + rollback_at + write_took, "weight": after}, {"at": T0 + 39, "weight": after}])
    write(d, "driver-events.jsonl", [{"action": "roll-back", "epoch": "failing.2", "process": "a"}])
    if client_exit is not None:
        write(d, "loadgen.exit", client_exit)


def frozen_run(d, last=30, silent=(0, 0)):
    """A release that froze at 5 seconds after a gateway was replaced, was held until 20, and was then aborted."""
    failing_run(d, failed_every=10**9)
    rows = [{"sent": T0 + i * 0.05, "ended": T0 + i * 0.05 + 0.01, "status": 200, "said": "stable"} for i in range(600)]
    rows = [r for r in rows if not T0 + silent[0] <= r["sent"] < T0 + silent[1]]
    write(d, "rows.jsonl", [r for r in rows if r["sent"] < T0 + last])
    verdicts = [{"step": 0, "epoch": "evidence.1", "verdict": "not-enough-evidence"}]
    final = check.load(d + "/status-final.json")
    final["record"].update(cause="aborted", verdicts=verdicts, since=at(21))
    write(d, "status-final.json", final)
    write(d, "timeline.jsonl", [{"at": T0 + i, "weight": "10/d/evidence.1" if i < 21 else "0/d/evidence.2"} for i in range(30)])
    write(d, "kill.json", {"podGone": True, "phaseAtKill": "observing", "at": T0 + 5})
    write(d, "status-frozen.json", {"heldUntil": T0 + 20, "record": {"phase": "frozen", "verdicts": verdicts}})


def unproven_run(d, silent=(0, 0), failing=True):
    """A candidate that failed while the old revision was down: frozen at 3, held until 23, rolled back at 26 once it was back at 24."""
    rows = [{"sent": T0 + 1 + i * 0.05, "ended": T0 + 1.01 + i * 0.05, "status": 503 if failing and i % 10 == 0 and i < 500 else 200, "said": "stable"}
            for i in range(700)]
    write(d, "rows.jsonl", [r for r in rows if not T0 + silent[0] <= r["sent"] < T0 + silent[1]])
    write(d, "timeline.jsonl", [{"at": T0 + i, "weight": "10/d/unproven.1" if i < 26 else "0/d/unproven.2"} for i in range(36)])
    write(d, "driver-events.jsonl", [{"action": "freeze", "reason": "rollback-target-unproven", "process": "p"}])
    write(d, "loadgen.exit", 0)
    write(d, "down.json", {"downAt": T0 - 5, "loadAt": T0 + 1, "restoredAt": T0 + 24})
    verdicts = [{"step": 0, "epoch": "unproven.1", "verdict": "fail"}]
    write(d, "status-blocked.json", {"weight": 10, "at": T0 + 3.5, "heldUntil": T0 + 23, "record": {
        "phase": "frozen", "reason": "rollback-target-unproven", "rollbackDue": True, "since": at(3), "verdicts": verdicts}})
    write(d, "status-final.json", {"weight": 0, "affected": 50, "record": {
        "plan": {"steps": [{"weight": 10, "observe": 1}]}, "phase": "rolled-back", "since": at(26), "verdicts": verdicts}})


def good_run(d, silent=(0, 0)):
    """A release that passed 10, 50 and 100 in steps of 25 seconds, with the client silent between the two given seconds."""
    steps = [{"weight": w, "observe": 1} for w in (10, 50, 100)]
    rows = []
    for i in range(1800):
        s = i * 0.05
        w = steps[min(int(s // 25), 2)]["weight"]
        if not silent[0] <= s < silent[1]:
            rows.append({"sent": T0 + s, "ended": T0 + s + 0.01, "status": 200, "said": "candidate" if i % 10 < w / 10 else "stable"})
    write(d, "rows.jsonl", rows)
    write(d, "timeline.jsonl", [{"at": T0 + s, "weight": "%d/d/good.%d" % (steps[min(s // 25, 2)]["weight"], 2 * min(s // 25, 2) + 1)} for s in range(90)])
    write(d, "driver-events.jsonl", [])
    write(d, "start.json", {"record": {"stepSince": at(0)}})
    write(d, "loadgen.exit", 0)
    write(d, "status-final.json", {"weight": 100, "affected": 0, "record": {
        "plan": {"steps": steps}, "phase": "completed", "since": at(75),
        "verdicts": [{"step": i, "epoch": "good.%d" % (2 * i + 1), "verdict": "pass"} for i in range(3)]}})


def resume_run(d, silent=(0, 0), writers=("a", "b"), refused=()):
    """The good run with its driver "a" killed inside the second step and replaced by "b"."""
    good_run(d, silent)
    write(d, "kill.json", {"podBefore": "a", "podAfter": "b", "phaseAtKill": "observing", "stepAtKill": 1})
    write(d, "driver-events.jsonl", [{"action": "wait", "process": p} for p in ("a", "b")] + [
        {"action": "advance", "epoch": "good.%d" % i, "process": w, **({"error": "conflict"} if w in refused else {})} for i, w in enumerate(writers)])


QUIET = "the client was never silent for more than 2 seconds from the start of the release to the last look at its weight"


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

    # Mutation that turns this red: drop the check of loadgen.exit in judge.
    def test_a_client_that_died_or_ran_out_of_time_fails(self):
        for code in (1, 3, 137):
            self.assertEqual(self.failed(self.judge("failing", client_exit=code)), ["the client sent until it was told to stop"])
        with self.assertRaises(OSError):
            self.judge("failing", client_exit=None)

    # Mutations that turn this red: drop the check of silence; begin it at the first row; end it at the last one.
    def test_a_client_that_was_silent_anywhere_fails(self):
        for run, scenario, spans in ((good_run, "good", ((-1, 3), (8, 18), (24, 27), (60, 63), (79, 82), (86, 99))),
                                     (resume_run, "resume", ((-1, 3), (30, 33), (86, 99))),
                                     (failing_run, "failing", ((-1, 3), (3, 6), (13, 16), (36, 99))),
                                     (frozen_run, "evidence", ((-1, 3), (1, 4.5), (5, 20), (17, 20), (24.5, 27), (26.5, 99))),
                                     (unproven_run, "unproven", ((0, 3.4), (1.2, 3.4), (10, 13), (30, 33), (32, 99)))):
            with tempfile.TemporaryDirectory() as d:
                run(d)
                self.assertEqual(self.failed(check.judge(scenario, d)), [], scenario)
            for silent in spans:
                with self.subTest(scenario=scenario, silent=silent), tempfile.TemporaryDirectory() as d:
                    run(d, silent=silent)
                    self.assertIn(QUIET, self.failed(check.judge(scenario, d)))

    # Mutations that turn this red: count a refused write; count the processes and do not name them.
    def test_both_drivers_have_to_have_written(self):
        name = "the killed driver and its replacement each wrote a decision, and nobody else did"
        for kw in ({"writers": ("b", "b")}, {"writers": ("a", "a")}, {"writers": ("a", "c")}, {"writers": ("a", "b", "c")}, {"refused": ("a",)}):
            with self.subTest(**kw), tempfile.TemporaryDirectory() as d:
                resume_run(d, **kw)
                self.assertEqual(self.failed(check.judge("resume", d)), [name])

    # Mutation that turns this red: drop the check of a failed request.
    def test_an_owed_rollback_needs_a_failed_request_before_the_freeze(self):
        with tempfile.TemporaryDirectory() as d:
            unproven_run(d, failing=False)
            self.assertEqual(self.failed(check.judge("unproven", d)), ["a client request failed after the old revision was stopped and before the release froze"])

    # Mutation that turns this red: take a status of 0 or a word nobody was given for an answer.
    def test_a_request_without_an_answer_fails_every_scenario(self):
        name = "every request was answered, by one of the two deployments or by a server error"
        for run, scenario in ((good_run, "good"), (resume_run, "resume"), (failing_run, "failing"), (frozen_run, "evidence"), (unproven_run, "unproven")):
            for change in ({"status": 0, "said": "TimeoutError"}, {"status": 429, "said": ""}, {"status": 200, "said": ""}):
                with self.subTest(scenario=scenario, **change), tempfile.TemporaryDirectory() as d:
                    run(d)
                    rows = check.lines(d + "/rows.jsonl")
                    # A good answer of the first two seconds, which no check of a single window speaks about.
                    next(r for r in rows[5:] if r["status"] == 200).update(change)
                    write(d, "rows.jsonl", rows)
                    self.assertIn(name, self.failed(check.judge(scenario, d)))

    # Mutation that turns this red: drop stable_again from the evidence scenario.
    def test_a_frozen_release_without_traffic_after_its_rollback_fails(self):
        with tempfile.TemporaryDirectory() as d:
            frozen_run(d, last=21)
            self.assertEqual(self.failed(check.judge("evidence", d)), [
                QUIET,
                "from three seconds after the rollback every answer is the old revision's"])

    # Mutation that turns this red: leave the exception in the worker's thread.
    def test_a_crashed_worker_fails_the_load(self):
        with tempfile.TemporaryDirectory() as d:
            calls = []

            def one(*a):
                calls.append(a)
                if len(calls) == 3:
                    raise MemoryError
                return {"sent": 0}

            argv = ["loadgen.py", "--url", "u", "--key", "k", "--model", "m", "--words", "a", "--rows", d + "/rows", "--stop-file", d + "/stop",
                    "--rate", "200", "--max-s", "20"]
            with mock.patch.object(loadgen, "one", one), mock.patch.object(sys, "argv", argv), mock.patch.object(threading, "excepthook"):
                with self.assertRaises(SystemExit) as e:
                    loadgen.main()
            self.assertEqual(e.exception.code, 4)
            self.assertLess(len(calls), 20)

    # A gateway that is gone holds the requests it had until their timeout.
    # Mutation that turns this red: join each request's thread before the next one starts.
    def test_requests_that_hang_hold_back_no_later_one(self):
        with tempfile.TemporaryDirectory() as d:
            sent, release = [], threading.Event()

            def one(*a):
                sent.append(time.time())
                if len(sent) == 40:
                    release.set()
                release.wait(5)
                return {"sent": sent[-1]}

            argv = ["loadgen.py", "--url", "u", "--key", "k", "--model", "m", "--words", "a", "--rows", d + "/rows", "--stop-file", d + "/stop",
                    "--rate", "100", "--max-s", "1"]
            with mock.patch.object(loadgen, "one", one), mock.patch.object(sys, "argv", argv):
                with self.assertRaises(SystemExit) as e:
                    loadgen.main()
            self.assertEqual(e.exception.code, 3)
            self.assertGreaterEqual(len(sent), 40)
            self.assertLess(sent[39] - sent[0], 2)
            with open(d + "/rows") as rows:
                self.assertEqual(len(rows.readlines()), len(sent))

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
