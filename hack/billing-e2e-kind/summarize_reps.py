#!/usr/bin/env python3
"""Summarizes the runs repeat.sh writes under one directory: the full fault set once and REPS repetitions of the cut cells.

The set is PASS only when the full run and every repetition exist, each scored PASS, and each repetition scored both cut
cells; a run that is absent counts against the set, because a missing directory is not a run that passed.
Per cell it counts the runs, their verdicts and the streams the cut cells actually cut (checks.cut.targets).
Writes summary.json and summary.md into the directory.

    python3 hack/billing-e2e-kind/summarize_reps.py <directory> <reps>     exit 0 on PASS, 1 otherwise
"""
import collections
import json
import os
import sys

CUTS = ("engine-cut", "client-cancel")


def load(path):
    try:
        with open(path) as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return None


def main(base, reps):
    expected = ["full"] + ["cuts-%02d" % i for i in range(1, reps + 1)]
    problems = []
    cells = collections.defaultdict(collections.Counter)
    runs = {}
    for name in expected:
        d = os.path.join(base, name)
        v = load(os.path.join(d, "verdict.json"))
        if not isinstance(v, dict):
            problems.append("%s: no verdict.json, so the run did not finish or did not run" % name)
            runs[name] = "ABSENT"
            continue
        runs[name] = v.get("verdict")
        if v.get("verdict") != "PASS":
            problems.append("%s: verdict %s" % (name, v.get("verdict")))
        scored = v.get("cells") or {}
        # A repetition exists to score both cut cells, so one that scored fewer answers less than it claims.
        for cell in CUTS:
            if cell not in scored:
                problems.append("%s: %s was not scored" % (name, cell))
        for cell in scored:
            cv = load(os.path.join(d, "cells", cell, "cell-verdict.json")) or {}
            verdict = cv.get("verdict", "ABSENT")
            # The cell's own record is what the claim rests on, so a missing or disagreeing one fails the set.
            if verdict != "PASS":
                problems.append("%s: %s cell verdict %s" % (name, cell, verdict))
            cells[cell]["runs"] += 1
            cells[cell][verdict] += 1
            if cell in CUTS:
                cells[cell]["cut_streams"] += ((cv.get("checks") or {}).get("cut") or {}).get("targets", 0)
    verdict = "FAIL" if problems else "PASS"
    doc = {"verdict": verdict, "reps": reps, "runs": runs, "cells": {c: dict(n) for c, n in sorted(cells.items())},
           "problems": problems}
    with open(os.path.join(base, "summary.json"), "w") as fh:
        json.dump(doc, fh, indent=1, sort_keys=True)
    lines = ["# Billing faults: the full set once and the cut cells %d more times" % reps, "",
             "Written by `hack/billing-e2e-kind/summarize_reps.py`; the set is `%s`." % verdict, "",
             "| Cell | Runs | PASS | Other verdicts | Streams cut |", "|---|---|---|---|---|"]
    for c, n in sorted(cells.items()):
        other = ", ".join("%s %d" % (k, v) for k, v in sorted(n.items()) if k not in ("runs", "PASS", "cut_streams"))
        lines.append("| %s | %d | %d | %s | %s |" % (c, n["runs"], n["PASS"], other or "-",
                                                     n["cut_streams"] if c in CUTS else "-"))
    lines += ["", "## Problems", ""] + ["- " + p for p in problems or ["none"]] + [""]
    with open(os.path.join(base, "summary.md"), "w") as fh:
        fh.write("\n".join(lines))
    print("set: %s" % verdict)
    for p in problems:
        print("  - " + p)
    return 0 if verdict == "PASS" else 1


if __name__ == "__main__":
    if len(sys.argv) != 3 or not sys.argv[2].isdigit():
        sys.exit("usage: summarize_reps.py <directory> <reps>")
    sys.exit(main(sys.argv[1], int(sys.argv[2])))
