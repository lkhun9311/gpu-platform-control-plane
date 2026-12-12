#!/usr/bin/env python3
"""Tests of the pooled-against-dedicated scorer on rows built from the frozen traces, with no cluster.

  python3 -m unittest hack/eks-serve/pool-study/test_score_pool.py
"""
import json
import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score_pool as sp  # noqa: E402

TRACES = {s: sp.frozen_trace(sp.DEFAULT_DIAGNOSTIC, s) for s in sp.SEEDS}
ORIGIN = 1_000_000_000_000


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

    def write(self, seed, arm, rows):
        d = os.path.join(self.run, "cells", f"{seed}-{arm}")
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, "raw.jsonl"), "w") as f:
            for r in rows:
                f.write(json.dumps(r) + "\n")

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

    def test_another_study_id_is_refused(self):
        self.write_all()
        with open(os.path.join(self.run, "study-id.txt"), "w") as f:
            f.write("gpu-hours-saved-2026-12-12\n")
        code, lines = sp.score_run(self.run)
        self.assertEqual(code, 2)
        self.assertIn("does not name pooled-vs-dedicated-2026-12-12", lines[0])


if __name__ == "__main__":
    unittest.main()
