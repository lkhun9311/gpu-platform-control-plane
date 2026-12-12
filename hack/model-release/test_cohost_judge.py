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


def good_record():
    return {"verdict": "promote", "reasons": [], "arms": {"stable": {"ttftP99Ms": 120.0}},
            "thresholds": {"ttftSloMs": 1000.0},
            "driver": {"action": "promote", "guard": {"rule": "cohost-recreate", "passed": True},
                       "canaryStartGuard": {"rows": 40, "failures": 0}, "rollout": {"rolled": True}}}


def bad_record():
    return {"verdict": "rollback",
            "reasons": [{"code": "canary-ttft-regression", "relative": True, "absolute": True}],
            "arms": {"stable": {"ttftP99Ms": 130.0}}, "thresholds": {"ttftSloMs": 1000.0},
            "driver": {"action": "remove-canary", "guard": {"rule": "cohost-recreate", "passed": True},
                       "canaryStartGuard": {"rows": 40, "failures": 0}, "stableUntouched": True}}


class CohostJudge(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        self.files = {
            "memory.json": [{"pod": p, "uuid": UUID, "kvTokens": 87376, "memoryUsedMiB": 20500, "memoryTotalMiB": 23028}
                            for p in ("stable-a", "canary-b")],
            "restarts.json": {"counts": {"stable-a": 0, "canary-b": 0}, "oomKilled": []},
            "baseline/summary.json": {"rows": 240},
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
        self.files["restarts.json"] = {"counts": {"stable-a": 1}, "oomKilled": ["stable-a"]}
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_missing_round_fails(self):
        del self.files["bad-3/release-record.json"]
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_rollback_for_the_absolute_slo_alone_fails(self):
        # Both arms slowed by the shared card is not the regression the bad candidate is registered to show.
        rec = self.files["bad-2/release-record.json"]
        rec["reasons"][0]["relative"] = False
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_slow_stable_fails_the_bad_round(self):
        self.files["bad-1/release-record.json"]["arms"]["stable"]["ttftP99Ms"] = 1500.0
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_failed_request_during_promotion_fails(self):
        self.files["good-2/release-record.json"]["driver"]["guard"]["passed"] = False
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_a_stable_failure_while_the_canary_started_fails(self):
        self.files["good-1/release-record.json"]["driver"]["canaryStartGuard"]["failures"] = 1
        self.assertEqual(self.verdict()["verdict"], "FAIL")

    def test_the_stub_guard_rule_is_not_accepted(self):
        self.files["good-3/release-record.json"]["driver"]["guard"]["rule"] = "stable-continuous"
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
