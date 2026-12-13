"""Scores the GPU-hours-saved study against its registration.

The registration is docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md; every constant and rule here is
copied from it, and a rule it does not state is not applied.

    python3 hack/eks-serve/holdcap-study/score_saved.py <run dir> [--traces <diagnostic dir>]

Exits 0 only on "consolidation held"; 1 on "consolidation refuted" or "inconclusive"; 2 on a usage error.
The headline, the GPU allocation at equal SLO attainment against a stipulated card per tenant, is printed only with
"consolidation held".
"""

from __future__ import annotations

import math
import os
import shutil
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import derive_traces  # noqa: E402
import score  # noqa: E402
from score import CONTENDER, PREMIUM, Unscorable, nearest_rank, scheduled  # noqa: E402

STUDY = score.SAVED
SEEDS = (851, 852, 853)
# Each arm's engine mode and the trace it replays; the dedicated arms replay one tenant's rows each.
ARMS = {
    "Shared": ("HoldCap", "trace-off-{i}.jsonl"),
    "DedicatedPremium": ("Off", "trace-premium-{i}.jsonl"),
    "DedicatedContender": ("Off", "trace-contender-{i}.jsonl"),
}
# The order run.sh computes, sha256("<seed>/<arm>") ascending, and lib.sh's holdcap_registered_order states.
ORDER = {
    851: ("DedicatedContender", "DedicatedPremium", "Shared"),
    852: ("DedicatedContender", "DedicatedPremium", "Shared"),
    853: ("DedicatedPremium", "Shared", "DedicatedContender"),
}
# The cards each arm holds for one hour of service of both tenants.
CARDS = {"shared": 1, "dedicated": 2}
OUTPUT_TOKENS = {PREMIUM: 64, CONTENDER: 16}
TIMEOUT_NS = 30_000_000_000
# The SLO, per tenant, registered before any run.
PREMIUM_TTFT_P99_MAX_MS = 600.0
PREMIUM_SERVED_MIN = 0.995
CONTENDER_DEADLINE_MS = 25_000.0
CONTENDER_WITHIN_MIN = 0.99


def served(row: dict) -> bool:
    """HTTP 200, no error, [DONE], a first content event, and the engine's own count at the tenant's output limit.

    The engine's count, not the client's content frames, decides, because every archived row a frame short had the
    engine reporting the full count (results/2026-12-09-holdcap-eks-repeat); a row with no engine count is not served.
    """
    return (
        row.get("httpStatus") == 200
        and not row.get("errorKind")
        and not row.get("streamError")
        and row.get("streamTerminated") is True
        and bool(row.get("firstTokenUnixNanos"))
        and row.get("engineOutputTokens") == OUTPUT_TOKENS.get(row.get("tenant"))
    )


def monotonic_ns(r: dict, event: str) -> int | None:
    """The row's event time after its intended instant on the replay's monotonic clock, or None when not recorded.

    The clock must count from the replay's own origin and place the intended instant at the trace's offset, or its
    elapsed times belong to another schedule.
    """
    c = r.get("clock")
    if not isinstance(c, dict) or c.get("originUnixNanos") != r.get("replayOriginUnixNanos"):
        return None
    intended, at = c.get("intendedNanos"), c.get(event)
    if intended != r.get("scheduledOffsetMs", -1) * 1_000_000 or not isinstance(at, int):
        return None
    return at - intended


def premium_ttft_ms(rows: list[dict], monotonic: bool = False) -> list[float]:
    """Each premium request's time from its scheduled instant to its first content event; +inf when not served.

    With monotonic, the replay's monotonic clock gives the time, since a wall-clock step moves the stamps and not the
    elapsed time; a served row without that clock is refused rather than read from the wall.
    """
    out = []
    for r in rows:
        if r["tenant"] != PREMIUM:
            continue
        if not served(r):
            out.append(math.inf)
        elif monotonic:
            ns = monotonic_ns(r, "firstContentNanos")
            if ns is None:
                raise Unscorable(f"premium row {r.get('index')} was served but recorded no monotonic first-content time")
            out.append(ns / 1e6)
        else:
            out.append((r["firstTokenUnixNanos"] - scheduled(r)) / 1e6)
    return out


def contender_latency_ms(rows: list[dict], monotonic: bool = False) -> list[float]:
    """Each contender request's time from its scheduled instant to its last content event; +inf when not served.

    With monotonic, the clock's last-content time decides, which also covers a whole answer in one content frame.
    Without it the last event is the first plus the recorded gaps, with the microsecond each gap's truncation can lose
    added back, as score.py computes it; one content frame has no gaps, so its last event is its first.
    A served row with several frames and no gaps has no last event to read, which makes the cell unscorable rather
    than fast.
    """
    out = []
    for r in rows:
        if r["tenant"] != CONTENDER:
            continue
        if not served(r):
            out.append(math.inf)
            continue
        if monotonic:
            latency = monotonic_ns(r, "lastContentNanos")
            if latency is None:
                raise Unscorable(f"contender row {r.get('index')} was served but recorded no monotonic last-content time")
        else:
            gaps = r.get("contentGapsMicros")
            if gaps is None and r.get("outputTokens") == 1:
                gaps = []
            if gaps is None:
                raise Unscorable(f"contender row {r.get('index')} was served but recorded no content gaps")
            latency = r["firstTokenUnixNanos"] + (sum(gaps) + len(gaps)) * 1000 - scheduled(r)
        out.append(latency / 1e6 if latency <= TIMEOUT_NS else math.inf)
    return out


class Tenant:
    """One tenant's SLO figures in one cell."""

    def __init__(self, rows: list[dict], tenant: str, monotonic: bool = False):
        self.tenant = tenant
        if tenant == PREMIUM:
            ttft = premium_ttft_ms(rows, monotonic)
            if not ttft:
                raise Unscorable("no premium rows")
            self.n = len(ttft)
            self.served = sum(not math.isinf(x) for x in ttft) / self.n
            self.p99 = nearest_rank(ttft, 0.99)
            self.ok = self.p99 <= PREMIUM_TTFT_P99_MAX_MS and self.served >= PREMIUM_SERVED_MIN
            self.detail = (f"TTFT p99 {self.p99:.1f} ms (limit {PREMIUM_TTFT_P99_MAX_MS:.0f}), "
                           f"served {self.served:.4f} (at least {PREMIUM_SERVED_MIN}) of {self.n}")
        else:
            lat = contender_latency_ms(rows, monotonic)
            if not lat:
                raise Unscorable("no contender rows")
            self.n = len(lat)
            self.within = sum(x <= CONTENDER_DEADLINE_MS for x in lat) / self.n
            self.p50, self.p95 = nearest_rank(lat, 0.5), nearest_rank(lat, 0.95)
            self.ok = self.within >= CONTENDER_WITHIN_MIN
            self.detail = (f"served within {CONTENDER_DEADLINE_MS / 1000:.0f} s {self.within:.4f} "
                           f"(at least {CONTENDER_WITHIN_MIN}) of {self.n}; latency to last token p50 "
                           f"{self.p50:.0f} ms, p95 {self.p95:.0f} ms")


def cell(run: str, seed: int, arm: str, traces: str) -> score.Cell:
    mode, trace = ARMS[arm]
    return score.Cell(run, seed, mode, traces, STUDY, name=f"{seed}-{arm}", trace_file=trace.format(i=seed - 850))


def block(seed: int, cells: dict[str, score.Cell]) -> tuple[str, list[str]]:
    """("held" | "refuted" | "reference missed", lines) for a block whose three cells are valid."""
    shared = cells["Shared"].rows
    figures = {
        ("shared", PREMIUM): Tenant(shared, PREMIUM),
        ("shared", CONTENDER): Tenant(shared, CONTENDER),
        ("dedicated", PREMIUM): Tenant(cells["DedicatedPremium"].rows, PREMIUM),
        ("dedicated", CONTENDER): Tenant(cells["DedicatedContender"].rows, CONTENDER),
    }
    lines = [f"block {seed} {'ok ' if t.ok else 'BAD'} {arm} {tenant}: {t.detail}" for (arm, tenant), t in figures.items()]
    for name, c in cells.items():
        # Preemptions are reported, not judged, so a counter that cannot be read is said to be unreadable instead of
        # making the block unscorable over a figure no rule uses.
        try:
            preempted = f"{c.preemptions():.0f}"
        except Unscorable:
            preempted = "unreadable"
        lines.append(f"block {seed} {name}: {preempted} preemption(s) (reported, not judged), {c.refusals()} refusal(s)")
    reference = figures[("dedicated", PREMIUM)].ok and figures[("dedicated", CONTENDER)].ok
    if not reference:
        return "reference missed", lines
    if figures[("shared", PREMIUM)].ok and figures[("shared", CONTENDER)].ok:
        return "held", lines
    return "refuted", lines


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
    # The dedicated traces are derived again here from the frozen ones, so the rows are checked against the registered
    # traces and not against whatever a run directory carries.
    traces = tempfile.mkdtemp(prefix="saved-traces-")
    try:
        for name in os.listdir(diagnostic):
            if name.startswith("trace-off-"):
                shutil.copy(os.path.join(diagnostic, name), traces)
        problems = derive_traces.derive(diagnostic, traces, derive_traces.read_sums(derive_traces.FROZEN_SUMS))
        if problems:
            return "inconclusive", [f"the registered traces cannot be derived: {p}" for p in problems]
        return judge(run, traces, identity_start, report)
    finally:
        shutil.rmtree(traces, ignore_errors=True)


def judge(run: str, traces: str, identity_start: dict, report: list[str] | None = None) -> tuple[str, list[str]]:
    """The registered verdict and its lines; the reported lines go to report, which no rule here reads."""
    identity_named = (isinstance(identity_start, dict) and "argo" in identity_start
                      and bool(identity_start.get("node")) and bool(identity_start.get("pods")))
    present = sorted(os.listdir(os.path.join(run, "cells"))) if os.path.isdir(os.path.join(run, "cells")) else []
    expected = [f"{seed}-{arm}" for seed in SEEDS for arm in ORDER[seed]]
    extra = sorted(set(present) - set(expected))

    cells: dict[int, dict[str, score.Cell]] = {seed: {} for seed in SEEDS}
    problems: dict[int, list[str]] = {seed: [] for seed in SEEDS}
    for seed in SEEDS:
        for arm in ORDER[seed]:
            try:
                cells[seed][arm] = cell(run, seed, arm, traces)
            except Unscorable as exc:
                problems[seed].append(f"{arm} unscorable: {exc}")
    started = sorted((c.meta.get("startedUnixNanos", 0), c.name) for seed in SEEDS for c in cells[seed].values())
    if report is not None:
        report += score.write_lateness_lines([cells[seed][arm] for seed in SEEDS for arm in ORDER[seed]
                                              if arm in cells[seed]])
    for seed in SEEDS:
        for arm, c in cells[seed].items():
            try:
                problems[seed] += [f"{arm} invalid: {p}" for p in c.validity(identity_start)]
            except Unscorable as exc:
                problems[seed].append(f"{arm} unscorable: {exc}")

    # A valid block refutes on its own: a shared card that misses an SLO the dedicated cards met is not repaired by
    # another block's evidence going missing, so refutation is judged before anything makes the session inconclusive.
    outcomes: dict[int, str] = {}
    lines: list[str] = []
    for seed in SEEDS:
        if problems[seed]:
            continue
        try:
            outcomes[seed], block_lines = block(seed, cells[seed])
        except Unscorable as exc:
            problems[seed].append(f"unscorable: {exc}")
            continue
        lines += block_lines
    refuted = [seed for seed, o in outcomes.items() if o == "refuted"]
    if refuted:
        return "consolidation refuted", [f"block {seed}: the shared card missed an SLO both dedicated cards met"
                                         for seed in refuted] + lines

    why = []
    if extra:
        why.append(f"cells outside the registration: {extra}")
    built = {c.name for seed in SEEDS for c in cells[seed].values()}
    if [n for _, n in started] != [n for n in expected if n in built]:
        why.append(f"cells ran in the order {[n for _, n in started]}, not the registered {expected}")
    if not identity_named:
        why.append("the starting identity does not name the Argo revisions, the node and the Pods it freezes")
    for seed in SEEDS:
        why += [f"block {seed} {p}" for p in problems[seed]]
        if outcomes.get(seed) == "reference missed":
            why.append(f"block {seed}: a dedicated card missed its own SLO, so the SLO is not attainable as registered")
    if why:
        return "inconclusive", why + lines
    # The dedicated count is the registration's stipulated one card per tenant, not a measurement, so the line says so.
    headline = (f"GPU allocation at equal SLO attainment: shared {CARDS['shared']}, dedicated {CARDS['dedicated']} "
                f"(stipulated one card per tenant); consolidation allocates {CARDS['dedicated'] - CARDS['shared']} "
                f"fewer per hour on these three traces")
    return "consolidation held", [headline] + lines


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
    return 0 if verdict == "consolidation held" else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
