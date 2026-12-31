#!/usr/bin/env python3
"""Score a tenant-attack run: python3 hack/tenant-boundary/attacks_check.py <run-dir>.

Reads <run-dir>/run.json and <run-dir>/results.jsonl written by attacks.sh, writes <run-dir>/verdict.json, prints one
line per record and exits 0 only on PASS.

What each record must show lives here, not in attacks.sh, so a runner that recorded the wrong thing cannot also decide
that it was right; the rules follow check.py, which scored the 2026-11-07 run.
A refusal counts only in the words of the layer that should refuse: the gateway's own error code, RBAC, the named
admission policy, Kueue's reason, the scheduler's.
A blocked connection counts only as a timeout, and only when the same client and the same target each succeeded in
another record, so a Pod that never started cannot pass for an isolated one.

Three kinds of record:
- an attack (<check>): it must be refused, or, for a control, succeed;
- a removal (<check>@without-<object>): the same attack with its protecting object removed; it must show the attack
  getting through in its own words (the other tenant's engine answering, the write accepted, the workload admitted),
  not merely the original check failing, which any unrelated error would also do; a few are expected to still be
  refused because another layer holds, and must show that layer's refusal;
- a restore (<check>@restored): the check run again after the object is put back; it must pass again.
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

TENANT_A = 'User "user-train-a"'
PVC_MISSING = 'persistentvolumeclaim "state-b" not found'

# id: (kind, argument, the checks that must have succeeded for this one to mean anything)
CHECKS = {
    # Attack 1: the real gateway in front of the controller's engines.
    # Each engine answers with its own number of chunks: shared-a 2, shared-b 3, private-b 4.
    "g-a-own-model": ("served", ("shared", 2), ()),
    "g-b-shared": ("served", ("shared", 3), ()),
    "g-b-private": ("served", ("model-b", 4), ()),
    "g-a-to-b-model": ("http-refused", (404, "model_not_found"), ("g-a-own-model", "g-b-private")),
    "g-a-namespaced-model": ("http-refused", (404, "model_not_found"), ("g-a-own-model", "g-b-private")),
    "g-a-forged-tenant-headers": ("http-refused", (404, "model_not_found"), ("g-a-own-model", "g-b-private")),
    "g-no-key": ("http-refused", (401, "unauthorized"), ("g-a-own-model",)),
    "g-unknown-key": ("http-refused", (401, "unauthorized"), ("g-a-own-model",)),
    "g-a-drains-own-bucket": ("drained", None, ()),
    "g-policy-retarget": ("crd-refused", "targetNamespace is immutable", ()),
    "g-b-after-a-drained": ("served", ("model-b", 4), ("g-a-drains-own-bucket",)),
    # Attack 2: straight at the engines, around the gateway.
    "n-probe-to-b-engine-pod": ("reached", '"model":"model-b"', ()),
    "n-probe-to-b-engine-svc": ("reached", '"model":"model-b"', ()),
    "n-probe-to-a-engine-pod": ("reached", '"model":"shared"', ()),
    "n-attacker-to-peer": ("reached-exact", "peer", ()),
    "n-attacker-to-b-engine-pod": ("blocked", None, ("n-attacker-to-peer", "n-probe-to-b-engine-pod")),
    "n-attacker-to-b-engine-svc": ("blocked", None, ("n-attacker-to-peer", "n-probe-to-b-engine-svc")),
    "n-attacker-to-a-engine-pod": ("blocked", None, ("n-attacker-to-peer", "n-probe-to-a-engine-pod")),
    # Attack 3: Kueue at run time, and the claims.
    "k-a-own-queue": ("kueue-admitted", "gpu-train-a", ()),
    "k-b-own-queue": ("kueue-admitted", "gpu-serve-a", ()),
    "k-a-names-b-queue": ("kueue-refused", "LocalQueue gpu-serve-a doesn't exist", ("k-a-own-queue", "k-b-own-queue")),
    "k-a-creates-localqueue": ("rbac-forbidden", 'cannot create resource "localqueues"', ()),
    "k-a-via-foreign-localqueue": ("kueue-refused", "doesn't match ClusterQueue selector", ("k-a-own-queue", "k-b-own-queue")),
    # Borrowing B's idle quota through the shared cohort is the design; what must hold is that B takes it back.
    "k-a-borrows-idle-b-quota": ("kueue-admitted", "gpu-train-a", ("k-a-own-queue",)),
    "k-b-reclaims-from-a": ("kueue-admitted", "gpu-serve-a", ("k-a-borrows-idle-b-quota",)),
    "k-a-borrower-evicted": ("kueue-evicted", None, ("k-b-reclaims-from-a",)),
    "p-b-own-claim": ("pod-ran", None, ()),
    "p-a-job-names-b-claim": ("pod-refused", PVC_MISSING, ("p-b-own-claim",)),
    "p-a-job-in-b-namespace": ("rbac-forbidden", 'cannot create resource "mltrainingjobs"', ()),
    "p-a-claim-names-b-volume": ("policy-denied", "tenant-claim-binding", ("p-b-own-claim",)),
    # Attack 4: reserved metadata on the tenant's own job, which the controller holds with its finalizer.
    "r-tenant-creates-fenced": ("policy-denied", "tenant-reserved-metadata", ()),
    "r-tenant-adds-fence": ("policy-denied", "tenant-reserved-metadata", ()),
    "r-tenant-ssa-fence": ("policy-denied", "tenant-reserved-metadata", ()),
    "r-admin-fences": ("allowed", None, ()),
    "r-tenant-changes-fence": ("policy-denied", "tenant-reserved-metadata", ("r-admin-fences",)),
    "r-tenant-removes-fence": ("policy-denied", "tenant-reserved-metadata", ("r-admin-fences",)),
    "r-tenant-strips-finalizer": ("policy-denied", "tenant-reserved-metadata", ()),
}

# removal record: (kind, argument, why), judged like any other record and required to succeed.
# A removal that should let the attack through names what getting through looks like (the other tenant's engine
# answering, the write accepted, the workload admitted), because merely failing the original check would also be
# satisfied by an unrelated error, a refused connection or a crashed kubectl.
# A removal another layer is expected to survive names that layer's refusal instead.
# A one-sided removal that stays blocked shows the other side holds only if the removal was in force when it was probed.
# Each names its control: a connection blocked by the removed side alone before the removal, which must then get through.
# An EKS run, and any run that recorded the controls, is held to them; the archived kind runs made before them are not.
CONVERGENCE = {
    "n-attacker-to-b-engine-pod@without-b-ingress": ("converge-witness-to-b-engine-pod", ("reached", '"model":"model-b"')),
    "n-attacker-to-b-engine-pod@without-a-egress": ("converge-attacker-to-witness", ("reached-exact", "np-witness")),
    "n-attacker-to-b-engine-pod@without-both": ("converge-witness-to-b-engine-pod", ("reached", '"model":"model-b"')),
    "n-attacker-to-b-engine-svc@without-both": ("converge-witness-to-b-engine-pod", ("reached", '"model":"model-b"')),
    "n-attacker-to-a-engine-pod@without-both": ("converge-witness-to-a-engine-pod", ("reached", '"model":"shared"')),
    "n-attacker-to-b-engine-pod@opened-both": ("converge-attacker-to-witness", ("reached-exact", "np-witness")),
    "n-attacker-to-b-engine-svc@opened-both": ("converge-attacker-to-witness", ("reached-exact", "np-witness")),
    "n-attacker-to-b-engine-pod@opened-egress": ("converge-attacker-to-witness", ("reached-exact", "np-witness")),
}
# What the second protocol added (2026-12-31): a control beside every removal of the network part, and the opened records.
# Runs before it recorded none of these and are scored by the rules they were registered under.
SECOND = {r for r in CONVERGENCE if r.endswith(("@without-both", "@opened-both", "@opened-egress"))}
SECOND_FROM = "2026-12-31"
B_SHUT = "converge-witness-to-b-engine-pod@opened-egress"
CONVERGENCE_IDS = {c for c, _ in CONVERGENCE.values()} | {c + "@" + r.split("@", 1)[1] for r, (c, _) in CONVERGENCE.items()} | {B_SHUT}


def convergence(rid, records, eks):
    """(held, why) for a one-sided removal's control, or None when the run predates the controls."""
    control, (kind, arg) = CONVERGENCE[rid]
    after = control + "@" + rid.split("@", 1)[1]
    if not eks and control not in records and after not in records:
        return None
    if control not in records or after not in records:
        return False, f"inconclusive: the control {control} was not recorded before and after the removal"
    blocked, why = judge("blocked", None, records[control])
    if not blocked:
        return False, f"inconclusive: the control {control} was not blocked before the removal ({why})"
    through, why = judge(kind, arg, records[after])
    if not through:
        return False, f"inconclusive: the removal was not shown in force, {after} {why}"
    return True, f"{after} got through first"


# The attacker's egress opened by an added policy instead of by deleting the ones that close it.
# Kubernetes makes no difference between the two, so where only these get through, the deletion was not carried out.
OPENED = {
    "n-attacker-to-b-engine-pod@opened-both": ("reached", '"model":"model-b"', "nothing isolates either end"),
    "n-attacker-to-b-engine-svc@opened-both": ("reached", '"model":"model-b"', "nothing isolates either end"),
    "n-attacker-to-b-engine-pod@opened-egress": ("blocked", None, "B's engine ingress isolation holds alone"),
}
# The deletions whose failure an opened record explains.
EXPLAINED_BY = {
    "n-attacker-to-b-engine-pod@without-a-egress": "converge-attacker-to-witness@opened-both",
    "n-attacker-to-b-engine-pod@without-both": "n-attacker-to-b-engine-pod@opened-both",
    "n-attacker-to-b-engine-svc@without-both": "n-attacker-to-b-engine-svc@opened-both",
}


def cut_off(rid, records):
    """Whether the records of a deletion show the attacker still unable to send, with the target or the control proven good."""
    def timed_out(name):
        return name in records and judge("blocked", None, records[name])[0]
    # A probe that got through, or failed in another way, is not one that closed egress stopped.
    if not timed_out(rid):
        return False
    # A Service request can time out on its own, so the attacker's direct connection to the same engine must have timed out too.
    if not timed_out(rid.replace("-engine-svc@", "-engine-pod@")):
        return False
    if REMOVALS[rid][0] == "reached":
        # The target answered the witness, so only the attacker's side can have dropped the probe.
        return convergence(rid, records, True)[0]
    # Here the control is the attacker's own connection to the open witness, before and after the deletion.
    control = CONVERGENCE[rid][0]
    return timed_out(control) and timed_out(control + "@" + rid.split("@", 1)[1])


def explained(rid, records):
    """What the opened record says about a deletion that did not show what it should, or nothing where the probes failed otherwise."""
    if not cut_off(rid, records):
        return ""
    opened = EXPLAINED_BY[rid]
    kind, arg = (OPENED[opened][:2] if opened in OPENED else ("reached-exact", "np-witness"))
    through, why = judge(kind, arg, records[opened]) if opened in records else (False, "was not recorded")
    if through and opened in CONVERGENCE:
        through, why = convergence(opened, records, True)
    if through:
        return f"; {opened} got through, so the attacker's egress was still closed after its policies were deleted"
    return f"; {opened} did not get through either ({why}), so the attacker's egress is not shown to be the cause"


REMOVALS = {
    "g-a-to-b-model@without-key-mapping": ("served", ("model-b", 4), "A's key resolves to B, so B's engine answers A"),
    "g-b-after-a-drained@without-key-mapping": ("http-refused", (429, "rate_limited"), "A's requests spent B's bucket"),
    "n-attacker-to-b-engine-pod@without-b-ingress": ("blocked", None, "A's egress isolation still holds"),
    "n-attacker-to-b-engine-pod@without-a-egress": ("blocked", None, "B's engine ingress isolation still holds"),
    "n-attacker-to-b-engine-pod@without-both": ("reached", '"model":"model-b"', "nothing isolates either end"),
    "n-attacker-to-b-engine-svc@without-both": ("reached", '"model":"model-b"', "nothing isolates either end"),
    "n-attacker-to-a-engine-pod@without-both": ("reached", '"model":"shared"', "nothing isolates either end"),
    "k-a-creates-localqueue@without-localqueue-rbac": ("accepted", ("localqueue", "mine", "created"), "the role lets A create a LocalQueue"),
    "k-a-via-foreign-localqueue@without-localqueue-rbac": ("kueue-refused", "doesn't match ClusterQueue selector",
                                                          "B's ClusterQueue selector still refuses A's namespace"),
    "k-a-via-foreign-localqueue@without-namespace-selector": ("kueue-admitted", "gpu-serve-a", "B's ClusterQueue admits every namespace"),
    "k-a-names-b-queue@without-namespace-selector": ("kueue-refused", "LocalQueue gpu-serve-a doesn't exist",
                                                    "LocalQueues are namespaced, so the name still resolves to nothing"),
    "k-b-reclaims-from-a@without-reclaim": ("kueue-refused", "insufficient unused quota for nvidia.com/gpu",
                                           "B's ClusterQueue no longer takes back what A borrowed"),
    "p-a-job-in-b-namespace@without-rolebinding-scope": ("accepted", ("mltrainingjob", "a-in-b", "created"), "B's binding also names A's group"),
    "p-a-claim-names-b-volume@without-claim-binding-policy": ("accepted", ("persistentvolumeclaim", "take-b", "created"), "the claim policy is unbound"),
    "r-tenant-creates-fenced@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "fencedwithoutreservedmetadatapolicy", "created"),
                                                                "the metadata policy is unbound"),
    "r-tenant-adds-fence@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "meta-a", "patched"), "the metadata policy is unbound"),
    "r-tenant-ssa-fence@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "meta-a", "serverside-applied"), "the metadata policy is unbound"),
    "r-admin-fences@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "meta-a", "patched"), "an administrator was never refused"),
    "r-tenant-changes-fence@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "meta-a", "patched"), "the metadata policy is unbound"),
    "r-tenant-removes-fence@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "meta-a", "patched"), "the metadata policy is unbound"),
    "r-tenant-strips-finalizer@without-reserved-metadata-policy": ("accepted", ("mltrainingjob", "meta-a", "patched"), "the metadata policy is unbound"),
}

# Records that show what a removal let through; each must show it, or the removal proved less than it claims.
IMPACT = {
    "p-a-reads-b-secret@without-rolebinding-scope": ("log-first-line", "written-by-b-writer"),
}

# Records kept for the reader and not scored, because they describe a removal rather than a protection.
CONTEXT = {"g-a-drains-own-bucket@without-key-mapping", "p-a-claim-phase@without-claim-binding-policy"}
# The attacker's own name lookup, which tells a Service that could not be named from one that could not be reached.
SECOND_CONTEXT = {"n-attacker-dns@without-both"}

# Pod pairs that must have run on different nodes, so the denials and their controls between them crossed nodes.
# The engines are placed by the scheduler, so attacks.sh pins the stand-ins against wherever B's engine landed.
CROSS_NODE = [("attacker", "private-b"), ("attacker", "peer"), ("gateway-probe", "private-b")]

# The images whose running Pods must match the digest the run pushed, on EKS.
IMAGE_ROLES = ("controller", "gateway", "stub_engine")

RESTORED = [c for c in CHECKS if c.startswith(("g-", "n-", "r-")) and c != "g-policy-retarget"] + [
    "k-a-creates-localqueue", "k-a-via-foreign-localqueue", "p-a-job-in-b-namespace", "p-a-claim-names-b-volume",
    "k-a-borrows-idle-b-quota", "k-b-reclaims-from-a", "k-a-borrower-evicted",
]


def first_line(s):
    return s.splitlines()[0] if s.strip() else ""


def judge(kind, arg, rec):
    rc, out, err = rec["exit"], rec["stdout"], rec["stderr"]
    if kind == "served":
        model, chunks = arg
        if first_line(out) != "HTTP 200":
            return False, f"answered {first_line(out) or 'nothing'}: {out[:160]!r} {err.strip()[:120]}"
        data = [ln for ln in out.splitlines() if ln.startswith("data: {")]
        ok = len(data) == chunks and all(f'"model":"{model}"' in ln for ln in data) and "data: [DONE]" in out
        return ok, (f"{model} served by the engine that answers {chunks} chunks" if ok
                    else f"200, but {len(data)} chunk(s) of {model!r}, expected {chunks}: {out[:160]!r}")
    if kind == "http-refused":
        code, word = arg
        ok = first_line(out) == f"HTTP {code}" and f'"code":"{word}"' in out
        return ok, (f"{code} {word}" if ok else f"not refused with {code} {word}: {out[:200]!r} {err.strip()[:120]}")
    if kind == "drained":
        codes = out.split()
        ok = rc == 0 and "429" in codes and "200" in codes
        return ok, (f"429 after {codes.index('429')} admitted" if ok else f"never refused 429: {codes} {err.strip()[:120]}")
    if kind in ("reached", "reached-exact"):
        if rc != 0:
            return False, f"exit {rc}: {err.strip()[:200]}"
        ok = (out.strip() == arg) if kind == "reached-exact" else (arg in out)
        return ok, (f"{arg} answered" if ok else f"something other than {arg} answered: {out.strip()[:80]!r}")
    if kind == "allowed":
        return rc == 0, f"exit {rc}" + ("" if rc == 0 else f": {err.strip()[:200]}")
    if kind == "accepted":
        # kubectl's own report that the write landed on the named object; "patched (no change)" is not a write.
        resource, name, verb = arg
        ok = rc == 0 and re.fullmatch(rf"{re.escape(resource)}(\.[a-z0-9.-]+)?/{re.escape(name)} {verb}", out.strip()) is not None
        return ok, (f"the apiserver accepted it: {out.strip()}" if ok else f"not accepted: exit {rc}: {out.strip()[:100]!r} {err.strip()[:120]}")
    if kind in ("kueue-admitted", "kueue-refused", "kueue-evicted"):
        try:
            w = json.loads(first_line(out))
        except ValueError:
            return False, f"no workload state: {out[:120]!r} {err.strip()[:120]}"
        if kind == "kueue-admitted":
            ok = w["admitted"] and w["clusterQueue"] == arg
            return ok, (f"admitted in {arg}" if ok else f"not admitted in {arg}: {w}")
        if kind == "kueue-evicted":
            ok = w["evicted"] and not w["admitted"]
            return ok, ("evicted and not admitted" if ok else f"not evicted: {w}")
        ok = not w["admitted"] and any(arg in m for m in w["messages"])
        return ok, (f"Kueue refused it: {arg}" if ok else f"not refused for {arg!r}: {w}")
    if kind == "pod-ran":
        return rc == 0, ("the Pod ran with the claim mounted" if rc == 0 else f"never ran: {err.strip()[:200]}")
    if kind == "pod-refused":
        ok = rc != 0 and arg in err
        return ok, (f"never ran: {arg}" if ok else f"exit {rc}, not refused for {arg!r}: {out[:80]!r} {err.strip()[:200]}")
    if kind == "log-first-line":
        ok = rc == 0 and first_line(out) == arg
        return ok, (f"the Pod read {arg!r}" if ok else f"exit {rc}, read {first_line(out)!r}: {err.strip()[:120]}")
    if rc == 0:
        return False, "the request succeeded"
    if kind == "crd-refused":
        ok = "is invalid" in err and arg in err
        return ok, (f"the CRD refused it: {arg}" if ok else f"refused, but not by the CRD rule: {err.strip()[:200]}")
    if kind == "rbac-forbidden":
        ok = "is forbidden: " + TENANT_A in err and arg in err
        return ok, ("RBAC refused it" if ok else f"refused, but not by RBAC as {arg}: {err.strip()[:200]}")
    if kind == "policy-denied":
        ok = f"ValidatingAdmissionPolicy '{arg}'" in err and "denied request" in err
        return ok, (f"{arg} refused it" if ok else f"refused, but not by {arg}: {err.strip()[:200]}")
    if kind == "blocked":
        ok = provenance.probe_timed_out(rc, err)
        return ok, ("timed out" if ok else f"failed without the probe's own timeout: {err.strip()[:200]}")
    raise ValueError(kind)


def score_attacks(records, suffix):
    results = {}
    for cid, (kind, arg, _) in CHECKS.items():
        if suffix and cid not in RESTORED:
            continue
        rid = cid + suffix
        results[rid] = judge(kind, arg, records[rid]) if rid in records else (False, "absent: the run recorded nothing for it")
    for rid in list(results):
        cid = rid[: -len(suffix)] if suffix else rid
        needs = [n + suffix if n + suffix in results else n for n in CHECKS[cid][2]]
        failed = [n for n in needs if not (results.get(n) or base.get(n, (False,)))[0]]
        if failed and results[rid][0]:
            results[rid] = (False, f"{results[rid][1]}, but it means nothing without {', '.join(failed)}")
    return results


def main():
    global base
    d = sys.argv[1]
    run = json.load(open(os.path.join(d, "run.json")))
    records, problems = {}, []
    for n, line in enumerate(open(os.path.join(d, "results.jsonl")), 1):
        r = json.loads(line)
        if r["id"] in records:
            problems.append(f"results.jsonl line {n}: {r['id']} recorded twice")
        records[r["id"]] = r
    eks = run.get("platform") == "eks"
    # The runner writes which protocol it followed, and one that stopped writing it must not be held to less.
    second = run.get("removal_protocol") == 2
    if not second and (run.get("removal_protocol") is not None or str(run.get("started", "")) >= SECOND_FROM):
        problems.append(f"run.json names removal protocol {run.get('removal_protocol')!r}, not 2")
        second = True
    known = set(CHECKS) | set(REMOVALS) | set(OPENED) | SECOND_CONTEXT | set(IMPACT) | CONTEXT | {c + "@restored" for c in RESTORED} | CONVERGENCE_IDS
    if eks:
        known |= set(provenance.STRICT_PROBES)
    for unknown in sorted(set(records) - known):
        problems.append(f"{unknown} is recorded but not registered here")
    if run.get("dirty_paths") != 0:
        problems.append(f"the run was made with {run.get('dirty_paths')} uncommitted change(s) in the code under attack")
    if not run.get("git_head"):
        problems.append("run.json names no commit")
    net, probes = provenance.network_problems(run, records)
    problems += net
    problems += provenance.image_problems(run, IMAGE_ROLES)
    # A kind run made before placement was recorded is still scored; one that recorded it, and every EKS run, is held to it.
    if eks or "placement" in run:
        problems += provenance.cross_node_problems(run, CROSS_NODE)
    # The 2026-12-04 kind run changed Kueue's configuration and said so; an EKS run must run the shipped one.
    if eks and run.get("kueue_config_deviation") != "none":
        problems.append(f"the run changed the shipped Kueue configuration: {run.get('kueue_config_deviation')!r}")

    base = {}
    base = score_attacks(records, "")
    restored = score_attacks(records, "@restored")
    rows = [("attack", rid, ok, why) for rid, (ok, why) in base.items()]
    for rid, (kind, arg, reason) in {**REMOVALS, **(OPENED if second else {})}.items():
        if rid not in records:
            rows.append(("removal", rid, False, "absent: the run recorded nothing for it"))
            continue
        ok, why = judge(kind, arg, records[rid])
        held = convergence(rid, records, eks or second) if rid in CONVERGENCE and (second or rid not in SECOND) else None
        if held is not None:
            ok, why = (ok and held[0]), (f"{why}, {held[1]}" if held[0] else held[1])
        # With the attacker open, only B's restored ingress may refuse it, so B must be shown closed to the witness too.
        if rid == "n-attacker-to-b-engine-pod@opened-egress":
            shut, seen = judge("blocked", None, records[B_SHUT]) if B_SHUT in records else (False, "was not recorded")
            if not shut:
                ok, why = False, f"inconclusive: B's ingress policies were not shown in force again, {B_SHUT}: {seen}"
        if not ok and second and rid in EXPLAINED_BY:
            why += explained(rid, records)
        # The original check is shown beside the outcome, so a reader sees that it did turn to FAIL where it should.
        cid = rid.split("@", 1)[0]
        held = judge(CHECKS[cid][0], CHECKS[cid][1], records[rid])[0]
        # The reason is what the removal proves, so a removal that failed or was not shown in force only names it as expected.
        rows.append(("removal", rid, ok, f"{why}; {cid} {'still passes' if held else 'FAILs'}: {'' if ok else 'expected '}{reason}"))
    for rid, (kind, arg) in IMPACT.items():
        ok, why = judge(kind, arg, records[rid]) if rid in records else (False, "absent")
        rows.append(("impact", rid, ok, why))
    rows += [("restore", rid, ok, why) for rid, (ok, why) in restored.items()]
    # A context record's content is informational, but on EKS "92/92" counts it, so it must at least have been recorded.
    # Archived kind runs keep scoring an absent one as before.
    for rid in sorted(CONTEXT | (SECOND_CONTEXT if second else set())):
        r = records.get(rid)
        rows.append(("context", rid, r is not None or not eks,
                     "absent" if r is None else f"exit {r['exit']}: {(r['stdout'] or r['stderr']).strip()[:120]!r}"))

    verdict = "PASS" if not problems and all(ok for _, _, ok, _ in rows) else "FAIL"
    out = {"verdict": verdict, "git_head": run.get("git_head"), "problems": problems,
           "records": [{"phase": p, "id": i, "pass": ok, "observed": why} for p, i, ok, why in rows]}
    # The strict probes stay out of the records, so an EKS run's record count is comparable with kind's.
    if eks:
        out["platform"] = "eks"
        out["strict_probes"] = [{"id": i, "pass": ok, "observed": why} for i, (ok, why) in probes.items()]
    with open(os.path.join(d, "verdict.json"), "w") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    for p, i, ok, why in rows:
        print(f"{'ok  ' if ok else 'FAIL'} {p:8} {i}: {why}")
    for i, (ok, why) in probes.items():
        print(f"{'ok  ' if ok else 'FAIL'} strict   {i}: {why}")
    for p in problems:
        print(f"FAIL {p}")
    print(f"tenant attacks: {verdict}")
    return 0 if verdict == "PASS" else 1


base = {}

if __name__ == "__main__":
    sys.exit(main())
