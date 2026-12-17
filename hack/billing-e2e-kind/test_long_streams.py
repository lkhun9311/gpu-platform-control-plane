#!/usr/bin/env python3
"""Checks that the engine-cut and client-cancel cells' long streams are still in flight when their fault lands.

On EKS on 2026-12-13 both cells were NOT_EXERCISED: vLLM ended every stream at end-of-sequence after about 60 tokens
although max_tokens was 1500, and the harness counted streams that had already finished as streams with content.
The kind stub ran every long stream to 2,000 tokens, so kind passed what EKS could not.

These tests run the harness's own load.sh and streams-in-flight.sh under busybox, as the client Pod does, against
the stub built from cmd/benchharness with the kind profile the harness deploys, which now ends a stream at
end-of-sequence the way vLLM does.

    python3 hack/billing-e2e-kind/test_long_streams.py
"""
import os
import re
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
HARNESS = os.path.join(ROOT, "hack", "billing-e2e-kind.sh")
LOAD = os.path.join(HERE, "load.sh")
INFLIGHT = os.path.join(HERE, "streams-in-flight.sh")


def kind_settings():
    """The long-stream profile and max_tokens the harness uses on kind, read from the harness itself."""
    with open(HARNESS) as fh:
        text = fh.read()
    kind = text[text.index("KCTX=kind-$CLUSTER"):]
    uri = re.search(r'LONG_URI="(stub://[^"]+)"', kind).group(1)
    maxtok = int(re.search(r"LONG_MAX_TOKENS=(\d+)\n", kind).group(1))
    return uri, maxtok


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class Busybox:
    """A PATH whose wget, head and the rest are busybox's, as in the busybox:1.37.0 client Pod."""

    def __init__(self, root):
        self.bin = os.path.join(root, "bb")
        os.mkdir(self.bin)
        bb = shutil.which("busybox")
        if not bb:
            raise unittest.SkipTest("busybox is not installed")
        for applet in ("sh", "wget", "head", "tr", "mkdir", "touch", "grep", "cat", "sleep"):
            os.symlink(bb, os.path.join(self.bin, applet))
        self.env = dict(os.environ, PATH=self.bin)

    def sh(self, script, *args, **kw):
        return subprocess.Popen([os.path.join(self.bin, "sh"), script, *args], env=self.env, **kw)


def in_flight(bb, d):
    p = bb.sh(INFLIGHT, d, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    out, err = p.communicate(timeout=10)
    if p.returncode != 0:
        raise AssertionError("streams-in-flight.sh exited %d: %s" % (p.returncode, err))
    return int(out.strip())


class InFlightCount(unittest.TestCase):
    """The precheck's count on attempt files in the shapes the client writes."""

    def test_counts_only_streams_with_content_no_done_and_no_exit(self):
        bb_root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, bb_root)
        bb = Busybox(bb_root)
        d = os.path.join(bb_root, "out")
        os.mkdir(d)
        chunk = 'data: {"choices":[{"index":0,"delta":{"content":"您好"},"finish_reason":null}]}\n\n'
        role = 'data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}\n\n'
        files = {
            # Finished the way every EKS stream of 2026-12-13 had at the fault: content, usage, [DONE].
            "0": role + chunk + 'data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":60}}\n\ndata: [DONE]\n\n',
            # Still streaming: the only kind a fault can cut.
            "1": role + chunk + chunk,
            # Only the role chunk so far, whose content is empty: nothing to cut yet.
            "2": role,
            # Content and no [DONE], but its wget has exited: a stream already cut by something else.
            "3": role + chunk,
            "4": role + chunk,
        }
        for i, body in files.items():
            with open(os.path.join(d, i + ".body"), "w") as fh:
                fh.write(body)
        with open(os.path.join(d, "exit.3"), "w") as fh:
            fh.write("3 1\n")
        self.assertEqual(in_flight(bb, d), 2)


class LongStreamsOnTheKindStub(unittest.TestCase):
    """The harness's load against the kind stub stays in flight for seconds, long enough for a fault to land."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp()
        cls.bb = Busybox(cls.tmp)
        binary = os.path.join(cls.tmp, "benchharness")
        subprocess.run(["go", "build", "-o", binary, "./cmd/benchharness"], cwd=ROOT, check=True)
        cls.uri, cls.maxtok = kind_settings()
        cls.port = free_port()
        cls.stub = subprocess.Popen([binary, "stub-serve", "--addr", "127.0.0.1:%d" % cls.port, "--model-path", cls.uri],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        end = time.time() + 20
        while time.time() < end:
            try:
                socket.create_connection(("127.0.0.1", cls.port), timeout=0.2).close()
                return
            except OSError:
                time.sleep(0.1)
        cls.stub.kill()
        raise RuntimeError("the stub did not listen on %d" % cls.port)

    @classmethod
    def tearDownClass(cls):
        cls.stub.kill()
        cls.stub.wait()
        shutil.rmtree(cls.tmp)

    def test_the_kind_profile_ends_at_end_of_sequence_and_streams_fast(self):
        # Without eos-after the stub cannot end a stream early, and without a short itl it cannot finish one inside
        # the harness's polling, which are the two ways vLLM differed from it on 2026-12-13.
        q = dict(kv.split("=", 1) for kv in self.uri.split("?", 1)[1].split("&"))
        self.assertIn("eos-after", q)
        self.assertLessEqual(int(q["eos-after"]), 100)
        self.assertLessEqual(int(q["itl-ms"]), 20)

    def test_every_stream_is_still_in_flight_seconds_after_all_have_content(self):
        n = 8
        out = os.path.join(self.tmp, "load")
        target = "http://127.0.0.1:%d/v1/chat/completions" % self.port
        load = self.bb.sh(LOAD, out, str(n), str(n), "t", "key", "qwen-long-stub", target, str(self.maxtok), "0",
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        try:
            reached, end = None, time.time() + 15
            while time.time() < end:
                if os.path.isdir(out) and in_flight(self.bb, out) == n:
                    reached = time.time()
                    break
                time.sleep(0.1)
            self.assertIsNotNone(reached, "the %d streams were never all in flight at once" % n)
            # The fault lands a few kubectl calls after the precheck, so every stream must outlive that by a margin.
            time.sleep(3)
            self.assertEqual(in_flight(self.bb, out), n, "streams ended within 3 s of all having content")
        finally:
            os.killpg(load.pid, signal.SIGKILL)
            load.wait()


if __name__ == "__main__":
    unittest.main()
