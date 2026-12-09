"""Tests for check_release.py, on the evidence the committed kind rehearsal produced.

The fixtures are run.sh's own output, not rows written for the test, so a field the runner never writes cannot be
what a test leans on.
Each mutation breaks one thing the registration requires and asserts the verdict and the reason it names.
"""

import copy
import glob
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import check_release as cr  # noqa: E402

# The rehearsals whose runs are committed beside this file, one per card count; README.md names the same ones.
# 20261209T140929Z, the first, predates the evidence the review asked for and is kept only as the record it was.
# A missing one is a failure, never a skip: a scorer whose fixtures are absent has been checked against nothing.
# It is looked up when a test needs it, not at import, so the tests that read no rehearsal still run and report.
README = os.path.join(HERE, "README.md")


def rehearsal(cards):
    found = sorted(glob.glob(os.path.join(HERE, "rehearsals", f"*-cards{cards}")))
    if not found:
        raise RuntimeError(f"no rehearsals/*-cards{cards} is committed; run rehearse-kind.sh with CARDS={cards} first")
    return found[-1]


def load(run, cards=1):
    d = os.path.join(rehearsal(cards), run, "release-study")
    with open(os.path.join(d, "summary.json"), encoding="utf-8") as f:
        summary = json.load(f)
    return summary, cr.read_jsonl(os.path.join(d, "probe.jsonl"))


def on_eks(s, waited=cr.WAIT_S):
    """The same evidence as if from two or one EKS cards, with the registered wait, for the gpu expectation."""
    s = copy.deepcopy(s)
    s["node"] = {"providerID": "aws:///ap-northeast-2a/i-0", "instanceType": "g5.xlarge"}
    for n in s["nodesStart"] + s["nodesEnd"]:
        n.update(providerID="aws:///ap-northeast-2a/i-" + n["name"], instanceType="g5.xlarge")
    for c in s["candidates"]:
        for k in ("run", "restore"):
            w = c[k]["wait"]
            if w.get("result") == "timeout":
                w["waitedSeconds"] = waited
    return s


def row(summary, name):
    return next(r for r in summary["candidates"] if r["candidate"] == name)


class Fixture(unittest.TestCase):
    def setUp(self):
        self.s, self.p = load("normal")

    def score(self, expect="rehearsal", s=None, p=None, sha=None):
        return cr.check(self.s if s is None else s, self.p if p is None else p, expect, 1, sha)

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
        # Shows the gpu expectation differs from the rehearsal's in the nodes and the registered wait alone.
        r = self.score("gpu", on_eks(self.s))
        self.assertEqual(r["verdict"], "pass", r["problems"])

    def test_a_shortened_wait_is_not_the_gpu_result(self):
        # Codex review of 1c69cc60: a rehearsal's 120 s wait passed as the registered 900 s.
        # Mutation that turns this red: drop the waitedSeconds check for --expect gpu.
        self.assertVerdict(self.score("gpu", on_eks(self.s, waited=120)), "incomplete", "never-ready showed unreadable")

    def test_the_outage_is_named_for_what_it_measures(self):
        svc = self.score()["service"]
        self.assertTrue(svc["healthy"]["answered"])
        self.assertIn("unservedFromPhaseStartS", svc["healthy"])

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
        p[-1]["records"] -= 1
        self.assertVerdict(self.score(p=p), "incomplete", "not numbered 0 to n-1")

    def test_a_stalled_prober(self):
        p = copy.deepcopy(self.p)
        for r in p[len(p) // 2:-1]:
            r["wall"] += cr.PROBE_MAX_GAP_S + 1
        self.assertVerdict(self.score(p=p), "incomplete", "was silent for")

    def test_phases_out_of_order(self):
        p = copy.deepcopy(self.p)
        p[-2]["phase"] = "v1"
        self.assertVerdict(self.score(p=p), "incomplete", "the prober saw phases")

    # Codex review of 1c69cc60: dropping the last eight records left a contiguous prefix that passed.
    # Mutation that turns this red: drop the end-record check from probe_report.
    def test_a_probe_file_cut_short(self):
        self.assertVerdict(self.score(p=copy.deepcopy(self.p[:-8])), "incomplete", "end record")

    def test_an_end_record_that_counts_other_records(self):
        p = copy.deepcopy(self.p)
        p[-1]["records"] += 1
        self.assertVerdict(self.score(p=p), "incomplete", "end record")

    # Codex review of 1c69cc60: a null line crashed the scorer with exit 3 instead of grading it incomplete.
    def test_a_line_that_is_not_a_record(self):
        p = copy.deepcopy(self.p)
        p.insert(3, None)
        self.assertVerdict(self.score(p=p), "incomplete", "not a record")

    # Codex review of 1c69cc60: the normal summary passed with the corrupted run's probe file.
    # Mutation that turns this red: stop comparing the probe file's digest with the summary's.
    def test_a_probe_file_from_another_run(self):
        self.assertVerdict(self.score(sha="0" * 64), "incomplete", "not the one this summary recorded")

    # Codex review of 1c69cc60: a Spot card replaced between candidates would pass under the first card's identity.
    # Mutation that turns this red: stop comparing nodesEnd with nodesStart.
    def test_a_card_replaced_during_the_run(self):
        s = copy.deepcopy(self.s)
        s["nodesEnd"][0]["providerID"] += "-replaced"
        self.assertVerdict(self.score(s=s), "incomplete", "a card was replaced")

    def test_an_engine_on_a_node_the_run_did_not_record(self):
        s = copy.deepcopy(self.s)
        row(s, "healthy")["run"]["wait"]["engineNodes"].append("elsewhere")
        self.assertVerdict(self.score(s=s), "incomplete", "outside the run's GPU nodes")

    # Mutation that turns this red: drop the summary's card count check.
    def test_a_one_card_summary_scored_as_two(self):
        self.assertVerdict(cr.check(self.s, self.p, "rehearsal", 2), "incomplete", "-card run, scored as 2")


class ItFailsTheWrongOutcome(Fixture):
    def test_a_never_ready_engine_that_never_restarted(self):
        # A slow load also times out unready; only an engine that exited is the registered failure.
        s = copy.deepcopy(self.s)
        row(s, "never-ready")["run"]["wait"]["newPodRestarts"] = 0
        self.assertVerdict(self.score(s=s), "fail", "never-ready showed other, want never-ready")

    # Codex review of 1c69cc60: a candidate that served one probe and then crashed still passed as never Ready.
    # Mutation that turns this red: stop passing the phase's answered probes to classify.
    def test_a_never_ready_candidate_that_answered_a_probe(self):
        p = copy.deepcopy(self.p)
        rec = next(r for r in p if r.get("phase") == "never-ready/candidate")
        rec.update(ok=True, status=200, models=[rec["model"]])
        self.assertVerdict(self.score(p=p), "fail", "never-ready showed other, want never-ready")

    # Mutation that turns this red: drop newPodReadySeen from the never-ready conditions.
    def test_a_never_ready_candidate_once_seen_ready(self):
        s = copy.deepcopy(self.s)
        row(s, "never-ready")["run"]["wait"]["newPodReadySeen"] = True
        self.assertVerdict(self.score(s=s), "fail", "never-ready showed other")

    # Codex review of 1c69cc60: a restore at --max-num-seqs=1 passed, though it is not the engine that passed as v1.
    # Mutation that turns this red: drop the full-rendering comparison of each restore with v1.
    def test_a_restore_that_rendered_other_engine_arguments(self):
        s = copy.deepcopy(self.s)
        args = row(s, "healthy")["restore"]["wait"]["renderedArgs"]
        i = next(i for i, a in enumerate(args) if a.startswith("--max-num-seqs="))
        args[i] = "--max-num-seqs=1"
        self.assertVerdict(self.score(s=s), "fail", "healthy's restore rendered")

    # Mutation that turns this red: drop the renderedStrategy check from classify.
    def test_a_release_rendered_with_a_surge_in_the_one_card_run(self):
        s = copy.deepcopy(self.s)
        row(s, "healthy")["run"]["wait"]["renderedStrategy"] = cr.SURGE
        self.assertVerdict(self.score(s=s), "fail", "healthy showed other, want pass")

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
        for r in [r for r in p if r.get("phase") == "never-ready/restore"][-cr.SERVED_TAIL:]:
            r["ok"] = False
        self.assertVerdict(self.score(p=p), "fail", "never-ready/restore did not end with")


class TheTwoCardRun(unittest.TestCase):
    def setUp(self):
        self.s, self.p = load("normal", cards=2)

    def score(self, expect="rehearsal", s=None, p=None):
        return cr.check(self.s if s is None else s, self.p if p is None else p, expect, 2)

    def test_it_passes_with_no_failed_probe(self):
        r = self.score()
        self.assertEqual(r["verdict"], "pass", r["problems"])
        self.assertEqual([(x["candidate"], x["result"], x["restore"]) for x in r["rows"]],
                         [("healthy", "pass", "pass"), ("ttft-regression", "ttft", "pass"),
                          ("never-ready", "never-ready", "pass")])
        self.assertEqual(r["service"]["releasesFailedProbes"], 0)

    def test_it_would_pass_as_gpu_on_two_eks_cards(self):
        r = self.score("gpu", on_eks(self.s))
        self.assertEqual(r["verdict"], "pass", r["problems"])

    # The two-card claim itself.
    # Mutation that turns this red: drop the failed-probe count for two cards.
    def test_one_failed_probe_during_a_release(self):
        p = copy.deepcopy(self.p)
        rec = next(r for r in p if r.get("phase") == "healthy/candidate")
        rec.update(ok=False, status=502)
        self.assertEqual(self.score(p=p)["verdict"], "fail")
        self.assertTrue(any("probes failed during the releases" in q for q in self.score(p=p)["problems"]))

    # The surge keeps v1 serving through never-ready, so a smoke that failed there means it did not.
    def test_a_never_ready_candidate_whose_smoke_failed(self):
        s = copy.deepcopy(self.s)
        row(s, "never-ready")["run"]["smokeExit"] = 1
        r = self.score(s=s)
        self.assertEqual(r["verdict"], "fail", r["problems"])
        self.assertTrue(any("never-ready showed other" in q for q in r["problems"]), r["problems"])

    # Mutation that turns this red: drop the check that two cards were both used.
    def test_engines_that_never_left_one_card(self):
        s = copy.deepcopy(self.s)
        one = s["nodesStart"][0]["name"]
        for ev in [s["v1"]] + [c[k] for c in s["candidates"] for k in ("run", "restore")]:
            ev["wait"]["engineNodes"] = [one]
        r = self.score(s=s)
        self.assertTrue(any("second card was never used" in q for q in r["problems"]), r["problems"])

    def test_one_card_recorded(self):
        s = copy.deepcopy(self.s)
        s["nodesStart"] = s["nodesEnd"] = s["nodesStart"][:1]
        self.assertEqual(self.score(s=s)["verdict"], "incomplete")

    # Mutation that turns this red: drop the renderedStrategy check from classify.
    def test_a_release_rendered_with_recreate_in_the_two_card_run(self):
        s = copy.deepcopy(self.s)
        row(s, "healthy")["run"]["wait"]["renderedStrategy"] = cr.RECREATE
        r = self.score(s=s)
        self.assertTrue(any("healthy showed other" in q for q in r["problems"]), r["problems"])


class TheRunnerRefusesBeforeAnyCluster(unittest.TestCase):
    """The refusals run.sh makes from its environment alone, before it reads a cluster, so no cluster is needed."""

    def run_sh(self, **env):
        with tempfile.TemporaryDirectory() as d:
            e = {"PATH": os.environ["PATH"], "HOME": d, "CONTEXT": "no-such-context", "EXDIR": d, **env}
            out = subprocess.run(["bash", os.path.join(HERE, "run.sh"), "prepare"], env=e, capture_output=True,
                                 text=True, check=False, timeout=60)
            stopped, why = os.path.join(d, "release-study", "STOPPED"), ""
            if os.path.exists(stopped):
                with open(stopped, encoding="utf-8") as f:
                    why = f.read()
        return out.returncode, why + out.stderr

    def test_a_card_count_it_does_not_know(self):
        rc, why = self.run_sh(RELEASE_CARDS="3")
        self.assertNotEqual(rc, 0)
        self.assertIn("RELEASE_CARDS must be 1 or 2", why)

    def test_a_paid_run_with_a_rehearsal_wait(self):
        rc, why = self.run_sh(WAIT_S="120")
        self.assertNotEqual(rc, 0)
        self.assertIn("only a rehearsal may change it", why)

    def test_a_paid_run_with_a_corrupted_saved_spec(self):
        rc, why = self.run_sh(CORRUPT_LKG="1")
        self.assertNotEqual(rc, 0)
        self.assertIn("only a rehearsal may set it", why)


class TheRunnerRunsOnlyTheRecordedCommit(unittest.TestCase):
    """A paid run refuses study files that are not the commit prepare recorded, at prepare and again at run.

    A throwaway git repository holding copies of the runner stands in for the checkout, so no cluster is needed.
    Each refusal comes before the first kubectl call, and a clean tree is shown to get past it to that call.
    """

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = tmp.name
        self.repo = os.path.join(tmp.name, "repo")
        self.study = os.path.join(self.repo, "hack", "eks-serve", "release-study")
        os.makedirs(self.study)
        for f in ("run.sh", "lib.sh", "check_release.py"):
            shutil.copy(os.path.join(HERE, f), self.study)
        # The repository ignores the bytecode the runner's own python3 call leaves, and so does this stand-in.
        with open(os.path.join(self.repo, ".gitignore"), "w", encoding="utf-8") as f:
            f.write("__pycache__/\n")
        self.git("init", "-q")
        self.git("add", "-A")
        self.git("commit", "-q", "-m", "test: the runner")
        self.out = os.path.join(tmp.name, "ex", "release-study")
        os.makedirs(self.out)

    def env(self, **extra):
        # No global or system git configuration, so a hook or signing setting on this machine cannot change the result.
        return {"PATH": os.environ["PATH"], "HOME": self.home, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
                **extra}

    def git(self, *args):
        return subprocess.run(["git", "-C", self.repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", *args],
                              env=self.env(), capture_output=True, text=True, check=True).stdout.strip()

    def run_sh(self, sub):
        e = self.env(CONTEXT="no-such-context", EXDIR=os.path.dirname(self.out),
                     STUDY_DEADLINE=str(int(time.time()) + 10**6))
        out = subprocess.run(["bash", os.path.join(self.study, "run.sh"), sub], env=e, capture_output=True, text=True,
                             check=False, timeout=120)
        stopped, why = os.path.join(self.out, "STOPPED"), ""
        if os.path.exists(stopped):
            with open(stopped, encoding="utf-8") as f:
                why = f.read()
        return out.returncode, why

    def prepared(self):
        """The state prepare leaves, as far as run reads it before its first kubectl call."""
        with open(os.path.join(self.out, "tooling-commit.txt"), "w", encoding="utf-8") as f:
            f.write(self.git("rev-parse", "HEAD") + "\n")
        open(os.path.join(self.out, "prepared"), "w", encoding="utf-8").close()

    def edit_scorer(self):
        with open(os.path.join(self.study, "check_release.py"), "a", encoding="utf-8") as f:
            f.write("# edited\n")

    def test_prepare_refuses_an_edited_scorer(self):
        self.edit_scorer()
        rc, why = self.run_sh("prepare")
        self.assertEqual(rc, 1)
        self.assertIn("the study's files differ from", why)

    # Codex review of 1c69cc60: the scorer that decides the paid result is read hours after prepare checked the tree.
    # Mutation that turns this red: drop the tooling_drift check at the start of run.
    def test_run_refuses_a_scorer_edited_after_prepare(self):
        self.prepared()
        self.edit_scorer()
        rc, why = self.run_sh("run")
        self.assertEqual(rc, 1)
        self.assertIn("the study's files differ from", why)
        self.assertIn("nothing was released", why)

    def test_run_refuses_another_commit_checked_out_after_prepare(self):
        self.prepared()
        self.edit_scorer()
        self.git("commit", "-q", "-am", "test: another scorer")
        rc, why = self.run_sh("run")
        self.assertEqual(rc, 1)
        self.assertIn("not the commit prepare recorded", why)

    def test_an_unchanged_tree_gets_past_the_check(self):
        # Without this, the two refusals above could be any stop at all.
        self.prepared()
        rc, why = self.run_sh("run")
        self.assertEqual(rc, 1)
        self.assertNotIn("differ from", why)
        self.assertNotIn("not the commit prepare recorded", why)
        self.assertIn("prober", why)


class TheRegistration(unittest.TestCase):
    """What README.md says the scorer reports must be what the scorer reports."""

    # Codex review of 1c69cc60: the outage was registered as measured from the apply, which no record holds.
    # Mutation that turns this red: put back README.md's unservedFromApplyS.
    def test_the_outage_figure_is_named_as_the_scorer_names_it(self):
        phases = ["v1"] + [f"{c}/{k}" for c in cr.ORDER for k in ("candidate", "restore")]
        recs = [{"seq": i, "wall": float(i), "phase": ph, "ok": True}
                for i, ph in enumerate(ph for ph in phases for _ in range(cr.SERVED_TAIL))]
        recs.append({"end": True, "records": len(recs)})
        problems = []
        keys = set(cr.probe_report(recs, problems)["healthy"])
        self.assertEqual(problems, [])
        with open(README, encoding="utf-8") as f:
            named = set(re.findall(r"`(unserved\w*)`", f.read()))
        self.assertTrue(named, "README.md names no unserved figure")
        self.assertLessEqual(named, keys)


class TheRegisteredConstants(unittest.TestCase):
    def test_the_gpu_wait_is_the_one_lib_sh_registers(self):
        out = subprocess.run(["bash", "-c", '. "$1" && echo "$RELEASE_WAIT_S"', "_", os.path.join(HERE, "lib.sh")],
                             capture_output=True, text=True, check=True)
        self.assertEqual(int(out.stdout), cr.WAIT_S)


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

    def test_a_null_record_is_incomplete_not_a_crash(self):
        d = os.path.join(rehearsal(1), "normal", "release-study")
        with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False) as f:
            f.write("null\n")
        try:
            out = self.run_cli("--expect", "rehearsal", "--probe", f.name, os.path.join(d, "summary.json"))
        finally:
            os.unlink(f.name)
        self.assertEqual(out.returncode, 2, out.stdout + out.stderr)

    def test_another_runs_probe_file_is_incomplete(self):
        d = os.path.join(rehearsal(1), "normal", "release-study")
        other = os.path.join(rehearsal(1), "corrupt", "release-study", "probe.jsonl")
        out = self.run_cli("--expect", "rehearsal", "--probe", other, os.path.join(d, "summary.json"))
        self.assertEqual(out.returncode, 2, out.stdout)

    def test_exit_codes(self):
        d = os.path.join(rehearsal(1), "normal", "release-study")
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
        d = os.path.join(rehearsal(1), "normal", "release-study")
        out = self.run_cli("--derive-bound", os.path.join(d, "v1", "evidence.json"))
        self.assertEqual(out.returncode, 0, out.stderr)
        with open(os.path.join(d, "summary.json"), encoding="utf-8") as f:
            self.assertEqual(int(out.stdout), json.load(f)["ttftBoundMs"])


if __name__ == "__main__":
    unittest.main()
