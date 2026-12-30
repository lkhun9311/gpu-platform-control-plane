#!/usr/bin/env python3
"""Records what vLLM's OpenAI server sends when it is asked for running token counts, byte for byte.

The socket work is hack/triton-wire/capture.py's, so both engines' files have one format and one meaning.
Every request that is compared with another carries the same X-Request-Id, because vLLM builds the stream's id from it.
The last scenario kills the server in the middle of a stream, so it must stay last.
"""

import argparse
import importlib.util
import json
import os
import sys

_spec = importlib.util.spec_from_file_location(
    "wire_capture", os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "triton-wire", "capture.py")
)
wire = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(wire)

MODEL = "wire"


def chat(tokens, **extra):
    # Greedy and with the end of sequence ignored, so the same request gives the same tokens each time.
    return {
        "model": MODEL,
        "messages": [{"role": "user", "content": "Say something short."}],
        "max_tokens": tokens,
        "temperature": 0,
        "ignore_eos": True,
        "stream": True,
        **extra,
    }


def options(**fields):
    return {"stream_options": fields}


SHORT, LONG = 8, 400
# Each entry is a name, a JSON body, how the exchange must end and the number of content frames after which the server
# is killed.
SCENARIOS = [
    ("stream-running", chat(SHORT, **options(include_usage=True, continuous_usage_stats=True)), wire.WHOLE, 0),
    ("stream-final-only", chat(SHORT, **options(include_usage=True)), wire.WHOLE, 0),
    ("stream-no-usage", chat(SHORT), wire.WHOLE, 0),
    ("stream-running-without-include", chat(SHORT, **options(continuous_usage_stats=True)), wire.WHOLE, 0),
    # vLLM refuses two choices of a greedy request, because both would be the same.
    ("stream-running-two-choices", chat(SHORT, n=2, temperature=1, seed=1, **options(include_usage=True, continuous_usage_stats=True)), wire.WHOLE, 0),
    ("cut-running", chat(LONG, **options(include_usage=True, continuous_usage_stats=True)), wire.CUT, 5),
]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--kill-cmd", required=True, help="shell command that kills the server at once")
    args = ap.parse_args()
    for name, payload, want_end, kill_after in SCENARIOS:
        got = wire.exchange(
            args.host, args.port, payload, kill_after, args.kill_cmd, mark=b'"delta":{"content"', headers="X-Request-Id: wire\r\n"
        )
        if got["end"] != want_end:
            raise SystemExit(f"{name}: the exchange ended {got['end']}, and this scenario is {want_end}")
        if not got["response"] or not got["response"][0]["bytes"].startswith("HTTP/1.1 200 "):
            raise SystemExit(f"{name}: the server refused the request: {got['response']}")
        with open(os.path.join(args.out, name + ".json"), "w", encoding="utf-8", newline="") as f:
            json.dump({"name": name, **got}, f, indent=1, ensure_ascii=True)
            f.write("\n")
        first = got["response"][0]["bytes"].split("\r\n", 1)[0] if got["response"] else "(no bytes)"
        print(f"{name}: {first}, {len(got['response'])} segments, end={got['end']}", file=sys.stderr)


if __name__ == "__main__":
    main()
