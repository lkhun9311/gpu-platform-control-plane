#!/usr/bin/env python3
"""Open-loop load for one case of the silent node rehearsal, one JSON line per request.

Requests go through the deployment's Service on a fixed schedule, each on its own thread and connection, so a request
that hangs on a frozen node does not delay the next one and hide failures.
The answer names the engine that gave it.
Beside them, each engine named by --direct is asked at its own address once a second, because an engine the Service no
longer leads to can still be answering.
The last line is {"end": t, "scheduled": N, "records": N}; a run without it was cut short.

Usage: load.py --url URL --duration-s S [--interval-s S] [--timeout-s S] [--direct NAME=URL ...]
"""

import argparse
import json
import sys
import threading
import time
import urllib.request

LOCK = threading.Lock()
written = 0


def emit(rec):
    global written
    with LOCK:
        sys.stdout.write(json.dumps(rec, sort_keys=True) + "\n")
        sys.stdout.flush()
        written += "seq" in rec


def ask(url, timeout_s):
    """(engine, error) of one request, whichever way it ends; the whole answer has timeout_s, not each read."""
    got = {}

    def go():
        try:
            req = urllib.request.Request(url, data=b"{}", method="POST", headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=timeout_s) as r:
                got["engine"] = json.loads(r.read())["engine"]
        except Exception as e:  # noqa: BLE001 - every way a request can end is a record
            got["error"] = f"{type(e).__name__}: {e}"[:200]

    t = threading.Thread(target=go, daemon=True)
    t.start()
    t.join(timeout_s)
    # Read once, because the thread may still finish after its deadline and that answer came too late.
    end = dict(got)
    return end.get("engine"), None if "engine" in end else end.get("error", f"no answer within {timeout_s} s")


def one(seq, url, timeout_s):
    sent = time.time()
    engine, error = ask(url, timeout_s)
    emit({"seq": seq, "sent": sent, "end": time.time(), "engine": engine, "error": error})


def direct(name, url, timeout_s, until):
    while time.time() < until:
        t = time.time()
        engine, error = ask(url, timeout_s)
        # Another Pod may get the address once the engine is gone, so the name in the answer is what counts.
        emit({"direct": name, "sent": t, "end": time.time(), "answered": engine == name, "error": error})
        time.sleep(max(0.0, t + 1 - time.time()))


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--url", required=True)
    p.add_argument("--duration-s", type=float, required=True)
    p.add_argument("--interval-s", type=float, default=0.5)
    p.add_argument("--timeout-s", type=float, default=5)
    p.add_argument("--direct", action="append", default=[])
    a = p.parse_args()
    t0 = time.time()
    emit({"start": t0, "interval_s": a.interval_s, "timeout_s": a.timeout_s})
    threads = [threading.Thread(target=direct, args=(*d.split("=", 1), 1.0, t0 + a.duration_s), daemon=True) for d in a.direct]
    for t in threads:
        t.start()
    seq = 0
    while seq * a.interval_s < a.duration_s:
        time.sleep(max(0.0, t0 + seq * a.interval_s - time.time()))
        t = threading.Thread(target=one, args=(seq, a.url, a.timeout_s), daemon=True)
        t.start()
        threads.append(t)
        seq += 1
    limit = time.time() + a.timeout_s + 5
    for t in threads:
        t.join(max(0.0, limit - time.time()))
    with LOCK:
        n = written
    emit({"end": time.time(), "scheduled": seq, "records": n})


if __name__ == "__main__":
    main()
