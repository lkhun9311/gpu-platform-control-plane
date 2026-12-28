"""Reads the released deployment, its Pods and its endpoints once a second until STOP exists.

  observe.py CONTEXT NAMESPACE NAME OUT STOP

A read that failed is written as an error and not as an empty cluster, and the scorer refuses the gap it leaves.
"""

import datetime
import http.client
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.parse

CALL_S = 10
START_S = 15
CORE, SLICES, PLATFORM = "/api/v1", "/apis/discovery.k8s.io/v1", "/apis/platform.lkhun9311.github.io/v1"


class Connection(http.client.HTTPConnection):
    """HTTP over the proxy's socket."""

    def __init__(self, path):
        super().__init__("localhost", timeout=CALL_S)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(CALL_S)
        self.sock.connect(self.path)


class Cluster:
    """One kubectl proxy and one connection for the whole cell.

    A kubectl for each read signs in again each time, and on a busy machine four of them took longer than the gap the scorer allows.
    The socket is in a directory of this user alone, because whoever reaches it reads the cluster as the runner does.
    """

    def __init__(self, context):
        self.context, self.proxy, self.conn = context, None, None
        self.dir = tempfile.mkdtemp(prefix="observe-")
        self.path = os.path.join(self.dir, "s")

    def close(self):
        if self.conn:
            self.conn.close()
        self.conn = None
        if self.proxy:
            self.proxy.kill()
            self.proxy.wait()
        self.proxy = None
        if os.path.exists(self.path):
            os.unlink(self.path)

    def remove(self):
        self.close()
        shutil.rmtree(self.dir, ignore_errors=True)

    def open(self):
        self.close()
        self.proxy = subprocess.Popen(["kubectl", "--context", self.context, "proxy", "--unix-socket", self.path, "--reject-methods=^(POST|PUT|PATCH|DELETE)$"],
                                      stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL)
        until = time.time() + START_S
        while True:
            conn = Connection(self.path)
            try:
                conn.connect()
                break
            except OSError as e:
                conn.close()
                if self.proxy.poll() is not None or time.time() > until:
                    raise RuntimeError("the proxy did not start") from e
                time.sleep(0.05)
        self.conn = conn

    def get(self, path, selector=None):
        if self.conn is None or self.proxy.poll() is not None:
            self.open()
        self.conn.request("GET", path + ("?" + urllib.parse.urlencode({"labelSelector": selector}) if selector else ""))
        answer = self.conn.getresponse()
        body = answer.read()
        if answer.status != 200:
            raise RuntimeError(f"the API server answered {answer.status}: " + body.decode(errors="replace").strip()[-200:])
        return json.loads(body)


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


def look(cluster, namespace, name):
    here = "/namespaces/" + namespace
    d = cluster.get(f"{PLATFORM}{here}/inferencedeployments/{name}")
    pods = cluster.get(f"{CORE}{here}/pods", "app.kubernetes.io/instance=" + name)["items"]
    slices = cluster.get(f"{SLICES}{here}/endpointslices", "kubernetes.io/service-name=" + name)["items"]
    behind = {(e.get("targetRef") or {}).get("uid") for s in slices for e in s.get("endpoints") or []
              if (e.get("conditions") or {}).get("ready")}
    # A replica the release step took out is no longer the deployment's, and that it still runs is what this shows.
    out = cluster.get(f"{CORE}{here}/pods", "platform.lkhun9311.github.io/taken-out-of=" + name)["items"]
    st = d.get("status", {})
    # The time after the reads, because only then is what they say known.
    return {"generation": d["metadata"]["generation"], "observed": st.get("observedGeneration", 0), "phase": st.get("phase"),
            "pods": [pod_row(p, behind) for p in pods], "out": [pod_row(p, behind) for p in out], "t": time.time()}


def main(argv):
    context, namespace, name, out, stop = argv
    cluster = Cluster(context)
    try:
        with open(out, "a", encoding="utf-8") as f:
            while not os.path.exists(stop):
                began = time.time()
                try:
                    row = look(cluster, namespace, name)
                except Exception as e:
                    row = {"t": time.time(), "error": type(e).__name__ + ": " + str(e)[:200]}
                    # A connection that failed halfway cannot carry the next read.
                    cluster.close()
                # How long the reads took, so a slow reader is told apart from a slow cluster.
                row["took"] = round(time.time() - began, 3)
                f.write(json.dumps(row) + "\n")
                f.flush()
                time.sleep(max(0.0, 1.0 - (time.time() - began)))
    finally:
        cluster.remove()
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
