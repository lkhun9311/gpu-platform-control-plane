#!/usr/bin/env python3
"""Replays the arrivals of one policy on the study's cluster and records what the API server said, and when it was heard.

Usage: replay.py CONTEXT POLICY OUT_DIR IMAGE
Writes OUT_DIR/objects.json, and per segment OUT_DIR/<segment>.jsonl with one line per event: the second since the segment's start,
the kind, and the object cut down to what the scorer reads.
Kubernetes keeps whole seconds only, so the scorer uses the time an event was heard here, and the object's own times check it.
"""
import json
import os
import subprocess
import sys
import threading
import time

import arrivals
import score

ATTEMPTS = 3
LIMIT = 420  # seconds a segment may take before the replay calls it stuck


def kubectl(context, *args, stdin=None):
    return subprocess.run(["kubectl", "--context", context, *args], input=stdin, capture_output=True, text=True)


def must(p, what):
    if p.returncode:
        raise SystemExit(f"replay: {what}: {p.stderr.strip()[-600:]}")
    return p.stdout


def cut(kind, o):
    m, s = o["metadata"], o.get("status", {})
    out = {"kind": kind, "name": m["name"], "namespace": m.get("namespace"), "uid": m["uid"], "created": m["creationTimestamp"]}
    if kind == "Workload":
        out["job"] = next((r["name"] for r in m.get("ownerReferences", []) if r["kind"] == "Job"), None)
        out["conditions"] = [{k: c.get(k) for k in ("type", "status", "reason", "message", "lastTransitionTime")} for c in s.get("conditions", [])]
        out["admission"] = [{"count": a.get("count"), "flavors": a.get("flavors"), "domains": (a.get("topologyAssignment") or {})}
                            for a in (s.get("admission") or {}).get("podSetAssignments", [])]
    elif kind == "Pod":
        out["job"] = m.get("labels", {}).get("batch.kubernetes.io/job-name")
        out["node"], out["phase"] = o["spec"].get("nodeName"), s.get("phase")
        out["cards"] = int(o["spec"]["containers"][0]["resources"]["limits"][arrivals.GPU])
        out["state"] = next((c.get("state") for c in s.get("containerStatuses", [])), None)
        out["deleting"] = "deletionTimestamp" in m
        out["conditions"] = [{k: c.get(k) for k in ("type", "status", "reason", "message")} for c in s.get("conditions", []) if c["type"] == "PodScheduled"]
    elif kind == "ClusterQueue":
        out["share"] = (s.get("fairSharing") or {}).get("weightedShare")
        out["usage"] = s.get("flavorsUsage")
    return out


class Watch(threading.Thread):
    """One kubectl watch, whose events are stamped when they are read."""

    def __init__(self, context, kind, resource, sink, lock, selector=()):
        super().__init__(daemon=True)
        self.kind, self.sink, self.lock = kind, sink, lock
        self.p = subprocess.Popen(["kubectl", "--context", context, "get", resource, "-A", *selector, "-w", "--output-watch-events", "-o", "json"],
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, bufsize=1)

    def run(self):
        # kubectl prints one event per line in this mode.
        for line in self.p.stdout:
            event = json.loads(line)
            with self.lock:
                self.sink.append((time.time(), event["type"], cut(self.kind, event["object"])))


def replay(context, policy, segment, image, out_dir):
    events, lock = [], threading.Lock()
    # Pods are filtered on the server, since the cluster's own pods are of no interest.
    watches = [Watch(context, "Workload", "workloads.kueue.x-k8s.io", events, lock), Watch(context, "Pod", "pods", events, lock, ("-l", f"segment={segment}")),
               Watch(context, "ClusterQueue", "clusterqueues.kueue.x-k8s.io", events, lock)]
    for w in watches:
        w.start()
    time.sleep(2)
    start = time.time()
    plan = sorted(arrivals.SEGMENTS[segment], key=lambda a: a[0])
    sent = []
    for i, a in enumerate(plan):
        # Arrivals of one moment are sent as one list, in the order of the plan.
        if i and a[0] == plan[i - 1][0]:
            continue
        time.sleep(max(0, start + a[0] - time.time()))
        batch = [b for b in plan if b[0] == a[0]]
        body = {"apiVersion": "v1", "kind": "List", "items": [arrivals.job(segment, b, policy, image) for b in batch]}
        begun = round(time.time() - start, 3)
        must(kubectl(context, "create", "-f", "-", stdin=json.dumps(body)), f"{segment} at {a[0]} s")
        sent.append({"planned": a[0], "begun": begun, "sent": round(time.time() - start, 3), "jobs": [b[1] for b in batch]})
    stuck = False
    while True:
        left = [j for j in json.loads(must(kubectl(context, "get", "jobs", "-A", "-l", f"segment={segment}", "-o", "json"), "read the jobs"))["items"]
                if not any(c["type"] in ("Complete", "Failed") and c["status"] == "True" for c in j.get("status", {}).get("conditions", []))]
        if not left:
            break
        if time.time() - start > LIMIT:
            stuck = True
            break
        time.sleep(1)
    time.sleep(2)
    end = time.time()
    # A reader that died on one event leaves kubectl running, so the thread is asked as well as the process.
    broken = [w.kind for w in watches if w.p.poll() is not None or not w.is_alive()]
    # A watch that heard nothing looks like a cluster where nothing happened, as the first pilot's did.
    heard = {e[2]["kind"] for e in events}
    broken += [w.kind for w in watches if w.kind not in heard and w.kind not in broken]
    for w in watches:
        w.p.kill()
        w.join(5)
    with open(os.path.join(out_dir, segment + ".jsonl"), "w", encoding="utf-8") as f:
        f.write(json.dumps({"segment": segment, "policy": policy, "start": start, "end": round(end - start, 3), "stuck": stuck, "broken_watches": broken, "sent": sent}) + "\n")
        for at, change, o in sorted(events, key=lambda e: e[0]):
            f.write(json.dumps({"t": round(at - start, 3), "change": change, **o}) + "\n")
    must(kubectl(context, "delete", "jobs", "-A", "-l", f"segment={segment}", "--wait=true"), "delete the jobs")
    # The next segment starts on an idle cluster, or it would measure this one's leftovers.
    for _ in range(60):
        if not json.loads(must(kubectl(context, "get", "workloads.kueue.x-k8s.io", "-A", "-o", "json"), "read the workloads"))["items"] and \
                not json.loads(must(kubectl(context, "get", "pods", "-A", "-l", "segment", "-o", "json"), "read the pods"))["items"]:
            print(f"{policy} {segment}: {end - start:.0f} s, {len(events)} events", flush=True)
            if stuck or broken:
                raise SystemExit(f"replay: {segment} is no result: {'it did not end; ' if stuck else ''}{'nothing heard of ' + ', '.join(broken) if broken else ''}")
            return
        time.sleep(1)
    raise SystemExit(f"replay: {segment} left workloads or pods behind")


def settle(context, policy, segment, image, out_dir):
    """Replays a segment until the host was on time, and keeps every disturbed attempt under a name of its own."""
    path = os.path.join(out_dir, segment + ".jsonl")
    for attempt in range(1, ATTEMPTS + 1):
        replay(context, policy, segment, image, out_dir)
        try:
            score.Segment(os.path.dirname(out_dir), policy, segment)
            return
        except score.Disturbed as e:
            print(f"replay: attempt {attempt} is no result: {e}", flush=True)
            os.rename(path, os.path.join(out_dir, f"{segment}.disturbed-{attempt}.jsonl"))
        except score.NoResult as e:
            raise SystemExit(f"replay: no result: {e}") from None
    raise SystemExit(f"replay: {segment} was disturbed {ATTEMPTS} times")


def main(context, policy, out_dir, image, *only):
    os.makedirs(out_dir)
    built = arrivals.objects(policy)
    with open(os.path.join(out_dir, "objects.json"), "w", encoding="utf-8") as f:
        json.dump(built, f, indent=1)
    queues = json.dumps({"apiVersion": "v1", "kind": "List", "items": built})
    # A controller that just started can leave one of its webhooks unanswered, and create then stops part of the way.
    for _ in range(10):
        made = kubectl(context, "create", "-f", "-", stdin=queues)
        if made.returncode == 0 or "failed calling webhook" not in made.stderr:
            break
        kubectl(context, "delete", "--ignore-not-found", "-f", "-", "--wait=true", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": built[::-1]}))
        time.sleep(3)
    must(made, "create the queues")
    try:
        for t in arrivals.WEIGHTS:
            must(kubectl(context, "wait", f"clusterqueue/{t}", "--for=condition=Active", "--timeout=60s"), f"queue {t} is not active")
        for s in only or arrivals.segments(policy):
            settle(context, policy, s, image, out_dir)
    finally:
        # A cohort and its queues outlive a policy otherwise, and create would then refuse the next one.
        kubectl(context, "delete", "-f", "-", "--wait=true", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": built[::-1]}))


if __name__ == "__main__":
    if len(sys.argv) < 5:
        raise SystemExit(__doc__)
    main(*sys.argv[1:])
