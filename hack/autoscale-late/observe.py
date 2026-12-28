#!/usr/bin/env python3
"""Writes down, once a second, which engines the cluster has and since when, and tells the client Pod their addresses (issue 1125).

Usage: observe.py CONTEXT NAMESPACE NAME CLIENT_NAMESPACE OUT STOP_FILE
OUT gets watch.jsonl, and pod-<name>.json, events-<name>.json and log-<name>.txt of every engine that became Ready.
"""
import datetime
import json
import os
import subprocess
import sys
import time


def kubectl(context, *args, stdin=None, timeout=20):
    p = subprocess.run(["kubectl", "--context", context, f"--request-timeout={timeout}s", *args], input=stdin, capture_output=True, text=True, timeout=timeout + 10)
    if p.returncode:
        raise RuntimeError(f"kubectl {' '.join(args[:4])}: {p.stderr.strip()[:200]}")
    return p.stdout


def row(items):
    """The parts of the objects the scorer reads, with Kubernetes' own times."""
    out = {"pods": {}, "nodes": {}}
    for o in items:
        m, s = o["metadata"], o.get("status", {})
        if o["kind"] == "Pod":
            cond = {c["type"]: c for c in s.get("conditions", [])}
            on = {t: c["lastTransitionTime"] for t, c in cond.items() if c["status"] == "True"}
            out["pods"][m["name"]] = {
                "node": o["spec"].get("nodeName"), "ip": s.get("podIP"), "created": m["creationTimestamp"], "deleted": m.get("deletionTimestamp"),
                "grace": m.get("deletionGracePeriodSeconds"), "scheduled": on.get("PodScheduled"), "ready": on.get("Ready"),
                "unschedulable": cond.get("PodScheduled", {}).get("reason") == "Unschedulable",
                "restarts": sum(c.get("restartCount", 0) for c in s.get("containerStatuses", []))}
        elif o["kind"] == "Node":
            out["nodes"][m["name"]] = {"created": m["creationTimestamp"], "gpus": s.get("allocatable", {}).get("nvidia.com/gpu")}
        elif o["kind"] == "Deployment":
            out["replicas"] = o["spec"].get("replicas")
        elif o["kind"] == "InferenceDeployment":
            out["autoscaling"] = s.get("autoscaling")
            out["active"] = next((c["reason"] for c in s.get("conditions", []) if c["type"] == "ScalingActive"), None)
    return out


def main(context, ns, name, client_ns, out, stop):
    told, kept = set(), set()
    with open(os.path.join(out, "watch.jsonl"), "a", buffering=1, encoding="utf-8") as f:
        while not os.path.exists(stop):
            begun = time.time()
            try:
                items = json.loads(kubectl(context, "-n", ns, "get", "pods,deployments", "-l", f"app.kubernetes.io/instance={name}", "-o", "json"))["items"]
                items.append(json.loads(kubectl(context, "-n", ns, "get", "inferencedeployment", name, "-o", "json")))
                items += json.loads(kubectl(context, "get", "nodes", "-l", "platform.lkhun9311.github.io/train=true", "-o", "json"))["items"]
                r = row(items)
                f.write(json.dumps({"t": begun, **r}) + "\n")
                for pod, p in r["pods"].items():
                    if p["ip"] and pod not in told:
                        kubectl(context, "-n", client_ns, "exec", "-i", "client", "--", "sh", "-c", "cat >>/work/engines", stdin=f"{pod} {p['ip']}:{os.environ['ENGINE_PORT']}\n")
                        told.add(pod)
                    if p["ready"] and pod not in kept:
                        # Taken once Ready and not at the end, because the log of a removed engine goes with its Pod.
                        whole = next(o for o in items if o["kind"] == "Pod" and o["metadata"]["name"] == pod)
                        save(out, f"pod-{pod}.json", json.dumps(whole))
                        save(out, f"events-{pod}.json", kubectl(context, "-n", ns, "get", "events", "--field-selector", f"involvedObject.name={pod}", "-o", "json"))
                        save(out, f"log-{pod}.txt", kubectl(context, "-n", ns, "logs", pod, "-c", "server", "--timestamps", "--tail=2000"))
                        kept.add(pod)
            except (RuntimeError, subprocess.TimeoutExpired, OSError, ValueError, KeyError) as e:
                # A second nobody read is written as one, because the scorer refuses a hole and must be able to see it.
                f.write(json.dumps({"t": begun, "error": f"{type(e).__name__}: {e}"[:300]}) + "\n")
            time.sleep(max(0.0, 1 - (time.time() - begun)))
        f.write(json.dumps({"t": time.time(), "end": True, "utc": datetime.datetime.now(datetime.UTC).isoformat()}) + "\n")


def save(out, name, text):
    with open(os.path.join(out, name), "w", encoding="utf-8") as f:
        f.write(text)


if __name__ == "__main__":
    if len(sys.argv) != 7:
        raise SystemExit(__doc__)
    main(*sys.argv[1:])
