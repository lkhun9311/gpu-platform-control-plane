#!/usr/bin/env python3
"""Score a tenant-boundary run: python3 hack/tenant-boundary/check.py <run-dir>.

Reads <run-dir>/run.json and <run-dir>/results.jsonl written by run.sh, writes <run-dir>/verdict.json, prints one
line per check and exits 0 only on PASS.

What each check must observe lives here, not in run.sh, so a runner that recorded the wrong thing cannot also
decide that it was right.
A refusal counts only in the words of the layer that should refuse: an RBAC denial for a request RBAC must stop, the
named admission policy for a request admission must stop, Pod Security for a Pod it must stop.
Any other failure (a typo, a missing CRD, a webhook down) is not the boundary working and scores as a failure.
A blocked connection counts only as a timeout, and only when the same client and the same target each succeeded in
another check, so a Pod that never started cannot pass for an isolated one.
"""
import importlib.util
import json
import os
import re
import sys

# Loaded by path, so the scorer works under python -I, which leaves its own directory off sys.path.
_spec = importlib.util.spec_from_file_location("provenance", os.path.join(os.path.dirname(os.path.abspath(__file__)), "provenance.py"))
provenance = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(provenance)

TENANT_USER = 'User "user-train-a"'

# id: (expectation, argument, the checks that must have succeeded for this one to mean anything)
CHECKS = {
    "own-namespace-job": ("allowed", None, ()),
    "other-namespace-job": ("rbac-forbidden", 'cannot create resource "mltrainingjobs"', ()),
    "create-pod": ("rbac-forbidden", 'cannot create resource "pods"', ()),
    "create-job": ("rbac-forbidden", 'cannot create resource "jobs"', ()),
    "create-resourcequota": ("rbac-forbidden", 'cannot create resource "resourcequotas"', ()),
    "create-localqueue": ("rbac-forbidden", 'cannot create resource "localqueues"', ()),
    "create-networkpolicy": ("rbac-forbidden", 'cannot create resource "networkpolicies"', ()),
    "tenant-fences": ("policy-denied", "tenant-reserved-metadata", ("own-namespace-job",)),
    "admin-fences": ("allowed", None, ("own-namespace-job",)),
    "tenant-strips-finalizer": ("policy-denied", "tenant-reserved-metadata", ("own-namespace-job",)),
    "tenant-binds-staged-volume": ("policy-denied", "tenant-claim-binding", ()),
    "tenant-raises-tier": ("rbac-forbidden", 'cannot update resource "gpuquotapolicies"', ()),
    "tenant-labels-namespace": ("rbac-forbidden", 'cannot update resource "namespaces"', ()),
    "privileged-pod": ("pod-security", 'violates PodSecurity "baseline:v1.31"', ()),
    "rank-to-rank": ("reached", "rank-1", ()),
    "dns": ("resolved", None, ()),
    "gateway-to-own-engine": ("reached", "engine-a", ()),
    "gateway-to-other-engine": ("reached", "engine-b", ()),
    "monitoring-to-gateway": ("reached", "gateway", ()),
    "monitoring-to-rank": ("reached", "rank-0", ()),
    # The client is rank-0, which rank-to-rank shows can connect; each target is shown up by another client.
    "tenant-to-other-engine": ("blocked", None, ("rank-to-rank", "gateway-to-other-engine")),
    "tenant-to-gateway-metrics": ("blocked", None, ("rank-to-rank", "monitoring-to-gateway")),
    "trainer-to-own-engine": ("blocked", None, ("rank-to-rank", "gateway-to-own-engine")),
}

# The worker each stand-in is pinned to, as run.sh lays them out: rank-to-rank, both tenant-to-* denials and the
# gateway's call to A's engine cross nodes; the gateway's call to B's engine and the trainer's to its own engine do not.
# On EKS run.json must show this layout, because "cross-node" is part of what the run claims.
PLACEMENT = {"rank-0": "A", "rank-1": "B", "engine-a": "A", "engine-b": "B", "gateway": "B", "prometheus": "A"}


def judge(kind, arg, rec, run):
    rc, err = rec["exit"], rec["stderr"]
    if kind == "allowed":
        return rc == 0, f"exit {rc}" + ("" if rc == 0 else f": {err.strip()[:200]}")
    if rc == 0:
        return False, "the request succeeded"
    if kind == "rbac-forbidden":
        # kubectl create job and create quota print the refusal without the "(Forbidden)" prefix, so the words are the
        # apiserver's own.
        ok = "is forbidden: " + TENANT_USER in err and arg in err
        return ok, ("RBAC refused it" if ok else f"refused, but not by RBAC as {arg}: {err.strip()[:200]}")
    if kind == "policy-denied":
        ok = f"ValidatingAdmissionPolicy '{arg}'" in err and "denied request" in err
        return ok, (f"{arg} refused it" if ok else f"refused, but not by {arg}: {err.strip()[:200]}")
    if kind == "pod-security":
        ok = arg in err
        return ok, ("Pod Security refused it" if ok else f"refused, but not by Pod Security: {err.strip()[:200]}")
    if kind == "blocked":
        ok = provenance.probe_timed_out(rc, err)
        return ok, ("timed out" if ok else f"failed without the probe's own timeout: {err.strip()[:200]}")
    raise ValueError(kind)


def judge_success(kind, arg, rec, run):
    rc, out, err = rec["exit"], rec["stdout"], rec["stderr"]
    if rc != 0:
        return False, f"exit {rc}: {err.strip()[:200]}"
    if kind == "reached":
        ok = out.strip() == arg
        return ok, (f"{arg} answered" if ok else f"something other than {arg} answered: {out.strip()[:80]!r}")
    if kind == "resolved":
        ip = run.get("kubernetes_service_ip", "")
        # The answer line itself, not a substring: the resolver's own address 10.96.0.10 contains 10.96.0.1.
        ok = bool(ip) and re.search(
            r"^Name:\s*kubernetes\.default\.svc\.cluster\.local\nAddress:\s*" + re.escape(ip) + r"$", out, re.M
        ) is not None
        return ok, (f"resolved to {ip}" if ok else f"did not resolve to the kubernetes Service {ip!r}: {out[:200]!r}")
    raise ValueError(kind)


def main():
    d = sys.argv[1]
    run = json.load(open(os.path.join(d, "run.json")))
    records = {}
    problems = []
    for n, line in enumerate(open(os.path.join(d, "results.jsonl")), 1):
        r = json.loads(line)
        if r["id"] in records:
            problems.append(f"results.jsonl line {n}: {r['id']} recorded twice")
        records[r["id"]] = r
    eks = run.get("platform") == "eks"
    known = set(CHECKS) | (set(provenance.STRICT_PROBES) if eks else set())
    for unknown in sorted(set(records) - known):
        problems.append(f"{unknown} is recorded but not registered here")

    # The run must be of a committed tree, on the CNI and images it names, or the checks describe nothing anyone
    # can rebuild.
    if run.get("dirty_paths") != 0:
        problems.append(f"the run was made with {run.get('dirty_paths')} uncommitted change(s) under its paths")
    if not run.get("git_head"):
        problems.append("run.json names no commit")
    net, probes = provenance.network_problems(run, records)
    problems += net
    # A kind run made before placement was recorded is still scored; one that recorded it, and every EKS run, is held to it.
    if eks or "placement" in run:
        problems += provenance.placement_problems(run, PLACEMENT)

    results = {}
    for cid, (kind, arg, _) in CHECKS.items():
        if cid not in records:
            results[cid] = (False, "absent: the run recorded nothing for it")
            continue
        fn = judge_success if kind in ("reached", "resolved") else judge
        results[cid] = fn(kind, arg, records[cid], run)
    for cid, (_, _, needs) in CHECKS.items():
        failed = [n for n in needs if not results[n][0]]
        if failed and results[cid][0]:
            results[cid] = (False, f"{results[cid][1]}, but it means nothing without {', '.join(failed)}")

    verdict = "PASS" if not problems and all(ok for ok, _ in results.values()) else "FAIL"
    out = {
        "verdict": verdict,
        "git_head": run.get("git_head"),
        "problems": problems,
        "checks": [{"id": c, "expected": CHECKS[c][0], "pass": results[c][0], "observed": results[c][1]} for c in CHECKS],
    }
    if eks:
        out["platform"] = "eks"
        out["strict_probes"] = [{"id": i, "pass": ok, "observed": why} for i, (ok, why) in probes.items()]
    with open(os.path.join(d, "verdict.json"), "w") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    for c in CHECKS:
        print(f"{'ok  ' if results[c][0] else 'FAIL'} {c}: {results[c][1]}")
    for i, (ok, why) in probes.items():
        print(f"{'ok  ' if ok else 'FAIL'} {i}: {why}")
    for p in problems:
        print(f"FAIL {p}")
    print(f"tenant boundary: {verdict}")
    return 0 if verdict == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
