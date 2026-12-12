"""Sends the window's traffic through the gateway and reads back the gateway's own entry for every request.

Each request carries an X-Request-Id this client chose, so the diagnostics route can be asked for exactly that request.
The rows keep both views, the client's and the gateway's, so the gate can refuse when they disagree.
"""

import concurrent.futures
import http.client
import json
import os
import threading
import time
import urllib.parse

DIAG_PATH = "/v1/gpuaas/requests/"
# The ring adds an entry when the handler returns, which can trail the client's last byte by a moment.
DIAG_RETRIES = 5
DIAG_RETRY_SLEEP_S = 0.2


def _conn(url, timeout):
    u = urllib.parse.urlsplit(url)
    cls = http.client.HTTPSConnection if u.scheme == "https" else http.client.HTTPConnection
    return cls(u.hostname, u.port, timeout=timeout), u


def request_body(model, payload=None):
    """The chat completion a row sends.

    Without a payload it is the stub release's one-word message.
    A real engine needs a stated prompt and output length, or the window's load is whatever the model chooses to
    write, so payload gives the prompt, max_tokens and temperature, and asks the stream to report its usage so each
    row records the tokens it actually cost.
    """
    if payload is None:
        return {"model": model, "messages": [{"role": "user", "content": "hi"}], "stream": True}
    return {"model": model, "messages": [{"role": "user", "content": payload["prompt"]}], "stream": True,
            "max_tokens": payload["maxTokens"], "temperature": payload.get("temperature", 0.0),
            "stream_options": {"include_usage": True}}


def load_payload(prompt_file, max_tokens):
    """The payload for request_body from the command line, or None for the stub's default."""
    if prompt_file is None:
        if max_tokens is not None:
            raise ValueError("--max-tokens needs --prompt-file")
        return None
    if not (isinstance(max_tokens, int) and max_tokens > 0):
        raise ValueError("--prompt-file needs a positive --max-tokens")
    with open(prompt_file, encoding="utf-8") as f:
        prompt = f.read()
    if not prompt.strip():
        raise ValueError(f"{prompt_file} is empty")
    return {"prompt": prompt, "maxTokens": max_tokens}


def one(url, key, model, rid, seq, timeout_s, payload=None):
    """One streamed chat completion; returns the client's row without the gateway's entry."""
    row = {"id": rid, "seq": seq, "sent": time.time(), "ended": None, "status": None, "backendHeader": None,
           "done": False, "clientTtftMs": None, "error": None}
    t0 = time.monotonic()
    body = json.dumps(request_body(model, payload)).encode()
    conn = None
    try:
        conn, u = _conn(url, timeout_s)
        conn.request("POST", u.path, body=body, headers={"Authorization": "Bearer " + key,
                                                         "Content-Type": "application/json", "X-Request-Id": rid})
        resp = conn.getresponse()
        row["status"] = resp.status
        row["backendHeader"] = resp.getheader("X-Routing-Backend")
        while True:
            line = resp.readline()
            if not line:
                break
            if resp.status != 200:
                continue
            text = line.decode(errors="replace").strip()
            if not text.startswith("data:"):
                continue
            data = text[len("data:"):].strip()
            if data == "[DONE]":
                row["done"] = True
                continue
            # Anything after [DONE] means the stream did not end there.
            row["done"] = False
            try:
                chunk = json.loads(data)
            except ValueError:
                continue
            if isinstance(chunk, dict) and isinstance(chunk.get("usage"), dict):
                row["usage"] = {k: chunk["usage"].get(k) for k in ("prompt_tokens", "completion_tokens")}
            if row["clientTtftMs"] is None:
                choices = chunk.get("choices", []) if isinstance(chunk, dict) else []
                if any(isinstance(c, dict) and (c.get("delta") or {}).get("content") for c in choices):
                    row["clientTtftMs"] = round((time.monotonic() - t0) * 1000, 1)
    except (OSError, http.client.HTTPException) as e:
        row["error"] = str(e) or type(e).__name__
    finally:
        if conn is not None:
            conn.close()
        row["ended"] = time.time()
    return row


def diagnostics(base, key, rid, timeout_s):
    """The gateway's entry for rid, or None with the last HTTP status when it never had one."""
    last = None
    for attempt in range(DIAG_RETRIES):
        conn = None
        try:
            conn, u = _conn(base, timeout_s)
            conn.request("GET", DIAG_PATH + urllib.parse.quote(rid, safe=""),
                         headers={"Authorization": "Bearer " + key})
            resp = conn.getresponse()
            data = resp.read()
            last = resp.status
            if resp.status == 200:
                entry = json.loads(data)
                return (entry if isinstance(entry, dict) else None), last
        except (OSError, http.client.HTTPException, ValueError) as e:
            last = f"error: {e}"
        finally:
            if conn is not None:
                conn.close()
        if attempt + 1 < DIAG_RETRIES:
            time.sleep(DIAG_RETRY_SLEEP_S)
    return None, last


def window(url, key, model, run_id, requests, concurrency, timeout_s, base, out_rows, out_window, payload=None):
    """Sends `requests` requests and writes the rows and the window they all fall inside."""
    start = time.time()
    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
        futures = [pool.submit(one, url, key, model, f"{run_id}-{i:05d}", i, timeout_s, payload) for i in range(requests)]
        rows = [f.result() for f in futures]
    end = time.time()
    # The entries are read after the window closes, so reading them adds no load the window measured.
    with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
        diags = list(pool.map(lambda r: diagnostics(base, key, r["id"], timeout_s), rows))
    for r, (entry, status) in zip(rows, diags):
        r["diag"] = entry
        r["diagHttp"] = status
    _write_rows(out_rows, rows)
    with open(out_window, "w", encoding="utf-8") as f:
        json.dump({"start": start, "end": end, "requests": requests, "concurrency": concurrency,
                   "payload": None if payload is None else {"promptChars": len(payload["prompt"]),
                                                            "maxTokens": payload["maxTokens"]}}, f)
        f.write("\n")
    return rows


def settle(url, key, model, backends, run_id, timeout_s, max_s, payload=None):
    """Sends single requests until every named backend has answered one, or max_s passes; returns the backends seen.

    The gateway learns of a new InferenceDeployment from its cache, so a canary that is Ready may not be routed to
    yet, and a window opened before then would measure the stable arm alone.
    These requests are sent before the window's first scrape, so they are not part of what the gate reads.
    """
    deadline = time.monotonic() + max_s
    seen = set()
    seq = 0
    while time.monotonic() < deadline and not set(backends) <= seen:
        r = one(url, key, model, f"{run_id}-s{seq:04d}", seq, timeout_s, payload)
        seq += 1
        if r["status"] == 200 and r["done"] and r["backendHeader"]:
            seen.add(r["backendHeader"])
        else:
            time.sleep(0.5)
    return seen


def guard(url, key, model, run_id, concurrency, timeout_s, stop_file, max_s, out_rows, pause_s=0.0, payload=None):
    """Keeps traffic on the model until stop_file exists or max_s passes, for the zero-failure check of an action.

    pause_s spaces each worker's requests, so the guard stays under the tenant's rate limit and a 429 cannot stand
    in for a failure of the release.
    """
    deadline = time.monotonic() + max_s
    rows = []
    lock = threading.Lock()
    counter = iter(range(10 ** 9))

    def worker():
        while time.monotonic() < deadline and not os.path.exists(stop_file):
            with lock:
                seq = next(counter)
            r = one(url, key, model, f"{run_id}-g{seq:06d}", seq, timeout_s, payload)
            with lock:
                rows.append(r)
            if pause_s:
                time.sleep(pause_s)

    threads = [threading.Thread(target=worker) for _ in range(concurrency)]
    for th in threads:
        th.start()
    for th in threads:
        th.join()
    rows.sort(key=lambda r: r["seq"])
    _write_rows(out_rows, rows)
    return rows, not os.path.exists(stop_file)


def _write_rows(path, rows):
    with open(path, "w", encoding="utf-8") as f:
        for r in rows:
            f.write(json.dumps(r, sort_keys=True) + "\n")


def read_rows(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]
