#!/usr/bin/env python3
"""Runs drive.py's calibration and cells against a real hub and a small stand-in for the cluster, and scores what they wrote.

The stand-in admits, reclaims and places as the registration describes, so this shows that the driver, the hub and the scorer agree on what they
write and read, and it shows nothing about Kueue.
"""
import copy
import datetime
import io
import json
import os
import tempfile
import threading
import time
import unittest
from contextlib import redirect_stdout
from types import SimpleNamespace
from unittest import mock

import cells
import drive
import hub
import score_gpu

STEP = 0.004


def stamp():
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


class Cluster:
    """Two nodes of one GPU, two queues of one GPU each, and jobs that report steps to the hub instead of training."""

    def __init__(self, the_hub, break_job=None):
        self.hub, self.break_job = the_hub, break_job
        self.lock = threading.RLock()
        self.jobs, self.pods, self.loads, self.watches, self.policy, self.count = {}, {}, {}, [], None, 0

    # What drive.py calls.
    def kubectl(self, context, *args, stdin=None):
        done = SimpleNamespace(returncode=0, stdout="", stderr="")
        with self.lock:
            if args[0] == "create":
                for o in json.loads(stdin)["items"]:
                    self.create(o)
            elif args[:2] == ("get", "jobs"):
                done.stdout = json.dumps({"items": list(self.jobs.values())})
            elif args[:2] == ("get", "pods"):
                done.stdout = "\n".join("pod/" + p for p in self.pods)
            elif args[:2] == ("get", "workloads.kueue.x-k8s.io"):
                done.stdout = json.dumps({"items": list(self.loads.values())})
            elif args[:2] == ("delete", "jobs"):
                self.jobs, self.pods, self.loads = {}, {}, {}
            elif args[0] not in ("wait", "delete"):
                raise AssertionError(args)
        return done

    def watch(self, context, kind, resource, sink, lock, selector=()):
        w = SimpleNamespace(kind=kind, sink=sink, start=lambda: self.watches.append(w), is_alive=lambda: True, join=lambda t: None,
                            p=SimpleNamespace(poll=lambda: None, kill=lambda: self.watches.remove(w)))
        return w

    def tell(self, kind, o, change="MODIFIED"):
        for w in list(self.watches):
            if w.kind == kind:
                w.sink.append((time.time(), change, drive.replay.cut(kind, copy.deepcopy(o))))

    def create(self, o):
        if o["kind"] == "ClusterQueue":
            self.policy = o["spec"]["preemption"]["reclaimWithinCohort"]
        if o["kind"] != "Job":
            return
        name, queued = o["metadata"]["name"], o["spec"]["suspend"]
        self.jobs[name] = {**o, "status": {}}
        if queued:
            self.loads[name] = {"metadata": {"name": "job-" + name, "namespace": o["metadata"]["namespace"], "uid": name, "creationTimestamp": stamp(),
                                             "ownerReferences": [{"kind": "Job", "name": name}]}, "status": {"conditions": []}}
            self.tell("Workload", self.loads[name], "ADDED")
        else:
            self.place(name)
        self.settle()

    def condition(self, name, **kw):
        kept = {c["type"]: c for c in self.loads[name]["status"]["conditions"]}
        for t, v in kw.items():
            kept[t] = {"type": t, "status": str(v), "reason": "InCohortReclamation" if t == "Preempted" else "", "message": "", "lastTransitionTime": stamp()}
        self.loads[name]["status"]["conditions"] = list(kept.values())
        self.tell("Workload", self.loads[name])

    def on(self, name, kind="Admitted"):
        return any(c["type"] == kind and c["status"] == "True" for c in self.loads[name]["status"]["conditions"])

    def settle(self):
        def running():
            return [n for n in self.loads if self.on(n) and not self.on(n, "Finished")]
        for n in sorted(self.loads, key=lambda n: n[0] != "o"):
            if self.on(n) or self.on(n, "Finished"):
                continue
            if len(running()) == 2 and n[0] == "o" and self.policy == "Any":
                last = [r for r in running() if r[0] == "b"][-1]
                self.condition(last, Preempted=True)
                self.condition(last, Admitted=False)
                for p in self.pods.values():
                    if p["job"] == last and not p["over"]:
                        p["stop"].set()
            if len(running()) < 2:
                self.condition(n, Admitted=True, Preempted=False)
                self.place(n)

    def place(self, name):
        self.count += 1
        j = self.jobs[name]
        pod = {"metadata": {"name": f"{name}-{self.count}", "namespace": j["metadata"]["namespace"], "uid": str(self.count), "creationTimestamp": stamp(),
                            "labels": {"batch.kubernetes.io/job-name": name}}, "spec": copy.deepcopy(j["spec"]["template"]["spec"]), "status": {}}
        p = self.pods[pod["metadata"]["name"]] = {"job": name, "o": pod, "stop": threading.Event(), "over": False}
        threading.Thread(target=self.train, args=(p, {e["name"]: e.get("value") for e in pod["spec"]["containers"][0]["env"]}), daemon=True).start()

    def train(self, p, env):
        pod, name, cell = p["o"], p["o"]["metadata"]["name"], env["CELL"]
        while sum(not q["over"] and "nodeName" in q["o"]["spec"] for q in list(self.pods.values())) >= 2:
            time.sleep(0.01)
        # Put together here, because the identifier check cannot tell a made-up host name from a real one.
        pod["spec"]["nodeName"] = "-".join(["ip", "10", "0", "0", "1"]) + ".example"
        self.tell("Pod", pod)
        pod["status"] = {"phase": "Running", "containerStatuses": [{"state": {"running": {"startedAt": stamp()}}}]}
        self.tell("Pod", pod)
        seq, step, saved, key = 0, 0, 0, (cell, p["job"])

        def say(event, **f):
            nonlocal seq
            self.hub.add_events(cell, p["job"], name, json.dumps({"event": event, "t": time.time(), "seq": seq, **f}).encode())
            seq += 1
        say("start", node="n" + name, rtt=0.001)
        if env["CKPT"] != "off" and self.saved.get(key):
            step = saved = self.saved[key]
            say("restore", step=step, seconds=0.001)
        say("ready", step=step)
        while env["WAIT_GO"] == "1" if "WAIT_GO" in env else False:
            if cell in self.hub.going:
                break
            time.sleep(0.005)
        while step < int(env["STEPS"]) and not p["stop"].is_set():
            time.sleep(STEP)
            step += 1
            say("step", step=step, dur=STEP, saved=saved)
            if self.break_job == p["job"] and step == 5:
                self.jobs[p["job"]]["status"] = {"conditions": [{"type": "Failed", "status": "True"}]}
                return
            if env["CKPT"] != "off" and step % int(env["CKPT_EVERY"]) == 0:
                self.saved[key] = saved = step
                say("save", step=step, seconds=0.001)
        stopped = step < int(env["STEPS"])
        if stopped and env["CKPT"] == "term":
            self.saved[key] = saved = step
        say("stopped" if stopped else "done", step=step)
        with self.lock:
            pod["status"]["containerStatuses"][0]["state"] = {"terminated": {"exitCode": 143 if stopped else 0, "finishedAt": stamp()}}
            p["over"] = True
            self.tell("Pod", pod)
            self.tell("Pod", pod, "DELETED")
            if not stopped:
                self.jobs[p["job"]]["status"] = {"conditions": [{"type": "Complete", "status": "True"}]}
                if p["job"] in self.loads:
                    self.condition(p["job"], Finished=True)
            self.settle()

    saved = None


class Drive(unittest.TestCase):
    def setUp(self):
        t = tempfile.TemporaryDirectory()
        self.addCleanup(t.cleanup)
        self.out = os.path.join(t.name, "out")
        os.makedirs(self.out)
        self.hub, server = hub.serve(os.path.join(t.name, "hub"), 0)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        url = f"http://127.0.0.1:{server.server_address[1]}"
        os.environ["FAKE_CARDS"] = "1"
        self.addCleanup(os.environ.pop, "FAKE_CARDS")
        threading.Thread(target=self.hub.sample, args=(url + "/fake/metrics",), daemon=True).start()
        for p in (mock.patch.object(drive, "HUB", url), mock.patch.object(drive, "REHEARSAL", True), mock.patch.object(drive, "PER_NODE", 1),
                  mock.patch.dict(os.environ, {"SCHED_IMAGE": "img", "DEADLINE": str(time.time() + 9999), "SCHED_WORK_S": "4", "SCHED_ARMS": "any-interval never-off any-term"})):
            p.start()
            self.addCleanup(p.stop)

    def cluster(self, **kw):
        c = Cluster(self.hub, **kw)
        c.saved = {}
        for p in (mock.patch.object(drive, "kubectl", c.kubectl), mock.patch.object(drive.replay, "Watch", c.watch)):
            p.start()
            self.addCleanup(p.stop)
        return c

    def test_what_the_driver_writes_is_what_the_scorer_reads(self):
        self.cluster()
        said = io.StringIO()
        # Longer than the other tests' cells, because one reading a second leaves too much of a 4 s cell unread.
        with redirect_stdout(said), mock.patch.dict(os.environ, {"SCHED_WORK_S": "20"}):
            drive.calibrate("ctx", self.out)
            drive.run("ctx", self.out)
        c = score_gpu.Cell(os.path.join(self.out, "cells", "r1-any-interval"))
        self.assertEqual(c.reclaimed, ["b1"])
        self.assertTrue(0 < c.again["b1"] <= c.config["every"], c.again)
        self.assertGreater(c.gpu_time()["busy"], 0)
        self.assertEqual(score_gpu.Cell(os.path.join(self.out, "cells", "r1-any-term")).again["b1"], 0)
        never = score_gpu.Cell(os.path.join(self.out, "cells", "r1-never-off"))
        self.assertEqual(never.reclaimed, [])
        self.assertGreater(never.admission_waits()["o0"], 1)
        # A node's name carries its address, so none may be in what is kept.
        for root, _, files in os.walk(self.out):
            for n in files:
                with open(os.path.join(root, n), encoding="utf-8") as f:
                    self.assertNotIn("ip-10-0", f.read(), n)
        # Three arms are not the study, and the scorer says so instead of judging them.
        with redirect_stdout(said):
            self.assertEqual(score_gpu.main(self.out), 2)
        self.assertIn("r3-any-off is missing", said.getvalue())

    def test_a_job_that_fails_stops_the_session_at_once(self):
        self.cluster(break_job="b0")
        with open(os.path.join(self.out, "config.json"), "w", encoding="utf-8") as f:
            json.dump(cells.config(STEP, 4), f)
        began = time.time()
        with self.assertRaisesRegex(drive.Stop, "a job failed"):
            drive.run("ctx", self.out)
        self.assertLess(time.time() - began, 60)
        # What was recorded until then is kept.
        self.assertTrue(os.path.exists(os.path.join(self.out, "cells", "r1-any-interval", "events.jsonl")))

    def test_a_cell_whose_gpu_use_was_not_read_is_the_last_one_bought(self):
        self.cluster()
        with open(os.path.join(self.out, "config.json"), "w", encoding="utf-8") as f:
            json.dump(cells.config(STEP, 4), f)
        real = score_gpu.Cell.gpu_time
        with mock.patch.object(score_gpu.Cell, "gpu_time", lambda c: {**real(c), "used_share": None}), self.assertRaisesRegex(drive.Stop, "the GPU use could not be read"):
            drive.run("ctx", self.out)
        self.assertEqual(os.listdir(os.path.join(self.out, "cells")), ["r1-any-interval"])

    def test_a_cell_whose_freed_gpu_was_not_read_is_the_last_one_bought(self):
        self.cluster()
        with open(os.path.join(self.out, "config.json"), "w", encoding="utf-8") as f:
            json.dump(cells.config(STEP, 20), f)
        with mock.patch.object(score_gpu.Cell, "reclaim_latency", lambda c: None), self.assertRaisesRegex(drive.Stop, "reclaimed GPUs were free could not be read"):
            drive.run("ctx", self.out)
        self.assertEqual(os.listdir(os.path.join(self.out, "cells")), ["r1-any-interval"])

    def test_no_cell_begins_that_could_not_end_before_the_deadline(self):
        self.cluster()
        with open(os.path.join(self.out, "config.json"), "w", encoding="utf-8") as f:
            json.dump(cells.config(STEP, 4), f)
        with mock.patch.dict(os.environ, {"DEADLINE": str(time.time() + cells.CELL_S)}), self.assertRaisesRegex(drive.Stop, "no time is left"):
            drive.run("ctx", self.out)
        self.assertFalse(os.path.exists(os.path.join(self.out, "cells")))


if __name__ == "__main__":
    unittest.main()
