#!/usr/bin/env python3
"""Scores the GPU case's routing cells against P1 to P5 of hack/prefix-route/2026-12-04-gpu-case/README.md.

  python3 -I hack/eks-serve/gpu-case/score_routing.py <EXDIR>/prefix-route-study [--engine-unpinned]

It reads what prefix-route-study/run.sh writes with PREFIX_CELLS set, and reuses that study's own definitions of a
successful request, TTFT and the engines' counters (score.py), so a number here means what it meant on 2026-10-28.
The first line is the verdict; each prediction then prints PASS, FAIL or MISSING with its numbers.
Exit status: 0 when every prediction could be judged, 2 when any cell was missing or unreadable.

A directory whose study-id.txt names the routing 2×2 (run.sh with ROUTING_STUDY=2x2) is scored against H1 to H5 of
hack/prefix-route/2026-12-09-routing-2x2/README.md instead, with the same definitions and the same exit status.
"""
import collections
import math
import os
import re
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

# The routing 2×2's registration (hack/prefix-route/2026-12-09-routing-2x2/README.md); every constant is copied from it.
STUDY_2X2 = "routing-2x2-2026-12-09"
BLOCKS_2X2 = ("shared-942", "shared-945")
POLICIES_2X2 = ("PrefixAffinity", "PendingPrefill")
BUDGETS_2X2 = (512, 2048)
PRIMARY_2X2 = ("shared-942", 512)
# The widest range of one cell's full p99 over the three archived runs of the prefix cells (2026-10-28, 12-06, 12-08):
# LeastQueue on shared-941, 2,039.4 to 2,279.5 ms.
# A difference no wider is reported as within that spread and given no direction.
SPREAD_MS = 240.1
# H3: the hit ratio PendingPrefill may give up, a sixth of PrefixAffinity's 0.29 gain over LeastQueue on 2026-12-08.
H_DROP_MAX = 0.05
# X-Routing-Pending as the gateway writes it: pending on the chosen backend, least pending, this request's charge.
PENDING_RE = re.compile(r"^(\d+)/(\d+)/(\d+)$")


def arm_2x2(policy, budget):
    """The arm name run.sh and the bench registry give a cell of the 2×2."""
    return f"{policy}-mbt{budget}"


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


def p99_tail(ttft, qualifies):
    """The rows that set a nearest-rank p99, and how many of them can qualify.

    Nearest rank takes the k-th of n sorted values, so n - k + 1 rows sit at or above it.
    Rows tied at the boundary make which of them are "the" tail a choice the evidence does not make.
    So the qualifying count is returned as the smallest and largest it can be over every such choice.
    A failed request counts as infinitely slow (study.ttft_ms), so failures tie with one another at the top.
    """
    n = len(ttft)
    k = max(1, math.ceil(0.99 * n))
    p99 = study.nearest_rank(list(ttft.values()), 0.99)
    size = n - k + 1
    above = sorted((i for i, v in ttft.items() if v > p99), key=lambda i: -ttft[i])
    tied = sorted(i for i, v in ttft.items() if v == p99)
    need = size - len(above)
    sure = sum(1 for i in above if qualifies(i))
    tied_yes = sum(1 for i in tied if qualifies(i))
    tied_no = len(tied) - tied_yes
    return {
        "p99": p99,
        "rank": k,
        "size": size,
        "above": above,
        "tied": tied,
        "qualify_min": sure + max(0, need - tied_no),
        "qualify_max": sure + min(need, tied_yes),
    }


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
    offsets = {r["index"]: r["scheduledOffsetMs"] / 1000 for r in rows}
    backends = {r["index"]: r.get("routedBackend", "?") for r in rows}
    tail = p99_tail(ttft, lambda i: i in first and offsets[i] < COLD_WINDOW_S)
    span_s = (max(offsets.values()) - min(offsets.values())) or 1.0
    return {
        "H": hits / queries if queries > 0 else float("nan"),
        "p50": study.nearest_rank(list(ttft.values()), 0.50),
        "p99": tail["p99"],
        "warm_p99": study.nearest_rank([v for i, v in ttft.items() if i not in first], 0.99),
        "tail": tail,
        "rows": {i: (ttft[i], backends[i], offsets[i], i in first) for i in tail["above"] + tail["tied"]},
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


def cell_rows(study_dir, block, arm):
    """One cell's raw rows."""
    return study.read_jsonl(os.path.join(study_dir, "cells", f"{block}-{arm}", "raw.jsonl"))


def pending_check(rows, policy):
    """Refuses a cell whose rows do not carry X-Routing-Pending exactly where the policy writes it.

    Under PendingPrefill every answered row must carry a well-formed header whose chosen load is not below the least,
    since the gateway reads both before charging; under any other policy no row may carry one.
    Without the header a PendingPrefill row says nothing about what its decision read, and a header under another
    policy means the rows were not routed by the arm they are filed under.
    """
    answered = [r for r in rows if r.get("httpStatus")]
    for r in answered:
        raw = r.get("routingPending", "")
        if policy != "PendingPrefill":
            if raw:
                raise study.Invalid(f"row {r.get('index')} carries X-Routing-Pending {raw!r} under {policy}")
            continue
        m = PENDING_RE.match(raw)
        if not m:
            raise study.Invalid(f"row {r.get('index')} carries X-Routing-Pending {raw!r}, not pending/least/charge")
        if int(m.group(1)) < int(m.group(2)):
            raise study.Invalid(f"row {r.get('index')}: chosen pending {m.group(1)} is below the least, {m.group(2)}")
    return sum(1 for r in answered if r.get("routingPending")), len(answered)


ALL_CELLS_2X2 = [(b, p, n) for b in BLOCKS_2X2 for p in POLICIES_2X2 for n in BUDGETS_2X2]


def validate_2x2(study_dir, capacity, pin_engine, only=None):
    """The prefix study's completeness and validity lines on every 2×2 cell, with its arm's policy and engine pin.

    Returns the failures and the set of (block, policy, budget) cells that failed.
    A failure that is not one cell's, such as the gateway's args or the frozen checksums, fails every cell.
    With only set to one (block, policy, budget), that cell alone is checked, which is how the runner stops after it.
    """
    failures, bad = [], set()
    try:
        identity = study.read_json(os.path.join(study_dir, "identity-start.json"))
        if identity.get("gatewayArgs") != study.REGISTERED_GATEWAY_ARGS:
            return [f"the gateway ran {identity.get('gatewayArgs')}, not {study.REGISTERED_GATEWAY_ARGS}"], set(ALL_CELLS_2X2)
        frozen = study.frozen_checksums("frozen-traces-routing-2x2.sha256", BLOCKS_2X2)
        present = set(os.listdir(os.path.join(study_dir, "cells")))
    except (OSError, ValueError, study.Unscorable) as e:
        return [str(e)], set(ALL_CELLS_2X2)
    registered = {f"{b}-{arm_2x2(p, n)}" for b, p, n in ALL_CELLS_2X2}
    if present - registered:
        failures.append(f"cells {sorted(present - registered)} are not registered")
    for b in BLOCKS_2X2:
        if only and only[0] != b:
            continue
        try:
            trace, checksum = study.load_trace(study_dir, b, frozen)
        except (OSError, ValueError, study.Unscorable) as e:
            failures.append(f"{b}: {e}")
            bad |= {c for c in ALL_CELLS_2X2 if c[0] == b}
            continue
        for p in POLICIES_2X2:
            for n in BUDGETS_2X2:
                if only and only != (b, p, n):
                    continue
                a = arm_2x2(p, n)
                pin = dict(study.REGISTERED_ENGINE_ARGS, max_num_batched_tokens=n)
                try:
                    study.score_cell(study_dir, STUDY_2X2, b, a, trace, checksum, capacity, identity, pin_engine,
                                     policy=p, engine_pin=pin)
                    d = os.path.join(study_dir, "cells", f"{b}-{a}")
                    # The budget is read from the engines' own args even when the pin is not checked.
                    # The kind rehearsal's stub prints it too, so a cell that ran at the wrong budget is refused there.
                    for e in ("a", "b"):
                        with open(os.path.join(d, f"engine-{e}-args.txt")) as f:
                            got = study.engine_args(f.read()) or {}
                        if got.get("max_num_batched_tokens") != n:
                            raise study.Invalid(f"engine {e} logged max_num_batched_tokens "
                                                f"{got.get('max_num_batched_tokens')}, not the arm's {n}")
                    pending_check(cell_rows(study_dir, b, a), p)
                except (OSError, ValueError, KeyError, study.Unscorable, study.Invalid) as e:
                    failures.append(f"{b}-{a}: {e}")
                    bad.add((b, p, n))
    return failures, bad


def same_tail(x, y):
    """True when the two cells' p99 is the same request and the rows above it are the same requests."""
    return x["tail"]["tied"] == y["tail"]["tied"] and set(x["tail"]["above"]) == set(y["tail"]["above"])


def p99_less(x, y):
    """x's full p99 less y's, or None when both are failures.

    A failed request is infinitely slow, so two cells whose p99 rows both failed have no difference: inf - inf is NaN,
    and NaN compares false with everything, which would fall through to "higher".
    """
    if math.isinf(x["p99"]) and math.isinf(y["p99"]):
        return None
    return x["p99"] - y["p99"]


def fmt_less(d, spec):
    """A difference for the tables, or "undefined, both failed" where p99_less had none."""
    return "undefined, both failed" if d is None else format(d, spec)


def fmt_minus(x, y, spec):
    """x less y for the block table, or "undefined, both inf" when both are infinite and so neither is lower.

    A failed request is infinitely slow, so a median or a warm p99 can be infinite in both cells, and inf - inf is NaN.
    """
    if math.isinf(x) and math.isinf(y):
        return "undefined, both inf"
    return format(x - y, spec)


def compare_p99(x, y):
    """How x's full p99 stands against y's: same requests, within the spread of repeated runs, lower or higher."""
    if same_tail(x, y):
        return "not comparable, the same requests set both"
    diff = p99_less(x, y)
    if diff is None:
        return "not comparable, failed requests set both"
    if abs(diff) <= SPREAD_MS:
        return f"within the {SPREAD_MS} ms spread of repeated runs"
    return "lower" if diff < 0 else "higher"


def main_2x2(study_dir, capacity, pin_engine):
    """Scores the routing 2×2 and prints its verdict, the hypotheses, and per-cell and per-block tables."""
    missing, invalid = validate_2x2(study_dir, capacity, pin_engine)
    cells, pending, reasons = {}, {}, {}
    for b in BLOCKS_2X2:
        for p in POLICIES_2X2:
            for n in BUDGETS_2X2:
                a = arm_2x2(p, n)
                # An invalid cell is left out of every comparison, so a valid pair still gets judged
                # and a budget effect is never drawn from an engine that failed its own checks.
                if (b, p, n) in invalid:
                    continue
                try:
                    cells[(b, p, n)] = cell(study_dir, b, a)
                    rows = cell_rows(study_dir, b, a)
                    pending[(b, p, n)] = sum(1 for r in rows if r.get("routingPending")), len(rows)
                    reasons[(b, p, n)] = collections.Counter(r.get("routingReason", "-") for r in rows)
                except (OSError, ValueError, KeyError, study.Unscorable) as e:
                    missing.append(f"{b}-{a}: {e}")
    lines = []

    def pair(b, n):
        return cells.get((b, "PendingPrefill", n)), cells.get((b, "PrefixAffinity", n))

    # H1 and H2 on the primary comparison, the condition the 2026-12-08 tail was measured in.
    pb, pn = PRIMARY_2X2
    pp, pa = pair(pb, pn)
    primary = "MISSING"
    if pp and pa:
        h1 = "different requests" if not same_tail(pp, pa) else "the same requests"
        lines.append(f"H1 tail identity {pb} at {pn}: {h1} set PendingPrefill's and PrefixAffinity's full p99 "
                     f"(predicted different)")
        primary = compare_p99(pp, pa)
        outcome = {"lower": "SUPPORTED", "higher": "REFUTED"}.get(primary, "NOT SUPPORTED")
        lines.append(f"H2 full p99, primary, {pb} at {pn}: {outcome}, PendingPrefill {primary}  "
                     f"{pp['p99']:.1f} against {pa['p99']:.1f} ms")
    else:
        lines.append(f"H1-H2 {pb} at {pn}: MISSING")
    for b in BLOCKS_2X2:
        for n in BUDGETS_2X2:
            if (b, n) == PRIMARY_2X2:
                continue
            pp, pa = pair(b, n)
            if pp and pa:
                lines.append(f"H2 full p99, secondary, {b} at {n}: PendingPrefill {compare_p99(pp, pa)}  "
                             f"{pp['p99']:.1f} against {pa['p99']:.1f} ms")
    held = judged = 0
    for b in BLOCKS_2X2:
        for n in BUDGETS_2X2:
            pp, pa = pair(b, n)
            if pp and pa:
                judged += 1
                ok = pp["H"] >= pa["H"] - H_DROP_MAX
                held += ok
                lines.append(f"H3 hit ratio {b} at {n}: {'HELD' if ok else 'REFUTED'}  "
                             f"PendingPrefill {pp['H']:.4f} against PrefixAffinity {pa['H']:.4f} (at most {H_DROP_MAX} lower)")
    for b in BLOCKS_2X2:
        for p in POLICIES_2X2:
            big, small = cells.get((b, p, 2048)), cells.get((b, p, 512))
            if big and small:
                lines.append(f"H4 budget {b} {p}: the full p99 at 2048 against 512 is {compare_p99(big, small)}  "
                             f"{big['p99']:.1f} against {small['p99']:.1f} ms")
    # H5 is reported only: one run per cell gives a difference of differences no interval.
    for b in BLOCKS_2X2:
        gains = {}
        for n in BUDGETS_2X2:
            pp, pa = pair(b, n)
            if pp and pa:
                gains[n] = p99_less(pa, pp)
        if len(gains) == 2 and None not in gains.values():
            # Two gains of the same infinite sign, a failed p99 at both budgets, have no difference either.
            both = gains[512] - gains[2048]
            both = "undefined, failed requests set both gains" if math.isnan(both) else f"{both:+.1f} ms"
            lines.append(f"H5 interaction {b} (reported, not judged): PrefixAffinity less PendingPrefill full p99 "
                         f"{gains[512]:+.1f} ms at 512, {gains[2048]:+.1f} ms at 2048, difference {both}")

    if missing:
        print("verdict: incomplete, " + "; ".join(missing))
    else:
        summary = (f"H2 primary ({pb} at {pn}): PendingPrefill {primary}; H3 held in {held} of {judged} pairs")
        if not pin_engine:
            # A stub engine is not vLLM, so an unpinned run is a rehearsal of the path and never the registered result.
            print(f"verdict: rehearsal only, not a result: the engine pin was not checked; {summary}")
        else:
            print(f"verdict: {summary}")
    for l in lines:
        print(l)
    if not pin_engine:
        print("engine pin: NOT CHECKED (--engine-unpinned, the kind rehearsal's stub engines); the batch budget was read from the engines' args")
    print(f"capacity bar: {capacity} tokens within {study.CAPACITY_TOLERANCE:.0%}")
    print("cell | block | policy | budget | n | H | p50 ms | p99 ms | p99 without compulsory misses ms | goodput req/s "
          "| pending header rows | routing reasons")
    for (b, p, n), c in sorted(cells.items()):
        got, total_rows = pending[(b, p, n)]
        why = ", ".join(f"{k} {v}" for k, v in sorted(reasons[(b, p, n)].items()))
        print(f"cell | {b} | {p} | {n} | {c['n']} | {c['H']:.4f} | {c['p50']:.1f} | {c['p99']:.1f} | "
              f"{c['warm_p99']:.1f} | {c['goodput']:.3f} | {got} of {total_rows} | {why}")
    # Per block, each budget's PendingPrefill against PrefixAffinity, as differences a reader can check by hand.
    print("block | budget | p99 PendingPrefill less PrefixAffinity ms | tails | H less | p50 less ms | "
          "p99 without compulsory misses less ms | goodput less req/s")
    for b in BLOCKS_2X2:
        for n in BUDGETS_2X2:
            pp, pa = pair(b, n)
            if not (pp and pa):
                print(f"block | {b} | {n} | MISSING")
                continue
            print(f"block | {b} | {n} | {fmt_less(p99_less(pp, pa), '+.1f')} | {'same' if same_tail(pp, pa) else 'different'} | "
                  f"{pp['H'] - pa['H']:+.4f} | {fmt_minus(pp['p50'], pa['p50'], '+.1f')} | "
                  f"{fmt_minus(pp['warm_p99'], pa['warm_p99'], '+.1f')} | "
                  f"{pp['goodput'] - pa['goodput']:+.3f}")
    print("tail | block | policy | budget | p99 rank of n | above p99, tied | index ttft-ms backend offset-s compulsory, slowest first")
    for (b, p, n), c in sorted(cells.items()):
        t = c["tail"]
        rows = "; ".join(
            f"{i} {c['rows'][i][0]:.1f} {c['rows'][i][1]} {c['rows'][i][2]:.2f} {'yes' if c['rows'][i][3] else 'no'}"
            for i in t["above"] + t["tied"])
        print(f"tail | {b} | {p} | {n} | {t['rank']} of {c['n']} | {len(t['above'])}, {len(t['tied'])} | {rows}")
    return 2 if missing else 0


def check_one_2x2(study_dir, capacity, pin_engine, name):
    """The runner's per-cell stop: 0 when the named 2×2 cell passes its validity checks, 2 with the reason otherwise."""
    match = [c for c in ALL_CELLS_2X2 if f"{c[0]}-{arm_2x2(c[1], c[2])}" == name]
    if not match:
        print(f"{name} is not a registered 2×2 cell", file=sys.stderr)
        return 2
    failures, bad = validate_2x2(study_dir, capacity, pin_engine, only=match[0])
    # validate_2x2 skips every other cell in this mode, so a cell not run yet is never a failure here.
    # Any failure left is this cell's or the whole study's, such as an unregistered cell directory, and both stop the run.
    if failures:
        print("; ".join(failures), file=sys.stderr)
        return 2
    return 0


def main(argv):
    args = list(argv)
    pin_engine = "--engine-unpinned" not in args
    args = [x for x in args if x != "--engine-unpinned"]
    capacity = study.CAPACITY_TOKENS
    if "--capacity-tokens" in args:
        i = args.index("--capacity-tokens")
        capacity = int(args[i + 1])
        del args[i:i + 2]
    # The capacity bar is part of the registration, so only the kind rehearsal, which is never a result, may move it.
    if pin_engine and capacity != study.CAPACITY_TOKENS:
        print(f"--capacity-tokens {capacity} differs from the registered {study.CAPACITY_TOKENS}; "
              "it is accepted only with --engine-unpinned", file=sys.stderr)
        return 2
    cell_only = None
    if "--cell" in args:
        i = args.index("--cell")
        cell_only = args[i + 1]
        del args[i:i + 2]
    study_dir = args[0]
    if cell_only is not None:
        return check_one_2x2(study_dir, capacity, pin_engine, cell_only)
    try:
        with open(os.path.join(study_dir, "study-id.txt")) as f:
            if f.read().strip() == STUDY_2X2:
                return main_2x2(study_dir, capacity, pin_engine)
    except OSError:
        # The prefix path below reports an unreadable study-id.txt as its own incomplete verdict.
        pass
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
        # "Not below" is P2's registered refutation and stays the verdict; with both tails infinite the line says that
        # nothing was measured between them, so a reader does not take the FAIL for a measured difference.
        seen = f"{pa['warm_p99']:.1f} against {lq['warm_p99']:.1f} ms"
        if math.isinf(pa["warm_p99"]) and math.isinf(lq["warm_p99"]):
            seen += "; both tails were infinite, so neither is below the other and no difference was measured"
        judge("P2 p99 without compulsory misses", b, pa["warm_p99"] < lq["warm_p99"], seen)
        if b == "shared-942":
            # A tie at the boundary can leave the count of qualifying rows undecided.
            # That is a refusal, not a PASS or a FAIL, because which rows form the five is not in the evidence.
            undecided = [a for a, c in (("PrefixAffinity", pa), ("LeastQueue", lq))
                         if c["tail"]["qualify_min"] < COLD_TAIL_MIN <= c["tail"]["qualify_max"]]
            if undecided:
                missing.append(f"P3 {b}: a tie at the p99 boundary leaves {', '.join(undecided)} undecided")
            else:
                ok = all(c["tail"]["qualify_min"] >= COLD_TAIL_MIN for c in (pa, lq))
                judge("P3 tail set by cold misses", b, ok,
                      f"PrefixAffinity {pa['tail']['qualify_min']} of {pa['tail']['size']}, LeastQueue {lq['tail']['qualify_min']} of {lq['tail']['size']}")
        judge("P4 goodput", b, pa["goodput"] >= lq["goodput"], f"{pa['goodput']:.3f} against {lq['goodput']:.3f} requests/s within {GOODPUT_TTFT_MS:.0f} ms")
        # P5 is the claim run 2 failed; it is printed as an outcome and does not decide the verdict, as registered.
        # When both arms' p99 is the same request, and the rows above it are the same requests too, the gap is that one request measured twice.
        # No direction is printed then; this is a reporting rule, and the numbers stay on the line.
        # Matching tails alone are not enough, because the boundary can be a different request in each arm.
        # On 2026-12-08 shared-942 printed "not lower" for 22.4 ms between two measurements of index 6.
        same = pa["tail"]["tied"] == lq["tail"]["tied"] and set(pa["tail"]["above"]) == set(lq["tail"]["above"])
        outcome = "same requests in both arms, not comparable" if same else ("lower" if pa["p99"] < lq["p99"] else "not lower")
        lines.append(f"P5 full p99 (reported, predicted unreliable) {b}: {outcome}  {pa['p99']:.1f} against {lq['p99']:.1f} ms")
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
    # The rows behind each p99, so a reader can see when two arms' tails are the same requests.
    print("tail | arm | block | p99 rank of n | above p99, tied | index ttft-ms backend offset-s compulsory, slowest first")
    for (b, a), c in sorted(cells.items()):
        t = c["tail"]
        rows = "; ".join(
            f"{i} {c['rows'][i][0]:.1f} {c['rows'][i][1]} {c['rows'][i][2]:.2f} {'yes' if c['rows'][i][3] else 'no'}"
            for i in t["above"] + t["tied"])
        print(f"tail | {a} | {b} | {t['rank']} of {c['n']} | {len(t['above'])}, {len(t['tied'])} | {rows}")
    return 2 if missing else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
