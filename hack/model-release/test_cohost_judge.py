"""The co-host cell's judge: a passing run directory, and each registered way it must fail."""

import copy
import json
import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import cohost_judge  # noqa: E402

UUID = "GPU-1111"
THRESHOLDS = {"ttftRatio": 1.25, "ttftSlackMs": 50.0, "ttftSloMs": 1000.0}
GUARD = {"rule": "cohost-recreate", "passed": True, "failures": 0, "covered": True}


def good_record():
    return {"verdict": "promote", "reasons": [], "arms": {"stable": {"ttftP99Ms": 120.0}, "canary": {"ttftP99Ms": 125.0}},
            "thresholds": dict(THRESHOLDS),
            "driver": {"action": "promote", "guard": dict(GUARD), "recheck": "ok: recomputed verdict promote matches the record",
                       "canaryStartGuard": dict(GUARD), "rollout": {"rolled": True}}}


def bad_record():
    return {"verdict": "rollback",
            "reasons": [{"code": "canary-ttft-regression", "relative": True, "absolute": True}],
            "arms": {"stable": {"ttftP99Ms": 130.0}, "canary": {"ttftP99Ms": 900.0}}, "thresholds": dict(THRESHOLDS),
            "driver": {"action": "remove-canary", "guard": dict(GUARD), "recheck": "ok: recomputed verdict rollback",
                       "canaryStartGuard": dict(GUARD), "stableUntouched": True}}


def reads():
    roles = ["stable-alone"] + ["canary"] * 6 + ["stable"] * 3 + ["reset"] * 3
    return [{"pod": f"p{i}", "role": r, "uuid": UUID, "kvTokens": 87376,
             "memoryUsedMiB": 10200 if r in ("stable-alone", "reset") else 20500, "memoryTotalMiB": 23028}
            for i, r in enumerate(roles)]


class CohostJudge(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        self.files = {
            "memory.json": reads(),
            "restarts.json": {"counts": {"p0": 0, "p1": 0}, "oomKilled": []},
            "baseline/summary.json": {"rows": 240, "ok": 240, "ttftP99Ms": 140.0},
            "gitops/check.json": {"passed": True},
        }
        for i in (1, 2, 3):
            self.files[f"good-{i}/release-record.json"] = good_record()
            self.files[f"bad-{i}/release-record.json"] = bad_record()

    def verdict(self):
        for name, obj in self.files.items():
            path = os.path.join(self.dir, name)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "w") as f:
                json.dump(obj, f)
        return cohost_judge.judge(self.dir)

    def test_a_complete_run_passes(self):
        out = self.verdict()
        self.assertEqual(out["verdict"], "PASS", out["findings"])

    def test_two_gpus_fail_the_fit(self):
        self.files["memory.json"][1]["uuid"] = "GPU-2222"
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_cache_other_than_the_profile_fails(self):
        self.files["memory.json"][0]["kvTokens"] = 44144
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_an_oom_fails_and_is_not_invalid(self):
        self.files["restarts.json"] = {"counts": {"p0": 1}, "oomKilled": ["p0"]}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_missing_round_fails(self):
        del self.files["bad-3/release-record.json"]
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_rollback_for_the_absolute_slo_alone_fails(self):
        # Both arms slowed by the shared card is not the regression the bad candidate is registered to show.
        # Stable 900 ms and canary 1,050 ms: over the absolute SLO, inside 1.25 x 900 + 50 = 1,175 ms.
        rec = self.files["bad-2/release-record.json"]
        rec["reasons"][0]["relative"] = False
        rec["arms"] = {"stable": {"ttftP99Ms": 900.0}, "canary": {"ttftP99Ms": 1050.0}}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_slow_stable_fails_the_bad_round(self):
        self.files["bad-1/release-record.json"]["arms"]["stable"]["ttftP99Ms"] = 1500.0
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_failed_request_during_promotion_fails(self):
        self.files["good-2/release-record.json"]["driver"]["guard"]["passed"] = False
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_stable_failure_while_the_canary_started_fails(self):
        start = self.files["good-1/release-record.json"]["driver"]["canaryStartGuard"]
        start["failures"], start["passed"] = 1, False
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_start_guard_that_did_not_span_the_start_fails(self):
        # No failures, but no stable answer after the canary was Ready: the guard stopped early.
        start = self.files["bad-2/release-record.json"]["driver"]["canaryStartGuard"]
        start["covered"], start["passed"] = False, False
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_the_stub_guard_rule_is_not_accepted(self):
        self.files["good-3/release-record.json"]["driver"]["guard"]["rule"] = "stable-continuous"
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_one_memory_read_is_not_the_inventory(self):
        self.files["memory.json"] = reads()[:2]
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_read_with_one_engine_resident_fails(self):
        self.files["memory.json"][3]["memoryUsedMiB"] = 10300
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_an_empty_restart_inventory_fails(self):
        self.files["restarts.json"] = {}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_baseline_that_failed_fails(self):
        self.files["baseline/summary.json"] = {"rows": 240, "ok": 0, "ttftP99Ms": None}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_baseline_with_most_requests_failed_fails(self):
        # Its p99 exists, but over the few that answered.
        self.files["baseline/summary.json"] = {"rows": 240, "ok": 100, "ttftP99Ms": 150.0}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_relative_flag_the_arms_do_not_support_fails(self):
        # The record says relative, but its own arms put the canary inside the bound.
        self.files["bad-1/release-record.json"]["arms"]["canary"]["ttftP99Ms"] = 200.0
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_other_thresholds_fail(self):
        self.files["bad-3/release-record.json"]["thresholds"]["ttftRatio"] = 1.1
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_an_unrechecked_verdict_fails(self):
        self.files["good-2/release-record.json"]["driver"]["recheck"] = "FAIL verdict: the record has promote"
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_stopped_run_fails(self):
        self.files["stopped.json"] = {"stopped": "good-2: the canary was not removed"}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_an_oom_beside_a_node_event_still_fails(self):
        self.files["external.json"] = {"events": ["node ip-x NotReady"]}
        self.files["restarts.json"] = {"counts": {"p0": 1}, "oomKilled": ["p0"]}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_an_external_event_makes_the_run_invalid(self):
        self.files["external.json"] = {"events": ["node ip-x NotReady"]}
        self.assertEqual(self.verdict()["verdict"], "INVALID")

    def test_a_history_that_is_not_the_registered_one_fails(self):
        # A step applied with kubectl instead of a commit shows here, not in any round's record.
        self.files["gitops/check.json"] = {"passed": False, "orderAsExpected": False}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_good_round_that_did_not_roll_fails(self):
        rec = copy.deepcopy(good_record())
        rec["driver"]["rollout"]["rolled"] = False
        self.files["good-1/release-record.json"] = rec
        self.assertEqual(self.verdict()["verdict"], "FAIL")


if __name__ == "__main__":
    unittest.main()
