#!/usr/bin/env python3
"""Judges a serving-release summary from the evidence each release left, against a fixed candidate table.

The candidate set and the cause each candidate must fail for live here, not in the rows, so a run that skipped a
candidate, ran one twice, or failed one for the wrong reason cannot pass by its rows agreeing with themselves.

  --expect self-test      healthy, ttft-regression and never-ready, each once and for its own reason, and all three
                          restores verified.
  --expect corrupted-lkg  the same three candidates, and every restore applied, became Ready and failed on TTFT alone.
  --expect gate           one candidate named gate; pass only when it passed.

The result is one JSON line on stdout; the exit status is 0 for pass, 1 for anything else, 3 for a crash here.
Usage: check_summary.py --expect self-test|corrupted-lkg|gate SUMMARY.json
"""

import argparse
import json
import sys

# Each self-test candidate, the class its own evidence must fall in, and the model its spec serves.
CANDIDATES = {"healthy": ("pass", "stub-v2"), "ttft-regression": ("ttft", "stub-v3-slow"),
              "never-ready": ("never-ready", "stub-v4-unready")}
# Every restore re-applies the saved v1 spec, so it must serve v1's model; CORRUPT_LKG changes its profile only.
RESTORE_MODEL = "stub-v1"
RESTORE = {"self-test": "pass", "corrupted-lkg": "ttft"}
# The release script always sends this many requests; a smoke that asked for fewer did not check the release.
REQUESTS = 3


def is_int(v):
    return isinstance(v, int) and not isinstance(v, bool)


def is_num(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool)


def wait_observed(ev, w):
    """True when the wait was for the generation this apply produced, and saw it observed and rendered."""
    return (is_int(ev.get("generation")) and w.get("wantGeneration") == ev["generation"]
            and is_int(w.get("observedGeneration")) and w["observedGeneration"] >= ev["generation"]
            and w.get("renderedNew") is True)


def smoke_requests(ev, model, bound):
    """Returns the smoke's requests when it ran to its own verdict for this model and bound, else None."""
    s = ev.get("smoke")
    if not isinstance(s, dict) or ev.get("smokeExit") not in (0, 1) or s.get("model") != model:
        return None
    reqs = s.get("requests")
    if s.get("requested") != REQUESTS or not isinstance(reqs, list) or len(reqs) != REQUESTS:
        return None
    if not all(isinstance(r, dict) for r in reqs) or s.get("causes") or s.get("ttft_bound_ms") != bound:
        return None
    return reqs


def classify(ev, model, bound):
    """Names what one verify of `model` showed: pass, ttft, never-ready, apply-failed, missing or other."""
    if not isinstance(ev, dict):
        return "missing"
    if ev.get("applied") is not True:
        return "apply-failed"
    w = ev.get("wait")
    if ev.get("model") != model or not isinstance(w, dict) or not is_num(bound):
        return "other"
    reqs = smoke_requests(ev, model, bound)
    # Even a never-ready candidate must have been smoked, because what the old Pod answered is its evidence.
    if reqs is None:
        return "other"
    if w.get("result") == "timeout" and wait_observed(ev, w) and w.get("replicasConverged") is False:
        return "never-ready" if ev["smokeExit"] == 1 else "other"
    if w.get("result") != "ready" or not wait_observed(ev, w) or w.get("replicasConverged") is not True:
        return "other"

    def whole(r):
        return (r.get("status") == 200 and r.get("done") is True and is_int(r.get("chunks")) and r["chunks"] > 0
                and is_num(r.get("ttft_ms")))
    if not all(whole(r) for r in reqs):
        return "other"
    if (ev["smokeExit"] == 0 and ev["smoke"].get("pass") is True
            and all(not r.get("causes") and r["ttft_ms"] <= bound for r in reqs)):
        return "pass"
    slow = [r for r in reqs if r.get("causes")]
    if (ev["smokeExit"] == 1 and slow and all(r["causes"] == ["ttft"] and r["ttft_ms"] > bound for r in slow)
            and all(r["ttft_ms"] <= bound for r in reqs if not r.get("causes"))):
        return "ttft"
    return "other"


def later(after, before):
    """True when `after` was applied at a later generation than `before`, so it is not a copy of it."""
    return (isinstance(after, dict) and isinstance(before, dict) and is_int(after.get("generation"))
            and (not is_int(before.get("generation")) or after["generation"] > before["generation"]))


def rows_by_name(summary, problems):
    rows = summary.get("candidates")
    if not isinstance(rows, list):
        problems.append("candidates is not a list")
        return {}
    seen = {}
    for r in rows:
        name = r.get("candidate") if isinstance(r, dict) else None
        if not isinstance(name, str):
            problems.append(f"a row without a candidate name: {r!r:.80}")
            continue
        if name in seen:
            problems.append(f"candidate {name} appears more than once")
        seen[name] = r
    return seen


def check(summary, expect):
    problems, rows_out = [], []
    if not isinstance(summary, dict):
        return {"expect": expect, "verdict": "fail", "problems": ["the summary is not a JSON object"], "rows": []}
    rows = rows_by_name(summary, problems)
    bound = summary.get("ttftBoundMs")
    if not is_num(bound):
        problems.append(f"ttftBoundMs is {bound!r}, want a number")
    if expect == "gate":
        if summary.get("mode") != "gate":
            problems.append(f"mode is {summary.get('mode')!r}, want gate")
        if set(rows) != {"gate"} or problems:
            problems.append(f"want exactly one candidate named gate, got {sorted(rows)}")
            return {"expect": expect, "verdict": "invalid", "problems": problems, "rows": []}
        g = rows["gate"]
        run_ev = g.get("run")
        cand_model = run_ev.get("model") if isinstance(run_ev, dict) else None
        run = classify(run_ev, cand_model, bound)
        rest = classify(g.get("restore"), RESTORE_MODEL, bound) if later(g.get("restore"), run_ev) else "missing"
        verdict = ("pass" if run == "pass" else "candidate-failed-restored" if rest == "pass"
                   else "candidate-failed-restore-failed")
        return {"expect": expect, "verdict": verdict, "problems": problems,
                "rows": [{"candidate": "gate", "result": run, "restore": rest}]}

    if summary.get("mode") != "self-test":
        problems.append(f"mode is {summary.get('mode')!r}, want self-test")
    want_corrupt = expect == "corrupted-lkg"
    if summary.get("corruptLastKnownGood") is not want_corrupt:
        problems.append(f"corruptLastKnownGood is {summary.get('corruptLastKnownGood')!r}, want {want_corrupt}")
    for name in sorted(set(rows) - set(CANDIDATES)):
        problems.append(f"unexpected candidate {name}")
    for name, (want, model) in CANDIDATES.items():
        row = rows.get(name)
        if row is None:
            problems.append(f"candidate {name} is missing")
            continue
        run = classify(row.get("run"), model, bound)
        rest = classify(row.get("restore"), RESTORE_MODEL, bound)
        if rest != "missing" and not later(row.get("restore"), row.get("run")):
            problems.append(f"{name}'s restore was not applied after its candidate")
        rows_out.append({"candidate": name, "result": run, "restore": rest})
        if run != want:
            problems.append(f"{name} showed {run}, want {want}")
        if rest != RESTORE[expect]:
            problems.append(f"{name}'s restore showed {rest}, want {RESTORE[expect]}")
    return {"expect": expect, "verdict": "fail" if problems else "pass", "problems": problems, "rows": rows_out}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--expect", required=True, choices=["self-test", "corrupted-lkg", "gate"])
    ap.add_argument("summary")
    a = ap.parse_args()
    try:
        with open(a.summary, encoding="utf-8") as f:
            summary = json.load(f)
    except (OSError, ValueError) as e:
        print(json.dumps({"expect": a.expect, "verdict": "unreadable", "problems": [f"cannot read {a.summary}: {e}"],
                          "rows": []}))
        return 1
    result = check(summary, a.expect)
    print(json.dumps(result))
    return 0 if result["verdict"] == "pass" else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except SystemExit:
        raise
    except Exception as e:  # noqa: BLE001 -- a crash here must not read as a verdict
        print(f"check_summary: internal error {type(e).__name__}: {e}", file=sys.stderr)
        sys.exit(3)
