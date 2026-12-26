#!/usr/bin/env python3
"""Open-loop load through the gateway for one failover repetition, one JSON line per request.

Requests are sent on a fixed schedule, one every --interval-s, each on its own thread, so a slow or hung request
does not delay the next send: a closed loop would send less while the engine is down and so count fewer failures.
Every request ends in exactly one record, written when it ends, carrying its scheduled and actual send times and the raw
facts of its answer; score.py puts each one in a class, so the rule can be checked against the rows.
Requests stream and ask for the usage chunk, as clients of a chat engine do.
Each asks one of --questions, whose right answer is known, so an answer can be wrong and not only missing.
It stops scheduling after --duration-s or when --stop-file exists, waits for every request in flight to end
(each is bounded by --timeout-s in total, not only per socket read), and writes
{"end": true, "scheduled": N, "records": N} last, with records counted as they were written.
A run without that last line was cut short.

--calibrate sends no load: it asks each question three times, one at a time, and prints the ones answered right each
time as JSON, because a question a healthy engine gets wrong would show a broken recovery that never happened.

Usage: load.py --url URL --key KEY --model M --questions JSON --interval-s S --duration-s S --timeout-s S [--stop-file F]
       load.py --calibrate --url URL --key KEY --model M --questions JSON --timeout-s S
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
written = 0


def emit(rec):
    global written
    with LOCK:
        sys.stdout.write(json.dumps(rec, sort_keys=True) + "\n")
        sys.stdout.flush()
        if "seq" in rec:
            written += 1


def right(text, expected):
    """An answer is right when it is the expected text and nothing else, but for space around it and a final full stop."""
    return text.strip().rstrip(".") == expected


def whole(rec):
    """One whole, right answer, by the rule score.py calls complete; a question is judged as its answers will be."""
    return (rec["status"] == 200 and not rec["error"] and not rec["stream_error"] and rec["dones"] == 1 and rec["finishes"] == 1
            and rec["tokens"] >= 1 and len(rec["ids"]) <= 1 and right(rec["text"], rec["expected"]))


class Outcome:
    """One request's record, written once: by the request when it ends, or by its deadline if that comes first.

    A read blocked on a stalled stream cannot be interrupted from Python, so the deadline does not wait for it: the
    record is written at the deadline, and the thread, a daemon, is left to end or be dropped at exit.
    """

    def __init__(self, seq, sched, timeout_s, question, sink=emit):
        self.rec = {"seq": seq, "sched": sched, "sent": None, "first": None, "status": None, "rid": None, "ids": [],
                    "dones": 0, "finishes": 0, "tokens": 0, "text": "", "expected": question[1], "stream_error": None,
                    "error": None}
        self.done_at = None
        self.timeout_s = timeout_s
        self.done = threading.Event()
        self.lock = threading.Lock()
        self.sink = sink

    def start(self):
        self.rec["sent"] = time.time()
        t = threading.Timer(self.timeout_s, self.finish, kwargs={"error": f"no answer within {self.timeout_s} s"})
        t.daemon = True
        t.start()

    def finish(self, error=None):
        with self.lock:
            if self.done.is_set():
                return
            rec = dict(self.rec, ids=list(self.rec["ids"]))
            # What happens to the connection after the answer's own end marker does not take the answer back, but an
            # answer that ended past the deadline is late even when the timer that should have said so was later still.
            if self.done_at is None:
                rec["error"] = error
            elif self.done_at - rec["sent"] > self.timeout_s:
                rec["error"] = f"took {self.done_at - rec['sent']:.3f} s, more than {self.timeout_s} s"
            rec["end"] = self.done_at or time.time()
            self.sink(rec)
            self.done.set()


def read_answer(out, resp):
    """Reads one stream to its end into the record; it does not stop at [DONE], so a second answer behind it is seen."""
    rec = out.rec
    for raw in resp:
        if out.done.is_set():
            return
        line = raw.decode(errors="replace").strip()
        if not line.startswith("data:"):
            continue
        payload = line[len("data:"):].strip()
        if payload == "[DONE]":
            rec["dones"] += 1
            out.done_at = out.done_at or time.time()
            continue
        ev = json.loads(payload)
        if ev.get("error") is not None:
            rec["stream_error"] = str(ev["error"])[:200]
        if ev.get("id") and ev["id"] not in rec["ids"]:
            rec["ids"].append(ev["id"])
        for c in ev.get("choices") or []:
            text = (c.get("delta") or {}).get("content") or ""
            if text and rec["first"] is None:
                rec["first"] = time.time()
            rec["text"] += text
            if c.get("finish_reason"):
                rec["finishes"] += 1
        usage = ev.get("usage") or {}
        if usage.get("completion_tokens"):
            rec["tokens"] = int(usage["completion_tokens"])


def one(out, a, question):
    rec, error = out.rec, None
    # Everything is inside the try, because a request that raised before it was sent must still leave its record.
    try:
        out.start()
        body = json.dumps({"model": a.model, "max_tokens": 8, "temperature": 0, "stream": True,
                           "stream_options": {"include_usage": True},
                           "messages": [{"role": "user", "content": question[0]}]}).encode()
        req = urllib.request.Request(a.url, data=body, method="POST", headers={
            "Content-Type": "application/json", "Authorization": "Bearer " + a.key})
        with urllib.request.urlopen(req, timeout=a.timeout_s) as resp:
            rec["status"] = resp.status
            rec["rid"] = resp.headers.get("X-Request-Id")
            read_answer(out, resp)
    except urllib.error.HTTPError as e:
        rec["status"] = e.code
        rec["rid"] = e.headers.get("X-Request-Id") if e.headers else None
        error = "http"
    except Exception as e:  # noqa: BLE001 - every way a request can end must become a record
        error = type(e).__name__ + ": " + str(e)[:200]
    finally:
        if rec["sent"] is None:
            rec["sent"] = time.time()
        out.finish(error)


def calibrate(a, questions):
    good = []
    for q in questions:
        got = []
        for _ in range(3):
            out = Outcome(0, time.time(), a.timeout_s, q, sink=got.append)
            one(out, a, q)
        ok = all(whole(r) for r in got)
        print(json.dumps({"question": q, "answers": [r["text"] for r in got], "right": ok}), file=sys.stderr)
        if ok:
            good.append(q)
    print(json.dumps(good))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--model", required=True)
    ap.add_argument("--questions", required=True)
    ap.add_argument("--timeout-s", type=float, required=True)
    ap.add_argument("--interval-s", type=float, default=0.5)
    ap.add_argument("--duration-s", type=float, default=0)
    ap.add_argument("--stop-file", default="")
    ap.add_argument("--calibrate", action="store_true")
    a = ap.parse_args()
    questions = json.loads(a.questions)
    if a.calibrate:
        calibrate(a, questions)
        return
    t0 = time.time()
    emit({"start": True, "t0": t0, "interval_s": a.interval_s, "timeout_s": a.timeout_s})
    outs, seq = [], 0
    while True:
        sched = t0 + seq * a.interval_s
        delay = sched - time.time()
        if delay > 0:
            time.sleep(delay)
        # Looked at when the slot comes and not before the wait for it, so the end line says up to when load was offered.
        if sched - t0 >= a.duration_s or (a.stop_file and os.path.exists(a.stop_file)):
            break
        q = questions[seq % len(questions)]
        out = Outcome(seq, sched, a.timeout_s, q)
        threading.Thread(target=one, args=(out, a, q), daemon=True).start()
        outs.append(out)
        seq += 1
    # Each record is written by its deadline at the latest; the margin covers a thread that never got to run.
    limit = time.monotonic() + a.timeout_s + 5
    for out in outs:
        out.done.wait(max(0.0, limit - time.monotonic()))
    with LOCK:
        n = written
    emit({"end": True, "scheduled": seq, "records": n})


if __name__ == "__main__":
    main()
