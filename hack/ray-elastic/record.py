"""Records every change of the objects this experiment reads, as JSON lines, from Kubernetes watches.

A watch delivers each transition, where polling could miss a short one, such as quota above nominal for 200 ms.
It reads through `kubectl proxy`, so this file holds no credentials and needs no client library.

Usage: record.py PORT NAMESPACE CLUSTERQUEUE OUT
"""

import http.client
import json
import re
import sys
import threading
import time
import urllib.request

# The API server drops a Pod address into probe messages; none belongs in a committed file.
IPV4 = re.compile(r"\b\d{1,3}(?:\.\d{1,3}){3}\b")


def container_requests(spec):
    return [(c.get("resources") or {}).get("requests") or {} for c in spec.get("containers") or []]


def trim(kind, o):
    """The fields the scorer and a reader need; Pod IPs, host names and whole Pod templates stay out."""
    m = o["metadata"]
    out = {"name": m["name"], "uid": m.get("uid"), "rv": m.get("resourceVersion"), "created": m.get("creationTimestamp")}
    if m.get("deletionTimestamp"):
        out["deleting"] = m["deletionTimestamp"]
    notes = {k: v for k, v in (m.get("annotations") or {}).items() if k.startswith("kueue.x-k8s.io/")}
    if notes:
        out["annotations"] = notes
    owners = [f"{r['kind']}/{r['name']}" for r in m.get("ownerReferences") or []]
    if owners:
        out["owners"] = owners
    spec, status = o.get("spec") or {}, o.get("status") or {}
    if kind == "workloads":
        out["podSets"] = [
            {"name": p["name"], "count": p.get("count"), "minCount": p.get("minCount"), "requests": container_requests(p["template"]["spec"])}
            for p in spec.get("podSets") or []
        ]
        out["priority"] = spec.get("priority")
        out["conditions"] = status.get("conditions") or []
        out["admission"] = status.get("admission")
    elif kind == "rayjobs":
        # The API server leaves a false out of the object.
        out["suspend"] = bool(spec.get("suspend"))
        out["status"] = {k: status.get(k) for k in ("jobStatus", "jobDeploymentStatus", "rayClusterName", "jobId", "reason", "message", "failed", "succeeded")}
    elif kind == "rayclusters":
        out["workerGroups"] = [
            {k: g.get(k) for k in ("groupName", "replicas", "minReplicas", "maxReplicas", "scaleStrategy")} for g in spec.get("workerGroupSpecs") or []
        ]
        out["suspend"] = spec.get("suspend")
        out["status"] = {k: status.get(k) for k in ("state", "desiredWorkerReplicas", "readyWorkerReplicas", "availableWorkerReplicas")}
        out["managers"] = sorted({f.get("manager", "") for f in m.get("managedFields") or []})
    elif kind == "pods":
        labels = m.get("labels") or {}
        out["rayCluster"], out["rayType"] = labels.get("ray.io/cluster"), labels.get("ray.io/node-type")
        out["phase"], out["bound"] = status.get("phase"), bool(spec.get("nodeName"))
        out["gates"] = [g["name"] for g in spec.get("schedulingGates") or []]
        out["ready"] = any(c["type"] == "Ready" and c["status"] == "True" for c in status.get("conditions") or [])
        out["requests"] = container_requests(spec)
    elif kind == "clusterqueues":
        out["nominal"] = {r["name"]: r["nominalQuota"] for g in spec.get("resourceGroups") or [] for f in g["flavors"] for r in f["resources"]}
        out["usage"] = {r["name"]: r["total"] for f in status.get("flavorsUsage") or [] for r in f["resources"]}
        out["reserved"] = {r["name"]: r["total"] for f in status.get("flavorsReservation") or [] for r in f["resources"]}
        out["pending"] = status.get("pendingWorkloads")
    elif kind == "jobs":
        out["suspend"], out["status"] = spec.get("suspend"), {k: status.get(k) for k in ("active", "succeeded", "failed", "ready")}
    elif kind == "events":
        ref = o.get("involvedObject") or {}
        out.update(of=f"{ref.get('kind')}/{ref.get('name')}", reason=o.get("reason"), message=(o.get("message") or "")[:400], type=o.get("type"))
    return out


WATCH_S = 3600


class Recorder:
    def __init__(self, base, out):
        self.base, self.out, self.lock = base, out, threading.Lock()

    def write(self, row):
        line = IPV4.sub("<ip>", json.dumps(row, separators=(",", ":")))
        with self.lock:
            self.out.write(line + "\n")
            self.out.flush()

    def get(self, path, timeout):
        return urllib.request.urlopen(self.base + path, timeout=timeout)

    def follow(self, kind, path, select=""):
        """Lists once, then watches from that version; an expired version or a dropped stream is recorded as a gap."""
        while True:
            try:
                with self.get(f"{path}?{select}", 30) as r:
                    listed = json.load(r)
                for o in listed.get("items") or []:
                    self.write({"t": time.time(), "kind": kind, "type": "LISTED", "obj": trim(kind, o)})
                rv = listed["metadata"]["resourceVersion"]
                self.write({"t": time.time(), "kind": kind, "type": "WATCHING"})
                while True:
                    began = time.monotonic()
                    with self.get(f"{path}?watch=1&timeoutSeconds={WATCH_S}&resourceVersion={rv}&{select}", WATCH_S + 100) as r:
                        for line in r:
                            e = json.loads(line)
                            if e["type"] == "ERROR":
                                raise RuntimeError(e["object"].get("message"))
                            rv = e["object"]["metadata"]["resourceVersion"]
                            self.write({"t": time.time(), "kind": kind, "type": e["type"], "obj": trim(kind, e["object"])})
                    # The server ends a watch at its timeout; one that ends sooner was cut, and what it held back arrives with a later time.
                    if time.monotonic() - began < WATCH_S - 60:
                        raise RuntimeError("the watch ended before its timeout")
            except (OSError, RuntimeError, ValueError, KeyError, http.client.HTTPException) as err:
                # The scorer refuses a repetition with a gap, because a missed transition could hide a quota breach.
                # A stream cut inside a chunk raises an HTTPException and no OSError, and it once ended the watch without a gap.
                self.write({"t": time.time(), "kind": kind, "type": "GAP", "error": str(err)[:200]})
                time.sleep(0.5)


def main(port, ns, cq, path):
    q, core = "/apis/kueue.x-k8s.io/v1beta2", f"/api/v1/namespaces/{ns}"
    ray = f"/apis/ray.io/v1/namespaces/{ns}"
    streams = [
        ("workloads", f"{q}/namespaces/{ns}/workloads", ""),
        ("clusterqueues", f"{q}/clusterqueues", f"fieldSelector=metadata.name%3D{cq}"),
        ("rayjobs", f"{ray}/rayjobs", ""),
        ("rayclusters", f"{ray}/rayclusters", ""),
        ("pods", f"{core}/pods", ""),
        ("events", f"{core}/events", ""),
        ("jobs", f"/apis/batch/v1/namespaces/{ns}/jobs", ""),
    ]
    with open(path, "a") as out:
        rec = Recorder(f"http://127.0.0.1:{port}", out)
        threads = [threading.Thread(target=rec.follow, args=s, daemon=True) for s in streams]
        for t in threads:
            t.start()
        for t in threads:
            t.join()


if __name__ == "__main__":
    main(*sys.argv[1:5])
