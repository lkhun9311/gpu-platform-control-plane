"""Pins the open-loop client's reading, scheduling and shutdown, and the detector's replay order.

    cd hack/eks-serve/rollback-case && python3 -m unittest test_openloop
"""

import io
import json
import math
import os
import signal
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


class Schedule(unittest.TestCase):
    def test_a_rate_that_never_reaches_the_horizon_is_refused(self):
        for rate in (0, 0.0, -1.0, math.nan, math.inf, -math.inf):
            with self.assertRaises(ValueError, msg=rate):
                openloop.schedule(rate, 1, 10.0)

    def test_a_positive_rate_schedules(self):
        offsets = openloop.schedule(2.0, 1, 10.0)
        self.assertTrue(offsets and all(0 < x < 10.0 for x in offsets))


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
        started = []
        loop._one = lambda rid, scheduled: started.append(rid)
        with loop.lock:
            th = threading.Thread(target=loop.run, args=(time.time(),), daemon=True)
            th.start()
            th.join(1.0)
            sent_while_held = sorted(started)
        self.assertEqual(sent_while_held, [0, 1])
        loop.stop()


class StubShutdown(unittest.TestCase):
    def test_an_idle_stub_exits_on_sigterm_without_waiting_for_grace(self):
        here = os.path.dirname(os.path.abspath(__file__))
        p = subprocess.Popen([sys.executable, "-B", os.path.join(here, "engine_stub.py"), "--revision", "good",
                              "--port", "0", "--grace", "20"], stdout=subprocess.PIPE, text=True, cwd=here)
        self.addCleanup(p.kill)
        for line in p.stdout:
            if "serving revision" in line:
                break
        t0 = time.monotonic()
        p.send_signal(signal.SIGTERM)
        p.wait(timeout=25)
        self.assertLess(time.monotonic() - t0, 5)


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
