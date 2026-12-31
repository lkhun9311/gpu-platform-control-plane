#!/usr/bin/env python3
"""What runs in the client's Pod of the lost log line study: the load, and the records that do not pass through a log.

  load    sends requests with known IDs through both tenants and writes what became of each
  ledger  copies the gateway's usage ledger once a second, as the control API does, so rows survive the gateway
  watch   asks the log store every two seconds how many different lines of a cell it holds, and how many of them are old
  dump    copies every stored line of a cell
  pick    prints the request that the report is asked about
  report  asks the log store's own command about one request

Every file is JSON lines, and the last line of a finished one is {"closed": N}, so a cut file is seen.
"""

import argparse
import datetime
import http.client
import json
import os
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

from cells import EDGE_S, FLOODER, FRESH_S, NEAR_S, TENANTS

STORE = "http://log-store.incident-logs.svc:9428/select/logsql/query"
WORKERS = 16
FLOOD_WORKERS = 32


class Out:
    def __init__(self, path):
        self.f = open(path, "w", encoding="utf-8")  # noqa: SIM115 - it lives as long as the command
        self.lock, self.n = threading.Lock(), 0

    def write(self, rec):
        with self.lock:
            self.f.write(json.dumps(rec, sort_keys=True) + "\n")
            self.f.flush()
            self.n += 1

    def close(self):
        n = self.n
        self.write({"closed": n})
        self.f.close()


def ask_model(conn, host, key, rid):
    """(connection, status, whether the whole answer came, error); a broken connection is not used again."""
    body = json.dumps({"model": "stub", "stream": True, "messages": [{"role": "user", "content": "x" * 64}]})
    try:
        conn = conn or http.client.HTTPConnection(host, 8080, timeout=10)
        conn.request("POST", "/v1/chat/completions", body,
                     {"Authorization": "Bearer " + key, "Content-Type": "application/json", "X-Request-Id": rid})
        r = conn.getresponse()
        text = r.read()
        return conn, r.status, r.status == 200 and b"data: [DONE]" in text, None
    except (OSError, http.client.HTTPException) as e:
        if conn:
            conn.close()
        return None, None, False, f"{type(e).__name__}: {e}"[:200]


def load(a):
    """Each tenant's requests are due at a fixed rate; a flooding one sends as fast as its workers can."""
    out = Out(a.out)
    begin = time.time()
    threads = []
    for tenant in TENANTS:
        with open(f"/keys/{tenant}", encoding="utf-8") as f:
            key = f.read().strip()
        flood = a.flood and tenant == FLOODER
        todo = iter(range(10**9 if flood else int(a.rate * a.seconds)))
        lock = threading.Lock()

        def work(tenant=tenant, key=key, flood=flood, todo=todo, lock=lock):
            conn = None
            while True:
                with lock:
                    i = next(todo, None)
                if i is None:
                    return
                if not flood:
                    time.sleep(max(0.0, begin + i / a.rate - time.time()))
                if time.time() - begin >= a.seconds:
                    return
                rid = f"{a.cell}-{tenant}-{i}"
                sent = time.time()
                out.write({"id": rid, "tenant": tenant, "sent": sent})
                conn, status, done, error = ask_model(conn, a.host, key, rid)
                out.write({"id": rid, "tenant": tenant, "ended": time.time(), "status": status, "done": done, "error": error})

        threads += [threading.Thread(target=work) for _ in range(FLOOD_WORKERS if flood else WORKERS)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    out.close()


def ledger(a):
    """A new gateway has a new ledger file, whose rows count from one again, so the position is kept for one file only."""
    out, which, after = Out(a.out), "", 0
    with open("/keys/usage-token", encoding="utf-8") as f:
        token = f.read().strip()
    while True:
        last = os.path.exists(a.stop)
        try:
            while True:
                # A page shows the ledger as it was at some moment after it was asked for, and reading it takes time.
                pulled = time.time()
                url = f"http://gateway-usage.{a.namespace}.svc:8081/usage/records?limit=5000&after={after}"
                with urllib.request.urlopen(urllib.request.Request(url, headers={"Authorization": "Bearer " + token}), timeout=5) as r:
                    page = json.load(r)
                if page["ledgerId"] != which:
                    # Asked for with another file's position, so it is asked for again from the start.
                    which, after = page["ledgerId"], 0
                    continue
                for rec in page["records"]:
                    after = rec["seq"]
                    out.write({"id": rec["requestId"], "entry": rec["entryId"], "tenant": rec["tenant"], "status": rec["status"], "ended_at": rec["endedAt"], "ledger": which})
                if after >= page["maxSeq"] or not page["records"]:
                    break
            out.write({"pull": pulled, "ok": True})
        except (OSError, ValueError, KeyError) as e:
            out.write({"pull": time.time(), "ok": False, "error": f"{type(e).__name__}: {e}"[:200]})
        if last:
            break
        time.sleep(1)
    out.close()


def store(query, timeout=60):
    with open("/keys/reader", encoding="utf-8") as f:
        token = f.read().strip()
    req = urllib.request.Request(STORE, data=urllib.parse.urlencode({"query": query}).encode(), headers={"Authorization": "Bearer " + token})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        for line in r:
            yield json.loads(line)


def watch(a):
    """Lines older than the cutoff are counted apart, so a new line cannot stand for an old one that has not come."""
    out = Out(a.out)
    # To count different lines the store keeps every number in memory, and a flood's million of them went past its limit.
    # No rule reads what a flood's watch counts, so there a line stored twice may count twice.
    count = "count()" if a.flood else "count_uniq(log_writer, line_no)"
    while not os.path.exists(a.stop):
        t = time.time()
        cutoff = round(t - FRESH_S, 3)
        before = datetime.datetime.fromtimestamp(cutoff, datetime.timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")
        try:
            got = list(store(f'request_id:="{a.cell}-"* | stats by (tenant) {count} held, '
                             f'{count} if (_time:[1970-01-01T00:00:00Z, {before})) old', 10))
            out.write({"t": t, "cutoff": cutoff, "until": time.time(), **{k: {r["tenant"]: int(r[k]) for r in got} for k in ("held", "old")}})
        except (OSError, ValueError, KeyError) as e:
            out.write({"t": t, "until": time.time(), "error": f"{type(e).__name__}: {e}"[:200]})
        time.sleep(max(0.0, t + 2 - time.time()))
    out.close()


def dump(a):
    out = Out(a.out)
    fields = ("_time", "_msg", "request_id", "entry_id", "tenant", "pod", "namespace", "service", "log_writer", "line_no")
    for r in store(f'request_id:="{a.cell}-"* | fields {", ".join(fields)}'):
        out.write({k: r.get(k, "") for k in fields})
    out.close()


def seconds(text):
    """Seconds since 1970 of a time of the ledger, whose fraction can have more digits than Python reads."""
    whole, _, rest = text.removesuffix("Z").partition(".")
    return datetime.datetime.fromisoformat(whole + "+00:00").timestamp() + float("0." + (rest or "0"))


def pick(a):
    """The last request that was finished before the time a report is wanted of.

    Where lines were lost it is the first loss, because a report covers a minute around its request and names no loss outside it.
    Where none was lost it is the time given, which is that of the fault in a cell that has one.
    Where no request was finished shortly before the loss, it is asked about by the nearest one that has a stored line.
    """
    sent, ended, have = {}, {}, {}
    # The ledger proves a request too whose answer the client did not see to its end, and score.py counts its lines.
    with open(a.ledger, encoding="utf-8") as f:
        proven = {r["id"]: r["ended_at"] for r in map(json.loads, f) if "ended_at" in r}
    with open(a.load, encoding="utf-8") as f:
        for r in map(json.loads, f):
            if "sent" in r:
                sent[r["id"]] = r["sent"]
            elif r.get("done"):
                ended[r["id"]] = r["ended"]
    ended = {i: seconds(t) for i, t in proven.items() if i in sent} | ended
    with open(a.stored, encoding="utf-8") as f:
        for r in map(json.loads, f):
            if "_msg" in r:
                have.setdefault(r["request_id"], set()).add(r["_msg"])
    # score.py expects no line of a request that ended with its gateway's node, so such a one is no loss to ask about.
    lost = [i for i, t in ended.items() if len(have.get(i, ())) < 3 and not (a.killed and t > a.killed - EDGE_S)]
    before = min(sent[i] for i in lost) if lost else a.at + 5
    # The report takes its time from the stored lines of the request, and without one it looks through a week.
    # Without a proven request the scorer gives no result, and any request will do to keep the evidence of the cell.
    known = {i: t for i, t in ended.items() if i in have} or ended or sent
    earlier = [(t, i) for i, t in known.items() if t < before]
    if earlier and (not lost or before - max(earlier)[0] <= NEAR_S):
        return max(earlier)[1]
    # The first request of all can be the one that lost a line, or a long time without a proven one can come before the loss.
    return min((abs(t - before), i) for i, t in known.items())[1]


def report(a):
    r = subprocess.run(["/work/platformctl", "incident", "-request-id", "-", "-format", "json", "-gateway-namespace", a.namespace,
                        "-logs-url", STORE.split("/select")[0], "-logs-credentials", "/keys/reader"],
                       input=a.id, text=True, capture_output=True, timeout=60, check=False)
    with open(a.out, "w", encoding="utf-8") as f:
        json.dump({"id": a.id, "exit": r.returncode, "stderr": r.stderr[-500:], "report": json.loads(r.stdout) if r.returncode == 0 else None}, f)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("command", choices=("load", "ledger", "watch", "dump", "pick", "report"))
    p.add_argument("--out", default="")
    p.add_argument("--cell", default="")
    p.add_argument("--ledger", default="")
    p.add_argument("--host", default="")
    p.add_argument("--namespace", default="")
    p.add_argument("--stop", default="")
    p.add_argument("--id", default="")
    p.add_argument("--rate", type=float, default=0)
    p.add_argument("--seconds", type=float, default=0)
    p.add_argument("--flood", type=int, default=0)
    p.add_argument("--load", default="")
    p.add_argument("--stored", default="")
    p.add_argument("--at", type=float, default=0)
    p.add_argument("--killed", type=float, default=0, help="when the node of the gateway was killed, in the cell that does so")
    a = p.parse_args()
    {"load": load, "ledger": ledger, "watch": watch, "dump": dump, "pick": lambda a: print(pick(a)), "report": report}[a.command](a)


if __name__ == "__main__":
    main()
