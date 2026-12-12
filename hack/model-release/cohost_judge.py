"""Scores the EKS co-host release cell (eks-cohost-cell.sh) from the files it wrote, with no cluster.

The registration is docs/superpowers/specs/2026-12-12-cohost-release-registration.md; this file is its rules in code,
so a run directory can be re-scored by anyone, and a rule that is not here is not part of the verdict.
Missing evidence fails a criterion; nothing passes because a file was absent.
"""

import json
import math
import os
import sys

# The co-host profile's 3 GiB cache over the model's 36,864 bytes a token (internal/controller/cohost_sizing.go).
KV_TOKENS_EXPECTED = (3 << 30) // 36864
KV_TOLERANCE = 0.01
ROUNDS = 3
# The memory reads the cell takes: the stable alone, each canary beside it, each promoted stable beside its canary,
# and each reset stable.
EXPECTED_READS = {"stable-alone": 1, "canary": 2 * ROUNDS, "stable": ROUNDS, "reset": ROUNDS}
# While two engines are resident the card must hold clearly more than the lone engine did.
# 1.5 times is a floor one engine and its allocator's slack cannot reach, and two engines of one profile exceed.
TWO_ENGINE_FLOOR = 1.5
# The gate's registered thresholds (hack/model-release/gate.py DEFAULTS); a record judged under others is not this run.
TTFT_RATIO = 1.25
TTFT_SLACK_MS = 50.0
TTFT_SLO_MS = 1000.0
BASELINE_OK_FLOOR = 0.99


def _read(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return None


def memory_findings(records):
    """E1: every expected read on one card, each with the cache the profile sized, two engines visibly resident."""
    if not isinstance(records, list) or not records:
        return ["no engine memory record was written, so the fit was not observed"]
    out = []
    roles = {}
    for r in records:
        roles[r.get("role")] = roles.get(r.get("role"), 0) + 1
    for role, n in EXPECTED_READS.items():
        if roles.get(role, 0) != n:
            out.append(f"{roles.get(role, 0)} memory reads of role {role}, the cell takes {n}")
    uuids = {r.get("uuid") for r in records}
    if len(uuids) != 1 or None in uuids or "" in uuids:
        out.append(f"the engines report GPUs {sorted(map(str, uuids))}, not one card")
    for r in records:
        kv = r.get("kvTokens")
        if not isinstance(kv, int) or abs(kv - KV_TOKENS_EXPECTED) > KV_TOLERANCE * KV_TOKENS_EXPECTED:
            out.append(f"{r.get('pod')} ({r.get('role')}): KV cache {kv} tokens, the profile sizes {KV_TOKENS_EXPECTED}")
        used, total = r.get("memoryUsedMiB"), r.get("memoryTotalMiB")
        if not (isinstance(used, int) and isinstance(total, int) and 0 < used <= total):
            out.append(f"{r.get('pod')} ({r.get('role')}): card memory {used} of {total} MiB was not read")
    alone = [r.get("memoryUsedMiB") for r in records if r.get("role") == "stable-alone"]
    if alone and isinstance(alone[0], int):
        for r in records:
            used = r.get("memoryUsedMiB")
            if r.get("role") in ("canary", "stable") and isinstance(used, int) and used < TWO_ENGINE_FLOOR * alone[0]:
                out.append(f"{r.get('pod')} ({r.get('role')}): {used} MiB in use is not two engines beside {alone[0]}")
    return out


def restart_findings(restarts):
    """An engine that restarted or was killed for memory is the fit failing, so it fails the cell and is not INVALID."""
    if not isinstance(restarts, dict) or not restarts.get("counts"):
        return ["no restart inventory was written, so a restart could not be ruled out"]
    counts = restarts.get("counts", {})
    oom = restarts.get("oomKilled", [])
    return [f"{pod}: {n} restarts{' (OOMKilled)' if pod in oom else ''}" for pod, n in sorted(counts.items()) if n] + \
           [f"{pod}: OOMKilled" for pod in oom if not counts.get(pod)]


def baseline_findings(summary):
    """E2: the lone engine answered the window's load, so its latency is a figure and not an empty quantile."""
    if not isinstance(summary, dict) or not summary.get("rows"):
        return ["no single-engine baseline was recorded"]
    out = []
    if summary.get("ok", 0) < BASELINE_OK_FLOOR * summary["rows"]:
        out.append(f"the baseline answered {summary.get('ok')} of {summary['rows']} requests")
    if not isinstance(summary.get("ttftP99Ms"), (int, float)):
        out.append("the baseline has no first-content p99")
    return out


def _guard_ok(g):
    return isinstance(g, dict) and g.get("rule") == "cohost-recreate" and g.get("passed") is True


def round_findings(rec, kind):
    """E3 for a good round, E4 for a bad one; rec is the round's release-record.json."""
    if not isinstance(rec, dict):
        return ["no release record"]
    d = rec.get("driver") or {}
    out = []
    want = "promote" if kind == "good" else "rollback"
    if rec.get("verdict") != want:
        out.append(f"verdict {rec.get('verdict')} {[r.get('code') for r in rec.get('reasons', [])]}, want {want}")
    if not str(d.get("recheck", "")).startswith("ok:"):
        out.append(f"the verdict was not recomputed from the rows: {str(d.get('recheck'))[:200]}")
    t = rec.get("thresholds") or {}
    if (t.get("ttftRatio"), t.get("ttftSlackMs"), t.get("ttftSloMs")) != (TTFT_RATIO, TTFT_SLACK_MS, TTFT_SLO_MS):
        out.append(f"judged under thresholds {t}, not the registered ones")
    if d.get("action") != ("promote" if kind == "good" else "remove-canary"):
        out.append(f"action {d.get('action')}")
    if not _guard_ok(d.get("guard")):
        out.append("the action's guard did not pass the cohost-recreate rule: "
                   + json.dumps(d.get("guard"), sort_keys=True)[:300])
    # The guard must span the start, with stable answers before and after it, not only report no failures.
    if not _guard_ok(d.get("canaryStartGuard")):
        out.append("the guard over the canary's start did not pass: "
                   + json.dumps(d.get("canaryStartGuard"), sort_keys=True)[:300])
    arms = rec.get("arms") or {}
    stable = (arms.get("stable") or {}).get("ttftP99Ms")
    canary = (arms.get("canary") or {}).get("ttftP99Ms")
    if kind == "good":
        if not (d.get("rollout") or {}).get("rolled"):
            out.append("the stable Deployment did not roll to the candidate")
    else:
        # Recomputed from the arms, not read from the record's flag: the canary slower than the stable beside it.
        if not (isinstance(stable, (int, float)) and isinstance(canary, (int, float))
                and canary > stable * TTFT_RATIO + TTFT_SLACK_MS):
            out.append(f"canary p99 {canary} ms is not above 1.25 x stable p99 {stable} ms + 50 ms")
        if not any(r.get("code") == "canary-ttft-regression" for r in rec.get("reasons", [])):
            out.append("the roll-back was not for canary-ttft-regression")
        if not (isinstance(stable, (int, float)) and stable <= TTFT_SLO_MS):
            out.append(f"the stable arm's p99 {stable} ms was not within the {TTFT_SLO_MS} ms SLO")
        if d.get("stableUntouched") is not True:
            out.append("the stable object changed during a roll-back")
    return out


def judge(run_dir):
    findings = {}
    findings["E1-memory"] = memory_findings(_read(os.path.join(run_dir, "memory.json")))
    findings["E1-restarts"] = restart_findings(_read(os.path.join(run_dir, "restarts.json")))
    findings["E2-baseline"] = baseline_findings(_read(os.path.join(run_dir, "baseline", "summary.json")))
    for i in range(1, ROUNDS + 1):
        for kind in ("good", "bad"):
            name = f"{kind}-{i}"
            findings[name] = round_findings(_read(os.path.join(run_dir, name, "release-record.json")), kind)
    gitops = _read(os.path.join(run_dir, "gitops", "check.json"))
    findings["E5-gitops"] = [] if isinstance(gitops, dict) and gitops.get("passed") is True else \
        [f"the release history is not the registered one: {json.dumps(gitops, sort_keys=True)[:300]}"]
    stopped = _read(os.path.join(run_dir, "stopped.json"))
    findings["stopped"] = [stopped["stopped"]] if isinstance(stopped, dict) and stopped.get("stopped") else []
    external = _read(os.path.join(run_dir, "external.json"))
    # A node that left Ready voids the run, unless an engine restarted or was OOMKilled.
    # That is the sizing failing, and the registration counts it against the cell whatever else happened.
    if isinstance(external, dict) and external.get("events") and not findings["E1-restarts"]:
        verdict = "INVALID"
    else:
        verdict = "FAIL" if any(findings.values()) else "PASS"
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
