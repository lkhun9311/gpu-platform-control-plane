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
  --cards 1|2             the one-card run (releases/, Recreate), or the two-card run (releases-surge/, Surge), whose
                          claim adds that no probe failed in any phase after v1, which must itself end served.

The result is one JSON line on stdout.
The exit status is 0 for pass, 1 for fail, 2 for incomplete evidence, and 3 for a crash here.
Incomplete is never a pass and never a fail: a gate whose evidence is missing has shown nothing either way.
Usage: check_release.py --expect gpu|rehearsal|corrupted-lkg [--cards 1|2] --probe PROBE.jsonl SUMMARY.json
"""

import argparse
import hashlib
import json
import math
import statistics
import sys

VLLM_IMAGE = "vllm/vllm-openai@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967"
REV_3B = "aa8e72537993ba99e69dfaafa59ed015b17504d1"
REV_7B = "a09a35458c702b33eeacc393d103063234e8bc28"
# The parent commit of REV_3B, which differs from it only in README.md: the two-card healthy candidate's revision.
REV_3B_PARENT = "82f42baa094a9600e39ccd80d34058aeeb3abbc1"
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
RECREATE = {"type": "Recreate"}
# The two-card run keeps one served name, as clients ask for one, so the releases differ by revision and weights.
SURGE_NAME = "qwen25-release"
SURGE = {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 1, "maxUnavailable": 0}}
TABLES = {
    1: {"v1": V1, "candidates": CANDIDATES, "corrupt": CORRUPT, "strategy": RECREATE},
    2: {"v1": (SURGE_NAME, REPO_3B, REV_3B),
        "candidates": {"healthy": ("pass", (SURGE_NAME, REPO_3B, REV_3B_PARENT)),
                       "ttft-regression": ("ttft", (SURGE_NAME, REPO_7B, REV_7B)),
                       "never-ready": ("never-ready", (SURGE_NAME, REPO_3B, "0" * 40))},
        "corrupt": (SURGE_NAME, REPO_7B, REV_7B), "strategy": SURGE},
}
# lib.sh's RELEASE_WAIT_S: a paid never-ready verdict must have watched the whole registered wait.
WAIT_S = 900
GPU_TYPES = ("g5.xlarge", "g5.2xlarge")
# The node group hack/eks-gitops-session.sh sizes for two cards, and for any On-Demand card, of the priced type.
TWO_CARD_NODEGROUP = "gpu"
# How the session may buy the cards (RELEASE_CAPACITY); a summary that names none predates the choice and was Spot.
CAPACITIES = ("SPOT", "ON_DEMAND")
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


def classify(ev, spec, bound, t=None, expect="rehearsal", answered=False):
    """Names what one verify showed: pass, ttft, never-ready, other, or an incomplete class.

    t is the table of the run's card count, and answered says whether a probe in the phase was served with spec's
    model, which in the one-card run only the candidate itself could have done.
    """
    t = t or TABLES[1]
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
    # The rollout the run registered: Recreate for one card, a one-engine surge for two.
    if w.get("renderedStrategy") != t["strategy"]:
        return "other"
    if w.get("result") == "timeout":
        waited = w.get("waitedSeconds")
        if not is_int(waited) or waited <= 0 or (expect == "gpu" and waited != WAIT_S):
            return "unreadable"
        unready = (w.get("replicasConverged") is False and w.get("ready") is False
                   and w.get("newPodStartedUnready") is True and w.get("newPodReadySeen") is False
                   and is_int(w.get("newPodRestarts")) and w["newPodRestarts"] >= 1)
        if t["strategy"] == SURGE:
            # The surge keeps the old engine, which answers under the same name, so the smoke must pass on it.
            if unready and ev["smokeExit"] == 0 and all(whole(r, name) and r["ttft_ms"] <= bound for r in reqs):
                return "never-ready"
            return "other"
        # Recreate removes the old engine first, so nothing may have answered with this model at all: not the smoke,
        # its warm-up, or any probe in the phase.
        served = [r for r in reqs + ev["smoke"]["warmup"] if r.get("status") == 200 and name in (r.get("models") or [])]
        if unready and ev["smokeExit"] == 1 and not served and not answered:
            return "never-ready"
        return "other"
    if (w.get("result") != "ready" or w.get("ready") is not True or w.get("phase") != "Ready"
            or w.get("replicasConverged") is not True or w.get("newPodReadySeen") is not True):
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


def derive_bound(v1, cards=1):
    """The bound every release after v1 is held to, or None when v1 did not pass its own ceiling."""
    t = TABLES[cards]
    if classify(v1, t["v1"], V1_CEILING_MS, t) != "pass":
        return None
    return math.ceil(RATIO * statistics.median(r["ttft_ms"] for r in v1["smoke"]["requests"]))


def generation(ev):
    return ev.get("generation") if isinstance(ev, dict) and is_int(ev.get("generation")) else None


def probe_report(records, problems, cards=1):
    """Checks the prober's records are whole and in run order, and measures service in each phase."""
    want = ["v1"] + [f"{c}/{k}" for c in ORDER for k in ("candidate", "restore")]
    if not records or not all(isinstance(r, dict) for r in records):
        problems.append("incomplete: the prober left no records, or a line that is not a record")
        return None
    end = records[-1]
    if end.get("end") is not True or end.get("records") != len(records) - 1:
        problems.append("incomplete: the prober's records do not end with its end record, so the file may be cut short")
        return None
    records = records[:-1]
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
    # From the first probe labelled with a candidate's phase to the first probe answered in that phase or its restore's.
    # The runner relabels before it applies, but the prober reads the label on its own clock, so that first probe may
    # be sent before or after the apply: this is an interval between probe send times, not one from the apply.
    # A never-ready candidate whose restore served reports answered, and its interval runs through the restore.
    # With no answer in either phase it is a lower bound, to the last probe sent.
    for c in ORDER:
        rows = [r for r in records if r["phase"] in (f"{c}/candidate", f"{c}/restore")]
        first = next((r for r in rows if r.get("ok") is True), None)
        out[c] = {"unservedFromPhaseStartS": round((first or rows[-1])["wall"] - rows[0]["wall"], 1),
                  "answered": first is not None}
    for ph in ["v1"] + [f"{c}/restore" for c in ORDER]:
        if not out[ph]["endsServed"]:
            problems.append(f"{ph} did not end with {SERVED_TAIL} probes served in a row")
    # The two-card claim: once v1 served, no probe failed through every release that followed.
    if cards == 2:
        later = [r for r in records if r["phase"] != "v1"]
        failed = [r for r in later if r.get("ok") is not True]
        out["releasesFailedProbes"] = len(failed)
        out["releasesProbes"] = len(later)
        if failed:
            first = failed[0]
            problems.append(f"{len(failed)} of {len(later)} probes failed during the releases, the first in "
                            f"{first.get('phase')} (status {first.get('status')}, causes {first.get('causes')})")
    return out


def expected_args(v1_args, spec):
    """v1's rendered arguments with the repository, served name and revisions of spec in their places."""
    name, repo, rev = spec
    out = [repo] + list(v1_args[1:])
    for i, a in enumerate(out):
        for flag, v in (("--served-model-name=", name), ("--revision=", rev), ("--tokenizer-revision=", rev)):
            if a.startswith(flag):
                out[i] = flag + v
    return out


def check_nodes(summary, waits, expect, cards, problems):
    """The run's GPU nodes were the same at its end as at its start, of the expected kind and count, and every
    engine ran on one of them; the two-card run must have used both."""
    ns, ne = summary.get("nodesStart"), summary.get("nodesEnd")
    if not (isinstance(ns, list) and all(isinstance(n, dict) for n in ns)):
        problems.append("incomplete: the GPU nodes at the run's start were not recorded")
        return
    if ne != ns:
        problems.append("incomplete: the GPU nodes at the run's end differ from its start, so a card was replaced")
        return
    if len(ns) != cards:
        problems.append(f"incomplete: the run had {len(ns)} GPU node(s), want {cards}")
    for n in ns:
        pid = n.get("providerID") or ""
        if expect == "gpu" and (not pid.startswith("aws://") or n.get("instanceType") not in GPU_TYPES):
            problems.append(f"incomplete: GPU node {n.get('name')} is {pid or 'unrecorded'} ({n.get('instanceType')}), "
                            "not an EKS g5.xlarge or g5.2xlarge")
        elif expect != "gpu" and not pid.startswith("kind://"):
            problems.append(f"incomplete: a {expect} must run on kind, and GPU node {n.get('name')} is {pid or 'unrecorded'}")
    # The two-card claim names the hardware: two cards of one type, both from the `gpu` node group the session sized
    # and priced, bought as the summary says the session bought them, so a mixed pair, a node from another group or a
    # card of the other purchase type is not the run it registered.
    # An On-Demand card comes from the same group for one card too, so it is held to the same check.
    capacity = summary.get("capacity", "SPOT")
    if capacity not in CAPACITIES:
        problems.append(f"incomplete: the summary's capacity {capacity!r} is not one of {list(CAPACITIES)}")
        return
    if expect == "gpu" and cards == 2:
        types = sorted({str(n.get("instanceType")) for n in ns})
        if len(types) != 1:
            problems.append(f"incomplete: the two GPU nodes are of types {types}, not one type")
    if expect == "gpu" and (cards == 2 or capacity == "ON_DEMAND"):
        for n in ns:
            if n.get("nodegroup") != TWO_CARD_NODEGROUP or n.get("capacityType") != capacity:
                problems.append(f"incomplete: GPU node {n.get('name')} is {n.get('capacityType')} in node group "
                                f"{n.get('nodegroup')}, not {capacity} in {TWO_CARD_NODEGROUP}")
    names = {n.get("name") for n in ns}
    used = set()
    for w in waits:
        en = w.get("engineNodes") if isinstance(w, dict) else None
        if not isinstance(en, list):
            problems.append("incomplete: a release's wait did not record the nodes its engines ran on")
            return
        used |= set(en)
    if not used <= names:
        problems.append(f"incomplete: engines ran on {sorted(used - names)}, outside the run's GPU nodes")
    elif cards == 2 and used != names:
        problems.append(f"the engines ran only on {sorted(used)}, so the second card was never used")


def check(summary, records, expect, cards=1, probe_sha=None):
    problems, rows_out = [], []
    if not isinstance(summary, dict):
        return {"expect": expect, "verdict": "incomplete", "problems": ["the summary is not a JSON object"]}
    t = TABLES[cards]
    # lib.sh's release_rehearsal_runs says why a corrupted saved spec is defined for one card only.
    if expect == "corrupted-lkg" and cards != 1:
        problems.append(f"incomplete: --expect corrupted-lkg is defined for one card only, not {cards}")
    if summary.get("cards") != cards:
        problems.append(f"incomplete: the summary is of a {summary.get('cards')!r}-card run, scored as {cards}")
    # The probe file must be the one this run collected, not another run's.
    if probe_sha is not None and summary.get("probeSha256") != probe_sha:
        problems.append("incomplete: the probe file is not the one this summary recorded")
    node = summary.get("node") if isinstance(summary.get("node"), dict) else {}
    pid = node.get("providerID") or ""
    if expect == "gpu":
        if not pid.startswith("aws://") or node.get("instanceType") not in GPU_TYPES:
            problems.append(f"incomplete: v1's engine ran on {pid or 'no recorded node'} ({node.get('instanceType')}), "
                            "not an EKS g5.xlarge or g5.2xlarge")
    elif not pid.startswith("kind://"):
        problems.append(f"incomplete: a {expect} must run on kind, and v1's engine ran on {pid or 'no recorded node'}")
    # Only the corrupted-LKG check reads the flag; a normal score rests on what was observed alone, so a bad restore
    # must be caught there by its evidence, not by the flag that injected it.
    if expect == "corrupted-lkg" and summary.get("corruptLastKnownGood") is not True:
        problems.append(f"corruptLastKnownGood is {summary.get('corruptLastKnownGood')!r}, want True")
    v1 = summary.get("v1")
    bound = derive_bound(v1, cards)
    if bound is None:
        problems.append(f"incomplete: v1 has no passing evidence under its {V1_CEILING_MS} ms ceiling")
    elif summary.get("ttftBoundMs") != bound:
        problems.append(f"ttftBoundMs is {summary.get('ttftBoundMs')!r}, v1's evidence sets {bound}")
    cands = summary.get("candidates")
    names = [r.get("candidate") if isinstance(r, dict) else None for r in cands] if isinstance(cands, list) else None
    if names != ORDER:
        problems.append(f"incomplete: candidates {names}, want exactly {ORDER} in that order")
        cands = []
    restore_spec = t["corrupt"] if expect == "corrupted-lkg" else t["v1"]
    restore_want = "ttft" if expect == "corrupted-lkg" else "pass"
    answered = probes_answered(records, cards)
    v1w = v1.get("wait") if isinstance(v1, dict) and isinstance(v1.get("wait"), dict) else {}
    for row in cands:
        name = row["candidate"]
        want, spec = t["candidates"][name]
        run = classify(row.get("run"), spec, bound, t, expect, answered.get(f"{name}/candidate", False))
        rest = classify(row.get("restore"), restore_spec, bound, t, expect)
        rows_out.append({"candidate": name, "result": run, "restore": rest})
        for what, got, exp in (("", run, want), ("'s restore", rest, restore_want)):
            if got != exp:
                problems.append(f"{'incomplete: ' if got in INCOMPLETE else ''}{name}{what} showed {got}, want {exp}")
        # A rollback is to the engine that passed as v1, every argument of it, not only its model and revision.
        rw = row["restore"].get("wait") if isinstance(row.get("restore"), dict) else None
        if isinstance(rw, dict) and isinstance(v1w.get("renderedArgs"), list) and v1w["renderedArgs"]:
            if (rw.get("renderedImage") != v1w.get("renderedImage")
                    or rw.get("renderedArgs") != expected_args(v1w["renderedArgs"], restore_spec)):
                problems.append(f"{name}'s restore rendered {rw.get('renderedArgs')}, not v1's engine")
    waits = [ev.get("wait") for ev in [v1] + [r.get(k) for r in cands for k in ("run", "restore")]
             if isinstance(ev, dict) and ev.get("applied") is True]
    check_nodes(summary, waits, expect, cards, problems)
    ids = [ev["smoke"].get("runId") for ev in [v1] + [r.get(k) for r in cands for k in ("run", "restore")]
           if isinstance(ev, dict) and isinstance(ev.get("smoke"), dict)]
    if len(ids) != len(set(ids)):
        problems.append("the same smoke run appears in more than one record")
    gens = [generation(v1)] + [generation(r.get(k)) for r in cands for k in ("run", "restore")]
    if cands and not (all(g is not None for g in gens) and all(a < b for a, b in zip(gens, gens[1:]))):
        problems.append("the releases were not applied at strictly increasing generations, in run order")
    service = probe_report(records, problems, cards)
    incomplete = any(p.startswith("incomplete:") for p in problems)
    verdict = "incomplete" if incomplete else "fail" if problems else "pass"
    return {"expect": expect, "verdict": verdict, "ttftBoundMs": bound, "problems": problems, "rows": rows_out,
            "service": service}


def probes_answered(records, cards):
    """Phase to whether a probe in it was served, for the one-card never-ready check; empty for two cards."""
    if cards != 1 or not isinstance(records, list):
        return {}
    out = {}
    for r in records:
        if isinstance(r, dict) and r.get("ok") is True and isinstance(r.get("phase"), str):
            out[r["phase"]] = True
    return out


def read_jsonl(path):
    out = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            if line.strip():
                out.append(json.loads(line))
    return out


def file_sha256(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--expect", choices=["gpu", "rehearsal", "corrupted-lkg"])
    ap.add_argument("--probe")
    ap.add_argument("--cards", type=int, choices=[1, 2], default=1)
    ap.add_argument("--derive-bound", metavar="V1_EVIDENCE")
    ap.add_argument("summary", nargs="?")
    a = ap.parse_args()
    if a.derive_bound:
        with open(a.derive_bound, encoding="utf-8") as f:
            bound = derive_bound(json.load(f), a.cards)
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
        sha = file_sha256(a.probe)
    except (OSError, ValueError) as e:
        print(json.dumps({"expect": a.expect, "verdict": "incomplete", "problems": [f"incomplete: unreadable: {e}"]}))
        return 2
    result = check(summary, records, a.expect, a.cards, sha)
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
