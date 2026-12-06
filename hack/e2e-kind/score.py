#!/usr/bin/env python3
"""Score an end-to-end run: python3 hack/e2e-kind/score.py <run-dir>.

Writes <run-dir>/verdict.json, prints one line per check and exits 0 only when every check passes.

The scorer decides, not run.sh, so a runner that recorded the wrong thing cannot also decide that it was right.
It is fail-closed: a missing file, an empty list, a step without an exit code or a field that could not be read is a
failure, never a pass on nothing.
Nothing in it assumes kind; the cluster the run used is a label in run.json and is only reported.
"""

import json
import math
import os
import sys

# Every step run.sh must record, in order; a step missing from steps.tsv did not run, whatever the files say.
REQUIRED_STEPS = (
    "preflight", "build", "cluster", "install", "tenant-and-key", "serve", "pull-and-reconcile",
    "revoke-main-key", "propagation", "engine-kill", "recovery", "final-pull", "replay", "collect", "evidence-scan",
)
MIN_PROPAGATION_ROUNDS = 30


class Missing(Exception):
    """An artifact the verdict needs is absent or unreadable."""


def load_json(run, name):
    path = os.path.join(run, name)
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, json.JSONDecodeError) as e:
        raise Missing(f"{name}: {e}") from e


def load_jsonl(run, name):
    path = os.path.join(run, name)
    try:
        with open(path) as f:
            rows = [json.loads(line) for line in f if line.strip()]
    except (OSError, json.JSONDecodeError) as e:
        raise Missing(f"{name}: {e}") from e
    if not rows:
        raise Missing(f"{name}: no rows")
    return rows


def load_steps(run):
    path = os.path.join(run, "steps.tsv")
    try:
        with open(path) as f:
            lines = [line.rstrip("\n").split("\t") for line in f if line.strip()]
    except OSError as e:
        raise Missing(f"steps.tsv: {e}") from e
    steps = {}
    for parts in lines:
        if len(parts) != 2 or not parts[1].lstrip("-").isdigit():
            raise Missing(f"steps.tsv: unreadable line {parts!r}")
        steps.setdefault(parts[0], []).append(int(parts[1]))
    return steps


def nearest_rank(xs, q):
    xs = sorted(xs)
    return xs[max(1, math.ceil(q * len(xs))) - 1]


def by_request_id(rows, field):
    out = {}
    for r in rows:
        out.setdefault(r.get(field), []).append(r)
    return out


def check_steps(run, _ctx):
    steps = load_steps(run)
    missing = [s for s in REQUIRED_STEPS if s not in steps]
    failed = {s: rc for s, rcs in steps.items() for rc in rcs if rc != 0}
    if missing:
        return False, f"steps not recorded: {missing}"
    if failed:
        return False, f"steps that exited non-zero: {failed}"
    return True, f"{len(REQUIRED_STEPS)} steps, each exited 0"


def check_issue(run, ctx):
    cfg = ctx["run"]
    secret = load_json(run, "secret-after-issue.json")
    keys = load_json(run, "pg-api-keys.json")
    scan = load_json(run, "plaintext-scan.json")
    # The record keeps an 8-hex label of each key's hash, never the hash itself, so the match is on the label.
    want = cfg["mainKeyHashLabel"]
    entries = secret.get("entries") or []
    if len(want) != 8:
        return False, "run.json has no hash label for the main key"
    if not entries:
        return False, "the gateway Secret has no entries"
    plain = [e for e in entries if not e.startswith("sha256-")]
    if plain:
        return False, f"{len(plain)} Secret entries are not hashes"
    if "sha256-" + want not in entries:
        return False, "the issued key's hash is not in the gateway Secret"
    rows = [k for k in keys if k.get("key_hash_label") == want]
    if len(rows) != 1:
        return False, f"{len(rows)} api_keys rows carry the issued key's hash label, expected 1"
    if rows[0].get("status") != "revoked":
        return False, f"the main key ends the run {rows[0].get('status')!r}, not revoked"
    # A scan that read nothing would find nothing, so each dump must have been non-empty.
    for name in ("secretDump", "postgresDump"):
        s = scan.get(name) or {}
        if not s.get("bytes"):
            return False, f"the {name} scanned for the plaintext key was empty"
        if s.get("hits") != 0:
            return False, f"the plaintext key appears {s.get('hits')!r} times in the {name}"
    return True, (f"hash in the Secret and in Postgres, plaintext 0 times in {scan['secretDump']['bytes']} Secret bytes "
                  f"and {scan['postgresDump']['bytes']} database bytes")


def check_serve(run, ctx):
    rows = ctx["serve"]
    planned = ctx["run"]["serveCount"]
    ids = [r.get("requestId") for r in rows]
    if len(rows) != planned:
        return False, f"{len(rows)} rows for {planned} planned requests"
    if len(set(ids)) != len(ids):
        return False, "a request id repeats"
    bad = [r["requestId"] for r in rows if r.get("httpStatus") != 200 or r.get("done") is not True]
    if bad:
        return False, f"{len(bad)} requests did not end 200 with [DONE]: {bad[:3]}"
    no_usage = [r["requestId"] for r in rows if not r.get("usage") or not r["usage"].get("completionTokens")]
    if no_usage:
        return False, f"{len(no_usage)} completed streams carried no engine usage: {no_usage[:3]}"
    return True, f"{len(rows)} of {planned} streams 200 with [DONE] and engine usage"


def authenticated(ctx):
    """Every request the run sent with a key the gateway still accepted, keyed by request id."""
    out = {}
    for r in ctx["serve"]:
        out[r["requestId"]] = ("serve", r)
    for p in ctx["revoke"]["polls"] + ctx["acceptMain"]["polls"] + ctx["acceptKill"]["polls"]:
        if p.get("status") != 401:
            out[p["requestId"]] = ("probe", p)
    out[ctx["kill"]["request"]["requestId"]] = ("kill", ctx["kill"]["request"])
    for r in ctx["recovery"]:
        out[r["requestId"]] = ("recovery", r)
    return out


def check_ledger(run, ctx):
    tenant = ctx["run"]["tenant"]
    gw = [r for r in ctx["gateway"] if r.get("tenant") == tenant]
    pg = [r for r in ctx["pg"] if r.get("tenant_id") == tenant]
    if not gw or not pg:
        return False, f"no ledger rows for tenant {tenant} (gateway {len(gw)}, Postgres {len(pg)})"
    sent = authenticated(ctx)
    gw_by, pg_by = by_request_id(gw, "requestId"), by_request_id(pg, "request_id")
    # A row nobody sent is a synthesized or foreign row; a request without exactly one row is lost or doubled.
    extra_gw = sorted(set(gw_by) - set(sent))
    extra_pg = sorted(set(pg_by) - set(sent))
    if extra_gw or extra_pg:
        return False, f"rows with no request behind them: gateway {extra_gw[:3]}, Postgres {extra_pg[:3]}"
    entry_ids = [r.get("entry_id") for r in pg]
    if len(set(entry_ids)) != len(entry_ids) or None in entry_ids:
        return False, "Postgres entry ids repeat or are missing"
    for rid, (kind, req) in sent.items():
        g, p = gw_by.get(rid, []), pg_by.get(rid, [])
        if len(g) != 1 or len(p) != 1:
            return False, f"{kind} {rid}: {len(g)} gateway rows and {len(p)} Postgres rows, expected 1 and 1"
        g, p = g[0], p[0]
        if g.get("entryId") != p.get("entry_id"):
            return False, f"{rid}: entry id differs between the gateway ({g.get('entryId')}) and Postgres"
        for gk, pk in (("outcome", "outcome"), ("inputTokens", "input_tokens"),
                       ("outputTokens", "output_tokens"), ("contentEvents", "content_events")):
            if g.get(gk) != p.get(pk):
                return False, f"{rid}: {gk} {g.get(gk)!r} in the gateway, {p.get(pk)!r} in Postgres"
        if kind == "probe" and p["outcome"] != "refused":
            return False, f"{rid}: a probe for a model nobody serves is recorded {p['outcome']!r}, not refused"
        if kind in ("serve", "recovery"):
            u = req.get("usage") or {}
            if p["outcome"] != "completed":
                return False, f"{rid}: outcome {p['outcome']!r} for a stream the client saw complete"
            if (p["input_tokens"], p["output_tokens"]) != (u.get("promptTokens"), u.get("completionTokens")):
                return False, (f"{rid}: ledger tokens {p['input_tokens']}/{p['output_tokens']}, engine usage "
                               f"{u.get('promptTokens')}/{u.get('completionTokens')}")
    for name in ("acceptMain", "acceptKill"):
        polls = ctx[name].get("polls") or []
        if ctx[name].get("accepted") is not True or not polls or polls[-1].get("status") in (None, 401):
            return False, f"{name}: the gateway never accepted the issued key"
    # A refused request has no tenant the gateway could trust, so its row, if one were written, could carry any tenant
    # or none; the whole of both exports is searched, not only the workload's rows.
    refused = [p["requestId"] for p in ctx["revoke"]["polls"] + ctx["acceptMain"]["polls"] + ctx["acceptKill"]["polls"]
               if p.get("status") == 401]
    if not refused:
        return False, "no refused probe to check"
    all_ids = {r.get("requestId") for r in ctx["gateway"]} | {r.get("request_id") for r in ctx["pg"]}
    leaked = [rid for rid in refused if rid in all_ids]
    if leaked:
        return False, f"{len(leaked)} refused requests have ledger rows: {leaked[:3]}"
    served_fast = sum(1 for k, r in sent.values() if k in ("serve", "probe") and r.get("httpStatus", r.get("status")) == 200)
    stub = ctx["stub"].get("requestsServed")
    if stub != served_fast:
        return False, f"the stub served {stub!r} requests, the client counted {served_fast} answered 200"
    rec = ctx["reconcile"]
    if rec.get("matched") is not True or rec.get("gatewayLostRecords") != 0 or rec.get("conflicts") != 0:
        return False, f"reconciliation: matched {rec.get('matched')}, lost {rec.get('gatewayLostRecords')}, conflicts {rec.get('conflicts')}"
    rp = ctx["replay"]
    # Every row the gateway holds, of every tenant, must come back as a duplicate, so a replay that stopped early fails.
    if rp.get("inserted") != 0 or rp.get("conflicts") != 0 or rp.get("duplicates") != len(ctx["gateway"]):
        return False, f"replay of the gateway ledger: {rp}, against {len(ctx['gateway'])} exported rows"
    return True, (f"{len(sent)} authenticated requests, {len(gw)} gateway rows, {len(pg)} Postgres rows, one each, "
                  f"same entry ids; stub served {stub}; {len(refused)} refused probes left no row; "
                  f"replay inserted 0 of {rp['duplicates']}")


def check_revoke(run, ctx):
    rv = ctx["revoke"]
    planned = ctx["run"]["revokeProbes"]
    if rv.get("revokeStatus") != 200:
        return False, f"the revoke answered {rv.get('revokeStatus')!r}"
    if rv.get("beforeStatus") in (None, 401):
        return False, f"the key was not accepted before the revoke (status {rv.get('beforeStatus')!r})"
    if rv.get("firstUnauthorizedMs") is None:
        return False, "no 401 after the revoke"
    after = rv.get("afterStatuses") or []
    if len(after) != planned or any(s != 401 for s in after):
        return False, f"after the first 401: {len(after)} of {planned} probes, statuses {sorted(set(after))}"
    if rv.get("revokedStreamStatus") != 401:
        return False, f"a stream with the revoked key answered {rv.get('revokedStreamStatus')!r}"
    prop = ctx["propagation"]
    rounds = [r for r in prop if "round" in r]
    summary = [r for r in prop if r.get("summary")]
    errors = [r for r in rounds if "error" in r or r.get("revokeToRefusedMs") is None]
    planned_rounds = ctx["run"]["propagationRounds"]
    if planned_rounds < MIN_PROPAGATION_ROUNDS:
        return False, f"{planned_rounds} propagation rounds planned, at least {MIN_PROPAGATION_ROUNDS} needed"
    if len(rounds) != planned_rounds or errors or len(summary) != 1 or summary[0].get("failedRounds") != 0:
        return False, f"propagation: {len(rounds)} of {planned_rounds} rounds, {len(errors)} failed"
    xs = [r["revokeToRefusedMs"] for r in rounds]
    ctx["numbers"]["revokeToFirst401Ms"] = {
        "n": len(xs), "p50": round(nearest_rank(xs, 0.5), 1), "p90": round(nearest_rank(xs, 0.9), 1),
        "p99": round(nearest_rank(xs, 0.99), 1), "max": round(max(xs), 1)}
    ctx["numbers"]["mainKeyRevokeToFirst401Ms"] = round(rv["firstUnauthorizedMs"], 1)
    n = ctx["numbers"]["revokeToFirst401Ms"]
    return True, (f"main key 401 after {rv['firstUnauthorizedMs']:.1f}ms then {planned} of {planned} 401; "
                  f"{n['n']} rounds p50 {n['p50']}ms p99 {n['p99']}ms max {n['max']}ms")


def check_kill(run, ctx):
    k = ctx["kill"]
    kill, req = k.get("kill") or {}, k.get("request") or {}
    if kill.get("exit") != 0 or not kill.get("firedAtEvent"):
        return False, f"the kill did not run cleanly: {kill}"
    if req.get("httpStatus") != 200:
        return False, f"the killed stream answered {req.get('httpStatus')!r}, so it was not cut mid-stream"
    if req.get("done") is not False:
        return False, "the client saw [DONE] on the stream whose engine was killed"
    if req.get("contentEvents", 0) < kill["firedAtEvent"]:
        return False, "the client counted fewer events than it had when it fired the kill"
    pods = load_json(run, "kill-pods.json")
    if not pods.get("before") or not pods.get("after") or set(pods["before"]) & set(pods["after"]):
        return False, f"the engine Pod was not replaced: {pods}"
    p = [r for r in ctx["pg"] if r.get("request_id") == req.get("requestId")]
    if len(p) != 1:
        return False, f"{len(p)} Postgres rows for the killed request"
    p = p[0]
    if p["outcome"] != ctx["run"]["killOutcome"]:
        return False, f"the killed request is recorded {p['outcome']!r}, expected {ctx['run']['killOutcome']!r}"
    if p["content_events"] != req["contentEvents"] or p["content_events"] <= 0:
        return False, f"ledger content events {p['content_events']}, client {req['contentEvents']}"
    rec = ctx["recovery"]
    if not rec or any(r.get("httpStatus") != 200 or r.get("done") is not True for r in rec):
        return False, "no completed request on the replacement engine"
    ctx["numbers"]["kill"] = {"firedAtEvent": kill["firedAtEvent"], "clientEvents": req["contentEvents"],
                              "clientDone": req["done"], "transportError": req.get("transportError"),
                              "errorEvents": req.get("errorEvents"), "ledgerOutcome": p["outcome"],
                              "ledgerCutShort": p.get("cut_short"), "ledgerAccuracy": p.get("accuracy"),
                              "ledgerContentEvents": p["content_events"], "ledgerOutputTokens": p["output_tokens"]}
    return True, (f"kill after {kill['firedAtEvent']} events; client got {req['contentEvents']} events, no [DONE]; "
                  f"ledger {p['outcome']} ({p.get('cut_short')}), {p['content_events']} events, accuracy "
                  f"{p.get('accuracy')}; replacement engine served {len(rec)}")


def check_evidence(run, _ctx):
    scan = load_json(run, "evidence-scan.json")
    if scan.get("gitleaksExit") != 0:
        return False, f"gitleaks exited {scan.get('gitleaksExit')!r} on the record"
    if not scan.get("scannedFiles"):
        return False, "the search for key material read no file"
    if scan.get("keyOrHashHits") != 0:
        return False, f"a key or a key's full hash appears {scan.get('keyOrHashHits')!r} times in the record"
    return True, f"gitleaks clean, and no key or full key hash in {scan['scannedFiles']} files"


CHECKS = (("steps", check_steps), ("evidence", check_evidence), ("issue", check_issue), ("serve", check_serve), ("ledger", check_ledger),
          ("revoke", check_revoke), ("engine-kill", check_kill))


def score(run):
    results, ctx = [], {"numbers": {}}
    try:
        ctx["run"] = load_json(run, "run.json")
        ctx["serve"] = load_jsonl(run, "serve.jsonl")
        ctx["recovery"] = load_jsonl(run, "recovery.jsonl")
        ctx["revoke"] = load_json(run, "revoke.json")
        ctx["acceptMain"] = load_json(run, "accept-main.json")
        ctx["acceptKill"] = load_json(run, "accept-kill.json")
        ctx["kill"] = load_json(run, "kill.json")
        ctx["propagation"] = load_jsonl(run, "propagation.jsonl")
        ctx["gateway"] = load_json(run, "gateway-records.json")
        ctx["pg"] = load_json(run, "pg-ledger.json")
        ctx["reconcile"] = load_json(run, "reconcile.json")
        ctx["replay"] = load_json(run, "replay.json")
        ctx["stub"] = load_json(run, "stub-stats.json")
        if not isinstance(ctx["gateway"], list) or not isinstance(ctx["pg"], list):
            raise Missing("ledger exports are not lists")
    except Missing as e:
        results.append({"check": "artifacts", "pass": False, "detail": str(e)})
        return results, ctx["numbers"]
    for name, fn in CHECKS:
        try:
            ok, detail = fn(run, ctx)
        except Missing as e:
            ok, detail = False, f"missing: {e}"
        except (KeyError, TypeError, ValueError) as e:
            ok, detail = False, f"unreadable: {type(e).__name__}: {e}"
        results.append({"check": name, "pass": bool(ok), "detail": detail})
    return results, ctx["numbers"]


def main():
    if len(sys.argv) != 2:
        print("usage: score.py <run-dir>", file=sys.stderr)
        return 2
    run = sys.argv[1]
    results, numbers = score(run)
    passed = bool(results) and all(r["pass"] for r in results) and len(results) == len(CHECKS)
    verdict = {"verdict": "PASS" if passed else "FAIL", "checks": results, "numbers": numbers}
    with open(os.path.join(run, "verdict.json"), "w") as f:
        json.dump(verdict, f, indent=1)
    for r in results:
        print(f"{'PASS' if r['pass'] else 'FAIL'} {r['check']}: {r['detail']}")
    print(verdict["verdict"])
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
