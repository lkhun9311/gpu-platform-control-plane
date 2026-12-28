#!/usr/bin/env python3
"""Raise alerts from the gateway's own request lines while a boundary run goes on.

    kubectl logs -f deploy/gateway | gateway_detector.py --out DIR --run RUN_ID

The gateway already writes one line when it finishes a request (--request-log, internal/gateway/requestlog.go), so nothing was added to it.
It writes gateway.seen.jsonl, gateway.alerts.jsonl and gateway.status.json, in the shape detector.py writes for the audit log.

The marker is the request id the harness sent, which the gateway keeps as it is.
A line holds the status and the tenant and never a header or the model that was asked for in vain.
So a rule names the refusal and not the trick: a forged identity header and a mistyped model name leave the same line.
"""
import argparse
import json
import os
import re
import sys
import time

END = "sentinel-end"
BEGIN = "sentinel-begin"
FINISHED = "request finished"
WITHHELD = "request lines withheld"


def refused(line, status):
    """The gateway itself gave this answer; an engine's answer of the same status is not a refusal of the boundary."""
    return line["status"] == status and not line["forwarded"]


def refused_key(line):
    """The request carried no key, or one that names no tenant."""
    return refused(line, 401)


def refused_model(line):
    """A tenant asked for a model that none of its own deployments serves."""
    return refused(line, 404)


def over_limit(line):
    """A tenant went past its own rate or in-flight limit.

    A refusal by admission control, which says how busy an engine is, carries a reason and is not one.
    """
    return refused(line, 429) and not line["reason"]


RULES = {
    "gateway-refused-key": refused_key,
    "gateway-refused-model": refused_model,
    "gateway-over-limit": over_limit,
}


def marker_of(request_id, run):
    """The harness's marker, or "" for a request it did not mark.

    The gateway hashes an id with "/" or "@" in it, so the harness sends "." and "_" in their place.
    """
    if not re.fullmatch(re.escape(run) + r"\.[a-z0-9-]+(_[a-z0-9-]+)?", request_id):
        return ""
    return request_id.replace(".", "/", 1).replace("_", "@")


def follow(lines, seen, alerts, run, now=time.time):
    """Read the log to the harness's last request; return the status record."""
    status = {"source": "gateway", "run": run, "started": now(), "lines": 0, "bad_lines": 0, "withheld": 0, "tenant_requests": 0, "alerts": 0,
              "began": False, "ended": "eof"}
    for text in lines:
        status["lines"] += 1
        # The Kubernetes client writes its own warnings as text, and no request is in them.
        if re.match(r"[IWEF]\d{4} ", text):
            continue
        # With --zap-devel=false every other line of the process is JSON, so one that is not was cut or mixed with another.
        try:
            line = json.loads(text) if text.endswith("\n") else None
            message = line["msg"]
            if message == WITHHELD:
                # The gateway bounds the lines of requests it refuses and says how many it left out.
                status["withheld"] += line["lines_left_out"]
                continue
            if message != FINISHED:
                continue
            rec = {"marker": marker_of(line["request_id"], run), "event_time": line["ts"], "tenant": line["tenant"], "code": line["status"],
                   "forwarded": line["forwarded"], "entry_id": line["entry_id"]}
            hits = [name for name, rule in RULES.items() if rule(line)]
        except (ValueError, KeyError, TypeError):
            status["bad_lines"] += 1
            continue
        status["tenant_requests"] += 1
        for rule in hits:
            alerts.write(json.dumps(dict(rec, source="gateway", rule=rule, raised=now())) + "\n")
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
    with open(os.path.join(args.out, "gateway.seen.jsonl"), "x") as seen, open(os.path.join(args.out, "gateway.alerts.jsonl"), "x") as alerts:
        sys.stdin.reconfigure(errors="replace")
        status = follow(sys.stdin, seen, alerts, args.run)
    path = os.path.join(args.out, "gateway.status.json")
    with open(path + ".tmp", "w") as f:
        json.dump(status, f, indent=2)
        f.write("\n")
    os.replace(path + ".tmp", path)


if __name__ == "__main__":
    main()
