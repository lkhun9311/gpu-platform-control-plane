"""Tests for score.py: a fixture run that passes, and one change per gate that must turn it.

Each fixture is written as hack/otel-load-kind.sh writes a BLOCKS run, from the registered contract's settings.
A rule that never fails passes every test that only asks it to stay quiet, so every gate has a case that breaks it.
"""

import json
import os
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
CONTRACT = json.load(open(os.path.join(HERE, "contract.json")))
REDUCED = json.load(open(os.path.join(HERE, "contract-reduced.json")))
OPS = CONTRACT["trace"]["operations"]
NS = score.NS
# The client Pod's uptime and the host clock at the first block's start; each block is 1000 s after the last.
UP0_CS = 100_000
HOST0 = 1_800_000_000 * NS


def build(out, mutate=None, contract=CONTRACT):
    """Writes a passing BLOCKS run into out; mutate(state) may change the state before it is written."""
    run = contract["run"]
    kinds = run["blocks"].split()
    rate, block_s = run["pace_rps"], run["block_s"]
    st = {"kinds": kinds, "rows": [], "blocks": [], "settings": dict(run), "verdict": None, "jaeger_restarts": "0"}
    per = rate * block_s
    for b, kind in enumerate(kinds):
        host_b = HOST0 + b * 1000 * NS
        up_b = UP0_CS + b * 100_000
        blk = {"kind": kind, "t0": up_b + 100, "clock": (host_b - 2_000_000, up_b / 100, host_b + 2_000_000),
               "stamps": [("launch", host_b)], "start": {"ended": 1000.0 * b * 10, "exported": 1000.0 * b * 10, "export_error": 0.0},
               "settled": True}
        blk["end"] = dict(blk["start"])
        blk["end"]["ended"] += per * 9
        blk["end"]["exported"] += per * 9
        if kind != "control":
            # Fault at 30 s from t0 on the host clock (t0 is 1 s after launch), gone 2 s later, restored at 120 s,
            # ready 8 s after that.
            fs = host_b + 31 * NS
            blk["stamps"] += [("old_uids", "u-%d-old" % b), ("follow_attached", fs - NS), ("fault_start", fs),
                              ("collector_gone", fs + 2 * NS),
                              ("restore_start", fs + 90 * NS), ("ready", fs + 98 * NS), ("new_uids", "u-%d-new" % b)]
            if kind == "abrupt":
                blk["stamps"].append(("sigkilled", fs + NS))
            blk["old_log"] = "Timestamp: 2026-12-12 14:30:29.459836775 +0000 UTC\n"
            if kind == "graceful":
                blk["old_log"] += ("2026-12-12T14:30:32.203Z\tinfo\totelcol@v0.140.0/collector.go:363\t"
                                   "Received signal from OS\n"
                                   "2026-12-12T14:30:32.204Z\tinfo\tservice@v0.140.0/service.go:275\t"
                                   "Shutdown complete.\n")
            # 300 traces inside the window lose all their spans: 200 errored, 100 dropped in the queue.
            blk["end"]["exported"] -= 2700
            blk["end"]["export_error"] += 1800
            blk["lost"] = range(int(40 * rate), int(40 * rate) + 300)
        st["blocks"].append(blk)
        for j in range(per):
            idx = b * per + j
            off = j * 100 // rate
            lost = kind != "control" and j in blk["lost"]
            st["rows"].append({"idx": idx, "tid": "%032x" % idx, "block": b, "off": off,
                               "time": (blk["t0"] + off + 1, blk["t0"] + off + 5), "answered": True,
                               "ops": [] if lost else list(OPS)})
    if mutate:
        mutate(st)
    write(out, st)


def write(out, st):
    os.makedirs(os.path.join(out, "client-raw", "out"))
    s = st["settings"]
    with open(os.path.join(out, "blocks.txt"), "w") as f:
        for k in ("blocks", "pace_rps", "block_s", "fault_at_s", "fault_hold_s", "settle_s", "concurrency", "target",
                  "engine", "max_tokens"):
            f.write("%s=%s\n" % (k, s[k]))
    with open(os.path.join(out, "plan.tsv"), "w") as plan, open(os.path.join(out, "requests.jsonl"), "w") as req, \
            open(os.path.join(out, "traces.jsonl"), "w") as tr, \
            open(os.path.join(out, "client-raw", "out", "time.0"), "w") as tm:
        for r in st["rows"]:
            plan.write("\t".join([str(r["idx"]), r["tid"], "0" * 16, "otel-a", "model-otel-a", "rid-%d" % r["idx"], "4",
                                  str(r["off"]), str(r["block"])]) + "\n")
            req.write(json.dumps({"idx": r["idx"], "status": 200 if r["answered"] else 503, "done": r["answered"],
                                  "prompt_tokens": 1 if r["answered"] else None, "completion_tokens": 16}) + "\n")
            tr.write(json.dumps({"trace_id": r["tid"], "operations": sorted(r["ops"])}) + "\n")
            if r["time"]:
                tm.write("%d %d %d\n" % (r["idx"], r["time"][0], r["time"][1]))
    for b, blk in enumerate(st["blocks"]):
        d = os.path.join(out, "blocks", str(b))
        os.makedirs(d)
        open(os.path.join(out, "client-raw", "out", "t0.%d" % b), "w").write("%d\n" % blk["t0"])
        h1, u, h2 = blk["clock"]
        open(os.path.join(d, "clock-before.txt"), "w").write("%d %.2f %d\n" % (h1, u, h2))
        if blk.get("old_log") is not None:
            open(os.path.join(d, "collector-old.log"), "w").write(blk["old_log"])
        with open(os.path.join(d, "fault.tsv"), "w") as f:
            for name, v in blk["stamps"]:
                f.write("%s %s\n" % (name, v))
            if blk["settled"]:
                f.write("settled 1\n")
        with open(os.path.join(d, "pods.tsv"), "w") as f:
            for label in ("start", "settled"):
                for name in ("gateway", "jaeger"):
                    f.write("%s %s %s\n" % (label, name, blk.get("pods", {}).get((label, name), name + "-uid")))
        for label in ("start", "settled"):
            vals = blk["start"] if label == "start" else blk["end"]
            if vals is None:
                continue
            with open(os.path.join(d, "gateway-metrics.%s.txt" % label), "w") as f:
                for stage, v in vals.items():
                    f.write('gpuaas_gateway_trace_spans_total{stage="%s"} %s\n' % (stage, v))
    v = st["verdict"] or {"checks": {
        "client_vs_ledger": {"client": {"a": [1, 2, 3]}, "ledger": {"a": [1, 2, 3]}, "requests_that_differ": 0},
        "otlp_vs_ledger": {"otlp": {"x": 1}, "ledger": {"x": 1}, "overflow": False, "gateway_instances": ["g"],
                           "latest_export_unix_ns": 2, "ledger_settled_unix_ns": 1},
        "gateway": {"restarts": "0"},
        "ledger": {"load_ids_without_a_row": 0, "load_ids_with_more_than_one_row": 0}}}
    json.dump(v, open(os.path.join(out, "verdict.json"), "w"))
    open(os.path.join(out, "jaeger-restarts.txt"), "w").write(st["jaeger_restarts"] + "\n")


class ScoreTest(unittest.TestCase):
    def run_case(self, mutate=None, fixture_contract=CONTRACT, score_contract=CONTRACT):
        out = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, out)
        build(out, mutate, fixture_contract)
        return score.score(out, score_contract)

    def assertFlagged(self, v, verdict, needle):
        self.assertEqual(v["verdict"], verdict, v["invalid"] + v["fail"] + v["notes"])
        self.assertTrue(any(needle in r for r in v["invalid"] + v["fail"] + v["notes"]),
                        "no reason names %r: %s" % (needle, v["invalid"] + v["fail"] + v["notes"]))

    def test_the_fixture_passes(self):
        v = self.run_case()
        self.assertEqual(v["verdict"], "PASS", v["invalid"] + v["fail"])
        fault = [b for b in v["blocks"] if b["kind"] != "control"]
        self.assertTrue(all(b["spans_missing"] == 2700 and b["gateway_spans"]["inferred_drop"] == 900 for b in fault))
        self.assertTrue(all(b["spans_missing_not_covered_by_gateway_counters"] == 0 for b in fault))

    def test_reduced_contract_changes_only_the_registered_reduction(self):
        full = json.loads(json.dumps(CONTRACT))
        reduced = json.loads(json.dumps(REDUCED))
        self.assertEqual(reduced["contract"], full["contract"] + "-reduced")
        self.assertEqual(reduced["run"]["blocks"], "control graceful abrupt")
        reduced["contract"] = full["contract"]
        reduced["run"]["blocks"] = full["run"]["blocks"]
        self.assertEqual(reduced, full)

    def test_three_blocks_pass_only_the_reduced_registration(self):
        reduced = self.run_case(fixture_contract=REDUCED, score_contract=REDUCED)
        self.assertEqual(reduced["verdict"], "PASS", reduced["invalid"] + reduced["fail"])
        full = self.run_case(fixture_contract=REDUCED, score_contract=CONTRACT)
        self.assertEqual(full["verdict"], "REHEARSAL-PASS")
        self.assertTrue(any("not the registered cell" in note for note in full["notes"]))

    def test_a1_a_control_span_missing_fails(self):
        def m(st):
            st["rows"][5]["ops"] = OPS[:-1]
        self.assertFlagged(self.run_case(m), "FAIL", "A1 block 0")

    def test_a1_a_control_drop_on_the_counters_fails(self):
        def m(st):
            st["blocks"][0]["end"]["exported"] -= 3
        self.assertFlagged(self.run_case(m), "FAIL", "A1 block 0")

    def test_a2_the_same_collector_pod_fails(self):
        def m(st):
            st["blocks"][1]["stamps"] = [(n, "u-1-old" if n == "new_uids" else v) for n, v in st["blocks"][1]["stamps"]]
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 1")

    def test_a2_an_abrupt_block_without_sigkill_fails(self):
        def m(st):
            st["blocks"][2]["stamps"] = [s for s in st["blocks"][2]["stamps"] if s[0] != "sigkilled"]
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 2 (abrupt)")

    def test_a2_an_abrupt_block_without_follow_attached_fails(self):
        def m(st):
            st["blocks"][2]["stamps"] = [s for s in st["blocks"][2]["stamps"] if s[0] != "follow_attached"]
        v = self.run_case(m)
        message = ("A2 block 2 (abrupt): the log follower had not attached before the fault, "
                   "so the log may be a later container's")
        self.assertEqual(v["verdict"], "FAIL", v["invalid"] + v["fail"] + v["notes"])
        self.assertIn(message, v["fail"])

    def test_a2_an_abrupt_block_with_follow_unattached_fails(self):
        def m(st):
            st["blocks"][2]["stamps"] = [("follow_unattached", v) if n == "follow_attached" else (n, v)
                                            for n, v in st["blocks"][2]["stamps"]]
        v = self.run_case(m)
        message = ("A2 block 2 (abrupt): the log follower had not attached before the fault, "
                   "so the log may be a later container's")
        self.assertEqual(v["verdict"], "FAIL", v["invalid"] + v["fail"] + v["notes"])
        self.assertIn(message, v["fail"])

    def test_a2_an_abrupt_block_whose_collector_shut_down_fails(self):
        # On kind a force-deleted collector still got SIGTERM and finished its shutdown, which is a graceful fault.
        def m(st):
            st["blocks"][2]["old_log"] = ("2026-12-12T14:30:32.203Z\tinfo\totelcol@v0.140.0/collector.go:363\t"
                                           "Received signal from OS\n"
                                           "2026-12-12T14:30:32.204Z\tinfo\tservice@v0.140.0/service.go:275\t"
                                           "Shutdown complete.\n")
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 2 (abrupt)")

    def test_a2_a_graceful_block_without_a_shutdown_fails(self):
        def m(st):
            st["blocks"][1]["old_log"] = ("2026-12-12T14:30:32.203Z\tinfo\totelcol@v0.140.0/collector.go:363\t"
                                           "Received signal from OS\n")
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 1 (graceful)")

    def test_a2_an_empty_abrupt_collector_log_fails(self):
        def m(st):
            st["blocks"][2]["old_log"] = ""
        v = self.run_case(m)
        message = ("A2 block 2 (abrupt): the log of the old collector is not a clean capture of its output, "
                   "so the fault it met is unknown")
        self.assertEqual(v["verdict"], "FAIL", v["invalid"] + v["fail"] + v["notes"])
        self.assertIn(message, v["fail"])

    def test_a2_an_abrupt_collector_log_with_a_kubectl_error_fails(self):
        def m(st):
            st["blocks"][2]["old_log"] = 'Error from server (NotFound): pods "x" not found\n'
        v = self.run_case(m)
        message = ("A2 block 2 (abrupt): the log of the old collector is not a clean capture of its output, "
                   "so the fault it met is unknown")
        self.assertEqual(v["verdict"], "FAIL", v["invalid"] + v["fail"] + v["notes"])
        self.assertIn(message, v["fail"])

    def test_a2_an_abrupt_collector_log_with_output_then_a_kubectl_stream_error_fails(self):
        def m(st):
            st["blocks"][2]["old_log"] = (
                "Timestamp: 2026-12-12 14:30:29.459836775 +0000 UTC\n"
                "2026-12-12T14:30:32.203Z\tinfo\totelcol@v0.140.0/collector.go:363\t"
                "Received signal from OS\n"
                "error: unexpected EOF\n")
        v = self.run_case(m)
        message = ("A2 block 2 (abrupt): the log of the old collector is not a clean capture of its output, "
                   "so the fault it met is unknown")
        self.assertEqual(v["verdict"], "FAIL", v["invalid"] + v["fail"] + v["notes"])
        self.assertIn(message, v["fail"])

    def test_a2_a_missing_collector_log_fails(self):
        # On an abrupt block an absent log would otherwise read as "no shutdown", which is what the fault must show.
        def m(st):
            st["blocks"][2]["old_log"] = None
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 2")

    def test_a2_a_short_outage_fails(self):
        def m(st):
            st["blocks"][1]["stamps"] = [(n, v + 70 * NS if n == "collector_gone" else v) for n, v in st["blocks"][1]["stamps"]]
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 1")

    def test_a2_a_fault_after_the_follower_wait_bound_fails(self):
        def m(st):
            blk = st["blocks"][1]
            launch = dict(blk["stamps"])["launch"]
            late = launch + (CONTRACT["run"]["fault_at_s"] + CONTRACT["gates"]["max_follow_wait_s"]) * NS + 1
            blk["stamps"] = [(n, late if n == "fault_start" else v) for n, v in blk["stamps"]]
        self.assertFlagged(self.run_case(m), "FAIL", "more than 15 s after")

    def test_a2_a_fault_whose_hold_exceeds_the_block_fails(self):
        def m(st):
            blk = st["blocks"][1]
            launch = dict(blk["stamps"])["launch"]
            start = launch + (CONTRACT["run"]["block_s"] - CONTRACT["run"]["fault_hold_s"]) * NS + 1
            blk["stamps"] = [(n, start if n == "fault_start" else v) for n, v in blk["stamps"]]
        self.assertFlagged(self.run_case(m), "FAIL", "do not fit inside")

    def test_a3_a_refused_request_in_a_fault_block_fails(self):
        def m(st):
            st["rows"][2100 + 500]["answered"] = False
        self.assertFlagged(self.run_case(m), "FAIL", "A3 block 1")

    def test_a3_slow_requests_in_the_window_fail(self):
        def m(st):
            for r in st["rows"][2100 + 400:2100 + 450]:
                r["time"] = (r["time"][0], r["time"][0] + 50)
        self.assertFlagged(self.run_case(m), "FAIL", "A3 block 1")

    def test_a4_a_loss_the_counters_do_not_show_fails(self):
        def m(st):
            st["blocks"][1]["end"]["exported"] += 2700
            st["blocks"][1]["end"]["export_error"] -= 1800
            st["blocks"][1]["end"]["ended"] += 0
        self.assertFlagged(self.run_case(m), "FAIL", "A4 block 1")

    def test_a5_a_loss_outside_the_window_fails(self):
        def m(st):
            st["rows"][2100 + 5]["ops"] = []
        self.assertFlagged(self.run_case(m), "FAIL", "A5")

    def test_a6_a_late_ready_is_censored(self):
        def m(st):
            st["blocks"][2]["stamps"] = [(n, v + 70 * NS if n == "ready" else v) for n, v in st["blocks"][2]["stamps"]]
        self.assertFlagged(self.run_case(m), "FAIL", "A6 block 2")

    def test_a6_an_incomplete_trace_after_recovery_fails(self):
        def m(st):
            st["rows"][2 * 2100 + 2050]["ops"] = OPS[:3]
        self.assertFlagged(self.run_case(m), "FAIL", "A6 block 2")

    def test_a7_a_ledger_mismatch_fails(self):
        def m(st):
            st["verdict"] = {"checks": {
                "client_vs_ledger": {"client": {"a": [1, 2, 3]}, "ledger": {"a": [1, 2, 4]}},
                "otlp_vs_ledger": {"otlp": {"x": 1}, "ledger": {"x": 1}, "overflow": False, "gateway_instances": ["g"],
                                   "latest_export_unix_ns": 2, "ledger_settled_unix_ns": 1},
                "gateway": {"restarts": "0"}}}
        self.assertFlagged(self.run_case(m), "FAIL", "A7")

    def test_a7_a_missing_row_beside_a_duplicate_fails(self):
        # The totals agree, as they would when one request's row is missing and another's is written twice.
        def m(st):
            st["verdict"] = {"checks": {
                "client_vs_ledger": {"client": {"a": [1, 2, 3]}, "ledger": {"a": [1, 2, 3]}, "requests_that_differ": 0},
                "otlp_vs_ledger": {"otlp": {"x": 1}, "ledger": {"x": 1}, "overflow": False, "gateway_instances": ["g"],
                                   "latest_export_unix_ns": 2, "ledger_settled_unix_ns": 1},
                "gateway": {"restarts": "0"},
                "ledger": {"load_ids_without_a_row": 1, "load_ids_with_more_than_one_row": 1}}}
        self.assertFlagged(self.run_case(m), "FAIL", "A7")

    def test_a_replaced_or_unread_pod_invalidates(self):
        # A replacement reports zero restarts, a second Pod gives two names, and a failed read says so.
        for name in ("gateway", "jaeger"):
            for uid in ("another-uid", "unread", "", "%s-uid second-uid" % name):
                def m(st):
                    st["blocks"][1]["pods"] = {("settled", name): uid}
                self.assertFlagged(self.run_case(m), "INVALID", "the %s was not one Pod" % name)

    def test_a_pod_never_read_is_not_one_pod(self):
        def m(st):
            for blk in st["blocks"]:
                blk["pods"] = {(label, "jaeger"): "unread" for label in ("start", "settled")}
        self.assertFlagged(self.run_case(m), "INVALID", "the jaeger was not one Pod")

    def test_a2_an_unread_old_collector_fails(self):
        def m(st):
            st["blocks"][1]["stamps"] = [s for s in st["blocks"][1]["stamps"] if s[0] != "old_uids"]
        self.assertFlagged(self.run_case(m), "FAIL", "A2 block 1")

    def test_a7_swapped_tokens_with_equal_totals_fail(self):
        def m(st, differ):
            st["verdict"] = {"checks": {
                "client_vs_ledger": {"client": {"a": [2, 4, 6]}, "ledger": {"a": [2, 4, 6]}, **differ},
                "otlp_vs_ledger": {"otlp": {"x": 1}, "ledger": {"x": 1}, "overflow": False, "gateway_instances": ["g"],
                                   "latest_export_unix_ns": 2, "ledger_settled_unix_ns": 1},
                "gateway": {"restarts": "0"},
                "ledger": {"load_ids_without_a_row": 0, "load_ids_with_more_than_one_row": 0}}}
        self.assertFlagged(self.run_case(lambda st: m(st, {"requests_that_differ": 2})), "FAIL", "A7: 2 requests")
        self.assertFlagged(self.run_case(lambda st: m(st, {})), "FAIL", "A7: an unknown number")
        self.assertEqual(self.run_case(lambda st: m(st, {"requests_that_differ": 0}))["verdict"], "PASS")

    def test_a_kind_run_with_stubs_is_a_rehearsal(self):
        # The registered timings on kind with two stubs are the rehearsal, never the registered GPU cell.
        def m(st):
            st["settings"]["target"] = "kind"
            st["settings"]["engine"] = "stub"
        self.assertEqual(self.run_case(m)["verdict"], "REHEARSAL-PASS")

    def test_a8_late_dispatch_invalidates(self):
        def m(st):
            for r in st["rows"][100:130]:
                r["time"] = (r["time"][0] + 20, r["time"][1] + 20)
        self.assertFlagged(self.run_case(m), "INVALID", "started more than")

    def test_an_unsent_request_invalidates(self):
        def m(st):
            st["rows"][7]["time"] = None
        self.assertFlagged(self.run_case(m), "INVALID", "were not sent")

    def test_an_unsettled_block_invalidates(self):
        def m(st):
            st["blocks"][3]["settled"] = False
        self.assertFlagged(self.run_case(m), "INVALID", "did not settle")

    def test_unread_counters_invalidate(self):
        def m(st):
            st["blocks"][4]["end"] = None
        self.assertFlagged(self.run_case(m), "INVALID", "span counters were not read")

    def test_a_jaeger_restart_invalidates(self):
        def m(st):
            st["jaeger_restarts"] = "1"
        self.assertFlagged(self.run_case(m), "INVALID", "Jaeger")

    def test_no_errored_export_is_inconclusive(self):
        def m(st):
            for blk in st["blocks"]:
                if blk["kind"] != "control":
                    blk["end"]["exported"] += 1800
                    blk["end"]["export_error"] -= 1800
        self.assertFlagged(self.run_case(m), "INCONCLUSIVE", "never exercised")

    def test_other_settings_are_a_rehearsal(self):
        def m(st):
            st["settings"]["fault_hold_s"] = 89
        v = self.run_case(m)
        self.assertEqual(v["verdict"], "REHEARSAL-PASS")


if __name__ == "__main__":
    unittest.main()
