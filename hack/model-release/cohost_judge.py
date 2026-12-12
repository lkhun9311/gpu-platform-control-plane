"""Scores the EKS co-host release cell (eks-cohost-cell.sh) from the files it wrote, with no cluster.

The registration is docs/superpowers/specs/2026-12-12-cohost-release-registration.md; this file is its rules in code,
so a run directory can be re-scored by anyone, and a rule that is not here is not part of the verdict.
"""

import json
import math
import os
import sys

# The co-host profile's 3 GiB cache over the model's 36,864 bytes a token (internal/controller/cohost_sizing.go).
KV_TOKENS_EXPECTED = (3 << 30) // 36864
KV_TOLERANCE = 0.01
ROUNDS = 3


def _read(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return None


def memory_findings(records):
    """E1: both engines on one card, each with the cache the profile sized, and nothing restarted on its own."""
    out = []
    if not records:
        return ["no engine memory record was written, so the fit was not observed"]
    uuids = {r.get("uuid") for r in records}
    if len(uuids) != 1 or None in uuids:
        out.append(f"the engines report GPUs {sorted(map(str, uuids))}, not one card")
    for r in records:
        kv = r.get("kvTokens")
        if not isinstance(kv, int) or abs(kv - KV_TOKENS_EXPECTED) > KV_TOLERANCE * KV_TOKENS_EXPECTED:
            out.append(f"{r.get('pod')}: KV cache {kv} tokens, the profile sizes {KV_TOKENS_EXPECTED}")
        used, total = r.get("memoryUsedMiB"), r.get("memoryTotalMiB")
        if not (isinstance(used, int) and isinstance(total, int) and used <= total):
            out.append(f"{r.get('pod')}: card memory {used} of {total} MiB was not read")
    return out


def restart_findings(restarts):
    """An engine that restarted or was killed for memory is the fit failing, so it fails the cell and is not INVALID."""
    if not isinstance(restarts, dict):
        return ["no restart record was written"]
    return [f"{pod}: {n} restarts{' (OOMKilled)' if pod in restarts.get('oomKilled', []) else ''}"
            for pod, n in sorted(restarts.get("counts", {}).items()) if n] + \
           [f"{pod}: OOMKilled" for pod in restarts.get("oomKilled", []) if not restarts.get("counts", {}).get(pod)]


def round_findings(rec, kind):
    """E3 for a good round, E4 for a bad one; rec is the round's release-record.json."""
    if not isinstance(rec, dict):
        return ["no release record"]
    d = rec.get("driver") or {}
    out = []
    want = "promote" if kind == "good" else "rollback"
    if rec.get("verdict") != want:
        out.append(f"verdict {rec.get('verdict')} {[r.get('code') for r in rec.get('reasons', [])]}, want {want}")
    if d.get("action") != ("promote" if kind == "good" else "remove-canary"):
        out.append(f"action {d.get('action')}")
    guard = d.get("guard") or {}
    if not (guard.get("rule") == "cohost-recreate" and guard.get("passed") is True):
        out.append(f"the action's guard did not pass the cohost-recreate rule: {json.dumps(guard, sort_keys=True)[:300]}")
    start = d.get("canaryStartGuard") or {}
    if not (start.get("rows", 0) > 0 and start.get("failures") == 0):
        out.append(f"while the canary started, {start.get('failures')} of {start.get('rows')} stable requests failed")
    if kind == "good":
        if not (d.get("rollout") or {}).get("rolled"):
            out.append("the stable Deployment did not roll to the candidate")
    else:
        reasons = [r for r in rec.get("reasons", []) if r.get("code") == "canary-ttft-regression"]
        if not (reasons and reasons[0].get("relative") is True):
            out.append("the roll-back was not for a canary slower than the stable beside it")
        stable = ((rec.get("arms") or {}).get("stable") or {}).get("ttftP99Ms")
        slo = (rec.get("thresholds") or {}).get("ttftSloMs")
        if not (isinstance(stable, (int, float)) and isinstance(slo, (int, float)) and stable <= slo):
            out.append(f"the stable arm's p99 {stable} ms was not within the {slo} ms SLO, so the card was not healthy")
        if d.get("stableUntouched") is not True:
            out.append("the stable object changed during a roll-back")
    return out


def judge(run_dir):
    findings = {}
    findings["E1-memory"] = memory_findings(_read(os.path.join(run_dir, "memory.json")) or []) + \
        restart_findings(_read(os.path.join(run_dir, "restarts.json")))
    baseline = _read(os.path.join(run_dir, "baseline", "summary.json"))
    findings["E2-baseline"] = [] if isinstance(baseline, dict) and baseline.get("rows", 0) > 0 else \
        ["no single-engine baseline was recorded"]
    for kind in ("good", "bad"):
        for i in range(1, ROUNDS + 1):
            name = f"{kind}-{i}"
            findings[name] = round_findings(_read(os.path.join(run_dir, name, "release-record.json")), kind)
    gitops = _read(os.path.join(run_dir, "gitops", "check.json"))
    findings["E5-gitops"] = [] if isinstance(gitops, dict) and gitops.get("passed") is True else \
        [f"the release history is not the registered one: {json.dumps(gitops, sort_keys=True)[:300]}"]
    external = _read(os.path.join(run_dir, "external.json"))
    if isinstance(external, dict) and external.get("events"):
        verdict = "INVALID"
    else:
        verdict = "PASS" if not any(findings.values()) else "FAIL"
    return {"verdict": verdict, "findings": findings, "external": external,
            "kvTokensExpected": KV_TOKENS_EXPECTED, "rounds": ROUNDS}


def summarise_baseline(rows_path):
    """The single-engine baseline's rows as the figures the report sets each window's stable arm against."""
    with open(rows_path, encoding="utf-8") as f:
        rows = [json.loads(line) for line in f if line.strip()]
    ok = [r for r in rows if (r.get("diag") or {}).get("status") == 200 and r.get("done")]
    ttft = sorted(r["diag"]["firstContentMs"] for r in ok
                  if isinstance((r.get("diag") or {}).get("firstContentMs"), (int, float)))

    def q(p):
        return ttft[max(math.ceil(p * len(ttft)), 1) - 1] if ttft else None

    def tokens(key):
        return sorted({(r.get("usage") or {}).get(key) for r in ok} - {None})

    return {"rows": len(rows), "ok": len(ok), "ttftP50Ms": q(0.5), "ttftP99Ms": q(0.99),
            "promptTokens": tokens("prompt_tokens"), "completionTokens": tokens("completion_tokens")}


def main(argv):
    if len(argv) == 3 and argv[1] == "--summarise-baseline":
        print(json.dumps(summarise_baseline(argv[2]), sort_keys=True))
        return 0
    if len(argv) != 2:
        print("usage: cohost_judge.py RUN_DIR | --summarise-baseline ROWS", file=sys.stderr)
        return 2
    out = judge(argv[1])
    print(json.dumps(out, indent=2, sort_keys=True))
    return 0 if out["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
