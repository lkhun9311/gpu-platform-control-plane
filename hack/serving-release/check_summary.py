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

# Each self-test candidate and the class its own evidence must fall in.
CANDIDATES = {"healthy": "pass", "ttft-regression": "ttft", "never-ready": "never-ready"}
RESTORE = {"self-test": "pass", "corrupted-lkg": "ttft"}


def is_int(v):
    return isinstance(v, int) and not isinstance(v, bool)


def wait_observed(w):
    """True when the wait saw the controller observe this generation and render this spec."""
    return (isinstance(w, dict) and is_int(w.get("wantGeneration")) and is_int(w.get("observedGeneration"))
            and w["observedGeneration"] >= w["wantGeneration"] and w.get("renderedNew") is True)


def smoke_requests(ev):
    """Returns the smoke's requests when the smoke ran to its own verdict for this model, else None."""
    s = ev.get("smoke")
    if not isinstance(s, dict) or ev.get("smokeExit") not in (0, 1) or s.get("model") != ev.get("model"):
        return None
    reqs = s.get("requests")
    if not is_int(s.get("requested")) or s["requested"] < 1 or not isinstance(reqs, list):
        return None
    if len(reqs) != s["requested"] or not all(isinstance(r, dict) for r in reqs):
        return None
    if s.get("causes"):
        return None
    return reqs


def classify(ev):
    """Names what one verify showed: pass, ttft, never-ready, apply-failed, missing or other."""
    if not isinstance(ev, dict):
        return "missing"
    if ev.get("applied") is not True:
        return "apply-failed"
    w = ev.get("wait")
    if not isinstance(w, dict):
        return "other"
    if w.get("result") == "timeout" and wait_observed(w) and w.get("replicasConverged") is False:
        return "never-ready"
    if w.get("result") != "ready" or not wait_observed(w) or w.get("replicasConverged") is not True:
        return "other"
    reqs = smoke_requests(ev)
    if reqs is None:
        return "other"
    whole = all(r.get("status") == 200 and r.get("done") is True for r in reqs)
    if ev["smokeExit"] == 0 and ev["smoke"].get("pass") is True and whole and not any(r.get("causes") for r in reqs):
        return "pass"
    bound = ev["smoke"].get("ttft_bound_ms")
    slow = [r for r in reqs if r.get("causes")]
    if (ev["smokeExit"] == 1 and whole and slow and isinstance(bound, (int, float))
            and all(r["causes"] == ["ttft"] and isinstance(r.get("ttft_ms"), (int, float)) and r["ttft_ms"] > bound
                    for r in slow)):
        return "ttft"
    return "other"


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
    if expect == "gate":
        if summary.get("mode") != "gate":
            problems.append(f"mode is {summary.get('mode')!r}, want gate")
        if set(rows) != {"gate"} or problems:
            problems.append(f"want exactly one candidate named gate, got {sorted(rows)}")
            return {"expect": expect, "verdict": "invalid", "problems": problems, "rows": []}
        run, rest = classify(rows["gate"].get("run")), classify(rows["gate"].get("restore"))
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
    for name, want in CANDIDATES.items():
        row = rows.get(name)
        if row is None:
            problems.append(f"candidate {name} is missing")
            continue
        run, rest = classify(row.get("run")), classify(row.get("restore"))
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
