#!/usr/bin/env python3
"""Judges a serving-release summary from the evidence each release left, against a fixed candidate table.

The candidate set and the cause each candidate must fail for live here, not in the rows, so a run that skipped a
candidate, ran one twice, or failed one for the wrong reason cannot pass by its rows agreeing with themselves.

  --expect self-test      healthy, ttft-regression and never-ready, each once and for its own reason, and all three
                          restores verified.
  --expect corrupted-lkg  the same three candidates, and every restore applied, became Ready and failed on TTFT alone.
  --expect gate           one candidate named gate, rendered from --candidate-model and --candidate-uri; pass only
                          when it passed and was not restored afterwards.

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
# The slow profile CORRUPT_LKG writes into the saved spec; a corrupted restore must have rendered exactly this.
CORRUPT_URI = "stub://profile?tokens=4&ttft-ms=2500&itl-ms=2"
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
    if not isinstance(s.get("runId"), str) or not s["runId"]:
        return None
    return reqs


def rendered(ev):
    """The Deployment arguments the wait last saw for this verify, or None when it recorded none."""
    w = ev.get("wait") if isinstance(ev, dict) else None
    args = w.get("renderedArgs") if isinstance(w, dict) else None
    if (isinstance(args, list) and len(args) == 4 and args[0] == "--model" and args[2] == "--model-path"
            and all(isinstance(a, str) and a for a in args)):
        return args
    return None


def classify(ev, model, bound):
    """Names what one verify of `model` showed: pass, ttft, never-ready, apply-failed, missing or other."""
    if not isinstance(ev, dict):
        return "missing"
    if ev.get("applied") is not True:
        return "apply-failed"
    w = ev.get("wait")
    if ev.get("model") != model or not isinstance(w, dict) or not is_num(bound):
        return "other"
    # Every verdict but apply-failed rests on a rendering of this model having been seen.
    if rendered(ev) is None or rendered(ev)[1] != model:
        return "other"
    reqs = smoke_requests(ev, model, bound)
    # Even a never-ready candidate must have been smoked, because what the old Pod answered is its evidence.
    if reqs is None:
        return "other"
    # The wait's result must agree with the facts it recorded, so a row cannot claim a state it did not see.
    if w.get("readError") is not False:
        return "other"
    if (w.get("result") == "timeout" and wait_observed(ev, w) and w.get("replicasConverged") is False
            and w.get("ready") is False and w.get("newPodStartedUnready") is True):
        # The old Pod keeps serving through the rolling update, so every answer is a whole 200 stream from v1.
        # Its only causes are the wrong model, and TTFT when the saved v1 spec was corrupted to a slow profile.
        old_pod = all(r.get("status") == 200 and r.get("done") is True and is_int(r.get("chunks")) and r["chunks"] > 0
                      and is_num(r.get("ttft_ms")) and r.get("models") == [RESTORE_MODEL]
                      and "wrong-model" in (r.get("causes") or [])
                      and set(r.get("causes") or []) <= {"wrong-model", "ttft"} for r in reqs)
        return "never-ready" if ev["smokeExit"] == 1 and old_pod else "other"
    if (w.get("result") != "ready" or w.get("ready") is not True or w.get("phase") != "Ready"
            or not wait_observed(ev, w) or w.get("replicasConverged") is not True):
        return "other"
    # A replaced Pod still draining answers with the old model, so a ready wait must have seen none left.
    if w.get("otherPods") != []:
        return "other"

    def whole(r):
        return (r.get("status") == 200 and r.get("done") is True and is_int(r.get("chunks")) and r["chunks"] > 0
                and is_num(r.get("ttft_ms")) and r.get("models") == [model])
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


def generation(ev):
    return ev.get("generation") if isinstance(ev, dict) and is_int(ev.get("generation")) else None


def run_ids(summary):
    """Every smoke runId in the summary, so one smoke copied into several records shows as a duplicate."""
    evs = [summary.get("v1")] + [r.get(k) for r in summary.get("candidates") or [] if isinstance(r, dict)
                                 for k in ("run", "restore")]
    return [ev["smoke"].get("runId") for ev in evs
            if isinstance(ev, dict) and isinstance(ev.get("smoke"), dict)]


def in_order(v1, rows):
    """True when v1 and then every candidate and restore, in run order, was applied at a strictly later generation.

    That ties each restore to the window between its own candidate and the next one, so one record cannot stand
    in for several.
    """
    gens = [generation(v1)] + [generation(r.get(k)) if isinstance(r, dict) else None
                               for r in rows for k in ("run", "restore")]
    return all(g is not None for g in gens) and all(a < b for a, b in zip(gens, gens[1:]))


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


def check(summary, expect, candidate_model=None, candidate_uri=None, bound_ms=None):
    problems, rows_out = [], []
    if not isinstance(summary, dict):
        return {"expect": expect, "verdict": "fail", "problems": ["the summary is not a JSON object"], "rows": []}
    rows = rows_by_name(summary, problems)
    bound = summary.get("ttftBoundMs")
    if not is_num(bound):
        problems.append(f"ttftBoundMs is {bound!r}, want a number")
    # The caller's bound wins over the summary's own, so a run cannot pass by loosening the bound it reports.
    if bound_ms is not None and bound != bound_ms:
        problems.append(f"ttftBoundMs is {bound!r}, the caller's bound is {bound_ms}")
    # Every run starts from a v1 that passed its own smoke; without it there was no last known good spec.
    if classify(summary.get("v1"), RESTORE_MODEL, bound) != "pass":
        problems.append("v1 has no passing evidence")
    ids = run_ids(summary)
    if len(ids) != len(set(ids)):
        problems.append("the same smoke run appears in more than one record")
    if expect == "gate":
        if summary.get("mode") != "gate":
            problems.append(f"mode is {summary.get('mode')!r}, want gate")
        if set(rows) != {"gate"} or problems:
            problems.append(f"want exactly one candidate named gate, got {sorted(rows)}")
            return {"expect": expect, "verdict": "invalid", "problems": problems, "rows": []}
        # The model comes from the caller's candidate file, so a record of another release cannot pass as it.
        if not candidate_model or not candidate_uri:
            problems.append("a gate needs --candidate-model and --candidate-uri from the candidate spec")
            return {"expect": expect, "verdict": "invalid", "problems": problems, "rows": []}
        g = rows["gate"]
        run_ev, rest_ev = g.get("run"), g.get("restore")
        run = classify(run_ev, candidate_model, bound)
        # The Deployment must have rendered this candidate's model and storage URI, not a same-named release's.
        want_args = ["--model", candidate_model, "--model-path", candidate_uri]
        if run != "apply-failed" and ((run_ev.get("wait") or {}).get("renderedArgs") != want_args):
            problems.append(f"the wait did not see the candidate rendered as {want_args}")
            run = "other"
        rest = classify(rest_ev, RESTORE_MODEL, bound)
        if rest == "pass" and rendered(rest_ev) != rendered(summary.get("v1")):
            problems.append("the restore rendered another spec than v1 did")
            rest = "other"
        # A restore of a spec identical to the candidate leaves the generation unchanged, so equal is allowed here.
        # A candidate that never applied has no generation to order against.
        if rest != "missing" and generation(run_ev) is not None and not (
                generation(rest_ev) is not None and generation(rest_ev) >= generation(run_ev)):
            problems.append("the restore was not applied after the candidate")
            rest = "other"
        if run == "pass" and rest != "missing":
            problems.append("a passing gate candidate is the new release, yet a restore was recorded after it")
        verdict = ("pass" if run == "pass" and not problems else "candidate-failed-restored" if rest == "pass"
                   else "candidate-failed-restore-failed")
        return {"expect": expect, "verdict": verdict, "problems": problems,
                "rows": [{"candidate": "gate", "result": run, "restore": rest}]}

    if summary.get("mode") != "self-test":
        problems.append(f"mode is {summary.get('mode')!r}, want self-test")
    # Only the corrupted-LKG check reads the flag; the normal verdict rests on what was observed alone, so a bad
    # restore must be caught there by its evidence, not by the flag that injected it.
    if expect == "corrupted-lkg" and summary.get("corruptLastKnownGood") is not True:
        problems.append(f"corruptLastKnownGood is {summary.get('corruptLastKnownGood')!r}, want True")
    for name in sorted(set(rows) - set(CANDIDATES)):
        problems.append(f"unexpected candidate {name}")
    for name, (want, model) in CANDIDATES.items():
        row = rows.get(name)
        if row is None:
            problems.append(f"candidate {name} is missing")
            continue
        run = classify(row.get("run"), model, bound)
        rest = classify(row.get("restore"), RESTORE_MODEL, bound)
        if expect == "corrupted-lkg" and rest == "ttft":
            want_args = ["--model", RESTORE_MODEL, "--model-path", CORRUPT_URI]
            if ((row["restore"].get("wait") or {}).get("renderedArgs")) != want_args:
                problems.append(f"{name}'s restore did not render the corrupted spec {CORRUPT_URI}")
        # A normal restore must render exactly what v1 rendered when it passed, since that is the spec it saved.
        if expect == "self-test" and rest == "pass" and rendered(row["restore"]) != rendered(summary.get("v1")):
            problems.append(f"{name}'s restore rendered another spec than v1 did")
        rows_out.append({"candidate": name, "result": run, "restore": rest})
        if run != want:
            problems.append(f"{name} showed {run}, want {want}")
        if rest != RESTORE[expect]:
            problems.append(f"{name}'s restore showed {rest}, want {RESTORE[expect]}")
    if isinstance(summary.get("candidates"), list) and not in_order(summary.get("v1"), summary["candidates"]):
        problems.append("the candidates and restores were not applied at strictly increasing generations, in run order")
    return {"expect": expect, "verdict": "fail" if problems else "pass", "problems": problems, "rows": rows_out}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--expect", required=True, choices=["self-test", "corrupted-lkg", "gate"])
    ap.add_argument("--candidate-model", help="for a gate, spec.model.name of the candidate file it was given")
    ap.add_argument("--candidate-uri", help="for a gate, spec.model.storageUri of the candidate file it was given")
    ap.add_argument("--ttft-bound-ms", type=float, help="the TTFT bound the summary must have been judged against")
    ap.add_argument("summary")
    a = ap.parse_args()
    try:
        with open(a.summary, encoding="utf-8") as f:
            summary = json.load(f)
    except (OSError, ValueError) as e:
        print(json.dumps({"expect": a.expect, "verdict": "unreadable", "problems": [f"cannot read {a.summary}: {e}"],
                          "rows": []}))
        return 1
    result = check(summary, a.expect, a.candidate_model, a.candidate_uri, a.ttft_bound_ms)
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
