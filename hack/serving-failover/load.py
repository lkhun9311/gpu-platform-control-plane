#!/usr/bin/env python3
"""Open-loop load through the gateway for one failover repetition, one JSON line per request.

Requests are sent on a fixed schedule, one every --interval-s, each on its own thread, so a slow or hung request
does not delay the next send: a closed loop would send less while the engine is down and so count fewer failures.
Every request ends in exactly one record, written when it ends, carrying its scheduled and actual send times.
Requests stream and ask for the usage chunk, as clients of a chat engine do, so the stub and vLLM answer the same way.
A request is ok only when the answer is HTTP 200, the stream ends with [DONE], and the usage counts at least one generated
token; a stream cut by a dying engine therefore fails even when its status line said 200.
It stops scheduling after --duration-s or when --stop-file exists, waits for every request in flight to end
(each is bounded by --timeout-s in total, not only per socket read), and writes {"end": true, "scheduled": N, "records": N} last.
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


class Outcome:
    """One request's record, written once: by the request when it ends, or by its deadline if that comes first.

    A read blocked on a stalled stream cannot be interrupted from Python, so the deadline does not wait for it: the
    record is written at the deadline as a failure, and the thread, a daemon, is left to end or be dropped at exit.
    """

    def __init__(self, seq, sched, timeout_s):
        self.rec = {"seq": seq, "sched": sched, "sent": None, "status": None, "tokens": 0, "error": None, "rid": None}
        self.timeout_s = timeout_s
        self.done = threading.Event()
        self.lock = threading.Lock()

    def start(self):
        self.rec["sent"] = time.time()
        t = threading.Timer(self.timeout_s, self.finish, kwargs={"error": f"no answer within {self.timeout_s} s"})
        t.daemon = True
        t.start()

    def finish(self, error=None):
        with self.lock:
            if self.done.is_set():
                return
            rec = dict(self.rec)
            if error is not None:
                rec["error"] = error
            rec["end"] = time.time()
            if rec["error"] is None and rec["end"] - rec["sent"] > self.timeout_s:
                rec["error"] = f"took {rec['end'] - rec['sent']:.3f} s, more than {self.timeout_s} s"
            rec["ok"] = rec["status"] == 200 and rec["tokens"] > 0 and rec["error"] is None
            emit(rec)
            self.done.set()


def one(out, a):
    body = json.dumps({"model": a.model, "max_tokens": 4, "temperature": 0, "stream": True,
                       "stream_options": {"include_usage": True},
                       "messages": [{"role": "user", "content": "Reply with one word."}]}).encode()
    req = urllib.request.Request(a.url, data=body, method="POST", headers={
        "Content-Type": "application/json", "Authorization": "Bearer " + a.key})
    rec = out.rec
    out.start()
    try:
        with urllib.request.urlopen(req, timeout=a.timeout_s) as resp:
            rec["status"] = resp.status
            rec["rid"] = resp.headers.get("X-Request-Id")
            done = False
            for raw in resp:
                if out.done.is_set():
                    return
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
            if not done and rec["error"] is None:
                rec["error"] = "stream ended without [DONE]"
    except urllib.error.HTTPError as e:
        rec["status"] = e.code
        rec["rid"] = e.headers.get("X-Request-Id") if e.headers else None
        rec["error"] = "http"
    except Exception as e:  # noqa: BLE001 - every way a request can end must become a record
        rec["error"] = type(e).__name__ + ": " + str(e)[:200]
    out.finish()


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
    outs, seq = [], 0
    while True:
        sched = t0 + seq * a.interval_s
        if sched - t0 >= a.duration_s or (a.stop_file and os.path.exists(a.stop_file)):
            break
        delay = sched - time.time()
        if delay > 0:
            time.sleep(delay)
        out = Outcome(seq, sched, a.timeout_s)
        threading.Thread(target=one, args=(out, a), daemon=True).start()
        outs.append(out)
        seq += 1
    # Each record is written by its deadline at the latest, so this wait is bounded by --timeout-s after the last send.
    for out in outs:
        out.done.wait()
    emit({"end": True, "scheduled": seq, "records": seq})


if __name__ == "__main__":
    main()
