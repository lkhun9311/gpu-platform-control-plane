"""Tests for load.py against a server that answers each way a request can end, and for watch.py's end of input."""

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
import load  # noqa: E402
import score  # noqa: E402


def chunk(**kw):
    return "data: " + json.dumps(kw) + "\n\n"


def answer(text="4", rid="x"):
    return (chunk(id=rid, choices=[{"delta": {"content": text}}]) + chunk(id=rid, choices=[{"delta": {}, "finish_reason": "stop"}])
            + chunk(id=rid, choices=[], usage={"completion_tokens": 1}))


DONE = "data: [DONE]\n\n"


class Server(http.server.BaseHTTPRequestHandler):
    count = 0

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        how = body["messages"][0]["content"]
        type(self).count += 1
        rid = f"c{type(self).count}"
        if how == "refuse":
            self.send_error(502)
            return
        self.send_response(200)
        self.send_header("X-Request-Id", rid)
        self.end_headers()
        self.wfile.write({
            "good": answer(rid=rid) + DONE, "wrong": answer("5", rid) + DONE, "long": answer("4" + " " * 100 + "5", rid) + DONE, "cut": answer(rid=rid),
            "twice": answer(rid=rid) + DONE + answer(rid=rid) + DONE,
            "event": answer(rid=rid) + chunk(error={"message": "engine died"}) + DONE,
            "bad": "data: {not json\n\n", "stall": chunk(id=rid, choices=[{"delta": {"content": "4"}}]),
            "done-then-stall": answer(rid=rid) + DONE}[how].encode())
        self.wfile.flush()
        if how.endswith("stall"):
            time.sleep(3)

    def log_message(self, *a):
        pass


class Load(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = http.server.ThreadingHTTPServer(("localhost", 0), Server)
        cls.server.daemon_threads = True
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.url = f"http://localhost:{cls.server.server_port}/"

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def load(self, questions, *args, url=None):
        r = subprocess.run([sys.executable, os.path.join(HERE, "load.py"), "--url", url or self.url, "--key", "k", "--model", "m",
                            "--questions", json.dumps(questions), "--timeout-s", "1", *args], capture_output=True, text=True, timeout=60)
        self.assertEqual(r.returncode, 0, r.stderr)
        return [json.loads(x) for x in r.stdout.splitlines()]

    def test_every_way_a_request_ends_leaves_one_record_of_its_class(self):
        want = {"good": "complete", "wrong": "wrong", "long": "wrong", "refuse": "failed", "cut": "truncated", "twice": "duplicated",
                "event": "interrupted", "bad": "interrupted", "stall": "interrupted", "done-then-stall": "complete"}
        rows = self.load([[k, "4"] for k in want], "--interval-s", "0.05", "--duration-s", str(0.05 * len(want) - 0.02))
        recs = [r for r in rows if "seq" in r]
        self.assertEqual(sorted(r["seq"] for r in recs), list(range(len(want))))
        score.classes_of(recs)
        self.assertEqual({list(want)[r["seq"]]: r["class"] for r in recs}, want)
        self.assertEqual(rows[-1], {"end": True, "scheduled": len(want), "records": len(want)})

    def test_a_request_that_cannot_be_built_is_a_record_and_not_a_hang(self):
        rows = self.load([["good", "4"]], "--interval-s", "0.05", "--duration-s", "0.08", url="not a url")
        self.assertEqual([(r["status"], bool(r["error"]), bool(r["sent"])) for r in rows if "seq" in r], [(None, True, True)] * 2)
        self.assertEqual(rows[-1]["records"], 2)

    def test_the_load_goes_on_while_requests_hang(self):
        rows = self.load([["stall", "4"]], "--interval-s", "0.1", "--duration-s", "0.5")
        self.assertTrue(all(r["sent"] - r["sched"] < 0.1 for r in rows if "seq" in r), rows)

    def test_a_question_is_kept_by_the_rule_its_answers_are_scored_by(self):
        kinds = ["good", "wrong", "long", "refuse", "cut", "twice", "event", "bad", "stall", "done-then-stall"]
        self.assertEqual(self.load([[k, "4"] for k in kinds], "--calibrate"), [[["good", "4"], ["done-then-stall", "4"]]])
        base = {"status": 200, "error": None, "stream_error": None, "dones": 1, "finishes": 1, "tokens": 1, "ids": ["a"], "text": "4", "expected": "4"}
        for over in ({}, {"finishes": 0}, {"tokens": 0}, {"dones": 0}, {"dones": 2}, {"finishes": 2}, {"ids": ["a", "b"]}, {"error": "late"},
                     {"stream_error": "x"}, {"status": 502}, {"text": "5"}, {"ids": []}):
            self.assertEqual(load.whole({**base, **over}), score.classify({**base, **over}) == "complete", over)

    def test_calibration_keeps_what_the_engine_answers_right(self):
        self.assertEqual(self.load([["good", "4"], ["wrong", "4"], ["refuse", "4"], ["good", "9"]], "--calibrate"), [[["good", "4"]]])


class Deadline(unittest.TestCase):
    def test_an_answer_that_ended_past_the_deadline_is_late_though_the_timer_was_later(self):
        for took, error in ((0.5, None), (1.5, "took 1.500 s, more than 1 s")):
            got = []
            out = load.Outcome(0, 0.0, 1, ["q", "4"], sink=got.append)
            out.rec.update(sent=100.0, status=200, dones=1, finishes=1, tokens=1, text="4")
            out.done_at = 100.0 + took
            out.finish()
            self.assertEqual((got[0]["error"], score.classify(got[0])), (error, "interrupted" if error else "complete"))


class Watch(unittest.TestCase):
    def watch(self, text):
        r = subprocess.run([sys.executable, os.path.join(HERE, "watch.py"), "pod"], input=text, capture_output=True, text=True, timeout=30)
        return [json.loads(x) for x in r.stdout.splitlines()]

    def test_an_event_cut_off_is_stamped_with_when_it_began(self):
        with tempfile.TemporaryFile("w+") as out:
            p = subprocess.Popen([sys.executable, os.path.join(HERE, "watch.py"), "pod"], stdin=subprocess.PIPE, stdout=out, text=True)
            p.stdin.write('{"type": "ADDED",\n')
            p.stdin.flush()
            time.sleep(1.5)
            p.stdin.close()
            p.wait(timeout=30)
            out.seek(0)
            last = [json.loads(x) for x in out][-1]
        self.assertGreater(last["truncated"] - last["since"], 1.0)

    def test_an_api_error_is_not_an_object(self):
        rows = self.watch('{"type": "ERROR", "object": {"kind": "Status", "message": "too old"}}\n')
        self.assertEqual([k for r in rows for k in ("start", "error", "end", "t") if k in r], ["start", "error", "end"])

    def test_a_pod_says_when_its_engine_started(self):
        ev = {"type": "MODIFIED", "object": {"metadata": {"name": "a", "uid": "u"}, "spec": {"nodeName": "n"},
                                             "status": {"containerStatuses": [{"state": {"running": {}}}]}}}
        self.assertFalse(self.watch(json.dumps(ev))[1]["started"])
        ev["object"]["status"]["containerStatuses"][0]["state"]["running"]["startedAt"] = "x"
        self.assertTrue(self.watch(json.dumps(ev))[1]["started"])


if __name__ == "__main__":
    unittest.main()
