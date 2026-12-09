#!/usr/bin/env python3
"""A stand-in for `vllm serve` on kind, taking the arguments the controller renders, for the release gate's rehearsal.

It is never used on the GPU run.
rehearse-kind.sh tags its image in the kind node's containerd under the pinned vLLM digest, so the operator's own
rendering, the CRD's image rule and the Recreate rollout all run unchanged around it.

What it imitates, and why each matters to the gate:
  * a revision the Hub does not have ends the process with an error, as vLLM's configuration fetch does, so the
    never-ready candidate restarts and is never Ready;
  * /health answers 503 until a start-up delay has passed, as a loading engine does;
  * the first content waits a prefill time proportional to the prompt and to the model's size, with the 7B about
    2.3 times the 3B, so the slow candidate is slow for the same reason the real one is expected to be;
  * every chunk names --served-model-name, and the stream ends with [DONE].
Its timings are configuration, not measurements of any engine.
"""

import argparse
import json
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

# Revision to (repository, start-up seconds, prefill milliseconds per prompt character).
# 0.034 ms a character is about 1.3 s for the 40,000-character prompt, the order of the A10G's measured 1.35 s.
KNOWN = {
    "aa8e72537993ba99e69dfaafa59ed015b17504d1": ("Qwen/Qwen2.5-3B-Instruct", 8, 0.034),
    # The two-card healthy candidate's revision: the parent commit, which differs from aa8e7253 only in README.md.
    "82f42baa094a9600e39ccd80d34058aeeb3abbc1": ("Qwen/Qwen2.5-3B-Instruct", 8, 0.034),
    "a09a35458c702b33eeacc393d103063234e8bc28": ("Qwen/Qwen2.5-7B-Instruct", 15, 0.078),
}
ITL_S = 0.02


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("model")
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--served-model-name", required=True)
    ap.add_argument("--revision", required=True)
    ap.add_argument("--tokenizer-revision", required=True)
    a, rest = ap.parse_known_args()
    print(f"fake-vllm: non-default args model={a.model} served={a.served_model_name} revision={a.revision} "
          f"rest={rest}", flush=True)
    known = KNOWN.get(a.revision)
    if known is None or known[0] != a.model:
        time.sleep(2)
        print(f"fake-vllm: RevisionNotFoundError: {a.model} has no revision {a.revision}", file=sys.stderr, flush=True)
        return 1
    _, startup_s, ms_per_char = known
    ready_at = time.monotonic() + startup_s
    running = [0]
    lock = threading.Lock()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args):
            pass

        def plain(self, code, body, ctype="text/plain"):
            data = body.encode()
            self.send_response(code)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            if self.path == "/health":
                self.plain(200 if time.monotonic() >= ready_at else 503, "")
            elif self.path == "/metrics":
                with lock:
                    n = running[0]
                self.plain(200, f'vllm:num_requests_running{{model_name="{a.served_model_name}"}} {n}\n'
                                f'vllm:num_requests_waiting{{model_name="{a.served_model_name}"}} 0\n'
                                f'vllm:kv_cache_usage_perc{{model_name="{a.served_model_name}"}} 0\n')
            elif self.path == "/v1/models":
                self.plain(200, json.dumps({"data": [{"id": a.served_model_name}]}), "application/json")
            else:
                self.plain(404, "")

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
            if time.monotonic() < ready_at:
                self.plain(503, "loading")
                return
            if body.get("model") != a.served_model_name:
                self.plain(404, json.dumps({"error": f"model {body.get('model')} does not exist"}), "application/json")
                return
            chars = sum(len(m.get("content") or "") for m in body.get("messages") or [])
            tokens = int(body.get("max_tokens") or 16)
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Connection", "close")
            self.end_headers()
            with lock:
                running[0] += 1
            try:
                time.sleep(chars * ms_per_char / 1000)
                for i in range(tokens):
                    chunk = {"id": "fake", "object": "chat.completion.chunk", "model": a.served_model_name,
                             "choices": [{"index": 0, "delta": {"content": f"t{i} "}, "finish_reason": None}]}
                    self.wfile.write(f"data: {json.dumps(chunk)}\n\n".encode())
                    self.wfile.flush()
                    time.sleep(ITL_S)
                self.wfile.write(b"data: [DONE]\n\n")
                self.wfile.flush()
            except OSError:
                pass
            finally:
                with lock:
                    running[0] -= 1
            self.close_connection = True

    ThreadingHTTPServer(("0.0.0.0", a.port), Handler).serve_forever()
    return 0


if __name__ == "__main__":
    sys.exit(main())
