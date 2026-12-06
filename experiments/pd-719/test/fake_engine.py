"""A stand-in for one vLLM 0.34.0 server, for the #719 kit's offline rehearsal: no GPU, no model.

It speaks the parts of the API the kit uses (/v1/completions streamed and not, /metrics, /health) and plays a P/D role:
a producer answers a do_remote_decode prefill with kv_transfer_params, a consumer given them counts a NIXL transfer and
tokens from external_kv_transfer, and every other request is computed locally.
Faults make a single defect on purpose, so each check of the kit can be shown to fail visibly:
  no_kv          the producer returns no kv_transfer_params
  fail_transfer  the consumer records a failed transfer and computes the prompt locally
  wrong_tokens   remote-prefilled requests generate different tokens from local ones
  no_nixl        the consumer exports no NIXL series at all, as vLLM does when its transfer telemetry is empty
  short_output   one request in ten stops one token early
  stall          one request in twenty pauses 1.5 s in the middle of its decode
Every number it prints is synthetic and is never reported as a result.
"""

import argparse
import asyncio
import hashlib
import json
import time

from aiohttp import web

BYTES_PER_TOKEN = 36864
BUCKETS_S = (0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0)
BUCKETS_B = (1e5, 1e6, 1e7, 5e7, 1e8, 2e8, 5e8, 1e9)


class Hist:
    def __init__(self, bounds):
        self.bounds, self.counts, self.sum, self.n = bounds, [0] * len(bounds), 0.0, 0

    def observe(self, v):
        self.n += 1
        self.sum += v
        for i, b in enumerate(self.bounds):
            if v <= b:
                self.counts[i] += 1

    def text(self, name):
        out = [f'{name}_bucket{{le="{b}",model_name="kit"}} {c}' for b, c in zip(self.bounds, self.counts)]
        out.append(f'{name}_bucket{{le="+Inf",model_name="kit"}} {self.n}')
        out.append(f'{name}_count{{model_name="kit"}} {self.n}')
        out.append(f'{name}_sum{{model_name="kit"}} {self.sum}')
        return out


class Engine:
    def __init__(self, a):
        self.a = a
        self.faults = set(filter(None, a.faults.split(",")))
        self.sem = asyncio.Semaphore(a.max_seqs)
        self.prefill_lock = asyncio.Lock()
        self.running = self.waiting = 0
        self.n = 0
        self.c = {"prompt": 0, "gen": 0, "ext": 0, "local": 0, "succ": 0, "failed": 0, "expired": 0}
        self.h_xfer, self.h_post, self.h_bytes = Hist(BUCKETS_S), Hist(BUCKETS_S), Hist(BUCKETS_B)
        self.h_itl = Hist(BUCKETS_S)
        self.blocks = 0

    def token(self, prompt, i, remote):
        seed = hashlib.sha256(json.dumps(prompt[:64]).encode()).digest()
        base = int.from_bytes(seed[:4], "big")
        if remote and "wrong_tokens" in self.faults:
            base += 7
        return 1000 + (base + 31 * i) % 140000

    async def prefill(self, ntok):
        # One prefill at a time per engine, at a fixed token rate: enough to make queues form under load.
        async with self.prefill_lock:
            await asyncio.sleep(ntok / self.a.prefill_tok_s)

    async def completions(self, request):
        body = await request.json()
        prompt = body["prompt"]
        n_out = int(body.get("max_tokens", 16))
        kv = body.get("kv_transfer_params") or {}
        self.n += 1
        idx = self.n
        self.waiting += 1
        async with self.sem:
            self.waiting -= 1
            self.running += 1
            try:
                remote = False
                if kv.get("do_remote_prefill") and self.a.role == "consumer":
                    t0 = time.time()
                    await asyncio.sleep(len(prompt) * BYTES_PER_TOKEN / self.a.xfer_bps)
                    if "fail_transfer" in self.faults:
                        self.c["failed"] += 1
                        await self.prefill(len(prompt))
                        self.c["local"] += len(prompt)
                    else:
                        remote = True
                        self.h_xfer.observe(time.time() - t0)
                        self.h_post.observe(0.0002)
                        self.h_bytes.observe(len(prompt) * BYTES_PER_TOKEN)
                        self.c["ext"] += len(prompt)
                else:
                    await self.prefill(len(prompt))
                    self.c["local"] += len(prompt)
                self.c["prompt"] += len(prompt)
                if kv.get("do_remote_decode") and self.a.role == "producer":
                    n_out = 1
                if "short_output" in self.faults and idx % 10 == 0:
                    n_out = max(1, n_out - 1)
                toks = [self.token(prompt, i, remote) for i in range(n_out)]
                usage = {"prompt_tokens": len(prompt), "completion_tokens": n_out, "total_tokens": len(prompt) + n_out}
                if not body.get("stream"):
                    await asyncio.sleep(n_out * self.a.itl_ms / 1000.0)
                    self.c["gen"] += n_out
                    self.c["succ"] += 1
                    d = {"id": f"cmpl-{idx}", "object": "text_completion", "model": "kit", "usage": usage,
                         "choices": [{"index": 0, "text": "x" * n_out, "finish_reason": "length",
                                      "token_ids": toks if body.get("return_token_ids") else None}]}
                    if kv.get("do_remote_decode") and self.a.role == "producer" and "no_kv" not in self.faults:
                        self.blocks += 1
                        d["kv_transfer_params"] = {"do_remote_prefill": True, "do_remote_decode": False,
                                                   "remote_engine_id": f"fake-{self.a.port}",
                                                   "remote_block_ids": [self.blocks], "remote_host": "127.0.0.1",
                                                   "remote_port": self.a.port + 1000}
                    return web.json_response(d)
                resp = web.StreamResponse(headers={"Content-Type": "text/event-stream"})
                await resp.prepare(request)
                for i, t in enumerate(toks):
                    gap = self.a.itl_ms / 1000.0
                    if "stall" in self.faults and idx % 20 == 0 and i == n_out // 2:
                        gap += 1.5
                    await asyncio.sleep(gap)
                    self.h_itl.observe(gap)
                    ev = {"choices": [{"index": 0, "text": "x", "token_ids": [t] if body.get("return_token_ids") else None,
                                       "finish_reason": "length" if i == n_out - 1 else None}]}
                    await resp.write(f"data: {json.dumps(ev)}\n\n".encode())
                self.c["gen"] += n_out
                self.c["succ"] += 1
                await resp.write(f"data: {json.dumps({'choices': [], 'usage': usage})}\n\n".encode())
                await resp.write(b"data: [DONE]\n\n")
                await resp.write_eof()
                return resp
            finally:
                self.running -= 1

    async def metrics(self, request):
        c = self.c
        lines = [f'vllm:num_requests_running{{model_name="kit"}} {self.running}',
                 f'vllm:num_requests_waiting{{model_name="kit"}} {self.waiting}',
                 f'vllm:kv_cache_usage_perc{{model_name="kit"}} 0.01',
                 f'vllm:prompt_tokens_total{{model_name="kit"}} {c["prompt"]}',
                 f'vllm:generation_tokens_total{{model_name="kit"}} {c["gen"]}',
                 f'vllm:request_success_total{{finished_reason="length",model_name="kit"}} {c["succ"]}',
                 f'vllm:request_success_total{{finished_reason="abort",model_name="kit"}} 0',
                 f'vllm:prompt_tokens_by_source_total{{model_name="kit",source="external_kv_transfer"}} {c["ext"]}',
                 f'vllm:prompt_tokens_by_source_total{{model_name="kit",source="local_compute"}} {c["local"]}',
                 f'vllm:num_preemptions_total{{model_name="kit"}} 0']
        lines += self.h_itl.text("vllm:inter_token_latency_seconds")
        if self.a.role == "consumer" and "no_nixl" not in self.faults:
            lines += self.h_xfer.text("vllm:nixl_xfer_time_seconds")
            lines += self.h_post.text("vllm:nixl_post_time_seconds")
            lines += self.h_bytes.text("vllm:nixl_bytes_transferred")
            lines.append(f'vllm:nixl_num_failed_transfers_total{{model_name="kit"}} {c["failed"]}')
            lines.append(f'vllm:nixl_num_kv_expired_reqs_total{{model_name="kit"}} {c["expired"]}')
        return web.Response(text="\n".join(lines) + "\n")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--role", choices=("agg", "producer", "consumer"), default="agg")
    ap.add_argument("--prefill-tok-s", type=float, default=200000.0)
    ap.add_argument("--itl-ms", type=float, default=2.0)
    ap.add_argument("--xfer-bps", type=float, default=3e9)
    ap.add_argument("--max-seqs", type=int, default=64)
    ap.add_argument("--faults", default="")
    a = ap.parse_args()
    e = Engine(a)
    app = web.Application(client_max_size=64 * 1024 * 1024)
    app.router.add_post("/v1/completions", e.completions)
    app.router.add_get("/metrics", e.metrics)
    app.router.add_get("/health", lambda r: web.Response(text="ok"))
    web.run_app(app, host="127.0.0.1", port=a.port, print=None, access_log=None)


if __name__ == "__main__":
    main()
