"""Scores the hold-cap capacity study against its registration.

The registration is docs/superpowers/specs/2026-12-12-holdcap-capacity-registration.md; every constant and rule here is
copied from it, and a rule it does not state is not applied.

    python3 hack/eks-serve/holdcap-study/score_capacity.py <run dir> [--traces <diagnostic dir>]

Exits 0 when both shared arms' capacity is determined; 1 on "inconclusive"; 2 on a usage error.
The SLO and the served definition are the GPU-hours-saved study's, read from score_saved.py rather than copied, so the
two studies cannot judge a cell by different lines.
"""

from __future__ import annotations

import json
import os
import shutil
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import derive_traces  # noqa: E402
import scale_traces  # noqa: E402
import score  # noqa: E402
import score_saved  # noqa: E402
from score import CONTENDER, PREMIUM, Unscorable  # noqa: E402

STUDY = score.CAPACITY
# Each block replays one frozen trace; the three blocks are the three repetitions of every arm at every rung.
SEEDS = (851, 852, 853)
RUNGS = (100, 150)
# Each arm's engine mode, offered load in hundredths of the frozen traces' own, and trace.
# The premium tenant alone is measured at 1x only, a cut the registration's cost section explains.
ARMS = {
    "Shared": ("HoldCap", 100, "trace-off-{i}.jsonl"),
    "SharedOff": ("Off", 100, "trace-off-{i}.jsonl"),
    "DedicatedPremium": ("Off", 100, "trace-premium-{i}.jsonl"),
    "DedicatedContender": ("Off", 100, "trace-contender-{i}.jsonl"),
    "Shared-x150": ("HoldCap", 150, "trace-off-{i}-x150.jsonl"),
    "SharedOff-x150": ("Off", 150, "trace-off-{i}-x150.jsonl"),
    "DedicatedContender-x150": ("Off", 150, "trace-contender-{i}-x150.jsonl"),
}
# The order run.sh computes, sha256("<seed>/<arm>") ascending within each block, and lib.sh's
# holdcap_registered_order states.
ORDER = {
    851: ("DedicatedContender-x150", "SharedOff", "DedicatedContender", "DedicatedPremium", "Shared-x150",
          "SharedOff-x150", "Shared"),
    852: ("SharedOff-x150", "DedicatedContender-x150", "Shared-x150", "SharedOff", "DedicatedContender",
          "DedicatedPremium", "Shared"),
    853: ("Shared-x150", "DedicatedPremium", "SharedOff", "DedicatedContender-x150", "Shared", "DedicatedContender",
          "SharedOff-x150"),
}
# The two shared arms whose capacity is the study's question, by the name the headline gives them.
SHARED = {"HoldCap": "Shared", "Off": "SharedOff"}
# HoldCap's own refusals of a contender it held to maxHold, or could not hold at all.
# The 2026-12-11 registration counts refusals through "served"; these carry no engine priority and no admitted reason,
# so they are judged as not served rather than read as a sign the arm did not run.
# A premium request is never held, and Off holds nothing, so no other refusal is tolerated.
TOLERATED = {CONTENDER: frozenset({"serial_prefill_hold_timeout", "hold_full", "hold_tenant_full"})}
MET, MISSED, VOID = "met", "missed", "void"
HELD, BROKEN, UNDETERMINED = "held", "broken", "undetermined"


def rung_label(pct: int) -> str:
    return f"{pct // 100}x" if pct % 100 == 0 else f"{pct / 100:g}x"


def arm_name(base: str, pct: int) -> str:
    return base if pct == 100 else f"{base}-x{pct}"


def cell_name(seed: int, arm: str) -> str:
    return f"{seed}-{arm}"


def tenants(arm: str) -> tuple[str, ...]:
    """The tenants whose SLO a cell is judged on: both on a shared card, one on a dedicated one."""
    if arm.startswith("DedicatedPremium"):
        return (PREMIUM,)
    if arm.startswith("DedicatedContender"):
        return (CONTENDER,)
    return (PREMIUM, CONTENDER)


def cell(run: str, seed: int, arm: str, traces: str) -> score.Cell:
    mode, _, trace = ARMS[arm]
    return score.Cell(run, seed, mode, traces, STUDY, name=cell_name(seed, arm), trace_file=trace.format(i=seed - 850),
                      tolerated_refusals=TOLERATED if mode == "HoldCap" else None)


def outcome(c: score.Cell, arm: str, identity_start: dict) -> tuple[str, str]:
    """(met | missed | void, detail) for one cell: void when any validity check fails or the figures cannot be read."""
    try:
        problems = c.validity(identity_start)
    except Unscorable as exc:
        return VOID, f"unscorable: {exc}"
    if problems:
        return VOID, "invalid: " + "; ".join(problems)
    try:
        figures = [score_saved.Tenant(c.rows, t) for t in tenants(arm)]
    except Unscorable as exc:
        return VOID, f"unscorable: {exc}"
    detail = "; ".join(f"{f.tenant} {f.detail}" for f in figures)
    return (MET if all(f.ok for f in figures) else MISSED), detail


def status(outcomes: list[str]) -> str:
    """A rung breaks on any valid cell that missed; it holds only when all its cells are valid and met."""
    if MISSED in outcomes:
        return BROKEN
    if all(o == MET for o in outcomes):
        return HELD
    return UNDETERMINED


def capacity(rungs: dict[int, str]) -> tuple[bool, str]:
    """(determined, statement) by the registered rule: the first broken rung is the limit if every rung below held."""
    broken = [pct for pct in RUNGS if rungs[pct] == BROKEN]
    if not broken:
        if all(rungs[pct] == HELD for pct in RUNGS):
            return True, f"held at every rung through {rung_label(RUNGS[-1])}, so its limit is above the ladder"
        held = [pct for pct in RUNGS if rungs[pct] == HELD]
        bound = f"held at {rung_label(held[0])}" if held and held[0] == RUNGS[0] else "held at no rung"
        return False, f"no rung broke and not every rung held ({bound})"
    first = broken[0]
    gaps = [rung_label(pct) for pct in RUNGS if pct < first and rungs[pct] != HELD]
    if gaps:
        return False, f"broke at {rung_label(first)}, but {', '.join(gaps)} below it did not hold"
    if first == RUNGS[0]:
        return True, f"broke at {rung_label(first)}, the lowest rung, so its limit is below the ladder"
    below = [pct for pct in RUNGS if pct < first][-1]
    return True, f"held at {rung_label(below)} and broke at {rung_label(first)}"


def offered_rate(traces: str, seed: int, arm: str) -> float:
    """Requests a second the trace offers: its request count over its last offset, as the registration defines it."""
    with open(os.path.join(traces, ARMS[arm][2].format(i=seed - 850))) as handle:
        rows = [json.loads(line) for line in handle if line.strip()]
    return len(rows) / (rows[-1]["offsetMs"] / 1000)


def engine_figures(c: score.Cell) -> str:
    """Served tokens a second and time-averaged engine occupancy over the replay, from the before and after counters.

    The counters are cumulative, so their change over the replay window divided by its length is the replay's own rate.
    The sum of each request's inference time over the window is, by Little's law, the mean number running; the sum of
    queue time likewise the mean number waiting.
    The engine's gauges were read only before and after the replay, when both are zero by the drain, so they say nothing
    about the replay and are not used.
    """
    start, end = c.window
    seconds = (end - start) / 1e9
    out = []
    for series, label in (("vllm:generation_tokens_total", "generated tokens/s"),
                          ("vllm:prompt_tokens_total", "prompt tokens/s"),
                          ("vllm:request_inference_time_seconds_sum", "mean running"),
                          ("vllm:request_queue_time_seconds_sum", "mean waiting")):
        before = c.engine_before.get(series)
        after = c.engine_after.get(series)
        if not before or not after:
            out.append(f"{label} unreadable")
            continue
        out.append(f"{label} {(sum(v for _, v in after) - sum(v for _, v in before)) / seconds:.1f}")
    return ", ".join(out)


def score_run(run: str, diagnostic: str = score.DEFAULT_TRACES,
              report: list[str] | None = None) -> tuple[str, list[str]]:
    try:
        identity_start = score.read_json(os.path.join(run, "identity-start.json"))
    except Unscorable as exc:
        return "inconclusive", [f"no starting identity: {exc}"]
    try:
        study = score.read_text(os.path.join(run, "study-id.txt"))
    except Unscorable as exc:
        return "inconclusive", [f"no study-id.txt: {exc}"]
    if study != STUDY:
        return "inconclusive", [f"study-id.txt names {study!r}, not {STUDY}"]
    # Every derived trace is derived again here from the frozen ones, so the rows are checked against the registered
    # traces and not against whatever a run directory carries.
    traces = tempfile.mkdtemp(prefix="capacity-traces-")
    try:
        for name in os.listdir(diagnostic):
            if name.startswith("trace-off-"):
                shutil.copy(os.path.join(diagnostic, name), traces)
        problems = derive_traces.derive(diagnostic, traces, derive_traces.read_sums(derive_traces.FROZEN_SUMS))
        problems += scale_traces.derive(diagnostic, traces, scale_traces.read_sums(scale_traces.FROZEN_SUMS))
        if problems:
            return "inconclusive", [f"the registered traces cannot be derived: {p}" for p in problems]
        return judge(run, traces, identity_start, report)
    finally:
        shutil.rmtree(traces, ignore_errors=True)


def judge(run: str, traces: str, identity_start: dict, report: list[str] | None = None) -> tuple[str, list[str]]:
    """The registered verdict and its lines; the reported lines go to report, which no rule here reads."""
    identity_named = (isinstance(identity_start, dict) and "argo" in identity_start
                      and bool(identity_start.get("node")) and bool(identity_start.get("pods")))
    expected = [cell_name(seed, arm) for seed in SEEDS for arm in ORDER[seed]]
    cells_dir = os.path.join(run, "cells")
    present = sorted(os.listdir(cells_dir)) if os.path.isdir(cells_dir) else []
    extra = sorted(set(present) - set(expected))

    built: dict[str, score.Cell] = {}
    results: dict[str, tuple[str, str]] = {}
    for seed in SEEDS:
        for arm in ORDER[seed]:
            name = cell_name(seed, arm)
            try:
                built[name] = cell(run, seed, arm, traces)
            except Unscorable as exc:
                results[name] = (VOID, f"unscorable: {exc}")
                continue
            results[name] = outcome(built[name], arm, identity_start)
    lines = [f"cell {name}: {results[name][0]}, {results[name][1]}" for name in expected]

    def rung_status(base: str, pct: int) -> tuple[str, list[str]]:
        got = [results[cell_name(seed, arm_name(base, pct))][0] for seed in SEEDS]
        return status(got), got

    statements = {}
    determined = True
    for mode, base in SHARED.items():
        rungs = {}
        for pct in RUNGS:
            rungs[pct], got = rung_status(base, pct)
            rate = min(offered_rate(traces, s, arm_name(base, pct)) for s in SEEDS), \
                max(offered_rate(traces, s, arm_name(base, pct)) for s in SEEDS)
            lines.append(f"{mode} at {rung_label(pct)} ({rate[0]:.2f} to {rate[1]:.2f} req/s offered): {rungs[pct]}, "
                         f"met in {got.count(MET)} of {len(SEEDS)} repetitions ({got.count(VOID)} void)")
        ok, statements[mode] = capacity(rungs)
        determined = determined and ok
    # The reference: each tenant alone on its own card, at the same rung, met its own line.
    for pct in RUNGS:
        bases = [b for b in ("DedicatedPremium", "DedicatedContender") if arm_name(b, pct) in ARMS]
        got = [results[cell_name(seed, arm_name(b, pct))][0] for b in bases for seed in SEEDS]
        ref = status(got)
        measured = "both tenants" if len(bases) == 2 else "the contender only; the premium tenant alone is not measured"
        lines.append(f"dedicated reference at {rung_label(pct)} ({measured}): {ref}")
        # The allocation is a count of cards, earned only where the shared card and every measured dedicated card held.
        if len(bases) == 2 and ref == HELD and rung_status("Shared", pct)[0] == HELD:
            lines.append(f"GPUs allocated at equal SLO attainment at {rung_label(pct)}: shared 1, dedicated 2")

    if report is not None:
        report += score.write_lateness_lines([built[n] for n in expected if n in built])
        for name in expected:
            if name not in built:
                continue
            c = built[name]
            # Preemptions are reported, not judged, so a counter that cannot be read is said to be unreadable instead
            # of voiding a cell over a figure no rule uses.
            try:
                preempted = f"{c.preemptions():.0f}"
            except Unscorable:
                preempted = "unreadable"
            tolerated = sum(c.tolerated(r) for r in c.rows)
            report.append(f"{name}: {engine_figures(c)}; {preempted} preemption(s), {c.refusals()} refusal(s) of which "
                          f"{tolerated} by HoldCap's own hold limits")
        report.append("GPU utilisation: not recorded; the study's runner scrapes no DCGM exporter")

    why = []
    if extra:
        why.append(f"cells outside the registration: {extra}")
    started = sorted((c.meta.get("startedUnixNanos", 0), name) for name, c in built.items())
    if [n for _, n in started] != [n for n in expected if n in built]:
        why.append(f"cells ran in the order {[n for _, n in started]}, not the registered {expected}")
    if not identity_named:
        why.append("the starting identity does not name the Argo revisions, the node and the Pods it freezes")
    if why:
        return "inconclusive", why + lines
    headline = [f"{mode}: {statements[mode]}" for mode in SHARED]
    return ("determined" if determined else "inconclusive"), headline + lines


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
    return 1 if verdict == "inconclusive" else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
