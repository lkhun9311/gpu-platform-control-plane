"""A stand-in for vLLM's and Triton's OpenAI servers, for rehearse-triton-kind.sh only.

    python3 engine.py --port 8000 [--refuse-uri-vllm-port]

It answers /health, /health/ready and a streamed /v1/completions or /v1/chat/completions with fixed timings, so
triton.sh's control flow runs end to end on kind; none of its numbers describe either product.
--refuse-list-content makes it answer 500 to a chat whose message content is a list of parts, as Triton 26.10's OpenAI
frontend does: it hands the list to the Qwen chat template, which raises TypeError, and that stopped every Triton request
of the paid run on 2026-12-08.
--refuse-uri-vllm-port makes it exit at startup on a VLLM_PORT that holds a URI, as vLLM 0.31.0 does
(vllm/envs.py, get_vllm_port), which is what stopped the paid Triton phase on 2026-12-06.
"""

import argparse
import json
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TTFT_S = 0.02
ITL_S = 0.002


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path in ("/health", "/health/ready", "/v1/models"):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"{}")
        else:
            self.send_error(404)

    def do_POST(self):
        if self.path not in ("/v1/completions", "/v1/chat/completions"):
            self.send_error(404)
            return
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        chat = self.path == "/v1/chat/completions"
        if chat and self.server.refuse_list_content and any(isinstance(m.get("content"), list) for m in body.get("messages", [])):
            self.send_error(500, "TypeError: can only concatenate str (not \"list\") to str")
            return
        tokens = int(body.get("max_completion_tokens") or body.get("max_tokens") or 16)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        time.sleep(TTFT_S)
        for _ in range(tokens):
            chunk = {"choices": [{"index": 0, "delta": {"content": "x"}} if chat else {"index": 0, "text": "x"}]}
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
            time.sleep(ITL_S)
        usage = {"choices": [], "usage": {"prompt_tokens": 1, "completion_tokens": tokens}}
        self.wfile.write(b"data: " + json.dumps(usage).encode() + b"\n\ndata: [DONE]\n\n")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8000)
    ap.add_argument("--refuse-uri-vllm-port", action="store_true")
    ap.add_argument("--refuse-list-content", action="store_true")
    args = ap.parse_args()
    port = os.environ.get("VLLM_PORT", "")
    if args.refuse_uri_vllm_port and "://" in port:
        print(f"ValueError: VLLM_PORT {port!r} appears to be a URI (stub of vLLM 0.31.0's get_vllm_port)", file=sys.stderr)
        sys.exit(1)
    server = ThreadingHTTPServer(("0.0.0.0", args.port), Handler)
    server.refuse_list_content = args.refuse_list_content
    server.serve_forever()


if __name__ == "__main__":
    main()
