"""A stand-in for Triton's OpenAI-compatible frontend that says which engine answers.

It takes the rendered command line, waits STUB_START_S as an engine loading its weights would, and only then listens.
It holds no model and no GPU.
"""

import argparse
import http.server
import json
import os
import signal
import socket
import sys
import time


class Handler(http.server.BaseHTTPRequestHandler):
    def answer(self, status, body):
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        self.answer(200 if self.path == "/health/ready" else 404, {})

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self.answer(200, {"engine": socket.gethostname()})

    def log_message(self, *args):
        pass


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--openai-port", type=int, required=True)
    a, _ = p.parse_known_args()
    # As process 1 it would otherwise ignore the signal, and a returned engine would live through its whole grace period.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    time.sleep(float(os.environ.get("STUB_START_S", "0")))
    http.server.ThreadingHTTPServer(("", a.openai_port), Handler).serve_forever()


if __name__ == "__main__":
    main()
