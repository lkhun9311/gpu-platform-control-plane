"""Which replica is taken out of the Service, and above all which is not."""

import json
import unittest

import contain


def replica(pod, matches=False, differs=False):
    return {"pod": pod, "podUid": "u-" + pod, "matches": matches, "differs": differs, "reason": "why " + pod}


def message(*replicas, state="SERVED_MISMATCH", **over):
    return json.dumps({"state": "ROLLOUT_STATE_" + state, "targetGeneration": "2", "generation": "2", "observedGeneration": "2",
                       "served": {"replicas": list(replicas)}, **over})


RIGHT, WRONG, UNJUDGED = replica("right", matches=True), replica("wrong", differs=True), replica("unjudged")


class Kube:
    """An apiserver that applies the JSON patches it is sent."""

    def __init__(self, *names):
        self.pods = {n: {"metadata": {"name": n, "uid": "u-" + n, "resourceVersion": "1",
                                      "labels": {contain.INSTANCE: "chat", "app.kubernetes.io/name": "inferencedeployment"}}} for n in names}
        self.patched, self.fail = [], 0

    def get(self, pod):
        return json.loads(json.dumps(self.pods.get(pod, {})))

    def patch(self, pod, ops):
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
    def run_on(self, *lines, act=True, kube=None):
        self.kube = kube or Kube("right", "wrong", "unjudged")
        self.said = []
        return contain.follow(lines, self.kube, "chat", 2, act, self.said.append)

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

    def test_nothing_is_taken_out_while_no_replica_of_the_release_answers(self):
        self.assertEqual(self.run_on(message(WRONG, UNJUDGED)), 1)
        self.assertEqual((self.kube.patched, self.said[0]["action"]), ([], "left"))
        self.assertEqual(self.run_on(message(WRONG), message(RIGHT, WRONG)), 0)
        self.assertEqual(self.kube.patched, ["wrong"])

    def test_a_pod_that_is_not_the_one_named_is_left(self):
        for change, action in (({"uid": "other"}, "gone"), ({"deletionTimestamp": "now"}, "leaving"), ({"labels": {contain.INSTANCE: "else"}}, "gone"), ({"labels": {}}, "gone")):
            kube = Kube("wrong")
            kube.pods["wrong"]["metadata"].update(change)
            self.run_on(message(RIGHT, WRONG), kube=kube)
            self.assertEqual((kube.patched, self.said[0]["action"]), ([], action))
        self.run_on(message(RIGHT, WRONG), kube=Kube())
        self.assertEqual(self.said[0]["action"], "gone")

    def test_a_conflict_is_tried_again_and_a_lasting_one_is_a_failure(self):
        kube = Kube("wrong")
        kube.fail = 2
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 0)
        kube = Kube("wrong")
        kube.fail = 3
        self.assertEqual(self.run_on(message(RIGHT, WRONG), kube=kube), 1)
        self.assertEqual(self.said[0]["action"], "failed")
        # The stream says it again, and so it is tried again.
        kube.fail = 3
        self.assertEqual(self.run_on(message(RIGHT, WRONG), message(RIGHT, WRONG), kube=kube), 0)

    def test_a_line_that_is_no_message_is_no_success(self):
        self.assertEqual(self.run_on("nonsense"), 1)
        self.assertEqual(self.run_on('{"error": "UNAVAILABLE"}'), 1)
        self.assertEqual(self.run_on(), 1)


if __name__ == "__main__":
    unittest.main()
