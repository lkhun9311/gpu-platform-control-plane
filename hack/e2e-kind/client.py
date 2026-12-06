#!/usr/bin/env python3
"""The end-to-end run's client: every request the run sends goes through here and is written down as it was seen.

    client.py serve   --gateway URL --key-file F --model M --count N --concurrency C --prefix P --out raw.jsonl
    client.py kill    --gateway URL --key-file F --model M --request-id ID --after-events K --kill-cmd CMD --out kill.json
    client.py revoke  --api URL --gateway URL --user U --password-file F --tenant T --key-id ID --key-file F2
                      --model M --probes N --prefix P --out revoke.json

serve sends N streamed chat completions, each with its own X-Request-Id, and writes one JSON row per request.
kill sends one streamed request, runs the kill command once K content events have arrived, and keeps reading until
the stream ends, so the row says what a client sees when the engine dies under it.
accept polls until the gateway takes a newly issued key.
revoke starts its clock, revokes the key through the control API, polls the gateway with that key until the first
401, then sends N more probes that must all be 401.

Secrets are read from files so they never appear in a process listing.
Every row says what was observed; nothing is filled in when a field could not be read.
"""

import argparse
import base64
import http.client
import json
import subprocess
import sys
import threading
import time
import urllib.parse
from concurrent.futures import ThreadPoolExecutor


def read_secret(path):
    with open(path) as f:
        return f.read().strip()


def connect(base, timeout):
    u = urllib.parse.urlparse(base)
    return http.client.HTTPConnection(u.hostname, u.port, timeout=timeout)


def chat_body(model, max_tokens=None):
    b = {"model": model, "stream": True, "stream_options": {"include_usage": True},
         "messages": [{"role": "user", "content": "Say something about end to end tests."}]}
    if max_tokens:
        b["max_tokens"] = max_tokens
    return json.dumps(b)


def stream(gateway, key, model, request_id, timeout, on_content=None):
    """Sends one streamed request and returns what came back, event by event.

    on_content is called with the running count of content events, so the kill mode can act at a chosen point.
    """
    row = {"requestId": request_id, "model": model, "httpStatus": None, "done": False, "contentEvents": 0,
           "usage": None, "finishReason": None, "errorEvents": [], "transportError": None,
           "sendUnixNanos": time.time_ns(), "endUnixNanos": None}
    conn = connect(gateway, timeout)
    try:
        conn.request("POST", "/v1/chat/completions", body=chat_body(model),
                     headers={"Authorization": "Bearer " + key, "Content-Type": "application/json",
                              "X-Request-Id": request_id})
        r = conn.getresponse()
        row["httpStatus"] = r.status
        if r.status != 200:
            row["body"] = r.read()[:300].decode("utf-8", "replace")
            return row
        for raw in r:
            line = raw.decode("utf-8", "replace").strip()
            if not line.startswith("data:"):
                continue
            data = line[5:].strip()
            if data == "[DONE]":
                row["done"] = True
                continue
            try:
                ev = json.loads(data)
            except json.JSONDecodeError:
                row["errorEvents"].append(data[:300])
                continue
            if "error" in ev:
                row["errorEvents"].append(json.dumps(ev["error"])[:300])
            if ev.get("usage"):
                row["usage"] = {"promptTokens": ev["usage"].get("prompt_tokens"),
                                "completionTokens": ev["usage"].get("completion_tokens")}
            for ch in ev.get("choices") or []:
                d = ch.get("delta") or {}
                if d.get("content") or d.get("reasoning_content") or d.get("tool_calls"):
                    row["contentEvents"] += 1
                    if on_content:
                        on_content(row["contentEvents"])
                if ch.get("finish_reason"):
                    row["finishReason"] = ch["finish_reason"]
    except (http.client.HTTPException, OSError) as e:
        row["transportError"] = f"{type(e).__name__}: {e}"
    finally:
        row["endUnixNanos"] = time.time_ns()
        conn.close()
    return row


def cmd_serve(a):
    key = read_secret(a.key_file)
    ids = [f"{a.prefix}-{i:04d}" for i in range(a.count)]
    with ThreadPoolExecutor(max_workers=a.concurrency) as ex:
        rows = list(ex.map(lambda rid: stream(a.gateway, key, a.model, rid, a.timeout), ids))
    with open(a.out, "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    bad = [r for r in rows if r["httpStatus"] != 200 or not r["done"]]
    print(json.dumps({"sent": len(rows), "notCompleted": len(bad)}))
    return 1 if bad else 0


def cmd_kill(a):
    key = read_secret(a.key_file)
    fired = threading.Event()
    kill = {"command": a.kill_cmd, "afterEvents": a.after_events, "firedAtEvent": None, "firedUnixNanos": None,
            "exit": None, "output": None}

    def on_content(n):
        if n >= a.after_events and not fired.is_set():
            fired.set()
            kill["firedAtEvent"], kill["firedUnixNanos"] = n, time.time_ns()
            p = subprocess.run(a.kill_cmd, shell=True, capture_output=True, text=True, timeout=60)
            kill["exit"], kill["output"] = p.returncode, (p.stdout + p.stderr)[-500:]

    row = stream(a.gateway, key, a.model, a.request_id, a.timeout, on_content)
    out = {"request": row, "kill": kill}
    with open(a.out, "w") as f:
        json.dump(out, f, indent=1)
    print(json.dumps({"killFired": fired.is_set(), "killExit": kill["exit"], "done": row["done"],
                      "contentEvents": row["contentEvents"]}))
    # The run fails here only when the kill could not be made; what the client saw is the scorer's to judge.
    return 0 if fired.is_set() and kill["exit"] == 0 else 1


def probe(gateway, key, model, request_id):
    """One non-streamed probe; the status is all that matters, so the body is read and dropped."""
    conn = connect(gateway, 10)
    try:
        conn.request("POST", "/v1/chat/completions",
                     body=json.dumps({"model": model, "messages": [{"role": "user", "content": "x"}],
                                      "max_tokens": 1}),
                     headers={"Authorization": "Bearer " + key, "Content-Type": "application/json",
                              "X-Request-Id": request_id})
        r = conn.getresponse()
        r.read()
        return r.status
    finally:
        conn.close()


def cmd_accept(a):
    """Polls until the gateway accepts a newly issued key, so a later step never meets the informer's lag as a 401.

    The control API answers once the Secret is written, which is before the gateway's informer has read it.
    Each poll carries its own request id and is written down, because an accepted one leaves a ledger row.
    """
    key = read_secret(a.key_file)
    polls, t0 = [], time.monotonic()
    while True:
        rid = f"{a.prefix}-{len(polls) + 1:04d}"
        s = probe(a.gateway, key, a.model, rid)
        polls.append({"requestId": rid, "status": s, "ms": (time.monotonic() - t0) * 1000.0})
        if s != 401 or time.monotonic() - t0 > a.timeout:
            break
        time.sleep(0.05)
    accepted = polls[-1]["status"] != 401
    with open(a.out, "w") as f:
        json.dump({"accepted": accepted, "polls": polls}, f, indent=1)
    print(json.dumps({"accepted": accepted, "polls": len(polls), "ms": round(polls[-1]["ms"], 1)}))
    return 0 if accepted else 1


def cmd_revoke(a):
    key = read_secret(a.key_file)
    password = read_secret(a.password_file)
    auth = "Basic " + base64.b64encode(f"{a.user}:{password}".encode()).decode()
    polls = []
    n = 0

    def next_id():
        nonlocal n
        n += 1
        return f"{a.prefix}-{n:04d}"

    # The poll before the revoke shows the key was still accepted, so a 401 after it is the revoke's doing.
    rid = next_id()
    before = probe(a.gateway, key, a.model, rid)
    polls.append({"requestId": rid, "phase": "before", "status": before})

    t0 = time.monotonic()
    api = connect(a.api, 30)
    api.request("POST", f"/api/v1/tenants/{a.tenant}/keys/{a.key_id}/revoke", body="",
                headers={"Authorization": auth})
    resp = api.getresponse()
    body = resp.read()
    answer_ms = (time.monotonic() - t0) * 1000.0
    revoke_status = resp.status
    first_401_ms = None
    while time.monotonic() - t0 < a.timeout:
        rid = next_id()
        s = probe(a.gateway, key, a.model, rid)
        polls.append({"requestId": rid, "phase": "until-401", "status": s,
                      "ms": (time.monotonic() - t0) * 1000.0})
        if s == 401:
            first_401_ms = (time.monotonic() - t0) * 1000.0
            break
        time.sleep(0.002)
    after = []
    if first_401_ms is not None:
        for _ in range(a.probes):
            rid = next_id()
            s = probe(a.gateway, key, a.model, rid)
            polls.append({"requestId": rid, "phase": "after", "status": s})
            after.append(s)
    answer = json.loads(body) if revoke_status == 200 else body[:300].decode("utf-8", "replace")
    # The key's display prefix is part of the key, so it is dropped before the answer reaches the record.
    if isinstance(answer, dict) and isinstance(answer.get("key"), dict):
        answer["key"].pop("keyPrefix", None)
    out = {"revokeStatus": revoke_status, "revokeAnswerMs": answer_ms,
           "revokeBody": answer,
           "beforeStatus": before, "firstUnauthorizedMs": first_401_ms, "afterStatuses": after, "polls": polls}
    with open(a.out, "w") as f:
        json.dump(out, f, indent=1)
    print(json.dumps({k: out[k] for k in ("revokeStatus", "beforeStatus", "firstUnauthorizedMs")}))
    return 0 if revoke_status == 200 and first_401_ms is not None and all(s == 401 for s in after) else 1


def cmd_export(a):
    """Pages through the gateway's own ledger from the first row, so the scorer sees every row it holds."""
    token = read_secret(a.token_file)
    after, records, max_seq = 0, [], None
    while True:
        conn = connect(a.usage, 30)
        conn.request("GET", f"/usage/records?after={after}&limit=500",
                     headers={"Authorization": "Bearer " + token})
        r = conn.getresponse()
        body = r.read()
        conn.close()
        if r.status != 200:
            print(f"export answered {r.status}: {body[:200]!r}", file=sys.stderr)
            return 1
        page = json.loads(body)
        max_seq = page["maxSeq"]
        if not page["records"]:
            break
        records.extend(page["records"])
        after = page["records"][-1]["seq"]
    seqs = [r["seq"] for r in records]
    if len(set(seqs)) != len(seqs):
        print("export returned a sequence number twice", file=sys.stderr)
        return 1
    with open(a.out, "w") as f:
        json.dump(records, f)
    print(json.dumps({"records": len(records), "maxSeq": max_seq}))
    return 0 if records else 1


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    c = sub.add_parser("accept")
    c.add_argument("--gateway", required=True)
    c.add_argument("--key-file", required=True)
    c.add_argument("--model", required=True)
    c.add_argument("--prefix", required=True)
    c.add_argument("--timeout", type=float, default=60)
    c.add_argument("--out", required=True)
    e = sub.add_parser("export")
    e.add_argument("--usage", required=True)
    e.add_argument("--token-file", required=True)
    e.add_argument("--out", required=True)
    s = sub.add_parser("serve")
    s.add_argument("--gateway", required=True)
    s.add_argument("--key-file", required=True)
    s.add_argument("--model", required=True)
    s.add_argument("--count", type=int, required=True)
    s.add_argument("--concurrency", type=int, default=4)
    s.add_argument("--prefix", required=True)
    s.add_argument("--timeout", type=float, default=60)
    s.add_argument("--out", required=True)
    k = sub.add_parser("kill")
    k.add_argument("--gateway", required=True)
    k.add_argument("--key-file", required=True)
    k.add_argument("--model", required=True)
    k.add_argument("--request-id", required=True)
    k.add_argument("--after-events", type=int, required=True)
    k.add_argument("--kill-cmd", required=True)
    k.add_argument("--timeout", type=float, default=120)
    k.add_argument("--out", required=True)
    r = sub.add_parser("revoke")
    r.add_argument("--api", required=True)
    r.add_argument("--gateway", required=True)
    r.add_argument("--user", required=True)
    r.add_argument("--password-file", required=True)
    r.add_argument("--tenant", required=True)
    r.add_argument("--key-id", required=True)
    r.add_argument("--key-file", required=True)
    r.add_argument("--model", required=True)
    r.add_argument("--probes", type=int, default=20)
    r.add_argument("--prefix", required=True)
    r.add_argument("--timeout", type=float, default=30)
    r.add_argument("--out", required=True)
    a = p.parse_args()
    return {"serve": cmd_serve, "kill": cmd_kill, "revoke": cmd_revoke, "export": cmd_export, "accept": cmd_accept}[a.cmd](a)


if __name__ == "__main__":
    sys.exit(main())
