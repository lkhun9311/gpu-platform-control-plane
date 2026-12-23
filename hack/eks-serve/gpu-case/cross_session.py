#!/usr/bin/env python3
"""Lays the LeastQueue and PrefixAffinity cells of every archived session side by side, from the committed rows alone.

  python3 -I hack/eks-serve/gpu-case/cross_session.py [hack/prefix-route]

The 2026-12-08 page says "one run per cell", which is true of one session.
Three sessions ran the same two blocks under the same two policies (2026-10-28 run 2, 2026-12-06, 2026-12-08), so the
question this answers is whether the per-session picture repeats across them.
It is an analysis chosen after the rows were seen, so what it prints is exploratory and not a registered result.
Every session ran LeastQueue before PrefixAffinity and the gateway build differed between them, so a difference here
is not separated from arm order or from the build.

It reuses the prefix study's definitions (score.py): a request succeeds on HTTP 200, a terminated stream and the
engine's 64 output tokens, TTFT is first content less the scheduled send time, a failed request is infinitely slow,
and quantiles are nearest rank.
A compulsory miss is the first row of its prefix group in the frozen trace, which no policy can serve from cache.
"""
import hashlib
import math
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "prefix-route-study"))
import score as study  # noqa: E402

# The sessions whose cells were archived with their raw rows, oldest first.
# 2026-10-28 run 1 kept no raw rows, so it cannot be recomputed and is left out rather than quoted from its page.
SESSIONS = ("2026-10-28-run2", "2026-12-06-gpu-case", "2026-12-08-gpu-case")
BLOCKS = ("shared-941", "shared-942")
ARMS = ("LeastQueue", "PrefixAffinity")
FROZEN = study.frozen_checksums()


def compulsory(trace_path: str) -> set[int]:
    first: dict[int, int] = {}
    for row in study.read_jsonl(trace_path):
        first.setdefault(row["prefixGroup"], row["index"])
    return set(first.values())


def cell_stats(study_dir: str, block: str, arm: str) -> dict:
    trace_path = os.path.join(study_dir, "traces", f"{block}.jsonl")
    # A session whose trace is not the frozen one replayed a different load, and its row would not be the same cell.
    with open(trace_path, "rb") as f:
        digest = hashlib.sha256(f.read()).hexdigest()
    if digest != FROZEN[block]:
        raise ValueError(f"{trace_path}: sha256 {digest} is not the frozen {FROZEN[block]}")
    trace = study.read_jsonl(trace_path)
    rows = study.read_jsonl(os.path.join(study_dir, "cells", f"{block}-{arm}", "raw.jsonl"))
    # One row per trace request, or a quantile would be over a different population than the published one.
    if sorted(r["index"] for r in rows) != [t["index"] for t in trace]:
        raise ValueError(f"{study_dir} {block}-{arm}: rows are not one per trace request")
    cold = compulsory(trace_path)
    every = [study.ttft_ms(r) for r in rows]
    warm = [study.ttft_ms(r) for r in rows if r["index"] not in cold]
    return {"n": len(rows), "p50": study.nearest_rank(every, 0.50), "p99": study.nearest_rank(every, 0.99),
            "warm_p99": study.nearest_rank(warm, 0.99), "failed": sum(1 for x in every if math.isinf(x))}


def table(root: str) -> dict:
    return {(s, b, a): cell_stats(os.path.join(root, s, "prefix-route-study"), b, a)
            for s in SESSIONS for b in BLOCKS for a in ARMS}


def main(argv: list[str]) -> int:
    root = argv[0] if argv else os.path.join(HERE, "..", "..", "prefix-route")
    t = table(root)
    print("exploratory, chosen after the rows were seen; LeastQueue ran first in every session")
    print("session | block | LQ p50 | PA p50 | LQ p99 | PA p99 | LQ less PA p99 | LQ p99 without compulsory | "
          "PA p99 without compulsory | failed LQ, PA")
    for b in BLOCKS:
        for s in SESSIONS:
            lq, pa = t[(s, b, "LeastQueue")], t[(s, b, "PrefixAffinity")]
            print(f"{s} | {b} | {lq['p50']:.1f} | {pa['p50']:.1f} | {lq['p99']:.1f} | {pa['p99']:.1f} | "
                  f"{lq['p99'] - pa['p99']:+.1f} | {lq['warm_p99']:.1f} | {pa['warm_p99']:.1f} | "
                  f"{lq['failed']}, {pa['failed']}")
    for b in BLOCKS:
        for a in ARMS:
            vals = [t[(s, b, a)]["p99"] for s in SESSIONS]
            print(f"range of full p99 over the sessions | {b} | {a} | {max(vals) - min(vals):.1f}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
