#!/usr/bin/env python3
"""Stamps a `kubectl get -w --output-watch-events -o json` stream with this host's receipt time, one JSON line each.

Every time the scorer compares is a receipt time on this one host, so no two clocks are ever subtracted.
A receipt time is later than the change it reports by the watch's delivery delay, so every platform hop measured this
way is an upper bound, which is the direction a reader can rely on.
The first line is {"watch": KIND, "start": t} and, on a clean end of input, the last is {"watch": KIND, "end": t}.
An event cut off by the end of input ends the stream with {"truncated": t, "since": t} instead, where since is when its
first line arrived: the scorer can then tell a cut after its window from one that hides an event inside it.
A watch error the API server sends becomes {"watch": KIND, "error": t}, never an object.

Usage: kubectl ... | watch.py KIND > file.jsonl, where KIND is pod, node, endpointslice or nodehealth.
"""

import json
import sys
import time

GPU_FAULT_TAINT = "platform.lkhun9311.github.io/gpu-fault"
ANN = "gpufault.platform.lkhun9311.github.io/"


def condition(status, kind):
    return any(c.get("type") == kind and c.get("status") == "True" for c in status.get("conditions") or [])


def project(kind, ev):
    o = ev.get("object") or {}
    md = o.get("metadata") or {}
    rec = {"type": ev.get("type"), "name": md.get("name"), "ns": md.get("namespace"), "uid": md.get("uid"),
           "deleting": bool(md.get("deletionTimestamp"))}
    if kind == "pod":
        st = o.get("status") or {}
        rec["node"] = (o.get("spec") or {}).get("nodeName")
        rec["phase"] = st.get("phase")
        rec["ready"] = condition(st, "Ready")
        # The engine process runs from here on, so what follows until Ready is the model's load.
        running = [bool((c.get("state") or {}).get("running")) for c in st.get("containerStatuses") or []]
        rec["started"] = bool(running) and all(running)
        # A container restarted in place keeps its Pod, so only this count shows it.
        rec["restarts"] = sum(c.get("restartCount") or 0 for c in st.get("containerStatuses") or [])
        rec["labels"] = md.get("labels") or {}
    elif kind == "node":
        rec["gpu_fault_taint"] = any(t.get("key") == GPU_FAULT_TAINT for t in (o.get("spec") or {}).get("taints") or [])
        rec["ready"] = condition(o.get("status") or {}, "Ready")
        rec["gpu_allocatable"] = ((o.get("status") or {}).get("allocatable") or {}).get("nvidia.com/gpu")
    elif kind == "endpointslice":
        rec["ready_pods"] = sorted(
            (e.get("targetRef") or {}).get("name") for e in o.get("endpoints") or []
            if (e.get("conditions") or {}).get("ready") and (e.get("targetRef") or {}).get("name"))
    elif kind == "nodehealth":
        rec["node"] = (o.get("spec") or {}).get("nodeName")
        rec["ann"] = {k[len(ANN):]: v for k, v in (md.get("annotations") or {}).items() if k.startswith(ANN)}
    return rec


def main():
    kind = sys.argv[1]

    def put(rec):
        sys.stdout.write(json.dumps(rec, sort_keys=True) + "\n")
        sys.stdout.flush()

    put({"watch": kind, "start": time.time()})
    dec = json.JSONDecoder()
    buf, since = "", 0.0
    for chunk in iter(lambda: sys.stdin.readline(), ""):
        if not buf.strip():
            since = time.time()
        buf += chunk
        while buf.strip():
            s = buf.lstrip()
            try:
                ev, end = dec.raw_decode(s)
            except json.JSONDecodeError:
                break
            buf = s[end:]
            now = time.time()
            if ev.get("type") == "ERROR":
                put({"watch": kind, "error": now, "why": str((ev.get("object") or {}).get("message"))[:200]})
                continue
            put({**project(kind, ev), "t": now})
    if buf.strip():
        put({"watch": kind, "truncated": time.time(), "since": since})
    else:
        put({"watch": kind, "end": time.time()})


if __name__ == "__main__":
    main()
