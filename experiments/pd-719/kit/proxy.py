"""The #719 kit's proxy: one process both arms cross, so its cost is in both.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md ("Apparatus").
agg mode forwards the unchanged request to the engine with the fewest outstanding requests.
pd mode follows vLLM v0.34.0's tests/v1/kv_connector/nixl_integration/toy_proxy_server.py: a non-streamed prefill with
max_tokens 1 and do_remote_decode, then the decode request with the kv_transfer_params the prefill returned.
One deliberate difference: a prefill response without kv_transfer_params fails the request with 502 instead of sending it to
the consumer, which would otherwise prefill locally and pass every output check.

  python proxy.py --port 8000 --mode agg --backends 127.0.0.1:8100,127.0.0.1:8101 --log proxy.jsonl
  python proxy.py --port 8000 --mode pd --producers 127.0.0.1:8100 --consumer 127.0.0.1:8101 --log proxy.jsonl
"""

import argparse
import asyncio
import itertools
import json
import time

import aiohttp
from aiohttp import web


class Picker:
    """Least outstanding, ties broken by a rotating start, so equal engines are used in turn rather than the first always."""

    def __init__(self, hosts):
        self.hosts = list(hosts)
        self.out = {h: 0 for h in self.hosts}
        self.rot = itertools.cycle(range(len(self.hosts)))

    def take(self):
        k = next(self.rot)
        order = self.hosts[k:] + self.hosts[:k]
        h = min(order, key=lambda x: self.out[x])
        self.out[h] += 1
        return h

    def give(self, h):
        self.out[h] -= 1


class Proxy:
    def __init__(self, args):
        self.mode = args.mode
        self.log = open(args.log, "a", buffering=1)
        if self.mode == "agg":
            self.backends = Picker(args.backends.split(","))
        else:
            self.producers = Picker(args.producers.split(","))
            self.consumer = args.consumer
        self.session = None

    async def start(self, app):
        # No total timeout here: the client's own whole-request deadline decides, and cutting earlier would hide its outcome.
        self.session = aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=None, sock_connect=10),
                                             connector=aiohttp.TCPConnector(limit=0))

    async def stop(self, app):
        await self.session.close()
        self.log.close()

    def record(self, rec):
        self.log.write(json.dumps(rec) + "\n")

    async def stream_back(self, request, upstream, rec):
        resp = web.StreamResponse(status=upstream.status, headers={"Content-Type": upstream.headers.get("Content-Type", "")})
        await resp.prepare(request)
        async for chunk in upstream.content.iter_any():
            if rec.get("first_byte") is None:
                rec["first_byte"] = time.time()
            await resp.write(chunk)
        await resp.write_eof()
        return resp

    async def completions(self, request):
        rid = request.headers.get("x-request-id", "")
        body = await request.json()
        rec = {"rid": rid, "mode": self.mode, "recv": time.time()}
        try:
            if self.mode == "agg":
                return await self._agg(request, body, rec)
            return await self._pd(request, body, rec)
        except asyncio.CancelledError:
            # The client left (its 30 s deadline): the upstream request is closed with the handler, so an engine stops work
            # a client no longer waits for, and the phase reached is recorded.
            rec["cancelled"] = True
            rec.setdefault("kind", "client_gone")
            raise
        except (aiohttp.ClientError, asyncio.TimeoutError, ConnectionResetError) as e:
            rec["error"] = f"{type(e).__name__}: {e}"
            rec.setdefault("kind", "upstream")
            return web.json_response({"error": rec["error"]}, status=502)
        finally:
            rec["end"] = time.time()
            self.record(rec)

    async def _agg(self, request, body, rec):
        h = self.backends.take()
        rec["backend"] = h
        try:
            rec["sent"] = time.time()
            async with self.session.post(f"http://{h}/v1/completions", json=body, headers={"x-request-id": rec["rid"]}) as up:
                rec["status"] = up.status
                return await self.stream_back(request, up, rec)
        finally:
            self.backends.give(h)

    async def _pd(self, request, body, rec):
        pre = dict(body)
        pre["kv_transfer_params"] = {"do_remote_decode": True, "do_remote_prefill": False, "remote_engine_id": None,
                                     "remote_block_ids": None, "remote_host": None, "remote_port": None}
        pre["stream"] = False
        pre["max_tokens"] = 1
        pre.pop("stream_options", None)
        # min_tokens is not supported on the prefill side, as the reference proxy notes; decode gets it back unchanged.
        pre.pop("min_tokens", None)
        pre.pop("return_token_ids", None)
        p = self.producers.take()
        rec["producer"] = p
        try:
            rec["prefill_sent"] = time.time()
            async with self.session.post(f"http://{p}/v1/completions", json=pre,
                                         headers={"x-request-id": rec["rid"]}) as up:
                rec["prefill_status"] = up.status
                pj = await up.json(content_type=None)
            rec["prefill_resp"] = time.time()
        finally:
            self.producers.give(p)
        if rec["prefill_status"] != 200:
            rec["kind"] = "prefill_http"
            return web.json_response({"error": f"prefill returned {rec['prefill_status']}"}, status=502)
        kv = pj.get("kv_transfer_params")
        rec["kv_params"] = bool(kv)
        if not kv:
            rec["kind"] = "no_kv_params"
            return web.json_response({"error": "prefill returned no KV parameters"}, status=502)
        dec = dict(body)
        dec["kv_transfer_params"] = kv
        rec["decode_sent"] = time.time()
        async with self.session.post(f"http://{self.consumer}/v1/completions", json=dec,
                                     headers={"x-request-id": rec["rid"]}) as up:
            rec["status"] = up.status
            return await self.stream_back(request, up, rec)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--mode", choices=("agg", "pd"), required=True)
    ap.add_argument("--backends")
    ap.add_argument("--producers")
    ap.add_argument("--consumer")
    ap.add_argument("--log", required=True)
    args = ap.parse_args()
    if args.mode == "agg" and not args.backends:
        ap.error("agg mode needs --backends")
    if args.mode == "pd" and not (args.producers and args.consumer):
        ap.error("pd mode needs --producers and --consumer")
    px = Proxy(args)
    app = web.Application(client_max_size=64 * 1024 * 1024)
    app.on_startup.append(px.start)
    app.on_cleanup.append(px.stop)
    app.router.add_post("/v1/completions", px.completions)
    app.router.add_get("/health", lambda r: web.Response(text="ok"))
    # handler_cancellation cancels a handler whose client disconnected, which aiohttp 3.9+ does not do by default.
    web.run_app(app, host="127.0.0.1", port=args.port, print=None, access_log=None, handler_cancellation=True)


if __name__ == "__main__":
    main()
