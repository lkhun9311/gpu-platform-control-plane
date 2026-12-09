"""Tests for check_release.py, on the evidence the committed kind rehearsal produced.

The fixtures are run.sh's own output, not rows written for the test, so a field the runner never writes cannot be
what a test leans on.
Each mutation breaks one thing the registration requires and asserts the verdict and the reason it names.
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
import check_release as cr  # noqa: E402

# The rehearsal whose normal and corrupted runs are committed beside this file; README.md names the same one.
REHEARSAL = os.path.join(HERE, "rehearsals", "20261209T140929Z")


def load(run):
    d = os.path.join(REHEARSAL, run, "release-study")
    with open(os.path.join(d, "summary.json"), encoding="utf-8") as f:
        summary = json.load(f)
    return summary, cr.read_jsonl(os.path.join(d, "probe.jsonl"))


def row(summary, name):
    return next(r for r in summary["candidates"] if r["candidate"] == name)


class Fixture(unittest.TestCase):
    def setUp(self):
        self.s, self.p = load("normal")

    def score(self, expect="rehearsal", s=None, p=None):
        return cr.check(self.s if s is None else s, self.p if p is None else p, expect)

    def assertVerdict(self, result, verdict, needle):
        self.assertEqual(result["verdict"], verdict, result["problems"])
        self.assertTrue(any(needle in q for q in result["problems"]), result["problems"])


class TheRehearsalItself(Fixture):
    def test_the_normal_run_passes_as_a_rehearsal(self):
        r = self.score()
        self.assertEqual(r["verdict"], "pass", r["problems"])
        self.assertEqual([(x["candidate"], x["result"], x["restore"]) for x in r["rows"]],
                         [("healthy", "pass", "pass"), ("ttft-regression", "ttft", "pass"),
                          ("never-ready", "never-ready", "pass")])

    def test_a_kind_run_is_never_the_gpu_result(self):
        self.assertVerdict(self.score("gpu"), "incomplete", "not an EKS g5.xlarge or g5.2xlarge")

    def test_the_same_evidence_on_an_eks_card_would_pass_as_gpu(self):
        # Shows the gpu expectation differs from the rehearsal's in the node alone.
        s = copy.deepcopy(self.s)
        s["node"] = {"providerID": "aws:///ap-northeast-2a/i-0", "instanceType": "g5.xlarge"}
        self.assertEqual(self.score("gpu", s)["verdict"], "pass")

    def test_the_bound_is_derived_from_v1(self):
        reqs = self.s["v1"]["smoke"]["requests"]
        want = int(-(-1.5 * sorted(r["ttft_ms"] for r in reqs)[1] // 1))
        self.assertEqual(cr.derive_bound(self.s["v1"]), want)
        self.assertEqual(self.s["ttftBoundMs"], want)


class ItRefusesMissingEvidence(Fixture):
    def test_a_candidate_the_api_refused_is_incomplete_not_never_ready(self):
        # The first rehearsal's never-ready revision was a YAML integer and never applied; it must not count.
        s = copy.deepcopy(self.s)
        row(s, "never-ready")["run"] = {"applied": False}
        self.assertVerdict(self.score(s=s), "incomplete", "never-ready showed apply-failed")

    def test_a_missing_candidate(self):
        s = copy.deepcopy(self.s)
        s["candidates"] = s["candidates"][:2]
        self.assertVerdict(self.score(s=s), "incomplete", "want exactly")

    def test_candidates_out_of_order(self):
        s = copy.deepcopy(self.s)
        s["candidates"].reverse()
        self.assertVerdict(self.score(s=s), "incomplete", "want exactly")

    def test_a_smoke_without_its_warmup(self):
        s = copy.deepcopy(self.s)
        row(s, "healthy")["run"]["smoke"]["warmup"] = []
        self.assertVerdict(self.score(s=s), "incomplete", "healthy showed unreadable")

    def test_a_smoke_on_another_prompt(self):
        s = copy.deepcopy(self.s)
        row(s, "ttft-regression")["run"]["smoke"]["promptChars"] = 2
        self.assertVerdict(self.score(s=s), "incomplete", "ttft-regression showed unreadable")

    def test_a_wait_that_could_not_read_the_objects(self):
        s = copy.deepcopy(self.s)
        row(s, "healthy")["restore"]["wait"]["readError"] = True
        self.assertVerdict(self.score(s=s), "incomplete", "healthy's restore showed unreadable")

    def test_v1_over_its_ceiling(self):
        s = copy.deepcopy(self.s)
        for r in s["v1"]["smoke"]["requests"]:
            r["ttft_ms"] = cr.V1_CEILING_MS + 1
        self.assertVerdict(self.score(s=s), "incomplete", "v1 has no passing evidence")

    def test_no_probe_records(self):
        self.assertVerdict(self.score(p=[]), "incomplete", "left no records")

    def test_a_lost_probe_record(self):
        p = copy.deepcopy(self.p)
        del p[len(p) // 2]
        self.assertVerdict(self.score(p=p), "incomplete", "not numbered 0 to n-1")

    def test_a_stalled_prober(self):
        p = copy.deepcopy(self.p)
        for r in p[len(p) // 2:]:
            r["wall"] += cr.PROBE_MAX_GAP_S + 1
        self.assertVerdict(self.score(p=p), "incomplete", "was silent for")

    def test_phases_out_of_order(self):
        p = copy.deepcopy(self.p)
        p[-1]["phase"] = "v1"
        self.assertVerdict(self.score(p=p), "incomplete", "the prober saw phases")


class ItFailsTheWrongOutcome(Fixture):
    def test_a_never_ready_engine_that_never_restarted(self):
        # A slow load also times out unready; only an engine that exited is the registered failure.
        s = copy.deepcopy(self.s)
        row(s, "never-ready")["run"]["wait"]["newPodRestarts"] = 0
        self.assertVerdict(self.score(s=s), "fail", "never-ready showed other, want never-ready")

    def test_a_never_ready_candidate_that_answered_with_its_model(self):
        s = copy.deepcopy(self.s)
        req = row(s, "never-ready")["run"]["smoke"]["requests"][0]
        req.update(status=200, models=["qwen25-3b-release-v4-badrev"])
        self.assertVerdict(self.score(s=s), "fail", "never-ready showed other")

    def test_a_slow_candidate_with_one_fast_request(self):
        s = copy.deepcopy(self.s)
        req = row(s, "ttft-regression")["run"]["smoke"]["requests"][0]
        req.update(ttft_ms=1.0, causes=[])
        self.assertVerdict(self.score(s=s), "fail", "ttft-regression showed other, want ttft")

    def test_a_slow_candidate_that_also_named_the_wrong_model(self):
        s = copy.deepcopy(self.s)
        for req in row(s, "ttft-regression")["run"]["smoke"]["requests"]:
            req.update(models=["qwen25-3b-release-v1"], causes=["ttft", "wrong-model"])
        self.assertVerdict(self.score(s=s), "fail", "ttft-regression showed other")

    def test_a_healthy_candidate_over_the_bound(self):
        s = copy.deepcopy(self.s)
        for req in row(s, "healthy")["run"]["smoke"]["requests"]:
            req.update(ttft_ms=s["ttftBoundMs"] + 1, causes=["ttft"])
        row(s, "healthy")["run"].update(smokeExit=1)
        row(s, "healthy")["run"]["smoke"]["pass"] = False
        self.assertVerdict(self.score(s=s), "fail", "healthy showed ttft, want pass")

    def test_a_restore_that_rendered_another_revision(self):
        s = copy.deepcopy(self.s)
        args = row(s, "healthy")["restore"]["wait"]["renderedArgs"]
        args[args.index(f"--revision={cr.REV_3B}")] = f"--revision={cr.REV_7B}"
        self.assertVerdict(self.score(s=s), "fail", "healthy's restore showed other, want pass")

    def test_a_loosened_bound(self):
        s = copy.deepcopy(self.s)
        s["ttftBoundMs"] += 1000
        self.assertVerdict(self.score(s=s), "fail", "v1's evidence sets")

    def test_one_smoke_copied_into_two_records(self):
        s = copy.deepcopy(self.s)
        row(s, "never-ready")["restore"]["smoke"]["runId"] = row(s, "healthy")["restore"]["smoke"]["runId"]
        self.assertVerdict(self.score(s=s), "fail", "more than one record")

    def test_a_restore_applied_before_its_candidate(self):
        s = copy.deepcopy(self.s)
        h = row(s, "healthy")
        h["restore"]["generation"], h["run"]["generation"] = h["run"]["generation"], h["restore"]["generation"]
        for ev in (h["run"], h["restore"]):
            ev["wait"]["wantGeneration"] = ev["generation"]
        self.assertVerdict(self.score(s=s), "fail", "strictly increasing generations")

    def test_a_restore_that_did_not_end_served(self):
        p = copy.deepcopy(self.p)
        for r in [r for r in p if r["phase"] == "never-ready/restore"][-cr.SERVED_TAIL:]:
            r["ok"] = False
        self.assertVerdict(self.score(p=p), "fail", "never-ready/restore did not end with")


class TheCorruptedRun(unittest.TestCase):
    def setUp(self):
        self.s, self.p = load("corrupt")

    def test_it_is_caught_as_registered(self):
        r = cr.check(self.s, self.p, "corrupted-lkg")
        self.assertEqual(r["verdict"], "pass", r["problems"])
        self.assertEqual({x["restore"] for x in r["rows"]}, {"ttft"})

    def test_scored_as_a_normal_rehearsal_it_fails_on_its_restores(self):
        r = cr.check(self.s, self.p, "rehearsal")
        self.assertEqual(r["verdict"], "fail", r["problems"])
        self.assertEqual(sum("restore showed other, want pass" in q for q in r["problems"]), 3, r["problems"])

    def test_the_flag_alone_does_not_make_a_normal_run_corrupted(self):
        s, p = load("normal")
        s = copy.deepcopy(s)
        s["corruptLastKnownGood"] = True
        r = cr.check(s, p, "corrupted-lkg")
        self.assertEqual(r["verdict"], "fail", r["problems"])


class TheCommandLine(unittest.TestCase):
    def run_cli(self, *args):
        return subprocess.run([sys.executable, "-I", "-B", os.path.join(HERE, "check_release.py"), *args],
                              capture_output=True, text=True, check=False)

    def test_exit_codes(self):
        d = os.path.join(REHEARSAL, "normal", "release-study")
        ok = self.run_cli("--expect", "rehearsal", "--probe", os.path.join(d, "probe.jsonl"), os.path.join(d, "summary.json"))
        self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)
        gpu = self.run_cli("--expect", "gpu", "--probe", os.path.join(d, "probe.jsonl"), os.path.join(d, "summary.json"))
        self.assertEqual(gpu.returncode, 2, gpu.stdout)
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
            f.write("{not json")
        try:
            bad = self.run_cli("--expect", "gpu", "--probe", os.path.join(d, "probe.jsonl"), f.name)
        finally:
            os.unlink(f.name)
        self.assertEqual(bad.returncode, 2)
        self.assertEqual(json.loads(bad.stdout)["verdict"], "incomplete")

    def test_derive_bound(self):
        d = os.path.join(REHEARSAL, "normal", "release-study")
        out = self.run_cli("--derive-bound", os.path.join(d, "v1", "evidence.json"))
        self.assertEqual(out.returncode, 0, out.stderr)
        with open(os.path.join(d, "summary.json"), encoding="utf-8") as f:
            self.assertEqual(int(out.stdout), json.load(f)["ttftBoundMs"])


if __name__ == "__main__":
    unittest.main()
