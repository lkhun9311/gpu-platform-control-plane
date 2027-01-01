#!/usr/bin/env python3
"""Read what the platform keeps from its tenants out of the manifests that enforce it.

    invariants.py > invariants.json

The detector's rules on accepted requests ask whether a tenant did what these manifests forbid, so they need the same keys, fields and grants.
They are read from the files that ship and not written a second time, because a second list goes stale without anything failing.
The files are the repository's and not the cluster's: a rule that read the cluster would lose its measure together with the protection.

What this reader does not understand it refuses, because a key it left out would be a request no rule names.
"""
import glob
import json
import os
import re
import sys

import yaml

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__)))))
GROUP = "platform.lkhun9311.github.io"
LITERAL = re.compile(r"'([^']*)'")


def documents(path):
    with open(path) as f:
        return [d for d in yaml.safe_load_all(f) if d]


def policies(directory):
    out = {}
    for path in sorted(glob.glob(os.path.join(directory, "*.yaml"))):
        for d in documents(path):
            if d.get("kind") == "ValidatingAdmissionPolicy":
                out[d["metadata"]["name"]] = d["spec"]
    return out


def literals(spec, *names):
    """The quoted words of the named variables; a platform key in any other variable is refused."""
    variables = {v["name"]: LITERAL.findall(v["expression"]) for v in spec["variables"]}
    known = {w for n in names for w in variables[n]}
    left = {w for ws in variables.values() for w in ws if GROUP + "/" in w} - known
    if left:
        raise ValueError(f"no rule reads the reserved keys {sorted(left)}")
    return [variables[n] for n in names]


def only(values, what):
    if len(values) != 1:
        raise ValueError(f"expected one {what}, found {values}")
    return values[0]


def resources(spec):
    return [r for rule in spec["matchConstraints"]["resourceRules"] for r in rule["resources"]]


def reserved_metadata(found):
    own, release = found["tenant-reserved-metadata"], found["release-owned-fields"]
    key, finalizer = literals(own, "key", "finalizer")
    route, = literals(found["tenant-reserved-route"], "key")
    if resources(found["tenant-reserved-route"]) != resources(release):
        raise ValueError("the route policy and the release policy no longer hold the same resources, and one rule reads both")
    # The weight and the record of a release in steps are held by the same policy, so a change to either is watched like the release API's own record.
    label, records, steps = literals(release, "label", "records", "steps")
    label, records = only(label, "release label"), records + steps
    return {
        "job": {"resources": resources(own), "annotation": only(key, "reserved annotation"), "finalizer": only(finalizer, "reserved finalizer")},
        "release": {"resources": resources(release), "label": label, "records": records, "route": only(route, "reserved route annotation"),
                    "owner": release["matchConstraints"]["objectSelector"]["matchLabels"][label]},
    }


def claim_fields(spec):
    """The fields of a claim's spec that bind it to a volume somebody else made."""
    fields = {f for v in spec["validations"] for f in re.findall(r"has\(object\.spec\.(\w+)\)", v["expression"])}
    if len(fields) < len(spec["validations"]):
        raise ValueError(f"the claim policy has a check this reader does not understand; it found {sorted(fields)}")
    return sorted(fields)


def grants(directory):
    """{tenant: [{namespace, group, resource, verbs}]}: what each tenant's group may do, by its rendered bundle."""
    out = {}
    for path in sorted(glob.glob(os.path.join(directory, "*", "bundle.yaml"))):
        docs = documents(path)
        roles = {(d["metadata"]["namespace"], d["metadata"]["name"]): d["rules"] for d in docs if d["kind"] == "Role"}
        for b in docs:
            tenants = [s["name"].split(":", 1)[1] for s in b.get("subjects") or [] if s["kind"] == "Group" and s["name"].startswith("tenant:")]
            if not tenants:
                continue
            if b["kind"] != "RoleBinding" or b["roleRef"]["kind"] != "Role":
                raise ValueError(f"{path}: a tenant group is bound by something other than a Role of its namespace")
            ns = b["metadata"]["namespace"]
            for rule in roles[(ns, b["roleRef"]["name"])]:
                if "*" in rule["apiGroups"] + rule["resources"] + rule["verbs"] or rule.get("resourceNames"):
                    raise ValueError(f"{path}: this reader does not understand a wildcard or a named resource in a tenant's Role")
                for t in tenants:
                    out.setdefault(t, []).extend({"namespace": ns, "group": g, "resource": r, "verbs": rule["verbs"]}
                                                 for g in rule["apiGroups"] for r in rule["resources"])
    if not out:
        raise ValueError(f"{directory} binds no tenant group")
    return out


def load(repo=REPO):
    found = policies(os.path.join(repo, "config", "policy"))
    # A policy on tenant identities alone is an invariant of the boundary, so a new one needs a rule before it is left out here.
    of_tenants = {n for n, s in found.items() if any("'tenant:'" in c["expression"] for c in s.get("matchConditions") or [])}
    if of_tenants != {"tenant-reserved-metadata", "tenant-reserved-route", "tenant-claim-binding"}:
        raise ValueError(f"the policies on tenant identities are {sorted(of_tenants)}, not the three the rules were written for")
    return {"metadata": reserved_metadata(found), "claim_fields": claim_fields(found["tenant-claim-binding"]),
            "grants": grants(os.path.join(repo, "config", "tenants"))}


if __name__ == "__main__":
    json.dump(load(), sys.stdout, indent=2, sort_keys=True)
    print()
