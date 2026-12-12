#!/usr/bin/env python3
"""Drives the patched `vllm bench serve` completions function through fake streamed responses, on CPU.

  python3 -m unittest hack/eks-serve/gpu-case/test_bench_client_patch.py

The function is the real v0.31.0 one (hack/test/triton-phase/vllm-0.31.0-openai-completions.py), patched by
bench-client-patch.py and then executed with stand-ins for its module's helpers, so no aiohttp, tqdm or vLLM is needed.
What it pins: a request counts as completed only if the server reported its own token counts and they equal what the
client sent and asked for, and the timing fields are the ones the unpatched function would have produced.
"""

import asyncio
import dataclasses
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import traceback
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", "..", ".."))
FIXTURE = os.path.join(REPO, "hack", "test", "triton-phase", "vllm-0.31.0-openai-completions.py")
PATCH = os.path.join(HERE, "bench-client-patch.py")


@dataclasses.dataclass
class RequestFuncInput:
    prompt: str
    api_url: str
    prompt_len: int
    output_len: int
    model: str
    model_name: str | None = None
    logprobs: int | None = None


@dataclasses.dataclass
class RequestFuncOutput:
    generated_text: str = ""
    success: bool = False
    latency: float = 0.0
    output_tokens: int = 0
    ttft: float = 0.0
    itl: list = dataclasses.field(default_factory=list)
    prompt_len: int = 0
    error: str = ""
    start_time: float = 0.0


class StreamedResponseHandler:
    """Splits SSE messages on blank lines, as the client's own handler does for whole messages."""

    def __init__(self):
        self.buffer = ""

    def add_chunk(self, chunk_bytes):
        self.buffer += chunk_bytes.decode()
        out = []
        while "\n\n" in self.buffer:
            message, self.buffer = self.buffer.split("\n\n", 1)
            if message.strip():
                out.append(message.strip())
        if self.buffer.strip():
            out.append(self.buffer.strip())
            self.buffer = ""
        return out


class FakeContent:
    def __init__(self, chunks):
        self.chunks = chunks

    async def iter_any(self):
        for c in self.chunks:
            yield c


class FakeResponse:
    def __init__(self, chunks, status=200):
        self.status = status
        self.reason = "fake"
        self.content = FakeContent(chunks)

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        return False


class FakeSession:
    """Answers every post with one prepared stream and keeps the payload it was sent."""

    def __init__(self, chunks):
        self.chunks = chunks
        self.payload = None

    def post(self, url, json, headers):
        self.payload = json
        return FakeResponse(self.chunks)


def stream(n_tokens, usage):
    """The byte chunks of a streamed completion: n_tokens text chunks, then a usage chunk unless usage is None."""
    chunks = [("data: " + json.dumps({"choices": [{"index": 0, "text": "x"}], "usage": None}) + "\n\n").encode()
              for _ in range(n_tokens)]
    if usage is not None:
        chunks.append(("data: " + json.dumps({"choices": [], "usage": usage}) + "\n\n").encode())
    chunks.append(b"data: [DONE]\n\n")
    return chunks


def load_patched(work):
    """Copies the fixture, runs the patch on it, and returns its module with the helpers it expects."""
    path = os.path.join(work, "erf.py")
    shutil.copy(FIXTURE, path)
    run = subprocess.run([sys.executable, "-I", PATCH, path], capture_output=True, text=True)
    if run.returncode != 0:
        raise AssertionError(f"patch failed: {run.stdout}{run.stderr}")
    src = open(path).read()
    g = {"RequestFuncInput": RequestFuncInput, "RequestFuncOutput": RequestFuncOutput,
         "StreamedResponseHandler": StreamedResponseHandler, "aiohttp": None, "tqdm": None,
         "json": json, "sys": sys, "time": time, "traceback": traceback,
         "_validate_api_url": lambda *a: None, "_update_payload_common": lambda *a: None,
         "_get_headers": lambda: {}, "_update_headers_common": lambda *a: None}
    # The fixture is an excerpt whose annotations name the module's own types, so they are evaluated lazily.
    exec(compile("from __future__ import annotations\n" + src, path, "exec"), g)
    return g, src


class PatchedClientTest(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.mkdtemp()
        self.g, self.src = load_patched(self.work)

    def tearDown(self):
        shutil.rmtree(self.work)

    def call(self, chunks, prompt_len=1024, output_len=4, url="http://triton.gpu-case-engines.svc:8000/v1/completions"):
        session = FakeSession(chunks)
        rfi = RequestFuncInput(prompt="p", api_url=url, prompt_len=prompt_len, output_len=output_len, model="m")
        out = asyncio.run(self.g["async_request_openai_completions"](rfi, session))
        return out, session.payload

    def test_counts_that_match_pass_unchanged(self):
        out, payload = self.call(stream(4, {"prompt_tokens": 1024, "completion_tokens": 4, "total_tokens": 1028}))
        self.assertTrue(out.success, out.error)
        self.assertEqual(out.error, "")
        self.assertEqual((out.prompt_len, out.output_tokens, out.generated_text), (1024, 4, "xxxx"))
        self.assertEqual(len(out.itl), 3)
        self.assertGreater(out.ttft, 0.0)
        self.assertNotIn("repetition_penalty", payload)

    def test_vllm_keeps_repetition_penalty_and_the_same_check(self):
        out, payload = self.call(stream(4, {"prompt_tokens": 1024, "completion_tokens": 4}),
                                 url="http://vllm.gpu-case-engines.svc:8000/v1/completions")
        self.assertTrue(out.success, out.error)
        self.assertEqual(payload["repetition_penalty"], 1.0)
        out, _ = self.call(stream(4, {"prompt_tokens": 1023, "completion_tokens": 4}),
                           url="http://vllm.gpu-case-engines.svc:8000/v1/completions")
        self.assertFalse(out.success)

    def test_no_usage_chunk_fails_the_request(self):
        # Without a usage chunk the client would count output tokens by re-tokenizing the text and keep its own prompt
        # count, so a row would look checked while holding only the client's numbers.
        out, _ = self.call(stream(4, None))
        self.assertFalse(out.success)
        self.assertIn("no usage", out.error)

    def test_a_different_prompt_count_fails_the_request(self):
        out, _ = self.call(stream(4, {"prompt_tokens": 1025, "completion_tokens": 4}))
        self.assertFalse(out.success)
        self.assertIn("prompt_tokens 1025", out.error)
        self.assertIn("1024", out.error)

    def test_a_short_completion_fails_the_request(self):
        out, _ = self.call(stream(3, {"prompt_tokens": 1024, "completion_tokens": 3}))
        self.assertFalse(out.success)
        self.assertIn("completion_tokens 3", out.error)

    def test_usage_without_a_prompt_count_fails_the_request(self):
        out, _ = self.call(stream(4, {"completion_tokens": 4}))
        self.assertFalse(out.success)
        self.assertIn("prompt_tokens None", out.error)

    def test_a_request_with_no_token_still_fails_as_before(self):
        out, _ = self.call(stream(0, {"prompt_tokens": 1024, "completion_tokens": 0}))
        self.assertFalse(out.success)
        self.assertIn("Never received a valid chunk", out.error)

    def test_prompt_log_records_hash_and_client_count(self):
        # The directory does not exist yet, as /tmp/bench does not in a fresh client Pod until the run ends.
        log = os.path.join(self.work, "bench", "prompts.log")
        os.environ["GPUCASE_PROMPT_LOG"] = log
        try:
            self.call(stream(4, {"prompt_tokens": 1024, "completion_tokens": 4}))
            self.call(stream(4, None))
        finally:
            del os.environ["GPUCASE_PROMPT_LOG"]
        import hashlib
        want = hashlib.sha256(b"p").hexdigest() + " 1024"
        # A failed request is logged too, so the scorer's count is of requests sent, not of requests that passed.
        self.assertEqual(open(log).read().splitlines(), [want, want])

    def test_prompt_log_off_writes_nothing(self):
        self.call(stream(4, {"prompt_tokens": 1024, "completion_tokens": 4}))
        self.assertEqual([f for f in os.listdir(self.work) if f != "erf.py"], [])

    def test_patching_twice_changes_nothing(self):
        path = os.path.join(self.work, "erf.py")
        before = open(path).read()
        run = subprocess.run([sys.executable, "-I", PATCH, path], capture_output=True, text=True)
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertTrue(run.stdout.startswith("already patched"), run.stdout)
        self.assertEqual(open(path).read(), before)

    def test_a_client_patched_by_the_old_patch_only_is_refused(self):
        # A Pod patched by the 2026-12-09 version drops repetition_penalty but has no token check, and must not pass as
        # fully patched.
        path = os.path.join(self.work, "old.py")
        src = open(FIXTURE).read().replace(
            '        "repetition_penalty": 1.0,\n',
            '        **({} if "//triton." in api_url else {"repetition_penalty": 1.0}),\n')
        with open(path, "w") as f:
            f.write(src)
        run = subprocess.run([sys.executable, "-I", PATCH, path], capture_output=True, text=True)
        self.assertEqual(run.returncode, 1, run.stdout)
        self.assertEqual(open(path).read(), src)

    def test_a_client_whose_usage_branch_moved_is_refused(self):
        path = os.path.join(self.work, "moved.py")
        src = open(FIXTURE).read().replace('elif usage := data.get("usage"):', 'elif (usage := data.get("usage")):')
        with open(path, "w") as f:
            f.write(src)
        run = subprocess.run([sys.executable, "-I", PATCH, path], capture_output=True, text=True)
        self.assertEqual(run.returncode, 1, run.stdout)
        self.assertEqual(open(path).read(), src)


if __name__ == "__main__":
    unittest.main()
