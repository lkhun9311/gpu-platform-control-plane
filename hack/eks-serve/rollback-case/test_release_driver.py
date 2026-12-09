"""Pins when a trial stamps its rollback time.

    cd hack/eks-serve/rollback-case && python3 -m unittest test_release_driver
"""

import shutil
import tempfile
import threading
import time
import types
import unittest

import engine_stub
import release_driver


class SlowReleaseArm:
    """An arm whose release is still waiting for its API answer when the detector fires."""

    def __init__(self, release_s):
        self.release_s, self.rollback_called = release_s, None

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
        return True, {}


class RollbackTime(unittest.TestCase):
    def test_t_rb_is_when_the_rollback_is_issued_not_when_it_was_triggered(self):
        # The engine answers wrong from the start, so the detector fires about a second into a 3 s release.
        server = engine_stub.serve("bad", 0, 0.0, "test")
        server.daemon_threads, server.block_on_close = True, False
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        out = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, out)
        cfg = dict(rate=10.0, baseline_s=0.2, window_s=0.5, post_s=2.5, max_after_rb_s=2.0, detect_timeout_s=5.0,
                   never_bad_s=10.0, k=2, timeout_s=2.0, max_tokens=16)
        a = types.SimpleNamespace(arm="T", trial=0, seed=1, url=f"http://127.0.0.1:{server.server_address[1]}",
                                  model="m", late_ids="", late_by=0.0, **cfg)
        arm = SlowReleaseArm(3.0)
        trial = release_driver.run_trial(arm, a, out)
        self.assertEqual(trial["rollback_reason"], "detector")
        self.assertLess(trial["t_trigger"], trial["release"]["ack"])
        self.assertGreaterEqual(trial["t_rb"], trial["release"]["ack"])
        self.assertEqual(trial["rollback"]["issued"], trial["t_rb"])
        self.assertGreaterEqual(arm.rollback_called, trial["t_rb"])
        self.assertLess(arm.rollback_called - trial["t_rb"], 0.5)


if __name__ == "__main__":
    unittest.main()
