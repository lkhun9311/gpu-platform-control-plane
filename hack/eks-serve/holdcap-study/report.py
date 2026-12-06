"""Reports the contender's side of a hold-cap run beside its verdict, without gating anything.

    python3 hack/eks-serve/holdcap-study/report.py <run dir> [--traces <dir>]

The repeat plan (docs/superpowers/specs/2026-12-06-holdcap-repeat-run-plan.md) reports these with no limit, because
none was registered before run 3 and one chosen after seeing its values would be fitted to them.
So nothing here changes a verdict; score.py alone decides it, and this reads the same evidence through its Cell.
"""

from __future__ import annotations

import math
import os
import sys

import score

HOLD_TIMEOUT = "serial_prefill_hold_timeout"
GENERATION = "vllm:generation_tokens_total"


def _span_s(cell: score.Cell) -> float:
    start, end = cell.window
    return (end - start) / 1e9


def _counter(prom: dict, name: str) -> float | None:
    return sum(v for _, v in prom[name]) if name in prom else None


def _error_kind(row: dict) -> str | None:
    if (row.get("httpStatus") or 0) >= 400:
        return f"http {row['httpStatus']}"
    if row.get("errorKind"):
        return row["errorKind"]
    if row.get("streamError"):
        return "stream"
    return None


def contender_metrics(cell: score.Cell) -> dict:
    """The contender's completion, latency, first token, throughput, errors and starvation in one cell."""
    rows = [r for r in cell.rows if r["tenant"] == score.CONTENDER]
    latency, ttft, errors = [], [], {}
    for r in rows:
        sched = score.scheduled(r)
        if score.succeeded(r):
            gaps = r["contentGapsMicros"]
            end = r["firstTokenUnixNanos"] + (sum(gaps) + len(gaps)) * 1000
            # The scorer's own rule: a contender that ends after 30 s has not completed, whatever it returned.
            latency.append((end - sched) / 1e6 if end - sched <= score.TIMEOUT_NS else math.inf)
            ttft.append((r["firstTokenUnixNanos"] - sched) / 1e6)
        else:
            latency.append(math.inf)
            ttft.append(math.inf)
        kind = _error_kind(r)
        if kind:
            errors[kind] = errors.get(kind, 0) + 1
    done = sum(not math.isinf(x) for x in latency)
    before, after = _counter(cell.engine_before, GENERATION), _counter(cell.engine_after, GENERATION)
    return {
        "n": len(rows),
        "completion": done / len(rows),
        "latency_p50": score.nearest_rank(latency, 0.5),
        "latency_p95": score.nearest_rank(latency, 0.95),
        "latency_p99": score.nearest_rank(latency, 0.99),
        "latency_max": max(latency),
        "ttft_p50": score.nearest_rank(ttft, 0.5),
        "ttft_p95": score.nearest_rank(ttft, 0.95),
        "completed_per_min": done / _span_s(cell) * 60,
        # Both tenants' tokens, since the engine counts no tenant; absent rather than zero when not exported.
        # A counter that fell was reset by an engine restart, so the cell's count is unknown rather than negative.
        "engine_tokens_per_s": None if before is None or after is None or after < before else (after - before) / _span_s(cell),
        "errors": errors,
        "not_completed": len(rows) - done,
        "hold_timeouts": sum(r.get("admissionReason") == HOLD_TIMEOUT for r in rows),
    }


def premium_p99_engine_count_ms(cell: score.Cell) -> float:
    """The premium p99 with success read from the engine's token count instead of the content events.

    The registered figure counts a response one content event short of its limit as a failure even when the engine
    reports every token, as in block 853's 14 rows; this is the other reading, reported beside it, never instead.
    """
    want = score.OUTPUT_TOKENS[score.PREMIUM]
    values = []
    for r in cell.rows:
        if r["tenant"] != score.PREMIUM:
            continue
        gaps = r.get("contentGapsMicros")
        ok = (r.get("httpStatus") == 200 and not r.get("errorKind") and not r.get("streamError")
              and r.get("streamTerminated") is True and r.get("engineOutputTokens") == want
              and bool(r.get("firstTokenUnixNanos")) and gaps is not None
              and len(gaps) == (r.get("outputTokens") or 0) - 1)
        values.append((r["firstTokenUnixNanos"] - score.scheduled(r)) / 1e6 if ok else math.inf)
    return score.nearest_rank(values, 0.99)


def _ms(x: float) -> str:
    return "inf" if math.isinf(x) else f"{x:,.0f}"


def _ratio(a: float, b: float) -> str:
    return "n/a" if math.isinf(a) or math.isinf(b) or b == 0 else f"{a / b:.2f}"


def render(run: str, trace_dir: str = score.DEFAULT_TRACES) -> str:
    # The rows are stamped with the run's own study, as score.py reads it; the first run predates the file.
    path = os.path.join(run, "study-id.txt")
    study = score.read_text(path) if os.path.exists(path) else score.STUDY
    out = [f"contender report for {run} ({study}); reported, not gated",
           "",
           "| block | arm | n | completion | p50 ms | p95 ms | p99 ms | max ms | TTFT p50 ms | TTFT p95 ms "
           "| completed/min | engine tok/s | errors | not completed | hold timeouts | premium p99 ms | premium p99 ms, engine count |",
           "|" + "---|" * 17]
    notes = []
    for seed in score.SEEDS:
        got = {}
        for arm in score.registered_order(seed):
            try:
                cell = score.Cell(run, seed, arm, trace_dir, study)
            except score.Unscorable as exc:
                notes.append(f"{score.cell_name(seed, arm)} unscorable: {exc}")
                continue
            m = contender_metrics(cell)
            got[arm] = (m, cell.premium_ttft_p99_ms(), premium_p99_engine_count_ms(cell))
            tok = "n/a" if m["engine_tokens_per_s"] is None else f"{m['engine_tokens_per_s']:,.0f}"
            errs = ", ".join(f"{k} {v}" for k, v in sorted(m["errors"].items())) or "0"
            out.append(f"| {seed} | {arm} | {m['n']} | {m['completion']:.4f} | {_ms(m['latency_p50'])} | {_ms(m['latency_p95'])} "
                       f"| {_ms(m['latency_p99'])} | {_ms(m['latency_max'])} | {_ms(m['ttft_p50'])} | {_ms(m['ttft_p95'])} "
                       f"| {m['completed_per_min']:.1f} | {tok} | {errs} | {m['not_completed']} | {m['hold_timeouts']} "
                       f"| {_ms(got[arm][1])} | {_ms(got[arm][2])} |")
        if "Off" in got and "HoldCap" in got:
            h, o = got["HoldCap"][0], got["Off"][0]
            cols = [_ratio(h[k], o[k]) for k in ("latency_p50", "latency_p95", "latency_p99", "latency_max", "ttft_p50", "ttft_p95")]
            out.append(f"| {seed} | HoldCap / Off | | | {' | '.join(cols)} "
                       f"| {_ratio(h['completed_per_min'], o['completed_per_min'])} | | | | "
                       f"| {_ratio(got['HoldCap'][1], got['Off'][1])} | {_ratio(got['HoldCap'][2], got['Off'][2])} |")
    return "\n".join(out + [""] + notes) + "\n"


def main(argv: list[str]) -> int:
    if len(argv) not in (2, 4) or (len(argv) == 4 and argv[2] != "--traces"):
        print(__doc__)
        return 2
    sys.stdout.write(render(argv[1], argv[3] if len(argv) == 4 else score.DEFAULT_TRACES))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
