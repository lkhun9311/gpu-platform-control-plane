"""Tests diagnose.py, gpu_time.py and combined.py on synthetic rows and logs, and on the committed archives.

    python3 hack/eks-serve/holdcap-study/test_diagnose.py

The archive tests pin what the diagnosis says about each December session, so a change that stops attributing a
session's failure to its cause fails here rather than in a results page.
"""

import glob
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import combined  # noqa: E402
import diagnose  # noqa: E402
import gpu_time  # noqa: E402
import score_capacity  # noqa: E402
from score import CONTENDER, PREMIUM, Unscorable  # noqa: E402
from test_score_capacity import Run, slow_premium, synthetic_traces  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
RUNS = os.path.join(HERE, "runs")
ORIGIN = 1_000_000_000_000_000


def row(index, first_ms, gaps_ms, tenant=PREMIUM, engine=64):
    """A served premium row whose content events are first_ms after the origin and then gaps_ms apart."""
    return {"index": index, "tenant": tenant, "replayOriginUnixNanos": ORIGIN, "scheduledOffsetMs": 0,
            "firstTokenUnixNanos": ORIGIN + first_ms * 1_000_000, "contentGapsMicros": [g * 1000 for g in gaps_ms],
            "httpStatus": 200, "streamTerminated": True, "engineOutputTokens": engine}


def merged(index, first_ms, at_step):
    """A row whose stream sent two tokens in one event at step at_step: 62 gaps, the merged one twice as long."""
    gaps = [40] * 63
    gaps[at_step] = 80
    del gaps[at_step + 1]
    return row(index, first_ms, gaps)


class CoalescingTest(unittest.TestCase):
    def test_one_pause_across_many_streams_is_one_event(self):
        # Ten streams that started at different times all merge a frame at the same instant, 1,000 ms after the origin.
        # Row k's merged event ends its gap k, 40 * k + 80 ms after its first token.
        rows = [merged(k, 920 - 40 * k, k) for k in range(10)]
        rows += [row(100 + k, 50 * k, [40] * 63) for k in range(20)]
        events = diagnose.coalescing_events(rows)
        self.assertEqual(len(events), 1, events)
        self.assertEqual(events[0][1:], (10, 10))

    def test_scattered_merges_are_no_event(self):
        rows = [merged(k, 1000 * k, 5) for k in range(10)]
        self.assertEqual(diagnose.coalescing_events(rows), [])

    def test_a_shared_pause_without_a_merged_frame_is_no_event(self):
        # Every stream waits 100 ms at the same instant but still delivers one event per token.
        rows = [row(k, 900 - 40 * k, [40] * k + [100] + [40] * (62 - k)) for k in range(10)]
        self.assertEqual(diagnose.coalescing_events(rows), [])

    def test_a_row_short_by_the_engine_count_is_not_frame_short(self):
        # The engine stopped early, so the answer is not whole; that is a failure, not a merged frame.
        self.assertFalse(diagnose.frame_short(row(0, 0, [40] * 62, engine=63)))
        self.assertTrue(diagnose.frame_short(merged(0, 0, 3)))


class NodeTest(unittest.TestCase):
    EVENTS = ("1m Normal Scheduled pod/e-1 Successfully assigned serve-a/e-1 to node-a.x\n"
              "1m Normal Scheduled pod/e-2 Successfully assigned serve-a/e-2 to node-c.x\n")

    def test_an_engine_assigned_to_another_node_is_named(self):
        self.assertEqual(diagnose.other_nodes(self.EVENTS, {"node-a.x"}), ["node-c.x"])

    def test_the_study_node_alone_is_no_change(self):
        self.assertEqual(diagnose.other_nodes(self.EVENTS.splitlines()[0], {"node-a.x"}), [])

    def test_gpu_instances_are_read_from_the_teardown_line(self):
        self.assertEqual(diagnose.gpu_instances("desiredSize=0 instances=i-1 i-2  still-up=none"), ["i-1", "i-2"])


class CardTest(unittest.TestCase):
    LOG = "16:28:54Z  [session] scaling gpu_single to 1 -- billing\nx\n18:16:01Z  [session] scaling gpu_single to 0\n"

    def test_the_card_is_held_from_the_scale_up_to_the_scale_down_request(self):
        self.assertEqual(gpu_time.card_seconds(self.LOG, "eks-session-20261211T161335Z"), 6427)

    def test_a_release_after_midnight_counts_into_the_next_day(self):
        log = "23:50:00Z  [session] scaling gpu_single to 1\n00:10:00Z  [session] scaling gpu_single to 0\n"
        self.assertEqual(gpu_time.card_seconds(log, "eks-session-20261211T231335Z"), 1200)

    def test_a_missing_release_is_refused_not_zero(self):
        with self.assertRaises(Unscorable):
            gpu_time.card_seconds(self.LOG.splitlines()[0], "eks-session-20261211T161335Z")

    def test_a_card_bought_twice_is_refused(self):
        with self.assertRaises(Unscorable):
            gpu_time.card_seconds(self.LOG + self.LOG, "eks-session-20261211T161335Z")


@unittest.skipUnless(os.path.isdir(os.path.join(RUNS, "eks-session-20261207T053855Z")), "archives not present")
class ArchiveTest(unittest.TestCase):
    """What the diagnosis says about the committed December sessions."""

    def facts(self, name):
        return diagnose.session_facts(os.path.join(RUNS, name))

    def test_every_measured_engine_passes_the_per_cell_argument_check(self):
        # The runner checks each cell's engine against the measured arguments before its replay; a check that refused
        # an engine every archive accepted would void a paid run for nothing, and one that accepted a changed engine
        # would let it count.
        checker = os.path.join(HERE, "..", "..", "holdcap-conformance", "check-engine-args.py")
        seen = 0
        with tempfile.TemporaryDirectory() as tmp:
            line = os.path.join(tmp, "args.txt")
            for meta_path in glob.glob(os.path.join(RUNS, "*", "**", "cells", "*", "cell.json"), recursive=True):
                with open(meta_path) as f:
                    meta = json.load(f)
                if not meta.get("engineNonDefaultArgs"):
                    continue
                cap = "384" if meta["cell"].split("-")[1].startswith(("HoldCap", "Shared")) and \
                    not meta["cell"].split("-")[1].startswith("SharedOff") else "0"
                with open(line, "w") as f:
                    f.write(meta["engineNonDefaultArgs"] + "\n")
                got = subprocess.run([sys.executable, checker, line, cap, "Qwen/Qwen2.5-3B-Instruct"],
                                     capture_output=True, text=True)
                self.assertEqual(got.returncode, 0, f"{meta_path}: {got.stdout}")
                seen += 1
                last = meta["engineNonDefaultArgs"]
            self.assertEqual(seen, 48)
            with open(line, "w") as f:
                f.write(last.replace("'enable_prefix_caching': False", "'enable_prefix_caching': True") + "\n")
            got = subprocess.run([sys.executable, checker, line, cap, "Qwen/Qwen2.5-3B-Instruct"],
                                 capture_output=True, text=True)
            self.assertEqual(got.returncode, 1, got.stdout)
        with open(os.path.join(HERE, "run.sh")) as f:
            self.assertIn('check-engine-args.py" "$D/engine-args.txt"', f.read())

    def test_the_combined_table_marks_the_invalid_cell_and_leaves_it_out_of_attainment(self):
        # 2026-12-08's 851-HoldCap is complete but void for a 15.2 s sample gap; its figures are shown, marked, and not
        # counted as meeting anything or as calibration.
        names = ["20261021T021149Z", "eks-session-20261207T053855Z", "eks-session-20261207T073854Z",
                 "eks-session-20261208T142318Z", "eks-session-20261209T014315Z", "eks-session-20261211T161335Z"]
        buf = io.StringIO()
        with redirect_stdout(buf):
            combined.main(["combined.py", *(os.path.join(RUNS, n) for n in names)])
        out = buf.getvalue()
        row = [line for line in out.splitlines() if line.startswith("| eks-session-20261208T142318Z |") and "| 851 | Shared |" in line]
        self.assertEqual(len(row), 1, out)
        self.assertIn("invalid: ", row[0])
        self.assertIn("a 15.2 s gap between samples", row[0])
        self.assertIn("| Shared | 1x | 17 | 17 | 6 | 410.8 to 476.2 ms | 9276 to 16781 ms | 16 valid, 16 meeting |", out)
        self.assertIn("= 541.7 ms", out)

    def test_a_subset_of_sessions_cannot_move_the_registered_tolerance(self):
        # Three of the six calibration sessions derive another number; the report says so and checks nothing with it.
        names = ["20261021T021149Z", "eks-session-20261209T014315Z", "eks-session-20261211T161335Z"]
        sessions = [s for n in names for s in combined.read_sessions(os.path.join(RUNS, n), combined.score.DEFAULT_TRACES)]
        lines = combined.next_line(sessions)
        self.assertTrue(lines[0].endswith("485.8 ms, not the registered 541.7 ms, so these inputs are not the "
                                          "registered derivation's"), lines[0])

    def test_session_1_lost_its_block_to_one_pause_over_64_streams(self):
        rows = diagnose.cell_rows(os.path.join(RUNS, "eks-session-20261207T053855Z", "holdcap-study"), "852-Off")
        events = diagnose.coalescing_events(rows)
        self.assertEqual([(round(t, 3), n, p) for t, n, p in events], [(41.389, 64, 63)])

    def test_session_2_lost_its_gpu_node(self):
        facts = self.facts("eks-session-20261207T073854Z")
        self.assertEqual(len(facts["instances"]), 3)
        self.assertEqual(len(facts["moved_to"]), 2)

    def test_the_qualifying_sessions_kept_their_node(self):
        for name in ("20261021T021149Z", "eks-session-20261209T014315Z"):
            facts = self.facts(name)
            # These sessions never failed a cell, so no node was asked about: unknown, not none.
            self.assertEqual((len(facts["instances"]), facts["moved_to"]), (1, None), name)

    def test_the_spread_reproduces_the_per_block_ranges(self):
        # October run 1 is given too: its Off bound no tier, so it must stay out of the spread.
        names = ["20261015T050622Z", "20261021T021149Z", "eks-session-20261207T053855Z", "eks-session-20261207T073854Z",
                 "eks-session-20261208T142318Z", "eks-session-20261209T014315Z"]
        sessions = [self.facts(n) for n in names]
        table = "\n".join(diagnose.spread_table(sessions, [os.path.join(RUNS, n, "holdcap-study") for n in names]))
        for needle in ("| 851 | HoldCap | 5 | 410.8 to 427.3 ms | 16.5 ms |", "| 852 | HoldCap | 5 | 428.4 to 476.2 ms | 47.8 ms |",
                       "| 853 | Off | 4 | 1467.4 to 1498.5 ms | 31.1 ms |",
                       "Off less HoldCap in the 13 blocks where both cells are complete: 1031.6 to 1086.0 ms"):
            self.assertIn(needle, table)

    def test_the_saved_session_card_time_and_arm_tokens(self):
        lines, ok = gpu_time.account(os.path.join(RUNS, "eks-session-20261211T161335Z"))
        self.assertTrue(ok, lines)
        self.assertIn("6427 s", lines[0])
        self.assertTrue(any(line.startswith("arm Shared: 3 replay(s), 1277 replay seconds; generated tokens 755952")
                            for line in lines), lines)
        self.assertTrue(any(line.startswith("dedicated pair replay throughput: (755952 generated + 5433033 prompt tokens) / 2520 s")
                            for line in lines), lines)


class RepeatedGpuTimeTest(unittest.TestCase):
    """A run of more than one repetition writes its cells under repeat-<k>, which the account must read, not skip."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        src = os.path.join(RUNS, "eks-session-20261211T161335Z")
        if not os.path.isdir(src):
            self.skipTest("archives not present")
        self.session = os.path.join(self.tmp, "eks-session-20261211T161335Z")
        shutil.copytree(src, self.session)
        study = os.path.join(self.session, "holdcap-study")
        for k in (1, 2):
            shutil.copytree(os.path.join(study, "cells"), os.path.join(study, f"repeat-{k}", "cells"))
        shutil.rmtree(os.path.join(study, "cells"))
        path = os.path.join(study, "run.log")
        with open(path) as f:
            log = f.read()
        with open(path, "w") as f:
            f.write(log.replace("repetition 1 of 1", "repetition 1 of 2")
                    + log.replace("repetition 1 of 1", "repetition 2 of 2"))

    def tearDown(self):
        shutil.rmtree(self.tmp)

    # The 2026-12-13 review found the account read only cells/ and so reported no replay at all for a repeated run.
    def test_both_repetitions_are_counted(self):
        lines, ok = gpu_time.account(self.session)
        self.assertTrue(ok, lines)
        self.assertTrue(any(line.startswith("arm Shared: 6 replay(s), 2554 replay seconds; generated tokens 1511904")
                            for line in lines), lines)
        self.assertTrue(any(line.startswith("engine loads and warm-ups: ") and " over 18 cell(s)" in line
                            for line in lines), lines)

    def test_a_run_with_neither_cells_nor_repetitions_is_refused(self):
        study = os.path.join(self.session, "holdcap-study")
        for k in (1, 2):
            shutil.rmtree(os.path.join(study, f"repeat-{k}"))
        lines, ok = gpu_time.account(self.session)
        self.assertFalse(ok, lines)
        self.assertTrue(any("no cells" in line for line in lines), lines)


class CombinedTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = Run(self.tmp, os.path.join(self.tmp, "traces"))
        for name in os.listdir(os.path.join(self.r.run, "cells")):
            self.r.sums(os.path.join(self.r.run, "cells", name))
        # The registered scorer re-derives the frozen traces, which the synthetic ones are not, so it is called on the
        # synthetic traces through its own judge.
        self.real = score_capacity.score_run
        score_capacity.score_run = lambda run, traces, report=None: score_capacity.judge(
            run, self.r.traces, self.r.identity, report)

    def tearDown(self):
        score_capacity.score_run = self.real
        shutil.rmtree(self.tmp)

    def output(self, *paths):
        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = combined.main(["combined.py", "--traces", self.r.traces, *paths])
        return rc, buf.getvalue()

    def test_a_capacity_run_gives_one_row_per_cell_and_its_scorer_verdict(self):
        rc, out = self.output(self.r.run)
        self.assertEqual(rc, 0, out)
        self.assertIn("| run | holdcap-capacity-2026-12-12 | determined |", out)
        cells = [line for line in out.splitlines() if line.startswith("| run | holdcap-capacity")]
        self.assertEqual(len(cells), 1 + 21, out)
        self.assertIn("| Shared | 1.5x | 3 | 3 | 1 |", out)
        self.assertIn("| SharedOff | 1x | 3 | 3 | 1 |", out)
        self.assertIn("| Shared | 1x | 852 | 1 | 1 | 1 |", out)

    def test_two_study_directories_are_two_sessions(self):
        for d in ("sa", "sb"):
            shutil.copytree(self.r.run, os.path.join(self.tmp, d, "holdcap-study"))
        rc, out = self.output(*(os.path.join(self.tmp, d, "holdcap-study") for d in ("sa", "sb")))
        self.assertIn("| sa | holdcap-capacity-2026-12-12 | determined |", out)
        self.assertIn("| sb | holdcap-capacity-2026-12-12 | determined |", out)
        self.assertIn("| Shared | 1.5x | 6 | 6 | 2 |", out)

    def test_each_repetition_keeps_its_own_verdict_within_one_session(self):
        for k in (1, 2):
            shutil.copytree(self.r.run, os.path.join(self.tmp, "sr", "holdcap-study", f"repeat-{k}"))
        rc, out = self.output(os.path.join(self.tmp, "sr"))
        self.assertIn("| sr/repeat-1 | holdcap-capacity-2026-12-12 | determined |", out)
        self.assertIn("| sr/repeat-2 | holdcap-capacity-2026-12-12 | determined |", out)
        self.assertIn("| Shared | 1.5x | 6 | 6 | 1 |", out)

    def test_an_unreadable_cell_leaves_the_rest_of_the_table(self):
        def drop(r, k):
            if r["tenant"] == CONTENDER:
                r.pop("contentGapsMicros", None)
        self.r.edit_rows("851-Shared", drop)
        self.r.sums(self.r.dir("851-Shared"))
        rc, out = self.output(self.r.run)
        cells = [line for line in out.splitlines() if line.startswith("| run | holdcap-capacity")]
        self.assertEqual(len(cells), 1 + 21, out)
        self.assertIn("| 851 | Shared | 1x | complete, unreadable:", out)

    def test_a_broken_off_is_shown_missing_in_the_table_and_in_the_relative_line(self):
        for seed in score_capacity.SEEDS:
            self.r.edit_rows(f"{seed}-SharedOff", slow_premium(1500, 10))
        for name in os.listdir(os.path.join(self.r.run, "cells")):
            self.r.sums(os.path.join(self.r.run, "cells", name))
        rc, out = self.output(self.r.run)
        self.assertIn("| SharedOff | 1x | 3 | 3 | 1 | 1500.0 to 1500.0 ms", out)
        self.assertIn("3 valid, 0 meeting |", out)
        self.assertIn("relative line, run block 851: Shared / SharedOff premium p99 = 0.267 against 0.5 (within)", out)

    def test_an_unknown_study_is_refused_by_name(self):
        with open(os.path.join(self.r.run, "study-id.txt"), "w") as f:
            f.write("some-other-study\n")
        rc, out = self.output(self.r.run)
        self.assertEqual(rc, 1)
        self.assertIn("refused: study 'some-other-study' has no registered scorer here", out)

    def test_a_later_session_is_checked_against_the_registered_tolerance_not_a_derived_one(self):
        # These inputs derive 500 + 2 x 10 = 520 ms; a reproduction cell at 530 ms is within the registered 541.7 ms and
        # must be reported so, not as over a line its caller's choice of sessions moved.
        def cell(block, arm, p99):
            return {"block": block, "arm": arm, "rung": "1x",
                    "figures": {"p99": p99, "served": 1.0, "invalid": []}}
        sessions = [
            {"name": "saved", "study": combined.HELD_OUT_STUDY, "cells": [cell(b, "Shared", 500.0) for b in (851, 852, 853)]},
            {"name": "a", "study": combined.score.REPEAT, "cells": [cell(851, "Shared", 400.0)]},
            {"name": "b", "study": combined.score.REPEAT, "cells": [cell(851, "Shared", 410.0)]},
            {"name": "later", "study": combined.score.REPRODUCE,
             "cells": [cell(b, a, v) for b in (851, 852, 853) for a, v in (("Shared", 530.0), ("SharedOff", 1500.0))]},
        ]
        lines = combined.next_line(sessions)
        self.assertIn("= 520.0 ms, not the registered 541.7 ms", lines[0])
        self.assertIn("tolerance check, later block 851: Shared p99 530.0 ms against the registered 541.7 ms, within",
                      lines)

    def test_the_next_line_is_refused_without_its_inputs(self):
        rc, out = self.output(self.r.run)
        self.assertIn("exploratory tolerance: refused, it needs 3 usable 1x Shared cells", out)
        # The capacity run is still checked, against the registered number rather than one these inputs would give.
        self.assertIn("tolerance check, run block 851: Shared p99 400.0 ms against the registered 541.7 ms, within", out)

    def test_an_off_that_served_too_few_refuses_the_relative_line(self):
        # Two of 300 premium requests failing leaves the p99 finite but serves under 99.5%, which the line must refuse.
        def fail(r, k):
            if r["tenant"] == PREMIUM and k < 2:
                r["engineOutputTokens"] = 1
        for seed in score_capacity.SEEDS:
            self.r.edit_rows(f"{seed}-SharedOff", fail)
        rc, out = self.output(self.r.run)
        self.assertIn("relative line, run block 851: refused", out)
        self.assertNotIn("relative line, run block 851: Shared / SharedOff", out)


if __name__ == "__main__":
    unittest.main()
