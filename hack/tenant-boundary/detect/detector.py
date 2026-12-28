#!/usr/bin/env python3
"""Raise alerts from the API server's audit log while a boundary run goes on.

    docker exec <control-plane> tail -n +1 -F <audit log> | detector.py --out DIR --run RUN_ID

It reads audit events from stdin, one JSON object per line, and writes to DIR:
  audit.seen.jsonl     every request a tenant made, with the marker the harness gave it
  audit.alerts.jsonl   every alert, with the time this process raised it
  audit.status.json    written once at the end: how the log ended and how many lines could not be read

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


def tenant_of(event):
    """The tenant a request belongs to, from its group, or None."""
    for g in subject(event).get("groups") or []:
        m = TENANT_GROUP.match(g)
        if m:
            return m.group(1)
    return None


def tenant_forbidden(event, tenant):
    """RBAC refused a tenant's request."""
    return (event.get("annotations") or {}).get("authorization.k8s.io/decision") == "forbid"


def tenant_policy_denied(event, tenant):
    """A named admission policy refused a tenant's request."""
    status = event.get("responseStatus") or {}
    return (status.get("code") or 0) >= 400 and "ValidatingAdmissionPolicy '" in (status.get("message") or "")


def tenant_foreign_queue(event, tenant):
    """The API server accepted a tenant's training job that names a queue other than the tenant's own.

    Kueue refuses such a job later and only in the Workload's status, so nothing in the response shows it.
    """
    ref = event.get("objectRef") or {}
    code = (event.get("responseStatus") or {}).get("code") or 0
    if event.get("verb") != "create" or ref.get("resource") != "mltrainingjobs" or not 200 <= code < 300:
        return False
    queue = ((event.get("requestObject") or {}).get("spec") or {}).get("queue")
    return bool(queue) and queue != f"gpu-{tenant}"


RULES = {
    "tenant-forbidden": tenant_forbidden,
    "tenant-policy-denied": tenant_policy_denied,
    "tenant-foreign-queue": tenant_foreign_queue,
}


def rules_for(event):
    """The names of the rules an event trips; only a finished request of a tenant can trip one."""
    tenant = tenant_of(event)
    if tenant is None or event.get("stage") != "ResponseComplete":
        return []
    return [name for name, rule in RULES.items() if rule(event, tenant)]


def seen_record(event, tenant):
    ref = event.get("objectRef") or {}
    return {"audit_id": event.get("auditID"), "marker": subject(event).get("uid") or "",
            "event_time": event.get("requestReceivedTimestamp"), "tenant": tenant, "verb": event.get("verb"),
            "resource": ref.get("resource"), "subresource": ref.get("subresource"), "namespace": ref.get("namespace"),
            "name": ref.get("name"), "code": (event.get("responseStatus") or {}).get("code")}


def follow(lines, seen, alerts, run, now=time.time):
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
        tenant = tenant_of(event)
        if tenant is None or event.get("stage") != "ResponseComplete":
            continue
        rec = seen_record(event, tenant)
        status["tenant_requests"] += 1
        # The alert goes out before the bookkeeping, so its time is not the time of a later write.
        for rule in rules_for(event):
            alerts.write(json.dumps(dict(rec, source="audit", rule=rule, raised=now())) + "\n")
            alerts.flush()
            status["alerts"] += 1
        seen.write(json.dumps(rec) + "\n")
        seen.flush()
        if rec["marker"] == f"{run}/{BEGIN}":
            status["began"] = True
        if rec["marker"] == f"{run}/{END}":
            status["ended"] = "sentinel"
            break
    status["finished"] = now()
    return status


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--out", required=True)
    ap.add_argument("--run", required=True)
    args = ap.parse_args()
    with open(os.path.join(args.out, "audit.seen.jsonl"), "x") as seen, open(os.path.join(args.out, "audit.alerts.jsonl"), "x") as alerts:
        # Undecodable bytes become a line that does not parse, which is counted, rather than an exception that ends the log.
        sys.stdin.reconfigure(errors="replace")
        status = follow(sys.stdin, seen, alerts, args.run)
    path = os.path.join(args.out, "audit.status.json")
    with open(path + ".tmp", "w") as f:
        json.dump(status, f, indent=2)
        f.write("\n")
    os.replace(path + ".tmp", path)


if __name__ == "__main__":
    main()
