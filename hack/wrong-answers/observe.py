"""Reads the released deployment, its Pods and its endpoints once a second until STOP exists.

  observe.py CONTEXT NAMESPACE NAME OUT STOP

A read that failed is written as an error and not as an empty cluster, and the scorer refuses the gap it leaves.
"""

import datetime
import json
import os
import subprocess
import sys
import time

CALL_S = 10


def get(context, namespace, *what):
    out = subprocess.run(["kubectl", "--context", context, "-n", namespace, f"--request-timeout={CALL_S}s", "get", *what, "-o", "json"],
                         capture_output=True, text=True, timeout=CALL_S + 5, check=False)
    if out.returncode != 0:
        raise RuntimeError(out.stderr.strip()[-200:] or f"kubectl exited {out.returncode}")
    return json.loads(out.stdout)


def deleted_at(meta):
    """When the deletion was asked for: Kubernetes writes when it is due, which is later by the grace period, and in whole seconds."""
    if "deletionTimestamp" not in meta:
        return None
    due = datetime.datetime.fromisoformat(meta["deletionTimestamp"].replace("Z", "+00:00"))
    return due.timestamp() - (meta.get("deletionGracePeriodSeconds") or 0)


def pod_row(p, behind):
    st = p.get("status", {})
    ran = [s for c in st.get("containerStatuses", []) for s in (c.get("state", {}), c.get("lastState", {}))]
    return {"name": p["metadata"]["name"], "uid": p["metadata"]["uid"], "deleting": "deletionTimestamp" in p["metadata"], "deleted_at": deleted_at(p["metadata"]),
            "ready": any(c["type"] == "Ready" and c["status"] == "True" for c in st.get("conditions", [])),
            "restarts": sum(c.get("restartCount", 0) for c in st.get("containerStatuses", [])),
            "failed": any(s.get("terminated", {}).get("exitCode", 0) != 0 for s in ran),
            "behind": p["metadata"]["uid"] in behind}


def look(context, namespace, name):
    d = get(context, namespace, "inferencedeployment", name)
    pods = get(context, namespace, "pods", "-l", "app.kubernetes.io/instance=" + name)["items"]
    slices = get(context, namespace, "endpointslices", "-l", "kubernetes.io/service-name=" + name)["items"]
    behind = {(e.get("targetRef") or {}).get("uid") for s in slices for e in s.get("endpoints") or []
              if (e.get("conditions") or {}).get("ready")}
    # A replica the release step took out is no longer the deployment's, and that it still runs is what this shows.
    out = get(context, namespace, "pods", "-l", "platform.lkhun9311.github.io/taken-out-of=" + name)["items"]
    st = d.get("status", {})
    # The time after the reads, because only then is what they say known.
    return {"generation": d["metadata"]["generation"], "observed": st.get("observedGeneration", 0), "phase": st.get("phase"),
            "pods": [pod_row(p, behind) for p in pods], "out": [pod_row(p, behind) for p in out], "t": time.time()}


def main(argv):
    context, namespace, name, out, stop = argv
    with open(out, "a", encoding="utf-8") as f:
        while not os.path.exists(stop):
            began = time.time()
            try:
                row = look(context, namespace, name)
            except Exception as e:
                row = {"t": time.time(), "error": type(e).__name__ + ": " + str(e)[:200]}
            f.write(json.dumps(row) + "\n")
            f.flush()
            time.sleep(max(0.0, 1.0 - (time.time() - began)))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
