#!/usr/bin/env python3
"""Sends one short streamed request at a time through the gateway, for the whole run, and records every answer.

It measures whether the release that is currently applied serves, from the client's side, while the gate works.
Each record carries the phase and model the runner had written to --target-file when the request was sent.
The prober never decides which release it should hit, so a record cannot be credited to a phase it was not sent in.
A record is ok only when the answer is HTTP 200, ends with [DONE], has content and names the targeted model in every
chunk.

It stops when --stop-file exists, and writes one JSON line per request to stdout, flushed as it goes.
Its last line is {"end": true, "records": N}, written only on a clean stop.
Usage: probe.py --url URL --key KEY --target-file F --stop-file F --interval-s N --timeout-s N
"""

import argparse
import json
import os
import signal
import sys
import time

# The smoke's request and reader are reused, so a probe and a smoke read a stream by the same rules.
# Run with -I, the script's own directory is not on the path, so it is added by name.
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import smoke  # noqa: E402

PROMPT = "Reply with one word."
MAX_TOKENS = 4


def read_target(path):
    """Returns (phase, model) from the target file, or (None, None) when it is absent or malformed."""
    try:
        with open(path, encoding="utf-8") as f:
            parts = f.read().split()
    except OSError:
        return None, None
    return (parts[0], parts[1]) if len(parts) == 2 else (None, None)


def ok(r, model):
    return (r["status"] == 200 and r["done"] is True and r["chunks"] > 0 and r["ttft_ms"] is not None
            and r["models"] == [model] and not r["causes"])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--target-file", required=True)
    ap.add_argument("--stop-file", required=True)
    ap.add_argument("--interval-s", type=float, required=True)
    ap.add_argument("--timeout-s", type=float, required=True)
    a = ap.parse_args()
    signal.signal(signal.SIGALRM, smoke.on_alarm)
    seq = 0
    with open(os.devnull, "w", encoding="utf-8") as raw:
        while not os.path.exists(a.stop_file):
            start = time.monotonic()
            wall = time.time()
            phase, model = read_target(a.target_file)
            rec = {"seq": seq, "wall": round(wall, 3), "phase": phase, "model": model}
            if model is None:
                rec.update(ok=False, status=None, causes=["no-target"])
            else:
                until = start + a.timeout_s
                r = smoke.one(a.url, a.key, model, until, until, raw, PROMPT, MAX_TOKENS)
                r["models"] = list(dict.fromkeys(r["models"]))
                rec.update(ok=ok(r, model), status=r["status"], ttft_ms=r["ttft_ms"], done=r["done"],
                           chunks=r["chunks"], models=r["models"], causes=r["causes"], error=r["error"],
                           elapsed_ms=round((time.monotonic() - start) * 1000, 1))
            print(json.dumps(rec), flush=True)
            seq += 1
            time.sleep(max(a.interval_s - (time.monotonic() - start), 0))
    # The last line says how many records came before it, so a file cut short, or a prober that died, cannot pass for
    # a whole run: its records would still be numbered 0 to n-1, and only this line is missing.
    print(json.dumps({"end": True, "records": seq}), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
