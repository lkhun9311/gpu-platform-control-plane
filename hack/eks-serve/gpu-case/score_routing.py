#!/usr/bin/env python3
"""Scores the GPU case's routing cells against P1 to P5 of hack/prefix-route/2026-12-04-gpu-case/README.md.

  python3 -I hack/eks-serve/gpu-case/score_routing.py <EXDIR>/prefix-route-study [--engine-unpinned]

It reads what prefix-route-study/run.sh writes with PREFIX_CELLS set, and reuses that study's own definitions of a
successful request, TTFT and the engines' counters (score.py), so a number here means what it meant on 2026-10-28.
The first line is the verdict; each prediction then prints PASS, FAIL or MISSING with its numbers.
Exit status: 0 when every prediction could be judged, 2 when any cell was missing or unreadable.
"""
import math
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "prefix-route-study"))
import score as study  # noqa: E402

BLOCKS = ("shared-941", "shared-942")
ARMS = ("LeastQueue", "PrefixAffinity")
# P1: the hit-ratio gain the 2026-10-28 run showed (+0.27 to +0.29), rounded down to a bar.
H_GAIN_MIN = 0.2
# P3: the cold-start window, in seconds of trace, that the 2026-10-28 tail sat in (12.1 s), rounded up.
COLD_WINDOW_S = 15.0
COLD_TAIL_MIN = 4
# P4: the a10g-capacity contract's p99 bound, borrowed as the per-request goodput limit.
GOODPUT_TTFT_MS = 2000.0


def cell(study_dir, block, arm):
    d = os.path.join(study_dir, "cells", f"{block}-{arm}")
    rows = study.read_jsonl(os.path.join(d, "raw.jsonl"))
    trace = study.read_jsonl(os.path.join(study_dir, "traces", f"{block}.jsonl"))
    first, seen = set(), set()
    for t in trace:
        if t["prefixGroup"] not in seen:
            seen.add(t["prefixGroup"])
            first.add(t["index"])
    hits = queries = 0.0
    for e in ("a", "b"):
        before = study.read_prom(os.path.join(d, f"metrics-engine-{e}-before.prom"), (study.QUERIES, study.HITS))
        after = study.read_prom(os.path.join(d, f"metrics-engine-{e}-after.prom"), (study.QUERIES, study.HITS))
        hits += study.total(after, study.HITS) - study.total(before, study.HITS)
        queries += study.total(after, study.QUERIES) - study.total(before, study.QUERIES)
    ttft = {r["index"]: study.ttft_ms(r) for r in rows}
    p99 = study.nearest_rank(list(ttft.values()), 0.99)
    tail = [i for i, v in ttft.items() if v >= p99]
    offsets = {r["index"]: r["scheduledOffsetMs"] / 1000 for r in rows}
    span_s = (max(offsets.values()) - min(offsets.values())) or 1.0
    return {
        "H": hits / queries if queries > 0 else float("nan"),
        "p50": study.nearest_rank(list(ttft.values()), 0.50),
        "p99": p99,
        "warm_p99": study.nearest_rank([v for i, v in ttft.items() if i not in first], 0.99),
        "cold_early_tail": sum(1 for i in tail if i in first and offsets[i] < COLD_WINDOW_S),
        "tail": len(tail),
        "goodput": sum(1 for v in ttft.values() if v <= GOODPUT_TTFT_MS) / span_s,
        "n": len(rows),
    }


def main(argv):
    study_dir = argv[0]
    cells, missing = {}, []
    for b in BLOCKS:
        for a in ARMS:
            try:
                cells[(b, a)] = cell(study_dir, b, a)
            except (OSError, ValueError, KeyError, study.Unscorable) as e:
                missing.append(f"{b}-{a}: {e}")
    lines = []
    verdicts = []

    def judge(name, block, ok, seen):
        verdicts.append(ok)
        lines.append(f"{name} {block}: {'PASS' if ok else 'FAIL'}  {seen}")

    for b in BLOCKS:
        lq, pa = cells.get((b, "LeastQueue")), cells.get((b, "PrefixAffinity"))
        if not lq or not pa:
            lines.append(f"P1-P5 {b}: MISSING")
            continue
        judge("P1 hit ratio", b, pa["H"] - lq["H"] >= H_GAIN_MIN, f"H {pa['H']:.4f} against {lq['H']:.4f}")
        judge("P2 p99 without compulsory misses", b, pa["warm_p99"] < lq["warm_p99"], f"{pa['warm_p99']:.1f} against {lq['warm_p99']:.1f} ms")
        if b == "shared-942":
            ok = all(c["cold_early_tail"] >= COLD_TAIL_MIN for c in (pa, lq))
            judge("P3 tail set by cold misses", b, ok, f"PrefixAffinity {pa['cold_early_tail']} of {pa['tail']}, LeastQueue {lq['cold_early_tail']} of {lq['tail']}")
        judge("P4 goodput", b, pa["goodput"] >= lq["goodput"], f"{pa['goodput']:.3f} against {lq['goodput']:.3f} requests/s within {GOODPUT_TTFT_MS:.0f} ms")
        # P5 is the claim run 2 failed; it is printed as an outcome and does not decide the verdict, as registered.
        lines.append(f"P5 full p99 (reported, predicted unreliable) {b}: {'lower' if pa['p99'] < lq['p99'] else 'not lower'}  {pa['p99']:.1f} against {lq['p99']:.1f} ms")
    if missing:
        print("verdict: incomplete, " + "; ".join(missing))
    elif all(verdicts):
        print("verdict: P1 to P4 held in both blocks")
    else:
        print("verdict: not met, " + ", ".join(l.split(":")[0] for l in lines if ": FAIL" in l))
    for l in lines:
        print(l)
    print("arm | block | n | H | p50 ms | p99 ms | p99 without compulsory misses ms | goodput req/s")
    for (b, a), c in sorted(cells.items()):
        print(f"{a} | {b} | {c['n']} | {c['H']:.4f} | {c['p50']:.1f} | {c['p99']:.1f} | {c['warm_p99']:.1f} | {c['goodput']:.3f}")
    return 2 if missing else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
