#!/usr/bin/env python3
"""What the client Pod does beside the load: it reads every engine once a second and asks a new one until it answers (issue 1125).

Usage: client.py watch ENGINES_FILE OUT STOP_FILE MODEL ANSWER   until STOP_FILE exists
       client.py answer ADDRESS MODEL                            one engine's answer to the probe, alone
       client.py route URL MODEL KEY_FILE ENGINE_MAY_ANSWER      whether the gateway finds the model and lacks only an engine
       client.py long URL MODEL KEY_FILE OUT TOKENS...           one long stream for each number, all at once

ENGINES_FILE is appended to from outside, one "POD ADDRESS" a line, as Pods get their addresses.
Standard library only, so that it runs in a bare Python image.
"""
import json
import os
import re
import sys
import threading
import time
import urllib.error
import urllib.request

QUESTION = "What is the capital of France? Answer with one word."
WANTED = {"vllm:num_requests_running": "running", "vllm:num_requests_waiting": "waiting", "vllm:kv_cache_usage_perc": "kv"}
PROBE_EVERY_S = 0.5
# What internal/gateway/proxy.go answers when the model was found and its engine was not.
UNREACHED = "the model backend could not be reached"


def post(url, body, headers=(), timeout=5):
    req = urllib.request.Request(url, json.dumps(body).encode(), {"Content-Type": "application/json", **dict(headers)})
    return urllib.request.urlopen(req, timeout=timeout)


def gauges(text):
    out = {}
    for line in text.splitlines():
        m = re.match(r"^([a-zA-Z_:][\w:]*)(?:\{[^}]*\})?\s+(\S+)", line)
        if not m:
            continue
        if m[1] in WANTED:
            out[WANTED[m[1]]] = out.get(WANTED[m[1]], 0) + float(m[2])
        elif m[1] == "vllm:request_success_total":
            out["served"] = out.get("served", 0) + float(m[2])
            # Only the answers an engine finished, since the same counter can hold aborted ones as well.
            if re.search(r'finished_reason="(stop|length)"', line):
                out["finished"] = out.get("finished", 0) + float(m[2])
        elif m[1] == "stub:requests_finished_total":
            # The rehearsal's stub counts the requests it began in vLLM's name, and those it finished in this one.
            out["finished"] = out.get("finished", 0) + float(m[2])
    return out


def answer(address, model, timeout=5):
    """The first token an engine gives to a question with one right answer, asked without sampling and read as a client reads it."""
    body = {"model": model, "messages": [{"role": "user", "content": QUESTION}], "max_tokens": 1, "temperature": 0, "stream": True}
    with post(f"http://{address}/v1/chat/completions", body, timeout=timeout) as r:
        texts = [json.loads(x[6:])["choices"] for x in r if x.startswith(b"data: {")]
    # Read to its end, one token later, so the engine does not see a client that hung up.
    for choices in texts:
        text = choices[0].get("delta", {}).get("content") if choices else None
        if text:
            return text
    raise ValueError("the stream ended without a token")


def watch(engines_file, out, stop, model, want):
    done, lock = set(), threading.Lock()
    with open(out, "a", buffering=1, encoding="utf-8") as f:
        def say(**rec):
            with lock:
                f.write(json.dumps(rec) + "\n")

        def probe(pod, address):
            # Asked from the moment the Pod has an address, so the first answer is the engine's and not the probe's timing.
            while not os.path.exists(stop):
                begun = time.time()
                try:
                    got = answer(address, model)
                    say(t=time.time(), pod=pod, asked=begun, answer=got, right=got == want)
                    if got == want:
                        return
                except urllib.error.HTTPError as e:
                    e.close()
                except (OSError, ValueError, KeyError, IndexError):
                    # Not up yet, which the absence of an answer already says.
                    pass
                time.sleep(max(0.0, PROBE_EVERY_S - (time.time() - begun)))

        def read(pod, address):
            t = time.time()
            try:
                with urllib.request.urlopen(f"http://{address}/metrics", timeout=0.9) as r:
                    say(t=t, pod=pod, **gauges(r.read().decode("utf-8", "replace")))
            except OSError as e:
                say(t=t, pod=pod, error=type(e).__name__)

        while not os.path.exists(stop):
            begun = time.time()
            known = []
            if os.path.exists(engines_file):
                with open(engines_file, encoding="utf-8") as g:
                    known = [tuple(x.split()) for x in g if len(x.split()) == 2 and x.endswith("\n")]
            for pod, address in dict.fromkeys(known):
                if pod not in done:
                    done.add(pod)
                    threading.Thread(target=probe, args=(pod, address), daemon=True).start()
                threading.Thread(target=read, args=(pod, address), daemon=True).start()
            time.sleep(max(0.0, 1 - (time.time() - begun)))
        time.sleep(1)
        say(t=time.time(), end=True)


def route(url, model, key_file, engine_may_answer):
    """Why the gateway did not try this model's backend, or None."""
    with open(key_file, encoding="utf-8") as f:
        key = f.read().strip()
    try:
        with post(f"{url}/v1/chat/completions", {"model": model, "messages": [{"role": "user", "content": "x"}], "max_tokens": 1},
                  {"Authorization": f"Bearer {key}"}, timeout=30) as r:
            # The rehearsal has its nodes from the start, so its stand-in may be Ready by now; before a purchase nothing can be.
            return None if engine_may_answer == "1" else f"{r.status}: an engine answered before there was one"
    except urllib.error.HTTPError as e:
        text = e.read().decode("utf-8", "replace")[:300]
        # A lookup of the policy or of the model that failed is a 502 too, and only this sentence is about the engine.
        return None if e.code == 502 and UNREACHED in text else f"{e.code}: {text}"
    except OSError as e:
        return f"{type(e).__name__}: {e}"


def long(url, model, key_file, out, tokens):
    with open(key_file, encoding="utf-8") as f:
        key = f.read().strip()
    rows = [None] * len(tokens)

    def stream(i):
        r = rows[i] = {"tokens": tokens[i], "begun": time.time(), "chunks": 0, "first": None, "finish": None, "done": False, "error": None}
        body = {"model": model, "messages": [{"role": "user", "content": f"Count upwards from {i}."}], "max_tokens": tokens[i], "min_tokens": tokens[i],
                "ignore_eos": True, "temperature": 0, "stream": True}
        try:
            with post(f"{url}/v1/chat/completions", body, {"Authorization": f"Bearer {key}"}, timeout=60) as resp:
                for line in resp:
                    if line.strip() == b"data: [DONE]":
                        r["done"] = True
                        break
                    if line.startswith(b"data: "):
                        d = json.loads(line[6:])
                        r["chunks"] += 1
                        choice = (d.get("choices") or [{}])[0]
                        # The opening chunk names only the role, and an engine can send it before it has a token.
                        if (choice.get("delta") or {}).get("content"):
                            r["first"] = r["first"] or time.time()
                        r["finish"] = choice.get("finish_reason") or r["finish"]
                        r["error"] = d.get("error") or r["error"]
        except Exception as e:  # noqa: BLE001 -- how a stream ended is the measurement
            r["error"] = f"{type(e).__name__}: {e}"[:200]
        r["ended"] = time.time()

    threads = [threading.Thread(target=stream, args=(i,)) for i in range(len(tokens))]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    with open(out, "w", encoding="utf-8") as f:
        json.dump(rows, f)


if __name__ == "__main__":
    a = sys.argv[1:]
    if len(a) == 6 and a[0] == "watch":
        watch(*a[1:])
    elif len(a) == 3 and a[0] == "answer":
        print(json.dumps(answer(a[1], a[2], timeout=30)))
    elif len(a) == 5 and a[0] == "route":
        why = route(*a[1:])
        print(why or "routed")
        sys.exit(why is not None)
    elif len(a) >= 6 and a[0] == "long":
        long(*a[1:5], [int(x) for x in a[5:]])
    else:
        raise SystemExit(__doc__)
