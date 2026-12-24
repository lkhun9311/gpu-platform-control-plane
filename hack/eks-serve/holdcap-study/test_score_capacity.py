"""Tests score_capacity.py and scale_traces.py on a synthetic run built to meet every SLO, and on altered copies of it.

    python3 hack/eks-serve/holdcap-study/test_score_capacity.py

The passing fixture is what makes the breaks mean something: a scorer that broke every step would fail every altered
copy too, and one that held every step would never find a limit.
Each deliberate break below names the rule it bends, and the test asserts the verdict that rule alone should give.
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
import derive_traces  # noqa: E402
import scale_traces  # noqa: E402
import score  # noqa: E402
import score_capacity  # noqa: E402
import score_saved  # noqa: E402
from test_score import HARNESS, TARGET, gateway_prom, prom, write_jsonl  # noqa: E402

P, C = score.PREMIUM, score.CONTENDER
ORIGIN = 1_000_000_000_000_000
REASON = {"Off": {P: "admission_off", C: "admission_off"},
          "HoldCap": {P: "premium_unreserved", C: "serial_prefill_waited"}}
# The fixture's premium and contender TTFT, in ms: the shared card's shape on 2026-12-11, inside the SLO.
TTFT = {P: 400, C: 3000}
GAP_US = 30_000
HERE = os.path.dirname(os.path.abspath(__file__))


def synthetic_traces(where):
    """Three small full traces in the frozen traces' shape, with every derived and scaled trace beside them."""
    os.makedirs(where)
    for i in (1, 2, 3):
        with open(os.path.join(where, f"trace-off-{i}.jsonl"), "w") as f:
            for n in range(330):
                # Written compact, as the frozen traces are, since the scaler rewrites the offset in that form only.
                row = {"index": n, "offsetMs": 100 * n, "tenant": C if n % 11 == 10 else P}
                f.write(json.dumps(row, separators=(",", ":")) + "\n")
        with open(os.path.join(where, f"trace-off-{i}.jsonl"), "rb") as f:
            full = f.read()
        for label, tenant in derive_traces.SPLITS:
            with open(os.path.join(where, f"trace-{label}-{i}.jsonl"), "wb") as f:
                f.write(derive_traces.split(full, tenant))
        scaled = scale_traces.scale(full, 150)
        with open(os.path.join(where, scale_traces.scaled_name(i, 150)), "wb") as f:
            f.write(scaled)
        with open(os.path.join(where, scale_traces.scaled_name(i, 150, "contender")), "wb") as f:
            f.write(derive_traces.split(scaled, C))


def names():
    return [score_capacity.cell_name(seed, arm) for seed in score_capacity.SEEDS for arm in score_capacity.ORDER[seed]]


class Run:
    """A run directory every check passes on and every rung holds in for both shared arms; tests bend one thing each."""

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
            f.write(score_capacity.STUDY + "\n")
        for n, name in enumerate(names(), 1):
            self.cell(name, n)

    def dir(self, name):
        return os.path.join(self.run, "cells", name)

    def cell(self, name, order):
        seed, arm = int(name[:3]), name[4:]
        mode, _, trace_name = score_capacity.ARMS[arm]
        path = os.path.join(self.traces, trace_name.format(i=seed - 850))
        with open(path, "rb") as f:
            checksum = hashlib.sha256(f.read()).hexdigest()
        with open(path) as f:
            trace = [json.loads(line) for line in f]
        d = self.dir(name)
        os.makedirs(d)
        origin = ORIGIN + order * 10**12
        rows = []
        for t in trace:
            want = score_saved.OUTPUT_TOKENS[t["tenant"]]
            sched = origin + t["offsetMs"] * 10**6
            rows.append({
                "index": t["index"], "tenant": t["tenant"], "scheduledOffsetMs": t["offsetMs"],
                "study": score_capacity.STUDY, "arm": mode, "traceChecksum": checksum,
                "replayOriginUnixNanos": origin, "sendUnixNanos": sched + 1_000_000,
                "firstTokenUnixNanos": sched + TTFT[t["tenant"]] * 10**6, "returnedUnixNanos": sched + 5 * 10**9,
                "contentGapsMicros": [GAP_US] * (want - 1), "outputTokens": want, "engineOutputTokens": want,
                "httpStatus": 200, "streamTerminated": True, "enginePriority": score.BOUND[mode][t["tenant"]],
                "admissionReason": REASON[mode][t["tenant"]],
            })
        write_jsonl(os.path.join(d, "raw.jsonl"), rows)
        with open(os.path.join(d, "raw.jsonl.sender.json"), "w") as f:
            json.dump({"study": score_capacity.STUDY, "arm": mode, "connMode": "pooled",
                       "maxIdleConnsPerHost": 600, "timeoutMs": 30000, "priorities": None, "drainForReuse": True,
                       "model": score.MODEL, "target": TARGET, "binarySha256": HARNESS}, f)
        with open(os.path.join(d, "manifest.json"), "w") as f:
            json.dump({"gatewayURL": TARGET}, f)
        end = max(r["returnedUnixNanos"] for r in rows)
        uid = f"e-{name}"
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
            json.dump({"cell": name, "outcome": "complete", "startedUnixNanos": origin, "enginePodUID": uid,
                       "engineNonDefaultArgs": args}, f)

    def sums(self, d):
        with open(os.path.join(d, "SHA256SUMS"), "w") as out:
            for name in sorted(os.listdir(d)):
                if name != "SHA256SUMS":
                    with open(os.path.join(d, name), "rb") as f:
                        out.write("%s  %s\n" % (hashlib.sha256(f.read()).hexdigest(), name))

    def edit_rows(self, name, fn):
        """fn(row, k) edits a row in place, where k counts the rows of that row's tenant from 0."""
        path = os.path.join(self.dir(name), "raw.jsonl")
        with open(path) as f:
            rows = [json.loads(line) for line in f]
        seen = {}
        for r in rows:
            k = seen.get(r["tenant"], 0)
            seen[r["tenant"]] = k + 1
            fn(r, k)
        write_jsonl(path, rows)

    def judge(self, report=None):
        # The runner hashes a cell's files last, so every edit is resummed.
        for name in os.listdir(os.path.join(self.run, "cells")):
            self.sums(os.path.join(self.run, "cells", name))
        return score_capacity.judge(self.run, self.traces, self.identity, report)


def hold_timeout(r):
    """What the gateway sends a contender it held to maxHold: a 429 before any priority was bound."""
    r.update(httpStatus=429, errorKind="rejected", streamTerminated=False, firstTokenUnixNanos=0,
             engineOutputTokens=None, admissionReason="serial_prefill_hold_timeout")
    r.pop("enginePriority")
    r.pop("contentGapsMicros")


def refuse_contender(reason=None):
    """An edit that turns a cell's first contender into a hold-timeout refusal, its reason optionally replaced."""
    def fn(r, k):
        if r["tenant"] == C and k == 0:
            hold_timeout(r)
            if reason is not None:
                r["admissionReason"] = reason
    return fn


def slow_premium(ms, count):
    """An edit that moves the first `count` premium first tokens to `ms` after their scheduled instant."""
    def fn(r, k):
        if r["tenant"] == P and k < count:
            r["firstTokenUnixNanos"] = r["replayOriginUnixNanos"] + r["scheduledOffsetMs"] * 10**6 + int(ms * 10**6)
    return fn


def late_contender(r, k):
    if r["tenant"] == C and k == 0:
        r["firstTokenUnixNanos"] = r["replayOriginUnixNanos"] + r["scheduledOffsetMs"] * 10**6 + 25_000 * 10**6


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
        return lines

    def break_off_at_1x(self):
        """Off missing its premium line at 1x in every block, as every earlier Off cell did."""
        for seed in score_capacity.SEEDS:
            self.r.edit_rows(f"{seed}-SharedOff", slow_premium(1500, 10))

    def test_the_fixture_holds_every_rung_in_both_arms(self):
        lines = self.assertVerdict("determined", "HoldCap: held at every rung through 1.5x")
        self.assertEqual(lines[1], "Off: held at every rung through 1.5x, so its limit is above the ladder")
        self.assertIn("HoldCap at 1x (10.03 to 10.03 req/s offered): held, met in 3 of 3 repetitions (0 void)", lines)
        self.assertIn("GPUs allocated at equal SLO attainment at 1x: shared 1, dedicated 2", lines)
        self.assertFalse(any("per hour" in line for line in lines), lines)

    def test_the_offered_rate_is_requests_over_the_last_offset(self):
        # 330 requests over 32.9 s at 1x, and over 21.933 s at 1.5x, whose offsets are rounded down.
        lines = self.r.judge()[1]
        self.assertTrue(any(line.startswith("HoldCap at 1.5x (15.05 to 15.05 req/s offered)") for line in lines), lines)

    # The capacity rule.
    def test_the_expected_outcome_reads_as_a_bracket_and_a_bound(self):
        self.break_off_at_1x()
        self.r.edit_rows("852-Shared-x150", refuse_contender())
        lines = self.assertVerdict("determined", "HoldCap: held at 1x and broke at 1.5x")
        self.assertEqual(lines[1], "Off: broke at 1x, the lowest rung, so its limit is below the ladder")
        self.assertIn("Off at 1x (10.03 to 10.03 req/s offered): broken, met in 0 of 3 repetitions (0 void)", lines)

    def test_a_late_contender_breaks_the_rung_as_a_refusal_does(self):
        self.r.edit_rows("851-Shared-x150", late_contender)
        self.assertVerdict("determined", "HoldCap: held at 1x and broke at 1.5x")

    def test_a_premium_p99_over_600_ms_breaks_and_600_holds(self):
        # 300 premium requests, so the p99 is the 297th; four slow ones put it at the given figure.
        self.r.edit_rows("853-Shared", slow_premium(600.0, 4))
        self.assertVerdict("determined", "HoldCap: held at every rung")
        self.r.edit_rows("853-Shared", slow_premium(600.1, 4))
        lines = self.assertVerdict("determined", "HoldCap: broke at 1x")
        self.assertNotIn("GPUs allocated at equal SLO attainment at 1x: shared 1, dedicated 2", lines)

    def test_one_repetition_of_three_is_enough_to_break(self):
        self.r.edit_rows("852-Shared", slow_premium(5000, 4))
        self.assertVerdict("determined", "HoldCap at 1x (10.03 to 10.03 req/s offered): broken, met in 2 of 3")

    def test_a_void_rung_below_the_break_is_inconclusive(self):
        shutil.rmtree(self.r.dir("853-Shared"))
        self.r.edit_rows("851-Shared-x150", refuse_contender())
        self.assertVerdict("inconclusive", "HoldCap: broke at 1.5x, but 1x below it did not hold")

    def test_a_void_top_rung_leaves_only_a_lower_bound(self):
        self.r.edit_rows("852-Shared-x150",
                         lambda r, k: r.update(sendUnixNanos=r["sendUnixNanos"] + 60_000_000) if k == 0 else None)
        lines = self.assertVerdict("inconclusive", "HoldCap: no rung broke and not every rung held (held at 1x)")
        self.assertTrue(any("cell 852-Shared-x150: void, invalid: a request was dispatched more than 50 ms late" in line
                            for line in lines), lines)

    def test_a_dedicated_miss_withholds_the_allocation_but_not_the_capacity(self):
        self.r.edit_rows("851-DedicatedContender", late_contender)
        lines = self.assertVerdict("determined", "dedicated reference at 1x (both tenants): broken")
        self.assertNotIn("GPUs allocated at equal SLO attainment at 1x: shared 1, dedicated 2", lines)
        self.assertEqual(lines[0], "HoldCap: held at every rung through 1.5x, so its limit is above the ladder")

    def test_the_contender_alone_at_1_5x_is_the_only_reference_there(self):
        lines = self.r.judge()[1]
        self.assertIn("dedicated reference at 1.5x (the contender only; the premium tenant alone is not measured): held",
                      lines)
        self.assertFalse(any("GPUs allocated at equal SLO attainment at 1.5x" in line for line in lines), lines)

    def test_a_valid_miss_breaks_the_rung_beside_a_void_cell(self):
        self.r.edit_rows("851-Shared-x150",
                         lambda r, k: r.update(sendUnixNanos=r["sendUnixNanos"] + 60_000_000) if k == 0 else None)
        self.r.edit_rows("852-Shared-x150", refuse_contender())
        self.assertVerdict("determined", "HoldCap: held at 1x and broke at 1.5x")

    # Refusals: HoldCap's own count as not served, anything else voids the cell.
    def test_an_answered_row_carrying_a_refusal_reason_still_voids_the_cell(self):
        # Only a refusal is tolerated: a 200 that names the hold timeout and carries no priority did not run the arm.
        def fn(r, k):
            if r["tenant"] == C and k == 0:
                r.update(admissionReason="serial_prefill_hold_timeout")
                r.pop("enginePriority")
        self.r.edit_rows("852-Shared-x150", fn)
        self.assertVerdict("inconclusive", "HoldCap: no rung broke")

    def test_a_hold_full_refusal_counts_as_not_served(self):
        self.r.edit_rows("852-Shared-x150", refuse_contender("hold_full"))
        self.assertVerdict("determined", "HoldCap: held at 1x and broke at 1.5x")

    def test_a_contender_refusal_for_another_reason_voids_the_cell(self):
        self.r.edit_rows("852-Shared-x150", refuse_contender("tenant_rate_limited"))
        lines = self.assertVerdict("inconclusive", "HoldCap: no rung broke")
        self.assertTrue(any("cell 852-Shared-x150: void, invalid: row" in line and "engine priority" in line
                            for line in lines), lines)

    def test_a_hold_timeout_in_an_off_cell_voids_it(self):
        # Off holds nothing, so a hold refusal there means the cell did not run in Off.
        self.r.edit_rows("852-SharedOff-x150", refuse_contender())
        self.assertVerdict("inconclusive", "Off: no rung broke")

    def test_a_premium_refused_for_a_contender_reason_voids_the_cell(self):
        def fn(r, k):
            if r["tenant"] == P and k == 0:
                hold_timeout(r)
        self.r.edit_rows("852-Shared-x150", fn)
        self.assertVerdict("inconclusive", "HoldCap: no rung broke")

    def test_an_admitted_contender_without_its_priority_still_voids_the_cell(self):
        # Tolerating a refusal must not tolerate an admitted row that skipped the priority binding.
        self.r.edit_rows("852-Shared-x150",
                         lambda r, k: r.update(enginePriority="") if r["tenant"] == C and k == 0 else None)
        self.assertVerdict("inconclusive", "HoldCap: no rung broke")

    def test_the_saved_study_still_voids_a_hold_timeout(self):
        # The tolerance is the capacity study's alone; a cell built as score_saved.py builds it reads the same row as
        # a sign the arm did not run, as it did before.
        self.r.edit_rows("852-Shared-x150", refuse_contender())
        self.r.judge()
        c = score.Cell(self.r.run, 852, "HoldCap", self.r.traces, score_capacity.STUDY, name="852-Shared-x150",
                       trace_file=scale_traces.scaled_name(2, 150))
        self.assertTrue(any("engine priority" in p for p in c.validity(self.r.identity)), c.validity(self.r.identity))

    # Evidence the run cannot vouch for.
    def test_a_scaled_cell_that_replayed_the_frozen_trace_is_void(self):
        with open(os.path.join(self.r.traces, "trace-off-2.jsonl"), "rb") as f:
            frozen = hashlib.sha256(f.read()).hexdigest()
        self.r.edit_rows("852-Shared-x150", lambda r, k: r.update(traceChecksum=frozen))
        self.assertVerdict("inconclusive", "cell 852-Shared-x150: void, unscorable")

    def test_an_off_cell_stamped_holdcap_is_void(self):
        self.r.edit_rows("851-SharedOff", lambda r, k: r.update(arm="HoldCap"))
        self.assertVerdict("inconclusive", "cell 851-SharedOff: void, unscorable")

    def test_cells_in_another_order_are_inconclusive(self):
        first, second = names()[0], names()[1]
        for name, at in ((first, 2), (second, 1)):
            path = os.path.join(self.r.dir(name), "cell.json")
            with open(path) as f:
                meta = json.load(f)
            meta["startedUnixNanos"] = ORIGIN + at * 10**12
            with open(path, "w") as f:
                json.dump(meta, f)
        self.assertVerdict("inconclusive", "not the registered")

    def test_a_cell_outside_the_registration_is_inconclusive(self):
        os.makedirs(self.r.dir("851-Shared-x200"))
        self.assertVerdict("inconclusive", "cells outside the registration: ['851-Shared-x200']")

    def test_a_break_does_not_survive_a_session_problem(self):
        self.r.edit_rows("852-Shared-x150", refuse_contender())
        self.r.identity = {"argo": {}, "node": "", "pods": {}}
        self.assertVerdict("inconclusive", "does not name the Argo revisions")

    # Reported, not judged.
    def test_the_report_carries_engine_figures_and_says_no_gpu_utilisation_was_scraped(self):
        report = []
        verdict, _ = self.r.judge(report)
        self.assertEqual(verdict, "determined")
        # The fixture's metrics pages carry no token or time counters, so each figure says it cannot be read.
        self.assertTrue(any(line.startswith("851-Shared: generated tokens/s unreadable") for line in report), report)
        self.assertIn("GPU utilisation: not recorded; the study's runner scrapes no DCGM exporter", report)

    def test_engine_figures_divide_the_counter_change_by_the_replay_window(self):
        d = self.r.dir("851-Shared")
        for side, value in (("before", 100.0), ("after", 3400.0)):
            with open(os.path.join(d, f"metrics-engine-{side}.prom"), "a") as f:
                f.write('vllm:generation_tokens_total{engine="0"} %s\n' % value)
                f.write('vllm:request_queue_time_seconds_sum{engine="0"} %s\n' % (value / 100))
        report = []
        self.r.judge(report)
        line = next(x for x in report if x.startswith("851-Shared:"))
        # The window runs from the replay origin to the last return, 32.9 s + 5 s = 37.9 s.
        self.assertIn("generated tokens/s 87.1", line)
        self.assertIn("mean waiting 0.9", line)

    # The registered order.
    def test_the_order_is_sha256_of_seed_and_arm_ascending(self):
        for seed in score_capacity.SEEDS:
            want = sorted(score_capacity.ARMS, key=lambda a: hashlib.sha256(f"{seed}/{a}".encode()).hexdigest())
            self.assertEqual(list(score_capacity.ORDER[seed]), want)

    def test_the_order_is_the_one_the_runner_checks(self):
        lib = os.path.join(HERE, "lib.sh")
        out = subprocess.run(["bash", "-c", '. "$1" && holdcap_registered_order "$CAPACITY_STUDY_ID"', "_", lib],
                             capture_output=True, text=True, check=True).stdout
        self.assertEqual(out.split(), [a for seed in score_capacity.SEEDS for a in score_capacity.ORDER[seed]])

    def test_the_runner_gives_each_arm_its_registered_mode_and_trace(self):
        lib = os.path.join(HERE, "lib.sh")
        for arm, (mode, _, trace) in score_capacity.ARMS.items():
            out = subprocess.run(["bash", "-c", '. "$1" && echo "$(arm_mode "$2") $(arm_trace "$2" 2)"', "_", lib, arm],
                                 capture_output=True, text=True, check=True).stdout.split()
            self.assertEqual(out, [mode, trace.format(i=2)], arm)


class ScaleTest(unittest.TestCase):
    def test_scaling_moves_only_the_offset(self):
        full = (b'{"index":0,"offsetMs":205,"tenant":"premium-1","promptLenChars":200}\n'
                b'{"index":1,"offsetMs":268,"tenant":"standard-noisy","promptLenChars":40000}\n')
        self.assertEqual(scale_traces.scale(full, 150),
                         b'{"index":0,"offsetMs":136,"tenant":"premium-1","promptLenChars":200}\n'
                         b'{"index":1,"offsetMs":178,"tenant":"standard-noisy","promptLenChars":40000}\n')

    def test_1x_and_below_are_refused(self):
        for pct in (100, 80):
            with self.assertRaises(ValueError):
                scale_traces.scale(b'{"index":0,"offsetMs":5,"tenant":"premium-1"}\n', pct)

    def test_a_line_with_two_offsets_is_refused(self):
        with self.assertRaises(ValueError):
            scale_traces.scale(b'{"index":0,"offsetMs":5,"tenant":"premium-1","x":{"offsetMs":6,"y":1}}\n', 200)

    def test_an_offset_the_json_reads_otherwise_is_refused(self):
        # Two keys of one name: the regex sees the first and json.loads keeps the last.
        with self.assertRaises(ValueError):
            scale_traces.scale(b'{"offsetMs":5,"index":0,"offsetMs":7}\n', 200)

    def test_the_committed_traces_scale_to_the_registered_sums(self):
        out = tempfile.mkdtemp()
        try:
            frozen = scale_traces.read_sums(scale_traces.FROZEN_SUMS)
            self.assertEqual(len(frozen), 6)
            self.assertEqual(scale_traces.derive(score.DEFAULT_TRACES, out, frozen), [])
            for i in scale_traces.BLOCKS:
                base = [json.loads(line) for line in open(os.path.join(score.DEFAULT_TRACES, f"trace-off-{i}.jsonl"))]
                for pct in scale_traces.SCALES:
                    rows = [json.loads(line) for line in open(os.path.join(out, scale_traces.scaled_name(i, pct)))]
                    self.assertEqual([{**b, "offsetMs": b["offsetMs"] * 100 // pct} for b in base], rows)
                    self.assertEqual([r["offsetMs"] for r in rows], sorted(r["offsetMs"] for r in rows))
                    cut = [json.loads(line) for line in open(os.path.join(out, scale_traces.scaled_name(i, pct, "contender")))]
                    self.assertEqual([r for r in rows if r["tenant"] == score.CONTENDER], cut)
        finally:
            shutil.rmtree(out)

    def test_a_scaled_trace_that_differs_from_its_registered_sum_is_refused(self):
        out = tempfile.mkdtemp()
        try:
            frozen = scale_traces.read_sums(scale_traces.FROZEN_SUMS)
            frozen["trace-off-2-x150.jsonl"] = "0" * 64
            problems = scale_traces.derive(score.DEFAULT_TRACES, out, frozen)
            self.assertEqual(problems, ["trace-off-2-x150.jsonl does not match the registered sum in "
                                        "capacity/scaled-traces.sha256"])
        finally:
            shutil.rmtree(out)


class MainTest(unittest.TestCase):
    """main() on a fixture built from the committed traces, so the scaled traces are derived as the run's will be."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp()
        traces = os.path.join(cls.tmp, "traces")
        os.makedirs(traces)
        for i in scale_traces.BLOCKS:
            shutil.copy(os.path.join(score.DEFAULT_TRACES, f"trace-off-{i}.jsonl"), traces)
        derive_traces.derive(score.DEFAULT_TRACES, traces, derive_traces.read_sums(derive_traces.FROZEN_SUMS))
        scale_traces.derive(score.DEFAULT_TRACES, traces, scale_traces.read_sums(scale_traces.FROZEN_SUMS))
        cls.r = Run(cls.tmp, traces)
        for name in os.listdir(os.path.join(cls.r.run, "cells")):
            cls.r.sums(os.path.join(cls.r.run, "cells", name))

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp)

    def test_main_reads_the_committed_traces_and_exits_0(self):
        out = io.StringIO()
        with redirect_stdout(out):
            rc = score_capacity.main(["score_capacity.py", self.r.run])
        self.assertEqual(rc, 0, out.getvalue())
        self.assertTrue(out.getvalue().startswith("verdict: determined\n"), out.getvalue()[:400])
        # The committed traces offer 9.57 to 9.87 requests a second at 1x and 14.36 to 14.80 at 1.5x.
        self.assertIn("HoldCap at 1x (9.57 to 9.87 req/s offered)", out.getvalue())
        self.assertIn("HoldCap at 1.5x (14.36 to 14.80 req/s offered)", out.getvalue())

    def test_a_run_of_another_study_is_inconclusive_and_exits_1(self):
        path = os.path.join(self.r.run, "study-id.txt")
        with open(path) as f:
            kept = f.read()
        try:
            with open(path, "w") as f:
                f.write(score_saved.STUDY + "\n")
            out = io.StringIO()
            with redirect_stdout(out):
                rc = score_capacity.main(["score_capacity.py", self.r.run])
            self.assertEqual(rc, 1)
            self.assertIn("not " + score_capacity.STUDY, out.getvalue())
        finally:
            with open(path, "w") as f:
                f.write(kept)


if __name__ == "__main__":
    unittest.main()
