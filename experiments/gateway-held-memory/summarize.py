#!/usr/bin/env python3
"""Prints what one held request cost the gateway process, per cell and repetition, from the measurement's rows.

Usage: python3 -I experiments/gateway-held-memory/summarize.py <rows.tsv>

The rows come from TestHeldRequestMemory in internal/gateway.
Every figure is (held reading - base reading) / n of one repetition, so nothing is averaged across repetitions.
A cell is refused, and the exit status is 1, when a repetition lacks a reading, when its requests were not all held,
or when there are fewer than three repetitions.
"""
import csv
import sys

MIN_REPS = 3
FIELDS = ("heap_live", "stack_inuse", "rss")


def load(path):
    with open(path, encoding="utf-8", newline="") as f:
        lines = [ln for ln in f if not ln.startswith("#")]
    return list(csv.DictReader(lines, delimiter="\t"))


def summarize(rows):
    """Returns (figures, refusals): figures[cell] is a list of per-repetition dicts, refusals[cell] is the reason."""
    cells, order = {}, []
    for r in rows:
        if r["cell"] not in cells:
            order.append(r["cell"])
        cells.setdefault(r["cell"], {}).setdefault(r["rep"], {}).setdefault(r["state"], []).append(r)
    figures, refusals = {}, {}
    for cell in order:
        out, why = [], None
        for rep, states in sorted(cells[cell].items()):
            base, held = states.get("base", []), states.get("held", [])
            if len(base) != 1 or len(held) != 1:
                why = f"repetition {rep} has {len(base)} base and {len(held)} held readings, wanted one of each"
                break
            base, held = base[0], held[0]
            n = int(held["n"])
            if n <= 0 or int(held["held"]) != n or int(base["held"]) != 0:
                why = (f"repetition {rep} held {held['held']} of {held['n']} requests over a base of {base['held']}, "
                       "so its difference is not n held requests")
                break
            out.append({"rep": int(rep), "n": n,
                        **{k: (int(held[k]) - int(base[k])) / n for k in FIELDS}})
        if why is None and len(out) < MIN_REPS:
            why = f"{len(out)} repetition(s), fewer than {MIN_REPS}"
        if why is None:
            figures[cell] = out
        else:
            refusals[cell] = why
    return figures, refusals


def main(argv):
    if len(argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    figures, refusals = summarize(load(argv[1]))
    print("cell\trep\tn\theap_live_per_request\tstack_per_request\tresident_per_request")
    for cell, reps in figures.items():
        for r in reps:
            print(f"{cell}\t{r['rep']}\t{r['n']}\t{r['heap_live']:.0f}\t{r['stack_inuse']:.0f}\t{r['rss']:.0f}")
    for cell, why in refusals.items():
        print(f"{cell}\tNO RESULT: {why}")
    if not figures and not refusals:
        print("NO RESULT: the file has no rows")
        return 1
    return 1 if refusals else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
