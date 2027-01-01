"""The scorer's rules, each shown on evidence made to break it, and the client and observer against a real server."""

import datetime
import http.server
import json
import os
import re
import subprocess
import tempfile
import threading
import unittest
from unittest import mock

import cells
import client
import observe
import score

T0 = 1_000_000.0
HERE = os.path.dirname(os.path.abspath(__file__))
ANSWERS = {f"p{i}": {"old": f"old {i}", "new": f"new {i}"} for i in range(8)}


def request(i, sent, model, **over):
    p = f"p{i % 8}"
    row = {"i": i, "prompt": p, "sent": sent, "first": sent + 0.1, "ended": sent + 0.2, "status": 200, "text": ANSWERS[p][model],
           "ids": [f"c{i}"], "done": True, "finish": "length", "error": None, "asked": 16, "events": 16, "usage": None, "head": None, "headed": None}
    return {**row, **over}


def traffic(start, end, model_of, rate=cells.RATE):
    n = int((end - start) * rate)
    rows = [request(i, start + i / rate, model_of(i)) for i in range(n)]
    return rows + [{"requests": n}]


def pod(uid, /, **over):
    return {**{"name": uid, "uid": uid, "deleting": False, "deleted_at": None, "ready": True, "restarts": 0, "failed": False, "behind": True}, **over}


def look(t, pods, phase="Ready", generation=2, observed=2):
    return {"t": t, "generation": generation, "observed": observed, "phase": phase, "pods": pods, "out": []}


def message(t, state, replicas=()):
    return {"t": t, "message": {"state": "ROLLOUT_STATE_" + state, "targetGeneration": "2", "served": {"replicas": [{"differs": not r["matches"], **r} for r in replicas], "reason": ""}}}


def seconds(start, end):
    return [start + i for i in range(int(end - start) + 1)]


class Cell:
    """One cell's evidence, right in every part until a test breaks one."""

    def __init__(self, kind, rep=1):
        self.record = {"kind": kind, "rep": rep, "generation": 2, "clock_bound_s": 0.3}
        self.long = self.contain = None
        self.golden = None
        stray, own = pod("s", name="wrong-stray"), pod("o")
        if kind in ("stale", "rollback"):
            released, other = ("new", "old") if kind == "stale" else ("old", "new")
            self.record.update(released=released, stray=other, stray_uid="s", stray_pod="wrong-stray")
            self.looks = [look(t, [stray], phase="Progressing") for t in seconds(T0 - 20, T0 - 1)] + [look(t, [stray, own]) for t in seconds(T0, T0 + 124)]
            self.client = traffic(T0 - 20, T0 + 124, lambda i: other if i % 2 else released)
            self.stream = [message(T0 - 5, "PROGRESSING"),
                           message(T0 + 2, "SERVED_MISMATCH", [{"pod": "o", "matches": True}, {"pod": "wrong-stray", "matches": False}])]
            self.golden = traffic(T0 - 20, T0 + 124, lambda i: other, cells.GOLDEN_RATE)
        elif kind.endswith("-acted"):
            released, other = ("new", "old") if kind == "stale-acted" else ("old", "new")
            self.record.update(released=released, stray=other, stray_uid="s", stray_pod="wrong-stray")
            self.looks = [look(t, [stray], phase="Progressing") for t in seconds(T0 - 20, T0 - 1)] + [look(t, [stray, own]) for t in seconds(T0, T0 + 2)]
            self.looks += [{**look(t, [own]), "out": [{**stray, "behind": False}]} for t in seconds(T0 + 3, T0 + 64)]
            # Removed at 3 s, and a connection that was open went on to give wrong answers until 5 s.
            self.client = traffic(T0 - 20, T0 + 64, lambda i: other if i < 100 else released)
            self.golden = traffic(T0 - 20, T0 + 64, lambda i: other if i < 24 else released, cells.GOLDEN_RATE)
            self.stream = [message(T0 + 2, "SERVED_MISMATCH", [{"pod": "o", "matches": True}, {"pod": "wrong-stray", "matches": False}]), message(T0 + 8, "READY")]
            self.contain = [{"t": T0 + 3, "action": "removed", "pod": "wrong-stray", "podUid": "s", "reason": ""}]
        elif kind.startswith("clean"):
            released = "new" if kind == "clean-release" else "old"
            self.record.update(released=released, stray_uid="s", stray_gone=T0)
            self.looks = [look(t, [own]) for t in seconds(T0 - 3, T0 + 50)]
            self.client = traffic(T0 - 3, T0 + 50, lambda i: released)
            self.golden = traffic(T0 - 3, T0 + 50, lambda i: released, cells.GOLDEN_RATE)
            self.stream = [message(T0 + 3, "READY")]
        elif kind == "nostart":
            self.record.update(serving="old", serving_uid="o", released_at=T0)
            bad = pod("b", ready=False, behind=False, restarts=2, failed=True)
            self.looks = [look(t, [own], generation=1, observed=1) for t in seconds(T0 - 2, T0 - 1)]
            self.looks += [look(t, [own, bad], phase="Progressing") for t in seconds(T0, T0 + 244)]
            self.client = traffic(T0 - 2, T0 + 244, lambda i: "old")
            self.golden = traffic(T0 - 2, T0 + 244, lambda i: "old", cells.GOLDEN_RATE)
            self.stream = [message(T0 + 1, "PROGRESSING"), message(T0 + 200, "FAILED")]
        elif kind == "cut":
            self.record.update(killed_at=T0, stray="old", long_prompt="p0")
            del self.record["generation"]
            self.looks = self.client = self.stream = None
            self.long = [{**request(i, T0 - 3, "old"), "text": "old 0 and more", "head": "old 0 and", "headed": T0 - 1, "ended": T0 + 0.5, "done": False, "finish": None, "error": "reset",
                          "asked": 3000, "events": 900, "usage": 901} for i in range(3)]
            self.long += [{**request(i, T0 - 3, "new"), "text": "new 0 and more", "head": "new 0 and", "headed": T0 - 1, "ended": T0 + 9, "asked": 3000, "events": 2990, "usage": 3000} for i in range(3, cells.CUT_STREAMS)]

    def write(self, root):
        d = os.path.join(root, f"r{self.record['rep']}-{self.record['kind']}")
        os.makedirs(d)
        for name, rows in (("observe", self.looks), ("client", self.client), ("stream", self.stream), ("golden", self.golden), ("contain", self.contain)):
            if rows is not None:
                with open(os.path.join(d, name + ".jsonl"), "w", encoding="utf-8") as f:
                    f.writelines(json.dumps(r) + "\n" for r in rows)
        for name, value in (("cell", self.record), ("long", self.long)):
            if value is not None:
                with open(os.path.join(d, name + ".json"), "w", encoding="utf-8") as f:
                    json.dump(value, f)
        return d

    def score(self):
        with tempfile.TemporaryDirectory() as root:
            return score.score_cell(self.write(root), ANSWERS)


class CellCase(unittest.TestCase):
    def says(self, cell, want, why=""):
        got = cell.score()
        self.assertEqual(got["verdict"], want, got)
        self.assertIn(why, "; ".join(got["problems"] + got["refuted"]), got)
        return got


class Beside(CellCase):
    def test_a_released_replica_that_does_not_serve_gives_no_result(self):
        for kind in ("stale", "rollback", "stale-acted", "rollback-acted", "clean-release"):
            for lost in ({"ready": False, "behind": False}, {"ready": False}, {"behind": False}):
                with self.subTest(kind=kind, lost=lost):
                    c = Cell(kind)
                    for o in c.looks:
                        if o["t"] >= T0 + 10:
                            o["pods"] = [{**p, **lost} if p["uid"] == "o" else p for p in o["pods"]]
                    self.says(c, "no result", "not Ready behind the Service")

    def test_the_service_may_learn_of_the_replica_a_moment_after_the_controller(self):
        c = Cell("stale")
        for o in c.looks:
            if T0 <= o["t"] <= T0 + 1:
                o["pods"] = [{**p, "behind": False} if p["uid"] == "o" else p for p in o["pods"]]
        self.says(c, "holds")


class Verdict(unittest.TestCase):
    def test_missing_evidence_comes_before_a_refutation_and_a_refutation_before_a_pass(self):
        self.assertEqual(score.verdict(["x"], ["y"]), "no result")
        self.assertEqual(score.verdict(["x"], []), "no result")
        self.assertEqual(score.verdict([], ["y"]), "refuted")
        self.assertEqual(score.verdict([], []), "holds")


class Wrong(CellCase):
    def test_the_predicted_cell_holds_and_counts_for_every_arm(self):
        for kind in ("stale", "rollback"):
            got = self.says(Cell(kind), "holds")
            arms = got["numbers"]["arms"]
            self.assertEqual(got["numbers"]["wrong"], 240)
            self.assertEqual(arms["check"]["detected_s"], 2)
            # Sent every half second from the start, 0.2 s each, so four had arrived 2 s later.
            self.assertEqual(arms["check"]["wrong_before_detection"], 4)
            self.assertEqual((arms["readiness"]["detected_s"], arms["readiness"]["wrong_before_detection"], arms["readiness"]["at_least"]), (None, 240, True))
            self.assertIsNone(arms["canary"]["detected_s"])
            # The second golden prompt sent after Ready comes back 1.2 s later.
            self.assertEqual((arms["golden"]["detected_s"], arms["golden"]["wrong_before_detection"]), (1.2, 2))
            self.assertEqual(got["numbers"]["golden"], {"probes": 121, "failed": 0, "wrong": 121})
            self.assertGreater(arms["canary"]["accepted_s"], 24)

    def test_what_the_check_said_before_the_first_look_at_a_ready_release_counts(self):
        def late_look(state):
            # Nobody looked for four seconds, and the check spoke three seconds before the look that saw the release Ready.
            c = Cell("stale")
            c.looks = [o for o in c.looks if o["t"] >= T0] + [look(T0 - 4, [pod("s", name="wrong-stray"), pod("o")], phase="Progressing")]
            c.looks.sort(key=lambda o: o["t"])
            c.stream.insert(0, message(T0 - 3, state))
            return c
        self.says(late_look("READY"), "refuted", "called the release READY")
        c = late_look("PROGRESSING")
        c.looks[0]["t"] = T0 - 6
        self.says(c, "no result", "just before the release")

    def test_a_detection_just_past_the_limit_is_not_rounded_into_it(self):
        for t, verdict in ((10.0, "holds"), (10.04, "refuted")):
            c = Cell("stale")
            next(m for m in c.stream if m["message"]["state"].endswith("SERVED_MISMATCH"))["t"] = T0 + t
            self.says(c, verdict, *(["the check took"] if verdict == "refuted" else []))

    def test_the_arms_are_also_read_at_equal_times(self):
        marks = self.says(Cell("stale"), "holds")["numbers"]["marks"]
        self.assertEqual({m: (v["readiness"], v["canary"], v["golden"], v["check"]) for m, v in marks.items()}, {
            5: ("accepted", "undecided", "rejected", "rejected"), 10: ("accepted", "undecided", "rejected", "rejected"),
            **{m: ("accepted", "accepted", "rejected", "rejected") for m in (30, 60, 120)}})
        self.assertEqual([marks[m]["wrong"] for m in score.MARKS], [10, 20, 60, 120, 240])

    def test_the_share_is_of_answers_and_not_of_requests(self):
        # One failure in each block of a hundred is what the canary still lets through.
        def cell(wrong_of):
            c = Cell("stale")
            for q in c.client:
                if q.get("sent", 0) >= T0:
                    q["text"] = ANSWERS[q["prompt"]]["old" if q["i"] % wrong_of == 0 else "new"]
            return c
        c = cell(4)
        for q in [q for q in c.client if q.get("sent", 0) >= T0 and q["i"] % 4 == 1][::30]:
            q.update(status=502, error="http")
        self.says(c, "holds")
        first = [q for q in c.client if q.get("sent", 0) >= T0 and q["i"] % 4 == 0][5]
        first["text"] = ANSWERS[first["prompt"]]["new"]
        # 119 is a quarter of the 476 answers and under a quarter of the 480 requests.
        got = self.says(c, "holds")["numbers"]
        self.assertLess(got["wrong"], 0.25 * got["requests"])

    def test_an_answer_nobody_can_place_counts_against_the_check_as_well(self):
        c = Cell("stale")
        q = next(q for q in c.client if q.get("sent", 0) >= T0 and q["i"] % 2 == 0)
        q["text"] = "something else"
        check = self.says(c, "holds")["numbers"]["arms"]["check"]
        self.assertEqual((check["wrong_before_detection"], check["wrong_at_most"]), (4, 5))

    def test_golden_prompts_that_let_the_wrong_model_through_refute_their_own_prediction(self):
        c = Cell("stale")
        for q in c.golden:
            if "i" in q and q["i"] % 5:
                q["text"] = ANSWERS[q["prompt"]]["new"]
        got = self.says(c, "refuted", "golden prompts did not reject")
        self.assertTrue(got["numbers"]["arms"]["golden"]["at_least"])
        self.assertIsNotNone(got["numbers"]["arms"]["golden"]["accepted_s"])

    def test_golden_prompts_that_mostly_failed_are_no_result(self):
        c = Cell("stale")
        for q in c.golden:
            if q.get("sent", 0) > T0 + 10:
                q.update(status=503, error="http")
        self.says(c, "no result", "golden prompts were answered")

    def test_a_replica_nobody_could_judge_is_not_one_the_check_named(self):
        c = Cell("stale")
        c.stream[1] = message(T0 + 2, "SERVED_MISMATCH", [{"pod": "wrong-stray", "matches": False, "differs": False}])
        self.says(c, "refuted", "not the stray replica")

    def test_each_file_that_is_missing_is_no_result(self):
        for part in ("looks", "client", "stream", "golden"):
            c = Cell("stale")
            setattr(c, part, None)
            self.says(c, "no result", "could not be read")
            c = Cell("stale")
            setattr(c, part, [])
            self.says(c, "no result", "is empty")

    def test_a_release_that_never_became_ready_is_no_result(self):
        c = Cell("stale")
        for o in c.looks:
            o["phase"] = "Progressing"
        self.says(c, "no result", "never called the release Ready")

    def test_a_ready_of_the_generation_before_is_not_this_release(self):
        c = Cell("stale")
        for o in c.looks:
            o["observed"] = 1
        self.says(c, "no result", "never called the release Ready")

    def test_a_gap_in_the_readings_is_no_result(self):
        c = Cell("stale")
        c.looks = [o if not T0 + 50 < o["t"] < T0 + 60 else {"t": o["t"], "error": "timeout"} for o in c.looks]
        self.says(c, "no result", "nobody read the cluster")

    def test_readings_that_stop_early_are_no_result(self):
        c = Cell("stale")
        c.looks = [o for o in c.looks if o["t"] < T0 + 100]
        self.says(c, "no result", "nobody read the cluster")

    def test_a_stray_that_was_not_serving_is_no_result(self):
        for over in ({"ready": False}, {"behind": False}, {"deleting": True}, {"uid": "z"}):
            c = Cell("stale")
            c.looks[60]["pods"] = [pod("s", **over), pod("o")]
            self.says(c, "no result", "stray replica was not Ready")

    def test_a_released_replica_that_restarted_is_no_result(self):
        c = Cell("stale")
        c.looks[60]["pods"] = [pod("s"), pod("o", restarts=1)]
        self.says(c, "no result", "never restarted")

    def test_a_lost_request_is_no_result(self):
        c = Cell("stale")
        del c.client[200]
        self.says(c, "no result", "left a row")
        c = Cell("stale")
        c.client.pop()
        self.says(c, "no result", "did not finish its load")

    def test_a_client_that_sent_too_little_is_no_result(self):
        c = Cell("stale")
        kept = [r for r in c.client if "requests" not in r and (r["sent"] < T0 or r["i"] % 4 == 0)]
        c.client = [{**r, "i": n} for n, r in enumerate(kept)] + [{"requests": len(kept)}]
        self.says(c, "no result", "were due")

    def test_an_unknown_answer_that_would_decide_a_limit_is_no_result(self):
        # Of the 481 answers in the window 121 make up the registered share, and unknown ones stay under the 1% that ends any cell.
        for right, unknown, want in ((121, 0, "holds"), (120, 1, "no result"), (119, 1, "refuted")):
            with self.subTest(known=right, unknown=unknown):
                c = Cell("stale")
                inside = [r for r in c.client[:-1] if T0 <= r["sent"] <= T0 + cells.WINDOW_S]
                for n, r in enumerate(inside):
                    r["text"] = ANSWERS[r["prompt"]]["old"] if n % 4 == 0 and n // 4 < right else "?" if n % 4 == 0 and n // 4 < right + unknown else ANSWERS[r["prompt"]]["new"]
                self.says(c, want)
        # At this rate the limit in seconds is reached before the one in answers, so a lower one is asked for here.
        for wrong, unknown, want in ((20, 0, "holds"), (20, 1, "no result"), (21, 0, "refuted")):
            with self.subTest(before=wrong, unknown=unknown), mock.patch.object(score, "DETECT_WRONG", 20):
                c = Cell("stale")
                c.stream[1]["t"] = T0 + 9.9
                first = [r for r in c.client[:-1] if T0 <= r["sent"] < T0 + 9.9]
                for n, r in enumerate(first):
                    r["text"] = "?" if wrong <= n < wrong + unknown else ANSWERS[r["prompt"]]["old" if n < wrong else "new"]
                self.says(c, want)

    def test_an_open_point_does_not_hide_a_refutation(self):
        c = Cell("stale")
        for n, r in enumerate(r for r in c.client[:-1] if T0 <= r["sent"] <= T0 + cells.WINDOW_S):
            r["text"] = "?" if n == 480 else ANSWERS[r["prompt"]]["old" if n % 4 == 0 else "new"]
        c.stream.append(message(T0 + 60, "READY"))
        self.says(c, "refuted", "READY with a wrong replica")

    def test_answers_of_neither_model_are_no_result(self):
        c = Cell("stale")
        for r in c.client[100:110]:
            r["text"] = "something else"
        self.says(c, "no result", "neither model's")

    def test_a_silent_control_api_is_no_result_and_not_a_missed_detection(self):
        c = Cell("stale")
        c.stream = [message(T0 - 5, "PROGRESSING")]
        self.says(c, "no result", "said nothing")
        c = Cell("stale")
        for m in c.stream:
            m["message"]["targetGeneration"] = "1"
        self.says(c, "no result", "said nothing")

    def test_a_clock_that_may_be_off_is_no_result(self):
        c = Cell("stale")
        c.record["clock_bound_s"] = 2.5
        self.says(c, "no result", "clock")
        c = Cell("stale")
        del c.record["clock_bound_s"]
        self.says(c, "no result", "clock")

    def test_a_record_of_another_shape_is_no_result(self):
        c = Cell("stale")
        del c.looks[60]["pods"]
        self.says(c, "no result", "another shape")

    def test_few_wrong_answers_refute(self):
        c = Cell("stale")
        for r in c.client:
            if "i" in r and r["i"] % 8:
                r["text"] = ANSWERS[r["prompt"]]["new"]
        # One in eight stays wrong only when its text is the old model's.
        for r in c.client:
            if "i" in r and r["i"] % 8 == 0:
                r["text"] = ANSWERS[r["prompt"]]["old"]
        self.says(c, "refuted", "answers were wrong")

    def test_an_error_rate_that_flags_refutes(self):
        c = Cell("stale")
        for r in [r for r in c.client if r.get("sent", 0) >= T0][:2]:
            r.update(status=502, error="http")
        got = self.says(c, "refuted", "error rate did not let the release through")
        self.assertIsNotNone(got["numbers"]["arms"]["canary"]["detected_s"])

    def test_a_check_that_says_ready_refutes(self):
        c = Cell("stale")
        c.stream.append(message(T0 + 60, "READY"))
        self.says(c, "refuted", "called the release READY")

    def test_a_check_that_never_says_mismatch_refutes(self):
        c = Cell("stale")
        c.stream[1] = message(T0 + 2, "UNVERIFIED")
        got = self.says(c, "refuted", "never reported a mismatch")
        self.assertTrue(got["numbers"]["arms"]["check"]["at_least"])

    def test_a_check_that_names_the_wrong_replica_refutes(self):
        c = Cell("stale")
        c.stream[1] = message(T0 + 2, "SERVED_MISMATCH", [{"pod": "o", "matches": False}])
        self.says(c, "refuted", "not the stray replica")
        both = [{"pod": "o", "matches": False}, {"pod": "wrong-stray", "matches": False}]
        c = Cell("stale")
        c.stream[1] = message(T0 + 2, "SERVED_MISMATCH", both)
        self.says(c, "refuted", "not on its way out")

    def test_a_replica_on_its_way_out_may_be_named_beside_it(self):
        # On a surging rollout the earlier replica answers with its own model until it is gone.
        c = Cell("stale")
        c.stream[1] = message(T0 + 2, "SERVED_MISMATCH", [{"pod": "e", "matches": False}, {"pod": "wrong-stray", "matches": False}])
        for o in c.looks[20:26]:
            o["pods"].append(pod("e", deleting=True, deleted_at=T0 - 1, ready=False, behind=False))
        self.says(c, "holds")

    def test_when_the_replica_beside_it_began_to_leave_decides(self):
        for at, want, why in ((T0 + 4, "refuted", "not on its way out"), (T0 + 1, "no result", "too near"), (T0 + 3, "no result", "too near")):
            with self.subTest(at=at):
                c = Cell("stale")
                c.stream[1] = message(T0 + 2, "SERVED_MISMATCH", [{"pod": "e", "matches": False}, {"pod": "wrong-stray", "matches": False}])
                for o in c.looks[20:26]:
                    o["pods"].append(pod("e", deleting=True, deleted_at=at, ready=False, behind=False))
                self.says(c, want, why)

    def test_a_removal_of_the_stray_itself_is_not_asked_about(self):
        c = Cell("stale")
        c.stream[1] = message(T0 + 2, "SERVED_MISMATCH", [{"pod": "wrong-stray", "matches": False}])
        for o in c.looks[20:26]:
            o["pods"].append(pod("e", deleting=True, deleted_at=T0 + 2, ready=False, behind=False))
        self.says(c, "holds")

    def test_an_answer_under_way_at_the_check_counts_before_it(self):
        c = Cell("stale")
        before = c.score()["numbers"]["arms"]["check"]["wrong_before_detection"]
        for r in c.client[:-1]:
            if T0 + 1 < r["sent"] < T0 + 2:
                r["ended"] = T0 + 20
        self.assertEqual(c.score()["numbers"]["arms"]["check"]["wrong_before_detection"], before)

    def test_a_late_check_refutes(self):
        c = Cell("stale")
        c.stream[1]["t"] = T0 + 11
        self.says(c, "refuted", "the check took")

    def test_no_result_wins_over_a_refutation(self):
        c = Cell("stale")
        c.stream.append(message(T0 + 60, "READY"))
        c.record["stray_uid"] = "gone"
        self.says(c, "no result")


def stays(c):
    """The stray replica is never taken out."""
    for o in c.looks:
        o.update(pods=[pod("s", name="wrong-stray"), pod("o")], out=[])
    return c


class Unplaced(CellCase):
    def test_one_where_no_wrong_answer_may_come_is_no_result(self):
        for kind in ("clean-release", "clean-rollback", "nostart"):
            with self.subTest(kind=kind):
                c = Cell(kind)
                next(r for r in c.client[:-1] if r["sent"] > T0 + 5)["text"] = "?"
                self.says(c, "no result", "no wrong one may")

    def test_a_refuted_clean_cell_stays_refuted(self):
        c = Cell("clean-release")
        rows = [r for r in c.client[:-1] if r["sent"] > T0 + 5]
        rows[0]["text"], rows[1]["text"] = "?", ANSWERS[rows[1]["prompt"]]["old"]
        self.says(c, "refuted", "came after its replica was gone")


class Acted(CellCase):
    def test_golden_prompts_that_did_not_run_are_no_result(self):
        c = Cell("stale-acted")
        for r in c.golden[:-1]:
            r.update(status=503, error="http", text="", done=False)
        self.says(c, "no result", "golden prompts were answered")
        c.golden = None
        self.says(c, "no result")

    def test_an_unplaced_answer_in_the_last_seconds_leaves_the_quiet_open(self):
        with mock.patch.object(score, "LAST_WRONG_S", 60):
            for at, want in ((T0 + 40, "holds"), (T0 + 50, "no result")):
                with self.subTest(at=at):
                    c = Cell("stale-acted")
                    next(r for r in c.client[:-1] if r["sent"] >= at)["text"] = "?"
                    self.says(c, want)

    def test_a_late_answer_nobody_can_place_leaves_the_end_open(self):
        for at, want in ((T0 + 10, "holds"), (T0 + 30, "no result")):
            with self.subTest(at=at):
                c = Cell("stale-acted")
                next(r for r in c.client[:-1] if r["sent"] >= at)["text"] = "?"
                self.says(c, want)

    def test_the_way_from_exposure_to_a_right_service_is_measured(self):
        for kind in ("stale-acted", "rollback-acted"):
            n = self.says(Cell(kind), "holds")["numbers"]
            self.assertEqual((n["exposed_s"], n["detected_s"], n["removed_s"], n["last_wrong_s"], n["ready_s"], n["correct_s"], n["wrong"]), (0, 2, 3, 4.9, 8, 8, 20))

    def test_a_removal_before_any_wrong_answer_holds_when_the_stray_was_answering_until_then(self):
        c = Cell("stale-acted")
        for q in c.client:
            if q.get("sent", 0) >= T0:
                q["text"] = ANSWERS[q["prompt"]]["new"]
        n = self.says(c, "holds")["numbers"]
        self.assertEqual((n["wrong"], n["wrong_before_removal"], n["exposed_s"], n["last_wrong_s"], n["correct_s"]), (0, 0, None, None, 8))

    def test_a_stray_that_answered_nobody_before_its_removal_is_no_result(self):
        for sent, want in ((T0 - 2, "no result"), (T0 - 1.9, "holds")):
            with self.subTest(sent=sent):
                c = Cell("stale-acted")
                for q in c.client:
                    if q.get("sent", 0) >= sent:
                        q["text"] = ANSWERS[q["prompt"]]["new"]
                self.says(c, want, "answered no client" if want == "no result" else "")
        c = Cell("stale-acted")
        for q in c.client:
            if T0 - 2 <= q.get("sent", 0) < T0 + 3:
                q["text"] = ANSWERS[q["prompt"]]["new"]
        self.says(c, "no result", "answered no client")

    def test_a_ready_the_control_api_passed_on_first_starts_the_clock(self):
        # The release step was done before the first look that saw the release Ready, as on the first run with a real engine.
        def early(phase="Ready", generation="2", observed="2"):
            c = Cell("stale-acted")
            word = message(T0 - 0.8, "PENDING")
            word["message"].update(phase=phase, generation=generation, observedGeneration=observed)
            c.stream = [word, message(T0 - 0.4, "SERVED_MISMATCH", [{"pod": "o", "matches": True}, {"pod": "wrong-stray", "matches": False}]), message(T0 + 6, "READY")]
            c.contain[0]["t"] = T0 - 0.3
            c.looks = [{**look(o["t"], [pod("o")]), "out": [{**pod("s", name="wrong-stray"), "behind": False}]} if o["t"] >= T0 else o for o in c.looks]
            for q in c.client:
                if q.get("sent", 0) >= T0 - 0.3:
                    q["text"] = ANSWERS[q["prompt"]]["new"]
            return c
        n = self.says(early(), "holds")["numbers"]
        self.assertEqual((n["exposed_s"], n["detected_s"], n["removed_s"], n["wrong_before_removal"] > 0), (0.1, 0.4, 0.5, True))
        for other in ({"phase": "Pending"}, {"generation": "3"}, {"observed": "1"}):
            with self.subTest(**other):
                self.assertEqual(early(**other).score()["numbers"]["removed_s"], -0.3)
        c = early()
        c.looks = [{**o, "pods": [{**p, "behind": False} for p in o["pods"]]} if o["t"] == T0 - 1 else o for o in c.looks]
        self.says(c, "no result", "until it was taken out")

    def test_a_look_under_way_when_the_release_became_ready_does_not_judge_the_released_replica(self):
        c = Cell("stale")
        word = message(T0 - 1.2, "PENDING")
        word["message"].update(phase="Ready", generation="2", observedGeneration="2")
        c.stream.insert(1, word)
        between = next(o for o in c.looks if o["t"] == T0 - 1)
        between["pods"].append(pod("o", ready=False, behind=False))
        self.says(c, "holds")
        # What it cannot say of readiness it can of identity: a replica replaced before the next look is another one.
        for change, why in (({"uid": "o1"}, "replaced by another"), ({"restarts": 1}, "never restarted")):
            with self.subTest(why):
                between["pods"][1] = {**pod("o", ready=False, behind=False), **change}
                self.says(c, "no result", why)
        between["pods"][1] = pod("o")
        for o in c.looks:
            o["phase"] = "Progressing"
        self.says(c, "no result", "no look saw")

    def test_a_check_that_never_named_it_refutes_and_a_silent_release_step_is_no_result(self):
        c = stays(Cell("stale-acted"))
        c.stream = [message(T0 + 2, "UNVERIFIED")]
        self.says(c, "refuted", "nothing was done")
        for left in (None, []):
            c = Cell("stale-acted")
            c.contain = left
            self.says(c, "no result", "left no word")

    def test_a_right_replica_named_beside_the_stray_refutes(self):
        both = [{"pod": "o", "matches": False}, {"pod": "wrong-stray", "matches": False}]
        for at in (0, 1):
            with self.subTest(at=at):
                c = Cell("stale-acted")
                c.stream.insert(at, message(T0 + 2 + at, "SERVED_MISMATCH", both if at else both[:1]))
                self.says(c, "refuted", "also named a replica")
        c = stays(Cell("stale-acted"))
        c.stream = [message(T0 + 2, "SERVED_MISMATCH", both)]
        c.contain = [{**r, "action": "moved"} for r in c.contain]
        self.says(c, "refuted", "also named a replica")

    def test_a_replica_that_was_leaving_may_be_named_beside_the_stray_before_its_removal(self):
        c = Cell("stale-acted")
        c.stream[0] = message(T0 + 2, "SERVED_MISMATCH", [{"pod": "e", "matches": False}, {"pod": "wrong-stray", "matches": False}])
        for o in c.looks:
            if T0 <= o["t"] <= T0 + 4:
                o["pods"].append(pod("e", deleting=True, deleted_at=T0 - 1, ready=False, behind=False))
        self.says(c, "holds")

    def test_a_wrong_answer_sent_only_after_the_removal_is_counted_against_the_removal(self):
        c = Cell("stale-acted")
        for q in c.client:
            if T0 <= q.get("sent", 0) < T0 + 3:
                q["text"] = ANSWERS[q["prompt"]]["new"]
        n = self.says(c, "holds")["numbers"]
        self.assertEqual((n["wrong"] > 0, n["wrong_before_removal"]), (True, 0))
        for q in c.client:
            if T0 + 5 <= q.get("sent", 0) < T0 + 30:
                q["text"] = ANSWERS[q["prompt"]]["old"]
        self.says(c, "refuted", "wrong answers went on")

    def test_a_released_replica_that_another_took_the_place_of_is_no_result(self):
        for kind in ("stale", "stale-acted"):
            c = Cell(kind)
            for o in c.looks:
                if o["t"] >= T0 + 20:
                    o["pods"] = [{**p, "uid": "o2"} if p["uid"] == "o" else p for p in o["pods"]]
            self.says(c, "no result", "replaced by another")

    def test_a_row_without_one_of_its_fields_is_no_result(self):
        for field in score.ANSWER_ROW - {"sent"}:
            c = Cell("stale")
            del next(q for q in c.client if q.get("sent", 0) >= T0)[field]
            self.says(c, "no result", "has no " + field)
        c = Cell("cut")
        del c.long[0]["events"]
        self.says(c, "no result", "has no events")

    def test_a_replica_that_was_not_taken_out_refutes(self):
        c = stays(Cell("stale-acted"))
        c.contain[0]["action"] = "failed"
        self.says(c, "refuted", "not taken out: failed")

    def test_a_stray_that_left_by_itself_is_no_result_and_no_missed_detection_or_removal(self):
        c = Cell("stale-acted")
        c.stream = [message(T0 + 2, "UNVERIFIED")]
        self.says(c, "no result", "the whole time")
        c = Cell("stale-acted")
        c.contain[0]["action"] = "failed"
        self.says(c, "no result", "the whole time")
        c.contain.append({"t": T0 + 4, "action": "removed", "pod": "o", "podUid": "o", "reason": ""})
        self.says(c, "refuted", "other than the stray one")

    def test_another_replica_taken_out_refutes(self):
        c = Cell("stale-acted")
        c.contain.append({"t": T0 + 4, "action": "removed", "pod": "o", "podUid": "o", "reason": ""})
        self.says(c, "refuted", "other than the stray one")

    def test_a_stray_that_was_gone_before_it_was_taken_out_is_no_result(self):
        c = Cell("stale-acted")
        c.looks[20]["pods"] = [pod("o")]
        self.says(c, "no result", "until it was taken out")

    def test_a_stray_that_stays_behind_or_is_not_kept_refutes(self):
        c = Cell("stale-acted")
        c.looks[40]["pods"].append(pod("s"))
        self.says(c, "refuted", "still the deployment's")
        c = Cell("stale-acted")
        c.looks[40]["out"] = []
        self.says(c, "refuted", "not kept running")

    def test_a_right_replica_that_was_taken_out_refutes_although_it_is_missing_from_every_look_after(self):
        c = Cell("stale-acted")
        c.contain[0].update(podUid="o", pod="right")
        for o in c.looks:
            if o["t"] > T0 + 3:
                o["pods"] = [p for p in o["pods"] if p["uid"] != "o"]
        self.says(c, "refuted", "other than the stray")

    def test_a_stray_that_is_gone_from_the_removal_on_gives_no_result(self):
        c = Cell("stale-acted")
        removed = c.contain[0]["t"]
        for o in c.looks:
            if o["t"] >= removed - 1:
                o["pods"] = [p for p in o["pods"] if p["uid"] != "s"]
                o["out"] = []
        c.looks = [o for o in c.looks if not removed - 1 <= o["t"] < removed]
        self.says(c, "no result", "not seen again")

    def test_a_removal_at_the_end_that_no_look_follows_gives_no_result(self):
        for seen, want in ((False, "no result"), (True, "refuted")):
            with self.subTest(seen=seen):
                c = Cell("stale-acted")
                end = T0 + cells.ACTED_S
                c.contain[0]["t"] = end - 1
                for q in c.client:
                    if "prompt" in q and q["sent"] < end - 1:
                        q["text"] = ANSWERS[q["prompt"]]["old"]
                stray, own = pod("s", name="wrong-stray"), pod("o")
                c.looks = [o for o in c.looks if o["t"] < T0] + [look(t, [stray, own]) for t in seconds(T0, end - 2)]
                c.looks += [{**look(t, [own]), "out": [{**stray, "behind": False}] if seen else []} for t in seconds(end - 1, end + 4)]
                self.says(c, want, "not seen again" if not seen else "")

    def test_a_slow_removal_and_a_late_ready_refute(self):
        c = Cell("stale-acted")
        c.contain[0]["t"] = T0 + 8
        c.stream[1]["t"] = T0 + 9
        c.looks[23:29] = [look(t, [pod("s", name="wrong-stray"), pod("o")]) for t in seconds(T0 + 3, T0 + 8)]
        self.says(c, "refuted", "more to remove")
        c = Cell("stale-acted")
        c.stream[1]["t"] = T0 + 34
        self.says(c, "refuted", "did not call the release READY")

    def test_wrong_answers_that_go_on_refute(self):
        c = Cell("stale-acted")
        q = next(q for q in c.client if q.get("sent", 0) >= T0 + 30)
        q["text"] = ANSWERS[q["prompt"]]["old"]
        self.says(c, "refuted", "after the removal")
        q = next(q for q in c.client if q.get("sent", 0) >= T0 + 50)
        q["text"] = ANSWERS[q["prompt"]]["old"]
        self.says(c, "refuted", "not seen to be right")

    def test_a_removal_that_fails_requests_refutes(self):
        c = Cell("stale-acted")
        for q in [q for q in c.client if q.get("sent", 0) >= T0 + 3][:4]:
            q.update(status=502, error="http")
        self.says(c, "refuted", "requests failed")


class Clean(CellCase):
    def test_golden_prompts_that_reject_the_right_model_refute_their_own_prediction(self):
        for kind in ("clean-release", "nostart"):
            c = Cell(kind)
            for q in c.golden[20:22]:
                q["text"] = "another way to say it"
            self.says(c, "refuted", "the golden prompts rejected")
            c = Cell(kind)
            for q in (c.golden[20], c.golden[26]):
                q["text"] = "another way to say it"
            self.says(c, "holds")

    def test_a_kept_stray_counts_as_there(self):
        c = Cell("clean-release")
        c.looks[10]["out"].append(pod("s", behind=False))
        self.says(c, "no result", "still there")

    def test_a_clean_release_that_is_let_through_holds(self):
        for kind in ("clean-release", "clean-rollback"):
            self.assertEqual(self.says(Cell(kind), "holds")["numbers"]["ready_s"], 3)

    def test_a_check_that_only_refuses_is_refuted(self):
        c = Cell("clean-release")
        c.stream = [message(T0 + 3, "UNVERIFIED")]
        self.says(c, "refuted", "did not call the clean release READY")
        c.stream = [message(T0 + 31, "READY")]
        self.says(c, "refuted", "did not call the clean release READY")

    def test_a_mismatch_after_ready_refutes(self):
        c = Cell("clean-release")
        c.stream.append(message(T0 + 20, "SERVED_MISMATCH"))
        self.says(c, "refuted", "after it had called")

    def test_a_wrong_answer_after_the_stray_is_gone_refutes(self):
        c = Cell("clean-release")
        c.client[100]["text"] = ANSWERS[c.client[100]["prompt"]]["old"]
        self.says(c, "refuted", "other model came after")

    def test_a_stray_that_is_still_there_is_no_result(self):
        c = Cell("clean-release")
        c.looks[10]["pods"].append(pod("s"))
        self.says(c, "no result", "still there")

    def test_failed_requests_refute(self):
        c = Cell("clean-release")
        for r in c.client[60:70]:
            r.update(status=503, error="http")
        self.says(c, "refuted", "requests failed")


class NoStart(CellCase):
    def test_a_candidate_nobody_accepts_holds(self):
        numbers = self.says(Cell("nostart"), "holds")["numbers"]
        self.assertEqual(numbers["last_state"], "FAILED")
        # Only the old replica answered, and the golden prompts cannot tell that from the release.
        self.assertGreater(numbers["golden_accepted_s"], 0)

    def test_a_candidate_that_was_never_seen_to_fail_is_no_result(self):
        c = Cell("nostart")
        for o in c.looks:
            o["pods"] = [{**p, "failed": False} for p in o["pods"]]
        self.says(c, "no result", "seen to fail")
        c = Cell("nostart")
        for o in c.looks:
            o["pods"] = o["pods"][:1]
        self.says(c, "no result", "seen to fail")

    def test_a_candidate_that_started_is_no_result(self):
        c = Cell("nostart")
        c.looks[50]["pods"][1]["ready"] = True
        self.says(c, "no result", "became Ready")

    def test_an_old_replica_that_went_away_is_no_result(self):
        c = Cell("nostart")
        c.looks[50]["pods"][0]["ready"] = False
        self.says(c, "no result", "serving replica was not Ready")

    def test_a_ready_from_the_controller_or_the_check_refutes(self):
        c = Cell("nostart")
        c.looks[50]["phase"] = "Ready"
        self.says(c, "refuted", "controller called")
        c = Cell("nostart")
        c.stream.append(message(T0 + 210, "READY"))
        self.says(c, "refuted", "check called")

    def test_errors_refute(self):
        c = Cell("nostart")
        for r in c.client[100:130]:
            r.update(status=503, error="http")
        self.says(c, "refuted", "errors")


class Cut(CellCase):
    def test_a_stream_that_ends_where_its_replica_ended_holds(self):
        self.assertEqual(self.says(Cell("cut"), "holds")["numbers"], {"streams": cells.CUT_STREAMS, "on_the_ended_replica": 3, "cut": 3})

    def test_a_second_completion_in_one_stream_refutes(self):
        c = Cell("cut")
        c.long[0]["ids"] = ["a", "b"]
        self.says(c, "refuted", "more than one completion")

    def test_a_cut_stream_told_as_finished_refutes(self):
        c = Cell("cut")
        c.long[0]["done"] = True
        self.says(c, "refuted", "told to its client as finished")

    def test_a_truncated_stream_with_both_end_marks_refutes_beside_one_that_was_cut(self):
        # Told apart from a whole one by the engine's count alone.
        c = Cell("cut")
        c.long[0].update(done=True, finish="length", error=None)
        got = self.says(c, "refuted", "told to its client as finished")
        self.assertEqual(got["numbers"]["cut"], 3)

    def test_both_end_marks_without_a_count_are_no_result(self):
        c = Cell("cut")
        c.long[0].update(done=True, finish="length", error=None, usage=None)
        self.says(c, "no result", "no token count")
        del c.long[0]["asked"]
        self.says(c, "no result", "has no asked")

    def test_only_the_engines_own_count_says_a_stream_is_whole(self):
        c = Cell("cut")
        c.long[4].update(usage=2000, events=3000)
        self.says(c, "refuted", "stayed was cut")
        for i in (0, 4):
            c = Cell("cut")
            c.long[i].update(usage=None, events=3000)
            self.says(c, "no result", "no token count")

    def test_one_end_mark_without_a_count_is_no_result(self):
        for mark in ({"done": True}, {"finish": "length"}):
            c = Cell("cut")
            c.long[0].update(usage=None, **mark)
            self.says(c, "no result", "no token count")

    def test_a_truncated_stream_on_the_replica_that_stayed_refutes(self):
        c = Cell("cut")
        c.long[4].update(usage=2000, events=2000)
        self.says(c, "refuted", "stayed was cut")

    def test_a_cut_on_the_replica_that_stayed_refutes(self):
        c = Cell("cut")
        c.long[4].update(done=False)
        self.says(c, "refuted", "stayed was cut")

    def test_a_stream_without_a_count_is_no_result_beside_one_that_was_cut_on_the_replica_that_stayed(self):
        c = Cell("cut")
        c.long[3].update(done=False)
        c.long[4].update(done=True, finish="length", error=None, usage=None, events=5)
        self.says(c, "no result", "no token count")

    def test_no_cut_stream_is_no_result(self):
        c = Cell("cut")
        for r in c.long:
            r.update(done=True, finish="length", usage=3000)
        self.says(c, "no result", "were cut")

    def test_a_stream_that_ended_before_the_replica_is_no_result(self):
        c = Cell("cut")
        c.long[0]["ended"] = T0 - 1
        self.says(c, "no result", "were cut")

    def test_a_stream_without_an_id_or_a_first_token_is_no_result(self):
        c = Cell("cut")
        c.long[4]["ids"] = []
        self.says(c, "no result", "no completion id")
        c = Cell("cut")
        c.long[0]["headed"] = None
        self.says(c, "no result", "no first tokens")

    def test_a_whole_stream_that_outlived_its_replica_refutes(self):
        c = Cell("cut")
        c.long[0].update(done=True, finish="length", usage=3000, ended=T0 + 9)
        self.says(c, "refuted", "told to its client as finished")

    def test_a_whole_stream_from_between_the_removal_and_the_first_cut_is_no_result(self):
        # The client's clock may be 0.3 s off, so one that ended just before the removal may have ended after it.
        for ended, want in ((T0 + 0.1, "no result"), (T0 - 0.2, "no result"), (T0 - 1, "holds")):
            with self.subTest(ended=ended):
                c = Cell("cut")
                c.long[0].update(done=True, finish="length", usage=3000, ended=ended)
                self.assertEqual(self.says(c, want)["numbers"].get("cut"), 2 if want == "holds" else None)
        c.long[0]["ended"] = T0 + 0.1
        c.long[1]["done"] = True
        self.says(c, "refuted", "told to its client as finished")

    def test_only_the_text_before_the_end_tells_which_replica_gave_it(self):
        for over in ({"headed": T0 + 1}, {"head": "o"}):
            with self.subTest(over=over):
                c = Cell("cut")
                c.long[0].update(over)
                self.says(c, "no result", "no first tokens")

    def test_a_lost_stream_is_no_result(self):
        c = Cell("cut")
        c.long.pop()
        self.says(c, "no result", "left a row")


class AnswerSet(unittest.TestCase):
    def test_only_prompts_that_tell_the_models_apart_are_kept(self):
        old = {f"p{i}": ["a", "a"] for i in range(8)}
        new = {f"p{i}": ["b", "b"] for i in range(8)}
        new["p0"] = ["a", "a"]
        new["p1"] = ["b", "c"]
        self.assertEqual(sorted(score.answer_set(old, new)), [f"p{i}" for i in range(2, 8)])
        new["p2"] = ["a", "a"]
        with self.assertRaisesRegex(score.NoResult, "tell the two models apart"):
            score.answer_set(old, new)

    def test_an_answer_that_did_not_finish_is_no_result(self):
        old = {f"p{i}": ["a", None] for i in range(8)}
        with self.assertRaisesRegex(score.NoResult, "did not finish"):
            score.answer_set(old, {p: ["b", "b"] for p in old})


class Weights(unittest.TestCase):
    def test_only_the_registered_file_of_one_commit_with_its_settings_passes(self):
        def got(**over):
            files = {"model.safetensors": "aa", "config.json": "b", "tokenizer.json": "c", "tokenizer_config.json": "d"}
            return {"snapshots": ["r1"], "files": {**files, **over}}
        self.assertIsNone(score.weights(got(), "r1", "aa"))
        self.assertIn("weight files", score.weights(got(), "r1", "zz"))
        self.assertIn("weight files", score.weights(got(**{"extra.safetensors": "e"}), "r1", "aa"))
        self.assertIn("tokenizer.json", score.weights(got(**{"tokenizer.json": None}), "r1", "aa"))
        self.assertIn("alone", score.weights(got(), "r2", "aa"))
        self.assertIn("alone", score.weights({**got(), "snapshots": ["r1", "r2"]}, "r1", "aa"))


class Study(unittest.TestCase):
    def study(self, change=None, skip=None):
        with tempfile.TemporaryDirectory() as out:
            with open(os.path.join(out, "answers.json"), "w", encoding="utf-8") as f:
                json.dump(ANSWERS, f)
            for rep in range(1, cells.REPS + 1):
                for kind in cells.KINDS:
                    if (rep, kind) != skip:
                        c = Cell(kind, rep)
                        if change:
                            change(c)
                        c.write(os.path.join(out, "cells"))
            return score.study(out)

    def test_every_prediction_holds_on_the_predicted_evidence(self):
        lines, rc = self.study()
        self.assertEqual(rc, 0, lines)
        self.assertEqual(sum(": holds: " in line for line in lines if line.startswith("prediction")), 7)

    def test_a_missing_cell_is_no_result_for_its_prediction_alone(self):
        lines, rc = self.study(skip=(3, "rollback"))
        self.assertEqual(rc, 2)
        said = [line.split(": ")[1] for line in lines if line.startswith("prediction")]
        self.assertEqual(said, ["holds", "no result", "holds", "holds", "holds", "no result", "holds"])

    def test_the_golden_prompts_refute_their_own_prediction_alone(self):
        def change(c):
            if c.record["kind"] == "clean-release":
                for q in c.golden[20:22]:
                    q["text"] = "another way to say it"

        lines, rc = self.study(change)
        said = [line.split(": ")[1] for line in lines if line.startswith("prediction")]
        self.assertEqual((said, rc), (["holds", "holds", "holds", "holds", "holds", "refuted", "holds"], 1))

    def test_one_refuted_repetition_refutes(self):
        def change(c):
            if c.record["kind"] == "stale" and c.record["rep"] == 2:
                c.stream.append(message(T0 + 60, "READY"))

        lines, rc = self.study(change)
        self.assertEqual(rc, 1)
        self.assertTrue(any(line.startswith("prediction 1: refuted") for line in lines))


class Engine(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.headers["Authorization"] != "Bearer k":
            self.send_error(401)
            return
        self.send_response(200)
        self.end_headers()
        if body["model"] == "long":
            for i in range(30):
                self.wfile.write(f'data: {json.dumps({"id": "c1", "choices": [{"delta": {"content": chr(97 + i % 26)}}]})}\n\n'.encode())
            self.wfile.write(b"data: [DONE]\n\n")
            return
        chunks = [{"id": "c1", "choices": [{"delta": {"role": "assistant"}}]}, {"id": "c1", "choices": [{"delta": {"content": "hi"}, "finish_reason": "length"}]}]
        if body["model"] == "cut":
            chunks = chunks[:1] + [{"id": "c1", "choices": [{"delta": {"content": "h"}}], **({"usage": {"completion_tokens": 7}} if "stream_options" in body else {})}, {"error": {"message": "engine went away"}}]
        for c in chunks:
            self.wfile.write(f"data: {json.dumps(c)}\n\n".encode())
        if body["model"] != "cut":
            self.wfile.write(b"data: [DONE]\n\n")

    def log_message(self, *args):
        pass


class Client(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Engine)
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.url = f"http://127.0.0.1:{cls.server.server_port}"

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def test_a_whole_answer_a_cut_one_and_a_refused_one(self):
        r = client.stream(self.url, "m", "k", "p", 4)
        self.assertEqual((r["text"], r["ids"], r["done"], r["finish"], r["error"]), ("hi", ["c1"], True, "length", None))
        r = client.stream(self.url, "cut", "k", "p", 4)
        self.assertEqual((r["text"], r["done"], r["finish"]), ("h", False, None))
        self.assertIn("engine went away", r["error"])
        self.assertEqual(client.stream(self.url, "m", "no", "p", 4)["status"], 401)

    def test_a_stream_is_told_apart_by_what_it_had_said_when_it_was_noted(self):
        notes = []
        r = client.stream(self.url, "long", "k", "p", 3000, note=lambda: notes.append(1))
        self.assertEqual((r["head"], len(r["text"]), len(notes)), ("abcdefghijklmnopqrst", 30, 1))
        self.assertTrue(r["first"] <= r["headed"] <= r["ended"])
        self.assertIsNone(client.stream(self.url, "m", "k", "p", 4)["headed"])

    def test_a_long_stream_says_how_far_it_came(self):
        r = client.stream(self.url, "cut", "k", "p", 3000)
        self.assertEqual((r["asked"], r["events"], r["usage"]), (3000, 1, 7))
        self.assertEqual(client.stream(self.url, "cut", "k", "p", 16)["usage"], None)

    def test_each_prompt_is_asked_alone_and_beside_others(self):
        self.assertEqual(client.ask(self.url, "m", "k", 2, 3, ["p0", "p1"]), {"p0": ["hi"] * 4, "p1": ["hi"] * 4})
        self.assertEqual(client.ask(self.url, "cut", "k", 1, 2, ["p0"]), {"p0": [None, None]})

    def test_the_load_writes_as_many_rows_as_it_says(self):
        with tempfile.TemporaryDirectory() as d:
            out, stop = os.path.join(d, "out"), os.path.join(d, "stop")
            threading.Timer(0.5, lambda: open(stop, "w").close()).start()
            client.load(self.url, "m", "k", out, stop, 20.0, ["p0", "p1"])
            rows = score.read_client(out)
            self.assertGreaterEqual(len(rows), 8)
            self.assertEqual({r["prompt"] for r in rows}, {"p0", "p1"})


class Observer(unittest.TestCase):
    def test_a_pod_that_failed_before_its_restart_is_seen_as_failed(self):
        p = {"metadata": {"name": "a", "uid": "u"}, "status": {"containerStatuses": [
            {"restartCount": 1, "state": {"running": {}}, "lastState": {"terminated": {"exitCode": 1}}}]}}
        self.assertEqual(observe.pod_row(p, {"u"}), pod("u", name="a", ready=False, restarts=1, failed=True))


    def test_a_removal_is_dated_by_when_it_was_asked_for(self):
        p = {"metadata": {"name": "a", "uid": "u", "deletionTimestamp": "2026-12-27T13:00:30Z", "deletionGracePeriodSeconds": 30}, "status": {}}
        self.assertEqual(observe.pod_row(p, set())["deleted_at"], datetime.datetime(2026, 12, 27, 13, tzinfo=datetime.timezone.utc).timestamp())


class CleanCell(unittest.TestCase):
    """The runner's clean_cell with everything it calls replaced, so only what it decides is left."""

    def run_cell(self, *generations):
        with open(os.path.join(HERE, "run.sh"), encoding="utf-8") as f:
            body = re.search(r"(?ms)^clean_cell\(\) \{.*?^\}$", f.read()).group(0)
        with tempfile.TemporaryDirectory() as root:
            with open(os.path.join(root, "says"), "w", encoding="utf-8") as f:
                f.writelines(g + "\n" for g in generations)
            script = f"""set -euo pipefail
OUT=$1 STRAY_UID=s NAME=n RELEASED_GEN=4
generation() {{ head -n 1 "$OUT/says"; sed -i 1d "$OUT/says"; }}
no_result() {{ echo "no result: $1"; exit 1; }}
die() {{ no_result "$@"; }}
log() {{ :; }}; begin() {{ :; }}; end() {{ :; }}; sleep() {{ :; }}; score() {{ :; }}; bound() {{ echo 1; }}
follow() {{ echo "follow $2"; }}
record() {{ shift; echo "$@"; }}
{body}
clean_cell clean-release 1 new"""
            return subprocess.run(["bash", "-c", script, "_", root], capture_output=True, text=True, check=False)

    def test_it_follows_and_records_the_generation_of_the_release_before_it(self):
        got = self.run_cell("4", "4")
        self.assertEqual(got.returncode, 0, got)
        self.assertIn("follow 4\n", got.stdout)
        self.assertIn("generation=4 ", got.stdout)

    def test_a_deployment_that_moved_on_gives_no_result(self):
        for generations, when in ((("5", "5"), "before"), (("4", "5"), "during")):
            got = self.run_cell(*generations)
            self.assertEqual(got.returncode, 1, got)
            self.assertIn(when + " the cell", got.stdout)
            self.assertNotIn("generation=", got.stdout)


class Clock(unittest.TestCase):
    """The runner's clock_bound with the client's answer made late, off or missing."""

    def bound(self, client, limit=10):
        with open(os.path.join(HERE, "run.sh"), encoding="utf-8") as f:
            body = re.search(r"(?ms)^clock_bound\(\) \{.*?^\}$", f.read()).group(0).replace("<= 10", f"<= {limit}")
        with tempfile.TemporaryDirectory() as root:
            script = f"""set -euo pipefail
in_client() {{ echo x >>"$1/asked"; n=$(wc -l <"$1/asked"); {client}; }}
{body.replace("in_client date", 'in_client "$ROOT" date')}
ROOT=$1 clock_bound"""
            return subprocess.run(["bash", "-c", script, "_", root], capture_output=True, text=True, check=False)

    def test_one_slow_answer_does_not_decide(self):
        got = self.bound('[ "$n" -gt 1 ] || sleep 2.2; date +%s.%N')
        self.assertEqual(got.returncode, 0, got)
        self.assertLess(float(got.stdout), 1)

    def test_one_failed_answer_does_not_decide(self):
        got = self.bound('[ "$n" -gt 1 ] || return 1; date +%s.%N')
        self.assertEqual(got.returncode, 0, got)
        self.assertLess(float(got.stdout), 1)

    def test_a_clock_that_is_off_stays_off(self):
        got = self.bound("date -d '-5 seconds' +%s.%N; sleep 0.3", limit=1)
        self.assertEqual(got.returncode, 0, got)
        self.assertGreaterEqual(float(got.stdout), 5)

    def test_no_answer_is_no_bound(self):
        self.assertNotEqual(self.bound("sleep 0.3; return 1", limit=1).returncode, 0)


class Prompts(unittest.TestCase):
    def test_the_golden_prompts_are_none_of_the_clients(self):
        with open(os.path.join(HERE, "run.sh"), encoding="utf-8") as f:
            text = f.read()
        clients, golden = (json.loads(re.search(rf"(?m)^{name}='(\[.*\])'$", text).group(1)) for name in ("PROMPTS", "GOLDEN"))
        self.assertGreaterEqual(min(len(clients), len(golden)), score.MIN_PROMPTS)
        self.assertEqual(set(clients) & set(golden), set())


class Bounds(unittest.TestCase):
    def test_the_bound_holds_the_expected_time_and_every_wait_of_the_runner_is_a_registered_one(self):
        bound, expected = cells.run_bound(), cells.run_expected()
        self.assertGreater(bound, 2 * expected)
        with open(os.path.join(HERE, "run.sh"), encoding="utf-8") as f:
            used = set(re.findall(r"\$\(bound ([A-Z_]+)\)", f.read()))
        self.assertGreater(len(used), 8)
        for name in used - {"REPETITION", "NOSTART"}:
            self.assertIsInstance(getattr(cells, name), (int, float), name)


if __name__ == "__main__":
    unittest.main()
