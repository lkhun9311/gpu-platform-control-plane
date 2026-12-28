"""The reader against a stand-in kubectl whose proxy answers from files."""

import json
import os
import re
import subprocess
import sys
import tempfile
import time
import unittest

import observe

HERE = os.path.dirname(os.path.abspath(__file__))
# mutate.py runs a copy of this file outside the repository.
REPO = os.environ.get("REPO", os.path.join(HERE, "..", ".."))
KUBECTL = '''#!{python}
import http.server, json, os, socketserver, sys
root = {root!r}
with open(root + "/starts", "a") as f:
    f.write(json.dumps(sys.argv[1:]) + "\\n")
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def address_string(self): return "x"
    def log_message(self, *a): pass
    def do_GET(self):
        with open(root + "/asked", "a") as f:
            f.write(self.path + "\\n")
        asked = sum(1 for _ in open(root + "/asked"))
        if os.path.exists(root + "/hang") and asked == 6:
            import time; time.sleep(4)
        if os.path.exists(root + "/die") and asked == 6:
            os._exit(1)
        bad = os.path.exists(root + "/refuse") and asked == 6
        kind = self.path.split("?")[0].rsplit("/", 1)[1]
        body = json.dumps({{"metadata": {{"generation": 3}}, "status": {{"observedGeneration": 3, "phase": "Ready"}}}} if kind == "chat" else
                          {{"items": [{{"endpoints": [{{"targetRef": {{"uid": "u1"}}, "conditions": {{"ready": True}}}}]}}]}} if kind == "endpointslices" else
                          {{"items": [{{"metadata": {{"name": "p", "uid": "u2" if "taken-out-of" in self.path else "u1"}}}}]}}).encode()
        self.send_response(403 if bad else 200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
class S(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True
S(sys.argv[sys.argv.index("--unix-socket") + 1], H).serve_forever()
'''


class Reader(unittest.TestCase):
    def read(self, seconds=3.5, **flags):
        with tempfile.TemporaryDirectory() as root:
            kubectl = os.path.join(root, "kubectl")
            with open(kubectl, "w", encoding="utf-8") as f:
                f.write(KUBECTL.format(python=sys.executable, root=root))
            os.chmod(kubectl, 0o755)
            for name in flags:
                open(os.path.join(root, name), "w", encoding="utf-8").close()
            tmp = os.path.join(root, "tmp")
            os.mkdir(tmp)
            out, stop = os.path.join(root, "out"), os.path.join(root, "stop")
            p = subprocess.Popen([sys.executable, "-B", "-c", "import observe, sys; observe.CALL_S = 0.5; sys.exit(observe.main(sys.argv[1:]))", "ctx", "ns", "chat", out, stop], cwd=HERE,
                                 env={**os.environ, "PATH": root + ":" + os.environ["PATH"], "TMPDIR": tmp})
            time.sleep(seconds)
            open(stop, "w", encoding="utf-8").close()
            self.assertEqual(p.wait(timeout=10), 0)
            self.assertEqual(os.listdir(tmp), [], "the reader left its socket behind")
            with open(out, encoding="utf-8") as f:
                rows = [json.loads(line) for line in f]
            with open(root + "/starts", encoding="utf-8") as f:
                starts = [json.loads(line) for line in f]
            with open(root + "/asked", encoding="utf-8") as f:
                asked = f.read().splitlines()
            return rows, starts, asked

    def test_one_proxy_serves_every_reading(self):
        rows, starts, asked = self.read()
        self.assertGreaterEqual(len(rows), 3)
        self.assertEqual(len(starts), 1)
        self.assertEqual(starts[0][:3], ["--context", "ctx", "proxy"])
        self.assertIn("--reject-methods=^(POST|PUT|PATCH|DELETE)$", starts[0])
        self.assertEqual(asked[:4], [
            "/apis/platform.lkhun9311.github.io/v1/namespaces/ns/inferencedeployments/chat",
            "/api/v1/namespaces/ns/pods?labelSelector=app.kubernetes.io%2Finstance%3Dchat",
            "/apis/discovery.k8s.io/v1/namespaces/ns/endpointslices?labelSelector=kubernetes.io%2Fservice-name%3Dchat",
            "/api/v1/namespaces/ns/pods?labelSelector=platform.lkhun9311.github.io%2Ftaken-out-of%3Dchat"])
        for r in rows:
            self.assertEqual((r["generation"], r["observed"], r["phase"]), (3, 3, "Ready"))
            self.assertEqual([(p["uid"], p["behind"]) for p in r["pods"] + r["out"]], [("u1", True), ("u2", False)])
            self.assertGreaterEqual(r["took"], 0)

    def test_the_platform_version_is_the_one_the_cluster_serves(self):
        # The stand-in answers any path, so a wrong version would pass every other test here.
        crd = os.path.join(REPO, "config", "crd", "bases", "platform.lkhun9311.github.io_inferencedeployments.yaml")
        with open(crd, encoding="utf-8") as f:
            served = re.findall(r"^    name: (\S+)$", f.read(), re.M)
        self.assertIn(observe.PLATFORM.rsplit("/", 1)[1], served)

    def test_a_refused_read_is_an_error_and_the_next_one_is_read(self):
        rows, _, _ = self.read(refuse=True)
        self.assertIn("answered 403", rows[1]["error"])
        self.assertNotIn("pods", rows[1])
        self.assertNotIn("error", rows[2])

    def test_a_read_that_hangs_is_an_error_and_the_next_one_is_read(self):
        rows, _, _ = self.read(hang=True)
        self.assertIn("error", rows[1])
        self.assertNotIn("error", rows[2])

    def test_a_proxy_that_ends_is_an_error_and_is_started_again(self):
        rows, starts, _ = self.read(die=True)
        self.assertIn("error", rows[1])
        self.assertNotIn("error", rows[2])
        self.assertEqual(len(starts), 2)


if __name__ == "__main__":
    unittest.main()
