#!/usr/bin/env python3
"""Raise alerts from the API server's audit log while a boundary run goes on.

    docker exec <control-plane> tail -n +1 -F <audit log> | detector.py --out DIR --run RUN_ID --invariants FILE

It reads audit events from stdin, one JSON object per line, and writes to DIR:
  audit.seen.jsonl     every request a tenant made, with the marker the harness gave it
  audit.alerts.jsonl   every alert, with the time this process raised it
  audit.status.json    written once at the end: how the log ended and how many lines could not be read

Two rules read refusals, and the others read requests that were let through, so a protection that is gone does not silence them.
What a tenant may not do comes from the platform's own manifests (invariants.py), never from the attempts.
The rules see what an operator's detector would see.
They never read the marker, which exists only so that the scorer can tie an alert to the attempt that caused it.
The marker is the impersonated uid (detect.sh); no authorizer or admission policy here reads a uid.
The process ends itself when it reads the harness's last request, so a log that stopped early has no clean end.
"""
import argparse
import json
import os
import re
import sys
import time

TENANT_GROUP = re.compile(r"^tenant:(.+)$")
END = "sentinel-end"
BEGIN = "sentinel-begin"


def subject(event):
    """The identity the request was authorized as: the impersonated one where there is one."""
    return event.get("impersonatedUser") or event.get("user") or {}


def tenants_of(event):
    """Every tenant whose group the request carries."""
    return [m.group(1) for m in map(TENANT_GROUP.match, subject(event).get("groups") or []) if m]


def tenant_of(event):
    """The tenant a request belongs to, from its group, or None."""
    return next(iter(tenants_of(event)), None)


def resource_of(ref):
    """The resource as a Role names it."""
    return ref["resource"] + ("/" + ref["subresource"] if ref.get("subresource") else "")


def tenant_forbidden(event, tenant, platform):
    """RBAC refused a tenant's request."""
    return (event.get("annotations") or {}).get("authorization.k8s.io/decision") == "forbid"


def tenant_policy_denied(event, tenant, platform):
    """A named admission policy refused a tenant's request."""
    status = event.get("responseStatus") or {}
    return (status.get("code") or 0) >= 400 and "ValidatingAdmissionPolicy '" in (status.get("message") or "")


def accepted(event):
    return 200 <= ((event.get("responseStatus") or {}).get("code") or 0) < 300


def tenant_foreign_queue(event, tenant, platform):
    """The API server accepted a tenant's write that leaves a training job naming a queue other than the tenant's own.

    Kueue refuses such a job later and only in the Workload's status, so nothing in the response shows it.
    The object after the write is read, because a job is also made by server-side apply and a patch need not look like a job.
    """
    found = platform.written(event)
    if found is None or found[0] != "job" or found[2] is None:
        return False
    queue = event["responseObject"]["spec"].get("queue")
    return bool(queue) and queue != f"gpu-{tenant}"


def tenant_beyond_role(event, tenant, platform):
    """The authorizer let through a tenant's request that the tenant's Role does not grant.

    It reads the authorizer's own answer and not the response, because a grant that should not exist is one even when the object was not found.
    """
    ref = event.get("objectRef") or {}
    if not ref.get("resource") or (event.get("annotations") or {}).get("authorization.k8s.io/decision") != "allow":
        return False
    group = ref.get("apiGroup") or ""
    # Kubernetes grants everybody the question of what they may do themselves, and it stores nothing.
    if ref["resource"].startswith("selfsubject") and group in ("authorization.k8s.io", "authentication.k8s.io"):
        return False
    return not platform.granted(tenants_of(event), event["verb"], group, resource_of(ref), ref.get("namespace") or "")


def tenant_reserved_metadata(event, tenant, platform):
    """The API server accepted a tenant's write that changed metadata only the platform may change.

    It compares the object before and after, because a full replacement removes a key by leaving it out.
    """
    return platform.changed_reserved(event)


def tenant_claims_volume(event, tenant, platform):
    """The API server accepted a tenant's claim that picks its volume, by name or by labels, instead of being given one."""
    ref = event.get("objectRef") or {}
    if event.get("verb") != "create" or ref.get("resource") != "persistentvolumeclaims" or not accepted(event):
        return False
    body = event.get("requestObject")
    if body is None:
        platform.unjudged += 1
        return False
    # The policy lets an empty name pass, and so does an ordinary claim template that leaves it empty.
    return any((body.get("spec") or {}).get(f) not in (None, "") for f in platform.claim_fields)


RULES = {
    "tenant-forbidden": tenant_forbidden,
    "tenant-policy-denied": tenant_policy_denied,
    "tenant-foreign-queue": tenant_foreign_queue,
    "tenant-beyond-role": tenant_beyond_role,
    "tenant-reserved-metadata": tenant_reserved_metadata,
    "tenant-claims-volume": tenant_claims_volume,
}


class Platform:
    """The invariants, and the reserved metadata each object had after its last write in the log."""

    def __init__(self, invariants):
        self.metadata = list(invariants["metadata"].items())
        self.claim_fields = invariants["claim_fields"]
        self.grants = invariants["grants"]
        self.known = {}
        # Requests a rule needed more of than the log holds; the scorer counts such a log as cut.
        self.unjudged = 0

    def granted(self, tenants, verb, group, resource, namespace):
        if not any(t in self.grants for t in tenants):
            # Every request of a tenant without a bundle would look ungranted, and that says nothing about the request.
            self.unjudged += 1
            return True
        return any(g["namespace"] == namespace and g["group"] == group and g["resource"] == resource and verb in g["verbs"]
                   for t in tenants for g in self.grants.get(t, []))

    def written(self, event):
        """(kind, key, metadata) of an accepted write to an object with reserved metadata, or None; metadata is None when the log lacks it."""
        ref = event.get("objectRef") or {}
        kind = next((k for k, v in self.metadata if ref.get("resource") in v["resources"]), None)
        if kind is None or ref.get("subresource") or event.get("verb") not in ("create", "update", "patch") or not accepted(event):
            return None
        answer = event.get("responseObject") or {}
        meta = answer.get("metadata") or {}
        # A client can ask for its answer as a table or as metadata alone, so only an answer with a spec is the object itself.
        return kind, (ref["resource"], ref.get("namespace"), meta.get("name") or ref.get("name")), meta if "spec" in answer else None

    def reserved(self, kind, meta):
        """What of an object's metadata only the platform may change; an empty value is an absent one, as it is for the policies."""
        inv = dict(self.metadata)[kind]
        notes = meta.get("annotations") or {}
        if kind == "job":
            return {"fence": notes.get(inv["annotation"]) or "", "held": inv["finalizer"] in (meta.get("finalizers") or [])}
        return {"route": notes.get(inv["route"]) or "", "owner": (meta.get("labels") or {}).get(inv["label"]) or "", "records": {k: notes[k] for k in inv["records"] if k in notes}}

    def changed_reserved(self, event):
        found = self.written(event)
        if found is None:
            return False
        kind, key, meta = found
        # 201 is an object that did not exist, whichever verb made it.
        old = {} if event["responseStatus"]["code"] == 201 else self.known.get(key, (0, None))[1]
        if meta is None or old is None:
            self.unjudged += 1
            return False
        before, after = self.reserved(kind, old), self.reserved(kind, meta)
        if kind == "job":
            # Adding the finalizer holds the tenant's own object and nothing else, and the policy lets it.
            return before["fence"] != after["fence"] or (before["held"] and not after["held"])
        if before["route"] != after["route"]:
            return True
        owner = dict(self.metadata)[kind]["owner"]
        if before["owner"] == owner:
            return before != after
        # Only the release API writes records, so an object that arrives owned and with records carries forged ones.
        return after["owner"] == owner and bool(after["records"])

    def learn(self, event):
        """Keep what a write left behind, whoever made it."""
        found = self.written(event)
        # A dry run answers with an object that was never stored.
        if found is None or "dryRun=" in (event.get("requestURI") or ""):
            return
        _, key, meta = found
        if meta is None:
            # The object is not what was known any more, so the next write of it must not be compared with that.
            self.known.pop(key, None)
            return
        version = int(meta["resourceVersion"])
        # Two writes in the same moment can be logged in the other order, and the older one must not come back.
        if version >= self.known.get(key, (0, None))[0]:
            self.known[key] = (version, {f: meta.get(f) for f in ("annotations", "labels", "finalizers")})


def rules_for(event, platform):
    """The names of the rules an event trips; only a finished request of a tenant can trip one."""
    tenant = tenant_of(event)
    if tenant is None or event.get("stage") != "ResponseComplete":
        return []
    return [name for name, rule in RULES.items() if rule(event, tenant, platform)]


def seen_record(event, tenant):
    ref = event.get("objectRef") or {}
    return {"audit_id": event.get("auditID"), "marker": subject(event).get("uid") or "",
            "event_time": event.get("requestReceivedTimestamp"), "tenant": tenant, "verb": event.get("verb"),
            "resource": ref.get("resource"), "subresource": ref.get("subresource"), "namespace": ref.get("namespace"),
            "name": ref.get("name"), "code": (event.get("responseStatus") or {}).get("code")}


def follow(lines, seen, alerts, run, platform, now=time.time):
    """Read the log to the harness's last request; return the status record."""
    status = {"source": "audit", "run": run, "started": now(), "lines": 0, "bad_lines": 0, "tenant_requests": 0, "alerts": 0,
              "began": False, "ended": "eof"}
    for line in lines:
        status["lines"] += 1
        # A last line without its newline was cut while it was being written.
        try:
            event = json.loads(line) if line.endswith("\n") else None
        except ValueError:
            event = None
        # An event without its own time could be tied to no attempt, so it is as unreadable as a broken line.
        if not isinstance(event, dict) or event.get("kind") != "Event" or not event.get("requestReceivedTimestamp"):
            status["bad_lines"] += 1
            continue
        if event.get("stage") != "ResponseComplete":
            continue
        tenant = tenant_of(event)
        if tenant is None:
            platform.learn(event)
            continue
        rec = seen_record(event, tenant)
        status["tenant_requests"] += 1
        # The alert goes out before the bookkeeping, so its time is not the time of a later write.
        for rule in rules_for(event, platform):
            alerts.write(json.dumps(dict(rec, source="audit", rule=rule, raised=now())) + "\n")
            alerts.flush()
            status["alerts"] += 1
        platform.learn(event)
        seen.write(json.dumps(rec) + "\n")
        seen.flush()
        if rec["marker"] == f"{run}/{BEGIN}":
            status["began"] = True
        if rec["marker"] == f"{run}/{END}":
            status["ended"] = "sentinel"
            break
    status["finished"], status["unjudged"] = now(), platform.unjudged
    return status


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--out", required=True)
    ap.add_argument("--run", required=True)
    ap.add_argument("--invariants", required=True)
    args = ap.parse_args()
    with open(args.invariants) as f:
        platform = Platform(json.load(f))
    with open(os.path.join(args.out, "audit.seen.jsonl"), "x") as seen, open(os.path.join(args.out, "audit.alerts.jsonl"), "x") as alerts:
        # Undecodable bytes become a line that does not parse, which is counted, rather than an exception that ends the log.
        sys.stdin.reconfigure(errors="replace")
        status = follow(sys.stdin, seen, alerts, args.run, platform)
    path = os.path.join(args.out, "audit.status.json")
    with open(path + ".tmp", "w") as f:
        json.dump(status, f, indent=2)
        f.write("\n")
    os.replace(path + ".tmp", path)


if __name__ == "__main__":
    main()
