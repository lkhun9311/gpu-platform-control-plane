#!/usr/bin/env python3
"""Tests of the pooled-against-dedicated scorer on rows built from the frozen traces, with no cluster.

  python3 -m unittest hack/eks-serve/pool-study/test_score_pool.py
"""
import json
import os
import re
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score_pool as sp  # noqa: E402

TRACES = {s: sp.frozen_trace(sp.DEFAULT_DIAGNOSTIC, s) for s in sp.SEEDS}
ORIGIN = 1_000_000_000_000
UIDS = {"engine1UID": "e1", "engine2UID": "e2", "gatewayUID": "gw"}
# The two engines each arm runs, in the order the runner names them engine 1 and engine 2.
ENGINES = {sp.DEDICATED: ("pool-premium/qwen-premium", "pool-contender/qwen-contender"),
           sp.POOLED: ("pool-shared/qwen-a", "pool-shared/qwen-b")}


def rows_for(seed, arm, premium_ms=50.0, contender_ms=5000.0, backend=None):
    """One served row per trace request, each tenant routed to the first backend its arm gives it unless told."""
    trace, checksum = TRACES[seed]
    out = []
    for t in trace:
        tenant = t["tenant"]
        sched = ORIGIN + t["offsetMs"] * 1_000_000
        first_ms = premium_ms if tenant == sp.PREMIUM else 500.0
        tokens = 64 if tenant == sp.PREMIUM else 16
        # The contender's last event is the first plus its gaps, so the gaps carry the rest of its latency.
        gap_us = int((contender_ms - first_ms) * 1000 / (tokens - 1)) - 1 if tenant == sp.CONTENDER else 1000
        chosen = backend(t) if backend else sorted(sp.BACKENDS[arm][tenant])[t["index"] % len(sp.BACKENDS[arm][tenant])]
        out.append({"index": t["index"], "tenant": tenant, "study": sp.STUDY, "arm": arm, "traceChecksum": checksum,
                    "scheduledOffsetMs": t["offsetMs"], "replayOriginUnixNanos": ORIGIN,
                    "sendUnixNanos": sched + 1_000_000, "returnedUnixNanos": int(sched + (first_ms + 5000) * 1_000_000),
                    "firstTokenUnixNanos": int(sched + first_ms * 1_000_000), "contentGapsMicros": [gap_us] * (tokens - 1),
                    "httpStatus": 200, "streamTerminated": True, "engineOutputTokens": tokens,
                    "routingPolicy": sp.POLICY, "routedBackend": chosen})
    return out


class ScorePoolTest(unittest.TestCase):
    def setUp(self):
        self.run = tempfile.mkdtemp()
        with open(os.path.join(self.run, "study-id.txt"), "w") as f:
            f.write(sp.STUDY + "\n")

    def tearDown(self):
        shutil.rmtree(self.run)

    def write(self, seed, arm, rows, samples=None, outcome="complete", reached=None, failed_attempts=0, drop=()):
        """reached overrides an engine's requests during the replay, which default to the rows routed to it; drop names
        metrics files written without the series they are read for."""
        d = os.path.join(self.run, "cells", f"{seed}-{arm}")
        os.makedirs(d, exist_ok=True)
        engines = ENGINES[arm]
        for k, b in enumerate(engines, 1):
            n = (reached or {}).get(b, sum(1 for r in rows if r.get("routedBackend") == b))
            # Three warm-ups precede the before read, as the runner's direct and gateway warm-ups do.
            for when, count in (("before", 3), ("after", 3 + n)):
                name = f"metrics-engine-{k}-{when}.prom"
                line = f'http_requests_total{{handler="/v1/chat/completions",method="POST",status="2xx"}} {count}\n'
                # The runner's own scrapes and the kubelet's probes reach other handlers, and must not count as requests.
                line += f'http_requests_total{{handler="/metrics",method="GET",status="2xx"}} {count * 7}\n'
                with open(os.path.join(d, name), "w") as f:
                    f.write("vllm:num_requests_running 0\n" + ("" if name in drop else line))
        for when, count in (("before", 0), ("after", failed_attempts)):
            name = f"metrics-gateway-{when}.prom"
            with open(os.path.join(d, name), "w") as f:
                f.write('gpuaas_gateway_requests_total{tenant="premium-1",model="m",code="200"} 2\n')
                if count and name not in drop:
                    f.write(f'gpuaas_gateway_upstream_errors_total{{tenant="premium-1",model="m"}} {count}\n')
        with open(os.path.join(d, "raw.jsonl"), "w") as f:
            for r in rows:
                f.write(json.dumps(r) + "\n")
        if samples is None:
            # One sample every 5 s from the replay's start to its last return, each showing the cell's own Pods.
            end = max(r.get("returnedUnixNanos", 0) for r in rows)
            samples = [dict(t=t, engine1Restarts="0", engine2Restarts="0", gatewayRestarts="0", **UIDS)
                       for t in range(ORIGIN, end + 5_000_000_000, 5_000_000_000)]
        with open(os.path.join(d, "samples.jsonl"), "w") as f:
            for x in samples:
                f.write(json.dumps(x) + "\n")
        with open(os.path.join(d, "cell.json"), "w") as f:
            json.dump(dict(cell=f"{seed}-{arm}", outcome=outcome, engine1=engines[0], engine2=engines[1], **UIDS), f)

    def write_all(self, pooled_premium_ms=80.0, dedicated_premium_ms=50.0):
        for s in sp.SEEDS:
            self.write(s, sp.DEDICATED, rows_for(s, sp.DEDICATED, premium_ms=dedicated_premium_ms))
            self.write(s, sp.POOLED, rows_for(s, sp.POOLED, premium_ms=pooled_premium_ms, contender_ms=3000.0))

    def test_the_registered_order_is_the_computed_one(self):
        for s in sp.SEEDS:
            self.assertEqual(sp.order(s), sp.ORDER[s])

    def test_it_counts_blocks_in_each_direction_and_says_it_is_descriptive(self):
        self.write_all()
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)
        self.assertEqual(lines[0], "verdict: premium TTFT p99 under Pooled2 higher in 3 of 3 blocks; "
                                   "contender p95 to last token lower in 3 of 3 blocks")
        self.assertIn("no p-value", lines[1])
        self.assertIn("851 | +30.0 | -2000.0", lines)

    def test_a_split_direction_is_reported_as_mixed(self):
        self.write_all()
        self.write(852, sp.POOLED, rows_for(852, sp.POOLED, premium_ms=20.0, contender_ms=3000.0))
        _, lines = sp.score_run(self.run)
        self.assertTrue(lines[0].startswith("verdict: premium TTFT p99 under Pooled2 mixed: lower in 1, higher in 2"), lines[0])

    def test_a_block_whose_two_p99s_are_both_infinite_is_undefined_not_equal(self):
        # Each arm left over 1% of premium requests unserved, so both p99s are infinitely slow and neither is lower.
        # E1 needs higher in 3 of 3 and is contradicted only by a lower block, so this block neither supports nor contradicts it.
        self.write_all()
        for arm in sp.ARMS:
            rows = rows_for(852, arm, contender_ms=3000.0 if arm == sp.POOLED else 5000.0)
            premium = [r for r in rows if r["tenant"] == sp.PREMIUM]
            for r in premium[: len(premium) // 50]:
                r["httpStatus"] = 502
            self.write(852, arm, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)
        self.assertTrue(lines[0].startswith("verdict: premium TTFT p99 under Pooled2 mixed: lower in 0, higher in 2, "
                                            "equal in 0, undefined in 1 of 3 blocks"), lines[0])
        self.assertIn("852 | undefined, both inf | -2000.0", lines)
        self.assertFalse(any(re.search(r"\bnan\b", x) for x in lines), lines)

    def test_one_infinite_p99_is_a_measured_direction(self):
        # An arm that left requests unserved is infinitely slow against one that served them, which is a direction.
        self.write_all()
        rows = rows_for(851, sp.POOLED, premium_ms=80.0, contender_ms=3000.0)
        premium = [r for r in rows if r["tenant"] == sp.PREMIUM]
        for r in premium[: len(premium) // 50]:
            r["httpStatus"] = 502
        self.write(851, sp.POOLED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)
        self.assertTrue(lines[0].startswith("verdict: premium TTFT p99 under Pooled2 higher in 3 of 3 blocks"), lines[0])
        self.assertIn("851 | +inf | -2000.0", lines)

    def test_a_tenant_reaching_another_tenants_card_makes_the_study_incomplete(self):
        # The dedicated arm's whole claim is that the premium tenant never reached the contender's engine.
        self.write_all()
        leak = rows_for(853, sp.DEDICATED, backend=lambda t: "pool-contender/qwen-contender")
        self.write(853, sp.DEDICATED, leak)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("853-Dedicated2: row 0 (premium-1) reached 'pool-contender/qwen-contender'", lines[0])

    def test_the_contender_reaching_the_premium_card_makes_the_study_incomplete(self):
        self.write_all()
        leak = rows_for(852, sp.DEDICATED, backend=lambda t: "pool-premium/qwen-premium")
        self.write(852, sp.DEDICATED, leak)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        first = next(t["index"] for t in TRACES[852][0] if t["tenant"] == sp.CONTENDER)
        self.assertIn(f"852-Dedicated2: row {first} (standard-noisy) reached 'pool-premium/qwen-premium'", lines[0])

    def test_a_pooled_row_on_a_dedicated_engine_makes_the_study_incomplete(self):
        self.write_all()
        self.write(851, sp.POOLED, rows_for(851, sp.POOLED, backend=lambda t: "pool-premium/qwen-premium"))
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("851-Pooled2", lines[0])

    def test_a_misrouted_row_the_engine_failed_is_refused(self):
        # The gateway names its backend before proxying, so an error the engine returned still carries the route taken.
        self.write_all()
        rows = rows_for(853, sp.DEDICATED)
        first = next(r for r in rows if r["tenant"] == sp.PREMIUM)
        first["httpStatus"] = 500
        first["routedBackend"] = "pool-contender/qwen-contender"
        self.write(853, sp.DEDICATED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn(f"853-Dedicated2: row {first['index']} (premium-1) reached 'pool-contender/qwen-contender'", lines[0])

    def test_a_failed_row_with_no_routing_decision_is_not_refused_for_it(self):
        # A request the gateway never answered carries no headers, so there is no route to check.
        self.write_all()
        rows = rows_for(851, sp.POOLED)
        rows[2]["httpStatus"] = 0
        del rows[2]["routedBackend"], rows[2]["routingPolicy"]
        self.write(851, sp.POOLED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)

    def test_a_fallback_whose_second_attempt_failed_is_refused(self):
        # The fallback counter rises only when the later backend answers 2xx or 3xx, so it stays flat here.
        self.write_all()
        rows = rows_for(851, sp.POOLED)
        rows[0]["httpStatus"] = 500
        first = rows[0]["routedBackend"]
        other = next(b for b in ENGINES[sp.POOLED] if b != first)
        routed = {b: sum(1 for r in rows if r["routedBackend"] == b) for b in ENGINES[sp.POOLED]}
        self.write(851, sp.POOLED, rows, reached={first: routed[first] - 1, other: routed[other] + 1}, failed_attempts=1)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn(f"851-Pooled2: {first} saw fewer requests than were routed to it", lines[0])

    def test_a_dedicated_request_that_never_reached_its_only_engine_is_infinitely_slow(self):
        # One candidate per tenant leaves no second attempt to hide, so the failed row is scored, not the cell refused.
        self.write_all()
        rows = rows_for(851, sp.DEDICATED)
        lost = next(r for r in rows if r["tenant"] == sp.PREMIUM)
        lost["httpStatus"] = 502
        b = lost["routedBackend"]
        routed = sum(1 for r in rows if r["routedBackend"] == b)
        self.write(851, sp.DEDICATED, rows, reached={b: routed - 1}, failed_attempts=1)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)
        cell = sp.Cell(self.run, 851, sp.DEDICATED, sp.DEFAULT_DIAGNOSTIC)
        self.assertLess(cell.premium.served, 1.0)

    def test_a_dedicated_engine_short_of_its_answered_rows_is_refused(self):
        # A 200 the engine never saw is not a dial failure, so only failed rows may account for a shortfall.
        self.write_all()
        rows = rows_for(852, sp.DEDICATED)
        b = ENGINES[sp.DEDICATED][0]
        self.write(852, sp.DEDICATED, rows, reached={b: sum(1 for r in rows if r["routedBackend"] == b) - 1},
                   failed_attempts=1)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn(f"852-Dedicated2: {b} saw fewer requests than were routed to it", lines[0])

    def test_a_pooled_request_that_never_reached_its_engine_is_still_refused(self):
        # With two candidates the same shortfall may be a fallback, so the pooled arm stays strict.
        self.write_all()
        rows = rows_for(853, sp.POOLED)
        rows[0]["httpStatus"] = 502
        b = rows[0]["routedBackend"]
        self.write(853, sp.POOLED, rows, reached={b: sum(1 for r in rows if r["routedBackend"] == b) - 1},
                   failed_attempts=1)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn(f"853-Pooled2: {b} saw fewer requests than were routed to it", lines[0])

    def test_two_crossing_fallbacks_that_balance_the_engines_are_refused(self):
        # Each engine loses one routed request and gains the other's, so only the two failed attempts show them.
        self.write_all()
        rows = rows_for(852, sp.POOLED)
        for r in rows[:2]:
            r["httpStatus"] = 500
        self.write(852, sp.POOLED, rows, failed_attempts=2)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("852-Pooled2: 2 failed attempt(s) with 0 rows naming no backend", lines[0])

    def test_one_failed_attempt_beside_a_row_that_names_no_backend_is_refused(self):
        # The unnamed row's request may have reached the engine the fallback left short, so the counts would balance.
        self.write_all()
        rows = rows_for(853, sp.POOLED)
        rows[3]["httpStatus"] = 0
        del rows[3]["routedBackend"], rows[3]["routingPolicy"]
        self.write(853, sp.POOLED, rows, failed_attempts=1)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("853-Pooled2: 1 failed attempt(s) with 1 rows naming no backend", lines[0])

    def test_one_failed_attempt_that_every_engine_count_accounts_for_is_accepted(self):
        # With no unnamed row a single fallback would leave its first choice short, so exact counts exclude one.
        self.write_all()
        rows = rows_for(851, sp.DEDICATED)
        rows[5]["httpStatus"] = 502
        self.write(851, sp.DEDICATED, rows, failed_attempts=1)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)

    def test_a_row_that_names_no_backend_may_have_reached_one_engine(self):
        self.write_all()
        rows = rows_for(852, sp.DEDICATED)
        rows[1]["httpStatus"] = 0
        del rows[1]["routedBackend"], rows[1]["routingPolicy"]
        b = ENGINES[sp.DEDICATED][0]
        self.write(852, sp.DEDICATED, rows, reached={b: sum(1 for r in rows if r.get("routedBackend") == b) + 1})
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)

    def test_requests_no_row_accounts_for_are_refused(self):
        self.write_all()
        rows = rows_for(853, sp.DEDICATED)
        b = ENGINES[sp.DEDICATED][1]
        self.write(853, sp.DEDICATED, rows, reached={b: sum(1 for r in rows if r.get("routedBackend") == b) + 1})
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("853-Dedicated2: the engines saw 1 requests beyond the routed rows", lines[0])

    def test_an_attempt_counter_that_cannot_be_read_is_refused(self):
        for drop, want in (("metrics-engine-2-after.prom", "has no http_requests_total series"),
                           ("metrics-gateway-after.prom", "No such file or directory")):
            self.write_all()
            if drop.startswith("metrics-engine"):
                self.write(852, sp.POOLED, rows_for(852, sp.POOLED), drop=(drop,))
            else:
                os.remove(os.path.join(self.run, "cells", f"852-{sp.POOLED}", drop))
            code, lines = sp.score_run(self.run)
            self.assertEqual(code, 2, drop)
            self.assertIn("852-Pooled2: the attempt counters cannot be read", lines[0])
            self.assertIn(want, lines[0])

    def test_a_row_routed_under_another_policy_is_refused(self):
        self.write_all()
        rows = rows_for(852, sp.POOLED)
        rows[5]["routingPolicy"] = "PrefixAffinity"
        self.write(852, sp.POOLED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("row 5 was routed under 'PrefixAffinity'", lines[0])

    def test_a_missing_row_or_a_foreign_stamp_is_refused(self):
        self.write_all()
        self.write(851, sp.DEDICATED, rows_for(851, sp.DEDICATED)[1:])
        rows = rows_for(852, sp.DEDICATED)
        rows[0]["study"] = "gpu-hours-saved-2026-12-12"
        self.write(852, sp.DEDICATED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("851-Dedicated2: the rows are not one per trace request", lines[0])
        self.assertIn("852-Dedicated2: row 0 is stamped gpu-hours-saved-2026-12-12/Dedicated2", lines[0])

    def test_a_premium_request_not_served_is_infinitely_slow_not_dropped(self):
        # A completed-only p99 would fall when slow requests fail; this one cannot.
        self.write_all()
        rows = rows_for(853, sp.POOLED)
        premium = [r for r in rows if r["tenant"] == sp.PREMIUM]
        for r in premium[: len(premium) // 50]:
            r["httpStatus"] = 502
        self.write(853, sp.POOLED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 0, lines)
        row = [x for x in lines if x.startswith("853 | Pooled2 |")][0]
        self.assertTrue(row.startswith("853 | Pooled2 | inf |"), row)

    def test_a_row_dispatched_over_50_ms_late_is_refused(self):
        self.write_all()
        rows = rows_for(851, sp.POOLED)
        rows[7]["sendUnixNanos"] = rows[7]["replayOriginUnixNanos"] + rows[7]["scheduledOffsetMs"] * 1_000_000 + 50_000_001
        self.write(851, sp.POOLED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("851-Pooled2: row 7 was dispatched 50.0 ms after its scheduled instant", lines[0])

    def test_a_row_whose_scheduled_offset_is_not_the_traces_is_refused(self):
        # Shifting the offset and the send together keeps the dispatch on time and moves only the measured latency.
        self.write_all()
        rows = rows_for(852, sp.DEDICATED)
        rows[4]["scheduledOffsetMs"] += 30
        rows[4]["sendUnixNanos"] += 30_000_000
        self.write(852, sp.DEDICATED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("852-Dedicated2: row 4 is scheduled at", lines[0])

    def test_a_row_without_its_replay_timing_is_refused(self):
        self.write_all()
        rows = rows_for(852, sp.POOLED)
        del rows[3]["returnedUnixNanos"]
        self.write(852, sp.POOLED, rows)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("852-Pooled2: row 3 lacks its replay timing", lines[0])

    def test_samples_that_stop_before_the_replay_ends_are_refused(self):
        # Adjacent samples alone would pass; the last return is an edge the samples must reach within 15 s.
        self.write_all()
        rows = rows_for(853, sp.DEDICATED)
        early = [dict(t=ORIGIN + i * 5_000_000_000, engine1Restarts="0", engine2Restarts="0", gatewayRestarts="0", **UIDS)
                 for i in range(4)]
        self.write(853, sp.DEDICATED, rows, samples=early)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertRegex(lines[0], r"853-Dedicated2: a [0-9.]+ s gap between samples during the replay")

    def test_samples_that_start_late_are_refused(self):
        self.write_all()
        rows = rows_for(851, sp.DEDICATED)
        end = max(r["returnedUnixNanos"] for r in rows)
        late = [dict(t=t, engine1Restarts="0", engine2Restarts="0", gatewayRestarts="0", **UIDS)
                for t in range(ORIGIN + 20_000_000_000, end + 5_000_000_000, 5_000_000_000)]
        self.write(851, sp.DEDICATED, rows, samples=late)
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("851-Dedicated2: a 20.0 s gap between samples during the replay", lines[0])

    def test_a_replaced_or_restarted_pod_is_refused(self):
        self.write_all()
        for seed, arm, change, want in ((852, sp.DEDICATED, {"engine2UID": "other"}, "the engine2 Pod at"),
                                        (853, sp.POOLED, {"gatewayRestarts": "1"}, "the gateway Pod had restarted")):
            rows = rows_for(seed, arm)
            end = max(r["returnedUnixNanos"] for r in rows)
            samples = [dict(t=t, engine1Restarts="0", engine2Restarts="0", gatewayRestarts="0", **UIDS)
                       for t in range(ORIGIN, end + 5_000_000_000, 5_000_000_000)]
            samples[3].update(change)
            self.write(seed, arm, rows, samples=samples)
            code, lines = sp.score_run(self.run)
            self.assertEqual(code, 2)
            self.assertIn(f"{seed}-{arm}: {want}", lines[0])
            self.write_all()

    def test_a_cell_the_runner_failed_is_refused_even_with_every_row(self):
        self.write_all()
        self.write(853, sp.POOLED, rows_for(853, sp.POOLED), outcome="failed: identity changed")
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("853-Pooled2: the runner recorded outcome 'failed: identity changed'", lines[0])

    def test_the_runners_own_check_does_not_require_the_mark_it_has_not_yet_written(self):
        self.write_all()
        self.write(852, sp.POOLED, rows_for(852, sp.POOLED), outcome="running")
        sp.Cell(self.run, 852, sp.POOLED, sp.DEFAULT_DIAGNOSTIC, require_complete=False)
        with self.assertRaises(sp.Unscorable):
            sp.Cell(self.run, 852, sp.POOLED, sp.DEFAULT_DIAGNOSTIC)

    def test_a_stopped_run_is_incomplete_whatever_rows_exist(self):
        self.write_all()
        with open(os.path.join(self.run, "STOPPED"), "w") as f:
            f.write("the product's identity changed after cell 853-Pooled2\n")
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("the runner stopped: the product's identity changed after cell 853-Pooled2", lines[0])

    def test_another_study_id_is_refused(self):
        self.write_all()
        with open(os.path.join(self.run, "study-id.txt"), "w") as f:
            f.write("gpu-hours-saved-2026-12-12\n")
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("does not name pooled-vs-dedicated-2026-12-12", lines[0])


class EmbeddedProgramsTest(unittest.TestCase):
    def test_every_python_program_the_runner_embeds_compiles(self):
        # The shell passes each single-quoted program unchanged, so one that does not compile fails only on the cluster.
        here = os.path.dirname(os.path.abspath(__file__))
        for name in ("run.sh", "rehearse-kind.sh"):
            with open(os.path.join(here, name)) as f:
                text = f.read()
            programs = re.findall(r"python3(?: -I)? -c '(.*?)'", text, re.S)
            programs += re.findall(r"<<'PY'\n(.*?)\nPY\n", text, re.S)
            self.assertTrue(programs, name)
            for p in programs:
                compile(p, name, "exec")

    def test_the_pool_phase_finds_every_other_policy_for_its_tenants(self):
        # The phase deletes prefix-study-premium first, so any name this finds afterwards is one it refuses to start on.
        # hack/test/check-gpucase-pool-phase.sh drives the deletion and the refusal.
        import subprocess
        here = os.path.dirname(os.path.abspath(__file__))
        with open(os.path.join(here, "..", "gpu-case", "run.sh")) as f:
            text = f.read()
        program = re.search(r'foreign="\$\((?:CALL_END=\$hand_end )?k get gpuquotapolicy -o json[^|]*\| python3 -c \'(.*?)\'\)"', text, re.S).group(1)
        items = [{"metadata": {"name": n}, "spec": {"tenant": t}} for n, t in (
            ("prefix-study-premium", "premium-1"), ("pool-premium-1", "premium-1"), ("pool-standard-noisy", "standard-noisy"),
            ("other-team", "team-b"), ("old-noisy", "standard-noisy"), ("pool-experiment", "premium-1"))]
        out = subprocess.run([sys.executable, "-c", program], input=json.dumps({"items": items}),
                             capture_output=True, text=True, check=True).stdout.splitlines()
        self.assertEqual(out, ["prefix-study-premium premium-1", "old-noisy standard-noisy", "pool-experiment premium-1"])

    def test_the_fallback_read_refuses_a_file_that_is_not_the_gateways(self):
        import subprocess
        here = os.path.dirname(os.path.abspath(__file__))
        with open(os.path.join(here, "run.sh")) as f:
            text = f.read()
        program = re.search(r"fallbacks\(\) \{\n  python3 -c '(.*?)'", text, re.S).group(1)
        d = tempfile.mkdtemp()
        try:
            cases = {"engine.prom": ("vllm:num_requests_running 0\n", None),
                     "none.prom": ("gpuaas_gateway_requests_total{tenant=\"a\"} 4\n", "0"),
                     "two.prom": ('gpuaas_gateway_backend_fallbacks_total{tenant="a",model="m"} 2\n'
                                  'gpuaas_gateway_backend_fallbacks_total{tenant="b",model="m"} 1\n', "3.0")}
            for name, (body, want) in cases.items():
                path = os.path.join(d, name)
                with open(path, "w") as f:
                    f.write(body)
                r = subprocess.run([sys.executable, "-c", program, path], capture_output=True, text=True)
                if want is None:
                    self.assertNotEqual(r.returncode, 0, name)
                else:
                    self.assertEqual((r.returncode, r.stdout.strip()), (0, want), name)
        finally:
            shutil.rmtree(d)

    def test_the_collector_requests_the_cpu_the_purchase_gate_checked(self):
        # The session's P4 gate reads COLLECTOR_CPU_M before buying GPUs; a larger request here would leave it Pending.
        here = os.path.dirname(os.path.abspath(__file__))
        with open(os.path.join(here, "run.sh")) as f:
            text = f.read()
        self.assertIn('. "$REPO/hack/eks-serve/prefix-route-study/collector.env"', text)
        self.assertEqual(re.findall(r"requests: \{cpu: ([^,]+),", text), ['"${COLLECTOR_CPU_M}m"'])


if __name__ == "__main__":
    unittest.main()
