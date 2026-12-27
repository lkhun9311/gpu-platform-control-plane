#!/usr/bin/env python3
"""Checks the engine run.sh copies from the GitOps engine, on a Deployment the operator rendered on EKS on 2026-12-26.

The rendering is taken from run.sh itself.
On the card it may add flags and nothing else, and in the kind rehearsal only the image and the arguments may differ.

    python3 -m unittest hack/eks-integration/test_engine_render.py
"""
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
SOURCE = os.path.join(ROOT, "hack", "eks-serve", "observe-study", "runs", "eks-session-20261226T0249Z", "observe-study",
                      "engine-deployment.json")
MODEL = "Qwen/Qwen2.5-3B-Instruct"
STUB = "localhost:5077/gpu-platform-e2e/benchharness@sha256:" + "a" * 64
URI = "stub://profile?tokens=2000&ttft-ms=5&itl-ms=1&eos-after=32&usage=request"
LOGS = "--enable-log-requests --enable-log-outputs"


def program():
    with open(os.path.join(HERE, "run.sh")) as fh:
        return re.search(r"\"\$ENGINE_STUB_URI\" >\"\$WORK/engine\.json\" <<'PY' \|\| return 1\n(.*?)\nPY\n", fh.read(), re.S).group(1)


class RenderTest(unittest.TestCase):

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.tmp)
        with open(SOURCE) as fh:
            d = json.load(fh)
        self.source = d["items"][0] if "items" in d else d
        c = self.source["spec"]["template"]["spec"]["containers"][0]
        # That study served the model under another name; the hold-cap engine this session copies serves MODEL.
        c["args"] = [re.sub(r"^--served-model-name=.*", "--served-model-name=" + MODEL, a) for a in c["args"]]

    def render(self, extra="", image="", uri=""):
        path = os.path.join(self.tmp, "engine.json")
        with open(path, "w") as fh:
            json.dump(self.source, fh)
        p = subprocess.run([sys.executable, "-I", "-c", program(), path, "ns", "http://otlp:4317", "run-label", "r1", MODEL,
                            extra, image, uri], capture_output=True, text=True)
        self.assertEqual(p.returncode, 0, p.stderr)
        return json.loads(p.stdout)["spec"]["template"]["spec"]

    def test_the_log_flags_are_all_that_is_added_on_the_card(self):
        plain, logged = self.render(), self.render(LOGS)
        self.assertEqual(logged["containers"][0]["args"], plain["containers"][0]["args"] + LOGS.split())
        logged["containers"][0]["args"] = plain["containers"][0]["args"]
        self.assertEqual(logged, plain)
        self.assertIn("vllm/vllm-openai@sha256:", plain["containers"][0]["image"])

    def test_the_rehearsal_changes_the_image_and_the_arguments_only(self):
        card, stub = self.render(LOGS), self.render(LOGS, STUB, URI)
        self.assertEqual(stub["containers"][0]["image"], STUB)
        self.assertEqual(stub["containers"][0]["resources"]["limits"]["nvidia.com/gpu"], "1")
        self.assertTrue(stub["tolerations"] and stub["affinity"])
        for k in ("image", "args"):
            stub["containers"][0][k] = card["containers"][0][k]
        self.assertEqual(stub, card)

    def test_the_stub_starts_on_the_arguments_and_holds_a_long_stream(self):
        binary = os.path.join(self.tmp, "benchharness")
        subprocess.run(["go", "build", "-o", binary, "./cmd/benchharness"], cwd=ROOT, check=True)
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        args = ["--port=%d" % port if a.startswith("--port=") else a
                for a in self.render(LOGS, STUB, URI)["containers"][0]["args"]]
        self.assertIn("--port=%d" % port, args)
        p = subprocess.Popen([binary, "stub-serve", *args], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        self.addCleanup(p.stderr.close)
        self.addCleanup(p.wait)
        self.addCleanup(p.kill)
        base = "http://127.0.0.1:%d" % port
        for _ in range(100):
            self.assertIsNone(p.poll(), "the stub exited on the rendered arguments")
            try:
                urllib.request.urlopen(base + "/health", timeout=1).close()
                break
            except OSError:
                time.sleep(0.1)

        def tokens(**more):
            body = {"model": MODEL, "messages": [{"role": "user", "content": "x"}], "stream": True,
                    "stream_options": {"include_usage": True}, **more}
            req = urllib.request.Request(base + "/v1/chat/completions", json.dumps(body).encode(), {"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=60) as r:
                return int(re.findall(r'"completion_tokens":(\d+)', r.read().decode())[-1])
        self.assertEqual(tokens(), 32)
        self.assertEqual(tokens(max_tokens=1500, min_tokens=1500), 1500)


class StubRefusalTest(unittest.TestCase):

    def refused(self, **env):
        with tempfile.TemporaryDirectory() as tmp:
            images = os.path.join(tmp, "images.env")
            open(images, "w").close()
            p = subprocess.run(["bash", os.path.join(HERE, "run.sh"), os.path.join(tmp, "out")], capture_output=True, text=True,
                               env=dict(os.environ, IMAGES_ENV=images, DEADLINE="9999999999", CONFIRM_CONTEXT=env["CONTEXT"], **env))
        return p.returncode, p.stderr

    def test_a_stub_never_reaches_the_paid_card(self):
        good = {"TARGET": "eks", "ENGINE_STUB_IMAGE": STUB, "ENGINE_STUB_URI": URI}
        rc, err = self.refused(CONTEXT="gpu-platform", **good)
        self.assertEqual(rc, 2)
        self.assertIn("is not one", err)
        for change in ({"ENGINE_STUB_IMAGE": "stub:tag"}, {"ENGINE_STUB_URI": ""}):
            rc, err = self.refused(CONTEXT="kind-x", **dict(good, **change))
            self.assertEqual(rc, 2)
            self.assertIn("must name a digest", err)
        # On a kind context it goes on to the next thing this call lacks.
        self.assertNotIn("ENGINE_STUB", self.refused(CONTEXT="kind-x", **good)[1])


if __name__ == "__main__":
    unittest.main()
