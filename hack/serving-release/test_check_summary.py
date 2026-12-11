"""Tests for check_summary.py, the one judge of a serving-release summary.

Each case builds a summary from evidence, never from a verdict a row carries, so a row cannot vouch for itself.
Run: python3 -m unittest hack/serving-release/test_check_summary.py
"""

import copy
import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import check_summary  # noqa: E402

BOUND = 1000


def req(status=200, ttft=10.0, done=True, causes=()):
    return {"status": status, "ttft_ms": ttft, "chunks": 4, "done": done, "causes": list(causes),
            "reasons": list(causes)}


RUN_IDS = iter(range(1, 1_000_000))
CORRUPT_URI = "stub://profile?tokens=4&ttft-ms=2500&itl-ms=2"


def smoke(model, requests, extra_causes=()):
    for r in requests:
        # The models a request's chunks named: the old v1 Pod's when the smoke saw the wrong model.
        r.setdefault("models", ["stub-v1"] if "wrong-model" in r.get("causes", []) else [model])
    failed = any(r["causes"] for r in requests) or bool(extra_causes)
    return {"pass": not failed, "model": model, "ttft_bound_ms": BOUND, "requested": 3, "runId": f"r{next(RUN_IDS)}",
            "requests": requests, "causes": list(extra_causes)}


def ready_wait(gen):
    return {"result": "ready", "ready": True, "readError": False, "phase": "Ready", "wantGeneration": gen,
            "observedGeneration": gen, "renderedNew": True, "replicasConverged": True, "otherPods": []}


def evidence(model, wait, sm, exit_code):
    wait.setdefault("renderedArgs", ["--model", model, "--model-path", "stub://" + model])
    return {"applied": True, "generation": wait["wantGeneration"], "model": model, "wait": wait, "smoke": sm,
            "smokeExit": exit_code}


def passing(model="stub-v1", gen=3):
    return evidence(model, ready_wait(gen), smoke(model, [req(), req(), req()]), 0)


def slow(model="stub-v3-slow", gen=2):
    return evidence(model, ready_wait(gen),
                    smoke(model, [req(ttft=2510.0, causes=["ttft"]) for _ in range(3)]), 1)


def never_ready(model="stub-v4-unready", gen=2):
    wait = {"result": "timeout", "ready": False, "readError": False, "wantGeneration": gen, "observedGeneration": gen,
            "renderedNew": True, "replicasConverged": False, "newPodStartedUnready": True}
    # The old Pod answers with the old model, which is why the smoke fails too.
    return evidence(model, wait, smoke(model, [req(causes=["wrong-model"]) for _ in range(3)]), 1)


def summary(rows, corrupt=False, mode="self-test", v1="default"):
    s = {"mode": mode, "corruptLastKnownGood": corrupt, "ttftBoundMs": BOUND, "candidates": rows}
    s["v1"] = passing(gen=1) if v1 == "default" else v1
    return s


def normal_rows():
    return [{"candidate": "healthy", "run": passing("stub-v2", gen=2), "restore": passing(gen=3)},
            {"candidate": "ttft-regression", "run": slow(gen=4), "restore": passing(gen=5)},
            {"candidate": "never-ready", "run": never_ready(gen=6), "restore": passing(gen=7)}]


def corrupted_rows():
    rows = normal_rows()
    for r, gen in zip(rows, (3, 5, 7)):
        r["restore"] = slow("stub-v1", gen=gen)
        r["restore"]["wait"]["renderedArgs"] = ["--model", "stub-v1", "--model-path", CORRUPT_URI]
    return rows


def verdict(s, expect, candidate_model=None, candidate_uri=None):
    if candidate_model and candidate_uri is None:
        candidate_uri = "stub://" + candidate_model
    return check_summary.check(s, expect, candidate_model, candidate_uri)["verdict"]


class NormalSelfTest(unittest.TestCase):
    def test_all_three_for_their_reasons_passes(self):
        self.assertEqual(verdict(summary(normal_rows()), "self-test"), "pass")

    def test_a_ready_wait_with_a_replaced_pod_left_fails(self):
        # A replaced Pod still draining answers with the old model, so a wait that saw one left proves nothing.
        for left in (["infd-old"], None):
            rows = normal_rows()
            rows[0]["run"]["wait"]["otherPods"] = left
            self.assertEqual(verdict(summary(rows), "self-test"), "fail")

    def test_empty_candidates_fails(self):
        self.assertNotEqual(verdict(summary([]), "self-test"), "pass")

    def test_missing_candidate_fails(self):
        self.assertNotEqual(verdict(summary(normal_rows()[:2]), "self-test"), "pass")

    def test_duplicate_candidate_fails(self):
        rows = normal_rows()
        rows[2] = copy.deepcopy(rows[0])
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_duplicate_beside_all_three_fails(self):
        rows = normal_rows() + [copy.deepcopy(normal_rows()[0])]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_extra_candidate_fails(self):
        rows = normal_rows() + [{"candidate": "bonus", "run": passing(), "restore": passing()}]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_swapped_causes_fail(self):
        rows = normal_rows()
        rows[1]["run"], rows[2]["run"] = rows[2]["run"], rows[1]["run"]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_row_expected_changed_with_its_result_fails(self):
        rows = normal_rows()
        rows[1]["run"] = passing("stub-v3-slow", gen=2)
        rows[1]["expected"] = "pass"
        rows[1]["result"] = "pass"
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_apply_failed_is_not_never_ready(self):
        rows = normal_rows()
        rows[2]["run"] = {"applied": False}
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_not_applied_with_otherwise_never_ready_evidence_fails(self):
        # The bare {"applied": false} row above also breaks the generation order, so it fails even if apply-failed
        # were counted as never-ready; this row keeps every other fact, so only that rule can turn it red.
        rows = normal_rows()
        rows[2]["run"]["applied"] = False
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_not_applied_with_otherwise_good_evidence_fails(self):
        rows = normal_rows()
        rows[0]["run"]["applied"] = False
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_smoke_run_level_timeout_fails(self):
        rows = normal_rows()
        rows[0]["restore"]["smoke"]["causes"] = ["timeout"]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_api_read_error_is_not_never_ready(self):
        rows = normal_rows()
        rows[2]["run"]["wait"]["result"] = "read-error"
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_never_ready_without_the_new_generation_observed_fails(self):
        rows = normal_rows()
        rows[2]["run"]["wait"]["observedGeneration"] = 1
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_smoke_crash_is_not_a_ttft_regression(self):
        rows = normal_rows()
        rows[1]["run"]["smoke"] = None
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_slow_with_wrong_model_is_not_a_ttft_regression(self):
        rows = normal_rows()
        rows[1]["run"]["smoke"]["requests"][0]["causes"].append("wrong-model")
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_slow_without_done_is_not_a_ttft_regression(self):
        rows = normal_rows()
        rows[1]["run"]["smoke"]["requests"][0]["done"] = False
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_timeout_is_not_a_ttft_regression(self):
        rows = normal_rows()
        rows[1]["run"]["smoke"]["requests"][0] = req(ttft=None, done=False, causes=["timeout"])
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_failed_restore_fails(self):
        rows = normal_rows()
        rows[0]["restore"] = slow("stub-v1", gen=3)
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_last_restore_copied_to_every_row_fails(self):
        for rows, expect, corrupt in ((normal_rows(), "self-test", False), (corrupted_rows(), "corrupted-lkg", True)):
            for r in rows:
                r["restore"] = copy.deepcopy(rows[2]["restore"])
            self.assertNotEqual(verdict(summary(rows, corrupt=corrupt), expect), "pass")

    def test_never_ready_without_old_pod_answers_fails(self):
        for reqs in ([{}, {}, {}], [req(status=None, ttft=None, done=False, causes=["transport"]) for _ in range(3)],
                     [req(causes=["no-done"]) for _ in range(3)]):
            rows = normal_rows()
            rows[2]["run"]["smoke"]["requests"] = reqs
            self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_missing_restore_fails(self):
        rows = normal_rows()
        rows[0]["restore"] = None
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_fewer_requests_than_asked_fails(self):
        rows = normal_rows()
        rows[0]["run"]["smoke"]["requests"] = rows[0]["run"]["smoke"]["requests"][:1]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_never_ready_without_a_smoke_fails(self):
        for exit_code in (1, 124):
            rows = normal_rows()
            rows[2]["run"]["smoke"] = None
            rows[2]["run"]["smokeExit"] = exit_code
            self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")
            self.assertNotEqual(verdict(summary(corrupted_rows()[:2] + [dict(corrupted_rows()[2], run=rows[2]["run"])],
                                                corrupt=True), "corrupted-lkg"), "pass")

    def test_candidate_evidence_reused_as_restore_fails(self):
        rows = normal_rows()
        rows[0]["restore"] = copy.deepcopy(rows[0]["run"])
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_restore_at_the_candidates_generation_fails(self):
        rows = normal_rows()
        rows[0]["restore"] = passing(gen=2)
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")
        rows = normal_rows()
        rows[0]["restore"] = passing(gen=4)
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_wait_for_another_generation_fails(self):
        rows = normal_rows()
        rows[0]["run"]["generation"] = 7
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_one_request_asked_and_answered_fails(self):
        rows = normal_rows()
        rows[0]["run"]["smoke"]["requested"] = 1
        rows[0]["run"]["smoke"]["requests"] = rows[0]["run"]["smoke"]["requests"][:1]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_pass_without_chunks_or_ttft_fails(self):
        rows = normal_rows()
        rows[0]["run"]["smoke"]["requests"][0].update(chunks=0, ttft_ms=None)
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_pass_over_the_bound_fails(self):
        rows = normal_rows()
        rows[0]["run"]["smoke"]["requests"][0]["ttft_ms"] = 5000.0
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_one_smoke_copied_into_several_records_fails(self):
        rows = normal_rows()
        rows[1]["restore"]["smoke"] = copy.deepcopy(rows[0]["restore"]["smoke"])
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_restore_that_rendered_another_spec_than_v1_fails(self):
        rows = normal_rows()
        rows[1]["restore"]["wait"]["renderedArgs"] = ["--model", "stub-v1", "--model-path", "stub://fast-but-other"]
        self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_missing_rendering_everywhere_fails(self):
        rows = normal_rows()
        s = summary(rows)
        for ev in [s["v1"]] + [r[k] for r in rows for k in ("run", "restore")]:
            del ev["wait"]["renderedArgs"]
        self.assertNotEqual(verdict(s, "self-test"), "pass")

    def test_missing_or_failed_v1_fails(self):
        for v1 in (None, slow("stub-v1", gen=1)):
            self.assertNotEqual(verdict(summary(normal_rows(), v1=v1), "self-test"), "pass")

    def test_corrupted_evidence_is_not_a_normal_pass(self):
        self.assertNotEqual(verdict(summary(corrupted_rows(), corrupt=True), "self-test"), "pass")

    def test_normal_verdict_comes_from_evidence_not_the_corrupt_flag(self):
        # The normal check must catch a bad restore by what it observed, so the flag alone cannot fail it.
        self.assertEqual(verdict(summary(normal_rows(), corrupt=True), "self-test"), "pass")

    def test_never_ready_with_broken_old_pod_streams_fails(self):
        for change in ({"done": False}, {"ttft_ms": None}, {"chunks": 0}, {"models": [None]},
                       {"models": ["stub-v9"]}):
            rows = normal_rows()
            rows[2]["run"]["smoke"]["requests"][0].update(change)
            self.assertNotEqual(verdict(summary(rows), "self-test"), "pass", change)

    def test_never_ready_without_a_started_new_pod_fails(self):
        # An image that never pulled also leaves the replicas unconverged and the old Pod answering.
        for value in (False, None):
            rows = normal_rows()
            rows[2]["run"]["wait"]["newPodStartedUnready"] = value
            self.assertNotEqual(verdict(summary(rows), "self-test"), "pass")

    def test_models_contradicting_the_causes_fail(self):
        for i, kind in ((0, "run"), (1, "run"), (0, "restore")):
            rows = normal_rows()
            for r in rows[i][kind]["smoke"]["requests"]:
                r["models"] = ["stub-v9"]
            self.assertNotEqual(verdict(summary(rows), "self-test"), "pass", (i, kind))

    def test_ready_result_contradicting_its_facts_fails(self):
        for change in ({"phase": "Degraded"}, {"ready": False}, {"readError": True}):
            rows = normal_rows()
            rows[0]["run"]["wait"].update(change)
            self.assertNotEqual(verdict(summary(rows), "self-test"), "pass", change)

    def test_bound_given_by_the_caller_must_match(self):
        self.assertNotEqual(check_summary.check(summary(normal_rows()), "self-test", bound_ms=500)["verdict"], "pass")
        self.assertEqual(check_summary.check(summary(normal_rows()), "self-test", bound_ms=BOUND)["verdict"], "pass")

    def test_never_ready_with_a_slow_old_pod_still_counts_when_corrupted(self):
        rows = corrupted_rows()
        for r in rows[2]["run"]["smoke"]["requests"]:
            r["causes"] = ["ttft", "wrong-model"]
            r["ttft_ms"] = 2500.0
        self.assertEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")


class CorruptedLastKnownGood(unittest.TestCase):
    def test_three_candidates_and_three_ttft_restores_passes(self):
        self.assertEqual(verdict(summary(corrupted_rows(), corrupt=True), "corrupted-lkg"), "pass")

    def test_empty_candidates_fails(self):
        self.assertNotEqual(verdict(summary([], corrupt=True), "corrupted-lkg"), "pass")

    def test_missing_duplicate_and_swapped_fail(self):
        missing = corrupted_rows()[:2]
        dup = corrupted_rows()
        dup[1] = copy.deepcopy(dup[0])
        swapped = corrupted_rows()
        swapped[1]["run"], swapped[2]["run"] = swapped[2]["run"], swapped[1]["run"]
        extra_dup = corrupted_rows() + [copy.deepcopy(corrupted_rows()[1])]
        for rows in (missing, dup, swapped, extra_dup):
            self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_restore_401_fails(self):
        rows = corrupted_rows()
        rows[0]["restore"]["smoke"]["requests"][0] = req(status=401, ttft=None, done=False, causes=["status"])
        self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_restore_model_mismatch_fails(self):
        rows = corrupted_rows()
        rows[0]["restore"]["smoke"]["requests"][0]["causes"].append("wrong-model")
        self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_restore_empty_smoke_fails(self):
        rows = corrupted_rows()
        rows[0]["restore"]["smoke"] = None
        self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_one_restore_passing_fails(self):
        rows = corrupted_rows()
        rows[2]["restore"] = passing()
        self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_candidate_failure_reused_as_restore_fails(self):
        rows = corrupted_rows()
        rows[1]["restore"] = copy.deepcopy(rows[1]["run"])
        self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_restore_that_rendered_the_good_spec_fails(self):
        rows = corrupted_rows()
        rows[1]["restore"]["wait"]["renderedArgs"] = ["--model", "stub-v1", "--model-path", "stub://stub-v1"]
        self.assertNotEqual(verdict(summary(rows, corrupt=True), "corrupted-lkg"), "pass")

    def test_uncorrupted_summary_fails(self):
        self.assertNotEqual(verdict(summary(corrupted_rows(), corrupt=False), "corrupted-lkg"), "pass")


class Gate(unittest.TestCase):
    def test_pass(self):
        s = summary([{"candidate": "gate", "run": passing("stub-v2"), "restore": None}], mode="gate")
        self.assertEqual(verdict(s, "gate", "stub-v2"), "pass")

    def test_another_model_passing_is_not_the_candidate(self):
        s = summary([{"candidate": "gate", "run": passing("stub-v1"), "restore": None}], mode="gate")
        self.assertNotEqual(verdict(s, "gate", "stub-v2"), "pass")

    def test_no_candidate_model_given_is_not_a_pass(self):
        s = summary([{"candidate": "gate", "run": passing("stub-v2"), "restore": None}], mode="gate")
        self.assertNotEqual(verdict(s, "gate"), "pass")

    def test_pass_followed_by_a_restore_is_not_a_pass(self):
        s = summary([{"candidate": "gate", "run": passing("stub-v2"), "restore": passing(gen=4)}], mode="gate")
        self.assertNotEqual(verdict(s, "gate", "stub-v2"), "pass")

    def test_failed_and_restored_is_red(self):
        s = summary([{"candidate": "gate", "run": slow(), "restore": passing(gen=3)}], mode="gate")
        self.assertEqual(verdict(s, "gate", "stub-v3-slow"), "candidate-failed-restored")

    def test_restore_at_the_same_generation_still_counts_in_a_gate(self):
        # A candidate identical to the saved spec leaves the generation where it was when it is restored.
        s = summary([{"candidate": "gate", "run": slow("stub-v1", gen=3), "restore": passing(gen=3)}], mode="gate")
        self.assertEqual(verdict(s, "gate", "stub-v1"), "candidate-failed-restored")

    def test_same_model_other_spec_is_not_the_candidate(self):
        s = summary([{"candidate": "gate", "run": passing("stub-v2"), "restore": None}], mode="gate")
        self.assertNotEqual(verdict(s, "gate", "stub-v2", "stub://another-profile"), "pass")

    def test_unapplied_candidate_then_restored(self):
        s = summary([{"candidate": "gate", "run": {"applied": False}, "restore": passing(gen=3)}], mode="gate")
        self.assertEqual(verdict(s, "gate", "stub-v2"), "candidate-failed-restored")

    def test_restore_of_another_spec_is_not_restored(self):
        rest = passing(gen=3)
        rest["wait"]["renderedArgs"] = ["--model", "stub-v1", "--model-path", "stub://other"]
        s = summary([{"candidate": "gate", "run": slow(), "restore": rest}], mode="gate")
        self.assertEqual(verdict(s, "gate", "stub-v3-slow"), "candidate-failed-restore-failed")

    def test_failed_and_restore_failed(self):
        s = summary([{"candidate": "gate", "run": slow(), "restore": {"applied": False}}], mode="gate")
        self.assertEqual(verdict(s, "gate", "stub-v3-slow"), "candidate-failed-restore-failed")

    def test_empty_is_not_a_pass(self):
        self.assertNotEqual(verdict(summary([], mode="gate"), "gate", "stub-v2"), "pass")


class CommandLine(unittest.TestCase):
    def run_cli(self, text, expect):
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
            f.write(text)
        try:
            return subprocess.run([sys.executable, "-I", os.path.join(HERE, "check_summary.py"), "--expect", expect,
                                   f.name], capture_output=True, text=True, timeout=30)
        finally:
            os.unlink(f.name)

    def test_pass_exits_zero(self):
        p = self.run_cli(json.dumps(summary(normal_rows())), "self-test")
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertEqual(json.loads(p.stdout)["verdict"], "pass")

    def test_broken_json_exits_one(self):
        for expect in ("self-test", "corrupted-lkg", "gate"):
            p = self.run_cli('{"candidates": [', expect)
            self.assertEqual(p.returncode, 1, p.stdout + p.stderr)
            self.assertNotEqual(json.loads(p.stdout)["verdict"], "pass")

    def test_empty_file_exits_one(self):
        p = self.run_cli("", "corrupted-lkg")
        self.assertEqual(p.returncode, 1, p.stdout + p.stderr)


if __name__ == "__main__":
    unittest.main()
