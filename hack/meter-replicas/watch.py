#!/usr/bin/env python3
"""Records what happens to the gateway's Pods and to every volume attachment, from two watches that stay open.

A reader that started several kubectl processes for each reading once stopped a paid study, because on a busy machine
two of its readings were more than five seconds apart.
Here the API server pushes each change down a connection that is already open, so a busy machine delays a line and
loses none.
Each line carries when it was seen here beside the times the cluster gave it, so the reader's own delay is part of
the record, and no delay stops the study.
A watch that ends is opened again and a "gap" line says so, because what was deleted meanwhile is not told again.

Usage: watch.py OUT NAMESPACE SELECTOR COMMAND...   COMMAND is kubectl with its context; ends on SIGTERM
"""

import json
import signal
import subprocess
import sys
import threading
import time
import urllib.parse

HOUR = 3600


def pod(o):
    status = o.get("status", {})
    said = {c["type"]: [c["status"], c.get("lastTransitionTime")] for c in status.get("conditions", [])}
    running = (status.get("containerStatuses") or [{}])[0].get("state", {}).get("running", {})
    meta = o["metadata"]
    scheduled = said.get("PodScheduled", ["", None])
    return {"name": meta["name"], "uid": meta["uid"], "node": o["spec"].get("nodeName"), "created": meta["creationTimestamp"],
            "deletion": meta.get("deletionTimestamp"), "grace": meta.get("deletionGracePeriodSeconds"),
            "scheduled": scheduled[1] if scheduled[0] == "True" else None, "started": running.get("startedAt"), "ready": said.get("Ready")}


def attachment(o):
    meta = o["metadata"]
    return {"name": meta["name"], "volume": o["spec"]["source"].get("persistentVolumeName"), "node": o["spec"]["nodeName"],
            "created": meta["creationTimestamp"], "deletion": meta.get("deletionTimestamp"), "attached": bool(o.get("status", {}).get("attached"))}


class Reader:
    def __init__(self, out, command):
        self.out, self.command = out, command
        self.lock, self.stopping, self.running = threading.Lock(), threading.Event(), {}

    def write(self, **line):
        with self.lock:
            self.out.write(json.dumps({"seen": round(time.time(), 3), **line}) + "\n")
            self.out.flush()

    def follow(self, kind, path, reduce):
        while not self.stopping.is_set():
            p = subprocess.Popen([*self.command, "get", "--raw", path], stdout=subprocess.PIPE, text=True)
            self.running[kind] = p
            # A signal that came between the check above and this start would otherwise leave this one running.
            if self.stopping.is_set():
                p.kill()
            why = "it ended"
            try:
                for line in p.stdout:
                    event = json.loads(line)
                    if event["type"] == "ERROR":
                        why = str(event["object"].get("message"))
                        break
                    if event["type"] != "BOOKMARK":
                        self.write(kind=kind, type=event["type"], **reduce(event["object"]))
            except (ValueError, KeyError, TypeError) as e:
                why = f"{type(e).__name__}: {e}"
            p.kill()
            p.wait()
            if not self.stopping.is_set():
                self.write(kind="gap", of=kind, why=why)
                self.stopping.wait(1)

    def stop(self, *_):
        self.stopping.set()
        for p in list(self.running.values()):
            p.kill()


def main():
    out, namespace, selector, *command = sys.argv[1:]
    query = f"watch=1&timeoutSeconds={HOUR}"
    with open(out, "w", encoding="utf-8") as f:
        reader = Reader(f, command)
        for s in (signal.SIGTERM, signal.SIGINT):
            signal.signal(s, reader.stop)
        threads = [threading.Thread(target=reader.follow, args=a) for a in (
            ("pod", f"/api/v1/namespaces/{namespace}/pods?{query}&labelSelector={urllib.parse.quote(selector)}", pod),
            ("attachment", f"/apis/storage.k8s.io/v1/volumeattachments?{query}", attachment))]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
    return 0


if __name__ == "__main__":
    sys.exit(main())
