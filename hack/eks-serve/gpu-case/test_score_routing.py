#!/usr/bin/env python3
"""Tests of the routing verdict's wording and of the p99 tail it rests on, with no evidence directory needed.

  python3 -m unittest hack/eks-serve/gpu-case/test_score_routing.py
"""
import contextlib
import io
import math
import os
import re
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score_routing as sr  # noqa: E402


def tail(indexes, qmin=5, qmax=None, p99=1000.0):
    return {"p99": p99, "rank": 481, "size": 5, "above": list(indexes[:4]), "tied": list(indexes[4:]),
            "qualify_min": qmin, "qualify_max": qmin if qmax is None else qmax}


def cell(H, warm_p99, goodput, cold=5, indexes=(1, 2, 3, 4, 5), p99=1000.0, qmax=None):
    t = tail(list(indexes), cold, qmax, p99)
    return {"n": 485, "H": H, "p50": 80.0, "p99": p99, "warm_p99": warm_p99, "goodput": goodput,
            "tail": t, "rows": {i: (p99, "a", 1.0, True) for i in indexes}, "gw_p50": None, "gw_p99": None}


def run(cells):
    saved = sr.validate, sr.cell
    sr.validate = lambda *a, **k: []
    sr.cell = lambda study_dir, b, a: cells[(b, a)]
    out = io.StringIO()
    try:
        with contextlib.redirect_stdout(out):
            code = sr.main(["unused"])
    finally:
        sr.validate, sr.cell = saved
    return code, out.getvalue().splitlines()


def passing():
    # The two arms' tails are different requests unless a test says otherwise.
    return {(b, "LeastQueue"): cell(0.55, 2000.0, 0.79, indexes=(11, 12, 13, 14, 15), p99=2000.0) for b in sr.BLOCKS} | \
           {(b, "PrefixAffinity"): cell(0.82, 1000.0, 0.80) for b in sr.BLOCKS}


def p5(lines, block):
    return next(l for l in lines if l.startswith("P5 ") and block in l)


class VerdictWording(unittest.TestCase):
    def test_a_pass_names_the_one_block_p3_is_judged_in(self):
        code, lines = run(passing())
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: P1, P2 and P4 held in both blocks, and P3 in shared-942")
        # P3 is judged once, for shared-942, so the summary must not claim it for shared-941.
        self.assertEqual([l.split(":")[0] for l in lines if l.startswith("P3 ")], ["P3 tail set by cold misses shared-942"])

    def test_a_failed_p3_is_not_met(self):
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.55, 2000.0, 0.79, cold=1, indexes=(11, 12, 13, 14, 15))
        code, lines = run(cells)
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: not met, P3 tail set by cold misses shared-942")

    def test_a_p3_a_boundary_tie_leaves_undecided_is_refused(self):
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.55, 2000.0, 0.79, cold=3, qmax=5, indexes=(11, 12, 13, 14, 15))
        code, lines = run(cells)
        self.assertEqual(code, 2)
        self.assertEqual(lines[0], "verdict: incomplete, P3 shared-942: a tie at the p99 boundary leaves LeastQueue undecided")
        self.assertFalse([l for l in lines if l.startswith("P3 tail")])


class FullP99Comparability(unittest.TestCase):
    def test_the_same_tail_rows_print_no_direction(self):
        # 2026-12-08 shared-942: both arms' p99 was index 6, 3165.0 against 3142.6 ms.
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.53, 1996.2, 0.779, indexes=(13, 17, 12, 16, 6), p99=3142.6)
        cells[("shared-942", "PrefixAffinity")] = cell(0.82, 1114.3, 0.789, indexes=(13, 17, 12, 16, 6), p99=3165.0)
        code, lines = run(cells)
        self.assertEqual(code, 0)
        self.assertEqual(p5(lines, "shared-942"),
                         "P5 full p99 (reported, predicted unreliable) shared-942: same requests in both arms, not comparable  3165.0 against 3142.6 ms")
        # The other block's tails differ, so its direction is still printed.
        self.assertIn(": lower  1000.0 against 2000.0 ms", p5(lines, "shared-941"))

    def test_the_same_tail_with_a_different_boundary_request_keeps_the_direction(self):
        # The same five rows, but the p99 is index 5 in one arm and index 4 in the other.
        cells = passing()
        cells[("shared-942", "LeastQueue")] = cell(0.53, 2000.0, 0.79, indexes=(1, 2, 3, 5, 4), p99=2000.0)
        cells[("shared-942", "PrefixAffinity")] = cell(0.82, 1000.0, 0.80, indexes=(1, 2, 3, 4, 5), p99=1900.0)
        code, lines = run(cells)
        self.assertIn(": lower  1900.0 against 2000.0 ms", p5(lines, "shared-942"))

    def test_different_tail_rows_keep_the_direction(self):
        cells = passing()
        cells[("shared-942", "PrefixAffinity")] = cell(0.82, 1000.0, 0.80, p99=2500.0)
        code, lines = run(cells)
        self.assertIn(": not lower  2500.0 against 2000.0 ms", p5(lines, "shared-942"))

    def test_p2_with_both_warm_tails_infinite_says_so_beside_its_registered_fail(self):
        # "Not below" is P2's registered refutation, so the verdict stays; the line says no difference was measured.
        # Mutation that turns this red: drop the sentence for two infinite tails.
        cells = passing()
        for a in ("LeastQueue", "PrefixAffinity"):
            cells[("shared-941", a)]["warm_p99"] = float("inf")
        _, lines = run(cells)
        p2 = next(x for x in lines if x.startswith("P2 p99 without compulsory misses shared-941"))
        self.assertTrue(p2.startswith("P2 p99 without compulsory misses shared-941: FAIL  inf against inf ms"), p2)
        self.assertIn("both tails were infinite, so neither is below the other and no difference was measured", p2)
        other = next(x for x in lines if x.startswith("P2 p99 without compulsory misses shared-942"))
        self.assertNotIn("infinite", other)

    def test_the_tail_rows_are_printed_per_cell(self):
        code, lines = run(passing())
        rows = [l for l in lines if l.startswith("tail | ")]
        self.assertTrue(rows[0].startswith("tail | arm | block | "))
        self.assertEqual(len(rows), 5)
        self.assertIn("tail | LeastQueue | shared-941 | 481 of 485 | 4, 1 | 11 2000.0 a 1.00 yes;", rows[1])


class P99Tail(unittest.TestCase):
    def qualifies(self, yes):
        return lambda i: i in yes

    def test_482_rows_put_four_above_and_one_at_p99(self):
        ttft = {i: float(i) for i in range(482)}
        t = sr.p99_tail(ttft, self.qualifies({481, 480, 479, 478, 477}))
        self.assertEqual((t["rank"], t["size"], t["p99"]), (478, 5, 477.0))
        self.assertEqual((t["above"], t["tied"]), ([481, 480, 479, 478], [477]))
        self.assertEqual((t["qualify_min"], t["qualify_max"]), (5, 5))

    def test_ties_at_the_boundary_bound_the_qualifying_count(self):
        # 500 rows put six at or above p99: two above it, and eight tied at it for the four remaining places.
        ttft ={i: 1.0 for i in range(490)} | {490 + j: 9.0 for j in range(8)} | {498: 20.0, 499: 30.0}
        t = sr.p99_tail(ttft, self.qualifies({498, 499, 490}))
        self.assertEqual((t["rank"], t["size"], t["p99"]), (495, 6, 9.0))
        self.assertEqual(t["above"], [499, 498])
        self.assertEqual(len(t["tied"]), 8)
        # Only one tied row qualifies, so the four places hold at most one qualifying row and possibly none.
        self.assertEqual((t["qualify_min"], t["qualify_max"]), (2, 3))

    def test_failed_requests_tie_at_infinity(self):
        ttft = {i: float(i) for i in range(98)} | {98: math.inf, 99: math.inf}
        t = sr.p99_tail(ttft, self.qualifies({98}))
        self.assertEqual((t["p99"], t["size"]), (math.inf, 2))
        self.assertEqual((t["above"], t["tied"]), ([], [98, 99]))
        self.assertEqual((t["qualify_min"], t["qualify_max"]), (1, 1))


def pp_row(i, pending="1975/0/1975", reason="prefix_none"):
    return {"index": i, "httpStatus": 200, "routingPolicy": "PendingPrefill", "routingReason": reason,
            "routingPending": pending}


class PendingHeader(unittest.TestCase):
    """The 2×2 refuses a cell whose rows do not carry X-Routing-Pending exactly where the policy writes it."""

    def test_every_pendingprefill_row_carrying_the_header_is_counted(self):
        self.assertEqual(sr.pending_check([pp_row(0), pp_row(1, "0/0/96")], "PendingPrefill"), (2, 2))

    def test_a_pendingprefill_row_without_the_header_is_invalid(self):
        # Mutation that turns this red: let pending_check skip a row whose header is empty.
        with self.assertRaisesRegex(sr.study.Invalid, "row 1 carries X-Routing-Pending ''"):
            sr.pending_check([pp_row(0), pp_row(1, "")], "PendingPrefill")

    def test_a_malformed_header_is_invalid(self):
        with self.assertRaisesRegex(sr.study.Invalid, "not pending/least/charge"):
            sr.pending_check([pp_row(0, "1975/0")], "PendingPrefill")

    def test_a_chosen_load_below_the_least_is_invalid(self):
        with self.assertRaisesRegex(sr.study.Invalid, "below the least"):
            sr.pending_check([pp_row(0, "10/20/5")], "PendingPrefill")

    def test_a_prefixaffinity_row_with_the_header_is_invalid(self):
        row = pp_row(0) | {"routingPolicy": "PrefixAffinity"}
        with self.assertRaisesRegex(sr.study.Invalid, "under PrefixAffinity"):
            sr.pending_check([row], "PrefixAffinity")

    def test_an_unanswered_row_needs_no_header(self):
        self.assertEqual(sr.pending_check([pp_row(0), {"index": 1, "httpStatus": 0}], "PendingPrefill"), (1, 1))


def run_2x2(cells, pin=True, missing=(), invalid=()):
    saved = sr.validate_2x2, sr.cell, sr.cell_rows
    sr.validate_2x2 = lambda *a, **k: (list(missing), set(invalid))
    by_arm = {(b, sr.arm_2x2(p, n)): c for (b, p, n), c in cells.items()}
    sr.cell = lambda study_dir, b, a: by_arm[(b, a)]
    sr.cell_rows = lambda study_dir, b, a: ([pp_row(0)] if a.startswith("PendingPrefill") else
                                            [{"index": 0, "httpStatus": 200, "routingReason": "prefix_match"}])
    out = io.StringIO()
    try:
        with contextlib.redirect_stdout(out):
            code = sr.main_2x2("unused", sr.study.CAPACITY_TOKENS, pin)
    finally:
        sr.validate_2x2, sr.cell, sr.cell_rows = saved
    return code, out.getvalue().splitlines()


def grid(pp_p99=2000.0, pa_p99=3000.0, pp_indexes=(1, 2, 3, 4, 5), pa_indexes=(13, 17, 12, 16, 6), pp_H=0.81):
    """Eight cells; every PendingPrefill cell and every PrefixAffinity cell alike unless a test changes one."""
    out = {}
    for b in sr.BLOCKS_2X2:
        for n in sr.BUDGETS_2X2:
            out[(b, "PendingPrefill", n)] = cell(pp_H, 900.0, 0.80, indexes=pp_indexes, p99=pp_p99)
            out[(b, "PrefixAffinity", n)] = cell(0.82, 1100.0, 0.79, indexes=pa_indexes, p99=pa_p99)
    return out


def line(lines, prefix):
    return next(l for l in lines if l.startswith(prefix))


class Routing2x2Verdict(unittest.TestCase):
    def test_a_lower_primary_p99_beyond_the_spread_is_supported(self):
        code, lines = run_2x2(grid())
        self.assertEqual(code, 0)
        self.assertEqual(lines[0], "verdict: H2 primary (shared-942 at 512): PendingPrefill lower; H3 held in 4 of 4 pairs")
        self.assertEqual(line(lines, "H2 full p99, primary"),
                         "H2 full p99, primary, shared-942 at 512: SUPPORTED, PendingPrefill lower  2000.0 against 3000.0 ms")
        self.assertIn("different requests", line(lines, "H1 "))

    def test_a_difference_within_the_spread_gets_no_direction(self):
        # Mutation that turns this red: compare the p99s without SPREAD_MS.
        code, lines = run_2x2(grid(pp_p99=2800.0))
        self.assertIn("NOT SUPPORTED, PendingPrefill within the 240.1 ms spread of repeated runs",
                      line(lines, "H2 full p99, primary"))

    def test_the_same_tail_requests_are_not_comparable(self):
        # The 2026-12-08 shared-942 tail, indexes 13, 17, 12, 16 and 6, in both arms.
        # Mutation that turns this red: drop the same_tail test from compare_p99.
        code, lines = run_2x2(grid(pp_p99=2000.0, pp_indexes=(13, 17, 12, 16, 6)))
        self.assertIn("the same requests", line(lines, "H1 "))
        self.assertIn("NOT SUPPORTED, PendingPrefill not comparable, the same requests set both",
                      line(lines, "H2 full p99, primary"))

    def test_the_same_boundary_request_under_different_rows_above_it_keeps_the_direction(self):
        # Request 13 moved out of the tail and request 1 took its place above the boundary; 6 still sets the p99.
        # Mutation that turns this red: compare only the boundary rows in same_tail.
        code, lines = run_2x2(grid(pp_p99=2000.0, pp_indexes=(1, 17, 12, 16, 6)))
        self.assertIn("different requests", line(lines, "H1 "))
        self.assertIn("SUPPORTED, PendingPrefill lower", line(lines, "H2 full p99, primary"))

    def test_a_higher_primary_p99_is_refuted(self):
        code, lines = run_2x2(grid(pp_p99=3500.0))
        self.assertIn("REFUTED, PendingPrefill higher", line(lines, "H2 full p99, primary"))

    def test_a_hit_ratio_more_than_005_lower_refutes_h3(self):
        # Mutation that turns this red: drop H_DROP_MAX from the H3 comparison.
        code, lines = run_2x2(grid(pp_H=0.76))
        self.assertTrue(all("REFUTED" in l for l in lines if l.startswith("H3 ")))
        self.assertIn("H3 held in 0 of 4 pairs", lines[0])

    def test_an_unpinned_run_is_a_rehearsal(self):
        code, lines = run_2x2(grid(), pin=False)
        self.assertEqual(code, 0)
        self.assertTrue(lines[0].startswith("verdict: rehearsal only, not a result: the engine pin was not checked; "))

    def test_a_missing_cell_is_incomplete(self):
        code, lines = run_2x2(grid(), missing=["shared-945-PendingPrefill-mbt2048: never run"])
        self.assertEqual(code, 2)
        self.assertEqual(lines[0], "verdict: incomplete, shared-945-PendingPrefill-mbt2048: never run")

    def test_every_cell_and_every_block_pair_is_printed(self):
        code, lines = run_2x2(grid())
        cells = [l for l in lines if l.startswith("cell | ")]
        blocks = [l for l in lines if l.startswith("block | ")]
        self.assertEqual((len(cells), len(blocks)), (9, 5))
        self.assertIn("cell | shared-942 | PendingPrefill | 512 | 485 | 0.8100 |", "\n".join(cells))
        self.assertIn("block | shared-945 | 2048 | -1000.0 | different | -0.0100 |", "\n".join(blocks))
        self.assertTrue(any("| 1 of 1 | prefix_none 1" in l for l in cells))
        self.assertEqual(len([l for l in lines if l.startswith("H4 ")]), 4)
        self.assertEqual(len([l for l in lines if l.startswith("H5 ")]), 2)


class Routing2x2Budget(unittest.TestCase):
    """validate_2x2 refuses a cell whose engines did not run the arm's budget, read from their own args line."""

    def build(self, wrong=None):
        import json
        import tempfile
        d = tempfile.mkdtemp()
        with open(os.path.join(d, "identity-start.json"), "w") as f:
            json.dump({"gatewayArgs": sr.study.REGISTERED_GATEWAY_ARGS}, f)
        for b in sr.BLOCKS_2X2:
            for p in sr.POLICIES_2X2:
                for n in sr.BUDGETS_2X2:
                    a = sr.arm_2x2(p, n)
                    c = os.path.join(d, "cells", f"{b}-{a}")
                    os.makedirs(c)
                    got = 2048 if wrong == (b, a) else n
                    for e in ("a", "b"):
                        with open(os.path.join(c, f"engine-{e}-args.txt"), "w") as f:
                            f.write(f"non-default args: {{'model': 'stub', 'max_num_batched_tokens': {got}}}\n")
                    with open(os.path.join(c, "raw.jsonl"), "w") as f:
                        row = pp_row(0) if p == "PendingPrefill" else {"index": 0, "httpStatus": 200}
                        f.write(json.dumps(row) + "\n")
        return d

    def validate(self, d, calls=None, only=None):
        saved = sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell
        sr.study.frozen_checksums = lambda *a, **k: {}
        sr.study.load_trace = lambda *a, **k: ([], "x")

        def score_cell(*a, **k):
            if calls is not None:
                calls.append((a[2], a[3], k))
            return {}

        sr.study.score_cell = score_cell
        try:
            return sr.validate_2x2(d, sr.study.CAPACITY_TOKENS, False, only=only)[0]
        finally:
            sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell = saved

    def test_every_cell_at_its_budget_passes(self):
        self.assertEqual(self.validate(self.build()), [])

    def test_each_cell_is_scored_under_its_own_policy_and_budget_pin(self):
        # score.py compares the whole args line against this pin when the engine is pinned, so a pin that kept 512 for a
        # 2048 cell would refuse every real 2048 cell, and one without the policy would check the wrong routing header.
        # Mutation that turns this red: build the pin without max_num_batched_tokens, or pass the arm as the policy.
        calls = []
        self.assertEqual(self.validate(self.build(), calls), [])
        self.assertEqual(len(calls), 8)
        for block, arm, k in calls:
            policy, budget = arm.split("-mbt")
            self.assertEqual(k["policy"], policy, f"{block}-{arm}")
            self.assertEqual(k["engine_pin"], dict(sr.study.REGISTERED_ENGINE_ARGS, max_num_batched_tokens=int(budget)),
                             f"{block}-{arm}")

    def test_a_512_cell_whose_engines_ran_2048_is_refused(self):
        # Mutation that turns this red: skip the max_num_batched_tokens check in validate_2x2.
        failures = self.validate(self.build(wrong=("shared-942", "PrefixAffinity-mbt512")))
        self.assertEqual(failures, ["shared-942-PrefixAffinity-mbt512: engine a logged max_num_batched_tokens 2048, "
                                    "not the arm's 512"])

    def test_the_per_cell_check_stops_on_that_cell_alone(self):
        # The runner calls this after each cell, so a bad cell stops the session before the next one is bought.
        # Mutation that turns this red: return 0 from check_one_2x2 whatever validate_2x2 found.
        d = self.build(wrong=("shared-942", "PrefixAffinity-mbt512"))
        saved = sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell
        sr.study.frozen_checksums = lambda *a, **k: {}
        sr.study.load_trace = lambda *a, **k: ([], "x")
        sr.study.score_cell = lambda *a, **k: {}
        try:
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(sr.check_one_2x2(d, sr.study.CAPACITY_TOKENS, False, "shared-942-PrefixAffinity-mbt512"), 2)
                self.assertEqual(sr.check_one_2x2(d, sr.study.CAPACITY_TOKENS, False, "shared-942-PendingPrefill-mbt512"), 0)
                self.assertEqual(sr.check_one_2x2(d, sr.study.CAPACITY_TOKENS, False, "shared-942-LeastQueue"), 2)
        finally:
            sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell = saved

    def test_an_unregistered_cell_directory_stops_the_per_cell_check(self):
        # A study-wide failure found after the first cell must stop the run there, not after the last paid cell.
        # Mutation that turns this red: return 2 only when this cell is in bad.
        d = self.build()
        os.makedirs(os.path.join(d, "cells", "shared-942-LeastQueue"))
        saved = sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell
        sr.study.frozen_checksums = lambda *a, **k: {}
        sr.study.load_trace = lambda *a, **k: ([], "x")
        sr.study.score_cell = lambda *a, **k: {}
        try:
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(sr.check_one_2x2(d, sr.study.CAPACITY_TOKENS, False, "shared-942-PendingPrefill-mbt512"), 2)
        finally:
            sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell = saved

    def test_a_failed_cell_is_marked_invalid(self):
        # Mutation that turns this red: drop bad.add in validate_2x2's except branch.
        d = self.build(wrong=("shared-945", "PendingPrefill-mbt512"))
        saved = sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell
        sr.study.frozen_checksums = lambda *a, **k: {}
        sr.study.load_trace = lambda *a, **k: ([], "x")
        sr.study.score_cell = lambda *a, **k: {}
        try:
            _, bad = sr.validate_2x2(d, sr.study.CAPACITY_TOKENS, False)
        finally:
            sr.study.frozen_checksums, sr.study.load_trace, sr.study.score_cell = saved
        self.assertEqual(bad, {("shared-945", "PendingPrefill", 512)})


class Routing2x2InvalidAndFailed(unittest.TestCase):
    def test_an_invalid_cell_is_left_out_of_every_comparison(self):
        # A 2048 engine outside the capacity bar makes the verdict incomplete and must not lend H4 or H5 a direction.
        # Mutation that turns this red: load invalid cells into the comparisons as before.
        bad = ("shared-945", "PendingPrefill", 2048)
        code, lines = run_2x2(grid(), missing=["shared-945-PendingPrefill-mbt2048: capacity"], invalid=[bad])
        self.assertEqual(code, 2)
        self.assertFalse(any(l.startswith("H4 budget shared-945 PendingPrefill") for l in lines))
        self.assertFalse(any(l.startswith("H5 interaction shared-945") for l in lines))
        self.assertFalse(any(l.startswith("H2 full p99, secondary, shared-945 at 2048") for l in lines))
        self.assertIn("block | shared-945 | 2048 | MISSING", lines)
        self.assertTrue(any(l.startswith("H4 budget shared-942 PendingPrefill") for l in lines))
        self.assertTrue(line(lines, "H2 full p99, primary").startswith("H2 full p99, primary, shared-942 at 512: SUPPORTED"))

    def test_two_failed_p99s_get_no_direction(self):
        # Five failures in each cell make both p99s infinite; inf - inf is NaN, which once read as "higher".
        # Mutation that turns this red: subtract the p99s without the infinity check in p99_less.
        inf = float("inf")
        code, lines = run_2x2(grid(pp_p99=inf, pa_p99=inf))
        self.assertEqual(code, 0)
        self.assertEqual(line(lines, "H2 full p99, primary"),
                         "H2 full p99, primary, shared-942 at 512: NOT SUPPORTED, PendingPrefill not comparable, "
                         "failed requests set both  inf against inf ms")
        self.assertIn("block | shared-942 | 512 | undefined, both failed | different |", "\n".join(lines))
        self.assertFalse(any(l.startswith("H5 ") for l in lines))

    def test_two_infinite_medians_and_warm_tails_print_no_nan_in_the_block_table(self):
        # Over half the requests failed in both cells, so every quantile the block table subtracts is infinite in both.
        # Mutation that turns this red: subtract p50 and the warm p99 without the infinity check.
        inf = float("inf")
        cells = grid(pp_p99=inf, pa_p99=inf)
        for c in cells.values():
            c["p50"] = c["warm_p99"] = inf
        _, lines = run_2x2(cells)
        row = line(lines, "block | shared-942 | 512 |")
        self.assertIn("| undefined, both inf | undefined, both inf |", row)
        self.assertIsNone(re.search(r"\bnan\b", "\n".join(lines)), lines)

    def test_one_failed_p99_still_has_a_direction(self):
        # Failed at both budgets, PendingPrefill's gains are both -inf, whose difference is NaN, not a number.
        # Mutation that turns this red: drop the isnan check on the H5 difference.
        code, lines = run_2x2(grid(pp_p99=float("inf")))
        self.assertIn("REFUTED, PendingPrefill higher", line(lines, "H2 full p99, primary"))
        h5 = line(lines, "H5 interaction shared-942")
        self.assertTrue(h5.endswith("difference undefined, failed requests set both gains"), h5)
        self.assertNotIn("nan", "\n".join(lines))


class CapacityOverride(unittest.TestCase):
    def test_a_moved_capacity_bar_is_refused_for_a_pinned_verdict(self):
        # Mutation that turns this red: drop the pinned-capacity refusal in main.
        import tempfile
        d = tempfile.mkdtemp()
        with open(os.path.join(d, "study-id.txt"), "w") as f:
            f.write(sr.STUDY_2X2 + "\n")
        saved = sr.main_2x2
        sr.main_2x2 = lambda *a, **k: 0
        err = io.StringIO()
        try:
            with contextlib.redirect_stderr(err):
                self.assertEqual(sr.main([d, "--capacity-tokens", "1000"]), 2)
                self.assertEqual(sr.main([d, "--capacity-tokens", "1000", "--engine-unpinned"]), 0)
        finally:
            sr.main_2x2 = saved
        self.assertIn("accepted only with --engine-unpinned", err.getvalue())


if __name__ == "__main__":
    unittest.main()
