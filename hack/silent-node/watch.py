#!/usr/bin/env python3
"""Stamps a `kubectl get -w --output-watch-events -o json` stream with this host's receipt time, one JSON line each.

A receipt time is later than the change it reports, by the watch's delay, and never earlier.
The first line is {"watch": KIND, "start": t} and the last, on a clean end, {"watch": KIND, "end": t}.
A watch error or an event cut short becomes {"watch": KIND, "error": t}, so the scorer never takes a gap for quiet.

Usage: kubectl ... | watch.py KIND, where KIND is pod, node or infd.
"""

import json
import sys
import time

EVICTION_TAINTS = ("node.kubernetes.io/not-ready", "node.kubernetes.io/unreachable")


def condition(o, kind):
    return next((c for c in (o.get("status") or {}).get("conditions") or [] if c.get("type") == kind), {})


def project(kind, ev):
    o = ev.get("object") or {}
    md, spec = o.get("metadata") or {}, o.get("spec") or {}
    rec = {"type": ev.get("type"), "name": md.get("name"), "uid": md.get("uid")}
    if kind == "pod":
        rec.update(node=spec.get("nodeName"), ready=condition(o, "Ready").get("status") == "True",
                   deleting=bool(md.get("deletionTimestamp")), evicted=condition(o, "DisruptionTarget").get("reason") == "DeletionByTaintManager")
    elif kind == "node":
        rec.update(ready=condition(o, "Ready").get("status"),
                   marked=any(t.get("effect") == "NoExecute" and t.get("key") in EVICTION_TAINTS for t in spec.get("taints") or []))
    elif kind == "infd":
        c = condition(o, "EngineOnSilentNode")
        rec.update(phase=(o.get("status") or {}).get("phase"), silent=c.get("status"), reason=c.get("reason"), message=c.get("message"))
    return rec


def main():
    kind = sys.argv[1]

    def put(rec):
        sys.stdout.write(json.dumps(rec, sort_keys=True) + "\n")
        sys.stdout.flush()

    put({"watch": kind, "start": time.time()})
    dec, buf = json.JSONDecoder(), ""
    for line in iter(sys.stdin.readline, ""):
        buf += line
        # Only an unindented line that closes an object can end an event, so the lines inside one are not parsed again and again.
        if line.startswith(" ") or not line.rstrip().endswith("}"):
            continue
        try:
            ev, end = dec.raw_decode(buf.lstrip())
        except json.JSONDecodeError:
            continue
        buf = buf.lstrip()[end:]
        now = time.time()
        if ev.get("type") == "ERROR":
            put({"watch": kind, "error": now, "why": str((ev.get("object") or {}).get("message"))[:200]})
        else:
            put({**project(kind, ev), "t": now})
    put({"watch": kind, "error" if buf.strip() else "end": time.time()})


if __name__ == "__main__":
    main()
