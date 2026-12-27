"""The study's client, run inside the cluster with nothing but the standard library.

  client.py load URL MODEL KEYFILE OUT STOP RATE PROMPTS   one request each 1/RATE s until STOP exists, one row each
  client.py ask URL MODEL KEYFILE TIMES PROMPTS            every prompt TIMES times, as one JSON object of answers
  client.py long URL MODEL KEYFILE OUT COUNT TOKENS PROMPT COUNT streams at once, one row each
  client.py route URL MODEL KEYFILE                        the status one request gets while no engine runs

It says what arrived and judges nothing: which model gave an answer is the scorer's to decide.
"""

import json
import os
import sys
import threading
import time
import urllib.error
import urllib.request

TIMEOUT_S = 30
ANSWER_TOKENS = 16


def stream(url, model, key, prompt, tokens, timeout=TIMEOUT_S, note=None):
    """One streamed answer as a row; a stream that ends without its end mark keeps what arrived and says so."""
    row = {"prompt": prompt, "sent": time.time(), "first": None, "ended": None, "status": None, "text": "", "ids": [],
           "done": False, "finish": None, "error": None}
    body = {"model": model, "messages": [{"role": "user", "content": prompt}], "max_tokens": tokens, "temperature": 0,
            "stream": True}
    if tokens > ANSWER_TOKENS:
        # vLLM's own field: a long stream must still be running when its engine is ended.
        body["ignore_eos"] = True
    try:
        req = urllib.request.Request(url + "/v1/chat/completions", data=json.dumps(body).encode(),
                                     headers={"Content-Type": "application/json", "Authorization": "Bearer " + key})
        with urllib.request.urlopen(req, timeout=timeout) as r:
            row["status"] = r.status
            for raw in r:
                line = raw.decode("utf-8", "replace").strip()
                if not line.startswith("data:"):
                    continue
                if line[5:].strip() == "[DONE]":
                    row["done"] = True
                    continue
                chunk = json.loads(line[5:])
                if "error" in chunk:
                    row["error"] = "event: " + json.dumps(chunk["error"])[:200]
                    continue
                if chunk.get("id") and chunk["id"] not in row["ids"]:
                    row["ids"].append(chunk["id"])
                for c in chunk.get("choices") or []:
                    text = (c.get("delta") or {}).get("content")
                    if text:
                        if row["first"] is None:
                            row["first"] = time.time()
                            if note:
                                note()
                        row["text"] += text
                    row["finish"] = c.get("finish_reason") or row["finish"]
    except urllib.error.HTTPError as e:
        row["status"] = e.code
        row["error"] = "http"
    except Exception as e:
        row["error"] = type(e).__name__ + ": " + str(e)[:200]
    row["ended"] = time.time()
    return row


def load(url, model, key, out, stop, rate, prompts):
    lock = threading.Lock()
    threads = []
    start = time.time()
    i = 0
    with open(out, "a", encoding="utf-8") as f:

        def one(n, due):
            row = stream(url, model, key, prompts[n % len(prompts)], ANSWER_TOKENS)
            row.update(i=n, due=due)
            with lock:
                f.write(json.dumps(row) + "\n")
                f.flush()

        while not os.path.exists(stop):
            due = start + i / rate
            time.sleep(max(0.0, due - time.time()))
            t = threading.Thread(target=one, args=(i, due))
            t.start()
            threads = [x for x in threads if x.is_alive()] + [t]
            i += 1
        for t in threads:
            t.join()
        # The scorer compares this count with the rows, so a request that left none is seen.
        f.write(json.dumps({"requests": i}) + "\n")


def main(argv):
    verb, url, model, key = argv[0], argv[1], argv[2], open(argv[3], encoding="utf-8").read().strip()
    if verb == "load":
        load(url, model, key, argv[4], argv[5], float(argv[6]), json.loads(argv[7]))
    elif verb == "ask":
        answers = {}
        for p in json.loads(argv[5]):
            rows = [stream(url, model, key, p, ANSWER_TOKENS) for _ in range(int(argv[4]))]
            answers[p] = [r["text"] if r["done"] else None for r in rows]
        print(json.dumps(answers))
    elif verb == "long":
        rows, first = [], threading.Semaphore(0)
        count = int(argv[5])
        threads = [threading.Thread(target=lambda: rows.append(stream(url, model, key, argv[7], int(argv[6]), note=first.release)))
                   for _ in range(count)]
        for t in threads:
            t.start()
        began = sum(first.acquire(timeout=TIMEOUT_S) for _ in range(count))
        # The runner ends the engine once this file exists, so every stream has had its first token by then.
        with open(argv[4] + ".began", "w", encoding="utf-8") as f:
            f.write(str(began))
        for t in threads:
            t.join()
        with open(argv[4], "w", encoding="utf-8") as f:
            json.dump(rows, f)
    elif verb == "route":
        print(stream(url, model, key, "hi", 1)["status"])
    else:
        print(__doc__, file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
