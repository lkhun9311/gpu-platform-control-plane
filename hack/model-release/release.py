#!/usr/bin/env python3
"""The model release pipeline's steps, one subcommand each, so a shell driver or a CI job can run them in order.

    release.py verify-ref [--root DIR] REF...
    release.py snapshot-artifacts --to DIR REF...
    release.py make-ref --name N --revision R --storage-uri URI --artifact-root DIR --out REF
    release.py render --ref REF --role stable|canary --base NAME --namespace NS --image IMG [--out FILE]
    release.py scrape --url METRICS_URL --out FILE
    release.py load --url CHAT_URL --diag-base GATEWAY_URL --key KEY --model M --run-id ID --requests N
                    --concurrency C --rows FILE --window FILE
    release.py guard --url CHAT_URL --key KEY --model M --run-id ID --concurrency C --stop-file F --max-s S
                     --rows FILE
    release.py settle --url CHAT_URL --key KEY --model M --run-id ID --backends NS/A,NS/B [--max-s S]
    release.py guard-check --rows FILE --stable-backend NS/NAME --action-start T --action-end T
                           --metrics-before F --metrics-after F --tenant T --model M [--max-stable-gap-ms MS]
    release.py baseline-check --ref REF --live IDF_JSON --deployment DEP_JSON --pods PODS_JSON
    release.py action --record RECORD --rows F --window F --before F --after F
    release.py rollout-check --dep-before F --dep-after F --pods-before F --pods-after F --model M --uri URI
    release.py decide --rows F --window F --before F --after F --stable-ref REF --canary-ref REF
                      --stable-backend NS/NAME --canary-backend NS/NAME --tenant T --out RECORD
                      [--artifacts-root DIR]
    release.py recheck --record RECORD --rows F --window F --before F --after F

decide exits 0 whenever it wrote a record, whatever the verdict; the verdict is the record's, so a caller reads it
rather than an exit code that a crash could also produce.
action prints promote only for a promote record that rechecks, and remove-canary for everything else.
Exit 2 is a usage or input error; exit 1 is a check that failed (verify-ref, snapshot-artifacts, settle, guard,
guard-check, recheck, rollout-check, baseline-check).
decide exits 2 without a record when a reference no longer matches its files under --artifacts-root.
"""

import argparse
import csv
import hashlib
import json
import os
import re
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
        problems = modelref.verify(ref, a.root)
        for p in problems:
            print(f"FAIL {path}: {p}")
        if problems:
            bad = True
        else:
            print(f"ok {path}: {ref['name']}@{ref['revision']} {ref['manifestSha256']}")
    return 1 if bad else 0


def cmd_snapshot_artifacts(a):
    """Copies each reference's listed files under --to and verifies the copy, so later steps read a fixed copy.

    The artifacts of the committed references total under a kilobyte, so a copy costs less than hashing them again
    before every use, and it removes the window between a check and a use instead of narrowing it.
    """
    bad = False
    for path in a.refs:
        ref = modelref.load(path)
        problems = modelref.verify(ref, REPO) or modelref.snapshot(ref, REPO, a.to)
        for p in problems:
            print(f"FAIL {path}: {p}")
        bad = bad or bool(problems)
        if not problems:
            print(f"ok {path}: {len(ref['files'])} files copied and verified under the snapshot")
    return 1 if bad else 0


def cmd_make_ref(a):
    ref = modelref.make(a.name, a.revision, a.storage_uri, a.artifact_root, REPO)
    write_json(a.out, ref)
    print(a.out)
    return 0


def cmd_render(a):
    ref = modelref.load(a.ref)
    # A snapshot is rendered under the repository path it was taken from, so the annotation names the reviewed file.
    obj = render.render(ref, a.role, a.base, a.namespace, a.image, a.ref_source or rel(a.ref))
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
                          a.rows, a.window, loadgen.load_payload(a.prompt_file, a.max_tokens))
    print(json.dumps({"rows": len(rows), "statuses": sorted({str(r["status"]) for r in rows})}))
    return 0


def cmd_settle(a):
    want = [b for b in a.backends.split(",") if b]
    seen = loadgen.settle(a.url, a.key, a.model, want, a.run_id, a.timeout_s, a.max_s,
                          loadgen.load_payload(a.prompt_file, a.max_tokens))
    print(json.dumps({"want": want, "seen": sorted(seen)}))
    return 0 if set(want) <= seen else 1


def cmd_guard(a):
    rows, timed_out = loadgen.guard(a.url, a.key, a.model, a.run_id, a.concurrency, a.timeout_s, a.stop_file,
                                    a.max_s, a.rows, a.pause_s, loadgen.load_payload(a.prompt_file, a.max_tokens))
    print(json.dumps({"rows": len(rows), "stoppedByDeadline": timed_out}))
    # A guard that ran out of time stopped sending before the action ended, so it cannot vouch for the end.
    return 1 if timed_out else 0


# GUARD_MAX_STABLE_GAP_MS is a registered setting, not a measurement: the longest stretch of an action in which no
# successful stable request may be sent.
# It follows from how the guard sends.
# Two workers each send, wait for the whole answer, then pause 0.1 s, and the gateway splits them one in two.
# So when nothing fails, the stable gap is at most one worker cycle on the other arm: the pause plus its slowest
# healthy answer.
# The slowest arm a scenario serves healthy is the r3 canary, configured with a 2,500 ms first token, which makes that
# cycle 2.6 s.
# The setting is about twice that, so a slow healthy arm passes and a stable request held to the gateway's 30 s
# timeout does not.
GUARD_MAX_STABLE_GAP_MS = 5000.0


def max_stable_gap_ms(rows, stable_backend, action_start, action_end):
    """The longest time, over the action, between the sends of consecutive successful stable requests.

    The series starts at the last success sent at or before the action's start and ends at the first sent at or after
    its end, so a gap that straddles either edge is counted whole.
    Without a success after the end it ends at the last moment the guard saw anything, so a guard that went blind
    reports the time it was blind rather than nothing.
    None when there is no action to measure.
    """
    if action_start is None or action_end is None:
        return None
    ok = sorted(r["sent"] for r in rows
                if r.get("backendHeader") == stable_backend and r.get("status") == 200 and r.get("done")
                and r.get("error") is None and isinstance(r.get("sent"), (int, float)))
    before = [t for t in ok if t <= action_start]
    after = [t for t in ok if t >= action_end]
    seen = [r["ended"] for r in rows if isinstance(r.get("ended"), (int, float))]
    points = [before[-1] if before else action_start]
    points += [t for t in ok if action_start < t < action_end]
    points.append(after[0] if after else max(seen + [action_end]))
    return round(max(b - a for a, b in zip(points, points[1:])) * 1000, 1)


def guard_summary(rows, stable_backend, action_start=None, action_end=None, max_gap_ms=GUARD_MAX_STABLE_GAP_MS):
    """Counts the guard's failures by where the gateway routed them; only the stable backend's must be zero.

    covered says the stable backend answered a request sent at or before the action started and one sent at or after
    it ended, so the rows span the action rather than some earlier stretch of the run.
    """
    out = {"rows": len(rows), "failures": 0, "stableRows": 0, "stableFailures": 0, "otherRoutedFailures": 0,
           "unroutedFailures": 0, "failedIds": [], "actionStart": action_start, "actionEnd": action_end,
           "stableOkAtOrBeforeStart": 0, "stableOkAtOrAfterEnd": 0}
    for r in rows:
        failed = r.get("status") != 200 or not r.get("done") or r.get("error") is not None
        if r.get("backendHeader") == stable_backend:
            out["stableRows"] += 1
            sent = r.get("sent")
            if not failed and isinstance(sent, (int, float)):
                if action_start is not None and sent <= action_start:
                    out["stableOkAtOrBeforeStart"] += 1
                if action_end is not None and sent >= action_end:
                    out["stableOkAtOrAfterEnd"] += 1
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
    out["covered"] = out["stableOkAtOrBeforeStart"] > 0 and out["stableOkAtOrAfterEnd"] > 0
    # Coverage looks only at the two edges, so a stable backend silent for most of the action could still pass it.
    out["maxStableGapMs"] = max_stable_gap_ms(rows, stable_backend, action_start, action_end)
    out["maxStableGapSettingMs"] = max_gap_ms
    out["gapWithinSetting"] = out["maxStableGapMs"] is not None and out["maxStableGapMs"] <= max_gap_ms
    return out


def guard_attribution(rows, before, after, tenant, model):
    """Whether every guard row was answered by the backend its X-Routing-Backend header names.

    The header names the backend the gateway chose first, and a request whose connection to it was refused falls back
    to another backend under the same header.
    So during a rollout a canary answer can carry the stable backend's name and be counted as a stable success.
    The gateway gives no per-request sign of a fallback: not in a response header, not in its diagnostics entry, and
    its log line for the failed attempt carries no request id.
    What it does give is backend_fallbacks_total, so the guard is bracketed by two scrapes, and attribution is exact
    only when no fallback happened between them; one fallback makes every row's attribution ambiguous.
    """
    out = {"fallbacksDuringGuard": None, "attribution": "unknown", "attributionDetail": None}
    sums = []
    for label, scrape in (("before", before), ("after", after)):
        summary, _, problem = gate._scrape_summary(scrape, tenant, model)
        if problem:
            out["attributionDetail"] = f"the {label} scrape {problem}"
            return out
        sums.append(summary)
    b, a = sums
    sent = [r["sent"] for r in rows if isinstance(r.get("sent"), (int, float))]
    ended = [r["ended"] for r in rows if isinstance(r.get("ended"), (int, float))]
    if not sent or b["at"] > min(sent) or a["at"] < max(ended):
        out["attributionDetail"] = "the scrapes do not bracket the guard's requests"
        return out
    requests = (a["requestsTotal"] or 0) - (b["requestsTotal"] or 0)
    fallbacks = (a["fallbacksTotal"] or 0) - (b["fallbacksTotal"] or 0)
    # The gateway counted fewer requests than the guard sent only if it restarted, which also resets the fallbacks.
    if requests < len(rows) or fallbacks < 0:
        out["attributionDetail"] = (f"the gateway counted {requests:g} requests for {len(rows)} guard rows, so a "
                                    f"counter was reset")
        return out
    out["fallbacksDuringGuard"] = fallbacks
    out["attribution"] = "exact" if fallbacks == 0 else "ambiguous"
    if fallbacks:
        out["attributionDetail"] = f"{fallbacks:g} requests were answered by a backend other than the one routed to"
    return out


def cmd_guard_check(a):
    if not a.action_end > a.action_start:
        raise ValueError(f"the action must end after it starts, got {a.action_start} and {a.action_end}")
    rows = loadgen.read_rows(a.rows)
    s = guard_summary(rows, a.stable_backend, a.action_start, a.action_end, a.max_stable_gap_ms)
    # A scrape that failed leaves its file absent, which reads as unknown attribution rather than a crash.
    scrapes = [read_json(p) if os.path.exists(p) else None for p in (a.metrics_before, a.metrics_after)]
    s.update(guard_attribution(rows, scrapes[0], scrapes[1], a.tenant, a.model))
    s["rule"] = a.rule
    s["passed"] = guard_passed(s, a.rule)
    print(json.dumps(s, sort_keys=True))
    return 0 if s["passed"] else 1


GUARD_RULES = ("stable-continuous", "cohost-recreate")


def guard_passed(s, rule):
    """Whether a guard summary passes the named rule.

    stable-continuous is the stub release's: the stable backend itself answers throughout.
    Stable rows from before the action alone would pass a guard that stopped sending once the action began.
    A stable success the stable backend may not have served is not one, so attribution must be exact as well.
    A failure the gateway answered without naming a backend may have been meant for stable, so it fails the guard.

    cohost-recreate is for two engines on one card, where no third device exists for a surge, so the stable engine
    restarts in place (Recreate) and the canary, already running the candidate, answers what was routed to the stable.
    So fallbacks are expected and the stable's gap is the restart, and neither is judged; what is judged is that no
    request failed on any backend and that the stable answered before the action and again after it.
    The scrapes must still be readable, because the fallback count is what says how much the canary absorbed.
    """
    if rule == "stable-continuous":
        return bool(s["covered"] and s["stableFailures"] == 0 and s["unroutedFailures"] == 0
                    and s["gapWithinSetting"] and s["attribution"] == "exact")
    if rule == "cohost-recreate":
        return bool(s["covered"] and s["failures"] == 0 and s["attribution"] in ("exact", "ambiguous"))
    raise ValueError(f"unknown guard rule {rule!r}")


GITOPS_SUBJECTS = {
    "prefix": [r"^chore: seed the platform config", r"^chore: pin operator and gateway images to digest"],
    # On EKS the seed already carries the digests ci.yml pinned on main, so the cell's own first change is the
    # gateway's diagnostics flag, and its stable is a commit like every later step.
    "eks-prefix": [r"^chore: seed the platform config", r"^chore: configure the platform for the release cell$",
                   r"^feat: serve \S+ as stable$"],
    "promote": [r"^feat: serve \S+ as the canary$", r"^feat: promote \S+ to stable$", r"^chore: remove the canary"],
    "reset": [r"^chore: reset stable to \S+$"],
    "rollback": [r"^feat: serve \S+ as the canary$", r'^Revert "feat: serve \S+ as the canary"$'],
}
# The EKS cell alternates three promotions, each followed by a reset to the old stable, with three roll-backs.
GITOPS_MODES = {"rehearse": ["prefix", "promote", "rollback"], "release": ["prefix", "promote"],
                "eks-cohost": ["eks-prefix"] + ["promote", "reset", "rollback"] * 3}


def gitops_history(log, steps, mode):
    """Whether a SYNC=argocd run's repository holds exactly the release's commits, in order, each one synced.

    log is (sha, parents, subject[, tree]) per commit, oldest first; steps is one row per sync the run waited for.
    A scenario that changed the cluster some other way, or a step whose commit Argo CD never synced, shows here as a
    missing or extra commit, or a timeout.
    """
    subjects = [entry[2] for entry in log]
    want = [w for kind in GITOPS_MODES.get(mode, []) for w in GITOPS_SUBJECTS[kind]]
    order = bool(want) and len(subjects) == len(want) and all(re.search(w, s) for w, s in zip(want, subjects))
    linear = bool(log) and log[0][1] == "" and all(log[i][1] == log[i - 1][0] for i in range(1, len(log)))
    # Every commit after the seed must have been synced by at least one Application, matched by its SHA, so a run
    # that waited on some steps and skipped others cannot pass on the receipts it does have.
    done = {r.get("sha") for r in steps if r.get("synced_s") not in (None, "", "timeout", "-")}
    synced = bool(log) and all(entry[0] in done for entry in log[1:])
    # The revert must undo the canary commit, which in a linear history is the one just before it.
    # Where the log carries trees, the revert must also leave exactly the tree the canary commit started from.
    reverts = [i for i, s in enumerate(subjects) if s.startswith("Revert ")]
    trees = [entry[3] if len(entry) > 3 else "" for entry in log]
    revert_ok = all(i > 1 and subjects[i] == f'Revert "{subjects[i - 1]}"'
                    and (not trees[i] or trees[i] == trees[i - 2]) for i in reverts)
    return {"subjects": subjects, "orderAsExpected": order, "linear": linear, "everyStepSynced": synced,
            "revertsUndoTheCanaryCommit": revert_ok, "steps": len(steps),
            "passed": order and linear and synced and revert_ok}


def cmd_expect_args(a):
    print(json.dumps(modelref.expected_args(modelref.load(a.ref))))
    return 0


def cmd_gitops_check(a):
    with open(a.log, encoding="utf-8") as f:
        log = [tuple((line.rstrip("\n").split("\t") + ["", "", "", ""])[:4]) for line in f if line.strip()]
    with open(a.steps, encoding="utf-8", newline="") as f:
        steps = list(csv.DictReader(f, delimiter="\t"))
    out = gitops_history(log, steps, a.mode)
    print(json.dumps(out, sort_keys=True))
    return 0 if out["passed"] else 1


def baseline_facts(ref, live, dep=None, pods=None):
    """Whether the stable object serving now is the reference a scenario was written against, and has converged on it.

    A scenario after a failed promotion would otherwise judge a canary against a stable that is not the one it names,
    and its record would name a baseline that never ran.
    Matching the spec is not enough: a promotion whose wait timed out has already written the new revision into the
    spec while Pods of the old one may still be the only ones serving.
    So the object must have observed its spec and be Ready, its Deployment must render the reference and be converged,
    and every Pod must run the reference and be ready, with no Pod of another revision left, terminating or not.
    """
    spec = (live or {}).get("spec") or {}
    meta = (live or {}).get("metadata") or {}
    ann = meta.get("annotations") or {}
    status = (live or {}).get("status") or {}
    got = {"storageUri": (spec.get("model") or {}).get("storageUri"), "revision": ann.get(render.ANN + "revision"),
           "manifestSha256": ann.get(render.ANN + "manifest-sha256")}
    want = {"storageUri": ref["storageUri"], "revision": ref["revision"], "manifestSha256": ref["manifestSha256"]}
    want_args = modelref.expected_args(ref)
    items = (pods or {}).get("items") or []

    def pod_serves_ref(p):
        statuses = (p.get("status") or {}).get("containerStatuses") or []
        return (_template_args({"spec": {"template": p}}) == want_args and bool(statuses)
                and all(c.get("ready") for c in statuses) and not (p.get("metadata") or {}).get("deletionTimestamp"))

    generation = meta.get("generation")
    facts = {
        "observed": generation is not None and (status.get("observedGeneration") or 0) >= generation,
        "phaseReady": status.get("phase") == "Ready",
        "rendersReference": _template_args(dep) == want_args,
        "deploymentConverged": deployment_converged(dep),
        "podsServingReference": sum(1 for p in items if pod_serves_ref(p)),
        "otherPods": sum(1 for p in items if not pod_serves_ref(p)),
    }
    replicas = ((dep or {}).get("spec") or {}).get("replicas") or 0
    converged = (facts["observed"] and facts["phaseReady"] and facts["rendersReference"]
                 and facts["deploymentConverged"] and replicas > 0 and facts["podsServingReference"] == replicas
                 and facts["otherPods"] == 0)
    matches = got == want
    reason = None if matches and converged else ("baseline-differs" if not matches else "baseline-not-converged")
    return {"live": got, "expected": want, "matches": matches, "converged": converged, "convergence": facts,
            "accepted": reason is None, "reason": reason}


def cmd_baseline_check(a):
    f = baseline_facts(modelref.load(a.ref), read_json(a.live), read_json(a.deployment), read_json(a.pods))
    print(json.dumps(f, sort_keys=True))
    return 0 if f["accepted"] else 1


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
    # The references are checked against their files again at the decision, so a record never names a version whose
    # files no longer match it.
    for role, ref in (("stable", stable_ref), ("canary", canary_ref)):
        problems = modelref.verify(ref, a.artifacts_root)
        if problems:
            raise ValueError(f"the {role} reference does not match its files: {'; '.join(problems)}")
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
        "refs": {"stable": modelref.identity(stable_ref, a.stable_ref_source or rel(a.stable_ref),
                                             sha256_path(a.stable_ref)),
                 "canary": modelref.identity(canary_ref, a.canary_ref_source or rel(a.canary_ref),
                                             sha256_path(a.canary_ref))},
    }
    write_json(a.out, record)
    print(json.dumps({"verdict": record["verdict"], "reasons": [r["code"] for r in record["reasons"]]}))
    return 0


def recheck_problems(record, a):
    """The ways the record disagrees with its input files or with a fresh run of the gate; empty when it holds."""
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
    return problems


def cmd_recheck(a):
    record = read_json(a.record)
    problems = recheck_problems(record, a)
    for p in problems:
        print(f"FAIL {p}")
    if not problems:
        print(f"ok: recomputed verdict {record.get('verdict')} matches the record")
    return 1 if problems else 0


def decide_action(record, a):
    """promote only for a promote record that rechecks; anything else, a failed or crashed recheck included, removes
    the canary and leaves the stable object alone."""
    if record.get("verdict") != "promote":
        return "remove-canary", f"verdict {record.get('verdict')}"
    try:
        problems = recheck_problems(record, a)
    except (OSError, ValueError, KeyError, TypeError) as e:
        return "remove-canary", f"recheck could not run: {e}"
    if problems:
        return "remove-canary", "recheck failed: " + "; ".join(problems)[:500]
    return "promote", "verdict promote, recheck matched"


def cmd_action(a):
    try:
        record = read_json(a.record)
    except (OSError, ValueError) as e:
        record, reason = {}, f"record unreadable: {e}"
        action = "remove-canary"
    else:
        action, reason = decide_action(record, a)
    print(json.dumps({"action": action, "reason": reason}))
    return 0


def _template_args(d):
    try:
        return d["spec"]["template"]["spec"]["containers"][0].get("args")
    except (KeyError, IndexError, TypeError, AttributeError):
        return None


def deployment_converged(dep):
    """The Deployment controller has observed the current spec and every replica is updated and ready.

    The same test await_ready makes in rehearse-kind.sh before it reports a stable or a canary Ready.
    """
    st = (dep or {}).get("status") or {}
    replicas = ((dep or {}).get("spec") or {}).get("replicas") or 0
    generation = ((dep or {}).get("metadata") or {}).get("generation")
    return bool(replicas > 0 and generation is not None and st.get("observedGeneration") == generation
                and st.get("updatedReplicas") == replicas and st.get("readyReplicas") == replicas
                and st.get("replicas") == replicas)


def rollout_facts(dep_before, dep_after, pods_before, pods_after, want):
    """Whether a promotion rolled the stable Deployment: a new generation, a new rendering of the candidate, and Ready
    Pods of a template hash that did not exist before.

    An annotation-only change leaves the Pod template as it was, so the Deployment would report Ready with the old
    Pods and a guard over it would say nothing about a rolling update.
    """
    args = _template_args

    def template_hash(p):
        return ((p.get("metadata") or {}).get("labels") or {}).get("pod-template-hash")

    def new_ready_hashes(pods):
        out = set()
        for p in (pods or {}).get("items", []):
            statuses = (p.get("status") or {}).get("containerStatuses") or []
            ready = bool(statuses) and all(c.get("ready") for c in statuses)
            if ready and template_hash(p) and args({"spec": {"template": p}}) == want:
                out.add(template_hash(p))
        return out

    before_hashes = {template_hash(p) for p in (pods_before or {}).get("items", []) if template_hash(p)}
    new_ready = new_ready_hashes(pods_after) - before_hashes
    f = {
        "generationBefore": ((dep_before or {}).get("metadata") or {}).get("generation"),
        "generationAfter": ((dep_after or {}).get("metadata") or {}).get("generation"),
        "argsBefore": args(dep_before), "argsAfter": args(dep_after),
        "beforeTemplateHashes": sorted(before_hashes), "newReadyTemplateHashes": sorted(new_ready),
    }
    f["generationAdvanced"] = (isinstance(f["generationBefore"], int) and isinstance(f["generationAfter"], int)
                               and f["generationAfter"] > f["generationBefore"])
    f["templateChanged"] = f["argsBefore"] != f["argsAfter"]
    f["rendersCandidate"] = f["argsAfter"] == want
    f["converged"] = deployment_converged(dep_after)
    f["rolled"] = (f["generationAdvanced"] and f["templateChanged"] and f["rendersCandidate"] and f["converged"]
                   and bool(new_ready))
    f.update(drain_facts(dep_after))
    return f


def drain_facts(dep):
    """Whether the Pods a rollout replaces keep serving after they leave the Service's endpoints.

    The rehearsal on ae6cffcf saw 2 of 42 stable requests fail with 502 while a one-replica Deployment with no preStop
    hook rolled.
    A Deployment without the drain is refused here by name, so a rehearsal against an operator that lacks it fails with
    that reason rather than with failed requests whose cause has to be worked out again.
    """
    tmpl = (((dep or {}).get("spec") or {}).get("template") or {}).get("spec") or {}
    containers = tmpl.get("containers") or [{}]
    sleep = ((((containers[0] or {}).get("lifecycle") or {}).get("preStop") or {}).get("sleep") or {}).get("seconds")
    grace = tmpl.get("terminationGracePeriodSeconds")
    # The grace must outlast the sleep, or the kubelet kills the server before its own shutdown begins.
    drained = (isinstance(sleep, int) and sleep > 0 and isinstance(grace, int) and grace > sleep)
    return {"drainSeconds": sleep, "graceSeconds": grace, "drained": drained}


def cmd_rollout_check(a):
    f = rollout_facts(read_json(a.dep_before), read_json(a.dep_after), read_json(a.pods_before),
                      read_json(a.pods_after), modelref.expected_args(modelref.load(a.ref)))
    print(json.dumps(f, sort_keys=True))
    return 0 if f["rolled"] and f["drained"] else 1


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)

    s = sub.add_parser("verify-ref")
    s.add_argument("refs", nargs="+")
    s.add_argument("--root", default=REPO, help="directory artifactRoot is read under; default the repository")
    s.set_defaults(fn=cmd_verify_ref)

    s = sub.add_parser("snapshot-artifacts")
    s.add_argument("refs", nargs="+")
    s.add_argument("--to", required=True, help="directory the listed files are copied under, by artifactRoot")
    s.set_defaults(fn=cmd_snapshot_artifacts)

    s = sub.add_parser("make-ref")
    for flag in ("--name", "--revision", "--storage-uri", "--artifact-root", "--out"):
        s.add_argument(flag, required=True)
    s.set_defaults(fn=cmd_make_ref)

    s = sub.add_parser("render")
    s.add_argument("--ref", required=True)
    s.add_argument("--role", required=True, choices=("stable", "canary"))
    s.add_argument("--base", required=True)
    s.add_argument("--namespace", required=True)
    s.add_argument("--image", default="", help="the stub image; an engine reference pins its own and refuses this")
    s.add_argument("--ref-source", help="repository path a snapshot --ref was copied from")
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
    s.add_argument("--prompt-file", help="the prompt a real engine is sent; without it the stub's one word")
    s.add_argument("--max-tokens", type=int, help="the output length sent with --prompt-file")
    s.set_defaults(fn=cmd_load)

    s = sub.add_parser("guard")
    for flag in ("--url", "--key", "--model", "--run-id", "--stop-file", "--rows"):
        s.add_argument(flag, required=True)
    s.add_argument("--concurrency", type=int, default=2)
    s.add_argument("--max-s", type=float, required=True)
    s.add_argument("--timeout-s", type=float, default=30.0)
    s.add_argument("--pause-s", type=float, default=0.1)
    s.add_argument("--prompt-file", help="the prompt a real engine is sent; without it the stub's one word")
    s.add_argument("--max-tokens", type=int, help="the output length sent with --prompt-file")
    s.set_defaults(fn=cmd_guard)

    s = sub.add_parser("settle")
    for flag in ("--url", "--key", "--model", "--run-id", "--backends"):
        s.add_argument(flag, required=True)
    s.add_argument("--max-s", type=float, default=60.0)
    s.add_argument("--timeout-s", type=float, default=30.0)
    s.add_argument("--prompt-file", help="the prompt a real engine is sent; without it the stub's one word")
    s.add_argument("--max-tokens", type=int, help="the output length sent with --prompt-file")
    s.set_defaults(fn=cmd_settle)

    s = sub.add_parser("expect-args")
    s.add_argument("--ref", required=True)
    s.set_defaults(fn=cmd_expect_args)

    s = sub.add_parser("gitops-check")
    for flag in ("--log", "--steps", "--mode"):
        s.add_argument(flag, required=True)
    s.set_defaults(fn=cmd_gitops_check)

    s = sub.add_parser("guard-check")
    s.add_argument("--rows", required=True)
    s.add_argument("--stable-backend", required=True)
    s.add_argument("--action-start", type=float, required=True, help="wall-clock time the action began")
    s.add_argument("--action-end", type=float, required=True, help="wall-clock time the action was seen complete")
    s.add_argument("--max-stable-gap-ms", type=float, default=GUARD_MAX_STABLE_GAP_MS,
                   help="setting: the longest stretch of the action without a successful stable send")
    s.add_argument("--rule", choices=GUARD_RULES, default="stable-continuous",
                   help="what the guard must show; see guard_passed")
    for flag in ("--metrics-before", "--metrics-after", "--tenant", "--model"):
        s.add_argument(flag, required=True)
    s.set_defaults(fn=cmd_guard_check)

    s = sub.add_parser("baseline-check")
    s.add_argument("--ref", required=True, help="the stable reference the scenario expects")
    s.add_argument("--live", required=True, help="the live stable InferenceDeployment as JSON")
    s.add_argument("--deployment", required=True, help="its Deployment as JSON")
    s.add_argument("--pods", required=True, help="its Pods as a JSON list")
    s.set_defaults(fn=cmd_baseline_check)

    s = sub.add_parser("rollout-check")
    for flag in ("--dep-before", "--dep-after", "--pods-before", "--pods-after", "--ref"):
        s.add_argument(flag, required=True)
    s.set_defaults(fn=cmd_rollout_check)

    for name, fn in (("decide", cmd_decide), ("recheck", cmd_recheck), ("action", cmd_action)):
        s = sub.add_parser(name)
        for flag in ("--rows", "--window", "--before", "--after"):
            s.add_argument(flag, required=True)
        if name == "decide":
            for flag in ("--stable-ref", "--canary-ref", "--stable-backend", "--canary-backend", "--tenant", "--out"):
                s.add_argument(flag, required=True)
            s.add_argument("--thresholds", help="JSON object of threshold overrides")
            s.add_argument("--now", type=float, help="decision time, for tests; default the wall clock")
            s.add_argument("--stable-ref-source", help="repository path a snapshot --stable-ref was copied from")
            s.add_argument("--canary-ref-source", help="repository path a snapshot --canary-ref was copied from")
            s.add_argument("--artifacts-root", default=REPO,
                           help="directory the references' files are verified under; default the repository")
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
