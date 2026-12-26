#!/usr/bin/env python3
"""Freezes and thaws one container's processes with SIGSTOP and SIGCONT, from a Pod that shares its node's process IDs.

It cannot run inside the engine's own container: the kernel drops a SIGSTOP a process sends to PID 1 of its own PID
namespace, and the engine's server is that PID 1.
From the node's namespace the same signal stops it.
The processes are found by the container's ID in their cgroup path, so nothing outside that container is signalled.

Usage: stall.py freeze|thaw|state CONTAINER_ID
Each prints one JSON line with how many processes were found stopped and running; freeze exits 0 only when every one is
stopped, and thaw only when none is.
"""

import json
import os
import re
import signal
import sys
import time

PROC = "/proc"


def processes(cid):
    """{pid: stopped} of the container's live processes; one that ends while it is read is not there."""
    out = {}
    for p in os.listdir(PROC):
        if not p.isdigit():
            continue
        try:
            with open(f"{PROC}/{p}/cgroup", encoding="utf-8") as f:
                if cid not in f.read():
                    continue
            with open(f"{PROC}/{p}/stat", encoding="utf-8") as f:
                state = f.read().rsplit(")", 1)[1].split()[0]
        except OSError:
            continue
        if state not in "ZX":
            out[int(p)] = state == "T"
    return out


def drive(cid, stop, limit_s=5.0):
    """Signals until every process is as asked in two looks running, because one can fork between a look and its signal."""
    end, same = time.monotonic() + limit_s, 0
    while True:
        now = processes(cid)
        wrong = [p for p, stopped in now.items() if stopped != stop]
        same = same + 1 if now and not wrong else 0
        if same == 2 or time.monotonic() > end:
            return now, same == 2
        for p in wrong:
            try:
                os.kill(p, signal.SIGSTOP if stop else signal.SIGCONT)
            except ProcessLookupError:
                pass
        time.sleep(0.02)


def main():
    verb, cid = sys.argv[1:]
    # A short or empty ID would match every process of the node.
    if not re.fullmatch(r"[0-9a-f]{64}", cid) or verb not in ("freeze", "thaw", "state"):
        print("usage: stall.py freeze|thaw|state <64 hex digits>", file=sys.stderr)
        return 2
    now, done = (processes(cid), True) if verb == "state" else drive(cid, verb == "freeze")
    print(json.dumps({"verb": verb, "stopped": sum(now.values()), "running": len(now) - sum(now.values()), "done": done}))
    return 0 if done else 1


if __name__ == "__main__":
    sys.exit(main())
