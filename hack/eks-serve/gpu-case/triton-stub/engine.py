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

REVISION = "aa8e72537993ba99e69dfaafa59ed015b17504d1"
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
        # The stub's "tokens" are words, so the client stub and this server count a prompt alike, as a real tokenizer would.
        prompt_tokens = len(str(body.get("prompt", "")).split()) if not chat else 1
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        time.sleep(TTFT_S)
        for _ in range(tokens):
            chunk = {"choices": [{"index": 0, "delta": {"content": "x"}} if chat else {"index": 0, "text": "x"}]}
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
            time.sleep(ITL_S)
        usage = {"choices": [], "usage": {"prompt_tokens": prompt_tokens, "completion_tokens": tokens}}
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
    # The two lines triton.sh reads from a real engine's log at start, with the registered settings, so the identity
    # gate's plumbing runs in the rehearsal; they describe no engine.
    cfg = {"log_stats": True, "env": {},
           "model_config": {"model": "Qwen/Qwen2.5-3B-Instruct", "revision": REVISION, "tokenizer_revision": REVISION,
                            "dtype": "torch.float16", "max_model_len": 16384, "generation_config": "vllm",
                            "seed": 0, "enforce_eager": False, "quantization": None},
           "scheduler_config": {"max_num_seqs": 64, "max_num_batched_tokens": 512, "async_scheduling": False,
                                "enable_chunked_prefill": True, "policy": "fcfs", "long_prefill_token_threshold": 0},
           "cache_config": {"gpu_memory_utilization": 0.8, "enable_prefix_caching": False, "block_size": 16,
                            "cache_dtype": "auto", "kv_cache_memory_bytes": None},
           "parallel_config": {"tensor_parallel_size": 1, "pipeline_parallel_size": 1, "data_parallel_size": 1},
           "compilation_config": {"mode": 3, "cudagraph_mode": "FULL_AND_PIECEWISE", "cudagraph_capture_sizes": [1],
                                  "max_cudagraph_capture_size": 1}}
    print("(EngineCore pid=1) INFO stub Initializing a V1 LLM engine (stub) with config: model='Qwen/Qwen2.5-3B-Instruct'",
          flush=True)
    print("(EngineCore pid=1) GPUCASE-RESOLVED-CONFIG " + json.dumps(cfg), file=sys.stderr, flush=True)
    server = ThreadingHTTPServer(("0.0.0.0", args.port), Handler)
    server.refuse_list_content = args.refuse_list_content
    server.serve_forever()


if __name__ == "__main__":
    main()
