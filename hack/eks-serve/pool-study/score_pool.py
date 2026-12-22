#!/usr/bin/env python3
"""Scores the pooled-against-dedicated study, docs/superpowers/specs/2026-12-12-pooled-vs-dedicated-registration.md.

  python3 -I hack/eks-serve/pool-study/score_pool.py <run dir> [<diagnostic dir>]

It reads <run dir>/study-id.txt and, for each of the six registered cells, <run dir>/cells/<seed>-<arm>/raw.jsonl,
samples.jsonl and cell.json; a STOPPED file in <run dir> makes the study incomplete whatever rows exist.
The tenants, the served definition, the SLO figures and the traces are the GPU-hours-saved study's (score_saved.py), so a
number here means what it meant there.
It judges the rows and the samples: the trace, the stamps, the population, each row's dispatch within 50 ms, which
backend each tenant reached, and samples every 15 s or less across the replay showing the cell's own Pods, unrestarted.
What these cannot show, the engines' arguments, the nodes and the gateway's build, is the runner's to check.

The first line is the verdict; the comparison is descriptive, a count of blocks in each direction with no p-value,
because three blocks of one run each give no interval and no exchangeable null.
Exit status: 0 when all six cells were scored, 2 when any was missing or failed a check.
"""
import collections
import hashlib
import json
import math
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
HOLDCAP = os.path.join(HERE, "..", "holdcap-study")
sys.path.insert(0, HOLDCAP)
sys.path.insert(0, os.path.join(HERE, ".."))
import attempts  # noqa: E402
import score  # noqa: E402
import score_saved as saved  # noqa: E402
from score import CONTENDER, DISPATCH_MAX_NS, PREMIUM, SAMPLE_GAP_NS, Unscorable, scheduled  # noqa: E402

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
    offset_of = {t["index"]: t["offsetMs"] for t in trace}
    for r in rows:
        i = r["index"]
        # Dispatch lateness and every latency are measured from the row's own offset, so a shifted one would move them.
        if r.get("scheduledOffsetMs") != offset_of[i]:
            raise Unscorable(f"row {i} is scheduled at {r.get('scheduledOffsetMs')} ms, the trace says {offset_of[i]} ms")
        if r.get("study") != STUDY or r.get("arm") != arm:
            raise Unscorable(f"row {i} is stamped {r.get('study')}/{r.get('arm')}, not {STUDY}/{arm}")
        if r.get("traceChecksum") != checksum:
            raise Unscorable(f"row {i} names trace {r.get('traceChecksum')}, not the frozen {checksum}")
        if r.get("tenant") != tenant_of[i]:
            raise Unscorable(f"row {i} is tenant {r.get('tenant')}, the trace says {tenant_of[i]}")
        if not r.get("replayOriginUnixNanos") or not r.get("sendUnixNanos") or not r.get("returnedUnixNanos"):
            raise Unscorable(f"row {i} lacks its replay timing")
        # A late dispatch would let the sender's own delay, not the topology, shape the latencies compared.
        late = r["sendUnixNanos"] - scheduled(r)
        if late > DISPATCH_MAX_NS:
            raise Unscorable(f"row {i} was dispatched {late / 1e6:.1f} ms after its scheduled instant, over 50 ms")
        # The gateway names its route before proxying, so a row carries it whether the engine then answered or failed.
        # Only a row with neither field never reached a routing decision, and only that one is not checked.
        if r.get("httpStatus") == 200 or r.get("routingPolicy") is not None or r.get("routedBackend") is not None:
            if r.get("routingPolicy") != POLICY:
                raise Unscorable(f"row {i} was routed under {r.get('routingPolicy')!r}, not {POLICY}")
            if r.get("routedBackend") not in BACKENDS[arm][r["tenant"]]:
                raise Unscorable(f"row {i} ({r['tenant']}) reached {r.get('routedBackend')!r}, which {arm} does not give it")


def check_samples(samples: list[dict], rows: list[dict], meta: dict) -> None:
    """Raises Unscorable unless the samples cover the replay, its start and last return included as edges, with no gap
    over 15 s, and every sample in it shows the cell's own engine and gateway Pods with no restart."""
    start = min(r["replayOriginUnixNanos"] for r in rows)
    end = max(r["returnedUnixNanos"] for r in rows)
    inside = sorted((x for x in samples if start <= x["t"] <= end), key=lambda x: x["t"])
    edges = [start] + [x["t"] for x in inside] + [end]
    worst = max(b - a for a, b in zip(edges, edges[1:]))
    if worst > SAMPLE_GAP_NS:
        raise Unscorable(f"a {worst / 1e9:.1f} s gap between samples during the replay")
    for x in inside:
        for pod in ("engine1", "engine2", "gateway"):
            if x.get(f"{pod}UID") != meta.get(f"{pod}UID"):
                raise Unscorable(f"the {pod} Pod at {x['t']} was {x.get(f'{pod}UID')}, not the cell's {meta.get(f'{pod}UID')}")
            if str(x.get(f"{pod}Restarts")) != "0":
                raise Unscorable(f"the {pod} Pod had restarted at {x['t']}")


class Cell:
    """One cell's checked rows; require_complete is False only for the runner's own check before it marks the cell."""

    def __init__(self, run: str, seed: int, arm: str, diagnostic: str, require_complete: bool = True):
        trace, checksum = frozen_trace(diagnostic, seed)
        d = os.path.join(run, "cells", f"{seed}-{arm}")
        rows = score.read_jsonl(os.path.join(d, "raw.jsonl"))
        with open(os.path.join(d, "cell.json")) as f:
            meta = json.load(f)
        # A cell the runner failed after its rows were exported still has six complete-looking files of rows.
        if require_complete and meta.get("outcome") != "complete":
            raise Unscorable(f"the runner recorded outcome {meta.get('outcome')!r}")
        check_rows(rows, trace, checksum, arm)
        # The rows name the first backend chosen, so a request a second attempt carried elsewhere would be misattributed.
        names = (meta.get("engine1"), meta.get("engine2"))
        if not all(isinstance(n, str) and n for n in names) or names[0] == names[1]:
            raise Unscorable(f"cell.json names engines {names}, not two distinct ones")
        engines = {n: (os.path.join(d, f"metrics-engine-{k}-before.prom"), os.path.join(d, f"metrics-engine-{k}-after.prom"))
                   for k, n in enumerate(names, 1)}
        # Dedicated2 gives each tenant one backend, so a request that reached none was not retried and is scored as not
        # served, which is how the registration counts a failed request.
        one = all(len(b) == 1 for b in BACKENDS[arm].values())
        why = attempts.why_not_single_attempt(rows, engines, (os.path.join(d, "metrics-gateway-before.prom"),
                                                              os.path.join(d, "metrics-gateway-after.prom")), one)
        if why:
            raise Unscorable(why)
        check_samples(score.read_jsonl(os.path.join(d, "samples.jsonl")), rows, meta)
        self.premium = saved.Tenant(rows, PREMIUM)
        self.contender = saved.Tenant(rows, CONTENDER)
        # How each tenant's answered requests spread over the backends, which is what pooling changes.
        self.spread = collections.Counter((r["tenant"], r["routedBackend"]) for r in rows if r.get("httpStatus") == 200)


def delta(pooled: float, dedicated: float) -> float | None:
    """Pooled2 less Dedicated2, or None when both are infinitely slow and so neither is lower.

    A request not served is infinitely slow (registration, section 3), so one infinite quantile against a finite one is
    a direction, but two infinite ones have no order, and inf - inf would be NaN, which compares as neither.
    """
    if math.isinf(pooled) and math.isinf(dedicated):
        return None
    return pooled - dedicated


def direction(diffs: list[float | None]) -> str:
    # An undefined block is neither lower nor higher, so it keeps an expectation of 3 of 3 from holding without
    # contradicting one, and it is never counted as a measured equality.
    lower = sum(d is not None and d < 0 for d in diffs)
    higher = sum(d is not None and d > 0 for d in diffs)
    undefined = sum(d is None for d in diffs)
    if lower == len(diffs):
        return f"lower in {lower} of {len(diffs)} blocks"
    if higher == len(diffs):
        return f"higher in {higher} of {len(diffs)} blocks"
    equal = len(diffs) - lower - higher - undefined
    return (f"mixed: lower in {lower}, higher in {higher}, equal in {equal}, undefined in {undefined} "
            f"of {len(diffs)} blocks")


def fmt_delta(d: float | None) -> str:
    return "undefined, both inf" if d is None else f"{d:+.1f}"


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
    # The runner writes STOPPED on any failed check, including ones after the last cell's rows were exported.
    if os.path.exists(os.path.join(run, "STOPPED")):
        with open(os.path.join(run, "STOPPED")) as f:
            missing.append(f"the runner stopped: {f.read().strip()}")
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
    p99 = [delta(cells[(s, POOLED)].premium.p99, cells[(s, DEDICATED)].premium.p99) for s in SEEDS]
    p95 = [delta(cells[(s, POOLED)].contender.p95, cells[(s, DEDICATED)].contender.p95) for s in SEEDS]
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
        lines.append(f"{s} | {fmt_delta(d99)} | {fmt_delta(d95)}")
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
