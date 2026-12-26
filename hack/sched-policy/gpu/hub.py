#!/usr/bin/env python3
"""The study's one clock, checkpoint store, event record and GPU sampler, as one Pod on a CPU node.

A reclaimed Pod is deleted with its log and its disk, so what it did and what it saved have to live outside it.
Every time the scorer compares was read on this process's clock or carries its measured distance from it.
Standard library only, so it runs in the bare Python image.

  GET  /clock                      this process's time
  POST /events/CELL/JOB/POD        JSON lines, appended as they came
  GET  /progress/CELL              the newest state of each job
  POST /go/CELL, GET /go/CELL      the common start of a cell's borrowers
  PUT  /ckpt/CELL/JOB/STEP         one checkpoint, whole or not at all; GET /ckpt/CELL/JOB/latest reads the newest
  POST /cell/CELL                  record the GPU exporters into CELL from now on; POST /cell/- stops
  GET  /dump/events|dcgm/CELL      what was recorded
  DELETE /cell/CELL                drop the cell's checkpoints
"""
import hashlib
import json
import os
import re
import socket
import sys
import threading
import time
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NAME = re.compile(r"^[a-z0-9][a-z0-9.-]{0,80}$")
SERIES = ("DCGM_FI_DEV_GPU_UTIL{", "DCGM_FI_DEV_FB_USED{")
KEEP = 2  # the newest checkpoints of a job that stay, so that one being read is never the one removed


class Hub:
    def __init__(self, data):
        self.data, self.lock = data, threading.Lock()
        self.jobs, self.going, self.cell = {}, set(), None
        self.fake_slots = {}  # (node, slot) -> pod
        for d in ("events", "dcgm", "ckpt"):
            os.makedirs(os.path.join(data, d), exist_ok=True)

    def add_events(self, cell, job, pod, body):
        records = [json.loads(line) for line in body.decode().splitlines() if line]
        with self.lock:
            with open(os.path.join(self.data, "events", cell + ".jsonl"), "a", encoding="utf-8") as f:
                for e in records:
                    f.write(json.dumps({"job": job, "pod": pod, **e}) + "\n")
            state = self.jobs.setdefault(cell, {}).setdefault(job, {})
            for e in records:
                if state.get("pod") != pod:
                    state.clear()
                    state["pod"] = pod
                state["event"], state["heard"] = e["event"], time.time()
                state.update({k: e[k] for k in ("step", "node") if k in e})

    def save(self, cell, job, step, body, sha):
        if hashlib.sha256(body).hexdigest() != sha:
            raise ValueError("the checkpoint's digest does not match its bytes")
        d = os.path.join(self.data, "ckpt", cell, job)
        os.makedirs(d, exist_ok=True)
        # Renamed into place after the sync, so a reader sees a whole checkpoint or none.
        tmp = os.path.join(d, f".{step}.{threading.get_ident()}")
        with open(tmp, "wb") as f:
            f.write(body)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, os.path.join(d, f"{step:08d}"))
        for old in self.saved(cell, job)[:-KEEP]:
            os.remove(os.path.join(d, old))

    def saved(self, cell, job):
        d = os.path.join(self.data, "ckpt", cell, job)
        return sorted(n for n in os.listdir(d) if n.isdigit()) if os.path.isdir(d) else []

    def drop(self, cell):
        for root, _, files in os.walk(os.path.join(self.data, "ckpt", cell)):
            for n in files:
                os.remove(os.path.join(root, n))

    def fake_metrics(self):
        """A rehearsal's exposition for the Pods that are training now, in the pinned exporter's label order."""
        out = []
        with self.lock:
            live = sorted((s["pod"], s.get("node", "n")) for s in self.jobs.get(self.cell, {}).values()
                          if s.get("event") not in ("stopped", "done") and time.time() - s["heard"] < 3)
            # A Pod keeps its device until it ends, as on a real node, whoever else on the node ends before it.
            self.fake_slots = {k: p for k, p in self.fake_slots.items() if (p, k[0]) in live}
            for pod, node in live:
                if pod not in self.fake_slots.values():
                    self.fake_slots[next((node, i) for i in range(len(live)) if (node, i) not in self.fake_slots)] = pod
            slots = dict(self.fake_slots)
        for (node, slot), pod in sorted(slots.items()):
            ns = "tenant-y" if pod.startswith("o") else "tenant-x"
            labels = (f'gpu="{slot}",UUID="GPU-FAKE-{node}-{slot}",pci_bus_id="00000000:00:1E.0",device="nvidia{slot}",modelName="FAKE",'
                      f'Hostname="{node}",container="train",namespace="{ns}",pod="{pod}"')
            out += [f"DCGM_FI_DEV_GPU_UTIL{{{labels}}} 90", f"DCGM_FI_DEV_FB_USED{{{labels}}} 1000"]
        # Devices nobody holds still report, as a real idle card does, or a freed one would look like a lost series.
        for node in {s.get("node", "n") for s in self.jobs.get(self.cell, {}).values()}:
            for slot in (i for i in range(int(os.environ.get("FAKE_CARDS", "1"))) if (node, i) not in slots):
                labels = f'gpu="{slot}",UUID="GPU-FAKE-{node}-{slot}",pci_bus_id="00000000:00:1E.0",device="nvidia{slot}",modelName="FAKE",Hostname="{node}"'
                out += [f"DCGM_FI_DEV_GPU_UTIL{{{labels}}} 0", f"DCGM_FI_DEV_FB_USED{{{labels}}} 0"]
        return "\n".join(out) + "\n"

    def targets(self, where):
        """The exporters' URLs, asked for each time, since a node that joined adds an address."""
        if where.startswith("http"):
            return [where]
        host, port = where.rsplit(":", 1)
        return [f"http://{a}:{port}/metrics" for a in sorted({i[4][0] for i in socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)})]

    def record(self, line):
        with self.lock:
            if self.cell:
                with open(os.path.join(self.data, "dcgm", self.cell + ".jsonl"), "a", encoding="utf-8") as f:
                    f.write(json.dumps(line) + "\n")

    def scrape(self, index, url):
        t = time.time()
        try:
            with urllib.request.urlopen(url, timeout=0.8) as r:
                text = r.read().decode("utf-8", "replace")
            # A node's name carries its address, and this record may be published.
            kept = [re.sub(r'Hostname="[^"]*"', 'Hostname="-"', x) for x in text.splitlines() if x.startswith(SERIES)]
            self.record({"t": t, "target": index, "text": "\n".join(kept)})
        except Exception as e:  # noqa: BLE001 -- a scrape that failed is written down, or its gap would look like quiet
            self.record({"t": t, "target": index, "error": type(e).__name__})

    def sample(self, where):
        due = time.time()
        while True:
            if self.cell:
                try:
                    # Side by side, so a node that does not answer cannot thin out the other's readings.
                    for i, url in enumerate(self.targets(where)):
                        threading.Thread(target=self.scrape, args=(i, url), daemon=True).start()
                except OSError as e:
                    self.record({"t": time.time(), "target": None, "error": type(e).__name__})
            due = max(due + 1, time.time())
            time.sleep(max(0, due - time.time()))


def handler(hub):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args):
            pass

        def answer(self, code, body=b"", **headers):
            if not isinstance(body, bytes):
                body = json.dumps(body).encode()
            self.send_response(code)
            for k, v in headers.items():
                self.send_header("X-" + k, str(v))
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def route(self):
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
            parts = self.path.strip("/").split("/")
            if self.command == "GET" and self.path == "/fake/metrics" and os.environ.get("FAKE_CARDS"):
                return self.answer(200, hub.fake_metrics().encode())
            if any(not NAME.match(p) and p != "-" for p in parts):
                return self.answer(400, {"error": "bad name"})
            match (self.command, *parts):
                case ("GET", "clock"):
                    self.answer(200, {"t": time.time()})
                case ("POST", "events", cell, job, pod):
                    hub.add_events(cell, job, pod, body)
                    self.answer(200, {})
                case ("GET", "progress", cell):
                    with hub.lock:
                        self.answer(200, hub.jobs.get(cell, {}))
                case ("POST", "go", cell):
                    hub.going.add(cell)
                    self.answer(200, {})
                case ("GET", "go", cell):
                    self.answer(200, {"go": cell in hub.going})
                case ("POST", "cell", cell):
                    hub.cell = None if cell == "-" else cell
                    self.answer(200, {})
                case ("DELETE", "cell", cell):
                    hub.drop(cell)
                    self.answer(200, {})
                case ("PUT", "ckpt", cell, job, step):
                    hub.save(cell, job, int(step), body, self.headers.get("X-Sha256"))
                    self.answer(200, {})
                case ("GET", "ckpt", cell, job, "latest"):
                    saved = hub.saved(cell, job)
                    if not saved:
                        return self.answer(404, {"error": "none saved"})
                    with open(os.path.join(hub.data, "ckpt", cell, job, saved[-1]), "rb") as f:
                        data = f.read()
                    self.answer(200, data, Step=int(saved[-1]), Sha256=hashlib.sha256(data).hexdigest())
                case ("GET", "dump", ("events" | "dcgm") as kind, cell):
                    path = os.path.join(hub.data, kind, cell + ".jsonl")
                    data = b""
                    if os.path.exists(path):
                        with hub.lock, open(path, "rb") as f:
                            data = f.read()
                    self.answer(200, data)
                case _:
                    self.answer(404, {"error": "no such path"})

        def do_GET(self):
            try:
                self.route()
            except (ValueError, KeyError, OSError) as e:
                self.answer(500, {"error": f"{type(e).__name__}: {e}"})

        do_POST = do_PUT = do_DELETE = do_GET

    return Handler


def serve(data, port):
    hub = Hub(data)
    server = ThreadingHTTPServer(("0.0.0.0", port), handler(hub))
    server.daemon_threads = True
    return hub, server


if __name__ == "__main__":
    the_hub, the_server = serve(os.environ.get("HUB_DATA", "/data"), 8080)
    if os.environ.get("DCGM"):
        threading.Thread(target=the_hub.sample, args=(os.environ["DCGM"],), daemon=True).start()
    print("hub: serving", file=sys.stderr, flush=True)
    the_server.serve_forever()
