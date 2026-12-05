#!/usr/bin/env python3
"""Drives an unmodified Open WebUI through its own HTTP API against the gateway and checks item (c) of the GPU case.

Called by rehearse-owui-kind.sh, which sets CONTEXT, SYS, NS, KEY_A, KEY_B and MODEL.
Each check prints PASS or FAIL with what it saw, writes it to checks.jsonl, and any FAIL makes the exit status 1.
Only Open WebUI's public API is used: sign-up, its connection config, its functions API and its chat endpoint.
A chat is sent the way the browser sends a new one (parent_id null, a user message and an assistant message id), so
Open WebUI stores it, runs the filter's inlet and outlet inline, and the reply is read back from the stored chat.
"""
import argparse
import json
import os
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
import uuid

ADMIN = {"name": "Demo Admin", "email": "admin@example.invalid", "password": "rehearsal-only-password"}
QUESTION = "In two sentences, what does an inference gateway do for a team that shares GPUs?"
SHARED_PREFIX = ("You are a support assistant for an internal GPU platform. " * 40).strip()

results = []


def check(name, ok, seen):
    results.append({"check": name, "pass": bool(ok), "seen": seen})
    print(f"{'PASS' if ok else 'FAIL'}  {name}: {seen}", flush=True)


def http(method, url, body=None, token=None, timeout=120):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read().decode(errors="replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode(errors="replace")


def kubectl(*args, timeout=120):
    return subprocess.run(["kubectl", "--context", os.environ["CONTEXT"], "--request-timeout=30s", *args],
                          capture_output=True, text=True, timeout=timeout)


def metric(metrics_url, name, labels=""):
    with urllib.request.urlopen(f"{metrics_url}/metrics", timeout=10) as r:
        text = r.read().decode()
    return sum(float(l.rsplit(" ", 1)[1]) for l in text.splitlines() if l.startswith(name) and labels in l)


class Owui:
    def __init__(self, base):
        self.base = base.rstrip("/")
        self.token = None
        self.lock = threading.Lock()

    def setup(self, functions_dir, model, gateway, keys):
        # With sign-in off (WEBUI_AUTH=False) Open WebUI hands its single admin a session for empty credentials.
        code, body = http("GET", f"{self.base}/api/config")
        if code == 200 and not json.loads(body).get("features", {}).get("auth", True):
            code, body = http("POST", f"{self.base}/api/v1/auths/signin", {"email": "", "password": ""})
        else:
            code, body = http("POST", f"{self.base}/api/v1/auths/signup", ADMIN)
            if code != 200:
                code, body = http("POST", f"{self.base}/api/v1/auths/signin", {"email": ADMIN["email"], "password": ADMIN["password"]})
        check("admin session", code == 200, f"HTTP {code}")
        self.token = json.loads(body)["token"]
        code, cfg = http("GET", f"{self.base}/openai/config", token=self.token)
        cfg = json.loads(cfg)
        cfg["OPENAI_API_CONFIGS"] = {
            "0": {"enable": True, "model_ids": [model], "prefix_id": "team-a", "connection_type": "external"},
            "1": {"enable": True, "model_ids": [model], "prefix_id": "team-b", "connection_type": "external"},
        }
        code, body = http("POST", f"{self.base}/openai/config/update", cfg, token=self.token)
        check("two gateway connections, one per tenant key", code == 200, f"HTTP {code}")
        valves = {"gateway_url": gateway, "tenant_keys": f"team-a={keys[0]};team-b={keys[1]}"}
        for fid, fname in (("gateway_diagnostics", "gateway_diagnostics_filter.py"), ("view_trace", "view_trace_action.py")):
            with open(os.path.join(functions_dir, fname)) as f:
                content = f.read()
            code, body = http("POST", f"{self.base}/api/v1/functions/create",
                              {"id": fid, "name": fid.replace("_", " ").title(), "content": content, "meta": {"description": fid}},
                              token=self.token)
            check(f"function {fid} installed", code == 200, f"HTTP {code} {body[:120] if code != 200 else ''}")
            for path in ("toggle", "toggle/global"):
                code, body = http("POST", f"{self.base}/api/v1/functions/id/{fid}/{path}", token=self.token)
                check(f"function {fid} {path}", code == 200, f"HTTP {code}")
            code, body = http("POST", f"{self.base}/api/v1/functions/id/{fid}/valves/update", valves, token=self.token)
            check(f"function {fid} valves set", code == 200, f"HTTP {code} {body[:120] if code != 200 else ''}")
        code, body = http("GET", f"{self.base}/api/models", token=self.token)
        ids = [m["id"] for m in json.loads(body).get("data", [])] if code == 200 else []
        check("both tenant models listed", f"team-a.{model}" in ids and f"team-b.{model}" in ids, ids)

    def find(self, aid, deadline):
        """The stored assistant message with id aid, once it is done or carries an error, or the last seen copy."""
        last = {}
        while time.time() < deadline:
            code, body = http("GET", f"{self.base}/api/v1/chats/?page=1", token=self.token)
            for c in (json.loads(body) if code == 200 else [])[:20]:
                code, cb = http("GET", f"{self.base}/api/v1/chats/{c['id']}", token=self.token)
                if code != 200:
                    continue
                m = (json.loads(cb)["chat"].get("history") or {}).get("messages", {}).get(aid)
                if m:
                    last = dict(m, chat_id=c["id"])
                    if m.get("done") or m.get("error"):
                        return last
            time.sleep(1)
        return last

    def streaming(self, aid):
        """Whether the stored assistant message aid has content and is not done yet, which is a stream in progress."""
        code, body = http("GET", f"{self.base}/api/v1/chats/?page=1", token=self.token)
        for c in (json.loads(body) if code == 200 else [])[:5]:
            code, cb = http("GET", f"{self.base}/api/v1/chats/{c['id']}", token=self.token)
            m = (json.loads(cb)["chat"].get("history") or {}).get("messages", {}).get(aid) if code == 200 else None
            if m and m.get("content") and not m.get("done"):
                return True
        return False

    def chat(self, model, messages, max_tokens=64, wait_s=90, aid=None):
        """One new chat as the browser starts it; returns the HTTP status, the stored assistant message and its id."""
        uid, aid = str(uuid.uuid4()), aid or str(uuid.uuid4())
        user = {"id": uid, "role": "user", "content": messages[-1]["content"]}
        body = {"model": model, "stream": True, "parent_id": None, "id": aid, "user_message": user,
                "messages": messages, "params": {"max_tokens": max_tokens}, "max_tokens": max_tokens}
        code, text = http("POST", f"{self.base}/api/chat/completions", body, token=self.token)
        if code != 200:
            return code, {"error": text[:300]}, aid
        return code, self.find(aid, time.time() + wait_s), aid


def shown_text(m):
    """The text Open WebUI renders for a stored reply: its output's text when it has output, else its content."""
    output = m.get("output")
    if isinstance(output, list) and output:
        return "".join(p.get("text") or "" for item in output if item.get("type") == "message"
                       for p in (item.get("content") or []) if p.get("type") == "output_text")
    return m.get("content") or ""


def error_text(m):
    e = m.get("error")
    if isinstance(e, dict):
        return json.dumps(e)[:300]
    return str(e or "")[:300]


def diag(gateway, key, cid):
    code, body = http("GET", f"{gateway}/v1/gpuaas/requests/{cid}", token=key)
    return code, (json.loads(body) if code == 200 else {})


def main():
    ap = argparse.ArgumentParser()
    for a in ("owui", "gateway", "metrics", "functions", "out"):
        ap.add_argument(f"--{a}", required=True)
    # Open WebUI may reach the gateway by another address than this script does, as on EKS, where it runs in the cluster.
    ap.add_argument("--gateway-for-owui", default="")
    a = ap.parse_args()
    model, key_a, key_b = os.environ["MODEL"], os.environ["KEY_A"], os.environ["KEY_B"]
    ui = Owui(a.owui)
    ui.setup(a.functions, model, a.gateway_for_owui or a.gateway, (key_a, key_b))
    ma, mb = f"team-a.{model}", f"team-b.{model}"
    record = {}

    # 1. A streamed chat end to end, with the diagnostics card added by the filter's outlet.
    code, m, aid = ui.chat(ma, [{"role": "user", "content": QUESTION}], max_tokens=48)
    # Open WebUI shows a reply's structured output when it has one, so the card is judged where the screen reads it.
    content = shown_text(m)
    check("team-a chat answered through Open WebUI and the gateway", code == 200 and m.get("done") and not m.get("error"),
          f"HTTP {code}, done {m.get('done')}, error {error_text(m) or 'none'}")
    c, entry = diag(a.gateway, key_a, f"owui-{aid}")
    check("the filter's correlation id reached the gateway", c == 200 and entry.get("tenant") == "team-a" and entry.get("status") == 200,
          f"HTTP {c} {entry}")
    record["chat"] = {"entry": entry, "chat_id": m.get("chat_id"), "message_id": aid}
    card_ok = "Gateway diagnostics" in content and "Gateway first content" in content and " ms" in content
    check("the diagnostics card is on the stored reply", card_ok, f"card {card_ok}, {len(content)} chars")
    check("the card never labels gateway timing TTFT", card_ok and "ttft" not in content.lower(), "no TTFT label" if card_ok else "no card")
    with open(os.path.join(a.out, "card.md"), "w") as f:
        f.write(content)

    # 2. The same long prefix three times: the gateway's routing reason per reply.
    routing = []
    for i in range(3):
        msgs = [{"role": "system", "content": SHARED_PREFIX}, {"role": "user", "content": f"Question {i + 1}: how do I request a GPU?"}]
        code, m, aid = ui.chat(ma, msgs, max_tokens=16)
        c, e = diag(a.gateway, key_a, f"owui-{aid}")
        routing.append({"backend": e.get("backend"), "reason": e.get("routingReason"), "match": e.get("routingMatch"), "chat_id": m.get("chat_id")})
    record["prefix"] = routing
    check("a repeated long prefix is routed by prefix match after its first request",
          [r["reason"] for r in routing][1:] == ["prefix_match", "prefix_match"] and len({r["backend"] for r in routing}) == 1, routing)

    # 3. One tenant refused with 429 while the other keeps streaming.
    b_out, a_out = [], {}

    def stream_a():
        a_out["r"] = ui.chat(ma, [{"role": "user", "content": QUESTION}], max_tokens=64)

    t = threading.Thread(target=stream_a)
    t.start()
    for _ in range(4):
        code, m, aid = ui.chat(mb, [{"role": "user", "content": QUESTION}], max_tokens=8)
        b_out.append({"http": code, "done": bool(m.get("done")), "error": error_text(m), "chat_id": m.get("chat_id")})
    t.join()
    a_code, a_msg, _ = a_out["r"]
    record["admission"] = {"team_b": b_out, "team_a": {"http": a_code, "done": a_msg.get("done"), "error": error_text(a_msg), "chat_id": a_msg.get("chat_id")}}
    check("team-b is refused with 429 once past its limit", any("429" in r["error"] or "Too Many" in r["error"] for r in b_out), b_out)
    check("team-a keeps streaming meanwhile", a_code == 200 and a_msg.get("done") and not a_msg.get("error"), record["admission"]["team_a"])

    # 4. A revoked key is refused with 401, then restored.
    r = kubectl("-n", os.environ["SYS"], "patch", "secret", "gateway-api-keys", "--type", "json",
                "-p", json.dumps([{"op": "remove", "path": f"/data/{key_a}"}]))
    check("team-a key removed from the gateway's key Secret", r.returncode == 0, r.stderr.strip() or "removed")
    time.sleep(3)
    code, m, aid = ui.chat(ma, [{"role": "user", "content": QUESTION}], max_tokens=8)
    record["revoked"] = {"http": code, "error": error_text(m), "chat_id": m.get("chat_id")}
    check("a chat with the revoked key is refused with 401", "401" in error_text(m) or "Unauthorized" in error_text(m), record["revoked"])
    r = kubectl("-n", os.environ["SYS"], "patch", "secret", "gateway-api-keys", "--type", "merge",
                "-p", json.dumps({"stringData": {key_a: "team-a"}}))
    check("team-a key restored", r.returncode == 0, r.stderr.strip() or "restored")
    time.sleep(3)

    # 5. Every engine Pod killed mid-stream: the gateway must record the stream as cut short by its upstream.
    before = metric(a.metrics, "gpuaas_gateway_responses_cut_short_total", 'cause="upstream_aborted"')
    killed = {}
    kill_aid = str(uuid.uuid4())
    # A real model can finish a short answer within seconds, so the prompt asks for 300 tokens of a long answer, about
    # 9 s on an A10G, and the kill comes as soon as the stored reply shows content while not done, or at 3 s if Open WebUI
    # stores nothing before the end.
    # Whether the kill landed mid-stream is judged afterwards by the gateway's own upstream_aborted record, not by timing.
    long_question = "Write a detailed, 600-word explanation of how an inference gateway schedules requests across GPU replicas."

    def kill_soon():
        start = time.time()
        while time.time() - start < 3 and not ui.streaming(kill_aid):
            time.sleep(0.25)
        killed["after_s"] = round(time.time() - start, 1)
        killed["r"] = kubectl("-n", os.environ["NS"], "delete", "pod", "-l", os.environ.get("KILL_SELECTOR", "app in (stub-qwen-a,stub-qwen-b)"), "--grace-period=0", "--force", "--wait=false")

    t = threading.Thread(target=kill_soon)
    t.start()
    code, m, aid = ui.chat(ma, [{"role": "user", "content": long_question}], max_tokens=300, wait_s=60, aid=kill_aid)
    t.join()
    record["kill_after_s"] = killed.get("after_s")
    time.sleep(2)
    after = metric(a.metrics, "gpuaas_gateway_responses_cut_short_total", 'cause="upstream_aborted"')
    c, e = diag(a.gateway, key_a, f"owui-{aid}")
    record["killed"] = {"http": code, "chars": len(m.get("content") or ""), "error": error_text(m), "cut_short_delta": after - before,
                        "gateway_record": e, "chat_id": m.get("chat_id")}
    record["killed"]["done"] = m.get("done")
    # The client saw the cut when Open WebUI stored the reply as failed or unfinished; characters cannot say it, since
    # max_tokens bounds tokens and a cut reply can already hold more characters than that.
    check("the reply Open WebUI stored is cut short", bool(m.get("error")) or not m.get("done"),
          f"{record['killed']['chars']} chars stored, done {m.get('done')}, error {record['killed']['error'] or 'none'}")
    check("the gateway records it cut short by its upstream", after - before >= 1 and e.get("cutShort") == "upstream_aborted",
          f"counter +{after - before}, record {e.get('cutShort')}")
    ready_s = int(os.environ.get("ENGINE_READY_TIMEOUT", "120s").rstrip("s"))
    try:
        r = kubectl("-n", os.environ["NS"], "wait", "--for=condition=Ready", "pod", "-l",
                    os.environ.get("KILL_SELECTOR", "app in (stub-qwen-a,stub-qwen-b)"), f"--timeout={ready_s}s", timeout=ready_s + 30)
        record["killed"]["engines_back"] = r.returncode == 0
    except subprocess.TimeoutExpired:
        record["killed"]["engines_back"] = False

    with open(os.path.join(a.out, "scenarios.json"), "w") as f:
        json.dump(record, f, indent=2)
    with open(os.path.join(a.out, "checks.jsonl"), "w") as f:
        for r in results:
            f.write(json.dumps(r) + "\n")
    failed = [r["check"] for r in results if not r["pass"]]
    print(f"{len(results) - len(failed)} of {len(results)} checks passed" + (f"; failed: {failed}" if failed else ""))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
