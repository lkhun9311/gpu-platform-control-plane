"""Which replica is taken out of the Service, and above all which is not."""

import contextlib
import json
import os
import tempfile
import threading
import time
import unittest
from unittest import mock

import contain


def replica(pod, matches=False, differs=False):
    return {"pod": pod, "podUid": "u-" + pod, "matches": matches, "differs": differs, "reason": "why " + pod}


def message(*replicas, state="SERVED_MISMATCH", **over):
    return json.dumps({"state": "ROLLOUT_STATE_" + state, "targetGeneration": "2", "generation": "2", "observedGeneration": "2", "uid": "d",
                       "served": {"replicas": list(replicas)}, **over})


RIGHT, WRONG, UNJUDGED = replica("right", matches=True), replica("wrong", differs=True), replica("unjudged")


class Kube:
    """An apiserver that applies the JSON patches it is sent."""

    def __init__(self, *names):
        self.pods = {n: {"metadata": {"name": n, "uid": "u-" + n, "resourceVersion": "1",
                                      "labels": {contain.INSTANCE: "chat", "app.kubernetes.io/name": "inferencedeployment"}},
                         "status": {"conditions": [{"type": "Ready", "status": "True"}]}} for n in names}
        self.patched, self.fail, self.dropped = [], 0, set()
        self.releases = [("d", 2)]
        self.probe = "ValidatingAdmissionPolicy 'release-containment' with binding 'release-containment' denied request"

    def get(self, pod):
        return json.loads(json.dumps(self.pods.get(pod, {})))

    def release(self, name):
        assert name == "chat"
        return self.releases.pop(0) if len(self.releases) > 1 else self.releases[0]

    def behind(self, service):
        assert service == "chat"
        return {p["metadata"]["uid"] for n, p in self.pods.items() if n not in self.dropped}

    def patch(self, pod, ops, dry_run=False):
        if contain.INSTANCE.replace("/", "~1") not in json.dumps(ops):
            assert dry_run, "a change that must be refused was sent for real"
            if self.probe:
                raise RuntimeError(self.probe)
            return
        if dry_run:
            return
        if self.fail:
            self.fail -= 1
            raise RuntimeError("conflict")
        meta = self.pods[pod]["metadata"]
        for op in ops:
            key = op["path"].split("/")[-1].replace("~1", "/")
            if op["op"] == "test":
                assert meta[key] == op["value"]
            elif op["op"] == "remove":
                del meta["labels"][key]
            else:
                meta["labels"][key] = op["value"]
        self.patched.append(pod)


class Contain(unittest.TestCase):
    def setUp(self):
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.path = os.path.join(d.name, "ledger")

    def run_on(self, *lines, act=True, kube=None, generation=2):
        self.kube = kube or Kube("right", "wrong", "unjudged")
        if generation != 2:
            self.kube.releases = [("d", generation)]
        self.said = []
        return contain.follow(lines, self.kube, "chat", generation, act, self.said.append, contain.Ledger(self.path, "serve-a", "chat", generation))

    def test_only_the_wrong_replica_leaves_the_service_and_it_is_kept(self):
        self.assertEqual(self.run_on(message(RIGHT, WRONG, UNJUDGED)), 0)
        self.assertEqual(self.kube.patched, ["wrong"])
        self.assertEqual(self.kube.pods["wrong"]["metadata"]["labels"], {contain.MARK: "chat", "app.kubernetes.io/name": "inferencedeployment"})
        self.assertEqual([(s["action"], s["pod"]) for s in self.said], [("removed", "wrong")])

    def test_nothing_is_changed_unless_asked_and_that_is_no_success(self):
        self.assertEqual(self.run_on(message(RIGHT, WRONG), act=False), 1)
        self.assertEqual((self.kube.patched, self.said[0]["action"]), ([], "would-remove"))

    def test_a_replica_nobody_could_judge_is_never_touched(self):
        self.assertEqual(self.run_on(message(RIGHT, UNJUDGED)), 0)
        self.assertEqual((self.kube.patched, self.said), ([], []))

    def test_an_answer_without_the_field_touches_nothing(self):
        # A control API from before the field says only that a replica does not match, which is also true of one nobody could judge.
        old = {k: v for k, v in WRONG.items() if k != "differs"}
        self.run_on(message(RIGHT, old))
        self.assertEqual(self.kube.patched, [])

    def test_no_other_state_and_no_other_generation_is_acted_on(self):
        for line in (message(RIGHT, WRONG, state="UNVERIFIED"), message(RIGHT, WRONG, state="READY"), message(RIGHT, WRONG, targetGeneration="1"),
                     message(RIGHT, WRONG, generation="3"), message(RIGHT, WRONG, observedGeneration="1")):
            self.run_on(line)
            self.assertEqual(self.kube.patched, [], line)

    def test_a_check_of_an_earlier_deployment_of_the_name_is_not_acted_on(self):
        for uid in ("earlier", None):
            self.assertEqual(self.run_on(message(RIGHT, WRONG, uid=uid)), 1)
            self.assertEqual((self.kube.patched, self.said[0]["action"]), ([], "left"))
            self.assertIn("this deployment", self.said[0]["reason"])

    def test_nothing_is_taken_out_while_no_replica_of_the_release_answers(self):
        self.assertEqual(self.run_on(message(WRONG, UNJUDGED)), 1)
        self.assertEqual((self.kube.patched, self.said[0]["action"]), ([], "left"))
        self.assertEqual(self.run_on(message(WRONG), message(RIGHT, WRONG)), 0)
        self.assertEqual(self.kube.patched, ["wrong"])

    def test_a_pod_that_is_not_the_one_named_is_left(self):
        for change, action in (({"uid": "other"}, "gone"), ({"deletionTimestamp": "now"}, "leaving"), ({"labels": {contain.INSTANCE: "else"}}, "gone"), ({"labels": {}}, "gone")):
            kube = Kube("right", "wrong")
            kube.pods["wrong"]["metadata"].update(change)
            self.run_on(message(RIGHT, WRONG), kube=kube)
            self.assertEqual((kube.patched, self.said[0]["action"]), ([], action))
        self.run_on(message(RIGHT, WRONG), kube=Kube("right"))
        self.assertEqual(self.said[0]["action"], "gone")

    def test_a_conflict_is_tried_again_and_a_lasting_one_is_a_failure(self):
        kube = Kube("right", "wrong")
        kube.fail = 2
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 0)
        kube = Kube("right", "wrong")
        kube.fail = 3
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
        self.assertEqual(self.said[0]["action"], "failed")
        # The stream says it again, and so it is tried again.
        kube.fail = 3
        self.assertEqual(self.run_on(message(RIGHT, WRONG), message(RIGHT, WRONG), kube=kube), 0)

    def test_steps_that_ask_at_the_same_moment_share_one_count(self):
        dumps = json.dumps

        def slow(row):
            time.sleep(0.05)
            return dumps(row)
        got = []
        steps = [threading.Thread(target=lambda i=i: got.append(contain.Ledger(self.path, "serve-a", "chat", "2").reserve(f"wrong-{i}"))) for i in range(contain.MOST + 3)]
        with mock.patch.object(contain.json, "dumps", slow):
            for s in steps:
                s.start()
            for s in steps:
                s.join()
        self.assertEqual((got.count(True), got.count(False)), (contain.MOST, 3))

    def test_it_stops_after_a_few_and_says_why(self):
        many = [replica(f"wrong-{i}", differs=True) for i in range(contain.MOST + 2)]
        kube = Kube("right", *(r["pod"] for r in many))
        self.assertEqual(self.run_on(message(RIGHT, *many), kube=kube), 1)
        self.assertEqual(kube.patched, [r["pod"] for r in many[:contain.MOST]])
        self.assertEqual([s["action"] for s in self.said], ["removed"] * contain.MOST + ["stopped"] * 2)
        self.assertIn(f"{contain.MOST} replicas were already taken out", self.said[-1]["reason"])
        # The runner starts it again for every stream, and that must not start the count again.
        self.assertEqual(self.run_on(message(RIGHT, *many[contain.MOST:]), kube=kube), 1)
        self.assertEqual((len(kube.patched), self.said[0]["action"]), (contain.MOST, "stopped"))
        # Another generation is another release, with a count of its own.
        again = message(RIGHT, many[-1], targetGeneration="3", generation="3", observedGeneration="3")
        self.assertEqual(self.run_on(again, kube=kube, generation=3), 0)
        self.assertEqual(len(kube.patched), contain.MOST + 1)

    def test_a_removal_tried_again_is_counted_once(self):
        # The last one the limit allows fails at first, and its second try is not one more.
        kube = Kube("right", *(f"wrong-{i}" for i in range(contain.MOST)))
        many = [replica(f"wrong-{i}", differs=True) for i in range(contain.MOST)]
        self.run_on(message(RIGHT, *many[:-1]), kube=kube)
        kube.fail = 3
        self.assertEqual(self.run_on(message(RIGHT, many[-1]), message(RIGHT, many[-1]), kube=kube), 0)
        self.assertEqual([s["action"] for s in self.said], ["failed", "removed"])

    def test_a_count_nobody_can_read_or_write_takes_nothing_out(self):
        for spoiled in (self.path, os.path.dirname(self.path)):
            with open(self.path, "w", encoding="utf-8") as f:
                f.write("nonsense\n")
            self.path = spoiled
            self.assertEqual(self.run_on(message(RIGHT, WRONG)), 1)
            self.assertEqual((self.kube.patched, self.said[0]["action"]), ([], "failed"))

    def test_a_right_replica_the_service_has_dropped_does_not_count_though_its_pod_says_ready(self):
        kube = Kube("right", "wrong")
        kube.dropped = {"right"}
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
        self.assertEqual((kube.patched, self.said[0]["action"]), ([], "stopped"))

    def test_a_pod_that_is_right_at_one_address_only_is_not_its_own_fallback(self):
        half = replica("wrong", matches=True)
        self.assertEqual(self.run_on(message(half, WRONG), kube=Kube("wrong")), 1)
        self.assertEqual((self.kube.patched, self.said[0]["action"]), ([], "stopped"))
        # With another right replica it is taken out.
        self.assertEqual(self.run_on(message(half, WRONG, RIGHT)), 0)
        self.assertEqual(self.kube.patched, ["wrong"])

    def test_nothing_is_taken_out_once_the_deployment_has_moved_on(self):
        for now in (("d", 3), ("made-again", 2)):
            kube = Kube("right", "wrong")
            kube.releases = [("d", 2), now]
            self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
            self.assertEqual((kube.patched, self.said[0]["action"]), ([], "stopped"), now)
            self.assertIn("moved on since", self.said[0]["reason"])

    def test_a_rollback_during_the_questions_stops_the_change(self):
        for now in (("d", 3), ("e", 2)):
            kube = Kube("right", "wrong")
            # Read at the start, before the questions, and as the last thing before the change.
            kube.releases = [("d", 2), ("d", 2), now]
            self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
            self.assertEqual((kube.patched, self.said[0]["action"]), ([], "stopped"), now)
            self.assertIn("moved on while", self.said[0]["reason"])

    def test_the_deployment_is_read_again_before_every_attempt(self):
        kube = Kube("right", "wrong")
        kube.fail, kube.releases = 1, [("d", 2), ("d", 2), ("d", 2), ("d", 3)]
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
        self.assertEqual((kube.patched, self.said[0]["action"]), ([], "stopped"))

    def test_a_deployment_that_cannot_be_read_ends_the_step(self):
        kube = Kube("right", "wrong")
        kube.release = mock.Mock(side_effect=RuntimeError("forbidden"))
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
        self.assertEqual((kube.patched, self.said[0]["action"]), ([], "unreadable"))

    def test_the_endpoints_are_read_from_every_slice_by_uid(self):
        def end(uid, **conditions):
            return {"targetRef": {"kind": "Pod", "uid": uid}, "conditions": conditions}
        slices = {"items": [{"endpoints": [end("a", ready=True), end("b", ready=False), {"conditions": {"ready": True}}]},
                            {"endpoints": None}, {"endpoints": [end("c")]}]}
        asked = []
        kube = contain.Kubectl([], "serve-a")
        kube._run = lambda *a: asked.append(a) or json.dumps(slices)
        self.assertEqual(kube.behind("chat"), {"a", "c"})
        self.assertIn("kubernetes.io/service-name=chat", asked[0])

    def test_the_last_right_replica_has_to_be_serving_at_that_moment(self):
        for change in ({"metadata": {"uid": "other"}}, {"metadata": {"deletionTimestamp": "now"}}, {"metadata": {"labels": {}}},
                       {"status": {"conditions": [{"type": "Ready", "status": "False"}]}}, {"status": {}}):
            kube = Kube("right", "wrong", "unjudged")
            for part, values in change.items():
                kube.pods["right"][part] = {**kube.pods["right"][part], **values} if values else {}
            self.assertEqual(self.run_on(message(RIGHT, WRONG, UNJUDGED), kube=kube), 1)
            self.assertEqual((kube.patched, self.said[0]["action"]), ([], "stopped"), change)
            self.assertIn("no replica of the release", self.said[0]["reason"])
        # A second one that serves is enough.
        kube = Kube("right", "right-2", "wrong")
        del kube.pods["right"]
        self.assertEqual(self.run_on(message(RIGHT, replica("right-2", matches=True), WRONG), kube=kube), 0)

    def test_nothing_is_taken_out_unless_the_policy_refuses_a_forbidden_change(self):
        for probe in (None, 'pods "wrong" is forbidden: User cannot patch resource "pods"', "Unable to connect to the server"):
            kube = Kube("right", "wrong")
            kube.probe = probe
            self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
            self.assertEqual((kube.patched, self.said[0]["action"]), ([], "failed"), probe)
            self.assertIn("policy", self.said[0]["reason"])
            self.assertIn("policy", contain.check(kube, "wrong", "chat") or "")
        self.assertIsNone(contain.check(Kube("wrong"), "wrong", "chat"))

    def test_acting_needs_a_place_for_its_count(self):
        with self.assertRaises(SystemExit) as e, open(os.devnull, "w") as null, contextlib.redirect_stderr(null):
            contain.main(["--context", "c", "--namespace", "n", "--name", "chat", "--generation", "2", "--act"])
        self.assertEqual(e.exception.code, 2)

    def test_a_line_that_is_no_message_is_no_success(self):
        self.assertEqual(self.run_on("nonsense"), 1)
        self.assertEqual(self.run_on('{"error": "UNAVAILABLE"}'), 1)
        self.assertEqual(self.run_on(), 1)


if __name__ == "__main__":
    unittest.main()
