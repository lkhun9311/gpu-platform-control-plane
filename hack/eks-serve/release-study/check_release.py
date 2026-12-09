#!/usr/bin/env python3
"""Scores one run of the GPU release gate from the evidence run.sh left, against the table the registration fixes.

The registration is hack/eks-serve/release-study/README.md.
The candidates, the model and revision each one renders, and the class each must fall in live here, not in the rows,
so a run that skipped a candidate or failed one for the wrong reason cannot pass by its rows agreeing with themselves.

  --expect gpu            the registered run: every engine on an EKS node of a one-A10G type.
  --expect rehearsal      the same table on kind, where the node must be a kind node, so a rehearsal can never be
                          read as the GPU result.
  --expect corrupted-lkg  a kind run whose saved spec was rewritten to the 7B model: every restore must apply, become
                          Ready and fail on first-content latency alone.
  --derive-bound FILE     prints the TTFT bound v1's evidence sets, or fails when v1 did not pass its ceiling.

The result is one JSON line on stdout.
The exit status is 0 for pass, 1 for fail, 2 for incomplete evidence, and 3 for a crash here.
Incomplete is never a pass and never a fail: a gate whose evidence is missing has shown nothing either way.
Usage: check_release.py --expect gpu|rehearsal|corrupted-lkg --probe PROBE.jsonl SUMMARY.json
"""

import argparse
import json
import math
import statistics
import sys

VLLM_IMAGE = "vllm/vllm-openai@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967"
REV_3B = "aa8e72537993ba99e69dfaafa59ed015b17504d1"
REV_7B = "a09a35458c702b33eeacc393d103063234e8bc28"
REPO_3B = "Qwen/Qwen2.5-3B-Instruct"
REPO_7B = "Qwen/Qwen2.5-7B-Instruct"
# v1 is what every restore must render again, so it is the restore's model too.
V1 = ("qwen25-3b-release-v1", REPO_3B, REV_3B)
# Each candidate, the class its evidence must fall in, and the (served name, repository, revision) its spec renders.
CANDIDATES = {
    "healthy": ("pass", ("qwen25-3b-release-v2", REPO_3B, REV_3B)),
    "ttft-regression": ("ttft", ("qwen25-7b-release-v3", REPO_7B, REV_7B)),
    "never-ready": ("never-ready", ("qwen25-3b-release-v4-badrev", REPO_3B, "0" * 40)),
}
ORDER = list(CANDIDATES)
# What CORRUPT_LKG writes into the saved spec: v1's name on the 7B weights, so the restore applies and is slow.
CORRUPT = (V1[0], REPO_7B, REV_7B)
# v1 must answer inside this ceiling before it may be saved, and every later release inside RATIO times v1's median.
V1_CEILING_MS = 3000
RATIO = 1.5
# What run.sh asks every smoke for; a smoke that asked for less did not check the release the registration describes.
REQUESTS = 3
WARMUP = 1
MAX_TOKENS = 16
PROMPT_CHARS = 40000
# A probe waits at most 10 s, so records further apart than this mean the prober stalled and saw nothing meanwhile.
PROBE_MAX_GAP_S = 15
# Each restore, and v1, must end with this many probes served in a row.
SERVED_TAIL = 3
INCOMPLETE = {"missing", "apply-failed", "unreadable"}


def is_int(v):
    return isinstance(v, int) and not isinstance(v, bool)


def is_num(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool)


def rendered_ok(w, spec):
    """True when the wait saw the pinned image rendered with this spec's repository, served name and revision."""
    name, repo, rev = spec
    args = w.get("renderedArgs")
    return (w.get("renderedImage") == VLLM_IMAGE and isinstance(args, list) and args[:1] == [repo]
            and f"--served-model-name={name}" in args and f"--revision={rev}" in args
            and f"--tokenizer-revision={rev}" in args)


def smoke_reqs(ev, name, bound):
    """The judged requests when the smoke ran whole for this model, bound and prompt, else None."""
    s = ev.get("smoke")
    if not isinstance(s, dict) or ev.get("smokeExit") not in (0, 1) or s.get("model") != name:
        return None
    reqs, warm = s.get("requests"), s.get("warmup")
    if (s.get("requested") != REQUESTS or not isinstance(reqs, list) or len(reqs) != REQUESTS
            or s.get("warmupRequested") != WARMUP or not isinstance(warm, list) or len(warm) != WARMUP
            or s.get("maxTokens") != MAX_TOKENS or s.get("promptChars") != PROMPT_CHARS
            or s.get("ttft_bound_ms") != bound or s.get("causes")
            or not isinstance(s.get("runId"), str) or not s["runId"]):
        return None
    if not all(isinstance(r, dict) for r in reqs + warm):
        return None
    return reqs


def whole(r, name):
    return (r.get("status") == 200 and r.get("done") is True and is_int(r.get("chunks")) and r["chunks"] > 0
            and is_num(r.get("ttft_ms")) and r.get("models") == [name])


def classify(ev, spec, bound):
    """Names what one verify showed: pass, ttft, never-ready, other, or an incomplete class."""
    if not isinstance(ev, dict):
        return "missing"
    if ev.get("applied") is not True:
        return "apply-failed"
    w = ev.get("wait")
    name = spec[0]
    if not isinstance(w, dict) or w.get("readError") is not False or ev.get("model") != name or not is_num(bound):
        return "unreadable"
    reqs = smoke_reqs(ev, name, bound)
    if reqs is None:
        return "unreadable"
    gen = ev.get("generation")
    observed = (is_int(gen) and w.get("wantGeneration") == gen and is_int(w.get("observedGeneration"))
                and w["observedGeneration"] >= gen)
    # Every verdict rests on the controller having rendered this very spec; otherwise the wait watched something else.
    if not observed or not rendered_ok(w, spec) or w.get("renderedNew") is not True:
        return "other"
    if w.get("result") == "timeout":
        # Recreate removes the old engine first, so nothing may have answered with this model at all, warm-up included.
        served = [r for r in reqs + ev["smoke"]["warmup"] if r.get("status") == 200 and name in (r.get("models") or [])]
        if (w.get("replicasConverged") is False and w.get("ready") is False and w.get("newPodStartedUnready") is True
                and is_int(w.get("newPodRestarts")) and w["newPodRestarts"] >= 1 and ev["smokeExit"] == 1
                and not served):
            return "never-ready"
        return "other"
    if (w.get("result") != "ready" or w.get("ready") is not True or w.get("phase") != "Ready"
            or w.get("replicasConverged") is not True):
        return "other"
    if not all(whole(r, name) for r in reqs):
        return "other"
    if ev["smokeExit"] == 0 and ev["smoke"].get("pass") is True and all(not r.get("causes") and r["ttft_ms"] <= bound
                                                                        for r in reqs):
        return "pass"
    # Slow means every judged request was over the bound for that reason alone, so one outlier cannot make a release slow.
    if ev["smokeExit"] == 1 and all(r.get("causes") == ["ttft"] and r["ttft_ms"] > bound for r in reqs):
        return "ttft"
    return "other"


def derive_bound(v1):
    """The bound every release after v1 is held to, or None when v1 did not pass its own ceiling."""
    if classify(v1, V1, V1_CEILING_MS) != "pass":
        return None
    return math.ceil(RATIO * statistics.median(r["ttft_ms"] for r in v1["smoke"]["requests"]))


def generation(ev):
    return ev.get("generation") if isinstance(ev, dict) and is_int(ev.get("generation")) else None


def probe_report(records, problems):
    """Checks the prober's records are whole and in run order, and measures service in each phase."""
    want = ["v1"] + [f"{c}/{k}" for c in ORDER for k in ("candidate", "restore")]
    if not records:
        problems.append("incomplete: the prober left no records")
        return None
    if [r.get("seq") for r in records] != list(range(len(records))):
        problems.append("incomplete: the prober's records are not numbered 0 to n-1, so some are missing")
        return None
    walls = [r.get("wall") for r in records]
    if not all(is_num(t) for t in walls):
        problems.append("incomplete: a probe record has no time")
        return None
    gaps = [b - a for a, b in zip(walls, walls[1:])]
    if gaps and max(gaps) > PROBE_MAX_GAP_S:
        problems.append(f"incomplete: the prober was silent for {max(gaps):.1f} s, longer than {PROBE_MAX_GAP_S} s")
        return None
    # Phases must appear once each, contiguously and in the registered order; a phase seen twice is a rerun mixed in.
    seen = []
    for r in records:
        if not seen or seen[-1] != r.get("phase"):
            seen.append(r.get("phase"))
    if seen != want:
        problems.append(f"incomplete: the prober saw phases {seen}, want {want}")
        return None
    out = {}
    for ph in want:
        rows = [r for r in records if r["phase"] == ph]
        t0 = rows[0]["wall"]
        first_ok = next((r["wall"] - t0 for r in rows if r.get("ok") is True), None)
        longest, start = 0.0, None
        for r in rows + [None]:
            if r is not None and r.get("ok") is not True:
                start = r["wall"] if start is None else start
                continue
            if start is not None:
                end = r["wall"] if r is not None else rows[-1]["wall"]
                longest, start = max(longest, end - start), None
        out[ph] = {"probes": len(rows), "ok": sum(r.get("ok") is True for r in rows),
                   "firstOkAfterS": None if first_ok is None else round(first_ok, 1),
                   "longestUnservedS": round(longest, 1), "spanS": round(rows[-1]["wall"] - t0, 1),
                   "endsServed": len(rows) >= SERVED_TAIL and all(r.get("ok") is True for r in rows[-SERVED_TAIL:])}
    # From a candidate's apply to the first answer of the release after it: what a client saw for that candidate.
    for c in ORDER:
        rows = [r for r in records if r["phase"] in (f"{c}/candidate", f"{c}/restore")]
        # It ends at the first served probe, and at the last record when none was served.
        served_at = next((r["wall"] for r in rows if r.get("ok") is True), rows[-1]["wall"])
        out[c] = {"unservedFromApplyS": round(served_at - rows[0]["wall"], 1)}
    for ph in ["v1"] + [f"{c}/restore" for c in ORDER]:
        if not out[ph]["endsServed"]:
            problems.append(f"{ph} did not end with {SERVED_TAIL} probes served in a row")
    return out


def check(summary, records, expect):
    problems, rows_out = [], []
    if not isinstance(summary, dict):
        return {"expect": expect, "verdict": "incomplete", "problems": ["the summary is not a JSON object"]}
    node = summary.get("node") if isinstance(summary.get("node"), dict) else {}
    pid = node.get("providerID") or ""
    if expect == "gpu":
        if not pid.startswith("aws://") or node.get("instanceType") not in ("g5.xlarge", "g5.2xlarge"):
            problems.append(f"incomplete: v1's engine ran on {pid or 'no recorded node'} ({node.get('instanceType')}), "
                            "not an EKS g5.xlarge or g5.2xlarge")
    elif not pid.startswith("kind://"):
        problems.append(f"incomplete: a {expect} must run on kind, and v1's engine ran on {pid or 'no recorded node'}")
    # Only the corrupted-LKG check reads the flag; a normal score rests on what was observed alone, so a bad restore
    # must be caught there by its evidence, not by the flag that injected it.
    if expect == "corrupted-lkg" and summary.get("corruptLastKnownGood") is not True:
        problems.append(f"corruptLastKnownGood is {summary.get('corruptLastKnownGood')!r}, want True")
    v1 = summary.get("v1")
    bound = derive_bound(v1)
    if bound is None:
        problems.append(f"incomplete: v1 has no passing evidence under its {V1_CEILING_MS} ms ceiling")
    elif summary.get("ttftBoundMs") != bound:
        problems.append(f"ttftBoundMs is {summary.get('ttftBoundMs')!r}, v1's evidence sets {bound}")
    cands = summary.get("candidates")
    names = [r.get("candidate") if isinstance(r, dict) else None for r in cands] if isinstance(cands, list) else None
    if names != ORDER:
        problems.append(f"incomplete: candidates {names}, want exactly {ORDER} in that order")
        cands = []
    restore_spec = CORRUPT if expect == "corrupted-lkg" else V1
    restore_want = "ttft" if expect == "corrupted-lkg" else "pass"
    for row in cands:
        name = row["candidate"]
        want, spec = CANDIDATES[name]
        run = classify(row.get("run"), spec, bound)
        rest = classify(row.get("restore"), restore_spec, bound)
        rows_out.append({"candidate": name, "result": run, "restore": rest})
        for what, got, exp in (("", run, want), ("'s restore", rest, restore_want)):
            if got != exp:
                problems.append(f"{'incomplete: ' if got in INCOMPLETE else ''}{name}{what} showed {got}, want {exp}")
    ids = [ev["smoke"].get("runId") for ev in [v1] + [r.get(k) for r in cands for k in ("run", "restore")]
           if isinstance(ev, dict) and isinstance(ev.get("smoke"), dict)]
    if len(ids) != len(set(ids)):
        problems.append("the same smoke run appears in more than one record")
    gens = [generation(v1)] + [generation(r.get(k)) for r in cands for k in ("run", "restore")]
    if cands and not (all(g is not None for g in gens) and all(a < b for a, b in zip(gens, gens[1:]))):
        problems.append("the releases were not applied at strictly increasing generations, in run order")
    service = probe_report(records, problems)
    incomplete = any(p.startswith("incomplete:") for p in problems)
    verdict = "incomplete" if incomplete else "fail" if problems else "pass"
    return {"expect": expect, "verdict": verdict, "ttftBoundMs": bound, "problems": problems, "rows": rows_out,
            "service": service}


def read_jsonl(path):
    out = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            if line.strip():
                out.append(json.loads(line))
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--expect", choices=["gpu", "rehearsal", "corrupted-lkg"])
    ap.add_argument("--probe")
    ap.add_argument("--derive-bound", metavar="V1_EVIDENCE")
    ap.add_argument("summary", nargs="?")
    a = ap.parse_args()
    if a.derive_bound:
        with open(a.derive_bound, encoding="utf-8") as f:
            bound = derive_bound(json.load(f))
        if bound is None:
            print(f"v1 did not pass under its {V1_CEILING_MS} ms ceiling", file=sys.stderr)
            return 1
        print(bound)
        return 0
    if not a.expect or not a.probe or not a.summary:
        ap.error("--expect, --probe and SUMMARY are required unless --derive-bound is given")
    try:
        with open(a.summary, encoding="utf-8") as f:
            summary = json.load(f)
        records = read_jsonl(a.probe)
    except (OSError, ValueError) as e:
        print(json.dumps({"expect": a.expect, "verdict": "incomplete", "problems": [f"incomplete: unreadable: {e}"]}))
        return 2
    result = check(summary, records, a.expect)
    print(json.dumps(result))
    return {"pass": 0, "fail": 1}.get(result["verdict"], 2)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except SystemExit:
        raise
    except Exception as e:  # noqa: BLE001 -- a crash here must not read as a verdict
        print(f"check_release: internal error {type(e).__name__}: {e}", file=sys.stderr)
        sys.exit(3)
