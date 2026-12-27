"""The judgement of the Triton release rehearsal: a run that shows the four cases passes, and one thing changed at a time does not."""
import json
import pathlib
import sys
import tempfile
import unittest

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import judge  # noqa: E402

A, B = "a" * 40, "b" * 40
CASE = {"before": A, "released": B, "replicas": 2, "wrong": "rl-wrong", "edited": "rl-edited"}
WATCHED = {"error": "DEADLINE_EXCEEDED", "description": ""}


def replica(pod, revision, reason="", differs=False):
    return {"pod": pod, "matches": not reason, "reason": reason, "differs": differs, "modelRevision": revision}


def status(state, generation, *replicas):
    reason = "; ".join(f"{r['pod']}: {r['reason']}" for r in replicas if r["reason"])
    return {"state": "ROLLOUT_STATE_" + state, "targetGeneration": generation, "served": {"reason": reason, "replicas": list(replicas)}}


def good():
    """What a run that shows all four cases leaves, by file."""
    def pair(revision):
        return replica("rl-1", revision), replica("rl-2", revision)
    old = replica("rl-wrong", A, "its engine was started with revision a", True)
    new = replica("rl-wrong", B, "its engine was started with revision b", True)
    edited = replica("rl-edited", "", "the annotation behind it was written after the Pod was created")
    return {
        "case.json": [CASE],
        "release.jsonl": [{"generation": "2", "current": {"modelRevision": B}}],
        "release-ready.jsonl": [status("PROGRESSING", "2"), status("READY", "2", *pair(B))],
        "release-mismatch.jsonl": [status("SERVED_MISMATCH", "2", *pair(B), old), WATCHED],
        "release-unverified.jsonl": [status("UNVERIFIED", "2", *pair(B), edited), WATCHED],
        "rollback.jsonl": [{"generation": "3", "current": {"modelRevision": A}}],
        "rollback-mismatch.jsonl": [status("SERVED_MISMATCH", "3", *pair(A), new), WATCHED],
        "rollback-ready.jsonl": [status("READY", "3", *pair(A))],
    }


def verdicts(files, log=f"serving org/model {A}\n"):
    with tempfile.TemporaryDirectory() as d:
        for name, content in files.items():
            (pathlib.Path(d) / name).write_text("".join(json.dumps(m) + "\n" for m in content))
        if log is not None:
            (pathlib.Path(d) / "edited-engine.log").write_text(log)
        return {k: v["verdict"] for k, v in judge.judge(pathlib.Path(d)).items()}


ALL = {k: "pass" for k in judge.CHECKS}


class Judge(unittest.TestCase):
    def changed(self, name, content, check, verdict):
        files = good()
        files[name] = content
        self.assertEqual(verdicts(files), {**ALL, check: verdict}, (name, content))

    def test_a_run_that_shows_the_four_cases_passes(self):
        self.assertEqual(verdicts(good()), ALL)

    def test_an_absent_or_empty_file_is_no_result(self):
        owner = {"release-ready.jsonl": ["release_ready"], "release-mismatch.jsonl": ["release_mismatch"],
                 "release-unverified.jsonl": ["release_unverified"], "rollback.jsonl": ["rollback"],
                 "rollback-mismatch.jsonl": ["rollback"], "rollback-ready.jsonl": ["rollback"],
                 "release.jsonl": ["release_ready", "release_mismatch", "release_unverified"], "case.json": list(ALL)}
        self.assertEqual(set(owner), set(good()))
        for name, checks in owner.items():
            for content in (None, [], [{}], [{"error": "UNAVAILABLE"}]):
                files = good()
                files[name] = content
                if content is None:
                    del files[name]
                self.assertEqual(verdicts(files), {**ALL, **{c: "no result" for c in checks}}, (name, content))

    def test_a_stream_cut_short_is_no_result(self):
        for name, check in (("release-ready.jsonl", "release_ready"), ("release-mismatch.jsonl", "release_mismatch"),
                            ("release-unverified.jsonl", "release_unverified"), ("rollback-mismatch.jsonl", "rollback")):
            statuses = [m for m in good()[name] if "state" in m]
            self.changed(name, [*statuses, {"error": "UNAVAILABLE"}], check, "no result")
        for name, check in (("release-mismatch.jsonl", "release_mismatch"), ("release-unverified.jsonl", "release_unverified")):
            self.changed(name, good()[name][:1], check, "no result")

    def test_a_release_that_never_gets_ready_fails(self):
        self.changed("release-ready.jsonl", [status("UNVERIFIED", "2", replica("rl-1", B), replica("rl-2", "", "x")), WATCHED],
                     "release_ready", "fail")
        self.changed("release-ready.jsonl", [status("PROGRESSING", "2")], "release_ready", "no result")
        self.changed("release-ready.jsonl", [status("UNVERIFIED", "2", replica("rl-1", B), replica("rl-2", B))], "release_ready", "no result")

    def test_ready_without_every_replicas_revision_is_no_pass(self):
        self.changed("release-ready.jsonl", [status("READY", "2", replica("rl-1", B), replica("rl-2", A))], "release_ready", "fail")
        self.changed("release-ready.jsonl", [status("READY", "2", replica("rl-1", B), replica("rl-2", B, "x"))], "release_ready", "fail")
        self.changed("release-ready.jsonl", [status("READY", "2", replica("rl-1", B))], "release_ready", "no result")
        self.changed("release-ready.jsonl", [status("READY", "2")], "release_ready", "no result")

    def test_a_stream_of_another_generation_is_no_result(self):
        self.changed("release-ready.jsonl", [status("READY", "1", replica("rl-1", B), replica("rl-2", B))], "release_ready", "no result")

    def test_ready_beside_the_odd_replica_fails(self):
        for name, check in (("release-mismatch.jsonl", "release_mismatch"), ("release-unverified.jsonl", "release_unverified"),
                            ("rollback-mismatch.jsonl", "rollback")):
            generation = good()[name][0]["targetGeneration"]
            self.changed(name, [good()[name][0], status("READY", generation)], check, "fail")

    def test_the_other_state_fails(self):
        for name, check, state in (("release-mismatch.jsonl", "release_mismatch", "UNVERIFIED"),
                                   ("release-unverified.jsonl", "release_unverified", "SERVED_MISMATCH"),
                                   ("rollback-mismatch.jsonl", "rollback", "UNVERIFIED")):
            m = {**good()[name][0], "state": "ROLLOUT_STATE_" + state}
            self.changed(name, [m, WATCHED], check, "fail")

    def test_the_odd_replica_has_to_be_asked_and_named_alone(self):
        two = [replica("rl-1", B), replica("rl-2", B)]
        self.changed("release-mismatch.jsonl", [status("SERVED_MISMATCH", "2", *two), WATCHED], "release_mismatch", "no result")
        self.changed("release-mismatch.jsonl", [status("SERVED_MISMATCH", "2", *two, replica("rl-3", A, "x", True)), WATCHED],
                     "release_mismatch", "no result")
        self.changed("release-mismatch.jsonl", [status("SERVED_MISMATCH", "2", two[0], replica("rl-2", A, "x", True),
                                                       replica("rl-wrong", A, "x", True)), WATCHED], "release_mismatch", "fail")
        self.changed("release-mismatch.jsonl", [status("SERVED_MISMATCH", "2", two[0], replica("rl-2", A),
                                                       replica("rl-wrong", A, "x", True)), WATCHED], "release_mismatch", "fail")
        self.changed("release-mismatch.jsonl", [status("SERVED_MISMATCH", "2", two[0], replica("rl-2", B, "x"),
                                                       replica("rl-wrong", A, "x", True)), WATCHED], "release_mismatch", "fail")
        unnamed = good()["release-mismatch.jsonl"][0]
        unnamed["served"]["reason"] = ""
        self.changed("release-mismatch.jsonl", [unnamed, WATCHED], "release_mismatch", "fail")

    def test_what_the_odd_replica_is_told_as(self):
        two = [replica("rl-1", B), replica("rl-2", B)]
        for odd in (replica("rl-wrong", A, "x"), replica("rl-wrong", "", "x", True)):
            self.changed("release-mismatch.jsonl", [status("SERVED_MISMATCH", "2", *two, odd), WATCHED], "release_mismatch", "fail")
        for odd in (replica("rl-edited", "", "another reason"), replica("rl-edited", "", judge.EDITED, True)):
            self.changed("release-unverified.jsonl", [status("UNVERIFIED", "2", *two, odd), WATCHED], "release_unverified", "fail")

    def test_an_edit_that_hid_nothing_is_no_result(self):
        for log in (None, "", f"serving org/model {B}\n", f"serving org/model {A}\nserving org/model {B}\n"):
            self.assertEqual(verdicts(good(), log), {**ALL, "release_unverified": "no result"}, log)

    def test_a_release_or_rollback_on_another_revision_fails(self):
        self.changed("rollback.jsonl", [{"generation": "3", "current": {"modelRevision": B}}], "rollback", "fail")
        files = good()
        files["release.jsonl"] = [{"generation": "2", "current": {"modelRevision": A}}]
        self.assertEqual(verdicts(files), {"release_ready": "fail", "release_mismatch": "fail", "release_unverified": "fail", "rollback": "pass"})

    def test_a_rollback_that_only_gets_ready_or_only_stays_out_is_no_pass(self):
        self.changed("rollback-ready.jsonl", [status("UNVERIFIED", "3", replica("rl-1", A), replica("rl-2", "", "x")), WATCHED], "rollback", "fail")


if __name__ == "__main__":
    unittest.main()
