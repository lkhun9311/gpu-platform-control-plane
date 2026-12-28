#!/usr/bin/env python3
"""Names the NetworkPolicies on stdin, a List as JSON, that isolate an engine Pod for ingress.

Removing the engine's ingress isolation takes every one of them, because any policy that selects the Pod isolates it.
A written list went stale twice when the tenant bundle gained a policy, and the removal then opened nothing.
"""
import json
import sys

ENGINE = {"app.kubernetes.io/name": "inferencedeployment"}


def selects(selector, labels):
    """Whether a label selector matches these labels, as the API server evaluates it."""
    if any(labels.get(k) != v for k, v in (selector.get("matchLabels") or {}).items()):
        return False
    for e in selector.get("matchExpressions") or []:
        has, value = e["key"] in labels, labels.get(e["key"])
        ok = {
            "In": has and value in e.get("values", []),
            "NotIn": not has or value not in e.get("values", []),
            "Exists": has,
            "DoesNotExist": not has,
        }[e["operator"]]
        if not ok:
            return False
    return True


def isolating(policies):
    names = []
    for p in policies:
        # The API server writes policyTypes, and a policy without it isolates ingress.
        types = p["spec"].get("policyTypes") or ["Ingress"]
        if "Ingress" in types and selects(p["spec"].get("podSelector") or {}, ENGINE):
            names.append(p["metadata"]["name"])
    return names


if __name__ == "__main__":
    found = isolating(json.load(sys.stdin)["items"])
    if not found:
        sys.exit("no policy isolates the engines for ingress, so there is nothing to remove")
    print(" ".join(found))
