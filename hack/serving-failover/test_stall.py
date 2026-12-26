"""Tests for stall.py on real processes, told apart by a cgroup file this test writes in place of the kernel's."""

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
sys.path.insert(0, HERE)
import stall  # noqa: E402

CID = "ab" * 32
OTHER = "cd" * 32


class Stall(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.addCleanup(setattr, stall, "PROC", stall.PROC)
        self.proc = stall.PROC = tmp.name

    def start(self, cid):
        p = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"])
        self.addCleanup(p.wait)
        self.addCleanup(p.kill)
        d = os.path.join(self.proc, str(p.pid))
        os.makedirs(d)
        with open(os.path.join(d, "cgroup"), "w") as f:
            f.write(f"0::/../kubepods-podx.slice/cri-containerd-{cid}.scope\n")
        os.symlink(f"/proc/{p.pid}/stat", os.path.join(d, "stat"))
        return p.pid

    def state(self, pid):
        with open(f"/proc/{pid}/stat") as f:
            return f.read().rsplit(")", 1)[1].split()[0]

    def test_every_process_of_the_container_stops_and_goes_on_and_no_other(self):
        a, b, other = self.start(CID), self.start(CID), self.start(OTHER)
        self.assertEqual(stall.drive(CID, True), ({a: True, b: True}, True))
        self.assertEqual([self.state(p) == "T" for p in (a, b, other)], [True, True, False])
        self.assertEqual(stall.processes(CID), {a: True, b: True})
        self.assertEqual(stall.drive(CID, False), ({a: False, b: False}, True))
        self.assertNotIn("T", [self.state(p) for p in (a, b)])

    def test_a_number_that_became_another_process_is_not_signalled(self):
        mine, other = self.start(CID), self.start(OTHER)
        look, looks = stall.processes, []

        def stale(cid):
            # The first look still names the number under which another process now runs.
            looks.append(cid)
            return {**look(cid), **({other: False} if len(looks) == 1 else {})}
        self.addCleanup(setattr, stall, "processes", look)
        stall.processes = stale
        self.assertEqual(stall.drive(CID, True), ({mine: True}, True))
        self.assertEqual([self.state(p) == "T" for p in (mine, other)], [True, False])

    def test_a_container_with_no_process_is_not_frozen(self):
        self.assertEqual(stall.drive(CID, True, limit_s=0.2), ({}, False))

    def test_a_short_id_is_refused(self):
        for args in (["freeze", ""], ["freeze", "ab"], ["kill", CID]):
            r = subprocess.run([sys.executable, os.path.join(HERE, "stall.py"), *args], capture_output=True, text=True, timeout=30)
            self.assertEqual(r.returncode, 2)


class Direct(unittest.TestCase):
    """The question run.sh asks the engine itself, against a server that answers, refuses or keeps silent."""

    def test_silence_a_refusal_and_a_token_are_told_apart(self):
        class H(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                if self.path == "/silent":
                    time.sleep(3)
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'data: {"choices":[{"delta":{"content":"x"}}]}\n\ndata: [DONE]\n\n' if self.path == "/ok" else b"data: [DONE]\n\n")

            def log_message(self, *a):
                pass
        srv = http.server.ThreadingHTTPServer(("localhost", 0), H)
        srv.daemon_threads = True
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)

        def ask(url):
            r = subprocess.run(["bash", "-c", f'. {HERE}/lib.sh; python3 -c "$DIRECT_PROBE" {url} m 1'], capture_output=True, text=True, timeout=30)
            return json.loads(r.stdout)
        base = f"http://localhost:{srv.server_port}"
        self.assertIs(ask(base + "/ok")["token"], True)
        self.assertIs(ask(base + "/empty")["token"], False)
        self.assertIn("timed out", ask(base + "/silent")["error"])
        self.assertIn("refused", ask("http://localhost:1/")["error"])


if __name__ == "__main__":
    unittest.main()
