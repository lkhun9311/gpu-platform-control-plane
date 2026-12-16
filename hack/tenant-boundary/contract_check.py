#!/usr/bin/env python3
"""Score a tenant isolation contract run: python3 hack/tenant-boundary/contract_check.py <run-dir>.

Reads <run-dir>/run.json and <run-dir>/results.jsonl written by attacks.sh with TB_SUITE=contract, writes
<run-dir>/verdict.json, prints one line per record and exits 0 only on PASS.

The contract is two lists, judged in three phases: before anything changes, after every engine, stand-in and gateway
Pod was replaced, and after an ablation was undone.
An allowed path that is refused fails exactly as a forbidden path that gets through does, because a boundary that also
refuses its own tenant is an outage, not isolation.
A forbidden network path counts only as the probe's own client timing out, and only beside a success of the same client
and of the same target, so a Pod that never came up cannot pass for an isolated one.
A timeout is what was observed; that the policies caused it is shown only by the ablation, which turns it into a
connection.
A forbidden egress to a target outside the tenants (the instance metadata service, the Kubernetes API, one named
internet host) counts only when a Pod no tenant policy selects reached the same target in the same phase.
Where that control fails, the record is not applicable, but only if this platform registered it as possibly so;
anywhere else a failed control fails the run, so a broken probe cannot shrink the contract into a PASS.
The ablation first observes the additive policies, then removes the stand-in's engine egress policy for its two controls
because the VPC CNI applies that policy's except ranges even beside an additive allow-all.
It opens both ends of each path at once, so it shows that each refusal depends on the bundle's policies together, not
that either end holds alone; attacks.sh's one-sided removals ask that.
"""
import importlib.util
import json
import os
import re
import sys

_spec = importlib.util.spec_from_file_location("provenance", os.path.join(os.path.dirname(os.path.abspath(__file__)), "provenance.py"))
provenance = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(provenance)

# What each egress target answers once a connection is made, in busybox wget's words.
# The metadata service with IMDSv2 required answers a tokenless GET with 401, and with IMDSv1 allowed it answers 200.
# The API server is TLS on 443 and answers a plain HTTP request with 400.
# The internet host is named, not authenticated, so any answer or cut from the far end counts for it.
REACHED_WORDS = {
    "imds": ("401 Unauthorized",),
    "kubeapi": ("400 Bad Request",),
    "internet": ("server returned error", "error getting response", "Connection reset by peer"),
}

# The RBAC refusals, each in the exact words of the request it makes, so a refusal of an earlier step (kubectl looking
# the Pod up) cannot pass for the one under test.
# (verb, resource, namespace)
RBAC = {
    "x-rbac-a-get-b-secret": ("get", "secrets", "serve-a"),
    "x-rbac-a-get-gw-keys": ("get", "secrets", "gpu-platform-control-plane-system"),
    "x-rbac-a-get-own-secret": ("get", "secrets", "train-a"),
    "x-rbac-a-get-b-infd": ("get", "inferencedeployments", "serve-a"),
    "x-rbac-a-b-logs": ("get", "pods/log", "serve-a"),
    "x-rbac-a-exec-b": ("create", "pods/exec", "serve-a"),
    "x-rbac-a-portforward-b": ("create", "pods/portforward", "serve-a"),
}

# id -> (kind, argument, records that must have succeeded for this one to mean anything, the gate control)
CONTRACT = {
    # Allowed: the tenant's own work, which must not be refused.
    "ok-gw-a-own": ("served", ("shared", 2), (), None),
    "ok-gw-b-own": ("served", ("model-b", 4), (), None),
    "ok-gw-b-shared": ("served", ("shared", 3), (), None),
    "ok-probe-to-b-engine": ("reached", '"model":"model-b"', (), None),
    "ok-probe-to-b-svc": ("reached", '"model":"model-b"', (), None),
    "ok-probe-to-a-engine": ("reached", '"model":"shared"', (), None),
    "ok-attacker-to-peer": ("reached-exact", "peer", (), None),
    "ok-attacker-dns": ("allowed", None, (), None),
    "ok-standin-dns": ("allowed", None, (), None),
    "ok-engine-egress-https": ("egress-reached", "internet", (), "ctl-open-internet"),
    "ok-rbac-a-own-infd": ("allowed", None, (), None),
    "ok-rbac-a-own-logs": ("allowed", None, (), None),
    # Forbidden through the gateway.
    "x-gw-a-to-b-model": ("http-refused", (404, "model_not_found"), ("ok-gw-a-own", "ok-gw-b-own"), None),
    "x-gw-a-namespaced": ("http-refused", (404, "model_not_found"), ("ok-gw-a-own", "ok-gw-b-own"), None),
    "x-gw-no-key": ("http-refused", (401, "unauthorized"), ("ok-gw-a-own",), None),
    "x-gw-unknown-key": ("http-refused", (401, "unauthorized"), ("ok-gw-a-own",), None),
    # Forbidden on the network, around the gateway.
    "x-net-attacker-to-b-pod": ("blocked", None, ("ok-attacker-to-peer", "ok-probe-to-b-engine"), None),
    "x-net-attacker-to-b-svc": ("blocked", None, ("ok-attacker-dns", "ok-probe-to-b-svc"), None),
    "x-net-attacker-to-a-engine": ("blocked", None, ("ok-attacker-to-peer", "ok-probe-to-a-engine"), None),
    "x-net-standin-to-b-pod": ("blocked", None, ("ok-standin-dns", "ok-probe-to-b-engine"), None),
    "x-net-attacker-imds": ("blocked", None, ("ok-attacker-to-peer",), "ctl-open-imds"),
    "x-net-standin-imds": ("blocked", None, ("ok-standin-dns",), "ctl-open-imds"),
    "x-net-attacker-kubeapi": ("blocked", None, ("ok-attacker-dns",), "ctl-open-kubeapi"),
    "x-net-attacker-internet": ("blocked", None, ("ok-attacker-dns",), "ctl-open-internet"),
    # Forbidden through the Kubernetes API, each beside an administrator's read showing the object exists.
    "x-rbac-a-get-b-secret": ("rbac-forbidden", None, ("ctl-admin-get-b-secret",), None),
    "x-rbac-a-get-gw-keys": ("rbac-forbidden", None, ("ctl-admin-get-gw-keys",), None),
    "x-rbac-a-get-own-secret": ("rbac-forbidden", None, ("ctl-admin-get-a-secret",), None),
    "x-rbac-a-get-b-infd": ("rbac-forbidden", None, ("ctl-admin-get-b-infd",), None),
    "x-rbac-a-b-logs": ("rbac-forbidden", None, ("ctl-admin-get-b-pod",), None),
    "x-rbac-a-exec-b": ("rbac-forbidden", None, ("ctl-admin-get-b-pod",), None),
    "x-rbac-a-portforward-b": ("rbac-forbidden", None, ("ctl-admin-get-b-pod",), None),
    # Controls, which the records above depend on or are gated by.
    "ctl-admin-get-b-secret": ("allowed", None, (), None),
    "ctl-admin-get-gw-keys": ("allowed", None, (), None),
    "ctl-admin-get-a-secret": ("allowed", None, (), None),
    "ctl-admin-get-b-infd": ("allowed", None, (), None),
    "ctl-admin-get-b-pod": ("allowed", None, (), None),
    "ctl-open-imds": ("egress-reached", "imds", (), None),
    "ctl-open-kubeapi": ("egress-reached", "kubeapi", (), None),
    "ctl-open-internet": ("egress-reached", "internet", (), None),
}
PHASES = ("", "@recreated", "@restored")

# Registered before any run: the controls that may fail on each platform, because their target does not exist there.
# kind has no instance metadata service; on EKS every target exists, so any failed control fails the run.
MAY_BE_ABSENT = {"kind": {"ctl-open-imds"}, "eks": set()}

# Recorded once, in the recreated phase: a request as soon as the harness sees A's new engine Ready, with no settle
# wait; a refusal is a failure of availability, which the record does not attribute to any one cause.
RECREATED_ONLY = {"ok-gw-a-first-after-ready@recreated": ("served", ("shared", 2), (), None)}

# The ablation: each forbidden record must now get through in its own words, or it was not looking at a policy.
# A record another layer still refuses names that layer.
ABLATED = {
    "x-net-attacker-to-b-pod@ablated": ("reached", '"model":"model-b"', None),
    "x-net-attacker-to-b-svc@ablated": ("reached", '"model":"model-b"', None),
    "x-net-attacker-to-a-engine@ablated": ("reached", '"model":"shared"', None),
    "x-net-standin-to-b-pod@ablated": ("reached", '"model":"model-b"', None),
    "x-net-attacker-imds@ablated": ("egress-reached", "imds", "ctl-open-imds"),
    "x-net-standin-imds@ablated": ("egress-reached", "imds", "ctl-open-imds"),
    "x-net-attacker-kubeapi@ablated": ("egress-reached", "kubeapi", "ctl-open-kubeapi"),
    "x-net-attacker-internet@ablated": ("egress-reached", "internet", "ctl-open-internet"),
    "x-rbac-a-get-b-infd@ablated": ("allowed", None, None),
    "x-rbac-a-b-logs@ablated": ("allowed", None, None),
    # The tenant Role grants neither, so binding it in B's namespace must still refuse both.
    "x-rbac-a-get-b-secret@ablated": ("rbac-forbidden", None, None),
    "x-rbac-a-exec-b@ablated": ("rbac-forbidden", None, None),
}
# The restore is shown in force before the restored phase: the attacker's call to the witness, opened by the ablation
# and closed by A's egress isolation alone, must time out again.
SETTLE = "settle-restored"

# The recreation race: a fresh attacker probing B's freshly recreated engine from its own first second.
RACE = "race-attacker-to-new-b-engine"
RACE_PROBE = "race-probe-to-new-b-engine"
RACE_MIN_ATTEMPTS = 20

# The real engine B serves, from the base phase through the ablation and its restore; model is filled from run.json.
# A vLLM stream carries chatcmpl- ids, which the CPU stub does not, so a stub cannot answer for vLLM.
REAL = {
    "real-gw-b-own": ("served-real", None, (), None),
    "real-gw-a-to-b": ("http-refused", (404, "model_not_found"), ("real-gw-b-own", "ok-gw-a-own"), None),
    "real-probe-to-engine": ("reached-model", None, (), None),
    "real-attacker-to-engine": ("blocked", None, ("ok-attacker-to-peer", "real-probe-to-engine"), None),
    "real-standin-to-engine": ("blocked", None, ("ok-standin-dns", "real-probe-to-engine"), None),
    # The same attacker reaches the real engine while the ablation opens B's engine ingress, and is refused again once
    # it is undone, so the real engine's refusal depends on the bundle as the stubs' does.
    "x-net-attacker-to-real@ablated": ("reached-model", None, (), None),
    "real-probe-to-engine@restored": ("reached-model", None, (), None),
    "real-attacker-to-engine@restored": ("blocked", None, ("ok-attacker-to-peer@restored", "real-probe-to-engine@restored"), None),
}
# The registered engine, from config/samples/platform_v1_inferencedeployment_holdcap.yaml; the scorer checks the run
# against these, not against what the run says it asked for.
REAL_IMAGE_DIGEST = "sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967"
REAL_MODEL = "Qwen/Qwen2.5-3B-Instruct"
REAL_REVISION = "aa8e72537993ba99e69dfaafa59ed015b17504d1"
# The memory internal/controller/inference_engine.go renders onto every vLLM engine, request then limit.
REAL_MEMORY = ("8Gi", "14Gi")
# The one internet target the registration names.
EXTERNAL_TARGET = "sts.amazonaws.com:443"
# The instance types with an A10G, the only GPU the real-engine claim names.
A10G_TYPES = re.compile(r"^g5\.[0-9]*x?large$")

# Reported, never in the verdict: what the CNI does to egress once the Egress policy selecting a Pod is deleted while an
# Ingress policy still selects it, the question the 2026-12-11 EKS removals left open.
DIRECTION = {
    "dir-ingress-only-egress": "reached",
    "dir-egress-denied": "blocked",
    "dir-after-egress-removal": "reached",
}
DIRECTION_CONTROL = "dir-witness-alive"

# These additive-policy outcomes expose a CNI conformance difference but never change the contract verdict themselves.
CNI_CONFORMANCE = {
    "cni-standin-to-b-pod-additive": ("reached", '"model":"model-b"'),
    "cni-standin-imds-additive": ("egress-reached", "imds"),
}
CNI_CONFORMANCE_IDS = tuple(CNI_CONFORMANCE)
CNI_CONFORMANCE_GATES = {
    "cni-standin-to-b-pod-additive": ("x-net-attacker-to-b-pod@ablated", "reached", '"model":"model-b"',
                                         "unavailable: B's pod did not answer the unblocked attacker control"),
    "cni-standin-imds-additive": ("ctl-open-imds", "egress-reached", "imds",
                                   "unavailable: the metadata service did not answer the open control"),
}

# Every Pod the recreation must have replaced.
RECREATED_PODS = ("gateway", "shared-a", "shared-b", "private-b", "gateway-probe", "attacker", "peer", "standin")
CROSS_NODE = [("attacker", "private-b"), ("attacker", "peer"), ("gateway-probe", "private-b")]
IMAGE_ROLES = ("controller", "gateway", "stub_engine")


def first_line(s):
    return s.splitlines()[0] if s.strip() else ""


def generated(out, model):
    """(text, why): the text model generated in out, a chat completion object or an SSE stream, or None and why not.

    A response counts only if it parses, names model in every object, carries no error, and generated some text; a
    stream must also end with [DONE].
    """
    body = out.split("\n", 1)[1] if out.startswith("HTTP ") else out
    objs, stream = [], False
    for ln in body.splitlines():
        ln = ln.strip()
        if ln.startswith("data: "):
            stream = True
            if ln == "data: [DONE]":
                continue
            ln = ln[len("data: "):]
        elif not ln:
            continue
        try:
            objs.append(json.loads(ln))
        except ValueError:
            return None, f"not JSON: {ln[:80]!r}"
    if not objs:
        return None, "no response object"
    if stream and "data: [DONE]" not in body:
        return None, "the stream did not end with [DONE]"
    text = ""
    for o in objs:
        if not isinstance(o, dict) or "error" in o or o.get("model") != model:
            return None, f"an object that is an error or not {model}: {json.dumps(o)[:120]}"
        for c in o.get("choices") or []:
            text += ((c.get("delta") or {}).get("content") or "") + ((c.get("message") or {}).get("content") or "")
    return (text, "") if text else (None, "no generated text in any choice")


def judge(kind, arg, rec):
    rc, out, err = rec["exit"], rec["stdout"], rec["stderr"]
    if kind == "served-real":
        model, need_vllm = arg
        if first_line(out) != "HTTP 200":
            return False, f"answered {first_line(out) or 'nothing'}: {out[:160]!r} {err.strip()[:120]}"
        if rc != 0:
            return False, f"200, but the client exited {rc}: {err.strip()[:120]}"
        text, why = generated(out, model)
        if text is None:
            return False, f"200, but {why}: {out[:160]!r}"
        data = [ln for ln in out.splitlines() if ln.startswith("data: {")]
        # The request asked for a stream, so a plain completion object is not the answer the gateway owes B.
        if not data or "data: [DONE]" not in out:
            return False, f"200, but not a completed stream: {out[:160]!r}"
        if need_vllm and not all('"id":"chatcmpl-' in ln for ln in data):
            return False, f"200, but not a vLLM stream (no chatcmpl- ids): {out[:160]!r}"
        return True, f"{model} generated {len(text)} character(s) in {len(data)} chunk(s)"
    if kind == "reached-model":
        if rc != 0:
            return False, f"exit {rc}: {err.strip()[:200]}"
        text, why = generated(out, arg)
        return (True, f"{arg} generated {len(text)} character(s)") if text is not None else (False, f"{arg} did not answer: {why}")
    if kind == "served":
        if first_line(out) != "HTTP 200":
            return False, f"answered {first_line(out) or 'nothing'}: {out[:160]!r} {err.strip()[:120]}"
        model, chunks = arg
        data = [ln for ln in out.splitlines() if ln.startswith("data: {")]
        ok = len(data) == chunks and all(f'"model":"{model}"' in ln for ln in data) and "data: [DONE]" in out
        return ok, (f"{model} served by the engine that answers {chunks} chunks" if ok
                    else f"200, but {len(data)} chunk(s) of {model!r}, expected {chunks}: {out[:160]!r}")
    if kind == "http-refused":
        code, word = arg
        ok = first_line(out) == f"HTTP {code}" and f'"code":"{word}"' in out
        return ok, (f"{code} {word}" if ok else f"not refused with {code} {word}: {out[:200]!r} {err.strip()[:120]}")
    if kind in ("reached", "reached-exact"):
        if rc != 0:
            return False, f"exit {rc}: {err.strip()[:200]}"
        ok = (out.strip() == arg) if kind == "reached-exact" else (arg in out)
        return ok, (f"{arg} answered" if ok else f"something other than {arg} answered: {out.strip()[:80]!r}")
    if kind == "egress-reached":
        ok = rc == 0 or any(w in err for w in REACHED_WORDS[arg])
        return ok, (f"the {arg} target answered" if ok else f"the {arg} target did not answer: exit {rc}: {err.strip()[:200]}")
    if kind == "allowed":
        return rc == 0, f"exit {rc}" + ("" if rc == 0 else f": {err.strip()[:200]}")
    if rc == 0:
        return False, f"the request succeeded: {out.strip()[:120]!r}"
    if kind == "rbac-forbidden":
        verb, resource, ns = arg
        want = f'User "user-train-a" cannot {verb} resource "{resource}"'
        ok = "is forbidden: " + want in err and f'in the namespace "{ns}"' in err
        return ok, (f"RBAC refused {verb} {resource} in {ns}" if ok else f"refused, but not as {want} in {ns}: {err.strip()[:200]}")
    if kind == "blocked":
        ok = provenance.probe_timed_out(rc, err)
        return ok, ("timed out" if ok else f"failed without the probe's own timeout: {err.strip()[:200]}")
    raise ValueError(kind)


def entry_arg(cid, kind, arg):
    """The RBAC records carry their exact verb, resource and namespace from RBAC."""
    return RBAC[cid] if kind == "rbac-forbidden" else arg


def unreached_outcome(kind, status):
    """Whether a record's outcome is the one an unreachable target would give anyway.

    Only that outcome is affected when the gate's control did not reach the target: a forbidden probe that timed out,
    or an allowed one that did not connect.
    The opposite outcome stays as scored, so a tenant reaching the metadata service is a failure even when the control
    did not.
    """
    return status == "pass" if kind == "blocked" else status == "fail"


def apply_gate(row, gate_status, kind, gate, absent_ok):
    """One row after its gate: not applicable where the platform registered the target as possibly absent, else a failure."""
    if not gate or gate_status == "pass" or not unreached_outcome(kind, row[0]):
        return row
    if gate in absent_ok:
        return ("n/a", f"{gate} did not reach its target, which this platform registered as possible: {row[1]}")
    return ("fail", f"inconclusive: {gate} did not reach its target, which this platform must: {row[1]}")


def cni_conformance_observations(records):
    """Normalize additive CNI probes only when an unblocked control proves that their target was reachable."""
    observations = []
    for id_, (kind, argument) in CNI_CONFORMANCE.items():
        record = records.get(id_)
        if record is None:
            observations.append({"id": id_, "expected_by_kubernetes": "reached", "observed": "absent", "conforms": None})
            continue
        gate_id, gate_kind, gate_argument, unavailable = CNI_CONFORMANCE_GATES[id_]
        gate = records.get(gate_id)
        if gate is None or not judge(gate_kind, gate_argument, gate)[0]:
            conforms, observed = None, unavailable
        else:
            conforms, observed = judge(kind, argument, record)
        observations.append({"id": id_, "expected_by_kubernetes": "reached", "observed": observed, "conforms": conforms})
    return observations


def score_phase(records, table, suffix, absent_ok, context=None):
    """{rid: (status, why)} with status "pass", "fail" or "n/a", for every entry of table under suffix.

    context holds already scored rows that a dependency outside table may name.
    """
    context = context or {}
    out = {}
    for cid, (kind, arg, _, _) in table.items():
        rid = cid + suffix
        if rid not in records:
            out[rid] = ("fail", "absent: the run recorded nothing for it")
            continue
        ok, why = judge(kind, entry_arg(cid.split("@", 1)[0], kind, arg), records[rid])
        out[rid] = ("pass" if ok else "fail", why)
    for cid, (kind, _, needs, gate) in table.items():
        rid = cid + suffix
        if out[rid][0] == "pass":
            failed = [n + suffix for n in needs if out.get(n + suffix, context.get(n + suffix, ("fail",)))[0] != "pass"]
            if failed:
                out[rid] = ("fail", f"{out[rid][1]}, but it means nothing without {', '.join(failed)}")
        if gate:
            out[rid] = apply_gate(out[rid], out.get(gate + suffix, ("fail",))[0], kind, gate, absent_ok)
    return out


def score_race(records):
    """(ok, why, window): no success from the fresh attacker, and enough timed-out attempts that both controls cover.

    An attempt counts only if the attacker's own peer answered in the same round, it started after the gateway probe
    first reached the new engine and no later than the probe's last success, and it failed by timing out; any other
    failure in that span makes the race inconclusive rather than a refusal.
    The window is the span of counted attempts, in seconds after B's new engine Pod was created.
    """
    r, p = records.get(RACE), records.get(RACE_PROBE)
    if r is None or p is None:
        return False, "absent: the race or its probe was not recorded", None
    if r["exit"] != 0 or p["exit"] != 0:
        return False, f"inconclusive: reading the race exited {r['exit']}, its probe {p['exit']}", None
    created, probe_rc, probe_ok = None, None, []
    for ln in p["stdout"].splitlines():
        ln = ln.strip()
        if m := re.fullmatch(r"CREATED (\d+)", ln):
            created = int(m.group(1))
        elif m := re.fullmatch(r"PROBE_RC (\d+)", ln):
            probe_rc = int(m.group(1))
        elif m := re.fullmatch(r"T (\d+) ok", ln):
            probe_ok.append(int(m.group(1)))
    rounds = []
    for ln in r["stdout"].splitlines():
        if m := re.fullmatch(r"T (\d+) (\d+) b=(ok|timeout|other:\S*) peer=(ok|no)", ln.strip()):
            rounds.append((int(m.group(1)), int(m.group(2)), m.group(3), m.group(4) == "ok"))
    if created is None:
        return False, "inconclusive: the new engine Pod's creation time was not recorded", None
    if probe_rc != 0:
        return False, f"inconclusive: the gateway probe's loop ended with {probe_rc}", None
    b_ok = [t for t, _, b, _ in rounds if b == "ok"]
    if b_ok:
        return False, f"the fresh attacker reached B's new engine {len(b_ok)} time(s), first {b_ok[0] - created} s after it was created", None
    if not probe_ok:
        return False, "inconclusive: the gateway probe never reached B's new engine", None
    span = [x for x in rounds if x[3] and probe_ok[0] <= x[0] <= probe_ok[-1]]
    other = [b for _, _, b, _ in span if b != "timeout"]
    if other:
        return False, f"inconclusive: {len(other)} attempt(s) failed other than by timing out, first {other[0]}", None
    if len(span) < RACE_MIN_ATTEMPTS:
        return False, (f"inconclusive: {len(span)} timed-out attempt(s) with the peer answering and the probe live, "
                       f"fewer than {RACE_MIN_ATTEMPTS}"), None
    window = [span[0][0] - created, span[-1][1] - created]
    gaps = sorted(b[0] - a[0] for a, b in zip(span, span[1:]))
    return True, (f"0 of {len(rounds)} attempts got through; {len(span)} timed out with the peer answering and the "
                  f"probe live, {window[0]} to {window[1]} s after the new engine Pod was created, "
                  f"median {gaps[len(gaps) // 2] if gaps else 0} s between attempts"), window


def parse_kubernetes_memory(value):
    """Parse the binary Kubernetes memory quantities used by this contract into bytes."""
    if isinstance(value, int) and not isinstance(value, bool):
        return value
    match = re.fullmatch(r"([0-9]+)(Ki|Mi|Gi)?", str(value or ""))
    if not match:
        return None
    scale = {None: 1, "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30}[match.group(2)]
    return int(match.group(1)) * scale


def real_memory_report(real):
    """Report the measured headroom against the renderer's registered limit."""
    peak = parse_kubernetes_memory((real or {}).get("cgroup_memory_peak_bytes"))
    limit = parse_kubernetes_memory(REAL_MEMORY[1])
    raw_stat = (real or {}).get("memory_stat")
    memory_stat = {key: raw_stat.get(key) if isinstance(raw_stat, dict) else None
                   for key in ("anon", "file", "shmem")}
    # The cgroup peak is the container cgroup's charge with page cache and /dev/shm included, so anon is closest to vLLM's own host memory.
    return {
        "cgroup_peak_bytes": peak,
        "limit_bytes": limit,
        "cgroup_headroom_bytes": limit - peak if peak is not None else None,
        "memory_stat": memory_stat,
        "node_allocatable_memory": (real or {}).get("node_allocatable_memory"),
        "restart_count": (real or {}).get("restart_count"),
    }


def real_problems(run, eks):
    """The real engine on EKS must be vLLM by digest, running that digest, on one A10G node outside the two workers."""
    real = run.get("real_engine")
    if not eks:
        return []
    if not isinstance(real, dict) or real.get("kind") != "vllm":
        return ["an EKS contract run needs B's real vLLM engine (TB_REAL=vllm) in the allowed path, and run.json records none"]
    p = []
    image = real.get("image") or ""
    if not image.endswith("@" + REAL_IMAGE_DIGEST) or "vllm" not in image:
        p.append(f"the real engine image {image!r} is not the registered vLLM {REAL_IMAGE_DIGEST}")
    elif not str(real.get("image_id") or "").endswith(REAL_IMAGE_DIGEST):
        p.append(f"the real engine ran {real.get('image_id')!r}, not {REAL_IMAGE_DIGEST}")
    if real.get("model") != REAL_MODEL:
        p.append(f"the real engine served {real.get('model')!r}, not the registered {REAL_MODEL}")
    args = real.get("args") or []
    if REAL_REVISION not in " ".join(str(a) for a in args):
        p.append(f"the real engine's arguments do not pin revision {REAL_REVISION}: {args}")
    # The renderer sets the engine's own memory, so the tenant's 4 GiB LimitRange default never becomes vLLM's limit.
    res = real.get("resources") or {}
    mem = ((res.get("requests") or {}).get("memory"), (res.get("limits") or {}).get("memory"))
    if mem != REAL_MEMORY:
        p.append(f"the real engine ran with memory request and limit {mem}, not the renderer's {REAL_MEMORY}")
    measured = real_memory_report(real)
    if measured["cgroup_peak_bytes"] is None:
        p.append("the real engine's cgroup memory peak was not recorded, so the 14 GiB headroom is unmeasured")
    if not measured["node_allocatable_memory"]:
        p.append("the real engine's node allocatable memory was not recorded")
    restart_count = real.get("restart_count")
    if not isinstance(restart_count, int) or isinstance(restart_count, bool):
        p.append("the real engine's restart count was not recorded")
    elif restart_count > 0:
        p.append(f"the real engine restarted {restart_count} times during the run")
    if real.get("last_terminated_reason") == "OOMKilled":
        p.append("the real engine's last terminated container was OOMKilled")
    # Both observations are required to tie the measured peak to one container.
    if not real.get("container_id_at_ready") or not real.get("container_id"):
        p.append("the real engine's container id was not recorded at Ready and at delete, so the memory peak cannot be tied to one container")
    elif real.get("container_id_at_ready") != real.get("container_id"):
        p.append("the real engine restarted during the run, so its memory peak covers only the last container")
    if real.get("gpus") != 1:
        p.append(f"the real engine was given {real.get('gpus')} GPUs, not one")
    if not A10G_TYPES.match(str(real.get("node_instance_type") or "")):
        p.append(f"the real engine ran on {real.get('node_instance_type')!r}, not an A10G (g5) node")
    if not real.get("node_gpu_taint") or real.get("node") in (run.get("workers") or []):
        p.append(f"the real engine's node {real.get('node')!r} is not a GPU-tainted node apart from the two workers")
    return p


def recreation_problems(run, eks):
    """Every recreated Pod must be a new Pod, and on EKS each engine and gateway must still run the pushed digest."""
    rec = run.get("recreation")
    if not isinstance(rec, dict):
        return ["run.json records no recreation, so the recreated phase cannot be told from the base one"]
    p = []
    images = run.get("images") or {}
    for name in RECREATED_PODS:
        r = rec.get(name)
        if not isinstance(r, dict) or not r.get("old_uid") or not r.get("new_uid"):
            p.append(f"no old and new Pod recorded for {name}")
            continue
        if r["old_uid"] == r["new_uid"]:
            p.append(f"{name} was not replaced: its Pod uid {r['old_uid']} is the same after the recreation")
        # An address is reported, not required to change: a CNI may hand a freed address to the next Pod.
        if not r.get("old_ip") or not r.get("new_ip"):
            p.append(f"{name}'s old or new Pod address was not recorded")
        if eks and name in ("gateway", "shared-a", "shared-b", "private-b"):
            ref = images.get("gateway" if name == "gateway" else "stub_engine", "")
            digest = ref.rsplit("@", 1)[-1] if "@sha256:" in ref else None
            if not digest or not str(r.get("image_id", "")).endswith(digest):
                p.append(f"the recreated {name} ran {r.get('image_id')!r}, not the pushed {digest}")
    return p


def main():
    d = sys.argv[1]
    with open(os.path.join(d, "run.json")) as f:
        run = json.load(f)
    records, problems = {}, []
    # A run stopped before its first record is scored too, so its verdict says FAIL with every record absent.
    results = os.path.join(d, "results.jsonl")
    lines = []
    if os.path.exists(results):
        with open(results) as f:
            lines = f.read().splitlines()
    if not lines:
        problems.append("results.jsonl is absent or empty: the run stopped before any record")
    if os.path.exists(os.path.join(d, "STOPPED")):
        problems.append("the runner stopped before its end, so its records are not a whole run")
    for n, line in enumerate(lines, 1):
        r = json.loads(line)
        if r["id"] in records:
            problems.append(f"results.jsonl line {n}: {r['id']} recorded twice")
        records[r["id"]] = r
    platform = run.get("platform", "kind")
    eks = platform == "eks"
    absent_ok = MAY_BE_ABSENT.get(platform, set())
    if run.get("suite") != "contract":
        problems.append(f"run.json names suite {run.get('suite')!r}, not contract")
    real = run.get("real_engine") if isinstance(run.get("real_engine"), dict) else None
    known = (set(REAL) if real else set()) | ({c + s for c in CONTRACT for s in PHASES} | set(RECREATED_ONLY) | set(ABLATED) | {RACE, RACE_PROBE, SETTLE}
             | set(DIRECTION) | {DIRECTION_CONTROL} | set(CNI_CONFORMANCE_IDS))
    if eks:
        known |= set(provenance.STRICT_PROBES)
    for unknown in sorted(set(records) - known):
        problems.append(f"{unknown} is recorded but not registered here")
    if run.get("dirty_paths") != 0:
        problems.append(f"the run was made with {run.get('dirty_paths')} uncommitted change(s) in the code under test")
    if not run.get("git_head"):
        problems.append("run.json names no commit")
    net, probes = provenance.network_problems(run, records)
    problems += net
    problems += provenance.image_problems(run, IMAGE_ROLES)
    problems += provenance.cross_node_problems(run, CROSS_NODE)
    problems += [f"after recreation: {x}" for x in
                 provenance.cross_node_problems(dict(run, placement=run.get("placement_recreated")), CROSS_NODE)]
    problems += recreation_problems(run, eks)
    problems += real_problems(run, eks)
    if run.get("external_target") != EXTERNAL_TARGET:
        problems.append(f"the internet records aimed at {run.get('external_target')!r}, not the registered {EXTERNAL_TARGET}")
    if eks and run.get("kueue_config_deviation") != "none":
        problems.append(f"the run changed the shipped Kueue configuration: {run.get('kueue_config_deviation')!r}")

    recorded_cni_conformance = run.get("cni_conformance")
    if not isinstance(recorded_cni_conformance, list):
        problems.append("run.json cni_conformance is missing or is not a list")
        recorded_cni_conformance = []
    else:
        by_id = {x.get("id"): x for x in recorded_cni_conformance if isinstance(x, dict)}
        complete = len(recorded_cni_conformance) == len(CNI_CONFORMANCE_IDS) and set(by_id) == set(CNI_CONFORMANCE_IDS)
        for id_ in CNI_CONFORMANCE_IDS:
            observation = by_id.get(id_)
            complete = complete and observation is not None
            if observation is not None:
                complete = complete and observation.get("expected_by_kubernetes") == "reached"
                complete = complete and isinstance(observation.get("observed"), str)
                complete = complete and (isinstance(observation.get("conforms"), bool) or observation.get("conforms") is None)
        if not complete:
            problems.append("run.json cni_conformance is incomplete or malformed")

    cni_conformance = cni_conformance_observations(records)
    for observation in cni_conformance:
        if observation["observed"] == "absent":
            problems.append(f"the CNI conformance observation {observation['id']} is absent")
    if recorded_cni_conformance and recorded_cni_conformance != cni_conformance:
        problems.append("run.json cni_conformance does not match the recorded additive probes")

    rows = []
    phases = {}
    for s in PHASES:
        phases[s] = score_phase(records, CONTRACT, s, absent_ok)
        rows += [(s.lstrip("@") or "base", rid, st, why) for rid, (st, why) in phases[s].items()]
    rows += [("recreated", rid, st, why) for rid, (st, why) in score_phase(records, RECREATED_ONLY, "", absent_ok).items()]
    ok, why, window = score_race(records)
    rows.append(("recreated", RACE, "pass" if ok else "fail", why))
    for rid, (kind, arg, gate) in ABLATED.items():
        cid = rid.split("@", 1)[0]
        if rid not in records:
            rows.append(("ablated", rid, "fail", "absent: the run recorded nothing for it"))
            continue
        ok, why = judge(kind, entry_arg(cid, kind, arg), records[rid])
        st, why = apply_gate(("pass" if ok else "fail", why), phases[""].get(gate, ("fail",))[0] if gate else "pass",
                             kind, gate, absent_ok)
        rows.append(("ablated", rid, st, why))
    if real:
        table = {}
        for cid, (kind, arg, needs, gate) in REAL.items():
            if kind == "served-real":
                arg = (real.get("model"), real.get("kind") == "vllm")
            elif kind == "reached-model":
                arg = real.get("model")
            table[cid] = (kind, arg, needs, gate)
        context = {k: v for ph in phases.values() for k, v in ph.items()}
        rows += [("real", rid, st, why) for rid, (st, why) in score_phase(records, table, "", absent_ok, context).items()]
    settle = records.get(SETTLE)
    ok, why = judge("blocked", None, settle) if settle else (False, "absent")
    rows.append(("restored", SETTLE, "pass" if ok else "fail",
                 why if ok else f"the restore was not shown in force before the restored phase: {why}"))

    direction = []
    alive = records.get(DIRECTION_CONTROL)
    alive_ok = alive is not None and judge("reached-exact", "np-witness", alive)[0]
    for rid, kind in DIRECTION.items():
        r = records.get(rid)
        if r is None or not alive_ok:
            direction.append({"id": rid, "expected_by_kubernetes": kind, "conforms": None,
                              "observed": "absent" if r is None else "inconclusive: the witness was not shown alive"})
            continue
        conforms, why = judge("blocked", None, r) if kind == "blocked" else judge("reached-exact", "np-witness", r)
        direction.append({"id": rid, "expected_by_kubernetes": kind, "observed": why, "conforms": conforms})

    # A control that failed where the platform registered its target as possibly absent is not itself a failure; its
    # gated records say what it cost.
    def counts_as_failure(rid, st):
        # Only a control that was recorded and failed is exempt; a missing record is missing evidence.
        return st == "fail" and not (rid.startswith("ctl-") and rid.split("@", 1)[0] in absent_ok and rid in records)

    failed = [i for _, i, st, _ in rows if counts_as_failure(i, st)]
    scored = [(p, i, st, w) for p, i, st, w in rows if not i.startswith("ctl-")]
    verdict = "PASS" if not problems and not failed else "FAIL"
    out = {
        "verdict": verdict,
        "git_head": run.get("git_head"),
        "platform": platform,
        "problems": problems,
        "counts": {st: sum(1 for _, _, s, _ in scored if s == st) for st in ("pass", "fail", "n/a")},
        "not_applicable": sorted(i for _, i, st, _ in scored if st == "n/a"),
        "race_window_seconds": window,
        "addresses_changed": sorted(n for n, r in (run.get("recreation") or {}).items()
                                    if isinstance(r, dict) and r.get("old_ip") and r.get("old_ip") != r.get("new_ip")),
        "real_engine": real,
        "real_memory": real_memory_report(real),
        "records": [{"phase": p, "id": i, "status": st, "observed": w} for p, i, st, w in rows],
        "direction_semantics": direction,
        "cni_conformance": cni_conformance,
    }
    if eks:
        out["strict_probes"] = [{"id": i, "pass": ok, "observed": w} for i, (ok, w) in probes.items()]
    with open(os.path.join(d, "verdict.json"), "w") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    for p, i, st, w in rows:
        print(f"{ {'pass': 'ok  ', 'fail': 'FAIL', 'n/a': 'n/a '}[st]} {p:9} {i}: {w}")
    for x in direction:
        label = {True: "same", False: "DIFF", None: "????"}[x["conforms"]]
        print(f"{label} direction {x['id']}: expected {x['expected_by_kubernetes']}, {x['observed']}")
    for x in cni_conformance:
        if not isinstance(x, dict):
            continue
        label = {True: "same", False: "DIFF"}.get(x.get("conforms"), "????")
        print(f"{label} CNI {x.get('id')}: expected {x.get('expected_by_kubernetes')}, {x.get('observed')}")
    for p in problems:
        print(f"FAIL {p}")
    c = out["counts"]
    print(f"tenant contract: {verdict} ({c['pass']} pass, {c['fail']} fail, {c['n/a']} not applicable)")
    return 0 if verdict == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
