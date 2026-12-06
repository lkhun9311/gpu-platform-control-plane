"""Offline checks for the #719 P/D kit: the rules' registered examples, the cell figures, and the gate's four words.

  python -I experiments/pd-719/test/test_kit.py        (needs aiohttp only for the e2e script, not here)
Each check names what it guards; experiments/pd-719/test/rehearse.sh runs the whole kit against fake engines with faults.
"""

import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "kit"))

import analysis as A  # noqa: E402
import workloads as W  # noqa: E402


def row(i, offset, ttft=0.2, gap=0.03, n=256, status=200, done=True, kind=None, sent=100.0, prompt=4096):
    r = {"rid": f"r{i}", "population": "eval" if offset >= 10 else "warmup", "offset": offset, "sent_abs": sent + offset,
         "sched_abs": sent + offset, "lag_s": 0.0, "status": status, "done": done, "error": kind, "error_kind": kind,
         "first_frame_t": sent + offset + ttft, "last_frame_t": sent + offset + ttft + 0.02 * (n - 1),
         "worst_gap_s": gap, "usage": {"prompt_tokens": prompt, "completion_tokens": n}, "end_abs": sent + offset + 6,
         "finish_reason": "length"}
    if kind == "unsent":
        r.update(sent_abs=None, status=None, done=False, first_frame_t=None, usage=None)
    return r


def cell(rows, mode="agg", window=120.0):
    return {"rows": rows, "window_s": window, "warmup_s": 10.0, "origin_abs": 100.0, "gpus": 2, "mode": mode,
            "drain_ok": True, "deltas": {}, "proxy": []}


class RatioRule(unittest.TestCase):
    """The examples the design registers for the ratio rule, and each of its branches."""

    def test_registered_examples(self):
        self.assertEqual(A.ratio_word([0.60, 0.95, 1.05], True, ("W", "L")), "INSUFFICIENT EVIDENCE")
        self.assertEqual(A.ratio_word([1.50, 0.65, 1.00], False, ("W", "L")), "DIRECTIONS DISAGREE")

    def test_branches(self):
        self.assertEqual(A.ratio_word([0.7, 0.75, 1.0], True, ("W", "L")), "W")
        self.assertEqual(A.ratio_word([1.3, 1.4, 1.0], True, ("W", "L")), "L")
        self.assertEqual(A.ratio_word([0.9, 1.1, 1.0], True, ("W", "L")), "WITHIN THE BAND")
        self.assertEqual(A.ratio_word([0.7, 0.7, 1.3], True, ("W", "L")), "DIRECTIONS DISAGREE")
        self.assertEqual(A.ratio_word([0.7, None, None], True, ("W", "L")), "NOT COMPARABLE")
        self.assertEqual(A.ratio_word([1.2, 1.15, None], False, ("W", "L")), "W")


class R4(unittest.TestCase):
    def test_outcomes(self):
        up = [(1, True), (2, True), (3, True)]
        two = [(1, True), (2, True), (3, False)]
        one = [(1, True), (2, False), (3, False)]
        none = [(1, False), (2, False), (3, False)]
        self.assertEqual(A.r4_seed(two, one), "higher")
        self.assertEqual(A.r4_seed(one, two), "lower")
        self.assertEqual(A.r4_seed(up, up), "NOT DECIDED")
        self.assertEqual(A.r4_seed(none, none), "NOT DECIDED")
        self.assertEqual(A.r4_seed([(1, True), (2, False), (3, True)], one), "NON-MONOTONE")
        self.assertEqual(A.r4(["higher", "higher", "NOT DECIDED"]), "PD HIGHER")
        self.assertEqual(A.r4(["higher", "lower", "equal"]), "NOT DECIDED")
        # A missing or invalid cell makes the seed ineligible; it is never counted as P/D failing that rate.
        self.assertEqual(A.r4_seed([(1, True), (2, None), (3, False)], one), "INELIGIBLE")
        self.assertEqual(A.r4(["INELIGIBLE", "INELIGIBLE", "lower"]), "NOT DECIDED")

    def test_knee_needs_a_valid_failing_rung(self):
        ok = {"stable": True, "valid": True}
        self.assertEqual(A.knee([dict(ok, rate=1), dict(ok, rate=2), {"rate": 3, "stable": False, "valid": True}]), (2, 3))
        self.assertIsNone(A.knee([dict(ok, rate=1), {"rate": 2, "stable": True, "valid": False}]))
        self.assertIsNone(A.knee([dict(ok, rate=1), dict(ok, rate=2)]))
        self.assertIsNone(A.knee([{"rate": 1, "stable": False, "valid": True}]))

    def test_r2(self):
        self.assertEqual(A.r2([0.06, 0.07, 0.01]), "P/D ADDS 50 MS OR MORE AT IDLE")
        self.assertEqual(A.r2([0.01, 0.02, 0.09]), "P/D ADDS LESS THAN 50 MS AT IDLE")
        self.assertEqual(A.r2([0.01, None, 0.09]), "INSUFFICIENT EVIDENCE")


class CellFigures(unittest.TestCase):
    def rows(self, n=200, **kw):
        return [row(i, 10 + i * 0.6, **kw) for i in range(n)]

    def test_stable_and_valid(self):
        s = A.summarize_cell(cell(self.rows()), slo={"ttft_s": 0.5, "tpot_s": 0.05}, price_per_h=3.34)
        self.assertTrue(s["stable"], s)
        self.assertTrue(s["valid"], s)
        self.assertEqual(s["completed"], 200)
        self.assertAlmostEqual(s["goodput"], 200 / 120.0)

    def test_unsent_makes_the_cell_invalid_and_unstable(self):
        rs = self.rows()
        rs[-1] = row(199, rs[-1]["offset"], kind="unsent")
        s = A.summarize_cell(cell(rs))
        self.assertFalse(s["valid"])
        self.assertFalse(s["stable"])
        self.assertEqual(s["unsent"], 1)

    def test_contract_break_is_invalid(self):
        rs = self.rows()
        rs[5]["usage"]["completion_tokens"] = 255
        s = A.summarize_cell(cell(rs))
        self.assertEqual(s["contract_broken"], 1)
        self.assertFalse(s["valid"])

    def test_p99_needs_100_completed(self):
        s = A.summarize_cell(cell(self.rows(n=99)))
        self.assertIsNone(s["ttft_p99"])
        self.assertFalse(s["stable"])

    def test_s3_is_the_contracts_formula(self):
        # 100 ms in the first third and just under 300 ms in the last passes 2 x 100 + 100, as the design says S3 allows.
        rs = [row(i, 10 + i * 0.6, ttft=0.1 if i < 67 else 0.299) for i in range(200)]
        self.assertTrue(A.summarize_cell(cell(rs))["S3"])
        rs = [row(i, 10 + i * 0.6, ttft=0.1 if i < 67 else 0.31) for i in range(200)]
        self.assertFalse(A.summarize_cell(cell(rs))["S3"])

    def test_cost_charges_the_drain(self):
        rs = self.rows()
        for r in rs:
            r["end_abs"] = 100 + 10 + 120 + 20
        s = A.summarize_cell(cell(rs), price_per_h=3.34)
        self.assertAlmostEqual(s["cost_time_s"], 140.0)
        tokens = 200 * 256
        self.assertAlmostEqual(s["cost_node_per_1m"], (3.34 + 0.0683) * 140 / 3600 / tokens * 1e6)
        self.assertAlmostEqual(s["cost_share_per_1m"], s["cost_node_per_1m"] / 2)

    def test_finish_reason_is_part_of_the_contract(self):
        rs = self.rows()
        rs[7]["finish_reason"] = "stop"
        s = A.summarize_cell(cell(rs))
        self.assertEqual(s["contract_broken"], 1)
        self.assertFalse(s["valid"])

    def test_a_completed_row_without_frames_is_counted_not_crashed(self):
        rs = self.rows()
        rs[9]["first_frame_t"] = None
        s = A.summarize_cell(cell(rs))
        self.assertFalse(s["valid"])
        self.assertIn("no content frame", " ".join(s["invalid_because"]))

    def test_timeout_bound_is_reported_apart(self):
        rs = self.rows()
        rs[3].update(status=200, done=False, error="t", error_kind="timeout", timeout_abs=rs[3]["last_frame_t"] + 4.0)
        s = A.summarize_cell(cell(rs))
        self.assertEqual(s["timeout_gap_lower_bounds"], [4.0])
        self.assertEqual(s["completed"], 199)


class Gate(unittest.TestCase):
    def facts(self, ext=8 * 4096, loc=0, count=8, nbytes=8 * 4096 * 36864, nixl=True, failed=0):
        h = {"count": count, "sum": 0.4, "buckets": [(0.1, count), (float("inf"), count)]} if nixl else None
        hb = {"count": count, "sum": nbytes, "buckets": []} if nixl else None
        return {"consumer-gpu1": {"hists": {"vllm:nixl_xfer_time_seconds": h, "vllm:nixl_bytes_transferred": hb},
                                  "by_source_external": ext if nixl else None, "by_source_local": loc if nixl else None,
                                  "nixl_failed": failed}}

    def rows(self, ids):
        return [{"rid": f"gate-{i}", "status": 200, "token_ids": ids[i]} for i in range(8)]

    def test_words(self):
        ref = {f"gate-{i}": list(range(i, i + 16)) for i in range(8)}
        good = [ref[f"gate-{i}"] for i in range(8)]
        self.assertEqual(A.gate_word(self.rows(good), ref, self.facts(), "p", 8)[0], "PASSED")
        bad = [list(range(16))] * 8
        self.assertEqual(A.gate_word(self.rows(bad), ref, self.facts(), "p", 8)[0], "OUTPUT MISMATCH")
        self.assertEqual(A.gate_word(self.rows(good), ref, self.facts(nixl=False), "p", 8)[0], "NOT CONFIRMABLE")
        self.assertEqual(A.gate_word(self.rows(good), ref, self.facts(ext=0, loc=8 * 4096), "p", 8)[0],
                         "REMOTE TRANSFER FAILED")
        self.assertEqual(A.gate_word(self.rows(good), ref, self.facts(failed=1), "p", 8)[0], "REMOTE TRANSFER FAILED")
        # vLLM creates the NIXL histograms at start, so a present series with no observation is unconfirmed, not failed.
        self.assertEqual(A.gate_word(self.rows(good), ref, self.facts(count=0, nbytes=0), "p", 8)[0], "NOT CONFIRMABLE")
        # External attribution of one prompt out of eight does not confirm the remote path for the gate.
        self.assertEqual(A.gate_word(self.rows(good), ref, self.facts(ext=4096), "p", 8)[0], "NOT CONFIRMABLE")
        rows = self.rows(good)
        rows[0].update(status=502, error_kind="no_kv_params", error="no KV parameters")
        self.assertEqual(A.gate_word(rows, ref, self.facts(), "p", 8)[0], "REMOTE TRANSFER FAILED")

    def test_one_prompt_wrong_through_every_producer_fails_the_group(self):
        f = {"mismatched": ["gate-3"]}
        self.assertEqual(A.gate_group([("PASSED", f), ("PASSED", f), ("PASSED", f)]), "OUTPUT MISMATCH")
        self.assertEqual(A.gate_group([("PASSED", f), ("PASSED", {"mismatched": []})]), "PASSED")


class Json(unittest.TestCase):
    def test_infinite_values_are_spelled(self):
        import json
        import metrics as M
        d = M.jsonable({"a": float("inf"), "b": [1.0, float("-inf")], "c": {"d": 2}})
        self.assertEqual(json.loads(json.dumps(d, allow_nan=False)), {"a": "+Inf", "b": [1.0, "-Inf"], "c": {"d": 2}})


class Score(unittest.TestCase):
    def test_a_session_whose_evidence_did_not_return_is_refused(self):
        import json
        import tempfile
        import score as S
        reg = {"slo": {"ttft_s": 1.0}}
        with tempfile.TemporaryDirectory() as root:
            results = os.path.join(root, "run", "results")
            os.makedirs(os.path.join(results, "cells"))
            with open(os.path.join(results, "main.json"), "w") as f:
                json.dump({"seed": 1, "registration": reg}, f)
            with open(os.path.join(root, "outcome.txt"), "w") as f:
                f.write("evidence=partial\ntermination=confirmed\n")
            with self.assertRaises(SystemExit):
                S.load_runs(reg, [results])
            with open(os.path.join(root, "outcome.txt"), "w") as f:
                f.write("evidence=returned\ntermination=confirmed\n")
            self.assertEqual(list(S.load_runs(reg, [results])), [1])


class Sender(unittest.TestCase):
    def serve(self, handler):
        import http.server
        import threading
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.shutdown)
        return srv.server_address[1]

    def test_a_response_that_ends_past_the_deadline_is_a_timeout(self):
        import http.server
        import time
        import sender

        class Trickle(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                body = b'{"choices": [{"finish_reason": "length"}], "usage": {}}'
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                # Each byte arrives inside the socket timeout, and the whole body arrives after the deadline.
                for b in body:
                    self.wfile.write(bytes([b]))
                    self.wfile.flush()
                    time.sleep(0.03)

            def log_message(self, *a):
                pass

        pool = sender.Pool("127.0.0.1", self.serve(Trickle), 1, 0.5)
        row = sender.one(pool, {"rid": "r", "prompt": [1], "max_tokens": 1}, time.time(), b"{}", stream=False)
        self.assertEqual(row["error_kind"], "timeout")
        self.assertFalse(row["done"])

    def test_a_connection_that_cannot_open_is_a_row_not_a_dead_worker(self):
        import socket
        import time
        import sender
        s = socket.socket()
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
        s.close()
        pool = sender.Pool("127.0.0.1", port, 0, 0.5)
        row = sender.one(pool, {"rid": "r", "prompt": [1], "max_tokens": 1}, time.time(), b"{}", stream=False)
        self.assertEqual(row["error_kind"], "transport")


class Workloads(unittest.TestCase):
    def test_window_rule_and_hash(self):
        self.assertEqual(W.window_s(0.75), 200.0)
        self.assertEqual(W.window_s(2.0), 120.0)
        a, b = W.cell(1.0, 1, "W2A"), W.cell(1.0, 1, "W2A")
        self.assertEqual(a["schedule_hash"], b["schedule_hash"])
        self.assertNotEqual(a["schedule_hash"], W.cell(1.0, 2, "W2A")["schedule_hash"])
        self.assertTrue(all(len(q["prompt"]) == 4096 for q in a["requests"][:3]))
        self.assertEqual(W.ladder(0.75, 5), [0.75, 1.125, 1.688, 2.531, 3.797])


if __name__ == "__main__":
    unittest.main()
