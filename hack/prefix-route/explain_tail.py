#!/usr/bin/env python3
"""Attribute each shared cell's TTFT p99 to the requests that set it, from a run's committed archive alone.

  python3 -I hack/prefix-route/explain_tail.py hack/prefix-route/2026-10-28-run2/prefix-route-study

The question it answers: is a block's p99 set by requests that prefix routing could have helped, or by compulsory misses?
A compulsory miss is the first request in the trace for its prefix group; no routing policy can give it a cache hit.
TTFT is the scorer's definition, first token minus the scheduled instant, and the p99 is the nearest rank over every row.
It reads only raw.jsonl and the trace, so it can be re-run by anyone on the archive and needs no cluster.
"""
import json
import math
import os
import sys


def load(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def ttft_ms(r):
    if r.get("httpStatus") != 200 or not r.get("firstTokenUnixNanos"):
        return math.inf
    return (r["firstTokenUnixNanos"] - (r["replayOriginUnixNanos"] + r["scheduledOffsetMs"] * 1_000_000)) / 1e6


def nearest_rank(values, q):
    s = sorted(values)
    return s[max(1, math.ceil(q * len(s))) - 1]


def cell_view(study, block, arm):
    rows = load(os.path.join(study, "cells", f"{block}-{arm}", "raw.jsonl"))
    trace = load(os.path.join(study, "traces", f"{block}.jsonl"))
    seen, first = set(), set()
    for t in trace:
        if t["prefixGroup"] not in seen:
            seen.add(t["prefixGroup"])
            first.add(t["index"])
    by_index = {r["index"]: r for r in rows}
    ttfts = {i: ttft_ms(r) for i, r in by_index.items()}
    p99 = nearest_rank(list(ttfts.values()), 0.99)
    # The rows at or above the p99 are the ones that set it: the p99 is the smallest of them.
    tail = sorted((i for i, v in ttfts.items() if v >= p99), key=lambda i: -ttfts[i])
    warm = [v for i, v in ttfts.items() if i not in first]
    cold = [v for i, v in ttfts.items() if i in first]
    return {
        "p99": p99, "tail": tail, "first": first, "ttfts": ttfts, "rows": by_index,
        "warm_p99": nearest_rank(warm, 0.99), "cold_p99": nearest_rank(cold, 0.99), "n_cold": len(cold), "n": len(rows),
    }


def main():
    study = sys.argv[1]
    blocks = sorted({d.rsplit("-", 1)[0] for d in os.listdir(os.path.join(study, "cells")) if d.startswith("shared-")})
    arms = ["RoundRobin", "LeastQueue", "PrefixAffinity"]
    print("block | arm | n | compulsory misses | p99 ms | rows at or above p99 | of them compulsory | p99 of warm rows ms | p99 of compulsory rows ms")
    views = {}
    for b in blocks:
        for a in arms:
            v = cell_view(study, b, a)
            views[(b, a)] = v
            cold_tail = sum(1 for i in v["tail"] if i in v["first"])
            print(f"{b} | {a} | {v['n']} | {v['n_cold']} | {v['p99']:.1f} | {len(v['tail'])} | {cold_tail} | {v['warm_p99']:.1f} | {v['cold_p99']:.1f}")
    print()
    print("Compulsory misses under PrefixAffinity are routed by its no-match rule, least queue.")
    print("block | compulsory rows where PrefixAffinity and LeastQueue chose the same backend | mean |TTFT difference| on them ms")
    for b in blocks:
        pa, lq = views[(b, "PrefixAffinity")], views[(b, "LeastQueue")]
        same, diffs = 0, []
        for i in pa["first"]:
            if pa["rows"][i].get("routedBackend") == lq["rows"][i].get("routedBackend"):
                same += 1
                diffs.append(abs(pa["ttfts"][i] - lq["ttfts"][i]))
        mean = sum(diffs) / len(diffs) if diffs else float("nan")
        print(f"{b} | {same} of {len(pa['first'])} | {mean:.1f}")
    print()
    for b in blocks:
        print(f"{b}: the rows setting each arm's p99 (index, offset s, TTFT ms, compulsory, backend)")
        for a in arms:
            v = views[(b, a)]
            parts = [f"{i}@{v['rows'][i]['scheduledOffsetMs'] / 1000:.1f}s={v['ttfts'][i]:.0f}{'*' if i in v['first'] else ''}"
                     f"/{v['rows'][i].get('routedBackend', '?').rsplit('/', 1)[-1]}" for i in v["tail"]]
            print(f"  {a}: " + ", ".join(parts))
    return 0


if __name__ == "__main__":
    sys.exit(main())
