#!/usr/bin/env python3
"""The model release pipeline's steps, one subcommand each, so a shell driver or a CI job can run them in order.

    release.py verify-ref REF...
    release.py make-ref --name N --revision R --storage-uri URI --artifact-root DIR --out REF
    release.py render --ref REF --role stable|canary --base NAME --namespace NS --image IMG [--out FILE]
    release.py scrape --url METRICS_URL --out FILE
    release.py load --url CHAT_URL --diag-base GATEWAY_URL --key KEY --model M --run-id ID --requests N
                    --concurrency C --rows FILE --window FILE
    release.py guard --url CHAT_URL --key KEY --model M --run-id ID --concurrency C --stop-file F --max-s S
                     --rows FILE
    release.py settle --url CHAT_URL --key KEY --model M --run-id ID --backends NS/A,NS/B [--max-s S]
    release.py guard-check --rows FILE --stable-backend NS/NAME
    release.py decide --rows F --window F --before F --after F --stable-ref REF --canary-ref REF
                      --stable-backend NS/NAME --canary-backend NS/NAME --tenant T --out RECORD
    release.py recheck --record RECORD --rows F --window F --before F --after F

decide exits 0 whenever it wrote a record, whatever the verdict; the verdict is the record's, so a caller reads it
rather than an exit code that a crash could also produce.
Exit 2 is a usage or input error; exit 1 is a check that failed (verify-ref, settle, guard-check, recheck).
"""

import argparse
import hashlib
import json
import os
import sys
import time
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import gate  # noqa: E402
import loadgen  # noqa: E402
import modelref  # noqa: E402
import render  # noqa: E402

REPO = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
# The fields of a record the gate computes; recheck compares exactly these, and ignores what a driver appended.
GATE_FIELDS = ("schema", "verdict", "reasons", "decidedAt", "window", "tenant", "model", "thresholds", "rowCount",
               "arms", "metrics")


def sha256_path(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def read_json(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def write_json(path, obj):
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(obj, f, indent=2, sort_keys=True)
        f.write("\n")
    os.replace(tmp, path)


def rel(path):
    return os.path.relpath(os.path.abspath(path), REPO)


def cmd_verify_ref(a):
    bad = False
    for path in a.refs:
        try:
            ref = modelref.load(path)
        except modelref.RefError as e:
            print(f"FAIL {e}")
            bad = True
            continue
        problems = modelref.verify(ref, REPO)
        for p in problems:
            print(f"FAIL {path}: {p}")
        if problems:
            bad = True
        else:
            print(f"ok {path}: {ref['name']}@{ref['revision']} {ref['manifestSha256']}")
    return 1 if bad else 0


def cmd_make_ref(a):
    ref = modelref.make(a.name, a.revision, a.storage_uri, a.artifact_root, REPO)
    write_json(a.out, ref)
    print(a.out)
    return 0


def cmd_render(a):
    ref = modelref.load(a.ref)
    obj = render.render(ref, a.role, a.base, a.namespace, a.image, rel(a.ref))
    header = [f"{a.role} arm for {ref['name']}@{ref['revision']}, rendered by hack/model-release/release.py render.",
              "Edit the model reference, not this file."] if a.role == "stable" else None
    text = render.document(obj, header)
    if a.out:
        with open(a.out, "w", encoding="utf-8") as f:
            f.write(text)
    else:
        sys.stdout.write(text)
    return 0


def cmd_scrape(a):
    try:
        with urllib.request.urlopen(a.url, timeout=a.timeout_s) as resp:
            text = resp.read().decode()
            status = resp.status
    except OSError as e:
        print(f"scrape {a.url}: {e}", file=sys.stderr)
        return 2
    # The time is taken after the body is read, which is later than the counters were, so the bracketing check
    # in the gate can only be stricter for the before scrape than the truth.
    write_json(a.out, {"at": time.time(), "url": a.url, "status": status, "text": text})
    return 0


def cmd_load(a):
    rows = loadgen.window(a.url, a.key, a.model, a.run_id, a.requests, a.concurrency, a.timeout_s, a.diag_base,
                          a.rows, a.window)
    print(json.dumps({"rows": len(rows), "statuses": sorted({str(r["status"]) for r in rows})}))
    return 0


def cmd_settle(a):
    want = [b for b in a.backends.split(",") if b]
    seen = loadgen.settle(a.url, a.key, a.model, want, a.run_id, a.timeout_s, a.max_s)
    print(json.dumps({"want": want, "seen": sorted(seen)}))
    return 0 if set(want) <= seen else 1


def cmd_guard(a):
    rows, timed_out = loadgen.guard(a.url, a.key, a.model, a.run_id, a.concurrency, a.timeout_s, a.stop_file,
                                    a.max_s, a.rows, a.pause_s)
    print(json.dumps({"rows": len(rows), "stoppedByDeadline": timed_out}))
    return 0


def guard_summary(rows, stable_backend):
    """Counts the guard's failures by where the gateway routed them; only the stable backend's must be zero."""
    out = {"rows": len(rows), "failures": 0, "stableRows": 0, "stableFailures": 0, "otherRoutedFailures": 0,
           "unroutedFailures": 0, "failedIds": []}
    for r in rows:
        failed = r.get("status") != 200 or not r.get("done") or r.get("error") is not None
        if r.get("backendHeader") == stable_backend:
            out["stableRows"] += 1
        if not failed:
            continue
        out["failures"] += 1
        out["failedIds"].append(r.get("id"))
        if r.get("backendHeader") == stable_backend:
            out["stableFailures"] += 1
        elif r.get("backendHeader"):
            out["otherRoutedFailures"] += 1
        else:
            out["unroutedFailures"] += 1
    out["failedIds"] = out["failedIds"][:20]
    return out


def cmd_guard_check(a):
    s = guard_summary(loadgen.read_rows(a.rows), a.stable_backend)
    print(json.dumps(s, sort_keys=True))
    # A guard that never reached the stable backend checked nothing about it.
    return 0 if s["stableRows"] > 0 and s["stableFailures"] == 0 else 1


def _inputs(a):
    return {
        "rows": loadgen.read_rows(a.rows),
        "window": read_json(a.window),
        "before": read_json(a.before) if os.path.exists(a.before) else None,
        "after": read_json(a.after) if os.path.exists(a.after) else None,
    }


def _file_ref(path):
    return {"path": os.path.basename(path), "sha256": sha256_path(path)} if os.path.exists(path) else None


def cmd_decide(a):
    stable_ref, canary_ref = modelref.load(a.stable_ref), modelref.load(a.canary_ref)
    inp = _inputs(a)
    thresholds = json.loads(a.thresholds) if a.thresholds else None
    record = gate.decide(inp["rows"], inp["window"], inp["before"], inp["after"], a.stable_backend, a.canary_backend,
                         a.tenant, stable_ref["name"], a.now if a.now is not None else time.time(), thresholds)
    if canary_ref["name"] != stable_ref["name"]:
        # Different served names would never share a route, so the split the gate judged could not have happened.
        record["verdict"] = "refused"
        record["reasons"].append({"code": "model-name-differs",
                                  "detail": f"stable serves {stable_ref['name']}, canary {canary_ref['name']}"})
    record["inputs"] = {
        "rows": _file_ref(a.rows), "window": _file_ref(a.window), "before": _file_ref(a.before),
        "after": _file_ref(a.after),
        "stableBackend": a.stable_backend, "canaryBackend": a.canary_backend,
        "refs": {"stable": modelref.identity(stable_ref, rel(a.stable_ref)),
                 "canary": modelref.identity(canary_ref, rel(a.canary_ref))},
    }
    write_json(a.out, record)
    print(json.dumps({"verdict": record["verdict"], "reasons": [r["code"] for r in record["reasons"]]}))
    return 0


def cmd_recheck(a):
    record = read_json(a.record)
    inputs = record.get("inputs") or {}
    problems = []
    for key in ("rows", "window", "before", "after"):
        want = inputs.get(key)
        path = getattr(a, key)
        got = _file_ref(path)
        if (want or {}).get("sha256") != (got or {}).get("sha256"):
            problems.append(f"{key}: {path} has sha256 {(got or {}).get('sha256')}, the record names "
                            f"{(want or {}).get('sha256')}")
    inp = _inputs(a)
    again = gate.decide(inp["rows"], inp["window"], inp["before"], inp["after"], inputs.get("stableBackend"),
                        inputs.get("canaryBackend"), record.get("tenant"), record.get("model"),
                        record.get("decidedAt"), record.get("thresholds"))
    refs = inputs.get("refs") or {}
    if (refs.get("stable") or {}).get("name") != (refs.get("canary") or {}).get("name"):
        again["verdict"] = "refused"
        again["reasons"].append({"code": "model-name-differs",
                                 "detail": f"stable serves {refs.get('stable', {}).get('name')}, "
                                           f"canary {refs.get('canary', {}).get('name')}"})
    # A JSON round trip, so a tuple in one and a list in the other cannot read as a difference.
    fresh = json.loads(json.dumps({k: again.get(k) for k in GATE_FIELDS}))
    for k in GATE_FIELDS:
        if record.get(k) != fresh.get(k):
            problems.append(f"{k}: the record has {json.dumps(record.get(k))[:200]}, recomputed "
                            f"{json.dumps(fresh.get(k))[:200]}")
    for p in problems:
        print(f"FAIL {p}")
    if not problems:
        print(f"ok: recomputed verdict {fresh['verdict']} matches the record")
    return 1 if problems else 0


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)

    s = sub.add_parser("verify-ref")
    s.add_argument("refs", nargs="+")
    s.set_defaults(fn=cmd_verify_ref)

    s = sub.add_parser("make-ref")
    for flag in ("--name", "--revision", "--storage-uri", "--artifact-root", "--out"):
        s.add_argument(flag, required=True)
    s.set_defaults(fn=cmd_make_ref)

    s = sub.add_parser("render")
    s.add_argument("--ref", required=True)
    s.add_argument("--role", required=True, choices=("stable", "canary"))
    s.add_argument("--base", required=True)
    s.add_argument("--namespace", required=True)
    s.add_argument("--image", required=True)
    s.add_argument("--out")
    s.set_defaults(fn=cmd_render)

    s = sub.add_parser("scrape")
    s.add_argument("--url", required=True)
    s.add_argument("--out", required=True)
    s.add_argument("--timeout-s", type=float, default=10.0)
    s.set_defaults(fn=cmd_scrape)

    s = sub.add_parser("load")
    for flag in ("--url", "--diag-base", "--key", "--model", "--run-id", "--rows", "--window"):
        s.add_argument(flag, required=True)
    s.add_argument("--requests", type=int, required=True)
    s.add_argument("--concurrency", type=int, default=4)
    s.add_argument("--timeout-s", type=float, default=30.0)
    s.set_defaults(fn=cmd_load)

    s = sub.add_parser("guard")
    for flag in ("--url", "--key", "--model", "--run-id", "--stop-file", "--rows"):
        s.add_argument(flag, required=True)
    s.add_argument("--concurrency", type=int, default=2)
    s.add_argument("--max-s", type=float, required=True)
    s.add_argument("--timeout-s", type=float, default=30.0)
    s.add_argument("--pause-s", type=float, default=0.1)
    s.set_defaults(fn=cmd_guard)

    s = sub.add_parser("settle")
    for flag in ("--url", "--key", "--model", "--run-id", "--backends"):
        s.add_argument(flag, required=True)
    s.add_argument("--max-s", type=float, default=60.0)
    s.add_argument("--timeout-s", type=float, default=30.0)
    s.set_defaults(fn=cmd_settle)

    s = sub.add_parser("guard-check")
    s.add_argument("--rows", required=True)
    s.add_argument("--stable-backend", required=True)
    s.set_defaults(fn=cmd_guard_check)

    for name, fn in (("decide", cmd_decide), ("recheck", cmd_recheck)):
        s = sub.add_parser(name)
        for flag in ("--rows", "--window", "--before", "--after"):
            s.add_argument(flag, required=True)
        if name == "decide":
            for flag in ("--stable-ref", "--canary-ref", "--stable-backend", "--canary-backend", "--tenant", "--out"):
                s.add_argument(flag, required=True)
            s.add_argument("--thresholds", help="JSON object of threshold overrides")
            s.add_argument("--now", type=float, help="decision time, for tests; default the wall clock")
        else:
            s.add_argument("--record", required=True)
        s.set_defaults(fn=fn)

    a = p.parse_args(argv)
    try:
        return a.fn(a)
    except (modelref.RefError, ValueError, OSError) as e:
        print(f"{a.cmd}: {e}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
