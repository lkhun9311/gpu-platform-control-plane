"""Scores the hold-cap reproduction study against its registration.

The registration is docs/superpowers/specs/2026-12-13-holdcap-reproduce-registration.md; every constant and rule here is
copied from it, and a rule it does not state is not applied.

    python3 hack/eks-serve/holdcap-study/score_reproduce.py <run dir> [--traces <diagnostic dir>]

Exits 0 only on "reproduced"; 1 on "not reproduced" or "inconclusive"; 2 on a usage error.
The SLO, the served definition and the validity checks are the capacity study's, read from score_saved.py, score.py and
score_capacity.py rather than copied, so the studies cannot judge a cell by different rules.
"""

from __future__ import annotations

import math
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402
import score_capacity  # noqa: E402
import score_saved  # noqa: E402
from score import CONTENDER, PREMIUM, Unscorable, nearest_rank  # noqa: E402

STUDY = score.REPRODUCE
SEEDS = (851, 852, 853)
# The arms are named by their engine mode, as the product study's were, so sha256("<seed>/<arm>") ascending runs Off
# first in one block and HoldCap first in two, and position within a block cannot stand in for the arm.
# combined.py shows them as Shared and SharedOff, the capacity study's names for the same two cells.
ARMS = {"HoldCap": "HoldCap", "Off": "Off"}
# lib.sh's holdcap_registered_order states the same order for the runner.
ORDER = {851: ("Off", "HoldCap"), 852: ("HoldCap", "Off"), 853: ("HoldCap", "Off")}
# The exploratory tolerance combined.py derives from the 2026-12-11 session and the five product sessions, registered
# here as a number so a later archive cannot move it.
TOLERANCE_MS = 541.7
RELATIVE_MAX = 0.5
VOID = "void"


def cell(run: str, seed: int, arm: str, traces: str) -> score.Cell:
    mode = ARMS[arm]
    return score.Cell(run, seed, mode, traces, STUDY, name=f"{seed}-{arm}",
                      tolerated_refusals=score_capacity.TOLERATED if mode == "HoldCap" else None, monotonic=True)


def premium(c: score.Cell) -> tuple[float, float]:
    """(premium TTFT p99 ms, share served) by the engine-token definition."""
    values = score_saved.premium_ttft_ms(c.rows, monotonic=True)
    return nearest_rank(values, 0.99), sum(not math.isinf(v) for v in values) / len(values)


def absolute(seed: int, shared: score.Cell) -> tuple[bool, float, list[str]]:
    """(R1 and R2 both hold, the HoldCap premium p99, their lines), read from the HoldCap cell alone."""
    hc_p99, _ = premium(shared)
    tenants = [score_saved.Tenant(shared.rows, t, monotonic=True) for t in (PREMIUM, CONTENDER)]
    slo = all(t.ok for t in tenants)
    lines = [f"block {seed} {'ok ' if slo else 'BAD'} R1 shared card meets the 2026-12-11 SLO: "
             + "; ".join(f"{t.tenant} {t.detail}" for t in tenants),
             f"block {seed} {'ok ' if hc_p99 <= TOLERANCE_MS else 'BAD'} R2 shared premium TTFT p99 "
             f"{hc_p99:.1f} ms (tolerance {TOLERANCE_MS})"]
    return slo and hc_p99 <= TOLERANCE_MS, hc_p99, lines


def denominator_problem(off: score.Cell) -> str | None:
    """Why the Off cell cannot be divided by, or None.

    A denominator with failures read as infinite, or with premium requests not served, would make any finite shared p99
    look like an improvement.
    """
    p99, served = premium(off)
    if math.isfinite(p99) and p99 > 0 and served >= score_saved.PREMIUM_SERVED_MIN:
        return None
    return f"SharedOff premium p99 {p99} ms, served {served:.4f}"


def unusable(c: score.Cell, seed: int, arm: str) -> list[str]:
    """Why a valid cell still leaves its block void; raises Unscorable when a figure its lines need was not recorded.

    A HoldCap cell that misses a line is an outcome and not listed here.
    """
    if ARMS[arm] == "HoldCap":
        absolute(seed, c)
        return []
    problem = denominator_problem(c)
    return [f"unusable as a denominator: {problem}"] if problem else []


def block(seed: int, shared: score.Cell, off: score.Cell | None) -> tuple[str, list[str]]:
    """("ok" | "failed" | VOID, lines) for one block whose HoldCap cell is valid; off is None when it is not.

    R1 and R2 read only the HoldCap cell, so a miss there refutes whether or not the Off cell is usable; only R3, which
    divides by the Off cell, needs it.
    """
    held, hc_p99, lines = absolute(seed, shared)
    if off is None:
        return ("failed" if not held else VOID), lines + [f"block {seed} R3 unusable: the Off cell is not valid"]
    # An Off row whose content time was not recorded makes the denominator unreadable, which is the same state as an
    # invalid Off cell: R3 cannot be read, and the HoldCap lines above still stand.
    try:
        problem = denominator_problem(off)
        off_p99, _ = premium(off)
    except Unscorable as exc:
        return ("failed" if not held else VOID), lines + [f"block {seed} R3 unusable: the Off cell is unreadable, {exc}"]
    if problem:
        return ("failed" if not held else VOID), lines + [f"block {seed} R3 unusable: {problem}"]
    ratio = hc_p99 / off_p99
    lines.append(f"block {seed} {'ok ' if ratio <= RELATIVE_MAX else 'BAD'} R3 Shared / SharedOff premium p99 "
                 f"{hc_p99:.1f} / {off_p99:.1f} ms = {ratio:.3f} (at most {RELATIVE_MAX})")
    return ("ok" if held and ratio <= RELATIVE_MAX else "failed"), lines


def judge(run: str, traces: str, identity_start: dict, report: list[str] | None = None) -> tuple[str, list[str]]:
    # The gateway is named on its own, because every cell's samples are held against it and a start without it checks nothing.
    pods = identity_start.get("pods") if isinstance(identity_start, dict) else None
    gateway = pods.get("gateway") if isinstance(pods, dict) else None
    identity_named = (isinstance(identity_start, dict) and "argo" in identity_start and bool(identity_start.get("node"))
                      and isinstance(gateway, dict) and bool(gateway.get("uid")) and "restarts" in gateway)
    expected = [f"{seed}-{arm}" for seed in SEEDS for arm in ORDER[seed]]
    cells_dir = os.path.join(run, "cells")
    present = sorted(os.listdir(cells_dir)) if os.path.isdir(cells_dir) else []
    extra = sorted(set(present) - set(expected))
    built: dict[str, score.Cell] = {}
    problems: dict[str, str] = {}
    for seed in SEEDS:
        for arm in ORDER[seed]:
            name = f"{seed}-{arm}"
            try:
                built[name] = cell(run, seed, arm, traces)
                bad = built[name].validity(identity_start)
            except Unscorable as exc:
                problems[name] = f"unscorable: {exc}"
                continue
            if bad:
                problems[name] = "invalid: " + "; ".join(bad)
    lines, outcomes = [], []
    for seed in SEEDS:
        names = [f"{seed}-{arm}" for arm in ("HoldCap", "Off")]
        broken = [f"{n} {problems[n]}" for n in names if n in problems]
        lines += [f"block {seed} void: {b}" for b in broken]
        # Without a valid HoldCap cell no line can be read; without a valid Off cell only R3 cannot.
        if names[0] in problems:
            outcomes.append(VOID)
            continue
        try:
            got, block_lines = block(seed, built[names[0]], None if names[1] in problems else built[names[1]])
        except Unscorable as exc:
            got, block_lines = VOID, [f"block {seed} void: {exc}"]
        outcomes.append(got)
        lines += block_lines
    if report is not None:
        report += score.write_lateness_lines([built[n] for n in expected if n in built])
        for name in expected:
            if name in built:
                c = built[name]
                try:
                    preempted = f"{c.preemptions():.0f}"
                except Unscorable:
                    preempted = "unreadable"
                report.append(f"{name}: {score_capacity.engine_figures(c)}; {preempted} preemption(s), "
                              f"{c.refusals()} refusal(s)")
        # The earlier product study judged what HoldCap costs the contender; this study does not, so it reports it
        # beside the verdict, where a reader can weigh it against the premium margin.
        for seed in SEEDS:
            hc, off = built.get(f"{seed}-HoldCap"), built.get(f"{seed}-Off")
            if hc is not None and off is not None:
                # A row this report cannot read leaves the verdict standing; the report says so instead.
                try:
                    report.append(f"block {seed} contender cost (reported, not judged): HoldCap "
                                  f"{score_saved.Tenant(hc.rows, CONTENDER, monotonic=True).detail} against Off "
                                  f"{score_saved.Tenant(off.rows, CONTENDER, monotonic=True).detail}")
                except Unscorable as exc:
                    report.append(f"block {seed} contender cost (reported, not judged): unreadable, {exc}")
        report += guardrail_lines(built)
        report += service_failure_lines(run, expected, built)
        report.append("GPU utilisation: not recorded; the study's runner scrapes no DCGM exporter")
    why = []
    if extra:
        why.append(f"cells outside the registration: {extra}")
    started = sorted((c.meta.get("startedUnixNanos", 0), n) for n, c in built.items())
    if [n for _, n in started] != [n for n in expected if n in built]:
        why.append(f"cells ran in the order {[n for _, n in started]}, not the registered {expected}")
    if not identity_named:
        why.append("the starting identity does not name the Argo revisions, the node and the gateway Pod it freezes")
    # A valid block that failed is the registered refutation whatever else went missing; anything else short of three
    # passing blocks says nothing.
    if "failed" in outcomes:
        return "not reproduced", why + lines
    if why or outcomes != ["ok"] * len(SEEDS):
        return "inconclusive", why + lines
    return "reproduced", lines


def failure_kind(r: dict) -> str:
    """Why a request was not served, in the words a reader of the raw rows would find for it."""
    # The sender writes status 0 when no response came back, with the cause in errorKind; only a real response is
    # named by its status.
    if not r.get("httpStatus"):
        return str(r.get("errorKind") or "no response")
    if r.get("httpStatus") != 200:
        return f"HTTP {r.get('httpStatus')}"
    if r.get("errorKind"):
        return str(r["errorKind"])
    if r.get("streamError"):
        return "stream error"
    if r.get("streamTerminated") is not True:
        return "unterminated"
    if not r.get("firstTokenUnixNanos"):
        return "no content"
    return "engine output short of its limit"


def service_failure_lines(run: str, expected: list[str], built: dict[str, score.Cell]) -> list[str]:
    """Each cell's requests the service did not serve, by tenant and cause, whether or not the cell is valid.

    Validity decides whether a cell identifies the treatment; a failed request is what the service did either way, so
    an invalid cell must not hide it (the 2026-12-13 cold review, P2-7).
    The verdict's precedence is not changed by these lines.
    """
    out = []
    for name in expected:
        if name in built:
            rows = built[name].rows
        else:
            try:
                rows = score.read_jsonl(os.path.join(run, "cells", name, "raw.jsonl"))
            except Unscorable:
                out.append(f"{name} service failures (reported beside validity): no rows to read")
                continue
        parts = []
        for tenant, label in ((PREMIUM, "premium"), (CONTENDER, "contender")):
            mine = [r for r in rows if r.get("tenant") == tenant]
            failed = [failure_kind(r) for r in mine if not score_saved.served(r)]
            kinds = ", ".join(f"{k}: {failed.count(k)}" for k in sorted(set(failed)))
            parts.append(f"{label} {len(failed)} of {len(mine)} not served" + (f" ({kinds})" if kinds else ""))
        out.append(f"{name} service failures (reported beside validity): " + "; ".join(parts))
    return out


def guardrail_lines(built: dict[str, score.Cell]) -> list[str]:
    """The earlier product study's streaming and contender bounds, and Off's own SLO attainment, per block.

    None of them decides the verdict; the registration moved them to the report, and a reader needs them beside the
    premium margin to see what the margin cost (the 2026-12-13 cold review, P2-9 and P2-11).
    """
    out = []
    for seed in SEEDS:
        hc, off = built.get(f"{seed}-HoldCap"), built.get(f"{seed}-Off")
        if hc is None or off is None:
            out.append(f"block {seed} earlier guardrails (reported, not judged): a cell is missing")
        else:
            out.append(paired_guardrails(seed, hc, off))
        # Off's own attainment needs no HoldCap cell, so it is reported whenever the Off cell is there.
        if off is None:
            continue
        try:
            tenants = [score_saved.Tenant(off.rows, t, monotonic=True) for t in (PREMIUM, CONTENDER)]
            out.append(f"block {seed} Off against the 2026-12-11 SLO (reported, not judged): "
                       f"{'meets' if all(t.ok for t in tenants) else 'misses'}; "
                       + "; ".join(f"{t.tenant} {t.detail}" for t in tenants))
        except Unscorable as exc:
            out.append(f"block {seed} Off against the 2026-12-11 SLO (reported, not judged): unreadable, {exc}")
    return out


def paired_guardrails(seed: int, hc: score.Cell, off: score.Cell) -> str:
    """One block's earlier streaming and contender bounds, HoldCap against Off."""
    try:
        gaps = [premium_gap_p99_us(c) for c in (hc, off)]
        p50 = [score_saved.Tenant(c.rows, CONTENDER, monotonic=True).p50 for c in (hc, off)]
        p95 = score_saved.Tenant(hc.rows, CONTENDER, monotonic=True).p95
        return (f"block {seed} earlier guardrails (reported, not judged): premium content-event gap p99 "
                f"HoldCap {gaps[0]:.0f} / Off {gaps[1]:.0f} us = {gaps[0] / gaps[1]:.3f} "
                f"(the 2026-10 bound {score.GAP_RATIO_MAX}); contender p50 HoldCap / Off {p50[0]:.0f} / "
                f"{p50[1]:.0f} ms = {p50[0] / p50[1]:.3f} (the 2026-10 bound {score.P50_RATIO_MAX}); "
                f"HoldCap contender p95 {p95:.0f} ms (the 2026-10 bound {score.P95_MAX_MS})")
    except (Unscorable, ZeroDivisionError) as exc:
        return f"block {seed} earlier guardrails (reported, not judged): unreadable, {exc}"


def premium_gap_p99_us(c: score.Cell) -> float:
    """The p99 of the gaps between premium content events, over every served premium request."""
    gaps = [g for r in c.rows if r["tenant"] == PREMIUM and score_saved.served(r) for g in r.get("contentGapsMicros") or []]
    if not gaps:
        raise Unscorable(f"{c.name}: no premium content-event gaps")
    return nearest_rank(gaps, 0.99)


def score_run(run: str, diagnostic: str = score.DEFAULT_TRACES,
              report: list[str] | None = None) -> tuple[str, list[str]]:
    try:
        identity_start = score.read_json(os.path.join(run, "identity-start.json"))
        study = score.read_text(os.path.join(run, "study-id.txt"))
    except Unscorable as exc:
        return "inconclusive", [f"the run's records cannot be read: {exc}"]
    if study != STUDY:
        return "inconclusive", [f"study-id.txt names {study!r}, not {STUDY}"]
    return judge(run, diagnostic, identity_start, report)


def main(argv: list[str]) -> int:
    if len(argv) not in (2, 4) or (len(argv) == 4 and argv[2] != "--traces"):
        print(__doc__)
        return 2
    report: list[str] = []
    verdict, lines = score_run(argv[1], argv[3] if len(argv) == 4 else score.DEFAULT_TRACES, report)
    print(f"verdict: {verdict}")
    for line in lines:
        print(f"  {line}")
    print("reported, not judged:")
    for line in report:
        print(f"  {line}")
    return 0 if verdict == "reproduced" else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
