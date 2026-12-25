"""Tests score_reproduce.py on a synthetic run built to pass every line, and on copies bent one rule at a time.

    python3 hack/eks-serve/holdcap-study/test_score_reproduce.py

The registered tolerance is a number, so one test also derives it again from the committed archives with combined.py
and fails if the two ever disagree.
"""

import hashlib
import json
import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cell_check  # noqa: E402
import combined  # noqa: E402
import score  # noqa: E402
import score_reproduce  # noqa: E402
from test_score_capacity import HARNESS, Run, slow_premium, synthetic_traces  # noqa: E402

P = score.PREMIUM
HERE = os.path.dirname(os.path.abspath(__file__))
RUNS = os.path.join(HERE, "runs")


def wall_clock(r: dict) -> dict:
    """The clock a replay would record for a row whose wall-clock stamps are exact."""
    origin = r["replayOriginUnixNanos"]
    first = r["firstTokenUnixNanos"] - origin
    gaps = r.get("contentGapsMicros") or []
    return {"originUnixNanos": origin, "intendedNanos": r["scheduledOffsetMs"] * 10**6,
            "sendNanos": r["sendUnixNanos"] - origin, "transportWriteNanos": r["sendUnixNanos"] - origin,
            "firstContentNanos": first, "lastContentNanos": first + (sum(gaps) + len(gaps)) * 1000,
            "terminalNanos": r["returnedUnixNanos"] - origin}


class ReproduceRun(Run):
    """The capacity fixture's Shared and SharedOff cells, restamped with the reproduction study."""

    def __init__(self, root, traces):
        self.traces = traces
        self.run = os.path.join(root, "run")
        os.makedirs(os.path.join(self.run, "cells"))
        self.identity = {"argo": {"gateway": "abc"}, "node": "aws:///ap-northeast-2c/i-1",
                         "pods": {"gateway": {"uid": "g", "restarts": 0}}}
        with open(os.path.join(self.run, "identity-start.json"), "w") as f:
            json.dump(self.identity, f)
        with open(os.path.join(self.run, "benchharness.sha256"), "w") as f:
            f.write(HARNESS + "\n")
        with open(os.path.join(self.run, "study-id.txt"), "w") as f:
            f.write(score_reproduce.STUDY + "\n")
        n = 0
        for seed in score_reproduce.SEEDS:
            for arm in score_reproduce.ORDER[seed]:
                n += 1
                name = f"{seed}-{arm}"
                self.cell(name, n)
                self.restamp(name)

    def restamp(self, name):
        self.edit_rows(name, lambda r, k: r.update(study=score_reproduce.STUDY))
        path = os.path.join(self.dir(name), "raw.jsonl.sender.json")
        with open(path) as f:
            sender = json.load(f)
        sender["study"] = score_reproduce.STUDY
        with open(path, "w") as f:
            json.dump(sender, f)

    def cell(self, name, order):
        # The capacity fixture builds the same cells under its arm names; they are moved to this study's.
        seed, arm = name.split("-")
        capacity = {"HoldCap": "Shared", "Off": "SharedOff"}[arm]
        super().cell(f"{seed}-{capacity}", order)
        os.rename(self.dir(f"{seed}-{capacity}"), self.dir(name))
        path = os.path.join(self.dir(name), "cell.json")
        with open(path) as f:
            meta = json.load(f)
        meta["cell"] = name
        with open(path, "w") as f:
            json.dump(meta, f)

    def sums(self, d):
        # The reproduction scores the replay's monotonic clock, so every row gets one derived from its wall times at
        # the moment its sums are taken, unless a test pinned a clock of its own to differ from them.
        path = os.path.join(d, "raw.jsonl")
        if os.path.exists(path):
            with open(path) as f:
                rows = [json.loads(line) for line in f]
            for r in rows:
                if not r.pop("pinnedClock", False):
                    r["clock"] = wall_clock(r)
                else:
                    r["pinnedClock"] = True
            with open(path, "w") as f:
                f.writelines(json.dumps(r) + "\n" for r in rows)
        super().sums(d)

    def edit_samples(self, name, fn):
        path = os.path.join(self.dir(name), "samples.jsonl")
        with open(path) as f:
            rows = [json.loads(line) for line in f]
        for x in rows:
            fn(x)
        with open(path, "w") as f:
            f.writelines(json.dumps(x) + "\n" for x in rows)
        self.sums(self.dir(name))

    def judge(self, report=None):
        for name in os.listdir(os.path.join(self.run, "cells")):
            self.sums(os.path.join(self.run, "cells", name))
        return score_reproduce.judge(self.run, self.traces, self.identity, report)


class ReproduceTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = ReproduceRun(self.tmp, os.path.join(self.tmp, "traces"))
        for seed in score_reproduce.SEEDS:
            # SharedOff's premium as every earlier Off cell had it: about 1,500 ms at the p99.
            self.r.edit_rows(f"{seed}-Off", slow_premium(1500, 10))

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def verdict(self):
        verdict, lines = self.r.judge()
        return verdict, "\n".join(lines)

    def test_the_fixture_reproduces(self):
        verdict, text = self.verdict()
        self.assertEqual(verdict, "reproduced", text)
        self.assertIn("R3 Shared / SharedOff premium p99 400.0 / 1500.0 ms = 0.267", text)

    def test_the_contender_cost_against_off_is_reported_per_block(self):
        report = []
        self.r.judge(report)
        lines = [line for line in report if "contender cost" in line]
        self.assertEqual(len(lines), 3, report)
        self.assertTrue(lines[0].startswith("block 851 contender cost (reported, not judged): HoldCap "), lines[0])
        self.assertIn(" against Off ", lines[0])

    # The 2026-12-13 cold review (P2-11): the earlier guardrails are reported beside the verdict, not dropped.
    def test_the_earlier_guardrails_are_reported_per_block(self):
        report = []
        self.r.judge(report)
        lines = [line for line in report if "earlier guardrails" in line]
        self.assertEqual(len(lines), 3, report)
        self.assertIn("block 851 earlier guardrails (reported, not judged): premium content-event gap p99 HoldCap ", lines[0])
        self.assertIn("(the 2026-10 bound 1.25)", lines[0])
        self.assertIn("contender p50 HoldCap / Off ", lines[0])
        self.assertIn("(the 2026-10 bound 1.5)", lines[0])

    # P2-9: Off's own attainment of the SLO is published, since R3 is relative and does not say Off missed it.
    def test_off_attainment_of_the_slo_is_reported(self):
        report = []
        self.r.judge(report)
        lines = [line for line in report if "Off against the 2026-12-11 SLO" in line]
        self.assertEqual(len(lines), 3, report)
        self.assertTrue(lines[0].startswith("block 851 Off against the 2026-12-11 SLO (reported, not judged): misses; "), lines[0])

    # P2-7: requests the service failed are counted beside the validity check, so a cell voided as invalid still shows
    # the failures it observed.
    def test_service_failures_are_reported_even_for_an_invalid_cell(self):
        def fail(r, k):
            if r["tenant"] == P and k < 3:
                r["httpStatus"] = 502
                r.pop("admissionReason", None)
        self.r.edit_rows("852-HoldCap", fail)
        report = []
        verdict, lines = self.r.judge(report)
        self.assertEqual(verdict, "inconclusive", lines)
        self.assertIn("852-HoldCap service failures (reported beside validity): premium 3 of 300 not served "
                      "(HTTP 502: 3); contender 0 of 30 not served", report)

    # The review of a5e66fb7: Off's attainment needs no HoldCap cell, so a missing HoldCap cell must not hide it.
    def test_off_attainment_is_reported_without_its_holdcap_cell(self):
        shutil.rmtree(self.r.dir("851-HoldCap"))
        report = []
        self.r.judge(report)
        self.assertTrue(any(line.startswith("block 851 Off against the 2026-12-11 SLO (reported, not judged): ")
                            for line in report), report)

    # A request with no HTTP response carries status 0 and its cause in errorKind, which the breakdown must keep.
    def test_a_failure_without_a_response_keeps_its_recorded_cause(self):
        def timeout(r, k):
            if r["tenant"] == P and k < 2:
                r.update(httpStatus=0, errorKind="timeout")
        self.r.edit_rows("853-Off", timeout)
        report = []
        self.r.judge(report)
        self.assertIn("853-Off service failures (reported beside validity): premium 2 of 300 not served (timeout: 2); "
                      "contender 0 of 30 not served", report)

    def test_a_start_that_froze_no_gateway_is_inconclusive(self):
        # Without the frozen gateway no sample can be held against it, so the cells' gateway check has nothing to say.
        self.r.identity["pods"] = {"operator": {"uid": "o", "restarts": 0}}
        for name in os.listdir(os.path.join(self.r.run, "cells")):
            with open(os.path.join(self.r.dir(name), "identity-after.json"), "w") as f:
                json.dump(self.r.identity, f)
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, "inconclusive", lines)
        self.assertTrue(any("gateway" in line for line in lines), lines)

    def test_a_sample_without_its_time_voids_its_cell_and_not_the_run(self):
        self.r.edit_rows("851-HoldCap", slow_premium(700, 10))
        self.r.edit_samples("852-Off", lambda x: x.pop("t"))
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, "not reproduced", lines)
        self.assertTrue(any("852-Off unscorable" in line for line in lines), lines)

    def test_an_unreadable_contender_report_leaves_the_verdict(self):
        # The contender figure reads the monotonic last-content time, so a clock without it is the unreadable case.
        def drop(r, k):
            if r["tenant"] == score.CONTENDER:
                r["clock"] = wall_clock(r)
                del r["clock"]["lastContentNanos"]
                r["pinnedClock"] = True
        self.r.edit_rows("852-Off", drop)
        report = []
        verdict, lines = self.r.judge(report)
        self.assertEqual(verdict, "reproduced", lines)
        self.assertTrue(any(line.startswith("block 852 contender cost (reported, not judged): unreadable")
                            for line in report), report)

    def test_a_shared_p99_over_the_tolerance_is_not_reproduced(self):
        self.r.edit_rows("852-HoldCap", slow_premium(560, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 852 BAD R2", text)
        self.assertIn("block 852 ok  R1", text)

    def test_a_shared_p99_at_the_tolerance_holds(self):
        self.r.edit_rows("852-HoldCap", slow_premium(541.7, 10))
        self.assertEqual(self.verdict()[0], "reproduced")

    def test_an_off_as_fast_as_holdcap_is_not_reproduced(self):
        # 400 / 700 ms is 0.57, inside the SLO for HoldCap but not half of Off's.
        self.r.edit_rows("853-Off", slow_premium(700, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 853 BAD R3", text)

    def test_an_off_that_served_too_few_is_void_not_an_improvement(self):
        def fail(r, k):
            if r["tenant"] == P and k < 2:
                r["engineOutputTokens"] = 1
        self.r.edit_rows("851-Off", fail)
        verdict, text = self.verdict()
        self.assertEqual(verdict, "inconclusive", text)
        self.assertIn("block 851 R3 unusable", text)

    def test_a_shared_cell_over_its_absolute_lines_refutes_without_its_off(self):
        # R1 and R2 read only the HoldCap cell, so its miss stands whether or not the Off cell can serve as a denominator.
        shutil.rmtree(self.r.dir("851-Off"))
        self.r.edit_rows("851-HoldCap", slow_premium(700, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 851 BAD R1", text)
        self.assertIn("block 851 BAD R2", text)

    def test_a_shared_cell_over_its_absolute_lines_refutes_beside_an_under_served_off(self):
        def fail(r, k):
            if r["tenant"] == P and k < 2:
                r["engineOutputTokens"] = 1
        self.r.edit_rows("852-Off", fail)
        self.r.edit_rows("852-HoldCap", slow_premium(700, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 852 R3 unusable", text)

    def test_a_shared_cell_within_its_lines_without_its_off_is_inconclusive(self):
        shutil.rmtree(self.r.dir("851-Off"))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "inconclusive", text)
        self.assertIn("block 851 ok  R2", text)

    def test_a_missing_cell_is_inconclusive(self):
        shutil.rmtree(self.r.dir("853-HoldCap"))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "inconclusive", text)
        self.assertIn("block 853 void: 853-HoldCap unscorable", text)

    def test_a_failure_beside_a_void_block_still_refutes(self):
        shutil.rmtree(self.r.dir("853-HoldCap"))
        self.r.edit_rows("851-HoldCap", slow_premium(650, 10))
        self.assertEqual(self.verdict()[0], "not reproduced")

    # One content frame carrying all 16 tokens is a whole answer with no gaps to serialise, so the contender's last
    # content time must come from the clock, not from the gaps (the 2026-12-13 cold review, P1-2).
    def test_a_single_frame_contender_is_scored_from_its_last_content_time(self):
        def one_frame(r, k):
            if r["tenant"] == score.CONTENDER and k == 0:
                r.pop("contentGapsMicros")
                r["outputTokens"] = 1
        self.r.edit_rows("851-HoldCap", one_frame)
        verdict, text = self.verdict()
        self.assertEqual(verdict, "reproduced", text)

    # A wall-clock step during the replay moves the wall stamps and not the elapsed time, so the latency must come from
    # the monotonic clock the replay records (P2-6).
    def test_a_wall_clock_step_does_not_move_the_premium_p99(self):
        def step(r, k):
            if r["tenant"] == P and k < 10:
                r["clock"] = wall_clock(r)
                r["pinnedClock"] = True
                r["firstTokenUnixNanos"] += 2_000 * 10**6
        self.r.edit_rows("852-HoldCap", step)
        verdict, text = self.verdict()
        self.assertEqual(verdict, "reproduced", text)
        self.assertIn("block 852 ok  R2 shared premium TTFT p99 400.0 ms", text)

    def test_a_row_without_a_monotonic_clock_is_refused_not_read_from_the_wall(self):
        def unclock(r, k):
            if r["tenant"] == P and k == 0:
                r["clock"] = {"originUnixNanos": r["replayOriginUnixNanos"]}
                r["pinnedClock"] = True
        self.r.edit_rows("853-HoldCap", unclock)
        verdict, text = self.verdict()
        self.assertEqual(verdict, "inconclusive", text)
        self.assertIn("block 853 void: 853-HoldCap unscorable: cell 853-HoldCap: row 0 has no monotonic dispatch time", text)

    def test_a_late_dispatch_by_the_monotonic_clock_is_invalid_whatever_the_wall_says(self):
        def late(r, k):
            if k == 0:
                r["clock"] = wall_clock(r)
                r["clock"]["sendNanos"] += 60_000_000
                r["pinnedClock"] = True
        self.r.edit_rows("851-Off", late)
        verdict, text = self.verdict()
        self.assertIn("dispatched more than 50 ms late", text)

    # The review of 8856b9a7: an Off row without its content time is an unusable denominator, which must leave a
    # HoldCap miss standing rather than void the block.
    def test_a_holdcap_miss_stands_beside_an_off_without_its_content_time(self):
        def unclock(r, k):
            if r["tenant"] == P and k == 0:
                r["clock"] = wall_clock(r)
                del r["clock"]["firstContentNanos"]
                r["pinnedClock"] = True
        self.r.edit_rows("851-Off", unclock)
        self.r.edit_rows("851-HoldCap", slow_premium(650, 10))
        verdict, text = self.verdict()
        self.assertEqual(verdict, "not reproduced", text)
        self.assertIn("block 851 BAD R2", text)
        self.assertIn("block 851 R3 unusable", text)

    # The combined table must show the figure the verdict read, or a wall-clock step would print 2,400 ms beside a
    # verdict that read 400 ms.
    def test_the_combined_table_reads_the_reproductions_clock(self):
        def step(r, k):
            if r["tenant"] == P and k < 10:
                r["clock"] = wall_clock(r)
                r["pinnedClock"] = True
                r["firstTokenUnixNanos"] += 2_000 * 10**6
        self.r.edit_rows("852-HoldCap", step)
        self.r.judge()
        rows = [json.loads(line) for line in open(os.path.join(self.r.dir("852-HoldCap"), "raw.jsonl"))]
        self.assertEqual(combined.cell_figures(rows, score_reproduce.STUDY)["p99"], 400.0)

    def test_the_order_is_the_registered_one(self):
        with open(os.path.join(HERE, "lib.sh")) as f:
            self.assertIn('"$REPRODUCE_STUDY_ID") echo "Off HoldCap HoldCap Off HoldCap Off " ;;', f.read())
        # Named by mode, the arms run in both orders across the blocks, so position cannot stand in for arm.
        self.assertEqual({o[0] for o in score_reproduce.ORDER.values()}, {"Off", "HoldCap"})
        for seed in score_reproduce.SEEDS:
            got = sorted(score_reproduce.ARMS, key=lambda a: hashlib.sha256(f"{seed}/{a}".encode()).hexdigest())
            self.assertEqual(tuple(got), score_reproduce.ORDER[seed])


class CellCheckTest(unittest.TestCase):
    """cell_check.py, which the runner calls after each cell so an invalid cell stops the run before the next is bought."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = ReproduceRun(self.tmp, os.path.join(self.tmp, "traces"))
        for name in os.listdir(os.path.join(self.r.run, "cells")):
            self.r.sums(os.path.join(self.r.run, "cells", name))

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def check(self, name):
        return cell_check.check(self.r.run, name, self.r.traces)

    def test_a_valid_cell_passes(self):
        self.assertEqual(self.check("851-HoldCap"), [])

    def test_a_cell_dispatched_late_is_invalid(self):
        self.r.edit_rows("852-Off",
                         lambda r, k: r.update(sendUnixNanos=r["sendUnixNanos"] + 60_000_000) if k == 0 else None)
        self.r.sums(self.r.dir("852-Off"))
        why = self.check("852-Off")
        self.assertTrue(any("dispatched more than 50 ms late" in w for w in why), why)

    def test_a_missing_cell_is_invalid(self):
        shutil.rmtree(self.r.dir("853-HoldCap"))
        self.assertNotEqual(self.check("853-HoldCap"), [])

    # A sampler that could never read the gateway wrote "-" in every sample, which compares equal to itself, so a
    # check that only looked for a change passed it (the 2026-12-13 cold review, P1-1).
    def test_a_cell_whose_gateway_was_never_readable_is_invalid(self):
        self.r.edit_samples("851-HoldCap", lambda x: x.update(gatewayUID="-", gatewayRestarts="-"))
        why = self.check("851-HoldCap")
        self.assertTrue(any("unreadable" in w for w in why), why)

    def test_a_cell_whose_engine_restarts_were_never_readable_is_invalid(self):
        self.r.edit_samples("852-Off", lambda x: x.update(engineRestarts="-"))
        why = self.check("852-Off")
        self.assertTrue(any("unreadable" in w for w in why), why)

    def test_a_cell_that_sampled_another_gateway_is_invalid(self):
        self.r.edit_samples("851-HoldCap", lambda x: x.update(gatewayUID="other"))
        why = self.check("851-HoldCap")
        self.assertTrue(any("not the frozen gateway" in w for w in why), why)

    def test_a_gateway_restart_count_other_than_the_frozen_one_is_invalid(self):
        self.r.edit_samples("853-Off", lambda x: x.update(gatewayRestarts="1"))
        why = self.check("853-Off")
        self.assertTrue(any("not the frozen gateway" in w for w in why), why)

    def test_string_restart_counts_as_the_sampler_writes_them_are_valid(self):
        self.r.edit_samples("851-HoldCap", lambda x: x.update(gatewayRestarts="0", engineRestarts="0"))
        self.assertEqual(self.check("851-HoldCap"), [])

    def test_the_runner_records_each_cell_card_uuid(self):
        # An instance ID does not name the physical card, so the runner reads the card's UUID from the engine container.
        with open(os.path.join(HERE, "run.sh")) as f:
            self.assertIn('nvidia-smi --query-gpu=uuid,name,driver_version --format=csv,noheader >"$D/gpu.txt"', f.read())

    def test_a_holdcap_cell_whose_contender_end_was_not_recorded_is_invalid(self):
        def lose_end(r, _):
            if r["tenant"] == score.CONTENDER:
                r["clock"] = wall_clock(r)
                del r["clock"]["lastContentNanos"]
                r["pinnedClock"] = True
        self.r.edit_rows("851-HoldCap", lose_end)
        self.r.sums(self.r.dir("851-HoldCap"))
        self.assertTrue(any("unscorable" in w for w in self.check("851-HoldCap")), self.check("851-HoldCap"))

    def test_an_off_cell_that_cannot_be_the_denominator_is_invalid(self):
        self.r.edit_rows("852-Off", lambda r, k: r.update(httpStatus=0, errorKind="timeout") if r["tenant"] == P else None)
        self.r.sums(self.r.dir("852-Off"))
        self.assertTrue(any("denominator" in w for w in self.check("852-Off")), self.check("852-Off"))

    def test_the_runner_calls_it_after_every_cell(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            self.assertIn('python3 "$HERE/cell_check.py" "$RD" "$name"', f.read())


@unittest.skipUnless(os.path.isdir(os.path.join(RUNS, "eks-session-20261211T161335Z")), "archives not present")
class ToleranceTest(unittest.TestCase):
    def test_the_registered_tolerance_is_the_one_the_archives_derive(self):
        names = ["20261021T021149Z", "eks-session-20261207T053855Z", "eks-session-20261207T073854Z",
                 "eks-session-20261208T142318Z", "eks-session-20261209T014315Z", "eks-session-20261211T161335Z"]
        sessions = [combined.read_session(os.path.join(RUNS, n), score.DEFAULT_TRACES) for n in names]
        line = combined.next_line(sessions)[0]
        self.assertTrue(line.endswith(f"= {score_reproduce.TOLERANCE_MS} ms"), line)


if __name__ == "__main__":
    unittest.main()
