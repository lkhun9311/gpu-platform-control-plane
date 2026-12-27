#!/usr/bin/env python3
"""Decides the accounting class every request of a billing cell should have, from what its client and its engine wrote.

    python3 -I hack/billing-e2e-kind/expect_class.py <cell directory>/client-raw [<engine log>] > expected.json

It is the second opinion on the billing chain, so it shares nothing with it.
It takes no path to a row, an invoice, a fault record or a verdict, and it imports neither the scorers nor the platform.
Its rules come from the OpenAI stream format and from what vLLM v0.27.1 sends, not from the gateway's meter.

Its inputs are the client's:
  <i>.hdr     busybox wget -S: the status line and headers the client received, with the X-Request-Id it was given;
              the shell makes it before wget starts, so an empty one is a request with no answer and none is a lost file;
  <i>.body    the response bytes the client received, whose events are the engine's own frames as the gateway passed them;
  sent.*      one line "<i> <request id>" for each request, written before it was sent, when the run's load wrote them;
  exit.*      one line "<i> <wget's exit code>" for each request, written once wget had ended;
and, when a second argument names it, the engine's log with --enable-log-requests --enable-log-outputs.

A request that any of them names and whose other files are not there is refused with the name of the file and gets no class.
An absent file would read as an answer that never came, which is a class of its own.

The class of a request:
  refused   its client got an error status and no token: there is nothing to charge.
  exact     its client got the engine's usage object for the whole answer, with both counts, and [DONE] after it, and no
            error event.
            What finish_reason says does not matter: an aborted answer whose engine counted it is still counted.
  unknown   anything else that was served or may have been: the records prove no count, so no amount may be final.

An unknown carries tokens_at_least, the content events its client received, which is a floor and never a count.
engine_deltas is how many output deltas the engine's own log holds for the request, null without a log; it corroborates
that the engine was generating and never turns an unknown into a count, because it holds no prompt count.
"""
import collections
import json
import os
import re
import sys


def events(text):
    """The data of each complete event; a last event with no blank line after it never reached a parser whole."""
    parts = re.split(r"\r\n\r\n|\n\n|\r\r", text)
    for part in parts[:-1]:
        data = [ln[5:].removeprefix(" ") for ln in re.split(r"\r\n|\n|\r", part) if ln.startswith("data:")]
        if data:
            yield "\n".join(data)


def is_count(v):
    return isinstance(v, int) and not isinstance(v, bool) and v >= 0


def read_stream(text):
    """What one response body says: content events, the last usage, and whether [DONE] followed it with no error."""
    content, usage, error, done, finish = 0, None, False, False, None
    for data in events(text):
        if data == "[DONE]":
            # The stream is over for every client here, so a count after it was never part of the answer.
            done = True
            break
        try:
            obj = json.loads(data)
        except ValueError:
            continue
        if not isinstance(obj, dict):
            continue
        if isinstance(obj.get("error"), dict):
            error = True
        for ch in obj.get("choices") or []:
            delta = ch.get("delta") or {}
            if delta.get("content") or delta.get("reasoning_content"):
                # Content after a usage object means that object was a running total and not the whole answer's.
                content, usage = content + 1, None
            finish = ch.get("finish_reason") or finish
        u = obj.get("usage")
        # Only the total include_usage adds comes in an event without choices; one beside a choice counts what was sent so far.
        if not obj.get("choices") and isinstance(u, dict) and is_count(u.get("prompt_tokens")) and is_count(u.get("completion_tokens")):
            usage = (u["prompt_tokens"], u["completion_tokens"])
    return {"content": content, "usage": usage, "error": error, "done": done, "finish": finish}


def classify(status, s):
    if status is not None and status >= 400 and s["content"] == 0:
        return "refused"
    if status == 200 and s["usage"] is not None and s["done"] and not s["error"]:
        return "exact"
    return "unknown"


def how_it_ended(status, s):
    if status is None:
        return "no response"
    if status != 200:
        return "status %d" % status
    if s["error"]:
        return "error event, then [DONE]" if s["done"] else "error event, no [DONE]"
    if not s["done"]:
        return "cut with no closing event"
    return "finish_reason %s, then [DONE]" % s["finish"]


def engine_deltas(path):
    """How many output deltas the engine logged per request id, from its own `Generated response` lines."""
    seen = collections.Counter()
    with open(path, errors="replace") as fh:
        for line in fh:
            m = re.search(r"Generated response (?:chatcmpl-)?(\S+) \(streaming delta\)", line)
            if m:
                seen[m.group(1)] += 1
    # No such line at all means that request logging was off or that this is no vLLM, which is not an engine that was silent.
    return seen or None


def expect(raw, engine_log=None):
    out_dir = os.path.join(raw, "out")
    sent, ended = {}, set()
    names = sorted(os.listdir(out_dir))
    for name in names:
        if name.startswith("sent."):
            with open(os.path.join(out_dir, name)) as fh:
                for line in fh:
                    i, rid = line.split()
                    sent[int(i)] = rid
        if name.startswith("exit."):
            with open(os.path.join(out_dir, name)) as fh:
                ended.update(int(line.split()[0]) for line in fh)
    # A request whose own files were lost is known only from sent.* or exit.*, and is still one that was made.
    index = sorted({int(n.split(".")[0]) for n in names if re.fullmatch(r"\d+\.(hdr|body)", n)} | set(sent) | ended)
    if not index:
        raise SystemExit("expect_class: %s holds no request" % out_dir)
    deltas = engine_deltas(engine_log) if engine_log else None
    requests = []
    for i in index:
        def text(ext):
            p = os.path.join(out_dir, "%d.%s" % (i, ext))
            if not os.path.exists(p):
                return ""
            with open(p, encoding="utf-8", errors="replace", newline="") as fh:
                return fh.read()
        if i not in ended:
            raise SystemExit("expect_class: request %d has no line in exit.*, so its client did not finish it" % i)
        if "%d.hdr" % i not in names:
            raise SystemExit("expect_class: %d.hdr is missing" % i)
        hdr = text("hdr")
        codes = re.findall(r"HTTP/1\.[01] (\d{3})", hdr)
        status = int(codes[-1]) if codes else None
        if status == 200 and "%d.body" % i not in names:
            raise SystemExit("expect_class: %d.body is missing and the request was answered 200" % i)
        given = re.findall(r"(?im)^\s*x-request-id:\s*(\S+)", hdr)
        rid = given[-1] if given else sent.get(i)
        if rid is None:
            raise SystemExit("expect_class: request %d has no id in its headers or in sent.*" % i)
        if i in sent and sent[i] != rid:
            raise SystemExit("expect_class: request %d was sent as %s and answered as %s" % (i, sent[i], rid))
        s = read_stream(text("body"))
        cls = classify(status, s)
        requests.append({
            "index": i, "request_id": rid, "class": cls, "ending": how_it_ended(status, s),
            "input_tokens": s["usage"][0] if cls == "exact" else None,
            "output_tokens": s["usage"][1] if cls == "exact" else None,
            "tokens_at_least": s["content"],
            "engine_deltas": None if deltas is None else deltas[rid]})
    return {"requests": requests, "classes": dict(collections.Counter(r["class"] for r in requests)),
            "endings": dict(collections.Counter(r["ending"] for r in requests))}


if __name__ == "__main__":
    if len(sys.argv) not in (2, 3):
        sys.exit("usage: expect_class.py <client-raw directory> [<engine log>]")
    json.dump(expect(*sys.argv[1:]), sys.stdout, indent=1, sort_keys=True)
    print()
