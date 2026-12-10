#!/usr/bin/env python3
"""Streams chat completions through the gateway and judges one serving release.

A release passes only if every request answers 200, every data chunk names the expected model, the stream ends
with [DONE], and the first content chunk arrives inside the TTFT bound.
Every response is written raw to --raw as it arrives, so a verdict can be re-read from what the gateway sent.
The verdict is the last stdout line, as JSON, and the exit status is 0 for a pass and 1 for a fail.
Each failed request names its causes as fixed codes, so a checker never has to parse the reason text:
status, transport, timeout, stream-error, no-chunks, wrong-model, no-done, no-ttft, ttft.
Each request also lists the model names its chunks carried, in first-seen order.

--prompt-file and --max-tokens let a real engine be smoked on a fixed long prompt with a bounded answer.
--warmup sends that many requests first, recorded under "warmup" and never judged.
A fresh engine's first request carries one-off start-up work, so a bound on it would judge the start, not the release.

One monotonic budget (--budget-s) covers the whole run: connect, headers, body, error body, the 404 retry and its
sleep.
A timer interrupts whatever call is blocked when the budget or the request's own limit runs out, so a stream that
sends bytes without a newline, or never ends, cannot hold the restore that runs after this.

Usage: smoke.py --url URL --key KEY --model NAME --ttft-bound-ms N --requests N --budget-s N --raw FILE
                [--prompt-file FILE] [--max-tokens N] [--warmup N]
"""

import argparse
import codecs
import http.client
import json
import re
import signal
import sys
import time
import urllib.parse
import uuid

# A route the gateway has not cached yet answers 404 for a moment after a model is renamed, and that is not the
# release's fault, so only that answer is retried, and only for this long.
ROUTE_SETTLE_S = 30
RETRY_SLEEP_S = 2
READ_SIZE = 4096
# SSE ends a line with CRLF, a lone LF or a lone CR.
EOL = re.compile(rb"\r\n|\r|\n")
BOM = b"\xef\xbb\xbf"


class Timeout(Exception):
    """Raised by the interval timer when a request's limit or the run's budget runs out."""


def on_alarm(signum, frame):
    raise Timeout()


def arm(until):
    # A zero delay would disarm the timer, so a deadline already passed fires at once instead.
    signal.setitimer(signal.ITIMER_REAL, max(until - time.monotonic(), 0.001))


def disarm():
    signal.setitimer(signal.ITIMER_REAL, 0)


def one(url, key, model, until, run_until, raw, prompt="hi", max_tokens=None):
    """Sends one streamed request and reads it until it ends or `until` passes."""
    u = urllib.parse.urlsplit(url)
    conn_cls = http.client.HTTPSConnection if u.scheme == "https" else http.client.HTTPConnection
    req = {"model": model, "messages": [{"role": "user", "content": prompt}], "stream": True}
    # Without a cap a real engine answers a long prompt at length, and the answer's length is not what is judged.
    if max_tokens is not None:
        req["max_tokens"] = max_tokens
    body = json.dumps(req).encode()
    t0 = time.monotonic()
    result = {"status": None, "ttft_ms": None, "models": [], "chunks": 0, "done": False, "error": None,
              "causes": []}
    conn = None
    pending = b""

    data_lines = []

    def line(text):
        # An SSE event is its data lines up to a blank line, so a payload counts only once its event is dispatched.
        # SSE allows one optional space after "data:", so both forms are read.
        text = text.rstrip("\r")
        if text == "":
            if data_lines:
                event("\n".join(data_lines))
                data_lines.clear()
            return
        if text.startswith("data:"):
            value = text[len("data:"):]
            data_lines.append(value[1:] if value.startswith(" ") else value)

    def event(payload):
        payload = payload.strip()
        if payload == "[DONE]":
            result["done"] = True
            return
        # Anything after [DONE] means the stream did not end there.
        result["done"] = False
        result["chunks"] += 1
        try:
            chunk = json.loads(payload)
        except ValueError:
            result["models"].append(None)
            return
        result["models"].append(chunk.get("model") if isinstance(chunk, dict) else None)
        choices = chunk.get("choices", []) if isinstance(chunk, dict) else []
        if result["ttft_ms"] is None and any(isinstance(c, dict) and (c.get("delta") or {}).get("content")
                                             for c in choices):
            result["ttft_ms"] = round((time.monotonic() - t0) * 1000, 1)

    try:
        arm(until)
        conn = conn_cls(u.hostname, u.port, timeout=max(until - time.monotonic(), 0.001))
        path = u.path + ("?" + u.query if u.query else "")
        conn.request("POST", path, body=body, headers={"Authorization": "Bearer " + key,
                                                        "Content-Type": "application/json"})
        resp = conn.getresponse()
        result["status"] = resp.status
        raw.write(f"--- HTTP {resp.status}\n")
        raw.flush()
        # An incremental decoder keeps a character that a read boundary splits whole in the raw file.
        decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
        first = True
        skip_lf = False
        while True:
            data = resp.read1(READ_SIZE)
            if not data:
                raw.write(decoder.decode(b"", final=True))
                break
            raw.write(decoder.decode(data))
            raw.flush()
            if resp.status != 200:
                continue
            pending += data
            if first:
                # A stream may open with a byte order mark, which SSE strips before the first field.
                # The mark can arrive split across reads, so a prefix of it waits for the next read.
                if len(pending) < len(BOM) and BOM.startswith(pending):
                    continue
                if pending.startswith(BOM):
                    pending = pending[len(BOM):]
                first = False
            # A CR ends its line at once, so the first token is timed when it arrives.
            # When that CR was the first half of a CRLF, the LF that starts the next read is dropped.
            if skip_lf and pending.startswith(b"\n"):
                pending = pending[1:]
            skip_lf = pending.endswith(b"\r")
            *lines, pending = EOL.split(pending)
            for ln in lines:
                line(ln.decode(errors="replace"))
        # What follows the last line end is a remainder, not a blank line, so it ends a field but never dispatches
        # an event; an event never closed by a blank line is dropped, as an SSE client drops it.
        if pending and resp.status == 200:
            line(pending.decode(errors="replace"))
        disarm()
    except Timeout:
        which = "run budget" if until >= run_until else "request limit"
        result["error"] = f"timeout: {which} ran out after {time.monotonic() - t0:.1f}s"
        result["causes"].append("timeout")
        raw.write(f"\n--- {result['error']}\n")
    except (OSError, http.client.HTTPException, ValueError) as e:
        disarm()
        result["error"] = str(e) or type(e).__name__
        result["causes"].append("transport" if result["status"] is None else "stream-error")
        raw.write(f"\n--- {'transport' if result['status'] is None else 'stream'} error {result['error']}\n")
    finally:
        disarm()
        if conn is not None:
            conn.close()
    return result


def judge(r, model, bound_ms):
    """Adds the reasons and the cause codes for one request; an empty list is a pass."""
    reasons = []
    causes = list(r["causes"])
    if r["status"] != 200:
        reasons.append(f"status {r['status']}")
        if r["status"] is not None:
            causes.append("status")
    if r["error"]:
        reasons.append(f"error {r['error']}")
    if r["status"] == 200:
        if r["chunks"] == 0:
            reasons.append("no data chunks")
            causes.append("no-chunks")
        wrong = sorted({str(m) for m in r["models"] if m != model})
        if wrong:
            reasons.append(f"chunks named model {wrong}, want {model}")
            causes.append("wrong-model")
        if not r["done"]:
            reasons.append("stream did not end with [DONE]")
            causes.append("no-done")
        if r["ttft_ms"] is None:
            reasons.append("no content chunk, so no TTFT")
            causes.append("no-ttft")
        elif r["ttft_ms"] > bound_ms:
            reasons.append(f"TTFT {r['ttft_ms']} ms over the {bound_ms} ms bound")
            causes.append("ttft")
    r["reasons"] = reasons
    r["causes"] = sorted(set(causes))
    return reasons


def run(a, raw):
    t0 = time.monotonic()
    run_until = t0 + a.budget_s
    request_s = a.ttft_bound_ms / 1000 + 15
    settle_until = t0 + ROUTE_SETTLE_S
    results, warmup, causes = [], [], []
    while len(results) < a.requests:
        if time.monotonic() >= run_until:
            causes.append("timeout")
            raw.write(f"\n--- timeout: run budget of {a.budget_s}s ran out before request {len(warmup) + len(results) + 1}\n")
            break
        warming = len(warmup) < a.warmup
        if warming:
            raw.write(f"--- warmup {len(warmup) + 1}\n")
        r = one(a.url, a.key, a.model, min(time.monotonic() + request_s, run_until), run_until, raw,
                a.prompt, a.max_tokens)
        if r["status"] == 404 and not results and not warmup and time.monotonic() < min(settle_until, run_until):
            try:
                arm(run_until)
                time.sleep(min(RETRY_SLEEP_S, max(run_until - time.monotonic(), 0)))
                disarm()
            except Timeout:
                pass
            finally:
                disarm()
            if time.monotonic() < run_until:
                continue
            # The budget ran out during the retry wait, so this 404 is the answer, and the timeout says why.
            r["causes"].append("timeout")
            raw.write(f"\n--- timeout: run budget of {a.budget_s}s ran out while the route settled\n")
        judge(r, a.model, a.ttft_bound_ms)
        (warmup if warming else results).append(r)
    failed = [r for r in results if r["reasons"]] or len(results) < a.requests

    def row(r):
        return dict({k: r[k] for k in ("status", "ttft_ms", "chunks", "done", "causes", "reasons")},
                    models=list(dict.fromkeys(r["models"])))
    out = {"pass": not failed and not causes, "model": a.model, "ttft_bound_ms": a.ttft_bound_ms, "runId": a.run_id,
           "requested": a.requests, "budget_s": a.budget_s, "elapsed_s": round(time.monotonic() - t0, 2),
           "causes": sorted(set(causes)), "requests": [row(r) for r in results]}
    # Only a smoke that asked for these records them, so the stub pipeline's summaries keep their shape.
    if a.warmup or a.prompt_file or a.max_tokens is not None:
        out.update(warmupRequested=a.warmup, warmup=[row(r) for r in warmup], maxTokens=a.max_tokens,
                   promptFile=a.prompt_file, promptChars=len(a.prompt))
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--ttft-bound-ms", type=float, required=True)
    ap.add_argument("--requests", type=int, default=3)
    ap.add_argument("--budget-s", type=float, required=True)
    ap.add_argument("--raw", required=True)
    # Names this one smoke, so a checker can tell one run copied into several records from several runs.
    ap.add_argument("--run-id", default=uuid.uuid4().hex)
    ap.add_argument("--prompt-file", help="the user message to send, read whole; default the two letters 'hi'")
    ap.add_argument("--max-tokens", type=int, help="max_tokens for every request; default none sent")
    ap.add_argument("--warmup", type=int, default=0, help="requests sent first and never judged")
    a = ap.parse_args()
    if a.requests < 1 or a.budget_s <= 0 or a.warmup < 0 or (a.max_tokens is not None and a.max_tokens < 1):
        print(json.dumps({"pass": False, "causes": ["usage"],
                          "reasons": ["--requests and --max-tokens must be at least 1, --warmup at least 0 and --budget-s above 0"]}))
        return 1
    a.prompt = "hi"
    if a.prompt_file:
        try:
            with open(a.prompt_file, encoding="utf-8") as f:
                a.prompt = f.read()
        except OSError as e:
            print(json.dumps({"pass": False, "causes": ["usage"], "reasons": [f"cannot read --prompt-file: {e}"]}))
            return 1
        if not a.prompt:
            print(json.dumps({"pass": False, "causes": ["usage"], "reasons": ["--prompt-file is empty"]}))
            return 1
    signal.signal(signal.SIGALRM, on_alarm)
    with open(a.raw, "a", encoding="utf-8") as raw:
        verdict = run(a, raw)
    print(json.dumps(verdict))
    return 0 if verdict["pass"] else 1


if __name__ == "__main__":
    sys.exit(main())
