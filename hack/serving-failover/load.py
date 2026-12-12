#!/usr/bin/env python3
"""Open-loop load through the gateway for one failover repetition, one JSON line per request.

Requests are sent on a fixed schedule, one every --interval-s, each on its own thread, so a slow or hung request
does not delay the next send: a closed loop would send less while the engine is down and so count fewer failures.
Every request ends in exactly one record, written when it ends, carrying its scheduled and actual send times.
Requests stream and ask for the usage chunk, as clients of a chat engine do, so the stub and vLLM answer the same way.
A request is ok only when the answer is HTTP 200, the stream ends with [DONE], and the usage counts at least one generated
token; a stream cut by a dying engine therefore fails even when its status line said 200.
It stops scheduling after --duration-s or when --stop-file exists, waits for every request in flight to end
(each is bounded by --timeout-s), and writes {"end": true, "scheduled": N, "records": N} last.
A run without that last line was cut short, and the scorer refuses it.

Usage: load.py --url URL --key KEY --model M --interval-s S --duration-s S --timeout-s S [--stop-file F]
"""

import argparse
import json
import os
import sys
import threading
import time
import urllib.error
import urllib.request

LOCK = threading.Lock()


def emit(rec):
    with LOCK:
        sys.stdout.write(json.dumps(rec, sort_keys=True) + "\n")
        sys.stdout.flush()


def one(seq, sched, a):
    body = json.dumps({"model": a.model, "max_tokens": 4, "temperature": 0, "stream": True,
                       "stream_options": {"include_usage": True},
                       "messages": [{"role": "user", "content": "Reply with one word."}]}).encode()
    req = urllib.request.Request(a.url, data=body, method="POST", headers={
        "Content-Type": "application/json", "Authorization": "Bearer " + a.key})
    rec = {"seq": seq, "sched": sched, "sent": time.time(), "status": None, "tokens": 0, "error": None, "rid": None}
    try:
        with urllib.request.urlopen(req, timeout=a.timeout_s) as resp:
            rec["status"] = resp.status
            rec["rid"] = resp.headers.get("X-Request-Id")
            done = False
            for raw in resp:
                line = raw.decode().strip()
                if not line.startswith("data:"):
                    continue
                payload = line[len("data:"):].strip()
                if payload == "[DONE]":
                    done = True
                    break
                usage = json.loads(payload).get("usage") or {}
                if usage.get("completion_tokens"):
                    rec["tokens"] = int(usage["completion_tokens"])
            if not done:
                rec["error"] = "stream ended without [DONE]"
    except urllib.error.HTTPError as e:
        rec["status"] = e.code
        rec["rid"] = e.headers.get("X-Request-Id") if e.headers else None
        rec["error"] = "http"
    except Exception as e:  # noqa: BLE001 - every way a request can end must become a record
        rec["error"] = type(e).__name__ + ": " + str(e)[:200]
    rec["end"] = time.time()
    rec["ok"] = rec["status"] == 200 and rec["tokens"] > 0 and rec["error"] is None
    emit(rec)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--interval-s", type=float, required=True)
    ap.add_argument("--duration-s", type=float, required=True)
    ap.add_argument("--timeout-s", type=float, required=True)
    ap.add_argument("--stop-file", default="")
    a = ap.parse_args()
    t0 = time.time()
    emit({"start": True, "t0": t0, "interval_s": a.interval_s, "timeout_s": a.timeout_s})
    threads, seq = [], 0
    while True:
        sched = t0 + seq * a.interval_s
        if sched - t0 >= a.duration_s or (a.stop_file and os.path.exists(a.stop_file)):
            break
        delay = sched - time.time()
        if delay > 0:
            time.sleep(delay)
        th = threading.Thread(target=one, args=(seq, sched, a), daemon=True)
        th.start()
        threads.append(th)
        seq += 1
    for th in threads:
        th.join()
    emit({"end": True, "scheduled": seq, "records": seq})


if __name__ == "__main__":
    main()
