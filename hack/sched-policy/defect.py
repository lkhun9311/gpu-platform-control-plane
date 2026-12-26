#!/usr/bin/env python3
"""Compares the loan that is not given back between a Kueue release and a patched build of it.

Usage: defect.py DIR       with DIR/release-1..3 and DIR/patched-1..3 as defect.sh writes them
Exits 0 when every release run shows the defect and every patched run serves the owner, 1 when not, and 2 when a run is no result.
"""
import os
import sys

import score


def read(run):
    """(seconds until the owner ran, jobs ended early, card-seconds lost)."""
    s = score.Segment(run, "topology", "give-back-singles")
    return round(s.runs_after("owner"), 1), sum(j["evicted"] is not None for j in s.jobs.values()), round(sum(
        p["cards"] * (p["end"] - p["run"]) for p in s.pods.values() if p["run"] is not None and not p["ok"]))


def judge(owner_s, evicted):
    """The defect: nobody was ended for the owner, who waited over 30 s for cards inside its own quota; served: jobs were ended and it ran within 8 s.

    A build that ends jobs and still leaves the owner waiting is neither, so it cannot pass for a fix.
    """
    if evicted == 0 and owner_s > 30:
        return "defect"
    return "served" if evicted and owner_s <= 8 else "neither"


def main(top):
    right = True
    for build in ("release", "patched"):
        for rep in (1, 2, 3):
            try:
                owner, evicted, lost = read(os.path.join(top, f"{build}-{rep}"))
            except score.NoResult as e:
                print(f"no result: {e}")
                return 2
            verdict = judge(owner, evicted)
            right = right and verdict == ("defect" if build == "release" else "served")
            print(f"{build} {rep}: the owner ran after {owner} s, {evicted} jobs were ended, {lost} card-seconds were lost: {verdict}")
    print("the build decides it" if right else "the build does not decide it")
    return 0 if right else 1


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(__doc__)
    sys.exit(main(sys.argv[1]))
