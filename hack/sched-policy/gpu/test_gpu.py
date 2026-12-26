#!/usr/bin/env python3
"""Tests of the GPU study's cells, hub, aggregation and scorer.

The fixtures are written in the producers' own formats.
Workload and Pod events are recorded lines of the kind study's watch with their names and times replaced, the trainer's are checked against
testdata/train-events.jsonl, which the trainer wrote, and the GPU readings follow the template read out of the pinned exporter binary
(internal/queuelab/dcgm_test.go says how); no scrape of a real card is in this repository, so that shape is rendered and not captured.
"""
import copy
import datetime
import hashlib
import io
import json
import os
import re
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from contextlib import redirect_stdout

import cells
import hub
import score_gpu
import usage

HERE = os.path.dirname(os.path.abspath(__file__))
T0 = 1_798_000_000.0
STEP = 0.1  # seconds
CONFIG = cells.config(STEP, 240)


def recorded():
    """A Workload and a Pod event as the kind study's watch wrote them."""
    with open(os.path.join(HERE, "../runs/20261224-run1/quota/give-back-singles.jsonl"), encoding="utf-8") as f:
        events = [json.loads(x) for x in f][1:]
    return next(e for e in events if e["kind"] == "Workload"), next(e for e in events if e["kind"] == "Pod" and e["node"])


WORKLOAD, POD = recorded()


def reading(device, util, mib, pod=None, ns=None, model="Tesla T4"):
    labels = f'gpu="0",UUID="{device}",pci_bus_id="00000000:00:1E.0",device="nvidia0",modelName="{model}",Hostname="-"'
    if pod:
        labels += f',container="train",namespace="{ns}",pod="{pod}"'
    return f"DCGM_FI_DEV_GPU_UTIL{{{labels}}} {util}\nDCGM_FI_DEV_FB_USED{{{labels}}} {mib}"


class Made:
    """One cell of the 2x1 or 2x4 shape as the study expects it, written out so that a test can change one thing."""

    def __init__(self, name, rep=1, shape="2x1", hold=2.0, start=15.0, slow=1.0):
        self.arm, self.n = cells.arm(name), cells.SHAPES[shape]
        self.watch, self.events, self.dcgm, self.held = [], [], [], []
        self.start, self.slow, self.name = start, slow, name
        self.head = {"cell": f"r{rep}-{name}", "rep": rep, "arm": name, "shape": shape, "rehearsal": False, "config": CONFIG, "stuck": None, "broken_watches": [],
                     "clock": [{"offset": 0.0, "rtt": 0.02}] * 2}
        lent, asked = cells.borrowers(self.n), cells.owners(self.n, self.arm["whole"])
        self.head["succeeded"] = {j: True for j in lent + asked}
        go = T0 + 20
        self.request = go + (CONFIG["trigger"] + 2) * STEP * slow + (3 * 0.5 if self.arm["ckpt"] != "off" else 0)
        self.head.update(request=self.request, request_done=self.request + 0.2)
        reclaimed = [] if self.arm["policy"] == "never" else lent[self.n:]
        back = None
        for i, b in enumerate(lent):
            self.load(b, T0, True)
            if b in reclaimed:
                self.load(b, self.request + 0.1, False, preempted=True)
                at = self.request + 0.1
                last = self.train(b, "1", i, T0 + 1, go, 0, at, hold)[0]
            else:
                back = self.train(b, "1", i, T0 + 1, go, 0)[2]
                self.load(b, back + 1, True, finished=True)
        first = back + 1.5 if self.arm["policy"] == "never" else self.request + 0.2
        placed = back + 1.5 if self.arm["policy"] == "never" or self.arm["whole"] else self.request + hold + 0.6
        for i, o in enumerate(asked):
            self.load(o, first, True)
            end = self.train(o, "1", self.n + i if not self.arm["whole"] else 0, placed, None, 0, owner=True)[2]
            self.load(o, end + 1, True, finished=True)
        for i, b in enumerate(reclaimed):
            # The device of the owner that ended, or of the borrower that stayed.
            at = max(back, end) + 2
            self.load(b, at, True)
            done = self.train(b, "2", self.n + i, at, None, {"off": 0, "interval": CONFIG["trigger"] // CONFIG["every"] * CONFIG["every"]}.get(self.arm["ckpt"], last))[2]
            self.load(b, done + 1, True, finished=True)
        self.readings()

    def load(self, job, at, admitted, preempted=False, finished=False):
        e = copy.deepcopy(WORKLOAD)
        types = {"Admitted": admitted, "Preempted": preempted, "Finished": finished}
        e.update(t=at, name="job-" + job, job=job, namespace="tenant-y" if job[0] == "o" else "tenant-x")
        e["conditions"] = [{"type": k, "status": str(v), "reason": "InCohortReclamation" if k == "Preempted" else "", "message": "", "lastTransitionTime": None} for k, v in types.items()]
        self.watch.append(e)

    def pod(self, name, job, at, change, state, cards):
        e = copy.deepcopy(POD)
        e.update(t=at, change=change, name=name, job=job, node="n1", namespace="tenant-y" if job[0] == "o" else "tenant-x", state=state, cards=cards)
        self.watch.append(e)

    def train(self, job, attempt, device, placed, go, step, stop=None, hold=0.0, owner=False):
        """One Pod from its placement to its end; returns its last step, what it saved and its end."""
        pod, ckpt = f"{job}-{attempt}", "off" if owner else self.arm["ckpt"]
        cards = self.n if owner and self.arm["whole"] else 1
        steps, seq, saved = CONFIG["owner_steps" if owner else "steps"], 0, step

        def say(event, t, **fields):
            nonlocal seq
            self.events.append({"job": job, "pod": pod, "event": event, "t": t, "seq": seq, **fields})
            seq += 1

        self.pod(pod, job, placed, "MODIFIED", None, cards)
        self.pod(pod, job, placed + 1, "MODIFIED", {"running": {"startedAt": "x"}}, cards)
        say("start", placed + 1.5, node="n1", ckpt=ckpt, every=CONFIG["every"], steps=steps, offset=0.0, rtt=0.01)
        t = go or placed + self.start
        if step:
            say("restore", t - 1, step=step, seconds=0.5, bytes=1)
        say("ready", t, step=step, device="Tesla T4", cards=cards, torch="2.5.1")
        while step < steps and not (stop and t + STEP * self.slow > stop):
            t, step = t + STEP * self.slow, step + 1
            say("step", t, step=step, dur=STEP * self.slow, saved=saved, loss=1.0)
            if ckpt != "off" and step % CONFIG["every"] == 0 and step < steps:
                t, saved = t + 0.5, step
                say("save", t, step=step, seconds=0.5, bytes=1, why="interval")
        if stop:
            say("sigterm", stop, step=step)
            if ckpt == "term":
                saved = step
                say("save", stop + 0.5, step=step, seconds=0.5, bytes=1, why="term")
            say("stopped", stop + 0.6, step=step, saved=saved)
            end = stop + hold
        else:
            say("done", t + 0.01, step=step, digest="d")
            end = t + 1
        # The kubelet writes whole seconds, and the watch hears of the end after them.
        said = datetime.datetime.fromtimestamp(int(end), datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        self.pod(pod, job, end, "MODIFIED", {"terminated": {"exitCode": 143 if stop else 0, "finishedAt": said}}, cards)
        self.pod(pod, job, end + 0.5, "DELETED", {"terminated": {"exitCode": 143 if stop else 0, "finishedAt": said}}, cards)
        for c in range(cards):
            self.held.append((device + c, pod, "tenant-y" if owner else "tenant-x", placed, end))
        return step, saved, end

    def readings(self):
        for i in range(int(max(h[4] for h in self.held) - T0) + 5):
            t, rows = T0 + i + 0.5, []
            for d in range(2 * self.n):
                on = [h for h in self.held if h[0] == d and h[3] <= t < h[4]]
                assert len(on) <= 1, on
                rows.append(reading(f"GPU-{d}", 97, 900, on[0][1], on[0][2]) if on else reading(f"GPU-{d}", 0, 3))
            self.dcgm.append({"t": t, "target": 0, "text": "\n".join(rows)})

    def write(self, run):
        d = os.path.join(run, "cells", self.head["cell"])
        os.makedirs(d)
        with open(os.path.join(d, "cell.json"), "w", encoding="utf-8") as f:
            json.dump(self.head, f)
        for name, rows in (("watch", sorted(self.watch, key=lambda e: e["t"])), ("events", self.events), ("dcgm", self.dcgm)):
            with open(os.path.join(d, name + ".jsonl"), "w", encoding="utf-8") as f:
                f.writelines(json.dumps(r) + "\n" for r in rows)
        return d


class Temp(unittest.TestCase):
    def setUp(self):
        t = tempfile.TemporaryDirectory()
        self.addCleanup(t.cleanup)
        self.run_dir = t.name

    def cell(self, made):
        return score_gpu.Cell(made.write(self.run_dir))


class Usage(unittest.TestCase):
    POD = ("tenant-x", "b0-1")

    def series(self, rows):
        return {"GPU-0": [(t, {"pod": p, "util": u, "mib": m, "model": "Tesla T4"}) for t, p, u, m in rows]}

    def test_the_exporters_format_is_read_with_a_comma_in_a_model_and_an_idle_card(self):
        got = usage.parse(reading("GPU-a", 97, 900, "b0-1", "tenant-x", model="NVIDIA A100, MIG 1g.5gb") + "\n# HELP x\n" + reading("GPU-b", 0, 3))
        self.assertEqual(got["GPU-a"], {"pod": self.POD, "util": 97.0, "mib": 900.0, "model": "NVIDIA A100, MIG 1g.5gb"})
        self.assertEqual((got["GPU-b"]["pod"], got["GPU-b"]["util"]), (None, 0.0))

    def test_a_blank_reading_is_no_reading(self):
        self.assertIsNone(usage.parse(reading("GPU-a", "9223372036854775794", 3))["GPU-a"]["util"])
        self.assertIsNone(usage.parse(reading("GPU-a", "NaN", 3))["GPU-a"]["util"])

    def test_a_device_read_twice_in_a_scrape_is_refused(self):
        with self.assertRaises(usage.Unreadable):
            usage.parse(reading("GPU-a", 1, 3) + "\n" + reading("GPU-a", 2, 3))

    def test_use_is_the_share_of_the_time_that_was_read(self):
        s = self.series([(t, self.POD, 50 if t < 5 else 100, 900) for t in range(10)])
        u = usage.used(s, self.POD, 0, 10)
        self.assertEqual((u["allocated"], u["covered"], u["busy"], u["gap"], u["ratio"]), (10, 10, 7.5, 0, 0.75))

    def test_a_missing_series_is_a_gap_and_never_a_zero(self):
        u = usage.used({}, self.POD, 0, 10)
        self.assertEqual((u["busy"], u["gap"], u["ratio"]), (0.0, 10.0, None))
        # Half of the readings are gone: the rest say 100, and neither 50 nor 100 may be reported for the whole.
        s = self.series([(t, self.POD, 100, 900) for t in range(0, 20) if t < 5 or t >= 15])
        u = usage.used(s, self.POD, 0, 20)
        self.assertEqual((u["covered"], u["gap"], u["ratio"]), (12.0, 8.0, None))
        # A short hole leaves the figure of the time that was read, with the hole beside it.
        s = self.series([(t, self.POD, 80, 900) for t in range(100) if not 40 <= t < 47])
        u = usage.used(s, self.POD, 0, 100)
        self.assertEqual((u["gap"], round(u["ratio"], 6)), (5.0, 0.8))

    def test_time_a_reading_gives_to_another_pod_is_not_this_pods(self):
        s = self.series([(t, self.POD if t >= 2 else ("tenant-y", "o0-1"), 100, 900) for t in range(40)])
        u = usage.used(s, self.POD, 0, 40)
        self.assertEqual((u["covered"], u["gap"]), (38, 2))

    def test_a_pod_on_more_devices_than_it_asked_for_is_refused(self):
        s = self.series([(t, self.POD, 1, 1) for t in range(5)])
        s["GPU-1"] = s["GPU-0"]
        with self.assertRaises(usage.Unreadable):
            usage.used(s, self.POD, 0, 5)
        self.assertEqual(usage.used(s, self.POD, 0, 5, cards=2)["gap"], 0)

    def test_a_device_is_free_when_its_memory_is_empty_or_the_next_pod_has_it(self):
        rows = [(t, self.POD, 90, 900) for t in range(5)]
        self.assertEqual(usage.free_after(self.series(rows + [(5, None, 0, 900), (6, None, 0, 3)]), self.POD, 2), (5, 6))
        self.assertEqual(usage.free_after(self.series(rows + [(5, ("tenant-y", "o0-1"), 0, 900)]), self.POD, 2), (4, 5))

    def test_a_device_is_not_called_free_when_the_readings_stop(self):
        rows = [(t, self.POD, 90, 900) for t in range(5)]
        self.assertIsNone(usage.free_after(self.series(rows), self.POD, 2))
        self.assertIsNone(usage.free_after(self.series(rows + [(5, None, 0, None)]), self.POD, 2))
        # A reading that does not say whether the memory is empty is no sign that the Pod was still there.
        self.assertIsNone(usage.free_after(self.series(rows + [(30, None, 0, None), (31, None, 0, 3)]), self.POD, 2))
        self.assertIsNone(usage.free_after(self.series(rows + [(30, None, 0, 3)]), self.POD, 2))
        self.assertIsNone(usage.free_after({}, self.POD, 2))


class Scoring(Temp):
    def test_the_fixture_has_the_trainers_own_keys(self):
        with open(os.path.join(HERE, "testdata/train-events.jsonl"), encoding="utf-8") as f:
            real = {e["event"]: set(e) for e in map(json.loads, f)}
        made = {e["event"]: set(e) for e in Made("any-interval").events}
        self.assertEqual(made, real)

    def test_an_interval_cell(self):
        c = self.cell(Made("any-interval"))
        self.assertEqual(c.reclaimed, ["b1"])
        self.assertAlmostEqual(c.admission_waits()["o0"], 0.2, places=3)
        # Placed 2.6 s after the request, 15 s to be ready and one step.
        self.assertAlmostEqual(c.execution_waits()["o0"], 0.2 + 2.4 + 15 + 0.1, delta=0.5)
        # The third save was the last one, and a step more may have ended before the stop.
        self.assertIn(c.again["b1"] - (c.at_request["b1"] - 3 * CONFIG["every"]), (0, 1))
        lo, hi = c.reclaim_latency()
        self.assertTrue(0 < lo < hi < 5, (lo, hi))
        g = c.gpu_time()
        self.assertAlmostEqual(g["useful"], (2 * CONFIG["steps"] + CONFIG["owner_steps"]) * STEP, places=3)
        self.assertAlmostEqual(g["again"], c.again["b1"] * STEP, places=3)
        self.assertLess(g["useful"] + g["again"] + g["saving"], g["allocated"])
        self.assertAlmostEqual(g["used_share"], 0.97, places=6)

    def test_what_is_lost_by_mode(self):
        off, term = self.cell(Made("any-off")), self.cell(Made("any-term"))
        self.assertIn(off.again["b1"] - off.at_request["b1"], (0, 1))
        self.assertGreaterEqual(off.again["b1"], CONFIG["trigger"])
        self.assertEqual(term.again["b1"], 0)

    def test_an_owner_waits_for_a_borrower_when_nothing_is_reclaimed(self):
        c = self.cell(Made("never-off"))
        self.assertGreater(c.admission_waits()["o0"], 100)
        self.assertIsNone(c.reclaim_latency())
        self.assertEqual(c.again, {"b0": 0, "b1": 0, "o0": 0})

    def refused(self, kind, words, name="any-interval", **change):
        made = Made(name)
        for k, v in change.items():
            v(made) if callable(v) else made.head.update({k: v})
        with tempfile.TemporaryDirectory() as run, self.assertRaises(kind) as e:
            score_gpu.Cell(made.write(run))
        self.assertIn(words, str(e.exception))
        self.assertEqual(type(e.exception), kind)

    def test_cells_that_are_no_result(self):
        no = score_gpu.NoResult
        self.refused(no, "stuck=late", stuck="late")
        self.refused(no, "broken=['Pod']", broken_watches=["Pod"])
        self.refused(no, "the jobs ended as", succeeded={"b0": True, "b1": False, "o0": True})
        self.refused(no, "is not whole", x=lambda m: m.events.remove(next(e for e in m.events if e["pod"] == "b1-1" and e["event"] == "step" and e["step"] == 50)))
        self.refused(no, "is not whole", x=lambda m: m.events.remove(next(e for e in m.events if e["pod"] == "b1-1" and e["event"] == "stopped")))
        self.refused(no, "ran and reported nothing", x=lambda m: setattr(m, "events", [e for e in m.events if e["pod"] != "b1-1"]))
        self.refused(no, "was not watched", x=lambda m: setattr(m, "watch", [e for e in m.watch if e["name"] != "b1-1"]))
        self.refused(no, "under the baseline", name="never-off", x=lambda m: m.load("b1", m.request + 1, False, preempted=True))
        self.refused(no, "ran 2 times", x=lambda m: setattr(m, "watch", [e for e in m.watch if not (e["kind"] == "Workload" and e["conditions"][1]["status"] == "True")]))
        self.refused(no, "made up for a rehearsal", x=lambda m: [r.update(text=r["text"].replace("Tesla T4", "FAKE")) for r in m.dcgm])

    def test_a_restart_that_no_reclaim_explains_is_no_result(self):
        def split(made):
            # The carried-on Pod stops half way for a cause of its own, and a third one repeats its last steps.
            es = [e for e in made.events if e["pod"] == "b1-2"]
            cut = next(i for i, e in enumerate(es) if e["event"] == "step" and e["step"] == 1500)
            head, tail = es[:cut + 1], copy.deepcopy(es[:3] + es[cut - 9:])
            head.append({"job": "b1", "pod": "b1-2", "event": "stopped", "t": head[-1]["t"], "seq": 0, "step": 1500, "saved": 1200})
            for part, pod in ((head, "b1-2"), (tail, "b1-3")):
                for i, e in enumerate(part):
                    e.update(seq=i, pod=pod, t=e["t"] if pod == "b1-2" else max(e["t"], head[-1]["t"] + 1))
            made.events = [e for e in made.events if e["pod"] != "b1-2"] + head + tail
            made.watch += [{**copy.deepcopy(e), "name": "b1-3"} for e in made.watch if e["name"] == "b1-2"]
        self.refused(score_gpu.NoResult, "ran 3 times", x=split)

    def test_an_admission_nobody_heard_is_no_result(self):
        self.refused(score_gpu.NoResult, "no admission of o0 was heard",
                     x=lambda m: setattr(m, "watch", [e for e in m.watch if not (e["kind"] == "Workload" and e["job"] == "o0")]))

    def test_cells_the_host_disturbed(self):
        off = score_gpu.Disturbed
        self.refused(off, "the clocks", clock=[{"offset": 0.0, "rtt": 1.2}] * 2)
        self.refused(off, "the clocks", clock=[{"offset": 0.0, "rtt": 0.1}, {"offset": 0.7, "rtt": 0.1}])
        self.refused(off, "creating the owner's jobs", x=lambda m: m.head.update(request_done=m.request + 6))
        self.refused(off, "the borrowers were at steps", x=lambda m: m.head.update(config={**CONFIG, "trigger": CONFIG["trigger"] + 20}))
        self.refused(off, "away from its own time", x=lambda m: [e["state"]["terminated"].update(finishedAt="2026-12-01T00:00:00Z") for e in m.watch
                                                               if e["kind"] == "Pod" and "terminated" in (e["state"] or {})])

    def test_an_event_sent_twice_counts_once(self):
        made = Made("any-interval")
        made.events += made.events[10:60]
        self.assertEqual(self.cell(made).again["b0"], 0)

    def test_the_host_clock_is_moved_onto_the_hubs(self):
        made = Made("any-interval")
        for e in made.watch:
            e["t"] -= 100
        made.head.update(request=made.request - 100, request_done=made.request - 99.8, clock=[{"offset": 100.0, "rtt": 0.02}] * 2)
        self.assertAlmostEqual(self.cell(made).admission_waits()["o0"], 0.2, places=3)

    def test_a_preemption_that_is_no_reclaim_by_the_owner_is_no_result(self):
        def preempted(made):
            return [(e, c) for e in made.watch if e["job"] == "b1" for c in e.get("conditions", []) if c["type"] == "Preempted" and c["status"] == "True"]
        self.assertEqual(self.cell(Made("any-interval")).reclaimed, ["b1"])
        made = Made("any-off")
        preempted(made)[0][1]["reason"] = "InClusterQueue"
        with self.assertRaisesRegex(score_gpu.NoResult, "InClusterQueue"):
            self.cell(made)
        made = Made("any-term")
        preempted(made)[0][0]["t"] = made.request - 5
        with self.assertRaisesRegex(score_gpu.NoResult, "-5.0 s from the owner's request"):
            self.cell(made)

    def test_readings_that_stop_leave_the_use_and_the_latency_unmeasured(self):
        made = Made("any-interval")
        made.dcgm = [r for r in made.dcgm if r["t"] < made.request - 5]
        c = self.cell(made)
        self.assertIsNone(c.gpu_time()["used_share"])
        self.assertIsNone(c.reclaim_latency())
        self.assertIn("not measured", c.line())


class Whole(Temp):
    def study(self, shape="2x1", change=None, skip=()):
        for rep, name in cells.cells(shape):
            made = Made(name, rep, shape)
            if change:
                change(made, rep, name)
            if (rep, name) not in skip:
                made.write(self.run_dir)
        out = io.StringIO()
        with redirect_stdout(out):
            code = score_gpu.main(self.run_dir)
        return code, out.getvalue()

    def test_a_study_as_predicted_holds(self):
        code, out = self.study()
        self.assertEqual((code, out.count(": holds:")), (0, 7), out)

    def test_the_shape_with_four_gpus_adds_the_owner_of_a_whole_node(self):
        code, out = self.study("2x4")
        self.assertEqual((code, out.count(": holds:")), (0, 8), out)
        self.assertIn("repeated [[78, 78, 78, 78]", out)

    def test_each_prediction_can_be_refuted(self):
        def of(names, **kw):
            def change(made, rep, name):
                if name in names and rep == 2:
                    made.__init__(name, rep, **kw)
            return change
        for number, change in ((2, of(["any-off"], start=70.0)), (3, of(["any-interval"], hold=20.0)), (3, of(["any-term"], hold=35.0))):
            with self.subTest(number=number), tempfile.TemporaryDirectory() as self.run_dir:
                code, out = self.study(change=change)
                self.assertEqual(code, 1, out)
                self.assertIn(f"prediction {number}: REFUTED", out)

        def slow(made, rep, name):
            if name == "never-interval":
                for e in made.events:
                    if e["event"] == "step" and e["t"] > made.request:
                        e["t"] = made.request + (e["t"] - made.request) * 1.35
        with tempfile.TemporaryDirectory() as self.run_dir:
            self.assertIn("prediction 5: REFUTED", self.study(change=slow)[1])

        def late(made, rep, name):
            if name == "any-term" and rep == 3:
                for e in made.watch:
                    if e["kind"] == "Workload" and e["job"] == "o0":
                        e["t"] += 6
        with tempfile.TemporaryDirectory() as self.run_dir:
            self.assertIn("prediction 1: REFUTED", self.study(change=late)[1])

        def idle(made, rep, name):
            if name == "any-off":
                for r in made.dcgm:
                    r["text"] = r["text"].replace("} 97", "} 80")
        with tempfile.TemporaryDirectory() as self.run_dir:
            self.assertIn("prediction 7: REFUTED", self.study(change=idle)[1])

    def test_a_missing_cell_is_no_result_and_not_a_smaller_study(self):
        code, out = self.study(skip=[(2, "any-off")])
        self.assertEqual(code, 2)
        self.assertIn("r2-any-off is missing", out)
        self.assertNotIn("prediction", out)

    def test_a_reclaim_that_never_came_refutes_and_is_no_missing_measurement(self):
        def kept(made, rep, name):
            if (rep, name) == (1, "any-off"):
                other = Made("never-off", rep)
                made.watch, made.events, made.dcgm, made.held = other.watch, other.events, other.dcgm, other.held
                made.head.update(request=other.request, request_done=other.request + 0.2)
        code, out = self.study(change=kept)
        self.assertEqual(code, 1, out)
        for n in (1, 3, 4):
            self.assertIn(f"prediction {n}: REFUTED", out)
        self.assertNotIn("NOT MEASURED", out)

    def test_an_unread_use_is_not_a_refutation(self):
        def blind(made, rep, name):
            if name == "any-off" and rep == 1:
                made.dcgm = []
        code, out = self.study(change=blind)
        self.assertEqual(code, 2)
        self.assertIn("prediction 7: NOT MEASURED", out)
        self.assertIn("prediction 3: NOT MEASURED", out)
        self.assertIn("prediction 6: holds", out)

    def test_a_cell_of_any_arm_whose_use_was_not_read_leaves_the_study_unmeasured(self):
        for shape, arm in (("2x1", "never-off"), ("2x1", "any-term"), ("2x4", cells.WHOLE)):
            def blind(made, rep, name):
                if name == arm and rep == 1:
                    # A fifth of the readings is lost after the devices were seen free, so only the use is in doubt.
                    late = made.dcgm[-len(made.dcgm) // 5:]
                    made.dcgm = [r for r in made.dcgm if r not in late]
            with self.subTest(arm=arm), tempfile.TemporaryDirectory() as self.run_dir:
                code, out = self.study(shape, blind)
                self.assertEqual(code, 2, out)
                self.assertIn(f"not measured: the GPU use of r1-{arm}", out)

    def test_the_owner_of_a_whole_node_needs_every_reclaimed_job_to_have_lost_steps(self):
        def lucky(made, rep, name):
            if name == cells.WHOLE and rep == 2:
                # One of the four saved at its last step, so it repeats nothing.
                first = [e for e in made.events if e["pod"] == "b5-1" and e["event"] == "step"][-1]["step"]
                again = [e for e in made.events if e["pod"] == "b5-2"]
                kept = [e for e in again if e["event"] != "step" or e["step"] > first]
                for i, e in enumerate(kept):
                    e["seq"] = i
                made.events = [e for e in made.events if e["pod"] != "b5-2"] + kept
        code, out = self.study("2x4", lucky)
        self.assertEqual(code, 1, out)
        self.assertIn("prediction 8: REFUTED", out)

    def test_a_disturbed_cell_is_replaced_by_its_repeat(self):
        bad = Made("any-off", 1)
        bad.head["clock"] = [{"offset": 0.0, "rtt": 3}] * 2
        bad.write(self.run_dir)
        os.rename(os.path.join(self.run_dir, "cells/r1-any-off"), os.path.join(self.run_dir, "cells/r1-any-off-t0"))
        code, out = self.study()
        self.assertEqual(code, 0, out)
        self.assertIn("disturbed: r1-any-off-t0", out)

    def test_nothing_is_no_result(self):
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(score_gpu.main(self.run_dir), 2)


class Cells(unittest.TestCase):
    def test_every_arm_is_repeated_and_the_policies_alternate(self):
        for shape, arms in (("2x1", 5), ("2x4", 6)):
            names = [n for _, n in cells.cells(shape)]
            self.assertEqual({names.count(n) for n in names}, {cells.REPS})
            self.assertEqual(len(set(names)), arms)
        for order in cells.ORDER:
            policies = [n.split("-")[0] for n in order]
            self.assertLessEqual(sum(a == b for a, b in zip(policies, policies[1:])), 1, order)

    def test_the_policy_is_the_only_thing_the_queues_differ_in(self):
        a, b = json.dumps(cells.queues("never", 1)), json.dumps(cells.queues("any", 1))
        self.assertEqual(a.replace('"reclaimWithinCohort": "Never"', '"reclaimWithinCohort": "Any"'), b)
        self.assertNotEqual(a, b)

    def test_a_job_goes_to_its_queue_and_to_a_gpu_node(self):
        j = cells.job("r1-any-off", "b0", "x", {"STEPS": 1}, "img")
        self.assertTrue(j["spec"]["suspend"])
        self.assertEqual(j["metadata"]["labels"][cells.QUEUE], "sched")
        spec = j["spec"]["template"]["spec"]
        self.assertEqual(spec["containers"][0]["command"][0], "python")
        self.assertEqual(spec["containers"][0]["resources"]["limits"], {cells.GPU: "1"})
        self.assertNotIn(cells.QUEUE, cells.job("c", "b0", "x", {}, "img", queue=False)["metadata"]["labels"])

    def test_the_step_counts_follow_the_step_time(self):
        c = cells.config(0.05, 240)
        self.assertEqual(c, {"step_s": 0.05, "steps": 4800, "every": 600, "trigger": 1950, "owner_steps": 1200})

    def test_a_cell_fits_its_bound_with_room(self):
        for shape in cells.SHAPES:
            self.assertLess(max(cells.plan_cell(n) for _, n in cells.cells(shape)) * 1.5, cells.CELL_S)

    def test_an_arm_that_is_not_registered_is_refused(self):
        for bad in ("any", "some-off", "any-often", "any-off-half"):
            with self.assertRaises((SystemExit, ValueError)):
                cells.arm(bad)


class Hub(Temp):
    def setUp(self):
        super().setUp()
        self.hub, server = hub.serve(self.run_dir, 0)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.url = f"http://127.0.0.1:{server.server_address[1]}"

    def ask(self, method, path, body=None, **headers):
        with urllib.request.urlopen(urllib.request.Request(self.url + path, data=body, method=method, headers=headers), timeout=5) as r:
            return r.read(), r.headers

    def fails(self, code, *args, **kw):
        with self.assertRaises(urllib.error.HTTPError) as e:
            self.ask(*args, **kw)
        self.assertEqual(e.exception.code, code)
        e.exception.close()

    def test_a_checkpoint_is_whole_or_absent_and_the_newest_is_served(self):
        self.fails(404, "GET", "/ckpt/c/b0/latest")
        for step in (10, 20, 30):
            body = b"x" * step
            self.ask("PUT", f"/ckpt/c/b0/{step}", body, **{"X-Sha256": hashlib.sha256(body).hexdigest()})
        self.fails(500, "PUT", "/ckpt/c/b0/40", b"cut", **{"X-Sha256": "0"})
        body, headers = self.ask("GET", "/ckpt/c/b0/latest")
        self.assertEqual((body, headers["X-Step"]), (b"x" * 30, "30"))
        self.assertEqual(self.hub.saved("c", "b0"), ["00000020", "00000030"])
        self.ask("DELETE", "/cell/c")
        self.fails(404, "GET", "/ckpt/c/b0/latest")

    def test_progress_is_that_of_the_newest_pod(self):
        self.ask("POST", "/events/c/b0/p1", b'{"event":"step","step":7}\n{"event":"stopped","step":7}\n')
        self.ask("POST", "/events/c/b0/p2", b'{"event":"ready"}\n')
        got = json.loads(self.ask("GET", "/progress/c")[0])["b0"]
        self.assertEqual((got["pod"], got["event"], got.get("step")), ("p2", "ready", None))
        self.assertEqual(len(self.ask("GET", "/dump/events/c")[0].splitlines()), 3)

    def test_a_name_that_leaves_the_directory_is_refused(self):
        self.fails(400, "GET", "/dump/events/..%2fx")
        self.fails(400, "GET", "/ckpt/../b0/latest")

    def test_readings_are_kept_without_the_nodes_name_and_a_failed_scrape_is_written_down(self):
        class Exporter(hub.BaseHTTPRequestHandler):
            def do_GET(self):
                body = ("# HELP x\nOTHER 1\n" + reading("GPU-a", 5, 3).replace('Hostname="-"', 'Hostname="node.example"')).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass
        server = hub.ThreadingHTTPServer(("127.0.0.1", 0), Exporter)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.ask("POST", "/cell/c")
        self.hub.scrape(0, f"http://127.0.0.1:{server.server_address[1]}/metrics")
        self.hub.scrape(1, "http://127.0.0.1:1/metrics")
        self.ask("POST", "/cell/-")
        self.hub.scrape(0, "http://127.0.0.1:1/metrics")
        rows = [json.loads(x) for x in self.ask("GET", "/dump/dcgm/c")[0].splitlines()]
        self.assertEqual(len(rows), 2)
        self.assertNotIn("node.example", rows[0]["text"])
        self.assertEqual(usage.parse(rows[0]["text"])["GPU-a"]["util"], 5.0)
        self.assertIn("error", rows[1])
        self.assertEqual(usage.load(os.path.join(self.run_dir, "dcgm/c.jsonl"))[1], 1)

    def test_a_rehearsals_readings_follow_the_pods_that_train(self):
        os.environ["FAKE_CARDS"] = "2"
        self.addCleanup(os.environ.pop, "FAKE_CARDS")
        self.ask("POST", "/cell/c")
        self.ask("POST", "/events/c/b0/b0-1", b'{"event":"step","step":7,"node":"n1"}\n')
        got = usage.parse(self.ask("GET", "/fake/metrics")[0].decode())
        self.assertEqual(sorted(str(d["pod"]) for d in got.values()), ["('tenant-x', 'b0-1')", "None"])
        self.assertEqual({d["model"] for d in got.values()}, {"FAKE"})
        self.ask("POST", "/events/c/b0/b0-1", b'{"event":"stopped","step":7}\n')
        got = usage.parse(self.ask("GET", "/fake/metrics")[0].decode())
        self.assertEqual({d["pod"] for d in got.values()}, {None})
        self.assertLess(abs(json.loads(self.ask("GET", "/clock")[0])["t"] - time.time()), 1)

    def test_a_made_up_device_stays_with_its_pod_when_a_neighbour_ends(self):
        os.environ["FAKE_CARDS"] = "2"
        self.addCleanup(os.environ.pop, "FAKE_CARDS")
        self.hub.cell = "c"
        jobs = self.hub.jobs["c"] = {j: {"pod": j + "-x", "node": "n", "event": "step", "heard": time.time()} for j in ("b0", "b1")}
        def device():
            return re.search(r'UTIL{gpu="(\d)".*pod="b1-x"', self.hub.fake_metrics()).group(1)
        before = device()
        jobs["b0"]["event"] = "stopped"
        self.assertEqual(device(), before)
        jobs["o0"] = {"pod": "o0-x", "node": "n", "event": "step", "heard": time.time()}
        self.assertEqual(device(), before)
        self.assertEqual(self.hub.fake_metrics().count("pod="), 4)


if __name__ == "__main__":
    unittest.main()
