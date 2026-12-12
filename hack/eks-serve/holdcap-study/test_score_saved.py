"""Tests score_saved.py and derive_traces.py on a synthetic run built to meet every SLO, and on altered copies of it.

    python3 hack/eks-serve/holdcap-study/test_score_saved.py

The passing fixture is what makes the failures mean something: a scorer that refuted everything would fail every
altered copy too, and one that held everything would never refute.
"""

import hashlib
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
import derive_manifest  # noqa: E402
import derive_traces  # noqa: E402
import score  # noqa: E402
import score_saved  # noqa: E402
from test_score import HARNESS, TARGET, gateway_prom, prom, write_jsonl  # noqa: E402

P, C = score.PREMIUM, score.CONTENDER
ORIGIN = 1_000_000_000_000_000
REASON = {"Off": {P: "admission_off", C: "admission_off"},
          "HoldCap": {P: "premium_unreserved", C: "serial_prefill_waited"}}
# What each arm's tenants see in the fixture: premium TTFT and contender TTFT, in ms.
# The shared card is slower for both, as it was on every archived HoldCap cell, and still inside the SLO.
TTFT = {"Shared": {P: 400, C: 3000}, "DedicatedPremium": {P: 150}, "DedicatedContender": {C: 800}}
GAP_US = 30_000


def synthetic_traces(where):
    """Three small full traces in the frozen traces' shape, with each block's two derived traces beside them."""
    os.makedirs(where)
    for i in (1, 2, 3):
        with open(os.path.join(where, f"trace-off-{i}.jsonl"), "w") as f:
            for n in range(330):
                f.write(json.dumps({"index": n, "offsetMs": 100 * n, "tenant": C if n % 11 == 10 else P}) + "\n")
        with open(os.path.join(where, f"trace-off-{i}.jsonl"), "rb") as f:
            full = f.read()
        for label, tenant in derive_traces.SPLITS:
            with open(os.path.join(where, f"trace-{label}-{i}.jsonl"), "wb") as f:
                f.write(derive_traces.split(full, tenant))


class Run:
    """A run directory every check passes on and every SLO holds in; tests bend one thing each."""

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
            f.write(score_saved.STUDY + "\n")
        n = 0
        for seed in score_saved.SEEDS:
            for arm in score_saved.ORDER[seed]:
                n += 1
                self.cell(seed, arm, n)

    def dir(self, seed, arm):
        return os.path.join(self.run, "cells", f"{seed}-{arm}")

    def cell(self, seed, arm, order):
        mode, trace_name = score_saved.ARMS[arm]
        path = os.path.join(self.traces, trace_name.format(i=seed - 850))
        with open(path, "rb") as f:
            checksum = hashlib.sha256(f.read()).hexdigest()
        with open(path) as f:
            trace = [json.loads(line) for line in f]
        d = self.dir(seed, arm)
        os.makedirs(d)
        origin = ORIGIN + order * 10**12
        rows = []
        for t in trace:
            want = score_saved.OUTPUT_TOKENS[t["tenant"]]
            sched = origin + t["offsetMs"] * 10**6
            rows.append({
                "index": t["index"], "tenant": t["tenant"], "scheduledOffsetMs": t["offsetMs"],
                "study": score_saved.STUDY, "arm": mode, "traceChecksum": checksum,
                "replayOriginUnixNanos": origin, "sendUnixNanos": sched + 1_000_000,
                "firstTokenUnixNanos": sched + TTFT[arm][t["tenant"]] * 10**6, "returnedUnixNanos": sched + 5 * 10**9,
                "contentGapsMicros": [GAP_US] * (want - 1), "outputTokens": want, "engineOutputTokens": want,
                "httpStatus": 200, "streamTerminated": True, "enginePriority": score.BOUND[mode][t["tenant"]],
                "admissionReason": REASON[mode][t["tenant"]],
            })
        write_jsonl(os.path.join(d, "raw.jsonl"), rows)
        with open(os.path.join(d, "raw.jsonl.sender.json"), "w") as f:
            json.dump({"study": score_saved.STUDY, "arm": mode, "connMode": "pooled", "maxIdleConnsPerHost": 600,
                       "timeoutMs": 30000, "priorities": None, "drainForReuse": True, "model": score.MODEL,
                       "target": TARGET, "binarySha256": HARNESS}, f)
        with open(os.path.join(d, "manifest.json"), "w") as f:
            json.dump({"gatewayURL": TARGET}, f)
        end = max(r["returnedUnixNanos"] for r in rows)
        uid = f"e-{seed}-{arm}"
        write_jsonl(os.path.join(d, "samples.jsonl"), [
            {"t": t, "statusMode": mode, "statusObservedGeneration": "4", "generation": "4",
             "backendMode": score.BACKEND_MODE[mode], "processMode": "off", "engineUID": uid, "engineRestarts": 0,
             "gatewayUID": "g", "gatewayRestarts": 0} for t in range(origin, end + 1, 5 * 10**9)])
        for side in ("before", "after"):
            prom(os.path.join(d, f"metrics-engine-{side}.prom"))
            gateway_prom(os.path.join(d, f"metrics-gateway-{side}.prom"))
        with open(os.path.join(d, "identity-after.json"), "w") as f:
            json.dump(self.identity, f)
        args = "non-default args: {'model': 'q'%s}" % (", " + score.CAP_ARG if mode == "HoldCap" else "")
        with open(os.path.join(d, "cell.json"), "w") as f:
            json.dump({"cell": f"{seed}-{arm}", "outcome": "complete", "startedUnixNanos": origin,
                       "enginePodUID": uid, "engineNonDefaultArgs": args}, f)

    def sums(self, d):
        with open(os.path.join(d, "SHA256SUMS"), "w") as out:
            for name in sorted(os.listdir(d)):
                if name != "SHA256SUMS":
                    with open(os.path.join(d, name), "rb") as f:
                        out.write("%s  %s\n" % (hashlib.sha256(f.read()).hexdigest(), name))

    def rows(self, seed, arm):
        with open(os.path.join(self.dir(seed, arm), "raw.jsonl")) as f:
            return [json.loads(line) for line in f]

    def set_rows(self, seed, arm, rows):
        write_jsonl(os.path.join(self.dir(seed, arm), "raw.jsonl"), rows)

    def edit_rows(self, seed, arm, fn):
        """fn(row, k) edits a row in place, where k counts the rows of that row's tenant from 0."""
        seen = {}
        rows = self.rows(seed, arm)
        for r in rows:
            k = seen.get(r["tenant"], 0)
            seen[r["tenant"]] = k + 1
            fn(r, k)
        self.set_rows(seed, arm, rows)

    def judge(self):
        return self.judge_with(None)

    def judge_with(self, report):
        # The runner hashes a cell's files last, so every edit is resummed.
        for name in os.listdir(os.path.join(self.run, "cells")):
            self.sums(os.path.join(self.run, "cells", name))
        return score_saved.judge(self.run, self.traces, self.identity, report)


class JudgeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = Run(self.tmp, os.path.join(self.tmp, "traces"))

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def assertVerdict(self, want, needle):
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, want, lines)
        self.assertTrue(any(needle in line for line in lines), "%r not in %s" % (needle, lines))
        if want != "consolidation held":
            self.assertFalse(any("GPU allocation" in line for line in lines), lines)
        return lines

    def slow_premium(self, seed, arm, ms, count):
        """Moves the first token of the first `count` premium requests to `ms` after their scheduled instant."""
        def fn(r, k):
            if r["tenant"] == P and k < count:
                r["firstTokenUnixNanos"] = r["replayOriginUnixNanos"] + r["scheduledOffsetMs"] * 10**6 + int(ms * 10**6)
        self.r.edit_rows(seed, arm, fn)

    def test_the_fixture_holds_and_prints_the_headline(self):
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, "consolidation held", lines)
        self.assertEqual(lines[0], "GPU allocation at equal SLO attainment: shared 1, dedicated 2 (stipulated one card "
                                   "per tenant); consolidation allocates 1 fewer per hour on these three traces")

    # The premium SLO.
    def test_a_shared_premium_p99_over_the_limit_refutes(self):
        # 300 premium requests, so the p99 is the 297th; four slow ones put it at 600.1 ms.
        self.slow_premium(852, "Shared", 600.1, 4)
        self.assertVerdict("consolidation refuted", "block 852: the shared card missed")

    def test_a_shared_premium_p99_at_the_limit_holds(self):
        self.slow_premium(852, "Shared", 600.0, 4)
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, "consolidation held", lines)

    def test_three_slow_premium_requests_do_not_reach_the_p99(self):
        self.slow_premium(852, "Shared", 5000, 3)
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, "consolidation held", lines)

    def test_premium_requests_not_served_refute_through_the_served_line(self):
        # Two of 300 is 0.9933 served, under 0.995, while the p99 stays finite.
        self.r.edit_rows(851, "Shared", lambda r, k: r.update(httpStatus=503) if r["tenant"] == P and k < 2 else None)
        lines = self.assertVerdict("consolidation refuted", "block 851: the shared card missed")
        self.assertTrue(any("BAD shared premium-1" in line and "served 0.9933" in line for line in lines), lines)

    def test_a_row_a_frame_short_with_the_engine_count_full_is_served(self):
        # The archived pattern: 63 content frames, the engine reporting 64 (results/2026-12-09-holdcap-eks-repeat).
        def fn(r, k):
            if r["tenant"] == P and k < 10:
                r.update(outputTokens=63, contentGapsMicros=[GAP_US] * 62)
        self.r.edit_rows(853, "Shared", fn)
        verdict, lines = self.r.judge()
        self.assertEqual(verdict, "consolidation held", lines)

    def test_a_row_without_the_engine_count_is_not_served(self):
        self.r.edit_rows(853, "Shared", lambda r, k: r.pop("engineOutputTokens") if r["tenant"] == P and k < 10 else None)
        self.assertVerdict("consolidation refuted", "block 853: the shared card missed")

    # The contender SLO.
    def test_one_late_shared_contender_of_thirty_refutes(self):
        def fn(r, k):
            if r["tenant"] == C and k == 0:
                r["firstTokenUnixNanos"] = r["replayOriginUnixNanos"] + r["scheduledOffsetMs"] * 10**6 + 25_000 * 10**6
        self.r.edit_rows(851, "Shared", fn)
        lines = self.assertVerdict("consolidation refuted", "block 851")
        self.assertTrue(any("BAD shared standard-noisy" in line for line in lines), lines)

    def test_a_shared_contender_refused_refutes(self):
        self.r.edit_rows(851, "Shared", lambda r, k: r.update(httpStatus=429) if r["tenant"] == C and k == 3 else None)
        self.assertVerdict("consolidation refuted", "block 851")

    def test_a_served_contender_without_gaps_is_unscorable(self):
        self.r.edit_rows(852, "Shared", lambda r, k: r.pop("contentGapsMicros") if r["tenant"] == C and k == 0 else None)
        self.assertVerdict("inconclusive", "recorded no content gaps")

    # The dedicated reference.
    def test_a_dedicated_card_missing_its_slo_is_inconclusive_not_refuted(self):
        self.slow_premium(851, "DedicatedPremium", 900, 50)
        self.slow_premium(851, "Shared", 900, 50)
        self.assertVerdict("inconclusive", "block 851: a dedicated card missed its own SLO")

    def test_a_dedicated_contender_missing_its_slo_is_inconclusive(self):
        self.r.edit_rows(852, "DedicatedContender", lambda r, k: r.update(httpStatus=500) if k == 0 else None)
        self.assertVerdict("inconclusive", "block 852: a dedicated card missed its own SLO")

    # Validity and completeness.
    def test_a_valid_block_refutes_even_when_another_is_invalid(self):
        self.slow_premium(852, "Shared", 2000, 10)
        shutil.rmtree(self.r.dir(851, "DedicatedPremium"))
        self.assertVerdict("consolidation refuted", "block 852")

    def test_a_missing_cell_is_inconclusive(self):
        shutil.rmtree(self.r.dir(853, "DedicatedContender"))
        self.assertVerdict("inconclusive", "DedicatedContender unscorable")

    def test_a_dedicated_cell_that_replayed_the_full_trace_is_inconclusive(self):
        # The rows of the shared cell, restamped, are what a dedicated cell would hold had it replayed the wrong trace.
        rows = self.r.rows(851, "Shared")
        self.r.set_rows(851, "DedicatedPremium", rows)
        self.assertVerdict("inconclusive", "rows for")

    def test_a_dedicated_cell_stamped_with_the_wrong_mode_is_inconclusive(self):
        self.r.edit_rows(852, "DedicatedPremium", lambda r, k: r.update(arm="HoldCap"))
        self.assertVerdict("inconclusive", "is stamped")

    def test_a_shared_cell_without_the_cap_is_inconclusive(self):
        path = os.path.join(self.r.dir(853, "Shared"), "cell.json")
        with open(path) as f:
            meta = json.load(f)
        meta["engineNonDefaultArgs"] = "non-default args: {'model': 'q'}"
        with open(path, "w") as f:
            json.dump(meta, f)
        self.assertVerdict("inconclusive", "the cap is absent")

    def test_a_dedicated_cell_sampled_in_holdcap_is_inconclusive(self):
        path = os.path.join(self.r.dir(851, "DedicatedContender"), "samples.jsonl")
        with open(path) as f:
            samples = [json.loads(line) for line in f]
        write_jsonl(path, [dict(x, statusMode="HoldCap", backendMode="hold-cap") for x in samples])
        self.assertVerdict("inconclusive", "DedicatedContender invalid")

    def test_cells_in_another_order_are_inconclusive(self):
        for arm, started in (("DedicatedContender", ORIGIN + 2 * 10**12), ("DedicatedPremium", ORIGIN + 1 * 10**12)):
            path = os.path.join(self.r.dir(851, arm), "cell.json")
            with open(path) as f:
                meta = json.load(f)
            meta["startedUnixNanos"] = started
            with open(path, "w") as f:
                json.dump(meta, f)
        self.assertVerdict("inconclusive", "not the registered")

    def test_a_cell_outside_the_registration_is_inconclusive(self):
        shutil.copytree(self.r.dir(851, "Shared"), os.path.join(self.r.run, "cells", "851-Shared-retry"))
        self.assertVerdict("inconclusive", "outside the registration")

    def test_a_changed_identity_is_inconclusive(self):
        with open(os.path.join(self.r.dir(852, "Shared"), "identity-after.json"), "w") as f:
            json.dump(dict(self.r.identity, node="aws:///ap-northeast-2a/i-2"), f)
        self.assertVerdict("inconclusive", "the frozen identity changed")


class OrderTest(unittest.TestCase):
    """The scorer's order is pinned from outside it, since the fixture builds its cells in that same order."""

    def test_the_order_is_sha256_of_seed_and_arm_ascending(self):
        for seed in score_saved.SEEDS:
            want = sorted(score_saved.ARMS, key=lambda a: hashlib.sha256(f"{seed}/{a}".encode()).hexdigest())
            self.assertEqual(list(score_saved.ORDER[seed]), want)

    def test_the_order_is_the_one_the_runner_checks(self):
        lib = os.path.join(os.path.dirname(os.path.abspath(__file__)), "lib.sh")
        out = subprocess.run(["bash", "-c", '. "$1" && holdcap_registered_order "$SAVED_STUDY_ID"', "_", lib],
                             capture_output=True, text=True, check=True).stdout
        self.assertEqual(out.split(), [a for seed in score_saved.SEEDS for a in score_saved.ORDER[seed]])


class FrozenTracesTest(unittest.TestCase):
    """The registered traces: derived from the committed frozen ones, and refused when either changes."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def test_the_committed_traces_derive_to_the_registered_sums(self):
        problems = derive_traces.derive(score.DEFAULT_TRACES, self.tmp, derive_traces.read_sums(derive_traces.FROZEN_SUMS))
        self.assertEqual(problems, [])
        self.assertEqual(sorted(derive_traces.read_sums(derive_traces.FROZEN_SUMS)), sorted(os.listdir(self.tmp)))

    def test_the_two_derived_traces_partition_the_full_one(self):
        for i in (1, 2, 3):
            with open(os.path.join(score.DEFAULT_TRACES, f"trace-off-{i}.jsonl"), "rb") as f:
                full = f.read().splitlines(keepends=True)
            premium = derive_traces.split(b"".join(full), P).splitlines(keepends=True)
            contender = derive_traces.split(b"".join(full), C).splitlines(keepends=True)
            self.assertEqual(len(premium) + len(contender), len(full))
            # Interleaving them back by index rebuilds the full trace byte for byte, so nothing was reordered or rewritten.
            merged = sorted(premium + contender, key=lambda line: json.loads(line)["index"])
            self.assertEqual(merged, full)

    def test_a_row_of_an_unknown_tenant_is_refused(self):
        with self.assertRaises(ValueError):
            derive_traces.split(b'{"index":0,"tenant":"premium-1"}\n{"index":1,"tenant":"someone"}\n', P)

    def test_a_derived_trace_that_differs_from_its_registered_sum_is_refused(self):
        sums = derive_traces.read_sums(derive_traces.FROZEN_SUMS)
        sums["trace-contender-2.jsonl"] = "0" * 64
        problems = derive_traces.derive(score.DEFAULT_TRACES, self.tmp, sums)
        self.assertEqual(problems, ["trace-contender-2.jsonl does not match the registered sum in saved/derived-traces.sha256"])

    def test_a_changed_full_trace_is_refused(self):
        diag = os.path.join(self.tmp, "diag")
        shutil.copytree(score.DEFAULT_TRACES, diag)
        with open(os.path.join(diag, "trace-off-1.jsonl"), "ab") as f:
            f.write(b"\n")
        problems = derive_traces.derive(diag, os.path.join(self.tmp, "out"), derive_traces.read_sums(derive_traces.FROZEN_SUMS))
        self.assertIn("trace-off-1.jsonl does not match diagnostic/SHA256SUMS", problems)


class WriteLatenessTest(unittest.TestCase):
    """The HTTP write-callback lateness is reported beside the verdict and never decides it."""

    LABEL = "HTTP write-callback lateness (net/http WroteRequest, reported, not a registered validity check)"

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        synthetic_traces(os.path.join(self.tmp, "traces"))
        self.r = Run(self.tmp, os.path.join(self.tmp, "traces"))
        # Every row is dispatched 1 ms late and its WroteRequest callback fires 2 ms late, as the replay's clock records them.
        for seed in score_saved.SEEDS:
            for arm in score_saved.ORDER[seed]:
                self.r.edit_rows(seed, arm, lambda r, k: r.update(clock=self.clock(r, 1, 2)))
        self.baseline = self.r.judge()

    def tearDown(self):
        shutil.rmtree(self.tmp)

    @staticmethod
    def clock(row, send_ms, write_ms):
        offset = row["scheduledOffsetMs"] * 10**6
        return {"originUnixNanos": row["replayOriginUnixNanos"], "intendedNanos": offset,
                "sendNanos": offset + send_ms * 10**6, "transportWriteNanos": offset + write_ms * 10**6,
                "firstContentNanos": offset + 100 * 10**6, "terminalNanos": offset + 5000 * 10**6}

    def judge(self):
        report = []
        verdict, lines = self.r.judge_with(report)
        return verdict, lines, {line.split(" ", 1)[0]: line for line in report}

    def test_a_callback_60_ms_late_is_reported_and_changes_no_verdict(self):
        # The dispatch stamp stays 1 ms late, so only a figure read from the callback time can show 60 ms.
        self.r.edit_rows(852, "Shared", lambda r, k: r.update(clock=self.clock(r, 1, 60))
                         if r["tenant"] == P and k == 7 else None)
        verdict, lines, report = self.judge()
        self.assertEqual((verdict, lines), self.baseline)
        self.assertEqual(verdict, "consolidation held")
        self.assertEqual(report["852-Shared"],
                         f"852-Shared {self.LABEL}: "
                         "max 60.0 ms, premium over 13 ms 1 of 300, over 50 ms 1 of 330; "
                         "registered scheduler dispatch lateness max 1.0 ms")
        self.assertIn("max 2.0 ms, premium over 13 ms 0 of 300, over 50 ms 0 of 330", report["851-Shared"])
        self.assertEqual(len(report), 9, report)

    def test_the_figure_is_not_the_dispatch_stamp_nor_the_first_content_event(self):
        # The three stamps are made to differ, so reading either neighbour of the callback time gives another maximum.
        self.r.edit_rows(853, "DedicatedPremium", lambda r, k: r.update(clock=self.clock(r, 5, 20)))
        _, _, report = self.judge()
        self.assertIn("max 20.0 ms, premium over 13 ms 300 of 300, over 50 ms 0 of 300", report["853-DedicatedPremium"])

    def test_a_row_without_a_callback_time_is_refused_not_read_as_zero(self):
        def drop(r, k):
            if r["tenant"] == P and k == 3:
                del r["clock"]["transportWriteNanos"]
        self.r.edit_rows(851, "Shared", drop)
        verdict, lines, report = self.judge()
        self.assertEqual((verdict, lines), self.baseline)
        self.assertEqual(report["851-Shared"], f"851-Shared {self.LABEL}: refused, row 3 has no WroteRequest callback time")

    def test_a_row_without_a_clock_is_refused(self):
        self.r.edit_rows(851, "DedicatedPremium", lambda r, k: r.pop("clock") if k == 0 else None)
        _, _, report = self.judge()
        self.assertIn("refused, row 0 has no WroteRequest callback time", report["851-DedicatedPremium"])

    def test_a_callback_time_from_another_origin_is_refused(self):
        def shift(r, k):
            if k == 0:
                r["clock"]["originUnixNanos"] += 1
        self.r.edit_rows(852, "DedicatedContender", shift)
        _, _, report = self.judge()
        self.assertIn("refused, row 10 times its WroteRequest callback from another origin", report["852-DedicatedContender"])

    def test_a_callback_before_the_send_is_refused_not_read_as_early(self):
        # Sent 1 ms late with the callback 200 ms before the scheduled instant: a broken clock, which must not read as punctual.
        self.r.edit_rows(852, "Shared", lambda r, k: r.update(clock=self.clock(r, 1, -200))
                         if r["tenant"] == P and k == 5 else None)
        verdict, lines, report = self.judge()
        self.assertEqual((verdict, lines), self.baseline)
        self.assertIn(": refused, row 5 has its WroteRequest callback at", report["852-Shared"])
        self.assertIn("not between its send at", report["852-Shared"])

    def test_a_callback_after_the_terminal_is_refused(self):
        self.r.edit_rows(853, "Shared", lambda r, k: r.update(clock=self.clock(r, 1, 6000))
                         if r["tenant"] == P and k == 0 else None)
        verdict, lines, report = self.judge()
        self.assertEqual((verdict, lines), self.baseline)
        self.assertIn("refused, row 0 has its WroteRequest callback at", report["853-Shared"])

    def test_a_row_without_a_terminal_time_is_refused(self):
        def drop(r, k):
            if k == 0:
                del r["clock"]["terminalNanos"]
        self.r.edit_rows(851, "DedicatedContender", drop)
        _, _, report = self.judge()
        self.assertIn("refused, row 10 has no send or terminal time", report["851-DedicatedContender"])


class ManifestTest(unittest.TestCase):
    """A dedicated cell's manifest names its own trace, by the checksum of that file's bytes."""

    def test_the_trace_override_names_the_file_and_its_own_checksum(self):
        import yaml
        tmp = tempfile.mkdtemp()
        try:
            derive_traces.derive(score.DEFAULT_TRACES, tmp, {})
            trace = os.path.join(tmp, "trace-contender-3.jsonl")
            with open(os.path.join(score.DEFAULT_TRACES, "manifest-off-3.yaml")) as f:
                archived = yaml.safe_load(f)
            out = derive_manifest.derive(archived, "Off", TARGET, "a" * 40, "gw@sha256:" + "b" * 64,
                                         "engine@sha256:" + "c" * 64, score_saved.STUDY, trace)
            self.assertEqual(out["tracePath"], "trace-contender-3.jsonl")
            self.assertEqual(out["traceChecksum"], derive_traces.read_sums(derive_traces.FROZEN_SUMS)["trace-contender-3.jsonl"])
            self.assertNotEqual(out["traceChecksum"], archived["traceChecksum"])
            self.assertEqual((out["study"], out["arm"], out["seed"]), (score_saved.STUDY, "Off", 853))
            # Without the override the block's full trace is kept, as every earlier run replayed it.
            full = derive_manifest.derive(archived, "Off", TARGET, "a" * 40, "gw@sha256:" + "b" * 64,
                                          "engine@sha256:" + "c" * 64, score_saved.STUDY)
            self.assertEqual((full["tracePath"], full["traceChecksum"]), ("trace-off-3.jsonl", archived["traceChecksum"]))
        finally:
            shutil.rmtree(tmp)


class EndToEndTest(unittest.TestCase):
    """score_run and main on the committed traces, which is what run.sh calls."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp()
        traces = os.path.join(cls.tmp, "traces")
        os.makedirs(traces)
        for i in (1, 2, 3):
            shutil.copy(os.path.join(score.DEFAULT_TRACES, f"trace-off-{i}.jsonl"), traces)
        derive_traces.derive(score.DEFAULT_TRACES, traces, {})
        cls.r = Run(cls.tmp, traces)
        for name in os.listdir(os.path.join(cls.r.run, "cells")):
            cls.r.sums(os.path.join(cls.r.run, "cells", name))

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp)

    def test_main_holds_on_the_committed_traces_and_exits_0(self):
        out = io.StringIO()
        with redirect_stdout(out):
            rc = score_saved.main(["score_saved.py", self.r.run])
        self.assertEqual(rc, 0, out.getvalue())
        self.assertTrue(out.getvalue().startswith("verdict: consolidation held\n"), out.getvalue())
        # These rows carry no replay clock, so every cell's callback lateness is refused and the verdict still holds.
        reported = out.getvalue().split("\nreported, not judged:\n", 1)[1].splitlines()
        self.assertEqual(len(reported), 9, out.getvalue())
        self.assertTrue(all("(net/http WroteRequest, reported, not a registered validity check): refused, row " in line
                            and line.endswith("has no WroteRequest callback time") for line in reported), reported)

    def test_a_tampered_diagnostic_is_inconclusive_and_exits_1(self):
        diag = os.path.join(self.tmp, "diag")
        shutil.copytree(score.DEFAULT_TRACES, diag)
        with open(os.path.join(diag, "trace-off-2.jsonl"), "ab") as f:
            f.write(b"\n")
        out = io.StringIO()
        with redirect_stdout(out):
            rc = score_saved.main(["score_saved.py", self.r.run, "--traces", diag])
        self.assertEqual(rc, 1)
        self.assertIn("verdict: inconclusive", out.getvalue())
        self.assertIn("cannot be derived", out.getvalue())
        shutil.rmtree(diag)

    def test_a_run_of_another_study_is_inconclusive(self):
        path = os.path.join(self.r.run, "study-id.txt")
        with open(path) as f:
            kept = f.read()
        try:
            with open(path, "w") as f:
                f.write("holdcap-product-split-2026-12-07-r4\n")
            verdict, lines = score_saved.score_run(self.r.run)
            self.assertEqual(verdict, "inconclusive")
            self.assertIn("not " + score_saved.STUDY, lines[0])
        finally:
            with open(path, "w") as f:
                f.write(kept)


if __name__ == "__main__":
    unittest.main()
