#!/usr/bin/env python3
"""The one rule that turns findings into a verdict and an exit code, for a cell, a run and a set of runs.

    python3 hack/billing-e2e-kind/decide.py --result <exit code> <file>   exit 0 when that program's exit code and the verdict it
                                                                          wrote agree on PASS or FAIL, 3 otherwise
    python3 hack/billing-e2e-kind/decide.py --all <count> <file>...       the verdict of exactly <count> files, as word and exit code

NO_RESULT outranks FAIL and FAIL outranks PASS: exit 3, 1 and 0.
A FAIL beside a cell that answered nothing would be read as a finished study that refuted the claim.
Every word that is not a known answer is NO_RESULT, and so are no findings, a missing file and one that cannot be read.
A program that dies also exits 1, so --result never takes an exit code without the verdict written beside it.

A closed cell is judged whole and at once, by score_cells.py and compare_class.py together: its archive already holds its own
invoice, as null when billing made none, so a file that is absent then was lost and will not come later.
Only the end can say whether every planned run is there, so --all counts them and nothing asks that while the plan goes on.
"""
import json
import sys

PASS, FAIL, NO_RESULT = "PASS", "FAIL", "NO_RESULT"
EXIT = {PASS: 0, FAIL: 1, NO_RESULT: 3}
# compare_class.py's words; WEAKER is a loss its fault allows, on an invoice that is not final.
MEANS = {PASS: PASS, "AGREES": PASS, "WEAKER": PASS, FAIL: FAIL, "DISAGREES": FAIL}


def verdict(findings):
    got = {MEANS.get(f, NO_RESULT) for f in findings} or {NO_RESULT}
    return next(v for v in (NO_RESULT, FAIL, PASS) if v in got)


def written(path):
    """The verdict a program wrote into a JSON file, or None."""
    try:
        with open(path) as fh:
            word = json.load(fh)["verdict"]
    except (OSError, ValueError, KeyError, TypeError):
        return None
    return word if isinstance(word, str) else None


def main(argv):
    if len(argv) == 3 and argv[0] == "--result":
        v = verdict([written(argv[2])])
        return 0 if v != NO_RESULT and argv[1] == str(EXIT[v]) else EXIT[NO_RESULT]
    if len(argv) >= 2 and argv[0] == "--all" and argv[1].isdigit():
        found = [written(p) for p in argv[2:]]
        v = verdict(found if len(found) == int(argv[1]) else found + [None])
        print(v)
        return EXIT[v]
    print("usage: decide.py --result <exit code> <file> | --all <count> <file>...", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
