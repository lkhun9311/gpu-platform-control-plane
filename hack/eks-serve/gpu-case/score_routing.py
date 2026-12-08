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
# Extra 4: the gateway's own first-content histogram (PR #758), read from the cell's gateway scrapes.
# Its buckets are coarse (1, 1.5, 2.5, 5 s), so it is reported as the bucket bound a quantile falls under and judged by nothing.
FIRST_CONTENT = "gpuaas_gateway_time_to_first_content_seconds_bucket"


def bucket_counts(path):
    """Cumulative counts by bucket bound, summed over every label set, from one Prometheus text scrape."""
    out = {}
    with open(path) as f:
        for line in f:
            if not line.startswith(FIRST_CONTENT + "{"):
                continue
            labels, value = line.rsplit(" ", 1)
            le = labels.split('le="', 1)[1].split('"', 1)[0]
            bound = float("inf") if le == "+Inf" else float(le)
            out[bound] = out.get(bound, 0.0) + float(value)
    return out


def histogram_bound(d, q):
    """The smallest bucket bound holding the q quantile of the cell's gateway first content, or None without the series."""
    try:
        before = bucket_counts(os.path.join(d, "metrics-gateway-before.prom"))
        after = bucket_counts(os.path.join(d, "metrics-gateway-after.prom"))
    except OSError:
        return None
    delta = {b: after[b] - before.get(b, 0.0) for b in after}
    total = delta.get(float("inf"), 0.0)
    if total <= 0:
        return None
    for b in sorted(delta):
        if delta[b] >= q * total:
            return b
    return None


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
        "gw_p50": histogram_bound(d, 0.50),
        "gw_p99": histogram_bound(d, 0.99),
    }


def validate(study_dir, capacity, pin_engine):
    """Runs the prefix study's own completeness and validity lines on every selected cell; returns the failures."""
    failures = []
    try:
        with open(os.path.join(study_dir, "study-id.txt")) as f:
            sid = f.read().strip()
        if sid != study.STUDY:
            return [f"study-id.txt names {sid!r}, not {study.STUDY}"]
        identity = study.read_json(os.path.join(study_dir, "identity-start.json"))
        if identity.get("gatewayArgs") != study.REGISTERED_GATEWAY_ARGS:
            return [f"the gateway ran {identity.get('gatewayArgs')}, not {study.REGISTERED_GATEWAY_ARGS}"]
        frozen = study.frozen_checksums()
    except (OSError, ValueError, study.Unscorable) as e:
        return [str(e)]
    for b in BLOCKS:
        try:
            trace, checksum = study.load_trace(study_dir, b, frozen)
        except (OSError, ValueError, study.Unscorable) as e:
            failures.append(f"{b}: {e}")
            continue
        for a in ARMS:
            try:
                study.score_cell(study_dir, sid, b, a, trace, checksum, capacity, identity, pin_engine)
            except (OSError, ValueError, KeyError, study.Unscorable, study.Invalid) as e:
                failures.append(f"{b}-{a}: {e}")
    return failures


def main(argv):
    args = list(argv)
    pin_engine = "--engine-unpinned" not in args
    args = [x for x in args if x != "--engine-unpinned"]
    capacity = study.CAPACITY_TOKENS
    if "--capacity-tokens" in args:
        i = args.index("--capacity-tokens")
        capacity = int(args[i + 1])
        del args[i:i + 2]
    study_dir = args[0]
    cells = {}
    # A cell the prefix study would call unscorable or invalid makes this verdict incomplete, whatever its numbers say.
    missing = validate(study_dir, capacity, pin_engine)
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
        # P3 is registered for shared-942 only, so the summary names where each prediction was judged.
        # On 2026-12-08 the old wording, "P1 to P4 held in both blocks", claimed a P3 result for shared-941 that was never judged.
        print("verdict: P1, P2 and P4 held in both blocks, and P3 in shared-942")
    else:
        print("verdict: not met, " + ", ".join(l.split(":")[0] for l in lines if ": FAIL" in l))
    for l in lines:
        print(l)
    print("arm | block | n | H | p50 ms | p99 ms | p99 without compulsory misses ms | goodput req/s | gateway first content p50, p99 at most s")
    for (b, a), c in sorted(cells.items()):
        gw = "not scraped" if c["gw_p50"] is None else f"{c['gw_p50']:g}, {c['gw_p99']:g}"
        print(f"{a} | {b} | {c['n']} | {c['H']:.4f} | {c['p50']:.1f} | {c['p99']:.1f} | {c['warm_p99']:.1f} | {c['goodput']:.3f} | {gw}")
    return 2 if missing else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
