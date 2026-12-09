"""Pins when a trial stamps its release and rollback times, and that a trial keeps its files whatever goes wrong.

    cd hack/eks-serve/rollback-case && python3 -m unittest test_release_driver
"""

import io
import json
import os
import shutil
import tempfile
import threading
import time
import types
import unittest
import unittest.mock

import engine_stub
import release_driver


class SlowReleaseArm:
    """An arm whose release is still waiting for its API answer when the detector fires."""

    def __init__(self, release_s, reset_error=None):
        self.release_s, self.rollback_called, self.reset_error = release_s, None, reset_error

    def prepare(self):
        pass

    def release(self):
        time.sleep(self.release_s)
        return {"status": 200}

    def rollback(self):
        self.rollback_called = time.time()
        return {"status": 200}

    def sample(self):
        return {"ok": True}

    def reset_ok(self):
        if self.reset_error:
            raise self.reset_error
        return True, {}


class RollbackTime(unittest.TestCase):
    def trial(self, worker_delay_s=0.0, late_worker="rollback", arm=None, **over):
        """Runs a trial whose release takes 3 s, so the detector fires about a second before the release answers."""
        server = engine_stub.serve("bad", 0, 0.0, "test")
        server.daemon_threads, server.block_on_close = True, False
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        out = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, out)
        cfg = dict(rate=10.0, baseline_s=0.2, window_s=0.5, post_s=2.5, max_after_rb_s=2.0, detect_timeout_s=5.0,
                   never_bad_s=10.0, k=2, timeout_s=2.0, max_tokens=16)
        cfg.update(over)
        a = types.SimpleNamespace(arm="T", trial=0, seed=1, url=f"http://127.0.0.1:{server.server_address[1]}",
                                  model="m", late_ids="", late_by=0.0, **cfg)
        arm = arm or SlowReleaseArm(3.0)
        self.out = out
        real = threading.Thread

        class Late(real):
            """Starts one worker late, as a loaded scheduler might."""

            def run(self):
                if self._args and self._args[0] == late_worker:
                    time.sleep(worker_delay_s)
                super().run()

        with unittest.mock.patch.object(release_driver.threading, "Thread", Late):
            trial = release_driver.run_trial(arm, a, out)
        return arm, trial

    def test_t_rb_is_when_the_rollback_is_issued_not_when_it_was_triggered(self):
        arm, trial = self.trial()
        self.assertEqual(trial["rollback_reason"], "detector")
        self.assertLess(trial["t_trigger"], trial["release"]["ack"])
        self.assertGreaterEqual(trial["t_rb"], trial["release"]["ack"])
        self.assertEqual(trial["rollback"]["issued"], trial["t_rb"])
        self.assertGreaterEqual(arm.rollback_called, trial["t_rb"])
        self.assertLess(arm.rollback_called - trial["t_rb"], 0.5)

    def test_t_rb_is_stamped_by_a_late_worker_not_before_it_ran(self):
        arm, trial = self.trial(worker_delay_s=1.0)
        self.assertEqual(trial["rollback"]["issued"], trial["t_rb"])
        self.assertLess(arm.rollback_called - trial["t_rb"], 0.5)


    def test_the_detector_is_armed_when_the_release_is_issued_not_before_its_worker_ran(self):
        # Every answer is wrong, so a baseline answer that ended while the release worker waited to start once fired
        # the detector before the release existed.
        arm, trial = self.trial(worker_delay_s=1.0, late_worker="release")
        self.assertEqual(trial["t_rel"], trial["release"]["issued"])
        self.assertGreaterEqual(trial["t_first_bad_end"], trial["t_rel"])
        self.assertGreaterEqual(trial["t_det"], trial["t_rel"])

    def test_a_release_still_running_gets_no_competing_rollback(self):
        arm, trial = self.trial(arm=SlowReleaseArm(6.0), never_bad_s=1.0)
        self.assertIn("still running", trial["unresolved"])
        self.assertIsNone(arm.rollback_called)
        self.assertIsNone(trial["t_rb"])
        with open(os.path.join(self.out, "trial.json")) as f:
            self.assertIn("unresolved", json.load(f))

    def test_an_unverifiable_reset_keeps_the_trial_and_fails_it(self):
        arm, trial = self.trial(arm=SlowReleaseArm(0.5, reset_error=RuntimeError("GET deployment: None")))
        self.assertFalse(trial["reset_ok"])
        self.assertIn("GET deployment", trial["reset_detail"]["error"])
        with open(os.path.join(self.out, "trial.json")) as f:
            self.assertIn("t_rb", json.load(f))
        for name in ("requests.jsonl", "readiness.jsonl"):
            with open(os.path.join(self.out, name)) as f:
                self.assertIn("trailer", f.read().splitlines()[-1])


class SamplerStop(unittest.TestCase):
    def test_a_sample_that_outlives_stop_is_not_written_after_it(self):
        class SlowArm:
            def sample(self):
                time.sleep(1.0)
                return {"ok": True}

        out = io.StringIO()
        sampler = release_driver.Sampler(SlowArm(), out)
        sampler.start()
        time.sleep(0.2)
        self.assertFalse(sampler.stop(join_s=0.1))
        count, written = sampler.count, out.getvalue()
        time.sleep(1.5)
        self.assertEqual((sampler.count, out.getvalue()), (count, written))


class SlowRollbackArm(SlowReleaseArm):
    def rollback(self):
        self.rollback_called = time.time()
        time.sleep(8.0)
        return {"status": 200}


class RollbackBudget(RollbackTime):
    def test_a_rollback_gets_what_is_left_of_its_budget_not_a_second_one(self):
        arm, trial = self.trial(arm=SlowRollbackArm(0.5), max_after_rb_s=2.0)
        self.assertIn("rollback was still running", trial["unresolved"])
        self.assertNotIn("ack", trial["rollback"])
        # The observation loop wakes once a second, so it stops between 2 and 3 s after t_rb; a second budget would
        # hold the traffic running to at least 4 s.
        self.assertLess(trial["t_stop"] - trial["t_rb"], 3.5)


class SustainedRecheck(unittest.TestCase):
    def test_a_window_judged_before_a_late_record_arrived_is_flagged(self):
        # The driver saw the correct requests at 1 and 70 and declared recovery from 1; the wrong answer sent at 2 was
        # still waiting behind a slow flush.
        records = [dict(sent=1.0, correct=True), dict(sent=2.0, correct=False), dict(sent=70.0, correct=True)]

        class Loop:
            lock, count = threading.Lock(), 3

            def stop(self):
                return 0

        class Sampler:
            count = 0

            def stop(self):
                return True

        out = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, out)
        trial = {"t_rel": 0.0, "t_rb": 0.5, "events": []}
        cfg = dict(release_driver.REGISTERED, window_s=60.0)
        release_driver.finish_trial(trial, SlowReleaseArm(0), Loop(), Sampler(), threading.Lock(), records, cfg,
                                    io.StringIO(), io.StringIO(), out, 1.0)
        self.assertEqual((trial["t_sus_driver"], trial["t_sus_all_records"]), (1.0, 70.0))
        self.assertTrue(trial["t_sus_disagrees"])

    def test_a_censored_live_result_is_rechecked_too(self):
        records = [dict(sent=1.0, correct=True), dict(sent=70.0, correct=True)]

        class Loop:
            lock, count = threading.Lock(), 2

            def stop(self):
                return 0

        class Sampler:
            count = 0

            def stop(self):
                return True

        out = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, out)
        trial = {"t_rel": 0.0, "t_rb": 0.5, "events": []}
        cfg = dict(release_driver.REGISTERED, window_s=60.0)
        release_driver.finish_trial(trial, SlowReleaseArm(0), Loop(), Sampler(), threading.Lock(), records, cfg,
                                    io.StringIO(), io.StringIO(), out, None)
        self.assertEqual((trial["t_sus_driver"], trial["t_sus_all_records"]), (None, 1.0))
        self.assertTrue(trial["t_sus_disagrees"])


class ArmTRollback(unittest.TestCase):
    def test_a_rollback_with_no_version_2_leaves_no_park_behind(self):
        # A release that failed before creating version 2 still gets a rollback from run_trial.
        repo = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, repo)
        os.makedirs(os.path.join(repo, "qwen", "1"))
        arm = release_driver.ArmT("http://unused", repo, "qwen", repo, None)
        with self.assertRaises(FileNotFoundError):
            arm.rollback()
        self.assertEqual(os.listdir(repo), ["qwen"])

if __name__ == "__main__":
    unittest.main()
