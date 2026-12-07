"""The profile_range ITL A/B's pass rule, applied to the OUT directory run.sh left.

    analyze.py OUT

Spec (storage 7bdd4052): U1 improves if its mean ITL is lower than U0's by more than U0's rep spread at C=1 or C=64; otherwise "within noise".
An arm's mean ITL at one C is the mean of its reps' mean_itl_ms, and U0's spread is the largest minus the smallest of those reps.
A C with fewer than three complete reps in either arm decides nothing and is printed as incomplete, since the spread of fewer reps is not the one the spec names.
A rep is complete when its bench result says every prompt completed.
"""

import json
import os
import sys

ARMS = ("U0", "U1")
CS = (1, 64)
REPS = (1, 2, 3)
KEYS = ("mean_itl_ms", "p99_itl_ms", "mean_tpot_ms", "output_throughput")


def nprompts(c):
    return max(64, 8 * c)


def rep(out, arm, c, r):
    """One rep's result, or None when it is missing, unreadable or incomplete."""
    path = os.path.join(out, arm, f"c{c}", f"rep{r}.json")
    try:
        lines = [x for x in open(path).read().splitlines() if x.strip()]
        d = json.loads(lines[-1])
    except (OSError, ValueError, IndexError):
        return None
    if d.get("completed") != nprompts(c) or any(not isinstance(d.get(k), (int, float)) for k in KEYS):
        return None
    return d


def judge(out):
    """(per-C findings, overall verdict)."""
    found = {}
    for c in CS:
        reps = {a: [rep(out, a, c, r) for r in REPS] for a in ARMS}
        ok = all(all(x is not None for x in reps[a]) for a in ARMS)
        f = {"reps": reps, "complete": ok}
        if ok:
            itl = {a: [x["mean_itl_ms"] for x in reps[a]] for a in ARMS}
            f["mean"] = {a: sum(itl[a]) / len(itl[a]) for a in ARMS}
            f["spread_u0"] = max(itl["U0"]) - min(itl["U0"])
            f["lower_by"] = f["mean"]["U0"] - f["mean"]["U1"]
            f["improves"] = f["lower_by"] > f["spread_u0"]
        found[c] = f
    if any(f.get("improves") for f in found.values()):
        verdict = "improves"
    elif all(f["complete"] for f in found.values()):
        verdict = "within noise"
    else:
        verdict = "incomplete"
    return found, verdict


def main():
    out = sys.argv[1]
    found, verdict = judge(out)
    for c in CS:
        f = found[c]
        print(f"C={c}")
        for a in ARMS:
            for r, x in zip(REPS, f["reps"][a]):
                if x is None:
                    print(f"  {a} rep{r}: missing or incomplete")
                else:
                    print(f"  {a} rep{r}: " + " ".join(f"{k}={x[k]:.4f}" for k in KEYS))
        if not f["complete"]:
            print("  incomplete: fewer than three complete reps in an arm")
            continue
        print(f"  mean ITL U0={f['mean']['U0']:.4f} ms U1={f['mean']['U1']:.4f} ms; U1 lower by {f['lower_by']:.4f} ms;"
              f" U0 rep spread {f['spread_u0']:.4f} ms; improves={f['improves']}")
    print(f"verdict={verdict}")


if __name__ == "__main__":
    main()
