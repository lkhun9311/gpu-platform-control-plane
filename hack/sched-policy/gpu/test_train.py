#!/usr/bin/env python3
"""Trains on the CPU against a real hub, stops the job and carries it on.

It needs torch, which `make scorer-tests` does not have, so it runs in the CPU training image:
  docker run --rm --network none -v "$PWD/hack/sched-policy:/s:ro" -w /s/gpu -e PYTHONDONTWRITEBYTECODE=1 distributed-restart:torch251 python -m unittest test_train
With RECORD set to a file it also writes the events of the interval case, which test_gpu.py reads as the trainer's own format.
"""
import importlib.util
import json
import os
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest

import hub

HERE = os.path.dirname(os.path.abspath(__file__))


@unittest.skipUnless(importlib.util.find_spec("torch"), "torch is not installed here")
class Train(unittest.TestCase):
    def setUp(self):
        self.data = tempfile.TemporaryDirectory()
        self.hub, self.server = hub.serve(self.data.name, 0)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.data.cleanup()

    def start(self, cell, pod, ckpt, steps=60, every=10, **env):
        env = {**os.environ, "HUB": self.url, "CELL": cell, "JOB": "b0", "POD_NAME": pod, "NODE_NAME": "w1", "STEPS": str(steps), "CKPT": ckpt,
               "CKPT_EVERY": str(every), "MODEL": "tiny", **env}
        return subprocess.Popen([sys.executable, os.path.join(HERE, "train.py")], env=env, stderr=subprocess.PIPE, text=True)

    def events(self, cell):
        with open(os.path.join(self.data.name, "events", cell + ".jsonl"), encoding="utf-8") as f:
            return [json.loads(x) for x in f]

    def until(self, cell, test):
        end = time.time() + 60
        while not (cell in self.hub.jobs and test(self.hub.jobs[cell].get("b0", {}))):
            self.assertLess(time.time(), end, self.hub.jobs)
            time.sleep(0.01)

    def stopped_and_carried_on(self, ckpt):
        """The events of a job stopped at step 25 or a little later, and of the one that carries it on."""
        p = self.start(ckpt, "b0-first", ckpt, steps=4000 if ckpt == "off" else 400, every=100)
        self.until(ckpt, lambda s: s.get("step", 0) >= 125)
        p.send_signal(signal.SIGTERM)
        self.assertEqual(p.wait(30), 143, p.stderr.read())
        p.stderr.close()
        first = self.events(ckpt)
        q = self.start(ckpt, "b0-second", ckpt, steps=400, every=100)
        self.assertEqual(q.wait(60), 0, q.stderr.read())
        q.stderr.close()
        return first, self.events(ckpt)[len(first):]

    def whole_digest(self):
        p = self.start("whole", "b0-whole", "off", steps=400)
        self.assertEqual(p.wait(60), 0, p.stderr.read())
        p.stderr.close()
        return self.events("whole")[-1]["digest"]

    def test_without_checkpoints_it_starts_again_and_ends_the_same(self):
        first, second = self.stopped_and_carried_on("off")
        self.assertEqual([e["event"] for e in first if e["event"] not in ("step",)], ["start", "ready", "sigterm", "stopped"])
        self.assertEqual(next(e["step"] for e in second if e["event"] == "step"), 1)
        self.assertEqual(second[-1]["digest"], self.whole_digest())

    def test_an_interval_checkpoint_loses_the_steps_since_the_last_save(self):
        first, second = self.stopped_and_carried_on("interval")
        stop = first[-1]
        self.assertEqual((stop["event"], stop["saved"]), ("stopped", stop["step"] // 100 * 100))
        self.assertEqual(next(e["step"] for e in second if e["event"] == "restore"), stop["saved"])
        self.assertEqual(next(e["step"] for e in second if e["event"] == "step"), stop["saved"] + 1)
        # The same end as a run nobody stopped: the weights, the optimiser and the data order all came back.
        self.assertEqual(second[-1]["digest"], self.whole_digest())
        if os.environ.get("RECORD"):
            with open(os.environ["RECORD"], "w", encoding="utf-8") as f:
                f.writelines(json.dumps(e) + "\n" for e in first + second if e["event"] != "step" or e["step"] % 100 in (0, 1))

    def test_a_last_save_loses_nothing(self):
        first, second = self.stopped_and_carried_on("term")
        self.assertEqual(first[-1]["saved"], first[-1]["step"])
        self.assertEqual(next(e["step"] for e in second if e["event"] == "step"), first[-1]["step"] + 1)
        self.assertEqual(second[-1]["digest"], self.whole_digest())

    def test_a_stop_while_waiting_for_the_start_leaves_at_once(self):
        p = self.start("wait", "b0-w", "off", WAIT_GO="1")
        self.until("wait", lambda s: s.get("event") == "ready")
        p.send_signal(signal.SIGTERM)
        self.assertEqual(p.wait(10), 143)
        p.stderr.close()
        self.assertNotIn("step", [e["event"] for e in self.events("wait")])

    def test_a_node_without_its_gpu_is_a_failure(self):
        p = self.start("gpu", "b0-g", "off", NEED_CUDA="1")
        self.assertEqual(p.wait(30), 3)
        p.stderr.close()
        self.assertEqual(self.events("gpu")[-1]["why"], "no CUDA device")

    def test_a_broken_store_is_not_read_as_nothing_saved(self):
        d = os.path.join(self.data.name, "ckpt", "bad", "b0")
        os.makedirs(os.path.join(d, "00000010"))
        p = self.start("bad", "b0-b", "interval")
        self.assertNotIn(p.wait(30), (0, 143))
        p.stderr.close()
        self.assertNotIn("step", [e["event"] for e in self.events("bad")])


if __name__ == "__main__":
    unittest.main()
