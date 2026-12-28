#!/usr/bin/env python3
"""Checks hack/billing-e2e-kind/expect_class.py on the frames vLLM sent, and compare_class.py on cells with one defect each.

    python3 hack/billing-e2e-kind/test_expect_class.py
"""
import ast
import contextlib
import copy
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import compare_class  # noqa: E402
import expect_class  # noqa: E402
import test_score_cells as cells  # noqa: E402  the cell builder, whose files are in the harness's own shapes

USAGE = 'data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2}}\n\n'
RUNNING = ('data: {"choices":[{"index":0,"delta":{"content":"x"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}\n\n')
DONE = "data: [DONE]\n\n"


def cls(body, status=200):
    return expect_class.classify(status, expect_class.read_stream(body))


class ExpectTest(unittest.TestCase):

    def test_each_way_vllm_ended_a_cut_stream(self):
        self.assertEqual(cls(cells.CHUNK * 3), "unknown")
        self.assertEqual(cls(cells.ENGINE_ERROR), "unknown")
        self.assertEqual(cls(cells.ABORTED), "exact")

    def test_only_the_final_count_proves_a_count(self):
        self.assertEqual(cls(cells.CHUNK + USAGE + DONE), "exact")
        self.assertEqual(cls(cells.CHUNK + USAGE), "unknown", "a count with no end after it may be a running one")
        self.assertEqual(cls(cells.CHUNK + DONE), "unknown")
        self.assertEqual(cls(cells.CHUNK + DONE + USAGE), "unknown", "the count came after the end")
        self.assertEqual(cls(RUNNING + cells.CHUNK + DONE), "unknown", "content came after the last count")
        self.assertEqual(cls(cells.CHUNK + USAGE + cells.CHUNK + DONE), "unknown", "content came after the total")
        finish = 'data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n'
        self.assertEqual(cls(cells.CHUNK + RUNNING + finish + DONE), "unknown", "a count beside a choice is a running one, also in the last chunk")
        self.assertEqual(cls(cells.CHUNK + 'data: {"choices":[],"usage":{"prompt_tokens":3}}\n\n' + DONE), "unknown")
        self.assertEqual(cls(cells.CHUNK + 'data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":true}}\n\n' + DONE), "unknown")
        self.assertEqual(cls(cells.CHUNK + USAGE + 'data: {"error":{"message":"x"}}\n\n' + DONE), "unknown")

    def test_half_an_event_is_not_an_event(self):
        self.assertEqual(cls(cells.CHUNK + USAGE + "data: [DONE]"), "unknown")

    def test_a_refusal_is_an_error_status_with_no_token(self):
        self.assertEqual(cls('{"error":{"code":"no_backend"}}', 404), "refused")
        self.assertEqual(cls("", 503), "refused")
        self.assertEqual(cls(cells.CHUNK, 503), "unknown")
        self.assertEqual(cls("", None), "unknown", "a request with no answer may have been served")
        self.assertEqual(cls("", 200), "unknown")

    def raw(self, root, files):
        out = os.path.join(root, "out")
        os.makedirs(out)
        for name, text in files.items():
            with open(os.path.join(out, name), "w") as fh:
                fh.write(text)
        return root

    def test_a_request_that_left_no_answer_is_still_counted(self):
        with tempfile.TemporaryDirectory() as root:
            got = expect_class.expect(self.raw(root, {"sent.0": "0 r-0\n", "sent.1": "1 r-1\n", "exit.0": "0 0\n1 1\n", "1.hdr": "",
                                                      "0.hdr": "  HTTP/1.1 200 OK\n  X-Request-Id: r-0\n", "0.body": USAGE + DONE}))
        self.assertEqual([(q["request_id"], q["class"]) for q in got["requests"]], [("r-0", "exact"), ("r-1", "unknown")])

    def test_an_answer_to_another_request_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            self.raw(root, {"sent.0": "0 r-0\n", "exit.0": "0 0\n", "0.hdr": "  HTTP/1.1 200 OK\n  X-Request-Id: r-9\n", "0.body": ""})
            with self.assertRaisesRegex(SystemExit, "answered as r-9"):
                expect_class.expect(root)

    def test_a_lost_file_is_refused_and_not_read_as_an_answer_that_never_came(self):
        ok = {"sent.0": "0 r-0\n", "exit.0": "0 0\n", "0.hdr": "  HTTP/1.1 200 OK\n  X-Request-Id: r-0\n", "0.body": USAGE + DONE}
        for lost, why in ((("0.hdr",), "0.hdr is missing"), (("0.body",), "0.body is missing"), (("exit.0",), "no line in exit"),
                          (("0.hdr", "0.body", "exit.0"), "no line in exit"), (("sent.0", "0.hdr", "0.body"), "0.hdr is missing")):
            with tempfile.TemporaryDirectory() as root, self.assertRaisesRegex(SystemExit, why):
                expect_class.expect(self.raw(root, {k: v for k, v in ok.items() if k not in lost}))
        with tempfile.TemporaryDirectory() as root:
            # An error status leaves no body file, because busybox wget makes none for it.
            got = expect_class.expect(self.raw(root, {"exit.0": "0 1\n", "0.hdr": "  HTTP/1.1 503 X\n  X-Request-Id: r-0\n"}))
            self.assertEqual(got["classes"], {"refused": 1})

    def test_no_request_and_no_id_are_refused(self):
        for files, why in (({}, "holds no request"), ({"0.hdr": "  HTTP/1.1 200 OK\n", "0.body": "", "exit.0": "0 0\n"}, "has no id")):
            with tempfile.TemporaryDirectory() as root, self.assertRaisesRegex(SystemExit, why):
                expect_class.expect(self.raw(root, files))

    def test_the_engines_log_corroborates_and_proves_no_count(self):
        # The line is the format string of vLLM v0.27.1's vllm/entrypoints/serve/utils/request_logger.py, filled in.
        line = "INFO 12-26 10:00:00 [request_logger.py:92] Generated response chatcmpl-%s (streaming delta): output: ' a', output_token_ids: [264], finish_reason: None\n"
        with tempfile.TemporaryDirectory() as root:
            self.raw(root, {"0.hdr": "  HTTP/1.1 200 OK\n  X-Request-Id: r-0\n", "0.body": cells.CHUNK, "exit.0": "0 0\n"})
            log = os.path.join(root, "engine.log")
            with open(log, "w") as fh:
                fh.write(line % "r-0" * 5 + line % "r-1")
            q = expect_class.expect(root, log)["requests"][0]
            self.assertEqual((q["class"], q["engine_deltas"]), ("unknown", 5))
            with open(log, "w") as fh:
                fh.write("INFO: started without request logging\n")
            self.assertIsNone(expect_class.expect(root, log)["requests"][0]["engine_deltas"],
                              "a log that holds no output lines says nothing about the engine's output")

    def test_it_reads_nothing_of_the_platform(self):
        # The program's worth is that it cannot agree with the platform by reading it.
        with open(os.path.join(HERE, "expect_class.py")) as fh:
            tree = ast.parse(fh.read())
        imported = {a.name for n in ast.walk(tree) if isinstance(n, ast.Import) for a in n.names}
        self.assertFalse([n for n in ast.walk(tree) if isinstance(n, ast.ImportFrom)])
        self.assertEqual(imported, {"collections", "json", "os", "re", "sys"})
        with tempfile.TemporaryDirectory() as root:
            d = cells.errored().save(root)
            for name in os.listdir(d):
                if name != "client-raw":
                    os.remove(os.path.join(d, name))
            p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "expect_class.py"), os.path.join(d, "client-raw")],
                               capture_output=True, text=True, cwd=root)
        self.assertEqual(json.loads(p.stdout)["classes"], {"unknown": 2}, p.stderr)


class CompareTest(unittest.TestCase):

    def got(self, cell):
        with tempfile.TemporaryDirectory() as root:
            doc = compare_class.compare(cell.save(root))
        return doc["verdict"], " ".join(doc["problems"])

    def assertSays(self, cell, want, text=""):
        v, why = self.got(cell)
        self.assertEqual(v, want, why)
        self.assertIn(text, why)

    def test_the_endings_of_the_kept_set_agree(self):
        for c in (cells.cut(), cells.errored(), cells.aborted(), cells.aborted(outcome="completed"), cells.mixed(), cells.dup(),
                  cells.redelivered()):
            self.assertSays(c, "AGREES")

    def test_an_unknown_on_a_final_invoice_disagrees(self):
        self.assertSays(cells.errored(final=True), "DISAGREES", "A5 the invoice is final")
        for bad in (None, {"status": "VOID", "final": False}):
            c = cells.errored()
            c.inv = bad
            self.assertSays(c, "DISAGREES", "need an open invoice")

    def test_an_unknown_made_exact_disagrees(self):
        c = cells.mixed()
        c.ctl[1].update(accuracy="engine_final", input_tokens=10, output_tokens=1)
        c.lines[1].update(accuracy="engine_final", input_tokens=10, output_tokens=1, output_usd=cells.D("0.000015"))
        self.assertSays(c, "DISAGREES", "A3")

    def test_an_unknown_billed_a_token_disagrees(self):
        c = cells.errored()
        c.lines[0]["output_tokens"] = 1
        self.assertSays(c, "DISAGREES", "A3")

    def test_an_unknown_recorded_as_a_free_failure_disagrees(self):
        c = cells.errored()
        for r in c.ctl:
            r["accuracy"] = "unknown"
        self.assertSays(c, "DISAGREES", "platform free")

    def test_an_exact_count_billed_wrong_disagrees(self):
        self.assertSays(cells.aborted(tokens=(30, 181)), "DISAGREES", "proven at 30/180")

    def test_a_row_that_differs_from_its_right_line_disagrees(self):
        c = cells.aborted()
        c.ctl[0]["output_tokens"] = 181
        self.assertSays(c, "DISAGREES", "platform exact at 30/181")
        c = cells.aborted()
        c.lines[0]["model"] = "another"
        self.assertSays(c, "DISAGREES", "A2")
        c = cells.errored()
        c.ctl[0]["output_tokens"] = 7
        self.assertSays(c, "DISAGREES", "A3")

    def test_an_exact_count_priced_wrong_disagrees(self):
        c = cells.aborted()
        c.lines[0]["output_usd"] += cells.D("0.000001")
        self.assertSays(c, "DISAGREES", "A2")

    def test_a_wrong_total_disagrees(self):
        c = cells.aborted()
        c.inv["amount_usd_exact"] = cells.D("0.1")
        self.assertSays(c, "DISAGREES", "the records prove")
        c.inv["amount_usd_exact"] = None
        self.assertSays(c, "DISAGREES", "amount is None")

    def test_a_proven_count_lost_on_an_open_invoice_disagrees_except_where_the_fault_destroys_records(self):
        c = cells.aborted(accuracy="estimated")
        c.inv = dict(cells.OPEN)
        self.assertSays(c, "DISAGREES", "2 proven requests have no count")
        lost = cells.replaced()
        self.assertSays(lost, "WEAKER")
        lost.inv = {"status": "RECONCILED", "final": True, "amount_usd_exact": cells.D(1)}
        self.assertSays(lost, "DISAGREES", "2 lost requests")

    def test_an_unknown_request_without_a_record_agrees_only_where_the_fault_was_on_the_gateway(self):
        c = cells.errored()
        del c.ctl[0], c.lines[0]
        self.assertSays(c, "DISAGREES", "A3")
        self.assertSays(cells.killed(), "AGREES")

    def test_a_record_charged_twice_disagrees(self):
        c = cells.redelivered()
        c.ctl.append(dict(c.ctl[0], entry_id="again"))
        self.assertSays(c, "DISAGREES", "A1")
        c = cells.redelivered()
        c.lines.append(copy.deepcopy(c.lines[0]))
        self.assertSays(c, "DISAGREES", "A1")

    def test_a_charged_refusal_disagrees(self):
        c = cells.mixed()
        c.lines[2]["input_tokens"] = 1
        self.assertSays(c, "DISAGREES", "A4")

    def test_a_line_no_request_of_the_client_explains_disagrees(self):
        def extra(c, **line):
            c.ctl.append(dict(c.ctl[0], entry_id="x", request_id="not-sent", accuracy="engine_final", input_tokens=10, output_tokens=20))
            c.lines.append(dict(c.lines[0], entry_id="x", input_tokens=10, output_tokens=20, input_usd=cells.D("0.00003"),
                                output_usd=cells.D("0.0003"), **line))
            return c
        c = cells.errored()
        c.lines.append(dict(c.lines[0], entry_id="orphan"))
        self.assertSays(c, "DISAGREES", "A7 line orphan: no row")
        self.assertSays(extra(cells.errored()), "DISAGREES", "of not-sent, which the client did not send")
        # The harness's own question to the restarted gateway, once and at its row's price.
        self.assertSays(extra(cells.killed()), "AGREES")
        c = extra(cells.killed())
        c.lines[-1]["output_usd"] = cells.D(1)
        self.assertSays(c, "DISAGREES", "A7")
        c = extra(cells.killed())
        c.lines.append(dict(c.lines[-1]))
        self.assertSays(c, "DISAGREES", "A7")

    def test_a_proven_window_left_open_disagrees_unless_a_gap_explains_it(self):
        c = cells.dup()
        c.inv = dict(cells.OPEN)
        self.assertSays(c, "DISAGREES", "A6")
        c.gaps = [cells.GAP]
        self.assertSays(c, "AGREES")
        c.gaps = [dict(cells.GAP, from_at="2026-12-12T11:00:00+00:00", to_at=None)]
        self.assertSays(c, "DISAGREES", "A6")

    def test_a_record_that_is_not_whole_is_no_result(self):
        # An empty ledger file would agree with every unknown request.
        c = cells.cut()
        c.n = 3
        self.assertSays(c, "NO_RESULT", "exit.*: 1 of 3 planned requests")
        for name in ("control-api-ledger.json", "ingest-gaps.json", "invoice.json"):
            c = cells.errored()
            c.drop = [name]
            self.assertSays(c, "NO_RESULT", name)
        with mock.patch.object(compare_class, "expected", side_effect=compare_class.NoResult("0.hdr is missing")):
            self.assertSays(cells.cut(), "NO_RESULT", "0.hdr is missing")

    def test_what_the_other_program_refuses_is_no_result(self):
        with tempfile.TemporaryDirectory() as root, self.assertRaisesRegex(compare_class.NoResult, "expect_class"):
            os.makedirs(os.path.join(root, "client-raw", "out"))
            compare_class.expected(root)

    def test_a_request_the_other_program_left_out_is_no_result(self):
        real = compare_class.expected

        def fewer(cell):
            doc = real(cell)
            doc["requests"].pop()
            return doc
        with mock.patch.object(compare_class, "expected", fewer):
            self.assertSays(cells.cut(), "NO_RESULT", "hold 1 requests and 2 were to be sent")

    def test_a_disagreement_exits_1_and_no_result_exits_3(self):
        with tempfile.TemporaryDirectory() as root, contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(compare_class.main([root]), 3)
            cells.errored().save(root)
            out = os.path.join(root, "classes.json")
            self.assertEqual(compare_class.main(["--json", out, root]), 0)
            with open(out) as fh:
                doc = json.load(fh)
            self.assertEqual((doc["verdict"], doc["requests"]), ("PASS", {"unknown->unknown": 2}))
        with tempfile.TemporaryDirectory() as root, contextlib.redirect_stdout(io.StringIO()):
            c = cells.errored(final=True)
            c.save(root)
            out = os.path.join(root, "classes.json")
            self.assertEqual(compare_class.main([root]), 1)
            c = cells.dup()
            c.drop = ["invoice.json"]
            c.save(root)
            self.assertEqual(compare_class.main(["--json", out, root]), 3, "a disagreement beside a cell that is no result")
            with open(out) as fh:
                self.assertEqual(json.load(fh)["verdict"], "NO_RESULT")
        with tempfile.TemporaryDirectory() as root, contextlib.redirect_stdout(io.StringIO()):
            c.save(root)
            self.assertEqual(compare_class.main([root]), 3)


if __name__ == "__main__":
    unittest.main()
