"""The pipeline around the gate: references, rendering, the metrics reader, the record's recheck, and the load client
against an in-process gateway stand-in that splits requests the way RoundRobin does."""

import contextlib
import http.server
import io
import itertools
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import loadgen  # noqa: E402
import metrics  # noqa: E402
import modelref  # noqa: E402
import release  # noqa: E402
import render  # noqa: E402

REPO = os.path.abspath(os.path.join(HERE, "..", ".."))
REFS = os.path.join(REPO, "config", "model-release", "models", "stub-chat")


def parse_subset(text):
    """Reads back the YAML subset render.to_yaml writes: nested mappings, two-space indents, JSON scalars.

    PyYAML is not installed where hack/python-ci.sh runs, and this subset is all the renderer can produce.
    """
    root = {}
    stack = [(-1, root)]
    for line in text.splitlines():
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        key, _, value = line.strip().partition(": ") if ": " in line else (line.strip()[:-1], "", "")
        key = json.loads(key) if key.startswith('"') else key
        while stack[-1][0] >= indent:
            stack.pop()
        if value:
            stack[-1][1][key] = json.loads(value)
        else:
            child = {}
            stack[-1][1][key] = child
            stack.append((indent, child))
    return root


class References(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.root, "art", "sub"))
        for name, body in (("config.json", b"{}\n"), ("sub/w.bin", b"weights")):
            with open(os.path.join(self.root, "art", name), "wb") as f:
                f.write(body)
        self.ref = modelref.make("m", "r1", "stub://profile?tokens=4", "art", self.root)

    def tearDown(self):
        shutil.rmtree(self.root)

    def test_a_fresh_reference_verifies(self):
        self.assertEqual(modelref.verify(self.ref, self.root), [])

    def test_a_changed_file_fails(self):
        with open(os.path.join(self.root, "art", "sub", "w.bin"), "wb") as f:
            f.write(b"weightz")
        problems = modelref.verify(self.ref, self.root)
        self.assertTrue(any("sub/w.bin: sha256" in p for p in problems), problems)

    def test_an_unlisted_file_fails(self):
        with open(os.path.join(self.root, "art", "extra"), "wb") as f:
            f.write(b"x")
        self.assertTrue(any("not in the manifest" in p for p in modelref.verify(self.ref, self.root)))

    def test_an_edited_list_no_longer_matches_its_digest(self):
        self.ref["files"] = self.ref["files"][:1]
        problems = modelref.verify(self.ref, self.root)
        self.assertTrue(any("manifestSha256" in p for p in problems), problems)

    def test_the_digest_ignores_list_order(self):
        self.assertEqual(modelref.manifest_digest(self.ref["files"]),
                         modelref.manifest_digest(list(reversed(self.ref["files"]))))

    def test_a_path_leaving_the_root_is_refused(self):
        bad = dict(self.ref, files=[{"path": "../x", "sha256": "0", "bytes": 1}])
        path = os.path.join(self.root, "bad.json")
        with open(path, "w") as f:
            json.dump(bad, f)
        with self.assertRaises(modelref.RefError):
            modelref.load(path)

    def test_the_committed_references_verify(self):
        for name in ("r1", "r2", "r3"):
            ref = modelref.load(os.path.join(REFS, name + ".json"))
            self.assertEqual(modelref.verify(ref, REPO), [], name)


class Rendering(unittest.TestCase):
    def setUp(self):
        self.ref = modelref.load(os.path.join(REFS, "r2.json"))

    def test_canary_serves_the_same_model_beside_stable(self):
        stable = render.render(self.ref, "stable", "stub-chat", "serving", "img", "p")
        canary = parse_subset(render.document(render.render(self.ref, "canary", "stub-chat", "serving", "img", "p")))
        self.assertEqual(canary["metadata"]["name"], "stub-chat-canary")
        self.assertEqual(canary["spec"]["model"]["name"], stable["spec"]["model"]["name"])
        self.assertEqual(canary["spec"]["routing"]["policy"], "RoundRobin")
        self.assertEqual(stable["spec"]["routing"]["policy"], "RoundRobin")
        self.assertEqual(canary["metadata"]["annotations"][render.ANN + "manifest-sha256"], self.ref["manifestSha256"])
        self.assertEqual(canary["spec"]["model"]["storageUri"], self.ref["storageUri"])

    def test_the_committed_stable_manifest_is_what_render_produces(self):
        # A hand edit to stable.yaml would serve something no reference names.
        with open(os.path.join(REPO, "config", "model-release", "serving", "stable.yaml")) as f:
            text = f.read()
        rev = parse_subset(text)["metadata"]["annotations"][render.ANN + "ref"]
        rendered = io.StringIO()
        with contextlib.redirect_stdout(rendered):
            release.main(["render", "--ref", os.path.join(REPO, rev), "--role", "stable", "--base", "stub-chat",
                          "--namespace", "serving", "--image", "benchharness:model-release"])
        self.assertEqual(text, rendered.getvalue())


class Metrics(unittest.TestCase):
    def test_labels_with_escapes_and_timestamps(self):
        s = metrics.parse('# c\nx_total{a="q\\"uote",b="back\\\\slash"} 3 1700000000\ny 2.5\n')
        self.assertEqual(s, [("x_total", {"a": 'q"uote', "b": "back\\slash"}, 3.0), ("y", {}, 2.5)])

    def test_a_broken_line_is_an_error_not_a_smaller_number(self):
        for text in ('x{a="1" 3\n', "x{a=1} 3\n", "x 1 2 3\n", "x NaN\n", "x{a=\"1\" b=\"2\"} 1\n"):
            with self.assertRaises(ValueError, msg=text):
                metrics.parse(text)

    def test_total_sums_matching_series_and_tells_absent_from_zero(self):
        s = metrics.parse('r{code="200",t="a"} 3\nr{code="500",t="a"} 1\nr{code="200",t="b"} 7\nz{t="a"} 0\n')
        self.assertEqual(metrics.total(s, "r", {"t": "a"}), 4)
        self.assertEqual(metrics.total(s, "z", {"t": "a"}), 0)
        self.assertIsNone(metrics.total(s, "r", {"t": "c"}))


class FakeGateway:
    """Routes requests alternately to two named backends, as RoundRobin does, and serves what the real gateway
    serves for them: the routing header, a diagnostics entry per request id, and the counters on /metrics."""

    def __init__(self, backends):
        self.backends = backends
        self.turn = itertools.cycle(sorted(backends))
        self.lock = threading.Lock()
        self.entries = {}
        self.requests = 0
        gw = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def do_GET(self):
                if self.path == "/metrics":
                    with gw.lock:
                        body = (f'gpuaas_gateway_requests_total{{code="200",model="stub-chat",tenant="tenant-a"}} '
                                f"{gw.requests}\n").encode()
                    return self._send(200, body, "text/plain")
                rid = self.path[len(loadgen.DIAG_PATH):]
                with gw.lock:
                    entry = gw.entries.get(rid)
                if entry is None:
                    return self._send(404, b"{}", "application/json")
                return self._send(200, json.dumps(entry).encode(), "application/json")

            def do_POST(self):
                t0 = time.monotonic()
                self.rfile.read(int(self.headers["Content-Length"]))
                rid = self.headers["X-Request-Id"]
                with gw.lock:
                    name = next(gw.turn)
                ttft_s, status = gw.backends[name]
                first = None
                if status != 200:
                    self._send(status, b'{"error":"x"}', "application/json", {"X-Routing-Backend": name})
                else:
                    time.sleep(ttft_s)
                    chunk = json.dumps({"model": "stub-chat", "choices": [{"delta": {"content": "a"}}]})
                    body = f"data: {chunk}\n\ndata: [DONE]\n\n".encode()
                    first = round((time.monotonic() - t0) * 1000, 3)
                    self._send(200, body, "text/event-stream", {"X-Routing-Backend": name})
                with gw.lock:
                    gw.requests += 1
                    gw.entries[rid] = {"requestId": rid, "status": status, "backend": name, "firstContentMs": first,
                                       "cutShort": ""}

            def _send(self, code, body, ctype, headers=None):
                self.send_response(code)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(body)))
                for k, v in (headers or {}).items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(body)

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


class ReleaseHarness(unittest.TestCase):
    """load, scrape, decide and recheck through release.py, against the stand-in; no cluster is involved."""

    STABLE, CANARY = "serving/stub-chat", "serving/stub-chat-canary"

    def setUp(self):
        self.dir = tempfile.mkdtemp()

    def tearDown(self):
        shutil.rmtree(self.dir)

    def run_release(self, canary_ttft_s, canary_status, canary_ref="r2.json", artifacts_root=None):
        gw = FakeGateway({self.STABLE: (0.0, 200), self.CANARY: (canary_ttft_s, canary_status)})
        self.addCleanup(gw.close)
        p = lambda name: os.path.join(self.dir, name)  # noqa: E731
        self.assertEqual(release.main(["scrape", "--url", gw.url + "/metrics", "--out", p("before.json")]), 0)
        self.assertEqual(release.main(["load", "--url", gw.url + "/v1/chat/completions", "--diag-base", gw.url,
                                       "--key", "key-a", "--model", "stub-chat", "--run-id", "t", "--requests", "40",
                                       "--concurrency", "4", "--rows", p("rows.jsonl"), "--window", p("window.json")]), 0)
        self.assertEqual(release.main(["scrape", "--url", gw.url + "/metrics", "--out", p("after.json")]), 0)
        args = ["decide", "--rows", p("rows.jsonl"), "--window", p("window.json"), "--before", p("before.json"),
                "--after", p("after.json"), "--stable-ref", os.path.join(REFS, "r1.json"),
                "--canary-ref", os.path.join(REFS, canary_ref), "--stable-backend", self.STABLE,
                "--canary-backend", self.CANARY, "--tenant", "tenant-a", "--out", p("record.json"),
                "--thresholds", json.dumps({"minSamplesPerArm": 20, "ttftSloMs": 150})]
        if artifacts_root is not None:
            args += ["--artifacts-root", artifacts_root]
        self.assertEqual(release.main(args), 0)
        with open(p("record.json")) as f:
            return json.load(f), p

    def recheck(self, p):
        return release.main(["recheck", "--record", p("record.json"), "--rows", p("rows.jsonl"),
                             "--window", p("window.json"), "--before", p("before.json"), "--after", p("after.json")])


class FrozenArtifacts(ReleaseHarness):
    """The files a reference lists are copied with it, and the decision verifies the copy, not the working tree."""

    def make_root(self):
        root = os.path.join(self.dir, "repo")
        os.makedirs(os.path.join(root, "art", "sub"))
        for name, body in (("config.json", b"{}\n"), ("sub/w.bin", b"weights")):
            with open(os.path.join(root, "art", name), "wb") as f:
                f.write(body)
        return root, modelref.make("m", "r1", "stub://profile?tokens=4", "art", root)

    def test_the_copy_verifies_and_outlives_a_change_to_the_source(self):
        root, ref = self.make_root()
        dest = os.path.join(self.dir, "snap")
        self.assertEqual(modelref.snapshot(ref, root, dest), [])
        with open(os.path.join(root, "art", "sub", "w.bin"), "wb") as f:
            f.write(b"weightz")
        self.assertNotEqual(modelref.verify(ref, root), [])
        self.assertEqual(modelref.verify(ref, dest), [])

    def test_a_source_changed_before_the_copy_fails_the_copy(self):
        root, ref = self.make_root()
        with open(os.path.join(root, "art", "config.json"), "wb") as f:
            f.write(b"{ }\n")
        problems = modelref.snapshot(ref, root, os.path.join(self.dir, "snap"))
        self.assertTrue(any("config.json" in p for p in problems), problems)

    def test_an_absolute_artifact_root_is_refused(self):
        path = os.path.join(self.dir, "abs.json")
        with open(os.path.join(REFS, "r1.json")) as f:
            ref = json.load(f)
        ref["artifactRoot"] = "/etc"
        with open(path, "w") as f:
            json.dump(ref, f)
        with self.assertRaises(modelref.RefError):
            modelref.load(path)

    def test_snapshot_artifacts_copies_the_committed_references(self):
        dest = os.path.join(self.dir, "snap")
        with contextlib.redirect_stdout(io.StringIO()):
            code = release.main(["snapshot-artifacts", "--to", dest, os.path.join(REFS, "r1.json"),
                                 os.path.join(REFS, "r2.json")])
        self.assertEqual(code, 0)
        self.assertTrue(os.path.isfile(os.path.join(dest, modelref.load(os.path.join(REFS, "r2.json"))["artifactRoot"],
                                                    "config.json")))

    def test_decide_refuses_references_whose_files_no_longer_match(self):
        # An empty artifacts root holds none of the listed files, as a tampered or missing copy would not.
        empty = os.path.join(self.dir, "empty")
        os.makedirs(empty)
        with self.assertRaises(AssertionError), contextlib.redirect_stderr(io.StringIO()):
            self.run_release(0.0, 200, artifacts_root=empty)
        self.assertFalse(os.path.exists(os.path.join(self.dir, "record.json")))

    def test_decide_verifies_under_the_given_root(self):
        dest = os.path.join(self.dir, "snap")
        with contextlib.redirect_stdout(io.StringIO()):
            release.main(["snapshot-artifacts", "--to", dest, os.path.join(REFS, "r1.json"),
                          os.path.join(REFS, "r2.json")])
        rec, _ = self.run_release(0.0, 200, artifacts_root=dest)
        self.assertEqual(rec["verdict"], "promote", rec["reasons"])


class EndToEnd(ReleaseHarness):
    def test_a_good_canary_is_promoted_and_the_record_rechecks(self):
        rec, p = self.run_release(0.0, 200)
        self.assertEqual(rec["verdict"], "promote", rec["reasons"])
        self.assertEqual(rec["arms"]["canary"]["rows"], 20)
        self.assertEqual(rec["inputs"]["refs"]["canary"]["revision"], "r2")
        self.assertEqual(self.recheck(p), 0)

    def test_a_slow_canary_is_rolled_back(self):
        rec, _ = self.run_release(0.2, 200)
        self.assertEqual(rec["verdict"], "rollback", rec["reasons"])
        self.assertEqual([r["code"] for r in rec["reasons"]], ["canary-ttft-regression"])

    def test_an_erroring_canary_is_rolled_back(self):
        rec, _ = self.run_release(0.0, 500)
        self.assertEqual(rec["verdict"], "rollback", rec["reasons"])
        self.assertEqual(rec["arms"]["canary"]["errors"], 20)

    def test_a_candidate_serving_another_model_name_is_refused(self):
        other = os.path.join(self.dir, "other.json")
        with open(os.path.join(REFS, "r2.json")) as f:
            ref = json.load(f)
        ref["name"] = "other-model"
        with open(other, "w") as f:
            json.dump(ref, f)
        rec, _ = self.run_release(0.0, 200, canary_ref=other)
        self.assertEqual(rec["verdict"], "refused")
        self.assertIn("model-name-differs", [r["code"] for r in rec["reasons"]])

    def test_recheck_catches_an_edited_input_or_verdict(self):
        rec, p = self.run_release(0.0, 200)
        with open(p("rows.jsonl")) as f:
            rows = f.readlines()
        with open(p("rows.jsonl"), "w") as f:
            f.writelines(rows[:-1])
        self.assertEqual(self.recheck(p), 1)
        with open(p("rows.jsonl"), "w") as f:
            f.writelines(rows)
        self.assertEqual(self.recheck(p), 0)
        rec["verdict"] = "rollback"
        release.write_json(p("record.json"), rec)
        self.assertEqual(self.recheck(p), 1)

    def test_recheck_catches_an_edit_the_gate_does_not_read(self):
        # The client's own TTFT is not a gate input, so only the file digest can tell this rows file from the original.
        _, p = self.run_release(0.0, 200)
        rows = loadgen.read_rows(p("rows.jsonl"))
        rows[0]["clientTtftMs"] = 12345.0
        loadgen._write_rows(p("rows.jsonl"), rows)
        self.assertEqual(self.recheck(p), 1)

    def test_a_missing_after_scrape_refuses_through_the_cli(self):
        gw = FakeGateway({self.STABLE: (0.0, 200), self.CANARY: (0.0, 200)})
        self.addCleanup(gw.close)
        p = lambda name: os.path.join(self.dir, name)  # noqa: E731
        release.main(["scrape", "--url", gw.url + "/metrics", "--out", p("before.json")])
        release.main(["load", "--url", gw.url + "/v1/chat/completions", "--diag-base", gw.url, "--key", "k",
                      "--model", "stub-chat", "--run-id", "m", "--requests", "40", "--rows", p("rows.jsonl"),
                      "--window", p("window.json")])
        rc = release.main(["decide", "--rows", p("rows.jsonl"), "--window", p("window.json"),
                           "--before", p("before.json"), "--after", p("after.json"),
                           "--stable-ref", os.path.join(REFS, "r1.json"), "--canary-ref", os.path.join(REFS, "r2.json"),
                           "--stable-backend", self.STABLE, "--canary-backend", self.CANARY, "--tenant", "tenant-a",
                           "--out", p("record.json"), "--thresholds", json.dumps({"minSamplesPerArm": 20})])
        self.assertEqual(rc, 0)
        with open(p("record.json")) as f:
            rec = json.load(f)
        self.assertEqual(rec["verdict"], "refused")
        self.assertIn("metrics-missing", [r["code"] for r in rec["reasons"]])


class Guard(unittest.TestCase):
    def test_only_stable_routed_failures_fail_the_guard(self):
        s = "serving/stub-chat"
        rows = [{"id": "a", "status": 200, "done": True, "error": None, "backendHeader": s},
                {"id": "b", "status": 502, "done": False, "error": None, "backendHeader": "serving/stub-chat-canary"},
                {"id": "c", "status": None, "done": False, "error": "refused", "backendHeader": None}]
        out = release.guard_summary(rows, s)
        self.assertEqual((out["stableFailures"], out["otherRoutedFailures"], out["unroutedFailures"]), (0, 1, 1))
        rows[0]["status"] = 500
        self.assertEqual(release.guard_summary(rows, s)["stableFailures"], 1)

    def test_settle_waits_for_every_named_backend(self):
        gw = FakeGateway({"serving/a": (0.0, 200), "serving/b": (0.0, 200)})
        self.addCleanup(gw.close)
        url = gw.url + "/v1/chat/completions"
        self.assertEqual(loadgen.settle(url, "k", "m", ["serving/a", "serving/b"], "s", 5.0, 10.0),
                         {"serving/a", "serving/b"})
        # A backend the gateway never routes to is not seen, so the window is not opened on one arm.
        seen = loadgen.settle(url, "k", "m", ["serving/a", "serving/missing"], "s2", 5.0, 1.0)
        self.assertNotIn("serving/missing", seen)

    def test_guard_stops_on_its_file(self):
        gw = FakeGateway({"serving/stub-chat": (0.0, 200)})
        self.addCleanup(gw.close)
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        stop = os.path.join(d, "stop")
        threading.Timer(0.3, lambda: open(stop, "w").close()).start()
        rows, by_deadline = loadgen.guard(gw.url + "/v1/chat/completions", "k", "stub-chat", "g", 2, 5.0, stop, 10.0,
                                          os.path.join(d, "rows.jsonl"))
        self.assertFalse(by_deadline)
        self.assertGreater(len(rows), 0)
        self.assertTrue(all(r["status"] == 200 and r["done"] for r in rows))


if __name__ == "__main__":
    unittest.main()


class ActionGate(ReleaseHarness):
    """release.py action is the only path to a promotion: a promote record must also recheck against its files."""

    def action(self, p, record=None):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rc = release.main(["action", "--record", record or p("record.json"), "--rows", p("rows.jsonl"),
                               "--window", p("window.json"), "--before", p("before.json"), "--after", p("after.json")])
        self.assertEqual(rc, 0)
        return json.loads(out.getvalue().strip().splitlines()[-1])

    def test_a_promote_record_that_rechecks_promotes(self):
        rec, p = self.run_release(0.0, 200)
        self.assertEqual(rec["verdict"], "promote", rec["reasons"])
        self.assertEqual(self.action(p)["action"], "promote")

    def test_a_promote_record_whose_inputs_changed_removes_the_canary(self):
        _, p = self.run_release(0.0, 200)
        rows = loadgen.read_rows(p("rows.jsonl"))
        # A value no fast stand-in request can have, so the edit always changes the file.
        rows[0]["clientTtftMs"] = (rows[0]["clientTtftMs"] or 0) + 100000.0
        loadgen._write_rows(p("rows.jsonl"), rows)
        got = self.action(p)
        self.assertEqual(got["action"], "remove-canary")
        self.assertIn("recheck failed", got["reason"])

    def test_a_promote_record_with_a_missing_input_removes_the_canary(self):
        _, p = self.run_release(0.0, 200)
        os.remove(p("after.json"))
        self.assertEqual(self.action(p)["action"], "remove-canary")

    def test_an_edited_verdict_does_not_promote(self):
        rec, p = self.run_release(0.2, 200)
        self.assertEqual(rec["verdict"], "rollback")
        rec["verdict"] = "promote"
        release.write_json(p("record.json"), rec)
        self.assertEqual(self.action(p)["action"], "remove-canary")

    def test_a_rollback_or_unreadable_record_removes_the_canary(self):
        _, p = self.run_release(0.2, 200)
        self.assertEqual(self.action(p)["action"], "remove-canary")
        with open(p("broken.json"), "w") as f:
            f.write("{")
        self.assertEqual(self.action(p, p("broken.json"))["action"], "remove-canary")


def scrape(at, requests, fallbacks):
    """A gateway scrape whose counters an absent series leaves at zero, as the gateway exports them."""
    lines = [f'gpuaas_gateway_requests_total{{code="200",model="stub-chat",tenant="tenant-a"}} {requests}']
    if fallbacks:
        lines.append(f'gpuaas_gateway_backend_fallbacks_total{{model="stub-chat",tenant="tenant-a"}} {fallbacks}')
    return {"at": at, "url": "u", "status": 200, "text": "\n".join(lines) + "\n"}


class GuardAttribution(unittest.TestCase):
    """A fallback answers under the first backend's name, so a guard with one cannot say which backend served a row."""
    S = "serving/stub-chat"
    RUNS = os.path.join(HERE, "runs")

    def rows(self, n):
        return [{"id": f"g{i}", "seq": i, "sent": 10.0 + i, "ended": 10.5 + i, "status": 200, "done": True,
                 "error": None, "backendHeader": self.S} for i in range(n)]

    def attribution(self, before, after, n=4):
        return release.guard_attribution(self.rows(n), before, after, "tenant-a", "stub-chat")

    def test_no_fallback_between_bracketing_scrapes_is_exact(self):
        self.assertEqual(self.attribution(scrape(5.0, 10, 0), scrape(20.0, 14, 0))["attribution"], "exact")

    def test_one_fallback_makes_it_ambiguous(self):
        out = self.attribution(scrape(5.0, 10, 2), scrape(20.0, 14, 3))
        self.assertEqual((out["attribution"], out["fallbacksDuringGuard"]), ("ambiguous", 1))

    def test_scrapes_that_do_not_bracket_the_guard_are_unknown(self):
        self.assertEqual(self.attribution(scrape(11.0, 10, 0), scrape(20.0, 14, 0))["attribution"], "unknown")
        self.assertEqual(self.attribution(scrape(5.0, 10, 0), scrape(12.0, 14, 0))["attribution"], "unknown")

    def test_a_restarted_gateway_is_unknown(self):
        # Fewer requests counted than the guard sent means the counters started again, fallbacks among them.
        self.assertEqual(self.attribution(scrape(5.0, 100, 0), scrape(20.0, 3, 0))["attribution"], "unknown")

    def test_a_missing_scrape_is_unknown(self):
        self.assertEqual(self.attribution(None, scrape(20.0, 14, 0))["attribution"], "unknown")

    def test_guard_check_refuses_an_ambiguous_guard(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        rows = [{"id": f"g{i}", "seq": i, "sent": 9.0 + i * 0.5, "ended": 9.01 + i * 0.5, "status": 200,
                 "done": True, "error": None, "backendHeader": self.S} for i in range(25)]
        path, b, a = (os.path.join(d, n) for n in ("rows.jsonl", "b.json", "a.json"))
        loadgen._write_rows(path, rows)
        release.write_json(b, scrape(0.0, 0, 0))
        release.write_json(a, scrape(100.0, 25, 1))
        with contextlib.redirect_stdout(io.StringIO()):
            code = release.main(["guard-check", "--rows", path, "--stable-backend", self.S, "--action-start", "10",
                                 "--action-end", "20", "--metrics-before", b, "--metrics-after", a,
                                 "--tenant", "tenant-a", "--model", "stub-chat"])
        self.assertEqual(code, 1)

    def test_the_archived_runs_bracketed_by_their_scenario_scrapes(self):
        # The promote guard ran between promote's after scrape and rollback's before scrape.
        def promote(run):
            d = os.path.join(self.RUNS, run)
            rows = loadgen.read_rows(os.path.join(d, "promote", "guard-rows.jsonl"))
            return release.guard_attribution(rows, release.read_json(os.path.join(d, "promote", "metrics-after.json")),
                                             release.read_json(os.path.join(d, "rollback", "metrics-before.json")),
                                             "tenant-a", "stub-chat")
        self.assertEqual(promote("20261211T153526Z")["attribution"], "ambiguous")
        self.assertEqual(promote("20261211T160515Z")["attribution"], "exact")


def live_idf(ref, observed=True, phase="Ready"):
    """The live stable InferenceDeployment as the cluster returns it, rendered from ref."""
    return {"metadata": {"generation": 2, "annotations": {render.ANN + "revision": ref["revision"],
                                                          render.ANN + "manifest-sha256": ref["manifestSha256"]}},
            "spec": {"model": {"name": ref["name"], "storageUri": ref["storageUri"]}},
            "status": {"observedGeneration": 2 if observed else 1, "phase": phase}}


def live_workload(ref, pod_refs=None, ready=1):
    """Its Deployment, rendering ref, and Pods each running one of pod_refs (default ref), all ready."""
    args = lambda r: ["--model", r["name"], "--model-path", r["storageUri"]]  # noqa: E731
    pod_refs = pod_refs if pod_refs is not None else [ref]
    dep = {"metadata": {"generation": 3}, "spec": {"replicas": 1, "template": {"spec": {"containers": [
        {"args": args(ref)}]}}}, "status": {"observedGeneration": 3, "replicas": 1, "updatedReplicas": 1,
                                             "readyReplicas": ready}}
    pods = {"items": [{"metadata": {"name": f"p{i}"}, "spec": {"containers": [{"args": args(r)}]},
                       "status": {"containerStatuses": [{"ready": True}]}} for i, r in enumerate(pod_refs)]}
    return dep, pods


class Baseline(unittest.TestCase):
    def setUp(self):
        self.r1, self.r2 = (modelref.load(os.path.join(REFS, f"r{i}.json")) for i in (1, 2))

    def facts(self, live, workload):
        return release.baseline_facts(self.r2, live, *workload)

    def test_a_converged_expected_stable_is_accepted(self):
        f = self.facts(live_idf(self.r2), live_workload(self.r2))
        self.assertTrue(f["accepted"], f)

    def test_a_stable_left_at_r1_by_a_failed_promotion_differs(self):
        f = self.facts(live_idf(self.r1), live_workload(self.r1))
        self.assertEqual((f["accepted"], f["reason"], f["live"]["revision"]), (False, "baseline-differs", "r1"))

    def test_a_missing_stable_is_refused(self):
        self.assertFalse(release.baseline_facts(self.r2, None, None, None)["accepted"])

    def test_a_spec_at_r2_whose_status_has_not_caught_up_is_not_converged(self):
        # A promotion whose wait timed out: the spec says r2, the controller has not observed it or is not Ready.
        for live in (live_idf(self.r2, observed=False), live_idf(self.r2, phase="Progressing")):
            f = self.facts(live, live_workload(self.r2))
            self.assertEqual((f["accepted"], f["reason"]), (False, "baseline-not-converged"), f)

    def test_a_spec_at_r2_with_r1_pods_still_serving_is_not_converged(self):
        for workload in (live_workload(self.r2, pod_refs=[self.r1]),
                         live_workload(self.r2, pod_refs=[self.r2, self.r1]),
                         live_workload(self.r2, ready=0),
                         (live_workload(self.r1)[0], live_workload(self.r2)[1])):
            f = self.facts(live_idf(self.r2), workload)
            self.assertEqual((f["accepted"], f["reason"]), (False, "baseline-not-converged"), f)

    def test_a_terminating_pod_of_the_reference_does_not_count(self):
        dep, pods = live_workload(self.r2)
        pods["items"][0]["metadata"]["deletionTimestamp"] = "2026-12-12T00:00:00Z"
        self.assertEqual(self.facts(live_idf(self.r2), (dep, pods))["reason"], "baseline-not-converged")


class GuardGap(unittest.TestCase):
    """maxStableGapMs catches a stable backend that goes quiet inside an action whose edges are both covered."""
    S = "serving/stub-chat"
    RUNS = os.path.join(HERE, "runs")

    def rows(self, sends, status=200, backend=None):
        return [{"id": f"g{i}", "seq": i, "sent": t, "ended": t + 0.01, "status": status, "done": status == 200,
                 "error": None, "backendHeader": backend or self.S} for i, t in enumerate(sends)]

    def test_a_gap_straddling_the_start_is_counted_whole(self):
        self.assertEqual(release.max_stable_gap_ms(self.rows([4.0, 16.0, 21.0]), self.S, 10.0, 20.0), 12000.0)

    def test_failed_and_canary_rows_do_not_fill_a_gap(self):
        rows = self.rows([9.0, 20.5]) + self.rows([12.0], status=502) + self.rows([14.0], backend="other")
        self.assertEqual(release.max_stable_gap_ms(rows, self.S, 10.0, 20.0), 11500.0)

    def test_a_guard_that_went_blind_reports_the_time_it_was_blind(self):
        rows = self.rows([9.0, 10.5]) + [{"id": "x", "seq": 9, "sent": 11.0, "ended": 41.0, "status": 502,
                                          "done": False, "error": None, "backendHeader": self.S}]
        self.assertEqual(release.max_stable_gap_ms(rows, self.S, 10.0, 20.0), 30500.0)

    def archived(self, run, scenario):
        d = os.path.join(self.RUNS, run, scenario)
        with open(os.path.join(d, "guard.json")) as f:
            g = json.load(f)
        return release.guard_summary(loadgen.read_rows(os.path.join(d, "guard-rows.jsonl")), self.S,
                                     g["actionStart"], g["actionEnd"])

    def test_the_archived_failure_fails_the_gap_and_the_archived_pass_passes_it(self):
        # Run 2 cut two stable requests during the roll, and the guard saw no stable success for the rest of it.
        failed = self.archived("20261211T153526Z", "promote")
        self.assertGreater(failed["maxStableGapMs"], release.GUARD_MAX_STABLE_GAP_MS)
        self.assertFalse(failed["gapWithinSetting"])
        for scenario in ("promote", "rollback"):
            passed = self.archived("20261211T160515Z", scenario)
            self.assertTrue(passed["gapWithinSetting"], (scenario, passed["maxStableGapMs"]))


class GuardCoverage(unittest.TestCase):
    S = "serving/stub-chat"

    def rows(self, sends, status=200, backend=None):
        return [{"id": f"g{i}", "seq": i, "sent": t, "ended": t + 0.01, "status": status, "done": status == 200,
                 "error": None, "backendHeader": backend or self.S} for i, t in enumerate(sends)]

    def test_rows_spanning_the_action_cover_it(self):
        out = release.guard_summary(self.rows([9.0, 10.5, 12.0, 21.0]), self.S, 10.0, 20.0)
        self.assertTrue(out["covered"])

    def test_rows_only_from_before_the_action_do_not(self):
        out = release.guard_summary(self.rows([1.0, 2.0, 9.9]), self.S, 10.0, 20.0)
        self.assertFalse(out["covered"])
        self.assertEqual(out["stableOkAtOrAfterEnd"], 0)

    def test_rows_only_after_the_action_started_do_not(self):
        self.assertFalse(release.guard_summary(self.rows([10.1, 25.0]), self.S, 10.0, 20.0)["covered"])

    def test_failed_or_canary_rows_do_not_cover(self):
        rows = self.rows([9.0]) + self.rows([21.0], status=502)
        self.assertFalse(release.guard_summary(rows, self.S, 10.0, 20.0)["covered"])
        rows = self.rows([9.0]) + self.rows([21.0], backend="serving/stub-chat-canary")
        self.assertFalse(release.guard_summary(rows, self.S, 10.0, 20.0)["covered"])

    def test_guard_check_exit_follows_coverage_and_failures(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        path = os.path.join(d, "rows.jsonl")

        def check(rows):
            loadgen._write_rows(path, rows)
            b, a = os.path.join(d, "b.json"), os.path.join(d, "a.json")
            release.write_json(b, scrape(0.0, 0, 0))
            release.write_json(a, scrape(1e9, len(rows), 0))
            with contextlib.redirect_stdout(io.StringIO()):
                return release.main(["guard-check", "--rows", path, "--stable-backend", self.S,
                                     "--action-start", "10", "--action-end", "20", "--metrics-before", b,
                                     "--metrics-after", a, "--tenant", "tenant-a", "--model", "stub-chat"])
        dense = [9.0 + i * 0.5 for i in range(25)]
        self.assertEqual(check(self.rows(dense)), 0)
        self.assertEqual(check(self.rows([1.0, 2.0])), 1)
        self.assertEqual(check(self.rows(dense) + self.rows([15.0], status=503)), 1)
        # A 502 that names no backend may have been a stable request, so it fails although stable shows no failure.
        unrouted = self.rows([15.0], status=502)
        unrouted[0]["backendHeader"] = None
        self.assertEqual(check(self.rows(dense) + unrouted), 1)
        # Covered at both edges and no failure, but nothing stable for 12 s of the action.
        self.assertEqual(check(self.rows([9.0, 21.0])), 1)

    def test_a_guard_whose_deadline_ran_out_fails(self):
        gw = FakeGateway({self.S: (0.0, 200)})
        self.addCleanup(gw.close)
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        args = ["guard", "--url", gw.url + "/v1/chat/completions", "--key", "k", "--model", "stub-chat",
                "--run-id", "g", "--stop-file", os.path.join(d, "stop"), "--rows", os.path.join(d, "rows.jsonl"),
                "--max-s", "0.3"]
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(release.main(args), 1)
            open(os.path.join(d, "stop"), "w").close()
            self.assertEqual(release.main(args), 0)


def deployment(generation, uri, observed=None, ready=1, sleep=30, grace=60):
    container = {"args": ["--model", "stub-chat", "--model-path", uri]}
    if sleep is not None:
        container["lifecycle"] = {"preStop": {"sleep": {"seconds": sleep}}}
    tmpl = {"containers": [container]}
    if grace is not None:
        tmpl["terminationGracePeriodSeconds"] = grace
    return {"metadata": {"generation": generation},
            "spec": {"replicas": 1, "template": {"spec": tmpl}},
            "status": {"observedGeneration": generation if observed is None else observed, "replicas": 1,
                       "updatedReplicas": 1, "readyReplicas": ready}}


def pods(*specs):
    return {"items": [{"metadata": {"labels": {"pod-template-hash": h}},
                       "spec": {"containers": [{"args": ["--model", "stub-chat", "--model-path", uri]}]},
                       "status": {"containerStatuses": [{"ready": ready}]}} for h, uri, ready in specs]}


class Rollout(unittest.TestCase):
    OLD, NEW = "stub://profile/stub-chat/r1?tokens=4", "stub://profile/stub-chat/r2?tokens=4"

    def facts(self, dep_after, pods_after, dep_before=None, pods_before=None, uri=None):
        return release.rollout_facts(dep_before or deployment(1, self.OLD), dep_after,
                                     pods_before or pods(("aaa", self.OLD, True)), pods_after,
                                     ["--model", "stub-chat", "--model-path", uri or self.NEW])

    def test_a_new_template_with_ready_pods_rolled(self):
        f = self.facts(deployment(2, self.NEW), pods(("aaa", self.OLD, False), ("bbb", self.NEW, True)))
        self.assertTrue(f["rolled"], f)

    def test_an_annotation_only_promotion_did_not_roll(self):
        # The case the rehearsal had: same URI, so the Deployment kept its generation, its template and its Pods.
        f = self.facts(deployment(1, self.OLD), pods(("aaa", self.OLD, True)), uri=self.OLD)
        self.assertFalse(f["rolled"])
        self.assertFalse(f["generationAdvanced"])
        self.assertFalse(f["templateChanged"])

    def test_a_template_change_that_keeps_the_old_arguments_did_not_promote(self):
        # Same URI as before, with the Pod template changed for some other reason: new Pods, but not a new version.
        f = self.facts(deployment(2, self.OLD), pods(("ccc", self.OLD, True)), uri=self.OLD)
        self.assertTrue(f["generationAdvanced"])
        self.assertEqual(f["newReadyTemplateHashes"], ["ccc"])
        self.assertFalse(f["rolled"])

    def test_new_pods_not_ready_did_not_roll(self):
        f = self.facts(deployment(2, self.NEW, ready=0), pods(("aaa", self.OLD, True), ("bbb", self.NEW, False)))
        self.assertFalse(f["rolled"])

    def test_ready_pods_of_an_old_template_hash_do_not_count(self):
        f = self.facts(deployment(2, self.NEW), pods(("aaa", self.NEW, True)))
        self.assertEqual(f["newReadyTemplateHashes"], [])
        self.assertFalse(f["rolled"])

    def test_an_unobserved_generation_did_not_roll(self):
        f = self.facts(deployment(2, self.NEW, observed=1), pods(("bbb", self.NEW, True)))
        self.assertFalse(f["rolled"])

    def test_a_rollout_without_a_drain_is_refused_by_name(self):
        # The rehearsal on ae6cffcf: no preStop hook, and 2 of 42 stable requests failed with 502 during the roll.
        f = self.facts(deployment(2, self.NEW, sleep=None, grace=30), pods(("bbb", self.NEW, True)))
        self.assertTrue(f["rolled"], f)
        self.assertFalse(f["drained"])
        self.assertEqual(self.check(deployment(2, self.NEW, sleep=None, grace=30)), 1)

    def test_a_grace_that_does_not_outlast_the_sleep_is_not_a_drain(self):
        f = self.facts(deployment(2, self.NEW, sleep=30, grace=30), pods(("bbb", self.NEW, True)))
        self.assertFalse(f["drained"])

    def test_a_drained_rollout_passes_the_check(self):
        self.assertEqual(self.check(deployment(2, self.NEW)), 0)

    def check(self, dep_after):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        paths = {}
        for name, obj in (("db", deployment(1, self.OLD)), ("da", dep_after), ("pb", pods(("aaa", self.OLD, True))),
                          ("pa", pods(("bbb", self.NEW, True)))):
            paths[name] = os.path.join(d, name + ".json")
            with open(paths[name], "w") as fh:
                json.dump(obj, fh)
        paths["ref"] = os.path.join(d, "ref.json")
        with open(paths["ref"], "w") as fh:
            json.dump({"apiVersion": modelref.SCHEMA, "name": "stub-chat", "revision": "r2", "storageUri": self.NEW,
                       "artifactRoot": "a", "files": [{"path": "x", "sha256": "0", "bytes": 0}],
                       "manifestSha256": "0"}, fh)
        with contextlib.redirect_stdout(io.StringIO()):
            return release.main(["rollout-check", "--dep-before", paths["db"], "--dep-after", paths["da"],
                                 "--pods-before", paths["pb"], "--pods-after", paths["pa"], "--ref", paths["ref"]])


class FrozenReferences(ReleaseHarness):
    def test_committed_revisions_render_different_pod_arguments(self):
        uris = [modelref.load(os.path.join(REFS, f"r{i}.json"))["storageUri"] for i in (1, 2, 3)]
        self.assertEqual(len(set(uris)), 3, uris)

    def test_a_snapshot_is_rendered_and_recorded_under_its_source(self):
        snap = os.path.join(self.dir, "snap.json")
        shutil.copy(os.path.join(REFS, "r2.json"), snap)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            release.main(["render", "--ref", snap, "--ref-source", "config/model-release/models/stub-chat/r2.json",
                          "--role", "canary", "--base", "stub-chat", "--namespace", "serving", "--image", "i"])
        ann = parse_subset(out.getvalue())["metadata"]["annotations"]
        self.assertEqual(ann[render.ANN + "ref"], "config/model-release/models/stub-chat/r2.json")

    def test_the_record_names_the_source_path_and_the_snapshot_bytes(self):
        snap = os.path.join(self.dir, "snap.json")
        shutil.copy(os.path.join(REFS, "r2.json"), snap)
        rec, p = self.run_release(0.0, 200, canary_ref=snap)
        canary = rec["inputs"]["refs"]["canary"]
        self.assertEqual(canary["sha256"], release.sha256_path(snap))
        self.assertTrue(canary["path"].endswith("snap.json"))
        # With a source given, the path is the source and the digest is still the snapshot's.
        args = ["decide", "--rows", p("rows.jsonl"), "--window", p("window.json"), "--before", p("before.json"),
                "--after", p("after.json"), "--stable-ref", os.path.join(REFS, "r1.json"), "--canary-ref", snap,
                "--canary-ref-source", "config/model-release/models/stub-chat/r2.json",
                "--stable-backend", self.STABLE, "--canary-backend", self.CANARY, "--tenant", "tenant-a",
                "--out", p("record2.json"), "--thresholds", json.dumps({"minSamplesPerArm": 20, "ttftSloMs": 150})]
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(release.main(args), 0)
        with open(p("record2.json")) as f:
            canary = json.load(f)["inputs"]["refs"]["canary"]
        self.assertEqual(canary["path"], "config/model-release/models/stub-chat/r2.json")
        self.assertEqual(canary["sha256"], release.sha256_path(snap))


HARNESS = r"""
set -uo pipefail
D=$1
LOG=$D/log OUT=$D/out WORK=$D/work CALLS=$D/calls
SYNC=apply BASE=stub-chat SERVING_NS=serving TENANT=tenant-a KEY=k STUB_IMG=i URL=u GW=g METRICS_URL=m REQUESTS=1 CONCURRENCY=1
STABLE_BACKEND=serving/stub-chat CANARY_BACKEND=serving/stub-chat-canary ARTIFACTS=$D/art
STABLE_MANIFEST=config/model-release/serving/stable.yaml
mkdir -p "$WORK/serving" "$OUT" && : >"$WORK/serving/stable.yaml"
log() { echo "$*" >>"$LOG"; }
run() { "$@" >>"$LOG" 2>&1; }
k() {
  echo "k $*" >>"$CALLS"
  case "$*" in *"get inferencedeployment $BASE -o json"*) cat "$D/live.json" ;; esac
  return 0
}
apply_infd() { echo "apply $1" >>"$CALLS"; echo 1; }
await_ready() { echo '{}' >"$4"; }
await_gone() { :; }
await_pods_gone() { :; }
identity() { echo '{"generation":1}'; }
start_guard() { :; }
stop_guard() { echo '{}' >"$1/guard.json"; GUARD_EXIT=0; }
diagnose() { :; }
workload_json() {
  case $2 in
    */baseline) cp "$D/dep.json" "$2-deployment.json"; cp "$D/pods.json" "$2-pods.json" ;;
    *) echo null >"$2-deployment.json"; echo '{"items":[]}' >"$2-pods.json" ;;
  esac
}
sleep() { :; }
out_of() { while [ $# -gt 0 ]; do [ "$1" = --out ] && { echo "$2"; return; }; shift; done; }
fakerel() {
  local sub=$1
  shift
  echo "rel $sub" >>"$CALLS"
  case $sub in
    baseline-check) python3 -I "$SRC/release.py" baseline-check "$@" ;;
    render) echo "kind: InferenceDeployment" >"$(out_of "$@")" ;;
    load) [ -z "${FAIL_LOAD:-}" ] ;;
    decide) [ -z "${FAIL_DECIDE:-}" ] && echo "{\"verdict\": \"$VERDICT\", \"reasons\": []}" >"$(out_of "$@")" ;;
    action) [ -z "${FAIL_ACTION:-}" ] && echo "{\"action\": \"$ACTION\", \"reason\": \"r\"}" ;;
    rollout-check) echo '{}' ;;
    *) return 0 ;;
  esac
}
REL=(fakerel)
"""


class ReleaseOneBehaviour(unittest.TestCase):
    """release_one from rehearse-kind.sh, run with every cluster call stubbed, for the paths a review found open."""

    @classmethod
    def setUpClass(cls):
        with open(os.path.join(HERE, "rehearse-kind.sh")) as f:
            text = f.read()

        def fn(name):
            start = text.index(name + "() {")
            return text[start:text.index("\n}\n", start) + 3]
        cls.functions = "".join(fn(n) for n in ("expected_action", "deploy_canary", "promote_stable", "remove_canary",
                                                 "revision_of", "release_one"))

    def run_one(self, sref="r1", live="r1", expect="promote", pod_revs=None, **env):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        ref = modelref.load(os.path.join(REFS, f"{live}.json"))
        release.write_json(os.path.join(d, "live.json"), live_idf(ref))
        dep, pods = live_workload(ref, pod_refs=[modelref.load(os.path.join(REFS, f"{p}.json")) for p in pod_revs]
                                  if pod_revs else None)
        release.write_json(os.path.join(d, "dep.json"), dep)
        release.write_json(os.path.join(d, "pods.json"), pods)
        script = os.path.join(d, "h.sh")
        with open(script, "w") as f:
            f.write(HARNESS + self.functions + 'release_one promote "$SREF" "$CREF" "$EXPECT" s c\n'
                    'echo "$SCENARIO_RESULT" >"$D/result"\n')
        e = dict(os.environ, SRC=HERE, SREF=os.path.join(REFS, f"{sref}.json"), CREF=os.path.join(REFS, "r2.json"),
                 EXPECT=expect, VERDICT=env.pop("VERDICT", "promote"), ACTION=env.pop("ACTION", "promote"), **env)
        subprocess.run(["bash", script, d], env=e, check=True, capture_output=True, timeout=60)
        with open(os.path.join(d, "result")) as f:
            result = f.read().strip()
        with open(os.path.join(d, "calls")) as f:
            calls = f.read()
        with open(os.path.join(d, "out", "promote", "record.json")) as f:
            record = json.load(f)
        return result, calls, record

    def deleted_canary(self, calls):
        return "delete inferencedeployment stub-chat-canary" in calls

    def test_a_promotion_that_runs_passes(self):
        result, calls, _ = self.run_one()
        self.assertEqual(result, "pass", calls)
        self.assertIn("gitops/stable.yaml", calls)

    def test_a_failed_load_removes_the_canary_and_fails(self):
        result, calls, record = self.run_one(FAIL_LOAD="1")
        self.assertEqual(result, "fail")
        self.assertTrue(self.deleted_canary(calls), calls)
        self.assertEqual([r["code"] for r in record["reasons"]], ["load-failed"])

    def test_a_failed_decide_removes_the_canary_and_fails(self):
        result, calls, record = self.run_one(FAIL_DECIDE="1")
        self.assertEqual(result, "fail")
        self.assertTrue(self.deleted_canary(calls), calls)
        self.assertEqual([r["code"] for r in record["reasons"]], ["decide-failed"])

    def test_a_failed_action_fails_even_with_a_promote_verdict(self):
        result, calls, _ = self.run_one(FAIL_ACTION="1")
        self.assertEqual(result, "fail")
        self.assertNotIn("gitops/stable.yaml", calls)
        self.assertTrue(self.deleted_canary(calls), calls)

    def test_a_failed_action_fails_where_its_fallback_matches_the_expected_action(self):
        # A rollback falls back to remove-canary, which is what it expects, so only the failure itself can fail it.
        result, calls, _ = self.run_one(expect="rollback", VERDICT="rollback", ACTION="remove-canary", FAIL_ACTION="1")
        self.assertEqual(result, "fail")
        self.assertTrue(self.deleted_canary(calls), calls)

    def test_an_action_other_than_the_expected_one_fails(self):
        result, _, _ = self.run_one(ACTION="remove-canary")
        self.assertEqual(result, "fail")

    def test_a_stable_that_is_not_the_expected_baseline_is_not_judged(self):
        # The rollback scenario expects r2 serving; a failed promotion leaves r1.
        result, calls, record = self.run_one(sref="r2", live="r1", expect="rollback")
        self.assertEqual(result, "fail")
        self.assertNotIn("canary.yaml", calls.replace("render", ""))
        self.assertNotIn("rel decide", calls)
        self.assertEqual([r["code"] for r in record["reasons"]], ["baseline-differs"])
        self.assertEqual(record["baseline"]["live"]["revision"], "r1")


    def test_a_baseline_whose_old_pods_still_serve_is_not_judged(self):
        # A promotion to r2 that timed out: the spec says r2, the only Pod is still r1.
        result, calls, record = self.run_one(sref="r2", live="r2", expect="rollback", pod_revs=["r1"])
        self.assertEqual(result, "fail")
        self.assertNotIn("rel decide", calls)
        self.assertEqual([r["code"] for r in record["reasons"]], ["baseline-not-converged"])


class RehearsalWiring(unittest.TestCase):
    """Static checks of rehearse-kind.sh, which runs only against a cluster: they pin the wiring the four review
    findings were about, not its behaviour, which only the owner's kind rehearsal exercises."""

    @classmethod
    def setUpClass(cls):
        with open(os.path.join(HERE, "rehearse-kind.sh")) as f:
            cls.text = f.read()
        start = cls.text.index("release_one() {")
        cls.body = cls.text[start:cls.text.index("\n}\n", start)]

    def test_promotion_follows_the_action_and_not_the_verdict(self):
        self.assertIn('decision=$("${REL[@]}" action --record', self.body)
        self.assertIn('if [ "$action" = promote ]; then', self.body)
        self.assertNotIn('if [ "$verdict" = promote ]', self.body)
        self.assertIn('if [ "$action" != promote ]; then\n    action=remove-canary', self.body)

    def test_the_guard_exit_status_and_coverage_reach_the_result(self):
        stop = self.text[self.text.index("stop_guard() {"):]
        stop = stop[:stop.index("\n}\n")]
        self.assertIn("status=$?", stop)
        self.assertIn('[ "$status" = 0 ] ||', stop)
        self.assertIn('--action-start "$started" --action-end "$ended"', stop)
        self.assertIn('stop_guard "$dir" "$started" "$ended" || ok=false', self.body)

    def test_a_promotion_must_roll_the_deployment_before_the_action_ends(self):
        roll = self.body.index('"${REL[@]}" rollout-check --dep-before')
        self.assertLess(roll, self.body.index("ended=$(date"))
        self.assertIn('"$dir/rollout.json" 2>>"$LOG" || {', self.body)

    def test_the_action_ends_only_once_the_replaced_pods_are_gone(self):
        # The guard must still be sending while the old Pods drain and exit, or a cut at their exit goes unseen.
        ended = self.body.index("ended=$(date")
        stable = self.body.index('await_pods_gone "$dir/stable-before-pods.json" || ok=false')
        self.assertLess(self.body.index('"${REL[@]}" rollout-check --dep-before'), stable)
        self.assertLess(stable, ended)
        self.assertLess(self.body.index('workload_json "$BASE-canary" "$dir/canary-before"'),
                        self.body.index('remove_canary "$dir" promote'))
        # The canary goes only after the stable rolled, so it serves through the roll under either sync.
        self.assertLess(stable, self.body.index('remove_canary "$dir" promote'))
        self.assertEqual(self.body[:ended].count('await_pods_gone "$dir/canary-before-pods.json" || ok=false'), 2)

    def test_the_guard_is_bracketed_by_scrapes_that_guard_check_reads(self):
        start = self.text[self.text.index("start_guard() {"):]
        start = start[:start.index("\n}\n")]
        stop = self.text[self.text.index("stop_guard() {"):]
        stop = stop[:stop.index("\n}\n")]
        self.assertLess(start.index('--out "$dir/guard-metrics-before.json"'), start.index('"${REL[@]}" guard --url'))
        self.assertLess(stop.index('wait "$GUARD_PID"'), stop.index('--out "$dir/guard-metrics-after.json"'))
        self.assertLess(stop.index('--out "$dir/guard-metrics-after.json"'), stop.index("guard-check"))
        self.assertIn('--metrics-before "$dir/guard-metrics-before.json"', stop)

    def test_the_gateway_log_and_events_are_kept_for_every_scenario(self):
        self.assertLess(self.body.index('stop_guard "$dir" "$started" "$ended" || ok=false'),
                        self.body.index('diagnose "$dir"'))
        diag = self.text[self.text.index("diagnose() {"):]
        diag = diag[:diag.index("\n}\n")]
        self.assertIn('logs deploy/gateway', diag)
        self.assertIn('get events -o json', diag)

    def test_artifacts_are_copied_before_the_build_and_verified_at_the_decision(self):
        self.assertIn('snapshot-artifacts --to "$ARTIFACTS"', self.text)
        self.assertLess(self.text.index('snapshot-artifacts --to "$ARTIFACTS"'), self.text.index("== build"))
        self.assertIn('--artifacts-root "$ARTIFACTS"', self.body)

    def test_only_snapshots_are_read_after_they_are_taken(self):
        self.assertIn('SCENARIOS=("${FROZEN[@]}")', self.text)
        self.assertIn('kustomize build "$WORK/serving"', self.text)
        self.assertNotIn('kustomize build config/model-release/serving', self.text)
        for line in self.body.splitlines():
            if "render --ref" in line:
                self.assertIn('--ref-source "$csrc"', line)
        self.assertIn('--stable-ref-source "$ssrc" --canary-ref-source "$csrc"', self.body)


ENGINE_REFS = os.path.join(REPO, "config", "model-release", "models", "qwen25-3b")


class EngineReferences(unittest.TestCase):
    """A reference for a real vLLM engine: what it must carry, how it renders, and how a Pod running it is recognised."""

    def load(self, name):
        return modelref.load(os.path.join(ENGINE_REFS, name))

    def test_committed_engine_references_verify(self):
        for name in ("r1.json", "r2.json", "r3.json"):
            self.assertEqual(modelref.verify(self.load(name), REPO), [], name)

    def test_the_good_candidate_serves_the_same_files_at_another_revision(self):
        # r2 is the control for a revision change that leaves the serving bytes alone, so only README.md may differ.
        trees = []
        for name in ("r1.json", "r2.json"):
            ref = self.load(name)
            with open(os.path.join(REPO, ref["artifactRoot"], "hub-tree.json"), encoding="utf-8") as f:
                trees.append({e["path"]: e for e in json.load(f)["files"]})
        differ = sorted(p for p in trees[0].keys() | trees[1].keys() if trees[0].get(p) != trees[1].get(p))
        self.assertEqual(differ, ["README.md"])
        self.assertNotEqual(self.load("r1.json")["engine"]["modelRevision"], self.load("r2.json")["engine"]["modelRevision"])

    def test_the_bad_candidate_moves_only_the_sequence_limit(self):
        good, bad = self.load("r2.json")["engine"], self.load("r3.json")["engine"]
        changed = [(a, b) for a, b in zip(good["profileArgs"], bad["profileArgs"]) if a != b]
        self.assertEqual(changed, [("--max-num-seqs=16", "--max-num-seqs=2")])
        self.assertEqual(good["modelRevision"], bad["modelRevision"])

    def test_every_revision_renders_different_pod_arguments(self):
        # Equal arguments would leave a promotion with nothing to roll, as the stub release once found.
        args = [tuple(modelref.expected_args(self.load(f"r{i}.json"))) for i in (1, 2, 3)]
        self.assertEqual(len(set(args)), 3)

    def test_an_engine_reference_renders_a_gpu_engine_and_refuses_a_second_image(self):
        ref = self.load("r2.json")
        obj = render.render(ref, "canary", "qwen25-3b", "serving", "", "r2.json")
        self.assertEqual(obj["spec"]["engine"], {"vllm": {"profile": ref["engine"]["profile"],
                                                          "modelRevision": ref["engine"]["modelRevision"]}})
        self.assertEqual((obj["spec"]["gpuCount"], obj["spec"]["image"]), (1, ref["engine"]["image"]))
        with self.assertRaises(ValueError):
            render.render(ref, "canary", "qwen25-3b", "serving", "other:image", "r2.json")
        with self.assertRaises(ValueError):
            render.render(modelref.load(os.path.join(REFS, "r1.json")), "stable", "stub-chat", "serving", "", "r1.json")

    def test_malformed_engine_blocks_are_refused(self):
        base = self.load("r2.json")
        bad = {
            "tag image": {"image": "vllm/vllm-openai:v0.27.1"},
            "short revision": {"modelRevision": "aa8e7253"},
            "no args": {"profileArgs": []},
            "extra key": {"extra": 1},
        }
        for label, patch in bad.items():
            ref = json.loads(json.dumps(base))
            ref["engine"].update(patch)
            path = os.path.join(tempfile.mkdtemp(), "ref.json")
            self.addCleanup(shutil.rmtree, os.path.dirname(path))
            with open(path, "w", encoding="utf-8") as f:
                json.dump(ref, f)
            with self.assertRaises(modelref.RefError, msg=label):
                modelref.load(path)

    def test_a_pod_of_the_old_revision_is_not_counted_as_the_candidate(self):
        old, new = self.load("r1.json"), self.load("r2.json")

        def pod(args, h):
            return {"metadata": {"labels": {"pod-template-hash": h}}, "spec": {"containers": [{"args": args}]},
                    "status": {"containerStatuses": [{"ready": True}]}}

        dep_old = deployment(1, "x")
        dep_old["spec"]["template"]["spec"]["containers"][0]["args"] = modelref.expected_args(old)
        dep_new = deployment(2, "x")
        dep_new["spec"]["template"]["spec"]["containers"][0]["args"] = modelref.expected_args(new)
        want = modelref.expected_args(new)
        rolled = release.rollout_facts(dep_old, dep_new, {"items": [pod(modelref.expected_args(old), "a")]},
                                       {"items": [pod(want, "b")]}, want)
        self.assertTrue(rolled["rolled"], rolled)
        stuck = release.rollout_facts(dep_old, dep_new, {"items": [pod(modelref.expected_args(old), "a")]},
                                      {"items": [pod(modelref.expected_args(old), "c")]}, want)
        self.assertFalse(stuck["rolled"], stuck)


class Payload(unittest.TestCase):
    def test_without_a_prompt_file_the_stub_message_is_sent(self):
        self.assertIsNone(loadgen.load_payload(None, None))
        self.assertEqual(loadgen.request_body("m")["messages"][0]["content"], "hi")
        with self.assertRaises(ValueError):
            loadgen.load_payload(None, 64)

    def test_a_prompt_file_states_the_output_length_and_asks_for_usage(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        path = os.path.join(d, "p.txt")
        with open(path, "w", encoding="utf-8") as f:
            f.write("tell me")
        body = loadgen.request_body("m", loadgen.load_payload(path, 64))
        self.assertEqual((body["max_tokens"], body["temperature"], body["stream_options"]),
                         (64, 0.0, {"include_usage": True}))
        with self.assertRaises(ValueError):
            loadgen.load_payload(path, None)


class GuardRules(unittest.TestCase):
    BASE = {"covered": True, "failures": 0, "stableFailures": 0, "unroutedFailures": 0, "gapWithinSetting": True,
            "attribution": "exact"}

    def passed(self, rule, **over):
        return release.guard_passed(dict(self.BASE, **over), rule)

    def test_the_stub_rule_needs_the_stable_backend_throughout(self):
        self.assertTrue(self.passed("stable-continuous"))
        self.assertFalse(self.passed("stable-continuous", attribution="ambiguous"))
        self.assertFalse(self.passed("stable-continuous", gapWithinSetting=False))

    def test_the_cohost_rule_accepts_fallback_and_a_gap_but_no_failure_anywhere(self):
        self.assertTrue(self.passed("cohost-recreate", attribution="ambiguous", gapWithinSetting=False))
        # A failure on the canary is a failure of the promotion, wherever the gateway routed it.
        self.assertFalse(self.passed("cohost-recreate", failures=1))
        self.assertFalse(self.passed("cohost-recreate", covered=False))
        self.assertFalse(self.passed("cohost-recreate", attribution="unknown"))
        with self.assertRaises(ValueError):
            self.passed("lenient")


class GitopsHistory(unittest.TestCase):
    SUBJECTS = ["chore: seed the platform config from abc", "chore: pin operator and gateway images to digest 0123",
                "feat: serve r2 as the canary", "feat: promote r2 to stable",
                "chore: remove the canary now that stable serves its revision",
                "feat: serve r3 as the canary", 'Revert "feat: serve r3 as the canary"']

    def log(self, subjects):
        out, parent = [], ""
        for i, s in enumerate(subjects):
            sha = f"{i:040x}"
            out.append((sha, parent, s))
            parent = sha
        return out

    def steps(self, n=7, timeout_at=None):
        return [{"step": str(i), "sha": f"{i:040x}", "synced_s": "timeout" if i == timeout_at else "1.5"}
                for i in range(n)]

    def test_the_rehearsal_history_passes(self):
        self.assertTrue(release.gitops_history(self.log(self.SUBJECTS), self.steps(), "rehearse")["passed"])

    def test_a_missing_commit_fails(self):
        # A promotion applied by hand leaves no promote commit.
        subjects = [s for s in self.SUBJECTS if not s.startswith("feat: promote")]
        out = release.gitops_history(self.log(subjects), self.steps(), "rehearse")
        self.assertFalse(out["orderAsExpected"])
        self.assertFalse(out["passed"])

    def test_a_canary_removed_by_a_new_commit_instead_of_a_revert_fails(self):
        subjects = self.SUBJECTS[:-1] + ["chore: remove the canary now that stable serves its revision"]
        self.assertFalse(release.gitops_history(self.log(subjects), self.steps(), "rehearse")["passed"])

    def test_a_revert_of_another_commit_fails(self):
        subjects = self.SUBJECTS[:-1] + ['Revert "feat: serve r2 as the canary"']
        out = release.gitops_history(self.log(subjects), self.steps(), "rehearse")
        self.assertFalse(out["revertsUndoTheCanaryCommit"] and out["orderAsExpected"])
        self.assertFalse(out["passed"])

    def test_an_unsynced_step_fails(self):
        out = release.gitops_history(self.log(self.SUBJECTS), self.steps(timeout_at=3), "rehearse")
        self.assertFalse(out["everyStepSynced"])
        self.assertFalse(out["passed"])

    EKS = (["chore: seed the platform config from abc", "chore: configure the platform for the release cell",
            "feat: serve r1 as stable"]
           + ["feat: serve r2 as the canary", "feat: promote r2 to stable",
              "chore: remove the canary now that stable serves its revision", "chore: reset stable to r1",
              "feat: serve r3 as the canary", 'Revert "feat: serve r3 as the canary"'] * 3)

    def test_the_eks_cell_history_passes(self):
        out = release.gitops_history(self.log(self.EKS), self.steps(len(self.EKS)), "eks-cohost")
        self.assertTrue(out["passed"], out)

    def test_an_eks_round_missing_its_reset_fails(self):
        # Without the reset the next good round would judge r2 against r2.
        subjects = [s for i, s in enumerate(self.EKS) if i != 6]
        self.assertEqual(self.EKS[6], "chore: reset stable to r1")
        self.assertFalse(release.gitops_history(self.log(subjects), self.steps(len(subjects)), "eks-cohost")["passed"])

    def test_a_history_with_one_receipt_fails(self):
        # Receipts are matched to commits; one synced step does not stand for the twenty-three others.
        steps = [r for r in self.steps(len(self.EKS)) if r["sha"] == f"{1:040x}"]
        out = release.gitops_history(self.log(self.EKS), steps, "eks-cohost")
        self.assertFalse(out["everyStepSynced"])
        self.assertFalse(out["passed"])

    def test_a_revert_that_leaves_another_tree_fails(self):
        log = [entry + (f"tree{i}",) for i, entry in enumerate(self.log(self.EKS))]
        # Make every revert restore the tree its canary started from, then break one.
        for i, (_, _, s, _) in enumerate(log):
            if s.startswith("Revert "):
                log[i] = log[i][:3] + (log[i - 2][3],)
        steps = self.steps(len(self.EKS))
        self.assertTrue(release.gitops_history(log, steps, "eks-cohost")["passed"])
        last = max(i for i, e in enumerate(log) if e[2].startswith("Revert "))
        log[last] = log[last][:3] + ("other",)
        self.assertFalse(release.gitops_history(log, steps, "eks-cohost")["passed"])

    def test_two_bad_rounds_are_not_three(self):
        subjects = self.EKS[:-2]
        self.assertFalse(release.gitops_history(self.log(subjects), self.steps(len(subjects)), "eks-cohost")["passed"])

    def test_a_merge_breaks_linearity(self):
        log = self.log(self.SUBJECTS)
        log[4] = (log[4][0], log[3][0] + " " + log[2][0], log[4][2])
        self.assertFalse(release.gitops_history(log, self.steps(), "rehearse")["linear"])
