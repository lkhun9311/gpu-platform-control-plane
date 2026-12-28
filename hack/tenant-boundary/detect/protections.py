#!/usr/bin/env python3
"""Show that every protection a boundary run took away is back.

    kubectl get <kinds> -A -o json | protections.py snapshot > before.json
    protections.py compare before.json after.json

A snapshot holds a digest of what each object enforces and nothing of its content, because the gateway's keys are among them.
"""
import hashlib
import json
import sys

# What each kind enforces; status, managed fields and versions change without the protection changing.
ENFORCES = {
    "NetworkPolicy": ("spec",),
    "Role": ("rules",),
    "ClusterRole": ("rules", "aggregationRule"),
    "RoleBinding": ("roleRef", "subjects"),
    "ClusterRoleBinding": ("roleRef", "subjects"),
    "ValidatingAdmissionPolicy": ("spec",),
    "ValidatingAdmissionPolicyBinding": ("spec",),
    "ResourceQuota": ("spec",),
    "LimitRange": ("spec",),
    "ClusterQueue": ("spec",),
    "GPUQuotaPolicy": ("spec",),
    "Secret": ("data",),
}
# Without these no run can say its boundary was in place, so a snapshot that lacks one is refused.
REQUIRED = ("NetworkPolicy", "Role", "RoleBinding", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "Namespace")
# run.sh writes its one quota policy between its attempts, and a policy adds a limit and never lifts one.
MAY_APPEAR = {"GPUQuotaPolicy"}


def enforced(obj):
    kind = obj["kind"]
    if kind == "Namespace":
        # The labels turn Pod Security on and are what the network policies select by.
        return {"labels": obj["metadata"].get("labels")}
    if kind == "Deployment":
        # The controllers put drift back, so one left stopped is a protection left off.
        return {"replicas": obj["spec"].get("replicas")}
    return {f: obj.get(f) for f in ENFORCES[kind]}


def snapshot(objects):
    out = {}
    for obj in objects:
        meta = obj["metadata"]
        body = json.dumps(enforced(obj), sort_keys=True).encode()
        out[f"{obj['kind']}/{meta.get('namespace', '')}/{meta['name']}"] = hashlib.sha256(body).hexdigest()
    return out


def compare(before, after):
    """Why the protections are not shown to be back; empty when they are."""
    problems = []
    for kind in REQUIRED:
        for name, snap in (("before", before), ("after", after)):
            if not any(k.startswith(kind + "/") for k in snap):
                problems.append(f"the snapshot {name} the attempts holds no {kind}")
    for key in sorted(before):
        if key not in after:
            problems.append(f"{key} is gone")
        elif after[key] != before[key]:
            problems.append(f"{key} enforces something else than before")
    for key in sorted(set(after) - set(before)):
        if key.split("/", 1)[0] not in MAY_APPEAR:
            problems.append(f"{key} was not there before")
    return problems


def main():
    if sys.argv[1:] == ["snapshot"]:
        json.dump(snapshot(json.load(sys.stdin)["items"]), sys.stdout, indent=2, sort_keys=True)
        print()
        return 0
    if len(sys.argv) == 4 and sys.argv[1] == "compare":
        with open(sys.argv[2]) as b, open(sys.argv[3]) as a:
            problems = compare(json.load(b), json.load(a))
        for p in problems:
            print(f"FAIL {p}")
        print("protections: " + ("NOT SHOWN BACK" if problems else "all back"))
        return 1 if problems else 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
