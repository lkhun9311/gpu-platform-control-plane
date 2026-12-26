#!/usr/bin/env python3
"""Runs the cells of the GPU study on a prepared cluster and records what the API server and the jobs said.

Usage: drive.py calibrate CONTEXT OUT     one job on every GPU node, then OUT/config.json with the step counts of the session
       drive.py cells CONTEXT OUT         every cell in the registered order, each into OUT/cells/<cell>/

The caller keeps a port-forward to the hub at HUB_LOCAL and gives SCHED_SHAPE, SCHED_IMAGE and DEADLINE, an epoch second.
Watch events are stamped when they are heard on this host, and the distance between this clock and the hub's is recorded with them.
"""
import hashlib
import json
import os
import re
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

import cells
import score_gpu

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
import replay  # noqa: E402

HUB = os.environ.get("HUB_LOCAL", "http://127.0.0.1:18080")
SHAPE = os.environ.get("SCHED_SHAPE", "2x1")
PER_NODE = cells.SHAPES[SHAPE]
REHEARSAL = os.environ.get("SCHED_REHEARSAL") == "1"
# Long enough for the exporter, which reads once a second, to name the Pod several times.
CALIBRATION_STEPS, CALIBRATION_SKIP = 600, 100


class Stop(Exception):
    """The session cannot go on, and what was recorded stays."""


def hub(method, path, tries=5):
    for left in range(tries, 0, -1):
        try:
            with urllib.request.urlopen(urllib.request.Request(HUB + path, method=method), timeout=20) as r:
                return r.read()
        except urllib.error.HTTPError as e:
            raise Stop(f"the hub answered {e.code} to {method} {path}") from None
        except OSError as e:
            # The caller restarts a port-forward that broke, which takes a moment.
            if left == 1:
                raise Stop(f"the hub does not answer {method} {path}: {e}") from None
            time.sleep(2)


def clock():
    """This host's distance from the hub's clock, and the round trip it is uncertain by."""
    best = None
    for _ in range(5):
        a = time.time()
        t = json.loads(hub("GET", "/clock"))["t"]
        b = time.time()
        if best is None or b - a < best["rtt"]:
            best = {"offset": t - (a + b) / 2, "rtt": b - a}
    return best


def kubectl(context, *args, stdin=None):
    try:
        return subprocess.run(["kubectl", "--context", context, "--request-timeout=30s", *args], input=stdin, capture_output=True, text=True, timeout=150)
    except subprocess.TimeoutExpired:
        raise Stop(f"kubectl {' '.join(args[:3])} did not end within 150 s") from None


def must(p, what):
    if p.returncode:
        raise Stop(f"{what}: {p.stderr.strip()[-400:]}")
    return p.stdout


def items(objects):
    return json.dumps({"apiVersion": "v1", "kind": "List", "items": objects})


def job_env(config, ckpt, owner=False):
    # An owner saves nothing in any arm, so that its wait and its work do not differ by checkpoint mode.
    env = {"STEPS": config["owner_steps"] if owner else config["steps"], "CKPT": "off" if owner else ckpt, "CKPT_EVERY": config["every"], "WAIT_GO": 0 if owner else 1}
    return {**env, **trainer_env()}


def trainer_env():
    return {"MODEL": os.environ.get("SCHED_MODEL", "small"), "NEED_CUDA": 0 if REHEARSAL else 1}


def resources():
    # A rehearsal's workers share one machine, so they ask for less than a GPU node has.
    return {"image": os.environ["SCHED_IMAGE"], **({"cpu": "200m", "memory": "300Mi"} if REHEARSAL else {})}


def ended(context, cell):
    """{job: succeeded} of the jobs that have ended, and how many there are."""
    found = json.loads(must(kubectl(context, "get", "jobs", "-A", "-l", f"sched-cell={cell}", "-o", "json"), "read the jobs"))["items"]
    over = {}
    for j in found:
        for c in j.get("status", {}).get("conditions", []):
            if c["type"] in ("Complete", "Failed") and c["status"] == "True":
                over[j["metadata"]["name"]] = c["type"] == "Complete"
    return over, len(found)


def clear(context, cell, policy=None):
    """Leaves an idle cluster, or the next cell would measure this one's leftovers."""
    end = time.time() + cells.CLEAR_S
    must(kubectl(context, "delete", "jobs", "-A", "-l", f"sched-cell={cell}", "--wait=false"), "delete the jobs")
    while True:
        pods = must(kubectl(context, "get", "pods", "-A", "-l", f"sched-cell={cell}", "-o", "name"), "read the pods").strip()
        loads = [w for w in json.loads(must(kubectl(context, "get", "workloads.kueue.x-k8s.io", "-A", "-o", "json"), "read the workloads"))["items"]
                 if w["metadata"]["namespace"] in ("tenant-x", "tenant-y")]
        if not pods and not loads:
            break
        if time.time() > end:
            raise Stop(f"{cell} left pods or workloads behind")
        time.sleep(1)
    if policy:
        must(kubectl(context, "delete", "--ignore-not-found", "--wait=true", "--timeout=60s", "-f", "-", stdin=items(cells.queues(policy, PER_NODE)[::-1])), "delete the queues")
    hub("DELETE", f"/cell/{cell}")


def progress(cell):
    return json.loads(hub("GET", f"/progress/{cell}"))


def wait_for(what, until, limit, context, cell):
    looked = 0
    while not until():
        if time.time() > limit:
            return False
        # A job that failed would otherwise be waited for until the limit, on GPUs that bill.
        if time.time() - looked > 10:
            looked = time.time()
            over, _ = ended(context, cell)
            if not all(over.values()):
                raise Stop(f"{cell}: a job failed while waiting for {what}: {over}")
        time.sleep(0.25)
    return True


def alias(node):
    return node and "n" + hashlib.sha256(node.encode()).hexdigest()[:8]


def run_cell(context, out, cell, rep, name, config):
    a = cells.arm(name)
    began = time.time()
    limit = began + cells.CELL_S
    must(kubectl(context, "create", "-f", "-", stdin=items(cells.queues(a["policy"], PER_NODE))), "create the queues")
    for t in "xy":
        must(kubectl(context, "wait", f"clusterqueue/sched-{t}", "--for=condition=Active", "--timeout=60s"), f"queue sched-{t} is not active")
    events, lock = [], threading.Lock()
    watches = [replay.Watch(context, "Workload", "workloads.kueue.x-k8s.io", events, lock), replay.Watch(context, "Pod", "pods", events, lock, ("-l", f"sched-cell={cell}"))]
    for w in watches:
        w.start()
    before = clock()
    hub("POST", f"/cell/{cell}")
    lent, asked = cells.borrowers(PER_NODE), cells.owners(PER_NODE, a["whole"])
    head = {"cell": cell, "rep": rep, "arm": name, "shape": SHAPE, "rehearsal": REHEARSAL, "config": config, "stuck": None, "request": None, "request_done": None}
    try:
        jobs = [cells.job(cell, b, "x", job_env(config, a["ckpt"]), **resources()) for b in lent]
        must(kubectl(context, "create", "-f", "-", stdin=items(jobs)), "create the borrowers")
        state = {}

        def all_are(test):
            state.update(progress(cell))
            return all(b in state and test(state[b]) for b in lent)

        if not wait_for("the borrowers to be ready", lambda: all_are(lambda s: s["event"] == "ready"), limit, context, cell):
            head["stuck"] = "the borrowers were never all ready"
        else:
            hub("POST", f"/go/{cell}")
            if not wait_for("the borrowers' progress", lambda: all_are(lambda s: s.get("step", 0) >= config["trigger"]), limit, context, cell):
                head["stuck"] = "the borrowers never reached the step the owner waits for"
        if not head["stuck"]:
            jobs = [cells.job(cell, o, "y", job_env(config, a["ckpt"], owner=True), cards=PER_NODE if a["whole"] else 1, **resources()) for o in asked]
            head["request"] = time.time()
            must(kubectl(context, "create", "-f", "-", stdin=items(jobs)), "create the owner's jobs")
            head["request_done"] = time.time()
            while True:
                over, there = ended(context, cell)
                if len(over) == there == len(lent) + len(asked):
                    head["succeeded"] = over
                    break
                if time.time() > limit:
                    head["stuck"] = f"only {sorted(over)} had ended"
                    break
                time.sleep(2)
        # One more reading of the devices after the last job, which shows the last one free.
        time.sleep(3)
    finally:
        hub("POST", "/cell/-")
        # A reader that died on one event leaves kubectl running, so the thread is asked as well as the process.
        head["broken_watches"] = [w.kind for w in watches if w.p.poll() is not None or not w.is_alive()]
        for w in watches:
            w.p.kill()
            w.join(5)
        head["clock"] = [before, clock()]
        d = os.path.join(out, "cells", cell)
        os.makedirs(d)
        with open(os.path.join(d, "cell.json"), "w", encoding="utf-8") as f:
            json.dump(head, f, indent=1)
        with open(os.path.join(d, "watch.jsonl"), "w", encoding="utf-8") as f:
            for at, change, o in sorted(events, key=lambda e: e[0]):
                if o["namespace"] in ("tenant-x", "tenant-y"):
                    if "node" in o:
                        o["node"] = alias(o["node"])
                    f.write(json.dumps({"t": at, "change": change, **o}) + "\n")
        for kind in ("events", "dcgm"):
            with open(os.path.join(d, kind + ".jsonl"), "wb") as f:
                f.write(hub("GET", f"/dump/{kind}/{cell}"))
    clear(context, cell, a["policy"])
    return d, time.time() - began


def calibrate(context, out):
    names = [f"cal{i}" for i in range(2)]
    env = {"STEPS": CALIBRATION_STEPS, "CKPT": "interval", "CKPT_EVERY": 200, **trainer_env()}
    hub("POST", "/cell/calibration")
    # Without a queue, because this asks what the nodes can do and not what Kueue does, and one on each node.
    jobs = [cells.job("calibration", n, "x", env, queue=False, spread=True, **resources()) for n in names]
    must(kubectl(context, "create", "-f", "-", stdin=items(jobs)), "create the calibration jobs")
    limit = min(time.time() + int(os.environ.get("CALIBRATE_S", "1800")), float(os.environ["DEADLINE"]))
    if not wait_for("the calibration", lambda: len(ended(context, "calibration")[0]) == 2, limit, context, "calibration"):
        raise Stop("the calibration did not end in time")
    time.sleep(3)
    hub("POST", "/cell/-")
    rows = [json.loads(x) for x in hub("GET", "/dump/events/calibration").splitlines()]
    with open(os.path.join(out, "calibration.jsonl"), "w", encoding="utf-8") as f:
        f.writelines(json.dumps(r) + "\n" for r in rows)
    with open(os.path.join(out, "calibration-dcgm.jsonl"), "wb") as f:
        f.write(hub("GET", "/dump/dcgm/calibration"))
    by_job = {n: [r["dur"] for r in rows if r["job"] == n and r["event"] == "step" and r["step"] > CALIBRATION_SKIP] for n in names}
    if any(len(v) != CALIBRATION_STEPS - CALIBRATION_SKIP for v in by_job.values()):
        raise Stop("the calibration did not report every step")
    steps = [statistics.median(v) for v in by_job.values()]
    if not REHEARSAL and max(steps) > 1.15 * min(steps):
        raise Stop(f"the two nodes train at different speeds, {steps} s a step, so their steps cannot be compared")
    # A GPU whose readings do not name its Pod would leave the utilisation unmeasured in every cell bought after this.
    seen = score_gpu.usage.pods_seen(os.path.join(out, "calibration-dcgm.jsonl"))
    missing = [n for n in names if not any(re.match(n + "-", p) for p in seen)]
    if missing:
        raise Stop(f"the GPU exporters never named the Pods of {missing}; they named {sorted(seen)}")
    made = cells.config(statistics.mean(steps), float(os.environ.get("SCHED_WORK_S") or cells.WORK_S))
    with open(os.path.join(out, "config.json"), "w", encoding="utf-8") as f:
        json.dump(made, f, indent=1)
    clear(context, "calibration")
    print(f"drive: a step takes {made['step_s']:.4f} s; {made}", flush=True)


def run(context, out):
    with open(os.path.join(out, "config.json"), encoding="utf-8") as f:
        config = json.load(f)
    todo = cells.cells(SHAPE)
    if REHEARSAL and os.environ.get("SCHED_ARMS"):
        todo = [(1, a) for a in os.environ["SCHED_ARMS"].split()]
    retries = cells.RETRIES
    for rep, name in todo:
        for attempt in (1, 2, 3):
            if time.time() + cells.CELL_S + cells.CLEAR_S > float(os.environ["DEADLINE"]):
                raise Stop(f"no time is left for r{rep}-{name}")
            cell = f"r{rep}-{name}" + (f"-t{attempt}" if attempt > 1 else "")
            d, took = run_cell(context, out, cell, rep, name, config)
            try:
                c = score_gpu.Cell(d)
                print(f"drive: {cell} took {took:.0f} s: {c.line()}", flush=True)
                # The scorer refuses a study with such a cell, so every cell bought after it would be wasted.
                if c.gpu_time()["used_share"] is None:
                    raise Stop(f"{cell}: too little of the GPU time was read to say how it was used")
                break
            except score_gpu.Disturbed as e:
                print(f"drive: {cell} was disturbed: {e}", flush=True)
                if not retries:
                    raise Stop(f"{cell} was disturbed and no repeat is left") from None
                retries -= 1
            except score_gpu.NoResult as e:
                raise Stop(f"{cell} is no result: {e}") from None


if __name__ == "__main__":
    if len(sys.argv) != 4 or sys.argv[1] not in ("calibrate", "cells"):
        raise SystemExit(__doc__)
    try:
        (calibrate if sys.argv[1] == "calibrate" else run)(*sys.argv[2:])
    except Stop as e:
        raise SystemExit(f"drive: stopped: {e}") from None
