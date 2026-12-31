#!/usr/bin/env python3
"""Sends chat requests through the gateway at a steady rate and writes one row per request.

A row says when the request was sent, when its answer ended, the status, and which deployment's word the answer carried.
The stub engines of the rehearsal say one word each, so the answer itself names who gave it.
The rehearsal measures the candidate's share from these rows, on the client's side of the gateway.
"""
import argparse
import json
import os
import threading
import time
import urllib.error
import urllib.request


def one(url, key, model, words, timeout):
    body = json.dumps({"model": model, "stream": False, "max_tokens": 2,
                       "messages": [{"role": "user", "content": "hi"}]}).encode()
    req = urllib.request.Request(url, data=body, headers={"Authorization": "Bearer " + key, "Content-Type": "application/json"})
    sent = time.time()
    status, text = 0, ""
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            status, text = resp.status, resp.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        status = e.code
    except Exception as e:  # A request with no answer is a row too, with status 0 and the error's kind.
        text = type(e).__name__
    said = [w for w in words if status == 200 and w in text]
    return {"sent": sent, "ended": time.time(), "status": status,
            "said": said[0] if len(said) == 1 else ("" if status == 200 else text if status == 0 else "")}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--words", required=True, help="the words the deployments say, comma separated")
    ap.add_argument("--rows", required=True)
    ap.add_argument("--stop-file", required=True)
    ap.add_argument("--rate", type=float, default=20.0, help="requests a second")
    ap.add_argument("--max-s", type=float, default=900.0)
    ap.add_argument("--timeout", type=float, default=10.0)
    a = ap.parse_args()
    words = a.words.split(",")
    lock = threading.Lock()
    deadline = time.time() + a.max_s
    crashed = []

    with open(a.rows, "a", buffering=1) as out:
        def send():
            try:
                row = one(a.url, a.key, a.model, words, a.timeout)
                with lock:
                    out.write(json.dumps(row) + "\n")
            except BaseException as e:
                # A thread's exception ends the thread alone, and the other requests would hide the missing one.
                crashed.append(e)
                raise

        # Each request has a thread of its own, so requests that wait for a gateway that is gone hold back no later one.
        # A request ends at its timeout, so about rate times timeout of them wait at once.
        threads, nxt = [], time.time()
        while time.time() < deadline and not os.path.exists(a.stop_file) and not crashed:
            t = threading.Thread(target=send)
            t.start()
            threads = [x for x in threads if x.is_alive()] + [t]
            nxt = max(nxt + 1 / a.rate, time.time())
            time.sleep(max(0.0, nxt - time.time()))
        for t in threads:
            t.join()
    if crashed:
        raise SystemExit(4)
    # Ending at the deadline means nobody stopped it, so the scenario ran longer than the load covered.
    raise SystemExit(0 if os.path.exists(a.stop_file) else 3)


if __name__ == "__main__":
    main()
