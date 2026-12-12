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
ARMS = {"Shared": "HoldCap", "SharedOff": "Off"}
# sha256("<seed>/<arm>") ascending, as every hold-cap study fixed its order; lib.sh's holdcap_registered_order states it.
ORDER = {seed: ("SharedOff", "Shared") for seed in SEEDS}
# The exploratory tolerance combined.py derives from the 2026-12-11 session and the five product sessions, registered
# here as a number so a later archive cannot move it.
TOLERANCE_MS = 541.7
RELATIVE_MAX = 0.5
VOID = "void"


def cell(run: str, seed: int, arm: str, traces: str) -> score.Cell:
    mode = ARMS[arm]
    return score.Cell(run, seed, mode, traces, STUDY, name=f"{seed}-{arm}",
                      tolerated_refusals=score_capacity.TOLERATED if mode == "HoldCap" else None)


def premium(c: score.Cell) -> tuple[float, float]:
    """(premium TTFT p99 ms, share served) by the engine-token definition."""
    values = score_saved.premium_ttft_ms(c.rows)
    return nearest_rank(values, 0.99), sum(not math.isinf(v) for v in values) / len(values)


def block(seed: int, shared: score.Cell, off: score.Cell) -> tuple[str, list[str]]:
    """("ok" | "failed" | VOID, lines) for one block whose two cells are valid."""
    hc_p99, _ = premium(shared)
    off_p99, off_served = premium(off)
    tenants = [score_saved.Tenant(shared.rows, t) for t in (PREMIUM, CONTENDER)]
    slo = all(t.ok for t in tenants)
    lines = [f"block {seed} {'ok ' if slo else 'BAD'} R1 shared card meets the 2026-12-11 SLO: "
             + "; ".join(f"{t.tenant} {t.detail}" for t in tenants),
             f"block {seed} {'ok ' if hc_p99 <= TOLERANCE_MS else 'BAD'} R2 shared premium TTFT p99 "
             f"{hc_p99:.1f} ms (tolerance {TOLERANCE_MS})"]
    # A denominator with failures read as infinite, or with premium requests not served, would make any finite shared
    # p99 look like an improvement, so the relative line refuses it instead.
    if not (math.isfinite(off_p99) and off_p99 > 0 and off_served >= score_saved.PREMIUM_SERVED_MIN):
        return VOID, lines + [f"block {seed} R3 unusable: SharedOff premium p99 {off_p99} ms, served {off_served:.4f}"]
    ratio = hc_p99 / off_p99
    lines.append(f"block {seed} {'ok ' if ratio <= RELATIVE_MAX else 'BAD'} R3 Shared / SharedOff premium p99 "
                 f"{hc_p99:.1f} / {off_p99:.1f} ms = {ratio:.3f} (at most {RELATIVE_MAX})")
    return ("ok" if slo and hc_p99 <= TOLERANCE_MS and ratio <= RELATIVE_MAX else "failed"), lines


def judge(run: str, traces: str, identity_start: dict, report: list[str] | None = None) -> tuple[str, list[str]]:
    identity_named = (isinstance(identity_start, dict) and "argo" in identity_start
                      and bool(identity_start.get("node")) and bool(identity_start.get("pods")))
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
        names = [f"{seed}-{arm}" for arm in ("Shared", "SharedOff")]
        broken = [f"{n} {problems[n]}" for n in names if n in problems]
        if broken:
            outcomes.append(VOID)
            lines += [f"block {seed} void: {b}" for b in broken]
            continue
        try:
            got, block_lines = block(seed, built[names[0]], built[names[1]])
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
        report.append("GPU utilisation: not recorded; the study's runner scrapes no DCGM exporter")
    why = []
    if extra:
        why.append(f"cells outside the registration: {extra}")
    started = sorted((c.meta.get("startedUnixNanos", 0), n) for n, c in built.items())
    if [n for _, n in started] != [n for n in expected if n in built]:
        why.append(f"cells ran in the order {[n for _, n in started]}, not the registered {expected}")
    if not identity_named:
        why.append("the starting identity does not name the Argo revisions, the node and the Pods it freezes")
    # A valid block that failed is the registered refutation whatever else went missing; anything else short of three
    # passing blocks says nothing.
    if "failed" in outcomes:
        return "not reproduced", why + lines
    if why or outcomes != ["ok"] * len(SEEDS):
        return "inconclusive", why + lines
    return "reproduced", lines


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
