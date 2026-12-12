#!/usr/bin/env python3
"""Scores the pooled-against-dedicated study, docs/superpowers/specs/2026-12-12-pooled-vs-dedicated-registration.md.

  python3 -I hack/eks-serve/pool-study/score_pool.py <run dir> [<diagnostic dir>]

It reads <run dir>/study-id.txt and <run dir>/cells/<seed>-<arm>/raw.jsonl for the six registered cells.
The tenants, the served definition, the SLO figures and the traces are the GPU-hours-saved study's (score_saved.py), so a
number here means what it meant there.
It judges the rows only: the trace, the stamps, the population and which backend each tenant reached.
What the rows cannot show, the engines' arguments, the nodes and the gateway's build, is the runner's to check.

The first line is the verdict; the comparison is descriptive, a count of blocks in each direction with no p-value,
because three blocks of one run each give no interval and no exchangeable null.
Exit status: 0 when all six cells were scored, 2 when any was missing or failed a check.
"""
import collections
import hashlib
import math
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
HOLDCAP = os.path.join(HERE, "..", "holdcap-study")
sys.path.insert(0, HOLDCAP)
import score  # noqa: E402
import score_saved as saved  # noqa: E402
from score import CONTENDER, PREMIUM, Unscorable  # noqa: E402

STUDY = "pooled-vs-dedicated-2026-12-12"
SEEDS = (851, 852, 853)
DEDICATED, POOLED = "Dedicated2", "Pooled2"
ARMS = (DEDICATED, POOLED)
# The order the runner computes, sha256("<seed>/<arm>") ascending, written out so a change to either is visible.
ORDER = {851: (DEDICATED, POOLED), 852: (POOLED, DEDICATED), 853: (DEDICATED, POOLED)}
# The backends each tenant may reach under each arm, as the gateway writes them in X-Routing-Backend.
BACKENDS = {
    DEDICATED: {PREMIUM: {"pool-premium/qwen-premium"}, CONTENDER: {"pool-contender/qwen-contender"}},
    POOLED: {PREMIUM: {"pool-shared/qwen-a", "pool-shared/qwen-b"},
             CONTENDER: {"pool-shared/qwen-a", "pool-shared/qwen-b"}},
}
POLICY = "LeastQueue"
DEFAULT_DIAGNOSTIC = os.path.join(HOLDCAP, "diagnostic")


def order(seed: int) -> tuple[str, ...]:
    keyed = sorted((hashlib.sha256(f"{seed}/{a}".encode()).hexdigest(), a) for a in ARMS)
    return tuple(a for _, a in keyed)


def frozen_trace(diagnostic: str, seed: int) -> tuple[list[dict], str]:
    """The block's full two-tenant trace, refused unless its bytes are the ones the diagnostic's SHA256SUMS froze."""
    name = f"trace-off-{seed - 850}.jsonl"
    sums = {}
    with open(os.path.join(diagnostic, "SHA256SUMS")) as f:
        for line in f:
            if line.strip():
                digest, file = line.split()
                sums[file.removeprefix("./")] = digest
    path = os.path.join(diagnostic, name)
    with open(path, "rb") as f:
        digest = hashlib.sha256(f.read()).hexdigest()
    if sums.get(name) != digest:
        raise Unscorable(f"{name} hashes to {digest}, not the frozen {sums.get(name)}")
    return score.read_jsonl(path), digest


def check_rows(rows: list[dict], trace: list[dict], checksum: str, arm: str) -> None:
    """Raises Unscorable when a row is not this cell's, or a tenant reached a backend its arm does not give it."""
    if sorted(r.get("index") for r in rows) != [t["index"] for t in trace]:
        raise Unscorable("the rows are not one per trace request")
    tenant_of = {t["index"]: t["tenant"] for t in trace}
    for r in rows:
        i = r["index"]
        if r.get("study") != STUDY or r.get("arm") != arm:
            raise Unscorable(f"row {i} is stamped {r.get('study')}/{r.get('arm')}, not {STUDY}/{arm}")
        if r.get("traceChecksum") != checksum:
            raise Unscorable(f"row {i} names trace {r.get('traceChecksum')}, not the frozen {checksum}")
        if r.get("tenant") != tenant_of[i]:
            raise Unscorable(f"row {i} is tenant {r.get('tenant')}, the trace says {tenant_of[i]}")
        # A row the gateway answered carries its routing decision; one it never answered has none to check.
        if r.get("httpStatus") == 200:
            if r.get("routingPolicy") != POLICY:
                raise Unscorable(f"row {i} was routed under {r.get('routingPolicy')!r}, not {POLICY}")
            if r.get("routedBackend") not in BACKENDS[arm][r["tenant"]]:
                raise Unscorable(f"row {i} ({r['tenant']}) reached {r.get('routedBackend')!r}, which {arm} does not give it")


class Cell:
    def __init__(self, run: str, seed: int, arm: str, diagnostic: str):
        trace, checksum = frozen_trace(diagnostic, seed)
        rows = score.read_jsonl(os.path.join(run, "cells", f"{seed}-{arm}", "raw.jsonl"))
        check_rows(rows, trace, checksum, arm)
        self.premium = saved.Tenant(rows, PREMIUM)
        self.contender = saved.Tenant(rows, CONTENDER)
        # How each tenant's answered requests spread over the backends, which is what pooling changes.
        self.spread = collections.Counter((r["tenant"], r["routedBackend"]) for r in rows if r.get("httpStatus") == 200)


def direction(diffs: list[float]) -> str:
    lower, higher = sum(d < 0 for d in diffs), sum(d > 0 for d in diffs)
    if lower == len(diffs):
        return f"lower in {lower} of {len(diffs)} blocks"
    if higher == len(diffs):
        return f"higher in {higher} of {len(diffs)} blocks"
    return f"mixed: lower in {lower}, higher in {higher}, equal in {len(diffs) - lower - higher} of {len(diffs)} blocks"


def fmt(x: float) -> str:
    return "inf" if math.isinf(x) else f"{x:.1f}"


def score_run(run: str, diagnostic: str = DEFAULT_DIAGNOSTIC) -> tuple[int, list[str]]:
    missing = []
    try:
        with open(os.path.join(run, "study-id.txt")) as f:
            if f.read().strip() != STUDY:
                missing.append(f"study-id.txt does not name {STUDY}")
    except OSError as e:
        missing.append(f"study-id.txt: {e}")
    for seed in SEEDS:
        if order(seed) != ORDER[seed]:
            missing.append(f"block {seed}: the computed order {order(seed)} is not the registered {ORDER[seed]}")
    cells = {}
    for seed in SEEDS:
        for arm in ARMS:
            try:
                cells[(seed, arm)] = Cell(run, seed, arm, diagnostic)
            except (OSError, ValueError, KeyError, Unscorable) as e:
                missing.append(f"{seed}-{arm}: {e}")
    if missing:
        return 2, ["verdict: incomplete, " + "; ".join(missing)]
    p99 = [cells[(s, POOLED)].premium.p99 - cells[(s, DEDICATED)].premium.p99 for s in SEEDS]
    p95 = [cells[(s, POOLED)].contender.p95 - cells[(s, DEDICATED)].contender.p95 for s in SEEDS]
    lines = [f"verdict: premium TTFT p99 under Pooled2 {direction(p99)}; contender p95 to last token {direction(p95)}",
             "descriptive: one run per block, no interval and no p-value",
             "block | arm | premium TTFT p99 ms | premium served | premium SLO | contender p50 ms | contender p95 ms | "
             "contender within 25 s | contender SLO"]
    for s in SEEDS:
        for a in ARMS:
            c = cells[(s, a)]
            lines.append(f"{s} | {a} | {fmt(c.premium.p99)} | {c.premium.served:.4f} | {'met' if c.premium.ok else 'missed'} | "
                         f"{fmt(c.contender.p50)} | {fmt(c.contender.p95)} | {c.contender.within:.4f} | "
                         f"{'met' if c.contender.ok else 'missed'}")
    lines.append("block | Pooled2 less Dedicated2: premium TTFT p99 ms | contender p95 ms")
    for s, d99, d95 in zip(SEEDS, p99, p95):
        lines.append(f"{s} | {d99:+.1f} | {d95:+.1f}")
    lines.append("spread | block | arm | tenant on backend: answered rows")
    for s in SEEDS:
        for a in ARMS:
            parts = [f"{t} on {b}: {n}" for (t, b), n in sorted(cells[(s, a)].spread.items())]
            lines.append(f"spread | {s} | {a} | " + "; ".join(parts))
    return 0, lines


def main(argv: list[str]) -> int:
    if not argv:
        print(__doc__, file=sys.stderr)
        return 2
    code, lines = score_run(argv[0], *argv[1:2])
    print("\n".join(lines))
    return code


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
