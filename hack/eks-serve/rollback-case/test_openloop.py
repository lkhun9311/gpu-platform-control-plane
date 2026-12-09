"""Pins the open-loop client's reading, scheduling and shutdown, and the detector's replay order.

    cd hack/eks-serve/rollback-case && python3 -m unittest test_openloop
"""

import io
import json
import math
import os
import signal
import struct
import subprocess
import sys
import threading
import time
import unittest
import unittest.mock

import canary
import detector
import engine_stub
import openloop


def trickle_chunk_size(h, first_line):
    """Answers chunked, sends one whole chunk, then the next chunk-size line one digit at a time and never ends it.

    http.client reads that line with a readline of its own, inside read1, so only a deadline that does not depend on
    the reader returning can cut it.
    """
    h.send_response(200)
    h.send_header("Transfer-Encoding", "chunked")
    h.send_header("Connection", "close")
    h.end_headers()
    h.wfile.write(b"%x\r\n%s\r\n" % (len(first_line), first_line))
    for _ in range(200):
        try:
            h.wfile.write(b"1")
            h.wfile.flush()
        except OSError:
            return
        time.sleep(0.1)


class FakeResponse:
    """A response that hands out fixed fragments, for timing the reader without a socket."""

    def __init__(self, fragments):
        self.fragments = list(fragments)

    def isclosed(self):
        return not self.fragments

    def read1(self, n):
        return self.fragments.pop(0) if self.fragments else b""


class FakeSocket:
    def settimeout(self, t):
        pass


def stub(revision="good", chunk_delay=0.01):
    """The study's own engine stub, which answers close-delimited: Connection: close and no length."""
    server = engine_stub.serve(revision, 0, chunk_delay, "test")
    server.daemon_threads = True
    server.block_on_close = False
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server, f"http://127.0.0.1:{server.server_address[1]}"


class CloseDelimited(unittest.TestCase):
    def test_a_close_delimited_stream_completes(self):
        # getresponse() sets conn.sock to None for this response, which the client once dereferenced.
        server, url = stub()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        prompt, code = canary.prompts()[0]
        rec = openloop.stream_completion(url, "m", prompt, timeout_s=5)
        self.assertEqual(rec["outcome"], "complete")
        self.assertTrue(canary.is_correct(rec["text"], code))


class Framing(unittest.TestCase):
    def serve(self, body_fn):
        from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

        def do_POST(h):
            h.rfile.read(int(h.headers["Content-Length"]))
            body_fn(h)

        cls = type("H", (BaseHTTPRequestHandler,), {"do_POST": do_POST, "log_message": lambda *a: None})
        srv = ThreadingHTTPServer(("127.0.0.1", 0), cls)
        srv.daemon_threads = True
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        return f"http://127.0.0.1:{srv.server_address[1]}"

    def test_content_length_with_connection_close_completes(self):
        prompt, code = canary.prompts()[0]

        def body(h):
            chunk = json.dumps({"choices": [{"text": " " + code}]}).encode()
            payload = b"data: " + chunk + b"\n\ndata: [DONE]\n\n"
            h.send_response(200)
            h.send_header("Content-Length", str(len(payload)))
            h.send_header("Connection", "close")
            h.end_headers()
            h.wfile.write(payload)
        rec = openloop.stream_completion(self.serve(body), "m", prompt, timeout_s=5)
        self.assertEqual(rec["outcome"], "complete")
        self.assertTrue(canary.is_correct(rec["text"], code))

    def test_a_line_that_never_ends_is_cut_at_the_total_deadline(self):
        def body(h):
            h.send_response(200)
            h.send_header("Connection", "close")
            h.end_headers()
            h.wfile.write(b"data: {")
            for _ in range(200):
                try:
                    h.wfile.write(b"x")
                    h.wfile.flush()
                except OSError:
                    return
                time.sleep(0.1)
        t0 = time.monotonic()
        rec = openloop.stream_completion(self.serve(body), "m", "p", timeout_s=1.5)
        self.assertLess(time.monotonic() - t0, 4)
        self.assertTrue(rec["outcome"].startswith("timeout"), rec["outcome"])

    def test_a_chunk_size_line_that_never_ends_is_cut_at_the_total_deadline(self):
        line = b"data: " + json.dumps({"choices": [{"text": " x"}]}).encode() + b"\n\n"
        t0 = time.monotonic()
        rec = openloop.stream_completion(self.serve(lambda h: trickle_chunk_size(h, line)), "m", "p", timeout_s=1.5)
        self.assertLess(time.monotonic() - t0, 4)
        self.assertEqual(rec["outcome"], "timeout_mid_stream")

    def test_a_malformed_event_is_recorded_not_lost(self):
        # data: null and a null choice once raised AttributeError, which killed the worker before it wrote a record.
        for event in (b"null", b'{"choices": [null]}', b'{"choices": [{"text": 7}]}', b'{"choices": {"text": "x"}}'):
            def body(h, event=event):
                payload = b"data: " + event + b"\n\ndata: [DONE]\n\n"
                h.send_response(200)
                h.send_header("Content-Length", str(len(payload)))
                h.end_headers()
                h.wfile.write(payload)
            out = io.StringIO()
            loop = openloop.OpenLoop(self.serve(body), "m", 1.0, 1, out, timeout_s=5)
            loop._one(0, 0.0)
            rec = json.loads(out.getvalue())
            self.assertEqual((loop.count, rec["error"], rec["outcome"]), (1, "unparsable chunk", "stream_error"),
                             event)

    def test_an_error_event_is_not_a_wrong_answer(self):
        # HTTP 200, an error object, then [DONE]: once a complete, incorrect answer that the detector counted.
        def body(h):
            payload = b'data: {"error": {"message": "engine died"}}\n\ndata: [DONE]\n\n'
            h.send_response(200)
            h.send_header("Content-Length", str(len(payload)))
            h.end_headers()
            h.wfile.write(payload)
        rec = openloop.stream_completion(self.serve(body), "m", "p", timeout_s=5)
        self.assertEqual(rec["outcome"], "stream_error")
        self.assertIn("engine died", rec["error"])
        self.assertFalse(detector.Detector(1).feed(dict(rec, id=0, correct=False)))

    def test_a_bare_error_object_is_not_a_wrong_answer(self):
        # Not wrapped in an error key, and with no choices, which chunk_text would read as empty text.
        def body(h):
            payload = b'data: {"object": "error", "message": "engine died"}\n\ndata: [DONE]\n\n'
            h.send_response(200)
            h.send_header("Content-Length", str(len(payload)))
            h.end_headers()
            h.wfile.write(payload)
        rec = openloop.stream_completion(self.serve(body), "m", "p", timeout_s=5)
        self.assertEqual(rec["outcome"], "stream_error")
        self.assertIn("engine died", rec["error"])

    def test_null_or_mistyped_choices_and_text_are_not_empty_answers(self):
        for event in ({"choices": None}, {"choices": False}, {"choices": [{"text": None}]},
                      {"choices": [{"text": 0}]}, {"choices": [{"text": []}]}):
            def body(h, event=event):
                payload = b"data: " + json.dumps(event).encode() + b"\n\ndata: [DONE]\n\n"
                h.send_response(200)
                h.send_header("Content-Length", str(len(payload)))
                h.end_headers()
                h.wfile.write(payload)
            rec = openloop.stream_completion(self.serve(body), "m", "p", timeout_s=5)
            self.assertEqual(rec["outcome"], "stream_error", event)
        self.assertEqual(openloop.chunk_text({"choices": [{"index": 0}]}), "")
        self.assertEqual(openloop.chunk_text({"choices": []}), "")

    def test_an_error_status_ends_when_its_body_has_been_read(self):
        # The body read advances a fake wall clock, so the order is pinned without racing the scheduler.
        clock = [1000.0]

        class Resp:
            status = 503

            def getheader(self, name):
                return None

            def read(self, n):
                clock[0] += 10.0
                return b"busy"
        fake_time = unittest.mock.Mock(wraps=time)
        fake_time.time = lambda: clock[0]
        with unittest.mock.patch.object(openloop, "time", fake_time), \
                unittest.mock.patch.object(openloop.http.client.HTTPConnection, "getresponse", lambda conn: Resp()):
            rec = openloop.stream_completion(self.serve(lambda h: None), "m", "p", timeout_s=5)
        self.assertEqual((rec["outcome"], rec["error"], rec["sent"], rec["end"]),
                         ("http_status", "busy", 1000.0, 1010.0))

    def test_a_header_line_too_long_is_recorded_not_lost(self):
        def body(h):
            h.wfile.write(b"HTTP/1.1 200 OK\r\nX-Long: " + b"x" * 70000 + b"\r\n\r\n")
        out = io.StringIO()
        loop = openloop.OpenLoop(self.serve(body), "m", 1.0, 1, out, timeout_s=5)
        loop._one(0, 0.0)
        self.assertEqual((loop.count, json.loads(out.getvalue())["outcome"]), (1, "reset_before_headers"))

    def test_a_reset_after_the_status_keeps_its_phase(self):
        def body(h):
            h.send_response(200)
            h.send_header("Transfer-Encoding", "chunked")
            h.end_headers()
            h.wfile.write(b"5\r\nda")
            h.wfile.flush()
            h.connection.shutdown(openloop.socket.SHUT_RDWR)
        rec = openloop.stream_completion(self.serve(body), "m", "p", timeout_s=5)
        self.assertEqual((rec["status"], rec["outcome"]), (200, "reset_before_first_chunk"))

    def test_an_error_status_survives_a_body_that_is_reset(self):
        def body(h):
            h.send_response(503)
            h.send_header("Content-Length", "100")
            h.end_headers()
            h.wfile.flush()
            time.sleep(0.3)
            # A zero linger closes with a reset, which is what makes the body read raise rather than end.
            h.connection.setsockopt(openloop.socket.SOL_SOCKET, openloop.socket.SO_LINGER,
                                    struct.pack("ii", 1, 0))
            h.connection.close()
        rec = openloop.stream_completion(self.serve(body), "m", "p", timeout_s=5)
        self.assertEqual((rec["status"], rec["outcome"]), (503, "http_status"))
        self.assertIn("body unread", rec["error"])


class ConnectDeadline(unittest.TestCase):
    def test_a_resolver_that_never_answers_is_cut_at_the_total_deadline(self):
        def hang(*a, **kw):
            time.sleep(10)
        t0 = time.monotonic()
        with unittest.mock.patch.object(openloop.socket, "getaddrinfo", hang):
            rec = openloop.stream_completion("http://engine.invalid:8000", "m", "p", timeout_s=0.5)
        self.assertLess(time.monotonic() - t0, 2)
        self.assertEqual(rec["outcome"], "timeout_no_first_byte")
        self.assertIn("name resolution", rec["error"])

    def test_several_unreachable_addresses_share_one_deadline(self):
        # Each address once had a connect timeout of its own, so three silent addresses cost three timeouts.
        addrs = [(openloop.socket.AF_INET, openloop.socket.SOCK_STREAM, 6, "", ("10.255.255.1", 9))] * 3

        class Silent:
            def __init__(self, *a):
                self.timeout = None

            def settimeout(self, t):
                self.timeout = t

            def connect(self, addr):
                time.sleep(self.timeout)
                raise TimeoutError("timed out")

            def close(self):
                pass

        t0 = time.monotonic()
        with unittest.mock.patch.object(openloop.socket, "getaddrinfo", lambda *a, **kw: addrs), \
                unittest.mock.patch.object(openloop.socket, "socket", Silent):
            rec = openloop.stream_completion("http://engine:8000", "m", "p", timeout_s=0.6)
        self.assertLess(time.monotonic() - t0, 1.2)
        self.assertEqual(rec["outcome"], "timeout_no_first_byte")

    def test_a_refused_connect_is_still_refused(self):
        s = openloop.socket.socket()
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
        s.close()
        rec = openloop.stream_completion(f"http://127.0.0.1:{port}", "m", "p", timeout_s=2)
        self.assertEqual(rec["outcome"], "refused")


class LineScanning(unittest.TestCase):
    def test_a_long_line_in_small_fragments_costs_linear_time(self):
        # 4 MB in 1 kB fragments: rescanning and recopying the whole buffer per fragment costs seconds, one pass
        # over each fragment costs milliseconds.
        fragments = [b"x" * 1024] * 4096 + [b"\nend\n"]
        t0 = time.monotonic()
        lines = list(openloop.sse_lines(FakeResponse(fragments), FakeSocket(), time.monotonic() + 60))
        self.assertLess(time.monotonic() - t0, 0.5)
        self.assertEqual([len(x) for x in lines], [4 * 1024 * 1024, 3])

    def test_lines_split_across_fragments_and_several_in_one(self):
        lines = list(openloop.sse_lines(FakeResponse([b"da", b"ta: 1\nda", b"ta: 2\n\nta", b"il"]), FakeSocket(),
                                        time.monotonic() + 60))
        self.assertEqual(lines, [b"data: 1", b"data: 2", b"", b"tail"])


class Schedule(unittest.TestCase):
    def test_a_rate_that_never_reaches_the_horizon_is_refused(self):
        for rate in (0, 0.0, -1.0, math.nan, math.inf, -math.inf):
            with self.assertRaises(ValueError, msg=rate):
                openloop.schedule(rate, 1, 10.0)

    def test_a_horizon_that_is_never_reached_is_refused(self):
        for seconds in (math.inf, math.nan, -1.0):
            with self.assertRaises(ValueError, msg=seconds):
                openloop.schedule(2.0, 1, seconds)

    def test_a_positive_rate_schedules(self):
        offsets = openloop.schedule(2.0, 1, 10.0)
        self.assertTrue(offsets and all(0 < x < 10.0 for x in offsets))

    def test_the_cli_schedules_for_the_whole_run(self):
        # The CLI once built its schedule with the fixed 7,200 s horizon, so a longer run went silent after two hours.
        seen = {}
        real = openloop.OpenLoop

        class Spy(real):
            def __init__(self, *a, **kw):
                super().__init__(*a, **kw)
                seen["horizon_s"] = kw.get("horizon_s")
                self.offsets = []

        out = os.path.join(self.tmp(), "r.jsonl")
        with unittest.mock.patch.object(openloop, "OpenLoop", Spy), \
                unittest.mock.patch.object(openloop.time, "sleep", lambda s: None):
            openloop.main(["--url", "http://unused", "--model", "m", "--seconds", "9000", "--out", out])
        self.assertEqual(seen["horizon_s"], 9000.0)

    def tmp(self):
        import shutil
        import tempfile
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        return d


class Stop(unittest.TestCase):
    def test_stop_waits_for_a_worker_started_while_it_ran(self):
        # The scheduler is held inside the start of its worker while stop() runs, the window in which stop() used to
        # read an empty worker list and return before the worker it was about to miss had finished.
        loop = openloop.OpenLoop("http://unused", "m", 1.0, 1, io.StringIO(), timeout_s=5)
        loop.offsets = [0.0]
        done = {}

        def one(rid, scheduled):
            time.sleep(0.5)
            done["worker"] = time.monotonic()

        loop._one = one
        real = threading.Thread
        result = {}

        def stopper():
            result["open"] = loop.stop()
            result["returned"] = time.monotonic()

        class Held(real):
            def start(self):
                if self._target is one:
                    real(target=stopper, daemon=True).start()
                    time.sleep(0.3)
                super().start()

        with unittest.mock.patch.object(openloop.threading, "Thread", Held):
            loop.run(time.time())
        deadline = time.monotonic() + 10
        while "returned" not in result and time.monotonic() < deadline:
            time.sleep(0.05)
        self.assertIn("returned", result)
        self.assertEqual(result["open"], 0)
        self.assertIn("worker", done, "stop() returned before the worker it should have joined finished")
        self.assertLessEqual(done["worker"], result["returned"])


class SendsDoNotWaitForRecords(unittest.TestCase):
    def test_a_stalled_record_hand_off_does_not_delay_the_next_send(self):
        # The record lock is held, as a slow flush or on_record would hold it, while two sends fall due.
        loop = openloop.OpenLoop("http://unused", "m", 1.0, 1, io.StringIO(), timeout_s=5)
        loop.offsets = [0.0, 0.1]
        ran = [threading.Event(), threading.Event()]
        loop._one = lambda rid, scheduled: ran[rid].set()
        with loop.lock:
            th = threading.Thread(target=loop.run, args=(time.time(),), daemon=True)
            th.start()
            # Each worker signals once it has run, so the check waits for the workers, not only for the scheduler.
            sent_while_held = [e.wait(2.0) for e in ran]
        self.assertEqual(sent_while_held, [True, True])
        loop.stop()


class StubShutdown(unittest.TestCase):
    def test_an_idle_stub_exits_on_sigterm_without_waiting_for_grace(self):
        here = os.path.dirname(os.path.abspath(__file__))
        p = subprocess.Popen([sys.executable, "-B", os.path.join(here, "engine_stub.py"), "--revision", "good",
                              "--port", "0", "--grace", "20"], stdout=subprocess.PIPE, text=True, cwd=here)
        self.addCleanup(p.kill)
        ready = False
        for line in p.stdout:
            if "serving revision" in line:
                ready = True
                break
        # A stub that never served, or one SIGTERM killed outright, would also exit fast, so both are ruled out.
        self.assertTrue(ready, "the stub exited before it served")
        t0 = time.monotonic()
        p.send_signal(signal.SIGTERM)
        rc = p.wait(timeout=25)
        self.assertLess(time.monotonic() - t0, 5)
        self.assertEqual(rc, 0)


class CompletionOrder(unittest.TestCase):
    def test_on_record_sees_records_in_seq_order(self):
        server, url = stub(chunk_delay=0.0)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        seen = []
        out = io.StringIO()
        loop = openloop.OpenLoop(url, "m", 1.0, 1, out, timeout_s=5, on_record=lambda r: seen.append(r["seq"]))
        ths = [threading.Thread(target=loop._one, args=(i, 0.0)) for i in range(8)]
        for th in ths:
            th.start()
        for th in ths:
            th.join()
        self.assertEqual(seen, list(range(8)))
        self.assertEqual([json.loads(line)["seq"] for line in out.getvalue().splitlines()], list(range(8)))

    def test_requests_sent_at_one_instant_share_one_window(self):
        # The bad request sorts first; judged from the good one, the window would have dropped it.
        recs = [dict(sent=1.0, correct=False), dict(sent=1.0, correct=True), dict(sent=100.0, correct=True)]
        self.assertEqual(detector.sustained_from(recs, 0.0, 10.0, observed_until=200.0), 100.0)

    def test_replay_follows_seq_over_end_times(self):
        # Two incorrect answers fire a k=2 detector only if no correct one comes between them.
        # Live, the detector took a, b, c; by (end, id) the correct c would sit between a and b.
        recs = [dict(id=1, end=1.0, seq=0, outcome="complete", correct=False),
                dict(id=2, end=1.2, seq=1, outcome="complete", correct=False),
                dict(id=3, end=1.1, seq=2, outcome="complete", correct=True)]
        self.assertEqual(detector.replay(recs, 0.0, k=2), (1.2, [1, 2]))
        legacy = [{k: v for k, v in r.items() if k != "seq"} for r in recs]
        self.assertEqual(detector.replay(legacy, 0.0, k=2), (None, None))


if __name__ == "__main__":
    unittest.main()
