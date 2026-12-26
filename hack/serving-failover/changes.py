#!/usr/bin/env python3
"""Makes the failover runner's changes to a cluster, and undoes exactly those.

Every change is written to --dir before it is made, so a run that dies in between still leaves what to undo.
There are three kinds of change.

create  Creates the objects on stdin, each labelled failover-run=<run>.
        It never applies, so an object that is already there is refused and not taken over.
        Undo deletes an object only while it carries this run's label, by a delete that names its UID, so an object
        someone else made under the same name, before or after, is left alone.
set     Sets one JSON pointer of an object that is already there, and keeps the value it found.
        The patch tests the object's UID and the value it replaces, or the object's version where there is no value to test,
        so a change made in between is refused.
        Undo puts the found value back only while the field still holds a value this run wrote.
freeze  Stops every process of a Pod's one container, through stall.py in a Pod of this run on the same node.
        Undo lets them go on, unless that container is gone, in which case nothing is left to thaw.

  changes.py --context C --dir D --run ID create TAG            < manifests
  changes.py --context C --dir D --run ID set TAG KIND NS NAME POINTER VALUE    (VALUE is JSON, or "absent")
  changes.py --context C --dir D --run ID freeze TAG NS POD STOPPER_NS STOPPER_POD
  changes.py --context C --dir D --run ID undo TAG [--wait S]    (S is how long an object may take to be gone)
  changes.py --context C --dir D --run ID tags

NS is "-" for a cluster-scoped object.
Exit 0 is done, or nothing to do; exit 1 says on stderr what was refused or could not be undone.
"""

import argparse
import json
import os
import re
import subprocess
import sys
import time

LABEL = "failover-run"
ABSENT = {"absent": True}
# The API path of every kind the runner creates; a delete that names a UID can only be sent to a raw path.
PATHS = {
    "Namespace": "/api/v1/namespaces/{name}",
    "ConfigMap": "/api/v1/namespaces/{ns}/configmaps/{name}",
    "Service": "/api/v1/namespaces/{ns}/services/{name}",
    "DaemonSet": "/apis/apps/v1/namespaces/{ns}/daemonsets/{name}",
    "ClusterRole": "/apis/rbac.authorization.k8s.io/v1/clusterroles/{name}",
    "ClusterRoleBinding": "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/{name}",
    "NodeHealth": "/apis/platform.lkhun9311.github.io/v1/nodehealths/{name}",
    "InferenceDeployment": "/apis/platform.lkhun9311.github.io/v1/namespaces/{ns}/inferencedeployments/{name}",
}
CALL_S = 45


class Refused(Exception):
    pass


def documents(text):
    """Every object in a stream of JSON documents, with Lists opened."""
    dec, out = json.JSONDecoder(), []
    text = text.strip()
    while text:
        obj, end = dec.raw_decode(text)
        out += obj["items"] if obj.get("kind") == "List" else [obj]
        text = text[end:].lstrip()
    return out


def lookup(obj, pointer):
    """The value at a JSON pointer wrapped as {"value": v}, or ABSENT."""
    for part in pointer.split("/")[1:]:
        part = part.replace("~1", "/").replace("~0", "~")
        try:
            obj = obj[int(part)] if isinstance(obj, list) else obj[part]
        except (KeyError, IndexError, ValueError, TypeError):
            return ABSENT
    return {"value": obj}


class Changes:
    def __init__(self, context, directory, run):
        self.context, self.dir, self.run = context, directory, run

    # -- kubectl ----------------------------------------------------------------------------------------------------

    def kubectl(self, *args, stdin=None):
        try:
            return subprocess.run(["kubectl", "--context", self.context, "--request-timeout=30s", *args],
                                  input=stdin or "", capture_output=True, text=True, timeout=CALL_S)
        except subprocess.TimeoutExpired:
            return subprocess.CompletedProcess(args, 124, "", f"no answer in {CALL_S} s")

    def get(self, kind, ns, name):
        """The live object, or None when it is not there; a read that failed raises, so it never reads as absence."""
        where = [] if ns == "-" else ["-n", ns]
        r = self.kubectl(*where, "get", kind, name, "--ignore-not-found", "-o", "json")
        if r.returncode != 0:
            raise Refused(f"could not read {kind} {name}: {r.stderr.strip()[:300]}")
        return json.loads(r.stdout) if r.stdout.strip() else None

    # -- the journal ------------------------------------------------------------------------------------------------

    def path(self, tag):
        if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", tag):
            raise Refused(f"{tag!r} is not a journal tag")
        return os.path.join(self.dir, "change-" + tag + ".json")

    def write(self, tag, rec):
        """On disk before the cluster is changed: a full disk stops the run here and not after the change."""
        path = self.path(tag)
        with open(os.open(path + ".tmp", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w", encoding="utf-8") as f:
            json.dump(rec, f, sort_keys=True)
            f.flush()
            os.fsync(f.fileno())
        os.replace(path + ".tmp", path)

    def read(self, tag):
        try:
            with open(self.path(tag), encoding="utf-8") as f:
                return json.load(f)
        except FileNotFoundError:
            return None

    def tags(self):
        """Newest first, the order in which changes are undone."""
        found = [n for n in os.listdir(self.dir) if n.startswith("change-") and n.endswith(".json")]
        recs = [(self.read(n[7:-5])["order"], n[7:-5]) for n in found]
        return [t for _, t in sorted(recs, reverse=True)]

    # -- making changes ---------------------------------------------------------------------------------------------

    def create(self, tag, text):
        if self.read(tag) is not None:
            raise Refused(f"{tag} is already in the journal")
        r = self.kubectl("create", "--dry-run=client", "-o", "json", "-f", "-", stdin=text)
        if r.returncode != 0:
            raise Refused(f"{tag}: the manifests were not read: {r.stderr.strip()[:300]}")
        objs = documents(r.stdout)
        if not objs:
            raise Refused(f"{tag}: no object in the manifests")
        ids = []
        for o in objs:
            if o["kind"] not in PATHS:
                raise Refused(f"{tag}: {o['kind']} cannot be undone by this tool")
            o["metadata"].setdefault("labels", {})[LABEL] = self.run
            ids.append({"kind": o["kind"], "ns": o["metadata"].get("namespace") or "-", "name": o["metadata"]["name"]})
        self.write(tag, {"what": "create", "objects": ids, "order": time.time_ns()})
        for o, i in zip(objs, ids):
            r = self.kubectl("create", "-f", "-", stdin=json.dumps(o))
            if r.returncode == 0:
                continue
            # The object can be there although the answer was lost; the label says whether this run made it.
            live = self.get(i["kind"], i["ns"], i["name"])
            if not self.mine(live):
                raise Refused(f"{tag}: {i['kind']} {i['name']} was not created: {r.stderr.strip()[:300]}")

    def mine(self, live):
        return live is not None and (live["metadata"].get("labels") or {}).get(LABEL) == self.run

    def set(self, tag, kind, ns, name, pointer, raw):
        want = ABSENT if raw == "absent" else {"value": json.loads(raw)}
        live = self.get(kind, ns, name)
        if live is None:
            raise Refused(f"{tag}: there is no {kind} {name}")
        uid, found = live["metadata"]["uid"], lookup(live, pointer)
        rec = self.read(tag)
        if rec is None:
            rec = {"what": "set", "kind": kind, "ns": ns, "name": name, "pointer": pointer, "uid": uid, "found": found,
                   "ours": [], "order": time.time_ns()}
        if [rec["kind"], rec["ns"], rec["name"], rec["pointer"], rec["uid"]] != [kind, ns, name, pointer, uid]:
            raise Refused(f"{tag}: {kind} {name} is not the object this run changed before")
        if found != rec["found"] and found not in rec["ours"]:
            raise Refused(f"{tag}: {pointer} of {kind} {name} was changed by someone else since this run set it")
        if found == want:
            return
        if want not in rec["ours"]:
            rec["ours"].append(want)
        self.write(tag, rec)
        self.patch(tag, rec, live, want)

    def patch(self, tag, rec, live, want):
        """Changes the field from what live holds to want, and never from anything else."""
        found = lookup(live, rec["pointer"])
        for _ in range(5):
            why = self.patch_once(rec, live, found, want)
            if why is None:
                return
            live = self.get(rec["kind"], rec["ns"], rec["name"])
            if live is None or live["metadata"]["uid"] != rec["uid"]:
                break
            now = lookup(live, rec["pointer"])
            if now == want:
                return
            # Something else of the object moved on, as its status does all the time; the field itself is as it was.
            if now != found or found != ABSENT:
                break
        raise Refused(f"{tag}: {rec['kind']} {rec['name']} was not patched: {why}")

    def patch_once(self, rec, live, found, want):
        ops = [{"op": "test", "path": "/metadata/uid", "value": rec["uid"]}]
        if found != ABSENT:
            ops.append({"op": "test", "path": rec["pointer"], "value": found["value"]})
        else:
            # JSON Patch cannot test that a field is absent, and add would replace one that has just appeared.
            ops.append({"op": "test", "path": "/metadata/resourceVersion", "value": live["metadata"]["resourceVersion"]})
        if want == ABSENT:
            ops.append({"op": "remove", "path": rec["pointer"]})
        else:
            path, value = rec["pointer"], want["value"]
            # The API server drops a map its last key left, so a parent that is gone is added with the value in it.
            while (up := path.rsplit("/", 1))[0] and lookup(live, up[0]) == ABSENT:
                path, value = up[0], {up[1].replace("~1", "/").replace("~0", "~"): value}
            ops.append({"op": "add", "path": path, "value": value})
        where = [] if rec["ns"] == "-" else ["-n", rec["ns"]]
        # On stdin, because a value can be a gateway key and arguments are readable by every process on this host.
        r = self.kubectl(*where, "patch", rec["kind"], rec["name"], "--type", "json", "--patch-file", "/dev/stdin",
                         stdin=json.dumps(ops))
        return None if r.returncode == 0 else r.stderr.strip()[:300]

    @staticmethod
    def container(live):
        """The running container's ID; a Pod with none, or with two, has no one engine to freeze."""
        ids = [c.get("containerID") or "" for c in (live.get("status") or {}).get("containerStatuses") or []]
        return ids[0].rsplit("/", 1)[-1] if len(ids) == 1 else ""

    def freeze(self, tag, ns, pod, stopper_ns, stopper):
        if self.read(tag) is not None:
            raise Refused(f"{tag} is already in the journal")
        live = self.get("Pod", ns, pod)
        if live is None or not self.container(live):
            raise Refused(f"{tag}: Pod {pod} has no one running container")
        rec = {"what": "freeze", "ns": ns, "name": pod, "uid": live["metadata"]["uid"], "container": self.container(live),
               "stopper": [stopper_ns, stopper], "order": time.time_ns()}
        self.write(tag, rec)
        print(self.stall("freeze", rec))

    def stall(self, verb, rec):
        r = self.kubectl("-n", rec["stopper"][0], "exec", rec["stopper"][1], "--", "python3", "/scripts/stall.py", verb, rec["container"])
        if r.returncode != 0:
            raise Refused(f"{verb} of Pod {rec['name']} did not finish: {(r.stdout + r.stderr).strip()[:300]}")
        return r.stdout.strip()

    # -- undoing them -----------------------------------------------------------------------------------------------

    def undo(self, tag, wait_s):
        rec = self.read(tag)
        if rec is None:
            return
        if rec["what"] == "create":
            left = []
            for i in reversed(rec["objects"]):
                try:
                    self.remove(i, wait_s)
                except Refused as e:
                    left.append(str(e))
            if left:
                raise Refused(f"{tag}: " + "; ".join(left))
        elif rec["what"] == "freeze":
            live = self.get("Pod", rec["ns"], rec["name"])
            # A container the kubelet restarted, like a Pod that was replaced, is not the one that was frozen.
            if live is not None and live["metadata"]["uid"] == rec["uid"] and self.container(live) == rec["container"]:
                try:
                    self.stall("thaw", rec)
                except Refused:
                    # The container can end between the read and the signal, and then there is nothing left to thaw.
                    live = self.get("Pod", rec["ns"], rec["name"])
                    if live is not None and live["metadata"]["uid"] == rec["uid"] and self.container(live) == rec["container"]:
                        raise
        else:
            live = self.get(rec["kind"], rec["ns"], rec["name"])
            if live is None or live["metadata"]["uid"] != rec["uid"]:
                print(f"{tag}: {rec['kind']} {rec['name']} is no longer the object this run changed; left alone",
                      file=sys.stderr)
            else:
                now = lookup(live, rec["pointer"])
                if now != rec["found"]:
                    if now not in rec["ours"]:
                        raise Refused(f"{tag}: {rec['kind']} {rec['name']} was changed by someone else since; left as it is")
                    self.patch(tag, rec, live, rec["found"])
        # Gone once undone: what is left in the directory is what is left in the cluster, and a key does not stay on disk.
        os.remove(self.path(tag))

    def remove(self, i, wait_s):
        what = f"{i['kind']} {i['name']}"
        live = self.get(i["kind"], i["ns"], i["name"])
        if live is None:
            return
        if not self.mine(live):
            print(f"{what} was not made by this run; left alone", file=sys.stderr)
            return
        uid = live["metadata"]["uid"]
        if not live["metadata"].get("deletionTimestamp"):
            # The engine is gone only when its Pods are, because its card and its quota are what comes back next.
            # Anything else goes at once, so a delete that is still pending is one that something holds back.
            opts = {"kind": "DeleteOptions", "apiVersion": "v1", "preconditions": {"uid": uid},
                    "propagationPolicy": "Foreground" if i["kind"] == "InferenceDeployment" else "Background"}
            path = PATHS[i["kind"]].format(ns=i["ns"], name=i["name"])
            r = self.kubectl("delete", "--raw", path, "-f", "-", stdin=json.dumps(opts))
            if r.returncode != 0:
                live = self.get(i["kind"], i["ns"], i["name"])
                if live is not None and live["metadata"]["uid"] == uid and not live["metadata"].get("deletionTimestamp"):
                    raise Refused(f"{what} was not deleted: {r.stderr.strip()[:300]}")
        end = time.monotonic() + wait_s
        while True:
            live = self.get(i["kind"], i["ns"], i["name"])
            if live is None or live["metadata"]["uid"] != uid:
                return
            if time.monotonic() >= end:
                raise Refused(f"{what} is still there {wait_s:g} s after its delete")
            time.sleep(1)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--context", required=True)
    ap.add_argument("--dir", required=True)
    ap.add_argument("--run", required=True)
    sub = ap.add_subparsers(dest="verb", required=True)
    sub.add_parser("create").add_argument("tag")
    p = sub.add_parser("set")
    for a in ("tag", "kind", "ns", "name", "pointer", "value"):
        p.add_argument(a)
    p = sub.add_parser("freeze")
    for x in ("tag", "ns", "pod", "stopper_ns", "stopper"):
        p.add_argument(x)
    p = sub.add_parser("undo")
    p.add_argument("tag")
    p.add_argument("--wait", type=float, default=15)
    sub.add_parser("tags")
    a = ap.parse_args()
    c = Changes(a.context, a.dir, a.run)
    try:
        if a.verb == "create":
            c.create(a.tag, sys.stdin.read())
        elif a.verb == "set":
            c.set(a.tag, a.kind, a.ns, a.name, a.pointer, a.value)
        elif a.verb == "freeze":
            c.freeze(a.tag, a.ns, a.pod, a.stopper_ns, a.stopper)
        elif a.verb == "undo":
            c.undo(a.tag, a.wait)
        else:
            print("\n".join(c.tags()))
    except (Refused, OSError, ValueError, KeyError) as e:
        print(f"changes.py {a.verb}: {type(e).__name__ + ': ' if not isinstance(e, Refused) else ''}{e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
