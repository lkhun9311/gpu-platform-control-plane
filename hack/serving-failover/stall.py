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


def inside(pid, cid):
    with open(f"{PROC}/{pid}/cgroup", encoding="utf-8") as f:
        return cid in f.read()


def send(pid, cid, sig):
    """Signals pid only while it is a process of the container.

    A number read a moment ago may by now be another process of the node, which nothing here would ever thaw.
    The descriptor holds on to one process, so what is asked after it was opened is true of what the signal reaches.
    """
    try:
        fd = os.pidfd_open(pid)
    except ProcessLookupError:
        return
    try:
        if inside(pid, cid):
            signal.pidfd_send_signal(fd, sig)
    except (FileNotFoundError, ProcessLookupError):
        pass
    finally:
        os.close(fd)


def processes(cid):
    """{pid: stopped} of the container's live processes; one that ends while it is read is not there."""
    out = {}
    for p in os.listdir(PROC):
        if not p.isdigit():
            continue
        try:
            if not inside(p, cid):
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
            send(p, cid, signal.SIGSTOP if stop else signal.SIGCONT)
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
