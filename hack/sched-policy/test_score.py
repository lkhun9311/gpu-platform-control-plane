#!/usr/bin/env python3
"""The scorer on made-up recordings: what the registration predicts passes, and each way to miss it fails."""
import contextlib
import copy
import io
import json
import os
import subprocess
import tempfile
import unittest
from unittest import mock

import arrivals
import replay
import score

RACK = 'couldn\'t assign flavors to pod set main: topology "racks" allows to fit only 1 out of 2 pod(s)'
OTHER = "couldn't assign flavors to pod set main: flavor b doesn't match node affinity"


def workload(t, job, admitted=None, message=None, finished=False, evicted=False, change="MODIFIED"):
    c = [{"type": "Evicted", "status": "True", "reason": "Preempted", "message": ""}] if evicted else []
    if admitted is not None:
        c.append({"type": "Admitted", "status": str(admitted), "reason": "", "message": ""})
    if message:
        c.append({"type": "QuotaReserved", "status": "False", "reason": "Pending", "message": message})
    if finished:
        c.append({"type": "Finished", "status": "True", "reason": "", "message": ""})
    return {"t": t, "change": change, "kind": "Workload", "name": job, "job": job, "conditions": c}


def pod(uid, job, cards, node, seen, placed, run, end, code=0):
    e = {"change": "MODIFIED", "kind": "Pod", "uid": uid, "job": job, "cards": cards, "conditions": []}
    full = [{"type": "PodScheduled", "status": "False", "reason": "", "message": "0/5 nodes are available: 1 Insufficient nvidia.com/gpu"}] if placed - seen > 5 else []
    return [{**e, "t": seen, "node": None, "state": None, "conditions": full}, {**e, "t": placed, "node": node, "state": None}, {**e, "t": run, "node": node, "state": {"running": {}}},
            {**e, "t": end, "node": node, "state": {"terminated": {"exitCode": code}}}]


def ran(job, seen, admitted, cards, nodes, seconds, placed=1):
    out = [workload(seen, job)]
    if admitted > seen:
        out.append(workload(seen + 0.01, job, message=OTHER))
    out.append(workload(admitted, job, admitted=True))
    for i, n in enumerate(nodes):
        out += pod(f"{job}-{i}", job, cards, n, admitted, admitted + placed, admitted + placed + 1, admitted + placed + 1 + seconds)
    return out + [workload(admitted + placed + seconds + 2, job, admitted=True, finished=True)]


def share(x, y, start=0):
    """Both tenants keep x and y one-card jobs of 20 s running from START, and the rest wait behind them."""
    out, n = [], {"x": x, "y": y}
    for t in "xy":
        for i in range(36):
            at = start + 20 * (i // n[t])
            out += ran(f"{t}{i:02d}", start, at + (0.05 if at == start else 0), 1, [f"b{i % 2}"], 18, placed=0)
    return out


def recording(policy, name):
    fair, racks, strict = "fair" in policy or policy == "both", policy.startswith(("topology", "both")), policy.endswith("strict")
    if name == "fragmented":
        pair = ran("pair", 10, 65 if racks else 10.02, 1, ["r1", "r1"] if racks else ["r1", "r2"], 30)
        if racks:
            pair[1:2] = [workload(10.01, "pair", message=RACK), workload(10.02, "pair", message=OTHER)]
        return ran("wide", 0, 0.02, 3, ["r1", "r2"], 60) + pair + ran("single", 20, 20.02 if racks else 43, 1, ["r1"], 20)
    if name.startswith("share"):
        loan = "loan" in name
        split = ((2, 6) if loan else (3, 5)) if fair else (4, 4)
        return share(*split, start=10 if loan else 0) + (ran("loan", 0, 0.02, 4, ["r1", "r2"], 150) if loan else [])
    if name.startswith("overtake"):
        wait = 30 if strict else 110 if name == "overtake-five" else 20
        out = ran("whole", 30, 30 + wait, 4, ["r1"], 20, placed=15 if name == "overtake-four" and policy == "quota" else 1)
        for i, (at, job, *_) in enumerate(arrivals.SEGMENTS[name]):
            if job != "whole":
                # In strict order the small jobs that came after the whole one wait behind it.
                out += ran(job, at, at + 0.02 if not strict or at < 30 else max(at, 61), 1, [f"r{i % 2}"], 24)
        return out
    if name == "give-back-singles":
        out = ran("owner", 30, 30.1, 4, ["r1"], 20, placed=2 if racks else 63)
        for i in range(8):
            job, gone = f"b{i}", i < 4
            out += [workload(0, job), workload(0.1, job, admitted=True), workload(30.1 if gone else 93, job, admitted=not gone, finished=not gone, evicted=gone)]
            out += pod(job, job, 1, f"r{i // 4 if racks else i % 2}", 0.1, 1, 2, 31 if gone else 92, code=143 if gone else 0)
            if gone:
                out += [workload(120, job, admitted=True), workload(215, job, admitted=True, finished=True)] + pod(job + "x", job, 1, "r1", 120, 121, 122, 212)
        return out
    out = ran("owner", 30, 30.1, 4, ["r1"], 20) + [workload(0, "borrower"), workload(0.1, "borrower", admitted=True), workload(30.1, "borrower", admitted=False, evicted=True),
                                                    workload(56, "borrower", admitted=True), workload(150, "borrower", admitted=True, finished=True)]
    for i in (0, 1):
        out += pod(f"b{i}", "borrower", 4, f"r{i}", 0.1, 1, 2, 31, code=143) + pod(f"c{i}", "borrower", 4, f"r{i}", 56, 57, 58, 148)
    return out


class Scorer(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.run_dir = self.write("run", lambda p, n, head, events: (head, events))

    def write(self, name, change):
        root = os.path.join(self.dir.name, name)
        for p in (*arrivals.POLICIES, *arrivals.STRICT):
            os.makedirs(os.path.join(root, p))
            for n in arrivals.segments(p):
                head = {"segment": n, "policy": p, "end": 260, "stuck": False, "broken_watches": [], "sent": [{"planned": 0, "begun": 0.0, "sent": 2.0, "jobs": []}]}
                head, events = change(p, n, head, copy.deepcopy(recording(p, n)))
                with open(os.path.join(root, p, n + ".jsonl"), "w", encoding="utf-8") as f:
                    f.write("\n".join(json.dumps(x) for x in [head, *sorted(events, key=lambda e: e["t"])]) + "\n")
        return root

    def score(self, *runs):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rc = score.main(list(runs))
        return rc, out.getvalue()

    def refuted(self, change):
        rc, text = self.score(self.write("changed", change))
        return rc, text.splitlines()[-1]

    def test_what_is_predicted_holds(self):
        rc, text = self.score(self.run_dir)
        self.assertEqual((rc, text.splitlines()[-1]), (0, "predictions refuted: none"), text)

    def test_a_segment_that_is_no_result_is_never_scored(self):
        for name, bad in (("stuck", {"stuck": True}), ("a watch broke", {"broken_watches": ["Pod"]}), ("an arrival was late", {"sent": [{"planned": 0, "begun": 1.2, "sent": 1.3, "jobs": []}]}),
                          ("a create was slow", {"sent": [{"planned": 0, "begun": 0, "sent": 5.2, "jobs": []}]})):
            with self.subTest(name):
                rc, last = self.refuted(lambda p, n, h, e: ({**h, **bad} if (p, n) == ("fair", "share") else h, e))
                self.assertEqual(rc, 2, last)
                self.dir.cleanup()
                os.makedirs(self.dir.name)

    def settled(self, *faults):
        """Runs replay.settle on recordings that carry these faults in turn, and returns what it kept."""
        out, faults = os.path.join(self.dir.name, "settled", "fair"), list(faults)
        os.makedirs(out)

        def replayed(context, policy, segment, image, out_dir):
            with open(os.path.join(self.run_dir, policy, segment + ".jsonl"), encoding="utf-8") as f:
                head, rest = f.read().split("\n", 1)
            with open(os.path.join(out_dir, segment + ".jsonl"), "w", encoding="utf-8") as f:
                f.write(json.dumps({**json.loads(head), **faults.pop(0)}) + "\n" + rest)
        ended = None
        with mock.patch.object(replay, "replay", replayed), contextlib.redirect_stdout(io.StringIO()):
            try:
                replay.settle("c", "fair", "share", "i", out)
            except SystemExit as e:
                ended = str(e)
        return ended, sorted(os.listdir(out)), len(faults)

    LATE = {"sent": [{"planned": 0, "begun": 3, "sent": 3.1, "jobs": []}]}

    def created(self, *answers):
        """Runs replay.main against creates that answer in turn, and returns the verbs it used and how it ended."""
        verbs, answers = [], list(answers)

        def kubectl(context, verb, *args, stdin=None):
            verbs.append(verb)
            err = answers.pop(0) if verb == "create" else ""
            return subprocess.CompletedProcess([], 1 if err else 0, "", err)
        ended = None
        with mock.patch.object(replay, "kubectl", kubectl), mock.patch.object(replay, "settle"), mock.patch.object(replay.time, "sleep"):
            try:
                replay.main("c", "fair", os.path.join(self.dir.name, "made"), "i")
            except SystemExit as e:
                ended = str(e)
        return verbs, ended

    def test_queues_are_made_again_when_a_webhook_does_not_answer(self):
        verbs, ended = self.created("failed calling webhook x: deadline exceeded", "")
        self.assertEqual((verbs[:3], ended), (["create", "delete", "create"], None))

    def test_queues_that_are_refused_are_not_made_again(self):
        verbs, ended = self.created("the quota is invalid", "")
        self.assertEqual(verbs, ["create"])
        self.assertIn("the quota is invalid", ended)

    def test_a_disturbed_segment_is_replayed_and_kept(self):
        self.assertEqual(self.settled(self.LATE, {}, {}), (None, ["share.disturbed-1.jsonl", "share.jsonl"], 1))

    def test_a_segment_disturbed_every_time_stops_the_run(self):
        ended, kept, _ = self.settled(self.LATE, self.LATE, self.LATE)
        self.assertIn("disturbed 3 times", ended)
        self.assertEqual(kept, [f"share.disturbed-{i}.jsonl" for i in (1, 2, 3)])

    def test_a_stuck_segment_is_not_replayed(self):
        ended, _, left = self.settled({"stuck": True}, {})
        self.assertIn("stuck=True", ended)
        self.assertEqual(left, 1)

    def test_a_share_without_work_waiting_is_no_result(self):
        rc, last = self.refuted(lambda p, n, h, e: (h, [x if x["kind"] == "Pod" or not x["job"].startswith("y") or n != "share" else {**x, "t": min(x["t"], 24)} for x in e]))
        self.assertEqual(rc, 2, last)
        self.assertIn("no job waiting", last)

    def one(self, policy, segment, make):
        return lambda p, n, h, e: (h, make(e) if (p, n) == (policy, segment) else e)

    def test_each_prediction_can_be_refuted(self):
        def swap(job, new):
            return lambda e: [x for x in e if x["job"] != job] + new
        lasting = ran("pair", 10, 65, 1, ["r1", "r1"], 30)
        lasting[1:2] = [workload(10.01, "pair", message=RACK), workload(40, "pair", message=OTHER)]
        cases = {
            1: self.one("topology", "fragmented", swap("single", ran("single", 20, 40, 1, ["r1"], 20))),
            2: self.one("both", "fragmented", swap("pair", lasting)),
            3: self.one("fair", "share", lambda e: share(4, 4)),
            4: self.one("both", "share-with-idle-loan", lambda e: [x for x in e if x["job"] == "loan"] + share(4, 4, start=10)),
            5: self.one("fair", "overtake-five", swap("whole", ran("whole", 30, 60, 4, ["r1"], 20))),
            6: self.one("topology", "overtake-four", swap("whole", ran("whole", 30, 50, 4, ["r1"], 20, placed=9))),
            7: self.one("quota", "give-back", swap("owner", ran("owner", 30, 45, 4, ["r1"], 20))),
            8: self.one("fair", "give-back-singles", swap("owner", ran("owner", 30, 30.1, 4, ["r1"], 20))),
        }
        for n, change in cases.items():
            with self.subTest(prediction=n):
                rc, last = self.score(self.write(f"case{n}", change))[0], None
                text = self.score(os.path.join(self.dir.name, f"case{n}"))[1]
                last = text.splitlines()[-1]
                self.assertEqual((rc, last), (1, f"predictions refuted: {n}"), text)

    def test_the_charge_without_a_place_is_asked_of_one_run_in_two(self):
        quick = self.one("quota", "overtake-four", lambda e: [x for x in e if x["job"] != "whole"] + ran("whole", 30, 50, 4, ["r1"], 20))
        once, twice = self.write("once", quick), self.write("twice", quick)
        self.assertEqual(self.score(self.run_dir, once)[0], 0)
        self.assertEqual(self.score(once, twice)[0], 1)

    def test_the_overtaken_job_must_have_been_servable(self):
        """Four small jobs that hold both nodes for long would keep it waiting in any order, and that is no starvation."""
        long = self.one("both", "overtake-five", lambda e: [{**x, "t": x["t"] + 60} if x["kind"] == "Pod" and x["job"] in ("s04", "s05") and (x["state"] or {}).get("terminated") else x for x in e])
        rc, text = self.score(self.write("held", long))
        self.assertEqual((rc, text.splitlines()[-1]), (1, "predictions refuted: 5"), text)

    def test_a_recording_with_a_gap_is_no_result(self):
        rc, last = self.refuted(self.one("quota", "give-back", lambda e: [x for x in e if not (x["kind"] == "Pod" and x["job"] == "owner" and (x["state"] or {}).get("terminated"))]))
        self.assertEqual(rc, 2, last)
        rc, text = self.score(self.write("unheard", self.one("quota", "give-back", lambda e: [x for x in e if x["kind"] != "Pod" or x["job"] != "owner"])))
        self.assertEqual(rc, 2, text)

    def test_an_event_heard_far_from_its_own_time_is_no_result(self):
        def late(p, n, h, e):
            for x in e:
                if (p, n) == ("fair", "fragmented") and x["kind"] == "Pod" and x["job"] == "wide" and (x["state"] or {}).get("running") is not None:
                    x["state"] = {"running": {"startedAt": "1970-01-01T00:16:40Z"}}
                    x["t"] = 9
            return {**h, "start": 1000.0}, e
        rc, last = self.refuted(late)
        self.assertEqual(rc, 2, last)

    def test_the_share_kueue_reports_is_shown(self):
        shares = [{"t": 1, "change": "MODIFIED", "kind": "ClusterQueue", "name": n, "share": v, "usage": None} for n, v in (("x", 63), ("y", 42))]
        text = self.score(self.write("shares", self.one("fair", "share", lambda e: e + shares)))[1]
        self.assertRegex(text, r"fair share: x had 0\.375 of the card time, \d+% of the cards in use, weighted share 63 for x and 42 for y")

    def test_a_changed_order_is_listed(self):
        def later(e):
            return [x for x in e if x["job"] != "s05"] + ran("s05", 30, 37, 1, ["r2"], 24)
        other = self.write("other", self.one("quota", "overtake-four", later))
        text = self.score(self.run_dir, other)[1]
        self.assertIn("quota overtake-four: ", text)
        self.assertIn("places differ", text)
        self.assertIn("fair overtake-four: the same", text)

    def test_admissions_of_one_moment_keep_the_order_they_were_heard_in(self):
        def tied(first, second):
            both = {n: ran(n, 30, 37, 1, ["r2"], 24) for n in (first, second)}
            return lambda e: [x for x in e if x["job"] not in both] + both[first] + both[second]
        one = self.write("tied-1", self.one("quota", "overtake-four", tied("s05", "s06")))
        two = self.write("tied-2", self.one("quota", "overtake-four", tied("s06", "s05")))
        text = self.score(one, two)[1]
        self.assertRegex(text, r"quota overtake-four: 2 of \d+ places differ .*s05/s06.*s06/s05")

    def test_a_loan_that_is_never_called_back_refutes_and_does_not_break_the_scorer(self):
        kept = self.one("quota", "give-back", lambda e: [x for x in e if x["job"] != "borrower"] + ran("borrower", 0, 0.1, 4, ["r1", "r2"], 90))
        rc, text = self.score(self.write("kept", kept))
        self.assertEqual((rc, text.splitlines()[-1]), (1, "predictions refuted: 7"), text)
        self.assertIn("the loan was never called back", text)

    def test_a_long_wait_nobody_passed_is_not_overtaking(self):
        with mock.patch.object(score.Segment, "overtakers", lambda s, job: 0):
            rc, text = self.score(self.run_dir)
        self.assertEqual((rc, text.splitlines()[-1]), (1, "predictions refuted: 5"), text)

    def test_only_the_first_pods_of_the_loan_are_the_loan(self):
        def outlived(e):
            fine = [{**x, "state": {"terminated": {"exitCode": 0}}} if x["job"] == "borrower" and x["kind"] == "Pod" and (x["state"] or {}).get("terminated") else x for x in e]
            again = [q for i in range(2) for q in pod(f"again-{i}", "borrower", 4, "r1", 200, 201, 202, 210, code=1)]
            return fine + again
        rc, text = self.score(self.write("outlived", self.one("quota", "give-back", outlived)))
        self.assertEqual((rc, text.splitlines()[-1]), (1, "predictions refuted: 7"), text)

    def test_a_pod_never_heard_to_run_is_no_result(self):
        silent = self.one("fair", "share", lambda e: [x for x in e if not (x["kind"] == "Pod" and x["job"] == "x00" and x["state"])])
        rc, text = self.score(self.write("silent", silent))
        self.assertEqual(rc, 2, text)

    def test_a_job_admitted_at_the_same_moment_but_later_is_not_in_the_way(self):
        def tied(e):
            s = ran("s05", 20, 30, 1, ["r1"], 60)
            return [x for x in e if x["job"] != "s05"] + s
        root = self.write("moment", self.one("quota", "overtake-five", tied))
        seg = score.Segment(root, "quota", "overtake-five")
        self.assertGreater(seg.jobs["s05"]["admitted_at"], seg.jobs["whole"]["seen_at"])
        self.assertEqual(seg.jobs["s05"]["admitted"][0][0], seg.jobs["whole"]["seen"])
        self.assertLess(seg.could_have_run_after("whole"), 40)


if __name__ == "__main__":
    unittest.main()
