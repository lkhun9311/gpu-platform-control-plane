"""Accounts for a session's GPU time from its archive: what the card was held for, and what of it served a measured row.

    python3 hack/eks-serve/holdcap-study/gpu_time.py <session dir>...

Reported, never judged: no registration reads any figure here.
The card's time is read from the session log's two requests to the GPU node group, because the archive holds no EC2
launch or termination time.
That scale-request interval is neither an upper nor a lower bound on the card's running time: the instance starts after
the first request and terminates after the second, and a replaced card adds a lifetime the log does not show.
GPU utilisation is not here either: no session scrapes a DCGM exporter.
Exits 0 when every session was accounted for, 1 when any figure was refused, 2 on a usage error.
"""

from __future__ import annotations

import datetime
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import diagnose  # noqa: E402
import score  # noqa: E402
from score import Unscorable  # noqa: E402

UP = "scaling gpu_single to 1"
DOWN = "scaling gpu_single to 0"
SESSION_NAME = re.compile(r"(\d{8})T\d{6}Z")
GENERATED = "vllm:generation_tokens_total"
PROMPT = "vllm:prompt_tokens_total"


def card_seconds(session_log: str, session_name: str) -> float:
    """Seconds from the request that scaled the GPU group up to the request that scaled it down.

    Unscorable when either request is missing or repeated, because a card bought twice, or never released in the log,
    has no single span, and a zero would read as a free session.
    The log stamps times of day only; the date is the session name's, and a release before the request is the next day.
    """
    m = SESSION_NAME.search(session_name)
    if not m:
        raise Unscorable(f"{session_name!r} carries no session date")
    stamps = {}
    for label in (UP, DOWN):
        found = re.findall(r"^(\d{2}:\d{2}:\d{2})Z\s+\[session\] " + re.escape(label), session_log, re.M)
        if len(found) != 1:
            raise Unscorable(f"the session log has {len(found)} line(s) '{label}', not one")
        stamps[label] = datetime.datetime.strptime(m.group(1) + found[0], "%Y%m%d%H:%M:%S")
    span = (stamps[DOWN] - stamps[UP]).total_seconds()
    return span if span >= 0 else span + 86_400


def replay_window(rows: list[dict]) -> float:
    """Seconds from the replay's origin to the last row's return."""
    return (max(r["returnedUnixNanos"] for r in rows) - min(r["replayOriginUnixNanos"] for r in rows)) / 1e9


def engine_tokens(cell_dir: str) -> tuple[float, float]:
    """(generated, prompt) tokens the engine processed across the cell, from its counters before and after the replay.

    Both are needed: the contender's work is mostly its 7,695-token prompts, so generated tokens alone would make its
    card look idle.
    """
    before = score.read_prom(os.path.join(cell_dir, "metrics-engine-before.prom"), (GENERATED, PROMPT))
    after = score.read_prom(os.path.join(cell_dir, "metrics-engine-after.prom"), (GENERATED, PROMPT))
    out = []
    for series in (GENERATED, PROMPT):
        delta = sum(v for _, v in after[series]) - sum(v for _, v in before[series])
        if delta < 0:
            raise Unscorable(f"{os.path.basename(cell_dir)}: {series} fell across the cell")
        out.append(delta)
    return out[0], out[1]


def arm_of(name: str) -> str:
    """The arm a cell belongs to, its block and repetition stripped: repeat-2/851-Shared-x150 is Shared-x150."""
    return name.rpartition("/")[2].partition("-")[2]


def account(session: str) -> tuple[list[str], bool]:
    """The session's lines, and whether every figure could be read."""
    run = diagnose.study_dir(session)
    name = os.path.basename(os.path.normpath(session))
    lines, ok = [], True
    try:
        card = card_seconds(diagnose.read(os.path.join(session, "session.log")), name)
    except Unscorable as exc:
        card, ok = None, False
        lines.append(f"card: refused, {exc}")
    records = diagnose.cell_records(run)
    # A run whose cells are in neither layout would otherwise report no replay at all, which reads as an idle card.
    if not records:
        return lines + [f"cells: refused, {run} holds no cells, in cells/ or under repeat-<k>/cells"], False
    load = diagnose.engine_load_seconds(diagnose.read(os.path.join(run, "run.log")), records)
    replay, tokens = {}, {}
    for cell, rec in records.items():
        if rec.get("outcome") != "complete":
            continue
        rows = diagnose.cell_rows(run, cell)
        if not rows:
            continue
        replay[cell] = replay_window(rows)
        try:
            tokens[cell] = engine_tokens(diagnose.cell_dir(run, cell))
        except Unscorable as exc:
            ok = False
            lines.append(f"{cell}: engine tokens refused, {exc}")
    replayed, loading = sum(replay.values()), sum(load.values())
    if card is not None:
        lines.append(f"scale-request interval, from the GPU group's scale-up request to its scale-down request: {card:.0f} s "
                     f"({card / 3600:.2f} h; not an instance lifetime, which the archive does not record)")
        lines.append(f"replays, first origin to last return: {replayed:.0f} s over {len(replay)} cell(s), "
                     f"{replayed / card:.1%} of that interval")
        lines.append(f"engine loads and warm-ups: {loading:.0f} s over {len(load)} cell(s), {loading / card:.1%}; "
                     f"the rest, {card - replayed - loading:.0f} s, is serve-ready, idle and drain waits, export and release")
    by_arm: dict[str, list[str]] = {}
    for cell in replay:
        by_arm.setdefault(arm_of(cell), []).append(cell)
    for arm, cells in sorted(by_arm.items()):
        secs = sum(replay[c] for c in cells)
        if all(c in tokens for c in cells):
            gen = sum(tokens[c][0] for c in cells)
            prompt = sum(tokens[c][1] for c in cells)
            lines.append(f"arm {arm}: {len(cells)} replay(s), {secs:.0f} replay seconds; generated tokens {gen:.0f}, "
                         f"{gen / secs:.1f} per replay second; prompt tokens {prompt:.0f}, {prompt / secs:.1f} per replay second")
        else:
            lines.append(f"arm {arm}: {len(cells)} replay(s), {secs:.0f} replay seconds, engine tokens unreadable")
    lines += pair_lines(by_arm, replay, tokens)
    return lines, ok


def pair_lines(by_arm: dict[str, list[str]], replay: dict[str, float], tokens: dict) -> list[str]:
    """The dedicated pair's replay throughput beside the shared card's, at each rung both were measured.

    The pair is two cards in sequence on one, so its rate is both tenants' tokens over both replays' seconds.
    It is replay throughput only: loads, warm-ups and the time a dedicated card would idle between requests are outside
    it, and the tokens are the engine's, not a count of answers that met the SLO.
    """
    out = []
    for suffix in ("", "-x150"):
        shared = by_arm.get("Shared" + suffix, [])
        pair = by_arm.get("DedicatedPremium" + suffix, []) + by_arm.get("DedicatedContender" + suffix, [])
        if not shared or not by_arm.get("DedicatedPremium" + suffix) or not by_arm.get("DedicatedContender" + suffix):
            continue
        if not all(c in tokens for c in shared + pair):
            continue
        for label, cells in (("shared card", shared), ("dedicated pair", pair)):
            secs = sum(replay[c] for c in cells)
            gen = sum(tokens[c][0] for c in cells)
            prompt = sum(tokens[c][1] for c in cells)
            out.append(f"{label}{suffix or ''} replay throughput: ({gen:.0f} generated + {prompt:.0f} prompt tokens) / "
                       f"{secs:.0f} s = {gen / secs:.1f} generated and {prompt / secs:.1f} prompt tokens per replay second")
    return out


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print(__doc__)
        return 2
    ok = True
    for session in argv[1:]:
        if not os.path.isdir(session):
            print(f"{session}: not a directory")
            return 2
        lines, fine = account(session)
        ok = ok and fine
        print(f"== {os.path.basename(os.path.normpath(session))}")
        for line in lines:
            print(f"  {line}")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
