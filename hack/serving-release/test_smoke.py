"""Tests that smoke.py ends inside one run budget, whatever the server does, and still judges a normal stream.

Each case starts a local HTTP stand-in and runs smoke.py as the release script does, as a separate process.
Run: python3 -m unittest hack/serving-release/test_smoke.py
"""

import http.server
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
MODEL = "stub-v1"
# What a run may take past its budget: interpreter start-up and the final write.
SLACK_S = 2.0


def sse(model, content, ascii=True):
    chunk = {"model": model, "choices": [{"delta": {"content": content}}]}
    return ("data: " + json.dumps(chunk, ensure_ascii=ascii) + "\n\n").encode()


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    hits = {}

    def log_message(self, *args):
        pass

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        path = self.path
        n = Handler.hits[path] = Handler.hits.get(path, 0) + 1
        try:
            getattr(self, "case_" + path.strip("/").replace("-", "_"))(n)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def start(self, status, length=None):
        self.send_response(status)
        self.send_header("Content-Type", "text/event-stream" if status == 200 else "application/json")
        if length is None:
            self.send_header("Connection", "close")
        else:
            self.send_header("Content-Length", str(length))
        self.end_headers()
        self.wfile.flush()

    def until_gone(self, piece, every_s):
        end = time.monotonic() + 60
        while time.monotonic() < end:
            self.wfile.write(piece)
            self.wfile.flush()
            time.sleep(every_s)

    def normal(self, split):
        self.start(200)
        body = sse(MODEL, "a") + sse(MODEL, "b") + b"data: [DONE]\n\n"
        if not split:
            self.wfile.write(body)
            return
        # Breaks lines in the middle, so a reader that assumed whole lines per read would misjudge it.
        for i in range(0, len(body), 7):
            self.wfile.write(body[i:i + 7])
            self.wfile.flush()
            time.sleep(0.01)

    def case_no_newline(self, n):
        self.start(200)
        self.until_gone(b"x", 0.05)

    def case_endless_sse(self, n):
        self.start(200)
        self.until_gone(sse(MODEL, "z"), 0.05)

    def case_slow_error(self, n):
        self.start(500, length=10000)
        self.until_gone(b"e", 0.05)

    def case_always_404(self, n):
        body = b'{"error":"no route"}'
        self.start(404, length=len(body))
        self.wfile.write(body)

    def case_split(self, n):
        self.normal(split=True)

    def case_nospace_wrong_model(self, n):
        # SSE allows "data:" with no space, so this chunk from another model must still be read.
        self.start(200)
        self.wfile.write(sse(MODEL, "a") + b'data:{"model":"old","choices":[{"delta":{"content":"b"}}]}\n\n'
                         + b"data: [DONE]\n\n")

    def case_split_utf8(self, n):
        self.start(200)
        body = sse(MODEL, "\ud55c", ascii=False)
        cut = body.index("\ud55c".encode()) + 1
        for piece in (body[:cut], body[cut:], b"data: [DONE]\n\n"):
            self.wfile.write(piece)
            self.wfile.flush()
            time.sleep(0.2)

    def case_no_blank_lines(self, n):
        # Without the blank line that ends each event, an SSE client dispatches nothing.
        self.start(200)
        self.wfile.write(sse(MODEL, "a").replace(b"\n\n", b"\n") + b"data: [DONE]\n")

    def case_bom_wrong_model(self, n):
        # A leading byte order mark must not hide the first event, here one from another model.
        self.start(200)
        self.wfile.write(b"\xef\xbb\xbf" + sse("old", "a") + sse(MODEL, "b") + b"data: [DONE]\n\n")

    def case_cr_wrong_model(self, n):
        # SSE also ends lines with a lone CR.
        self.start(200)
        self.wfile.write((sse(MODEL, "a") + sse("old", "b") + b"data: [DONE]\n\n").replace(b"\n", b"\r"))

    def case_split_bom_wrong_model(self, n):
        self.start(200)
        for piece in (b"\xef", b"\xbb\xbf" + sse("old", "a") + sse(MODEL, "b") + b"data: [DONE]\n\n"):
            self.wfile.write(piece)
            self.wfile.flush()
            time.sleep(0.2)

    def case_done_unclosed_cr(self, n):
        # The [DONE] line ends with a CR, but no blank line closes its event, so it was never dispatched.
        self.start(200)
        self.wfile.write(sse(MODEL, "a") + b"data: [DONE]\r")

    def case_cr_first_token_now(self, n):
        # The first event, CR-framed, arrives at once; only [DONE] comes late, so TTFT must stay small.
        self.start(200)
        self.wfile.write(sse(MODEL, "a").replace(b"\n", b"\r"))
        self.wfile.flush()
        time.sleep(1.5)
        self.wfile.write(b"data: [DONE]\r\r")

    def case_404_then_ok(self, n):
        if n <= 2:
            self.case_always_404(n)
        else:
            self.normal(split=False)


class Smoke(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        cls.server.daemon_threads = True
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.base = "http://127.0.0.1:%d" % cls.server.server_address[1]

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()

    def setUp(self):
        Handler.hits = {}

    def smoke(self, path, budget_s):
        raw = tempfile.NamedTemporaryFile(delete=False)
        raw.close()
        self.addCleanup(os.unlink, raw.name)
        t0 = time.monotonic()
        p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "smoke.py"), "--url", self.base + path,
                            "--key", "k", "--model", MODEL, "--ttft-bound-ms", "1000", "--requests", "3",
                            "--budget-s", str(budget_s), "--raw", raw.name],
                           capture_output=True, text=True, timeout=budget_s + 30)
        took = time.monotonic() - t0
        with open(raw.name, encoding="utf-8") as f:
            raw_text = f.read()
        lines = p.stdout.strip().splitlines()
        verdict = json.loads(lines[-1]) if lines else None
        return p, took, verdict, raw_text

    def assert_bounded_fail(self, path, budget_s=3):
        p, took, verdict, raw = self.smoke(path, budget_s)
        self.assertLessEqual(took, budget_s + SLACK_S, f"{path} took {took:.1f}s on a {budget_s}s budget")
        self.assertEqual(p.returncode, 1, p.stderr)
        self.assertIsNotNone(verdict, p.stderr)
        self.assertFalse(verdict["pass"])
        causes = set(verdict.get("causes", []))
        for r in verdict["requests"]:
            causes.update(r["causes"])
        self.assertIn("timeout", causes, verdict)
        self.assertIn("timeout", raw, "the raw file must say where the budget ran out")
        return verdict, raw

    def test_bytes_without_newline_end_in_budget(self):
        _, raw = self.assert_bounded_fail("/no-newline")
        self.assertIn("xxx", raw, "the partial bytes must be kept")

    def test_endless_complete_sse_lines_end_in_budget(self):
        self.assert_bounded_fail("/endless-sse")

    def test_slow_error_body_ends_in_budget(self):
        _, raw = self.assert_bounded_fail("/slow-error")
        self.assertIn("eee", raw, "the partial error body must be kept")

    def test_repeated_404_ends_in_budget(self):
        self.assert_bounded_fail("/always-404")

    def test_split_sse_still_passes(self):
        p, _, verdict, _ = self.smoke("/split", 20)
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertTrue(verdict["pass"], verdict)
        self.assertEqual(len(verdict["requests"]), 3)

    def test_data_field_without_a_space_is_still_judged(self):
        p, _, verdict, _ = self.smoke("/nospace-wrong-model", 10)
        self.assertEqual(p.returncode, 1, p.stdout + p.stderr)
        self.assertIn("wrong-model", verdict["requests"][0]["causes"])
        self.assertEqual(verdict["requests"][0]["models"], [MODEL, "old"])

    def test_raw_keeps_a_character_split_across_reads(self):
        p, _, verdict, raw = self.smoke("/split-utf8", 10)
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertIn("\ud55c", raw)
        self.assertNotIn("\ufffd", raw)

    def test_events_without_blank_lines_fail(self):
        p, _, verdict, _ = self.smoke("/no-blank-lines", 10)
        self.assertEqual(p.returncode, 1, p.stdout + p.stderr)
        self.assertFalse(verdict["pass"])

    def test_bom_and_cr_line_endings_are_still_judged(self):
        for path in ("/bom-wrong-model", "/cr-wrong-model"):
            p, _, verdict, _ = self.smoke(path, 10)
            self.assertEqual(p.returncode, 1, path + p.stdout + p.stderr)
            self.assertIn("wrong-model", verdict["requests"][0]["causes"], path)

    def test_bom_split_across_reads_and_an_unclosed_done(self):
        p, _, verdict, _ = self.smoke("/split-bom-wrong-model", 10)
        self.assertIn("wrong-model", verdict["requests"][0]["causes"])
        p, _, verdict, _ = self.smoke("/done-unclosed-cr", 10)
        self.assertIn("no-done", verdict["requests"][0]["causes"])

    def test_cr_framed_first_token_is_timed_on_arrival(self):
        p, _, verdict, _ = self.smoke("/cr-first-token-now", 15)
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertLess(verdict["requests"][0]["ttft_ms"], 1000)

    def test_each_run_has_its_own_run_id(self):
        _, _, a, _ = self.smoke("/split", 10)
        _, _, b, _ = self.smoke("/split", 10)
        self.assertTrue(a.get("runId"))
        self.assertNotEqual(a.get("runId"), b.get("runId"))

    def test_404_then_success_still_passes(self):
        p, _, verdict, _ = self.smoke("/404-then-ok", 20)
        self.assertEqual(p.returncode, 0, p.stdout + p.stderr)
        self.assertTrue(verdict["pass"], verdict)
        self.assertEqual([r["status"] for r in verdict["requests"]], [200, 200, 200])


if __name__ == "__main__":
    unittest.main()
