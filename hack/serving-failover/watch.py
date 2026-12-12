#!/usr/bin/env python3
"""Stamps a `kubectl get -w --output-watch-events -o json` stream with this host's receipt time, one JSON line each.

Every time the scorer compares is a receipt time on this one host, so no two clocks are ever subtracted.
A receipt time is later than the change it reports by the watch's delivery delay, so every platform hop measured this
way is an upper bound, which is the direction a reader can rely on.
The first line is {"watch": KIND, "start": t} and, on a clean end of input, the last is {"watch": KIND, "end": t}.

Usage: kubectl ... | watch.py KIND > file.jsonl, where KIND is pod, node, endpointslice or nodehealth.
"""

import json
import sys
import time

GPU_FAULT_TAINT = "platform.lkhun9311.github.io/gpu-fault"
ANN = "gpufault.platform.lkhun9311.github.io/"


def project(kind, ev):
    o = ev.get("object") or {}
    md = o.get("metadata") or {}
    rec = {"type": ev.get("type"), "name": md.get("name"), "ns": md.get("namespace"), "uid": md.get("uid"),
           "deleting": bool(md.get("deletionTimestamp"))}
    if kind == "pod":
        st = o.get("status") or {}
        rec["node"] = (o.get("spec") or {}).get("nodeName")
        rec["phase"] = st.get("phase")
        rec["ready"] = any(c.get("type") == "Ready" and c.get("status") == "True" for c in st.get("conditions") or [])
        rec["labels"] = md.get("labels") or {}
        rec["owner"] = [r.get("kind") + "/" + r.get("name") for r in md.get("ownerReferences") or []]
    elif kind == "node":
        rec["gpu_fault_taint"] = any(t.get("key") == GPU_FAULT_TAINT for t in (o.get("spec") or {}).get("taints") or [])
        alloc = ((o.get("status") or {}).get("allocatable") or {}).get("nvidia.com/gpu")
        rec["gpu_allocatable"] = alloc
    elif kind == "endpointslice":
        rec["service"] = (md.get("labels") or {}).get("kubernetes.io/service-name")
        rec["ready_pods"] = sorted(
            (e.get("targetRef") or {}).get("name") for e in o.get("endpoints") or []
            if (e.get("conditions") or {}).get("ready") and (e.get("targetRef") or {}).get("name"))
    elif kind == "nodehealth":
        rec["node"] = (o.get("spec") or {}).get("nodeName")
        rec["ann"] = {k[len(ANN):]: v for k, v in (md.get("annotations") or {}).items() if k.startswith(ANN)}
        rec["conditions"] = {c.get("type"): c.get("status") for c in (o.get("status") or {}).get("conditions") or []}
    return rec


def main():
    kind = sys.argv[1]
    out = sys.stdout
    out.write(json.dumps({"watch": kind, "start": time.time()}) + "\n")
    out.flush()
    dec = json.JSONDecoder()
    buf = ""
    for chunk in iter(lambda: sys.stdin.readline(), ""):
        buf += chunk
        while True:
            s = buf.lstrip()
            if not s:
                buf = ""
                break
            try:
                ev, end = dec.raw_decode(s)
            except json.JSONDecodeError:
                buf = s
                break
            buf = s[end:]
            rec = project(kind, ev)
            rec["t"] = time.time()
            out.write(json.dumps(rec, sort_keys=True) + "\n")
            out.flush()
    # Left-over text is an event cut off by kubectl's exit, so the stream is marked truncated and given no clean end.
    if buf.strip():
        out.write(json.dumps({"watch": kind, "truncated": time.time(), "bytes": len(buf.strip())}) + "\n")
    else:
        out.write(json.dumps({"watch": kind, "end": time.time()}) + "\n")
    out.flush()


if __name__ == "__main__":
    main()
