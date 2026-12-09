"""The rollback study's open-loop canary client: Poisson arrivals, one connection per request, every request graded.

    python3 openloop.py --url http://engine:8000 --model qwen --rate 2 --seconds 60 --out requests.jsonl

A request's send time is its scheduled time, and nothing waits for an earlier request to finish before the next one is
sent, so a slow or absent server cannot slow the offered load down.
Each request gets its own connection, so a refused connect or a reset is the request's own outcome and never a pooled
connection's.
Every request ends in exactly one outcome, the causes E2 counts:
  complete              HTTP 200 and the stream ended with [DONE];
  refused               the connect was refused;
  connect_error         the connect failed some other way (no route, reset during connect);
  reset_before_headers  the connection closed or reset before a status line;
  http_status           a status other than 200;
  timeout_no_first_byte the total timeout passed before the first data chunk;
  interrupted           at least one data chunk, then the stream ended without [DONE];
  timeout_mid_stream    at least one data chunk, then the total timeout passed;
  empty_stream          HTTP 200 and the stream ended with no data chunk and no [DONE];
  reset_before_first_chunk  HTTP 200, then the connection closed, reset or broke framing before any data chunk;
  stream_error          HTTP 200, then an error event or a chunk that is not a completion event; never graded.
An API error is not a wrong answer, so only a complete stream is ever graded and fed to the detector.
"correct" is true only for a complete stream whose text holds the prompt's code (canary.is_correct).
"""

import argparse
import http.client
import json
import math
import random
import socket
import sys
import threading
import time
import urllib.parse

import canary

TIMEOUT_S = 30.0
MAX_TOKENS = 16


class Watchdog:
    """Shuts a request's socket down at its deadline, so no read outlives the deadline however the bytes are framed.

    A socket timeout bounds one recv, and http.client reads a chunk-size line or a header with several of them, so a
    peer trickling those bytes would keep a reader past any timeout it set; a shutdown ends every read at once.
    """

    def __init__(self, sock, deadline):
        self.sock, self.fired = sock, threading.Event()
        self.timer = threading.Timer(max(0.0, deadline - time.monotonic()), self._fire)
        self.timer.daemon = True
        self.timer.start()

    def _fire(self):
        self.fired.set()
        try:
            self.sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass

    def expired(self):
        return self.fired.is_set()

    def cancel(self):
        self.timer.cancel()


def connect_by(host, port, deadline):
    """Resolves host and connects to it, all before the monotonic deadline, and returns the connected socket.

    A socket timeout bounds each connect attempt but not name resolution, and a name with several addresses costs one
    timeout each, so a DNS outage could hold a request far past the total deadline it advertises.
    Resolution runs in a thread of its own that is abandoned at the deadline, and each address gets only what is left.
    """
    found = {}

    def resolve():
        try:
            found["addrs"] = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
        except OSError as e:
            found["error"] = e

    th = threading.Thread(target=resolve, daemon=True)
    th.start()
    th.join(max(0.0, deadline - time.monotonic()))
    if th.is_alive():
        raise TimeoutError("name resolution passed the total deadline")
    if "error" in found:
        raise found["error"]
    last = OSError(f"no address for {host}")
    for family, kind, proto, _, addr in found["addrs"]:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("connect passed the total deadline")
        sock = socket.socket(family, kind, proto)
        sock.settimeout(remaining)
        try:
            sock.connect(addr)
            return sock
        except OSError as e:
            sock.close()
            last = e
    raise last


def sse_lines(resp, sock, deadline, watchdog=None):
    """Yields a streamed response's lines until its end, and raises TimeoutError once the monotonic deadline passes.

    It reads whatever has arrived rather than a whole line, because a socket timeout bounds one read, not a readline,
    and a line that arrives in fragments would otherwise hold the reader past the deadline.
    Bytes are scanned for a newline once, as they arrive, so a long line in small fragments costs linear time.
    It asks the response whether it has ended before touching the socket again, because a response with both
    Content-Length and Connection: close closes that socket as soon as its last byte is read.
    When the watchdog has fired, whatever a read returned is a cut stream, never an end, so it raises TimeoutError.
    """
    parts = []
    while True:
        if resp.isclosed():
            break
        remaining = deadline - time.monotonic()
        if remaining <= 0 or (watchdog and watchdog.expired()):
            raise TimeoutError("total timeout")
        sock.settimeout(remaining)
        try:
            data = resp.read1(65536)
        except (OSError, http.client.HTTPException):
            if watchdog and watchdog.expired():
                raise TimeoutError("total timeout") from None
            raise
        if watchdog and watchdog.expired():
            raise TimeoutError("total timeout")
        if not data:
            break
        start = 0
        while (i := data.find(b"\n", start)) >= 0:
            parts.append(data[start:i])
            yield b"".join(parts)
            parts = []
            start = i + 1
        if start < len(data):
            parts.append(data[start:])
    if parts:
        yield b"".join(parts)


def chunk_text(event):
    """The text of one completion event, or ValueError when it is not shaped like one.

    A data: null event or a null choice would otherwise raise AttributeError past the request's handlers, and the
    worker would die before writing its record, taking the request out of the denominator.
    """
    if not isinstance(event, dict):
        raise ValueError("event is not an object")
    # The supplied values are typed before any default, so a null or false choices or text is refused, not read as
    # an empty piece of an answer that then grades as wrong.
    choices = event.get("choices", [])
    if not isinstance(choices, list) or not all(isinstance(c, dict) for c in choices):
        raise ValueError("choices are not a list of objects")
    texts = [c.get("text", "") for c in choices]
    if not all(isinstance(t, str) for t in texts):
        raise ValueError("text is not a string")
    return "".join(texts)


def failed_outcome(rec, chunks, watchdog):
    """The outcome of a request whose connection failed, by how far its response had got.

    A failure after the status line is not one before it, so a reset between HTTP 200 and the first chunk keeps the
    status it already has rather than reading as a refusal to answer.
    """
    if watchdog and watchdog.expired():
        return "timeout_mid_stream" if chunks else "timeout_no_first_byte"
    if chunks:
        return "interrupted"
    return "reset_before_first_chunk" if rec["status"] is not None else "reset_before_headers"


def stream_completion(url: str, model: str, prompt: str, max_tokens: int = MAX_TOKENS,
                      timeout_s: float = TIMEOUT_S) -> dict:
    """Sends one streamed completion and returns what happened, with wall-clock times."""
    u = urllib.parse.urlsplit(url)
    deadline = time.monotonic() + timeout_s
    rec = {"sent": time.time(), "first_byte": None, "end": None, "status": None, "done": False, "text": "",
           "outcome": None, "served_by": None, "error": None}
    body = json.dumps({"model": model, "prompt": prompt, "max_tokens": max_tokens, "temperature": 0,
                       "stream": True}).encode()
    conn = http.client.HTTPConnection(u.hostname, u.port or 80, timeout=timeout_s)
    chunks = 0
    wd = None
    try:
        try:
            conn.sock = connect_by(u.hostname, u.port or 80, deadline)
        except ConnectionRefusedError as e:
            rec.update(outcome="refused", error=str(e))
            return rec
        except (TimeoutError, socket.timeout) as e:
            rec.update(outcome="timeout_no_first_byte", error=f"connect: {e}")
            return rec
        except OSError as e:
            rec.update(outcome="connect_error", error=str(e))
            return rec
        wd = Watchdog(conn.sock, deadline)
        try:
            conn.request("POST", "/v1/completions", body=body, headers={"Content-Type": "application/json"})
            # getresponse() hands a close-delimited response the socket and sets conn.sock to None, so the deadline
            # is applied through a reference taken before it; the response's reader still holds the same socket.
            sock = conn.sock
            sock.settimeout(max(0.001, deadline - time.monotonic()))
            resp = conn.getresponse()
        except (TimeoutError, socket.timeout) as e:
            rec.update(outcome="timeout_no_first_byte", error=str(e))
            return rec
        except (ConnectionError, http.client.HTTPException) as e:
            # Every HTTPException, a header line too long among them, is the response failing before its status.
            rec.update(outcome=failed_outcome(rec, 0, wd), error=f"{type(e).__name__}: {e}")
            return rec
        rec["status"] = resp.status
        rec["served_by"] = resp.getheader("X-Served-By")
        if resp.status != 200:
            # The status is the outcome as soon as it arrives; the body is only a diagnostic, read if it comes.
            # The end is stamped by the finally block, after that read, because the connection is still open until then.
            rec["outcome"] = "http_status"
            try:
                rec["error"] = resp.read(512).decode(errors="replace")
            except (OSError, http.client.HTTPException) as e:
                rec["error"] = f"body unread: {type(e).__name__}: {e}"
            return rec
        for line in sse_lines(resp, sock, deadline, wd):
            line = line.strip()
            if not line.startswith(b"data:"):
                continue
            data = line[5:].strip()
            if rec["first_byte"] is None:
                rec["first_byte"] = time.time()
            if data == b"[DONE]":
                rec["done"] = True
                break
            chunks += 1
            try:
                event = json.loads(data)
                # A server reports a failure after HTTP 200 either under an error key or as a bare error object, and
                # neither carries choices, so an object without choices is an error, never an empty piece of text.
                if isinstance(event, dict) and ("error" in event or "choices" not in event):
                    rec["error"] = "error event: " + str(event.get("error", event))[:300]
                else:
                    rec["text"] += chunk_text(event)
            except ValueError:
                rec["error"] = "unparsable chunk"
        rec["end"] = time.time()
        if rec["error"]:
            # A stream that carried an error or a malformed chunk did not answer, whatever end marker followed.
            rec["outcome"] = "stream_error"
        elif rec["done"]:
            rec["outcome"] = "complete"
        elif chunks:
            rec["outcome"] = "interrupted"
        else:
            rec["outcome"] = "empty_stream"
        return rec
    except (TimeoutError, socket.timeout) as e:
        rec.update(outcome="timeout_mid_stream" if chunks else "timeout_no_first_byte", error=str(e))
        return rec
    except (OSError, http.client.HTTPException) as e:
        rec.update(outcome=failed_outcome(rec, chunks, wd), error=f"{type(e).__name__}: {e}")
        return rec
    finally:
        if wd:
            wd.cancel()
        if rec["end"] is None:
            rec["end"] = time.time()
        conn.close()


def schedule(rate: float, seed: int, seconds: float) -> list[float]:
    """Poisson arrival offsets in seconds from the start, a pure function of its arguments."""
    # A rate that is not a positive finite number never reaches the horizon: a negative one walks t backwards and the
    # list grows until memory runs out.
    if not (isinstance(rate, (int, float)) and math.isfinite(rate) and rate > 0):
        raise ValueError(f"rate must be a positive finite number, got {rate!r}")
    # An infinite or NaN horizon is never reached either, so the list would grow the same way.
    if not (isinstance(seconds, (int, float)) and math.isfinite(seconds) and seconds >= 0):
        raise ValueError(f"seconds must be a finite number at least 0, got {seconds!r}")
    rng = random.Random(seed)
    out, t = [], 0.0
    while True:
        t += rng.expovariate(rate)
        if t >= seconds:
            return out
        out.append(t)


class OpenLoop:
    """Sends the scheduled requests from a start time until stop() and calls on_record for each finished one.

    Records are written to out as JSON lines in the order they finish, with a lock, so a reader never sees half a line.
    That order is also the one on_record sees, and each record carries it as seq, so detector.replay feeds the records
    in the order the live detector took them rather than an order recomputed from end times that can tie or cross.
    late_ids is a test hook: those request ids are sent late_by seconds after their scheduled time, so a rehearsal can
    show that a client which fell behind is refused by the scorer.
    """

    def __init__(self, url, model, rate, seed, out, timeout_s=TIMEOUT_S, max_tokens=MAX_TOKENS, on_record=None,
                 late_ids=(), late_by=0.0, horizon_s=7200.0):
        self.url, self.model, self.timeout_s, self.max_tokens = url, model, timeout_s, max_tokens
        self.offsets = schedule(rate, seed, horizon_s)
        self.prompts = canary.prompts()
        self.out = out
        self.on_record = on_record
        self.late_ids, self.late_by = set(late_ids), late_by
        self.lock = threading.Lock()
        # Scheduling has a lock of its own, so a slow flush or on_record under self.lock never delays a send.
        self.sched_lock = threading.Lock()
        self.stopping = threading.Event()
        self.threads: list[threading.Thread] = []
        self.count = 0
        self.t0 = None

    def _one(self, rid, scheduled):
        prompt, code = self.prompts[rid % len(self.prompts)]
        rec = stream_completion(self.url, self.model, prompt, self.max_tokens, self.timeout_s)
        rec.update(id=rid, scheduled=scheduled, code=code,
                   correct=rec["outcome"] == "complete" and canary.is_correct(rec["text"], code))
        with self.lock:
            rec["seq"] = self.count
            self.out.write(json.dumps(rec) + "\n")
            self.out.flush()
            self.count += 1
            # on_record runs under the same lock, so no other record can reach it between this one's seq and its call.
            if self.on_record:
                self.on_record(rec)

    def run(self, t0=None):
        """Sends requests until stop(); blocks, so call it from a thread of its own."""
        self.t0 = time.time() if t0 is None else t0
        for rid, off in enumerate(self.offsets):
            scheduled = self.t0 + off
            if rid in self.late_ids:
                scheduled_send = scheduled + self.late_by
            else:
                scheduled_send = scheduled
            while not self.stopping.is_set():
                wait = scheduled_send - time.time()
                if wait <= 0:
                    break
                self.stopping.wait(min(wait, 0.5))
            # The check, the start and the append are one step under the lock stop() takes, so stop() can never
            # return having missed a worker that was started after it looked.
            with self.sched_lock:
                if self.stopping.is_set():
                    return
                th = threading.Thread(target=self._one, args=(rid, scheduled), daemon=True)
                th.start()
                self.threads.append(th)

    def stop(self):
        """Stops scheduling and waits for every request already sent, each bounded by its own timeout."""
        with self.sched_lock:
            self.stopping.set()
            threads = list(self.threads)
        for th in threads:
            th.join(self.timeout_s + 5)
        return sum(th.is_alive() for th in threads)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--url", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--rate", type=float, default=2.0)
    ap.add_argument("--seed", type=int, default=canary.SEED)
    ap.add_argument("--seconds", type=float, required=True)
    ap.add_argument("--out", required=True)
    a = ap.parse_args(argv)
    with open(a.out, "w") as f:
        # The schedule ends where the run does, so a run longer than the default horizon is not silently idle.
        loop = OpenLoop(a.url, a.model, a.rate, a.seed, f, horizon_s=a.seconds)
        th = threading.Thread(target=loop.run, daemon=True)
        th.start()
        time.sleep(a.seconds)
        stuck = loop.stop()
    print(f"{loop.count} requests, {stuck} still open", file=sys.stderr)
    return 1 if stuck else 0


if __name__ == "__main__":
    sys.exit(main())
