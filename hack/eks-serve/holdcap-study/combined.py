"""One table for every hold-cap session given: each study's own registered verdict, every cell's figures, the spread.

    python3 hack/eks-serve/holdcap-study/combined.py <session dir>... [--traces <diagnostic dir>]

Each directory is a session directory (session.log and holdcap-study/) or a study directory.
Its study is read from study-id.txt, and its verdict is the one that study's own scorer prints, unchanged.
Every other figure is computed here from the raw rows by the engine-token definition the 2026-12-11 and capacity
registrations use, and the 600 ms / 25 s SLO is labelled "registered" only for the studies registered under it.
The output is Markdown, so a results page can carry it without being edited by hand.
Exits 0 when every directory was read, 1 when a study is unknown or a figure was refused, 2 on a usage error.
"""

from __future__ import annotations

import io
import math
import os
import sys
from contextlib import redirect_stdout

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cell_check  # noqa: E402
import diagnose  # noqa: E402
import gpu_time  # noqa: E402
import score  # noqa: E402
import score_capacity  # noqa: E402
import score_reproduce  # noqa: E402
import score_saved  # noqa: E402
from score import PREMIUM, Unscorable, nearest_rank  # noqa: E402

# The studies registered under the 600 ms / 25 s SLO; for every other study the SLO line is only reported.
SLO_STUDIES = (score.SAVED, score.CAPACITY, score.REPRODUCE)
# How a product-study arm compares with the later studies' arms: its HoldCap is Shared, and its Off, where the tier is
# bound (#365), is SharedOff; the first two October runs' Off bound nothing and is a different treatment.
PRODUCT_ARMS = {"HoldCap": "Shared", "Off": "SharedOff"}
UNBOUND_OFF = "SharedOff, tier unbound"
# An exploratory tolerance for the session after the capacity one, fixed on 2026-12-12 before that session's rows were
# read: the highest 1x Shared premium p99 of the 2026-12-11 session, which the 600 ms line was not fitted to, plus twice
# the largest per-block range of HoldCap p99 across the bound-Off product sessions, which mixes card, day and software.
# The capacity session is its first validation and not its calibration, so a poor night cannot loosen it.
HELD_OUT_STUDY = score.SAVED
HELD_OUT_MIN_CELLS = 3
ALLOWANCE_RANGES = 2
# The relative line beside it: Shared premium p99 at most this share of the same session's SharedOff p99, per block.
RELATIVE_LINE = 0.5


def scorer(study: str):
    """The registered scorer of a study, as a function from a study directory to (verdict, lines, reported lines)."""
    if study in score.STUDIES:
        return lambda run, traces: score.score_and_report(run, traces)
    modules = {score.SAVED: score_saved, score.CAPACITY: score_capacity, score.REPRODUCE: score_reproduce}
    for module in (modules[study],) if study in modules else ():
        def run_it(run, traces, module=module):
            report: list[str] = []
            verdict, lines = module.score_run(run, traces, report)
            return verdict, lines, report
        return run_it
    return None


def arm_label(study: str, arm: str) -> tuple[str, str]:
    """(arm, rung) in the later studies' names."""
    base, _, rung = arm.partition("-x")
    rung = f"{int(rung) / 100:g}x" if rung else "1x"
    # The reproduction study names its arms by mode, as the product study did, on the bound tier.
    if study == score.REPRODUCE:
        return PRODUCT_ARMS[base], rung
    if study in score.STUDIES:
        return (PRODUCT_ARMS[base] if study in diagnose.BOUND_OFF_STUDIES or base == "HoldCap" else UNBOUND_OFF), rung
    return base, rung


def cell_figures(rows: list[dict], study: str) -> dict:
    """The SLO's quantities for whichever tenants a cell carries; a tenant absent from the cell is None.

    own_p99 is the premium p99 by the definition the study itself registered, so a published figure can be found in the
    table: the product study counted a response one content frame short as failed, the later studies by the engine's
    token count.
    """
    out = {"p99": None, "own_p99": None, "served": None, "p95": None, "within": None, "n_premium": 0,
           "n_contender": 0}
    # The reproduction scores the replay's monotonic clock, so its row here must too, or the table would print a
    # figure other than the one its verdict read; the earlier studies keep the wall-clock reading they were scored with.
    monotonic = study == score.REPRODUCE
    premium = score_saved.premium_ttft_ms(rows, monotonic)
    if premium:
        out["p99"] = nearest_rank(premium, 0.99)
        out["own_p99"] = out["p99"]
        if study in score.STUDIES:
            out["own_p99"] = nearest_rank([(r["firstTokenUnixNanos"] - score.scheduled(r)) / 1e6 if score.succeeded(r)
                                           else math.inf for r in rows if r["tenant"] == PREMIUM], 0.99)
        out["served"] = sum(not math.isinf(x) for x in premium) / len(premium)
        out["n_premium"] = len(premium)
    contender = score_saved.contender_latency_ms(rows, monotonic)
    if contender:
        out["p95"] = nearest_rank(contender, 0.95)
        out["within"] = sum(x <= score_saved.CONTENDER_DEADLINE_MS for x in contender) / len(contender)
        out["n_contender"] = len(contender)
    return out


def meets(f: dict) -> bool:
    """The 2026-12-11 SLO on whichever tenants the cell carries."""
    ok = True
    if f["p99"] is not None:
        ok = ok and f["p99"] <= score_saved.PREMIUM_TTFT_P99_MAX_MS and f["served"] >= score_saved.PREMIUM_SERVED_MIN
    if f["within"] is not None:
        ok = ok and f["within"] >= score_saved.CONTENDER_WITHIN_MIN
    return ok


def fmt(v, spec: str, unit: str = "") -> str:
    return "-" if v is None else format(v, spec) + unit


def session_of(path: str) -> str:
    """The session directory a path names, whether it is the session or the study directory inside it."""
    path = os.path.realpath(path)
    return os.path.dirname(path) if os.path.basename(path) == "holdcap-study" else path


def read_sessions(path: str, traces: str) -> list[dict]:
    """One entry per registered run in a session: the study directory, or each repeat-<k> beneath it.

    The repeat study writes three repetitions under one study directory, each scored on its own, so each keeps its
    own verdict here too and none is pooled with another.
    """
    run = diagnose.study_dir(path)
    reps = sorted(d for d in os.listdir(run) if d.startswith("repeat-") and os.path.isdir(os.path.join(run, d)))
    if not reps:
        return [read_session(path, traces)]
    return [read_session(path, traces, os.path.join(run, d), d) for d in reps]


def read_session(path: str, traces: str, run: str | None = None, repetition: str | None = None) -> dict:
    run = run or diagnose.study_dir(path)
    study = diagnose.read(os.path.join(run, "study-id.txt")).strip() or score.STUDY
    fn = scorer(study)
    # The session, not the path given, is the identity: two study directories both named holdcap-study are two
    # sessions, and a session's repetitions are one.
    session = session_of(path)
    name = os.path.basename(session) + (f"/{repetition}" if repetition else "")
    out = {"name": name, "session": session, "path": session, "run": run, "study": study, "cells": []}
    if fn is None:
        out["verdict"] = f"refused: study {study!r} has no registered scorer here"
        return out
    # The study's scorer is called as it is; anything it prints is kept out of this table.
    with redirect_stdout(io.StringIO()):
        verdict, lines, reported = fn(run, traces)
    out["verdict"], out["verdict_lines"] = verdict, lines
    # The write-callback lateness each scorer reports beside its verdict, carried so a client or gateway delay that
    # differs by arm stays visible in the combined table.
    out["lateness"] = [line for line in reported if score.WRITE_LATENESS in line]
    for name, rec in diagnose.cell_records(run).items():
        seed, _, arm = name.partition("-")
        label, rung = arm_label(study, arm)
        rows = diagnose.cell_rows(run, name) if rec.get("outcome") == "complete" else None
        outcome, figures = rec.get("outcome", "no record"), None
        # A cell its scorer voids for a missing field is shown as unreadable here, and the rest of the table stands.
        try:
            figures = cell_figures(rows, study) if rows else None
        except Unscorable as exc:
            outcome = f"complete, unreadable: {exc}"
        # The study's own validity checks decide whether a complete cell's figures may count; an invalid cell's are
        # still shown, marked, and left out of attainment and of every line derived here.
        if figures is not None:
            figures["invalid"] = cell_check.check(run, name, traces)
        out["cells"].append({"block": int(seed), "arm": label, "rung": rung, "name": name,
                             "outcome": outcome, "figures": figures})
    return out


def cell_table(sessions: list[dict]) -> list[str]:
    lines = ["| Session | Study | Block | Arm | Rung | Premium TTFT p99 | Same, the study's own definition | Premium served "
             "| Contender p95 to last token | Contender within 25 s | 600 ms / 25 s SLO |",
             "|---|---|---:|---|---|---:|---:|---:|---:|---:|---|"]
    for s in sessions:
        for c in sorted(s["cells"], key=lambda c: (c["block"], float(c["rung"][:-1]), c["arm"])):
            f = c["figures"]
            if f is None:
                lines.append(f"| {s['name']} | {s['study']} | {c['block']} | {c['arm']} | {c['rung']} "
                             f"| {c['outcome']} | | | | | |")
                continue
            kind = "registered" if s["study"] in SLO_STUDIES else "reported"
            lines.append(f"| {s['name']} | {s['study']} | {c['block']} | {c['arm']} | {c['rung']} "
                         f"| {fmt(f['p99'], '.1f', ' ms')} | {fmt(f['own_p99'], '.1f', ' ms')} | {fmt(f['served'], '.4f')} | {fmt(f['p95'], '.0f', ' ms')} "
                         f"| {fmt(f['within'], '.4f')} | {'met' if meets(f) else 'missed'} ({kind})"
                         + (f"; invalid: {'; '.join(f['invalid'])}" if f["invalid"] else "") + " |")
    return lines


def spread_table(sessions: list[dict], per_block: bool = False) -> list[str]:
    """Per arm and rung, and per block when asked, the premium p99 and contender p95 across complete cells.

    Cells present but not complete are counted beside them, so a spread over survivors cannot pass for one over all.
    """
    groups: dict[tuple, list[tuple[str, dict | None]]] = {}
    for s in sessions:
        for c in s["cells"]:
            key = (c["arm"], c["rung"], c["block"]) if per_block else (c["arm"], c["rung"])
            groups.setdefault(key, []).append((s["session"], c["figures"]))
    head = "| Arm | Rung |" + (" Block |" if per_block else "")
    lines = [head + " Cells present | Complete | Sessions | Premium TTFT p99, min to max | Contender p95, min to max "
             "| Complete cells: valid, and of those meeting the SLO |",
             "|---|---|" + ("---:|" if per_block else "") + "---:|---:|---:|---|---|---:|"]
    for key, items in sorted(groups.items(), key=lambda kv: (kv[0][0], float(kv[0][1][:-1])) + kv[0][2:]):
        done = [(n, f) for n, f in items if f is not None]
        p99 = [f["p99"] for _, f in done if f["p99"] is not None]
        p95 = [f["p95"] for _, f in done if f["p95"] is not None]
        lines.append(f"| {key[0]} | {key[1]} |" + (f" {key[2]} |" if per_block else "")
                     + f" {len(items)} | {len(done)} | {len({n for n, _ in done})} "
                     f"| {f'{min(p99):.1f} to {max(p99):.1f} ms' if p99 else '-'} "
                     f"| {f'{min(p95):.0f} to {max(p95):.0f} ms' if p95 else '-'} "
                     f"| {sum(not f['invalid'] for _, f in done)} valid, "
                     f"{sum(meets(f) and not f['invalid'] for _, f in done)} meeting |")
    return lines


def usable(f: dict | None) -> bool:
    """A premium p99 a line may read: the cell is complete, its p99 finite and positive, and its premium served."""
    return (f is not None and not f.get("invalid") and f["p99"] is not None and math.isfinite(f["p99"]) and f["p99"] > 0
            and f["served"] >= score_saved.PREMIUM_SERVED_MIN)


def next_line(sessions: list[dict]) -> list[str]:
    """The exploratory tolerance and the relative line for later sessions; neither decides any registered verdict."""
    held_out = [(s["name"], c["block"], c["figures"]["p99"]) for s in sessions if s["study"] == HELD_OUT_STUDY
                for c in s["cells"] if c["arm"] == "Shared" and c["rung"] == "1x" and usable(c["figures"])]
    ranges = {}
    for s in sessions:
        if s["study"] not in diagnose.BOUND_OFF_STUDIES:
            continue
        for c in s["cells"]:
            if c["arm"] == "Shared" and usable(c["figures"]):
                ranges.setdefault(c["block"], []).append(c["figures"]["p99"])
    widths = {b: max(v) - min(v) for b, v in ranges.items() if len(v) >= 2}
    out, line = [], None
    if len(held_out) < HELD_OUT_MIN_CELLS or not widths:
        out.append(f"exploratory tolerance: refused, it needs {HELD_OUT_MIN_CELLS} usable 1x Shared cells of "
                   f"{HELD_OUT_STUDY} (got {len(held_out)}) and a block with two bound-Off sessions")
    else:
        base = max(held_out, key=lambda x: x[2])
        allowance = ALLOWANCE_RANGES * max(widths.values())
        line = base[2] + allowance
        out.append(f"exploratory tolerance: {base[2]:.1f} ms (the highest 1x Shared p99 of {HELD_OUT_STUDY}, block "
                   f"{base[1]}) + {allowance:.1f} ms ({ALLOWANCE_RANGES} x the largest per-block HoldCap range across "
                   f"{max(len(v) for v in ranges.values())} bound-Off runs, block {max(widths, key=widths.get)}) "
                   f"= {line:.1f} ms"
                   + ("" if round(line, 1) == score_reproduce.TOLERANCE_MS else
                      f", not the registered {score_reproduce.TOLERANCE_MS} ms, so these inputs are not the registered "
                      "derivation's"))
    # The relative line and the validation read only the capacity sessions, which the tolerance was not fitted to.
    # The relative line also reads only the capacity sessions' own SharedOff, so it is printed even when the
    # tolerance is refused.
    for s in sessions:
        if s["study"] not in (score.CAPACITY, score.REPRODUCE):
            continue
        by = {(c["block"], c["arm"]): c["figures"] for c in s["cells"] if c["rung"] == "1x"}
        for b in score.SEEDS:
            hc, off = by.get((b, "Shared")), by.get((b, "SharedOff"))
            # The check reads the registered number, never the one these inputs derive, so which sessions a caller
            # passes cannot move the line a later session is held to.
            registered = score_reproduce.TOLERANCE_MS
            out.append(f"tolerance check, {s['name']} block {b}: "
                       + (f"Shared p99 {hc['p99']:.1f} ms against the registered {registered} ms, "
                          f"{'within' if hc['p99'] <= registered else 'over'}" if usable(hc)
                          else "refused, the Shared cell is missing, invalid, incomplete or under-served"))
            if usable(hc) and usable(off):
                ratio = hc["p99"] / off["p99"]
                out.append(f"relative line, {s['name']} block {b}: Shared / SharedOff premium p99 = {ratio:.3f} "
                           f"against {RELATIVE_LINE} ({'within' if ratio <= RELATIVE_LINE else 'over'})")
            else:
                out.append(f"relative line, {s['name']} block {b}: refused, a Shared or SharedOff cell is missing, "
                           f"incomplete, or served under {score_saved.PREMIUM_SERVED_MIN} of its premium requests")
    return out


def main(argv: list[str]) -> int:
    args, traces = list(argv[1:]), score.DEFAULT_TRACES
    if "--traces" in args:
        i = args.index("--traces")
        if i + 1 >= len(args):
            print(__doc__)
            return 2
        traces = args[i + 1]
        del args[i:i + 2]
    if not args:
        print(__doc__)
        return 2
    sessions, ok = [], True
    for path in args:
        if not os.path.isdir(diagnose.study_dir(path)):
            print(f"{path}: not a session or study directory")
            return 2
        sessions += read_sessions(path, traces)
    print("## Registered verdicts, each from its study's own scorer\n")
    print("| Session | Study | Verdict |\n|---|---|---|")
    for s in sessions:
        ok = ok and not s["verdict"].startswith("refused")
        print(f"| {s['name']} | {s['study']} | {s['verdict']} |")
    print("\n## Every cell\n")
    print("\n".join(cell_table(sessions)))
    print("\n## Spread across sessions\n")
    print("\n".join(spread_table(sessions)))
    print("\n## Spread across sessions, per block\n")
    print("\n".join(spread_table(sessions, per_block=True)))
    print("\n## HTTP write-callback lateness, as each scorer reports it (not judged)\n")
    for s in sessions:
        print("\n".join(f"- {s['name']}: {line}" for line in s.get("lateness", [])))
    print("\n## GPU time (reported, not judged)\n")
    for s in {s["session"]: s for s in sessions}.values():
        lines, fine = gpu_time.account(s["path"])
        ok = ok and (fine or not os.path.exists(os.path.join(s["path"], "session.log")))
        print(f"- {os.path.basename(s['session'])}: " + "; ".join(lines))
    print("\n## Exploratory lines for later sessions (derivation fixed 2026-12-12; no verdict reads them)\n")
    print("\n".join(f"- {line}" for line in next_line(sessions)))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
