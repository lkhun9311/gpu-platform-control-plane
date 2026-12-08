"""Open-loop sender for the #719 P/D kit, adapted from docs/oss/llmd-1598/kit/sender.py.

Requests leave at absolute wall-clock times computed before the first one, so a slow response never delays a later send.
Each row keeps the arrival time of every content frame's gap that matters: the first and last, and the worst gap between two
consecutive frames, which is the decode-stall figure R1 is decided on.
"""

import gc
import http.client
import json
import queue
import threading
import time

MODEL = "kit"


class Pool:
    """Keep-alive connections to one host, opened up front so a send is not delayed by TCP setup."""

    def __init__(self, host, port, n, timeout):
        self.host, self.port, self.timeout = host, port, timeout
        self.q = queue.Queue()
        for _ in range(n):
            c = http.client.HTTPConnection(host, port, timeout=timeout)
            c.connect()
            self.q.put(c)

    def get(self):
        try:
            return self.q.get_nowait()
        except queue.Empty:
            c = http.client.HTTPConnection(self.host, self.port, timeout=self.timeout)
            c.connect()
            return c

    def put(self, c, healthy):
        if healthy:
            self.q.put(c)
        else:
            c.close()

    def close(self):
        while not self.q.empty():
            self.q.get_nowait().close()


def body_of(req, stream=True, token_ids=False):
    b = {"model": MODEL, "prompt": req["prompt"], "max_tokens": req["max_tokens"], "min_tokens": req["max_tokens"],
         "ignore_eos": True, "temperature": 0.0, "stream": stream}
    if stream:
        b["stream_options"] = {"include_usage": True}
    if token_ids:
        b["return_token_ids"] = True
    return json.dumps(b).encode()


def new_row(req, sched_abs):
    return {"rid": req["rid"], "population": req.get("population"), "max_tokens": req["max_tokens"],
            "prompt_len": len(req["prompt"]), "sched_abs": sched_abs, "sent_abs": None, "status": None,
            "first_frame_t": None, "last_frame_t": None, "frames": 0, "worst_gap_s": None, "done": False,
            "usage": None, "token_ids": None, "finish_reason": None, "error": None, "error_kind": None}


def read_stream(r, row, arm):
    """Read an SSE body; a frame is an event whose choices carry text or token ids, so an empty-text token still counts."""
    prev = None
    ids = []
    while True:
        arm()
        line = r.readline()
        if not line:
            break
        if not line.startswith(b"data:"):
            continue
        now = time.time()
        data = line[5:].strip()
        if data == b"[DONE]":
            row["done"] = True
            continue
        try:
            ev = json.loads(data)
        except ValueError:
            row["error"], row["error_kind"] = "unparsable event", "contract"
            continue
        if ev.get("error"):
            row["error"], row["error_kind"] = f"in-band error: {str(ev['error'])[:200]}", "error"
        for ch in ev.get("choices") or []:
            if ch.get("finish_reason"):
                row["finish_reason"] = ch["finish_reason"]
            if ch.get("text") or ch.get("token_ids"):
                if row["first_frame_t"] is None:
                    row["first_frame_t"] = now
                if prev is not None:
                    g = now - prev
                    row["worst_gap_s"] = g if row["worst_gap_s"] is None else max(row["worst_gap_s"], g)
                prev = now
                row["last_frame_t"] = now
                row["frames"] += 1
                ids.extend(ch.get("token_ids") or [])
        u = ev.get("usage")
        if u:
            row["usage"] = {"prompt_tokens": u.get("prompt_tokens"), "completion_tokens": u.get("completion_tokens")}
    if ids:
        row["token_ids"] = ids


def one(pool, req, sched_abs, body, stream=True):
    """Send one request and return its row; a network error or timeout is an outcome recorded on the row, not raised."""
    row = new_row(req, sched_abs)
    c, healthy = None, False
    deadline = None
    try:
        # A replacement connection that cannot open is this request's outcome, and the worker lives on.
        c = pool.get()
        row["sent_abs"] = time.time()
        deadline = row["sent_abs"] + pool.timeout

        def arm():
            left = deadline - time.time()
            if left <= 0:
                raise TimeoutError("whole-request deadline")
            c.sock.settimeout(left)

        c.request("POST", "/v1/completions", body, {"Content-Type": "application/json", "x-request-id": req["rid"]})
        arm()
        r = c.getresponse()
        row["status"] = r.status
        if r.status != 200:
            txt = r.read()[:300]
            row["error"] = f"http {r.status}: {txt!r}"
            row["error_kind"] = "no_kv_params" if b"no KV parameters" in txt else "http"
            healthy = True
        elif stream:
            read_stream(r, row, arm)
            r.read()
            healthy = row["done"]
        else:
            d = json.loads(r.read())
            row["done"] = True
            row["first_frame_t"] = row["last_frame_t"] = time.time()
            ch = (d.get("choices") or [{}])[0]
            row["token_ids"] = ch.get("token_ids")
            row["finish_reason"] = ch.get("finish_reason")
            u = d.get("usage") or {}
            row["usage"] = {"prompt_tokens": u.get("prompt_tokens"), "completion_tokens": u.get("completion_tokens")}
            healthy = True
        # A read that kept making progress can still end past the whole-request deadline, and that is a timeout.
        if row["done"] and time.time() > deadline:
            row["done"], healthy = False, False
            raise TimeoutError("whole-request deadline passed while reading")
    except TimeoutError as e:
        row["error"], row["error_kind"] = str(e), "timeout"
    except Exception as e:  # noqa: BLE001 - every failure is a recorded outcome
        row["error"], row["error_kind"] = f"{type(e).__name__}: {e}", "transport"
    finally:
        row["end_abs"] = time.time()
        if row["error_kind"] == "timeout":
            row["timeout_abs"] = deadline
        if c is not None:
            pool.put(c, healthy)
    return row


MAX_WORKERS = 4096


def workers_for(reqs, timeout):
    """Threads an open-loop schedule needs: the most requests scheduled inside any span of `timeout` + 5 s."""
    offs = sorted(r["offset"] for r in reqs)
    span, best, j = timeout + 5.0, 0, 0
    for i, t in enumerate(offs):
        while offs[j] < t - span:
            j += 1
        best = max(best, i - j + 1)
    return max(best, 1)


def run(host, port, reqs, timeout, delay=0.5):
    """Send `reqs` at origin + offset and return their rows in order; every planned request gets a row, sent or not."""
    workers = workers_for(reqs, timeout)
    if workers > MAX_WORKERS:
        raise ValueError(f"the schedule needs {workers} workers, over the sender's {MAX_WORKERS}")
    # Bodies are serialized before the first send: a 4,096-id prompt encoded on the send path puts stalls into dispatch lag.
    bodies = [body_of(r) for r in reqs]
    gc.collect()
    gc.freeze()
    gc.disable()
    try:
        pool = Pool(host, port, min(len(reqs), workers), timeout)
        rows = [None] * len(reqs)
        jobs = queue.Queue()

        def worker():
            while True:
                item = jobs.get()
                if item is None:
                    return
                i, at = item
                rows[i] = one(pool, reqs[i], at, bodies[i])

        threads = [threading.Thread(target=worker, daemon=True) for _ in range(min(len(reqs), workers))]
        for t in threads:
            t.start()
        origin = time.time() + delay
        for i, r in sorted(enumerate(reqs), key=lambda x: x[1]["offset"]):
            at = origin + r["offset"]
            d = at - time.time()
            if d > 0:
                time.sleep(d)
            jobs.put((i, at))
        for _ in threads:
            jobs.put(None)
        for t in threads:
            t.join(timeout + 30)
        pool.close()
    finally:
        gc.enable()
        gc.unfreeze()
    for i, r in enumerate(reqs):
        if rows[i] is None:
            rows[i] = new_row(r, None)
            rows[i]["error"], rows[i]["error_kind"] = "never dispatched", "unsent"
        rows[i]["offset"] = r["offset"]
        if rows[i]["sent_abs"] is not None and rows[i]["sched_abs"] is not None:
            rows[i]["lag_s"] = rows[i]["sent_abs"] - rows[i]["sched_abs"]
    return {"origin_abs": origin, "rows": rows}


def sequential(host, port, reqs, timeout, stream=True, token_ids=False):
    """Send `reqs` one after another, each after the previous one ended: the idle probes, the gate and the SLO requests."""
    pool = Pool(host, port, 1, timeout)
    rows = []
    for r in reqs:
        rows.append(one(pool, r, time.time(), body_of(r, stream=stream, token_ids=token_ids), stream=stream))
    pool.close()
    return rows
