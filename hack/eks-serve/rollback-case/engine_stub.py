"""A CPU stand-in for one vLLM engine serving one revision, for the rollback study's kind rehearsal only.

    python3 engine_stub.py --revision good|bad [--load-delay 8] [--port 8000] [--chunk-delay 0.05]

The good revision copies the code its prompt asks for, the bad one answers canary.scramble of it, and every response
carries X-Served-By: <POD_NAME>/<revision>, so the rehearsal's scorer can check the canary against a known revision.
It opens its port only after --load-delay, because vLLM's API server binds its port only after the engine has loaded,
so a client sees refused connections while a new Pod starts, as it would on the card.
On SIGTERM it stops accepting and lets streams in flight finish for up to --grace seconds; that is this stub's choice,
not a claim about vLLM, and nothing the rehearsal times is reported as a property of either product.
"""

import argparse
import json
import os
import signal
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import canary


def answer(revision: str, prompt: str) -> str:
    code = canary.code_of(prompt)
    return " " + (code if revision == "good" else canary.scramble(code))


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path in ("/health", "/v1/models"):
            body = b"{}"
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        else:
            self.send_error(404)

    def do_POST(self):
        if self.path != "/v1/completions":
            self.send_error(404)
            return
        req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        text = answer(self.server.revision, req.get("prompt", ""))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("X-Served-By", f"{self.server.pod}/{self.server.revision}")
        self.send_header("Connection", "close")
        self.end_headers()
        for i in range(0, len(text), 4):
            time.sleep(self.server.chunk_delay)
            chunk = {"choices": [{"index": 0, "text": text[i:i + 4]}]}
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
            self.wfile.flush()
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()
        self.close_connection = True


def serve(revision, port, chunk_delay, pod, ready=None):
    """Builds the server; the caller runs serve_forever, so a test can start one in a thread."""
    server = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    server.daemon_threads = False
    server.block_on_close = True
    server.revision, server.chunk_delay, server.pod = revision, chunk_delay, pod
    if ready is not None:
        ready.set()
    return server


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--revision", choices=("good", "bad"), required=True)
    ap.add_argument("--load-delay", type=float, default=0.0)
    ap.add_argument("--port", type=int, default=8000)
    ap.add_argument("--chunk-delay", type=float, default=0.05)
    ap.add_argument("--grace", type=float, default=5.0)
    a = ap.parse_args(argv)
    pod = os.environ.get("POD_NAME", "local")
    print(f"{time.time():.3f} loading revision {a.revision} for {a.load_delay}s", flush=True)
    time.sleep(a.load_delay)
    server = serve(a.revision, a.port, a.chunk_delay, pod)

    def term(*_):
        # The signal can arrive while the main thread is inside print, and a second print on the same buffer raises.
        os.write(sys.stdout.fileno(), f"{time.time():.3f} SIGTERM: closing the listener\n".encode())
        threading.Thread(target=server.shutdown, daemon=True).start()
        # A daemon timer, so an idle stub exits as soon as the listener closes and only a stream still draining is
        # cut at --grace; a timer started here would otherwise inherit the main thread's non-daemon status.
        timer = threading.Timer(a.grace, lambda: os._exit(0))
        timer.daemon = True
        timer.start()

    signal.signal(signal.SIGTERM, term)
    print(f"{time.time():.3f} serving revision {a.revision} on {a.port}", flush=True)
    server.serve_forever()
    server.server_close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
