#!/usr/bin/env python3
"""Records what Triton's OpenAI frontend sends, byte for byte, one file per exchange.

Each request is written to a plain TCP socket and every recv is kept as its own segment with its arrival time.
Nothing parses or re-encodes the response, so the chunked framing, the line endings and a cut stream stay as sent.
An exchange ends when its body is complete by its own framing, or when the server closes or resets the connection.
The last scenario kills the server in the middle of a stream, so it must stay last.
"""

import argparse
import json
import os
import socket
import subprocess
import sys
import time

CHAT = "/v1/chat/completions"
MODELS = "/v1/models"


def chat(content, **extra):
    return {"model": "qwen", "messages": [{"role": "user", "content": content}], **extra}


USAGE = {"stream": True, "stream_options": {"include_usage": True}}
WHOLE, CUT = "complete", "closed"
# Each entry is a name, a JSON body, how the exchange must end and the number of content frames after which the server
# is killed.
# A capture whose exchange ends another way is refused, so a file's name never says more than its bytes.
# Chat completions and the model list are captured, because those are the two engine answers the gateway reads.
# The model list is asked for with a GET and no body.
SCENARIOS = [
    ("models", None, WHOLE, 0),
    ("chat-stream-usage", chat("Say something short.", **USAGE), WHOLE, 0),
    ("chat-stream-no-usage", chat("Say something short.", stream=True), WHOLE, 0),
    ("chat-json", chat("Say something short."), WHOLE, 0),
    ("chat-stream-max-tokens", chat("Say something short.", max_tokens=2, **USAGE), WHOLE, 0),
    ("error-unknown-field", chat("Say something short.", wire_unknown_field=1, **USAGE), WHOLE, 0),
    ("error-priority-field", chat("Say something short.", priority=1, **USAGE), WHOLE, 0),
    ("error-unknown-model", {**chat("Say something short.", **USAGE), "model": "absent"}, WHOLE, 0),
    ("error-two-choices", chat("Say something short.", n=2, **USAGE), WHOLE, 0),
    ("error-engine-json", chat("WIRE-FAIL-FIRST"), WHOLE, 0),
    ("error-engine-stream-first", chat("WIRE-FAIL-FIRST", **USAGE), CUT, 0),
    ("error-engine-stream-mid", chat("WIRE-FAIL-MID", **USAGE), CUT, 0),
    ("cut-server-killed", chat("WIRE-SLOW", **USAGE), CUT, 3),
]


def chunked_complete(body):
    """Walks the chunks of a chunked body and says whether the last-chunk and its closing line have arrived."""
    at = 0
    while True:
        line_end = body.find(b"\r\n", at)
        if line_end < 0:
            return False
        size = int(body[at:line_end].split(b";")[0], 16)
        at = line_end + 2
        if size == 0:
            # No trailers are expected, so the blank line follows at once.
            return body[at : at + 2] == b"\r\n"
        at += size + 2
        if at > len(body):
            return False


def body_complete(raw):
    """Says whether the response in raw is whole by its own framing."""
    head, sep, body = raw.partition(b"\r\n\r\n")
    if not sep:
        return False
    headers = head.lower()
    if b"transfer-encoding: chunked" in headers:
        return chunked_complete(body)
    for line in headers.split(b"\r\n"):
        if line.startswith(b"content-length:"):
            return len(body) >= int(line.split(b":")[1])
    return False


def exchange(host, port, payload, kill_after, kill_cmd, mark=b'"role":null', headers=""):
    """Sends one request and keeps what came back.

    The server is killed once mark has been read kill_after times, and headers are request header lines to add.
    """
    if payload is None:
        request = f"GET {MODELS} HTTP/1.1\r\nHost: triton-wire\r\n\r\n".encode()
    else:
        body = json.dumps(payload, separators=(",", ":")).encode()
        request = (
            f"POST {CHAT} HTTP/1.1\r\nHost: triton-wire\r\nContent-Type: application/json\r\n"
            f"{headers}Content-Length: {len(body)}\r\n\r\n"
        ).encode() + body
    sock = socket.create_connection((host, port), timeout=30)
    start = time.monotonic()
    sock.sendall(request)
    segments, raw, end, killed = [], b"", "complete", False
    while not body_complete(raw):
        try:
            data = sock.recv(65536)
        except ConnectionResetError:
            end = "reset"
            break
        if not data:
            end = "closed"
            break
        raw += data
        segments.append({"at_ms": round((time.monotonic() - start) * 1000, 1), "bytes": data.decode("utf-8")})
        if kill_after and not killed and raw.count(mark) >= kill_after:
            subprocess.run(kill_cmd, shell=True, check=True)
            killed = True
    sock.close()
    if kill_after and not killed:
        raise SystemExit("the stream ended before the server could be killed in the middle of it")
    if end == "reset":
        # A reset and a close are both a cut, and the replay closes either way.
        end = "closed"
    out = {"request": request.decode("utf-8"), "response": segments, "end": end}
    # A string that does not round-trip would mean the file no longer holds the bytes that were sent.
    assert "".join(s["bytes"] for s in segments).encode("utf-8") == raw
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--kill-cmd", required=True, help="shell command that kills the server process at once")
    args = ap.parse_args()
    os.makedirs(args.out, exist_ok=True)
    for name, payload, want_end, kill_after in SCENARIOS:
        rec = {"name": name, **exchange(args.host, args.port, payload, kill_after, args.kill_cmd)}
        if rec["end"] != want_end:
            raise SystemExit(f"{name}: the exchange ended {rec['end']}, and this scenario is {want_end}")
        with open(os.path.join(args.out, name + ".json"), "w", encoding="utf-8", newline="") as f:
            json.dump(rec, f, indent=1, ensure_ascii=True)
            f.write("\n")
        first = rec["response"][0]["bytes"].split("\r\n", 1)[0] if rec["response"] else "(no bytes)"
        print(f"{name}: {first}, {len(rec['response'])} segments, end={rec['end']}", file=sys.stderr)


if __name__ == "__main__":
    main()
