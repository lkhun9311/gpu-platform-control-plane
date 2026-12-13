"""Explains, from committed archives alone, why each hold-cap session did or did not reach a verdict.

    python3 hack/eks-serve/holdcap-study/diagnose.py <session dir>...

A session directory holds session.log and holdcap-study/.
Nothing here is a registered rule.
It prints no verdict, and its post-hoc lines say that they are post hoc, because a reading chosen after the rows
existed cannot replace the registered one.
Exits 0 when every directory was read, 2 on a usage error or a directory it cannot read.
"""

from __future__ import annotations

import datetime
import math
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402
import score_saved  # noqa: E402
from score import PREMIUM, Unscorable, nearest_rank  # noqa: E402

# Rows whose merged frame lands within this window of each other are one event.
# Ten milliseconds is a tenth of one engine step under contention, so two steps never fall into one event.
EVENT_WINDOW_NS = 10_000_000
# Fewer rows than this at one instant is not distinguishable from one slow stream.
EVENT_MIN_ROWS = 5
# The product study's runs whose Off binds the tier, so their Off cells measure the same treatment.
BOUND_OFF_STUDIES = (score.BOUND_OFF, score.REPEAT) + score.SPLIT
CELL_LINE = re.compile(r"^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(\.\d+)?Z\s+== cell \d+: "
                       r"(?:repetition (\d+) of (\d+), )?(\S+), to end by")
ASSIGNED = re.compile(r"Successfully assigned \S+ to (\S+)")


def study_dir(session: str) -> str:
    """The study's own directory inside a session directory; a study directory given directly is used as it is."""
    inner = os.path.join(session, "holdcap-study")
    return inner if os.path.isdir(inner) else session


def frame_short(row: dict) -> bool:
    """Served by the engine's count, yet the client saw fewer content events than tokens.

    The engine streams each token as its own event unless the stream falls behind, when the server sends two tokens
    in one event; the client then counts one frame fewer while the answer is whole.
    """
    gaps = row.get("contentGapsMicros")
    return score_saved.served(row) and gaps is not None and len(gaps) + 1 < row["engineOutputTokens"]


def merge_instant(row: dict) -> int:
    """When a frame-short row's merged event arrived: the end of its longest content gap.

    A merged event follows the step its first token missed, so its gap is the row's longest; this is a reading of the
    gaps, not a stamp the client recorded.
    """
    gaps = row["contentGapsMicros"]
    k = max(range(len(gaps)), key=gaps.__getitem__)
    return row["firstTokenUnixNanos"] + sum(g + 1 for g in gaps[: k + 1]) * 1000


def coalescing_events(rows: list[dict]) -> list[tuple[float, int, int]]:
    """(seconds after the replay origin, rows affected, of which premium) for each instant many streams merged a frame."""
    if not rows:
        return []
    origin = min(r["replayOriginUnixNanos"] for r in rows)
    marks = sorted((merge_instant(r), r["tenant"]) for r in rows if frame_short(r) and r.get("contentGapsMicros"))
    events, group = [], []
    for t, tenant in marks:
        if group and t - group[0][0] > EVENT_WINDOW_NS:
            events.append(group)
            group = []
        group.append((t, tenant))
    if group:
        events.append(group)
    return [((g[0][0] - origin) / 1e9, len(g), sum(tenant == PREMIUM for _, tenant in g))
            for g in events if len(g) >= EVENT_MIN_ROWS]


def cell_starts(run_log: str) -> dict[str, float]:
    """Each cell's start, from the runner's "== cell" line, as Unix seconds."""
    out = {}
    for line in run_log.splitlines():
        m = CELL_LINE.match(line)
        if m:
            t = datetime.datetime.strptime(m.group(1), "%Y-%m-%dT%H:%M:%S").replace(tzinfo=datetime.timezone.utc)
            # A run of several repetitions repeats each cell name, so its cells are named by their repetition
            # directory, as cell_records names them.
            name = m.group(5) if int(m.group(4) or 1) == 1 else f"repeat-{m.group(3)}/{m.group(5)}"
            out[name] = t.timestamp() + float(m.group(2) or 0)
    return out


def engine_load_seconds(run_log: str, records: dict[str, dict]) -> dict[str, float]:
    """Seconds from each cell's start to its record's start, which is the engine's load plus the warm-ups.

    A cell without a start in its record never got an engine, and is left out rather than given a time.
    """
    starts = cell_starts(run_log)
    return {name: rec["startedUnixNanos"] / 1e9 - starts[name]
            for name, rec in records.items() if name in starts and rec.get("startedUnixNanos")}


def other_nodes(failure_state: str, study_nodes: set[str]) -> list[str]:
    """Nodes the archived events assigned an engine Pod to that are not the nodes the study's cells ran on."""
    return sorted({m.group(1) for m in ASSIGNED.finditer(failure_state)} - study_nodes)


def gpu_instances(gpu_down: str) -> list[str]:
    """The GPU node group's instances the teardown found, from gpu-down.txt's instances= field."""
    m = re.search(r"instances=(.*?)\s+still-up=", gpu_down)
    return m.group(1).split() if m else []


def read(path: str) -> str:
    try:
        with open(path) as handle:
            return handle.read()
    except OSError:
        return ""


def repetitions(run: str) -> list[str]:
    """The run's repetition directories relative to it: "" for a run of one, repeat-<k> for each of several."""
    if os.path.isdir(os.path.join(run, "cells")):
        return [""]
    reps = [d for d in os.listdir(run) if re.fullmatch(r"repeat-\d+", d)] if os.path.isdir(run) else []
    return sorted(reps, key=lambda d: int(d.split("-")[1]))


def cell_dir(run: str, name: str) -> str:
    """The directory of a cell named as cell_records names it."""
    rep, _, cell = name.rpartition("/")
    return os.path.join(run, rep, "cells", cell)


def cell_records(run: str) -> dict[str, dict]:
    """Every cell's record, named <cell> in a run of one and repeat-<k>/<cell> in a run of several."""
    out = {}
    for rep in repetitions(run):
        cells = os.path.join(run, rep, "cells")
        for name in sorted(os.listdir(cells)) if os.path.isdir(cells) else []:
            key = f"{rep}/{name}" if rep else name
            try:
                out[key] = score.read_json(os.path.join(cells, name, "cell.json"))
            except Unscorable:
                out[key] = {}
    return out


def cell_rows(run: str, name: str) -> list[dict] | None:
    try:
        return score.read_jsonl(os.path.join(cell_dir(run, name), "raw.jsonl"))
    except Unscorable:
        return None


def premium_p99_ms(rows: list[dict]) -> float:
    """Premium TTFT p99 under the engine-token definition, which the later studies registered."""
    return nearest_rank(score_saved.premium_ttft_ms(rows), 0.99)


def session_facts(session: str) -> dict:
    run = study_dir(session)
    identity = {}
    try:
        identity = score.read_json(os.path.join(run, "identity-start.json"))
    except Unscorable:
        pass
    gateway = ((identity.get("pods") or {}).get("gateway") or {}).get("images") or ["?"]
    engine = re.search(r"vllm-openai@sha256:[0-9a-f]{12}", read(os.path.join(session, "runbook-serve",
                                                                               "running-image-digests-ready.txt")))
    node = {}
    try:
        node = score.read_json(os.path.join(session, "gpu-node.json"))
        node = node["items"][0] if "items" in node else node
    except (Unscorable, KeyError, IndexError):
        node = {}
    records = cell_records(run)
    study_nodes = {r.get("engineNode") for r in records.values() if r.get("engineNode")}
    # No failure-state means the node was never asked about, which is not the same as no move.
    states = [os.path.join(run, "cells", n, "failure-state.txt") for n in records]
    failure = "".join(read(p) for p in states if os.path.exists(p))
    archived = any(os.path.exists(p) for p in states)
    return {
        "session": os.path.basename(os.path.normpath(session)),
        "study": read(os.path.join(run, "study-id.txt")).strip() or score.STUDY,
        "tooling": read(os.path.join(run, "tooling-commit.txt")).strip()[:12] or "?",
        "harness": read(os.path.join(run, "benchharness.sha256")).strip()[:12] or "?",
        "gateway": gateway[0].rsplit("@", 1)[-1][:19],
        "engine": engine.group(0).split("@")[1] if engine else "?",
        "zone": (node.get("metadata", {}).get("labels", {}) or {}).get("topology.kubernetes.io/zone", "?"),
        "kernel": node.get("status", {}).get("nodeInfo", {}).get("kernelVersion", "?"),
        "instances": gpu_instances(read(os.path.join(session, "gpu-down.txt"))),
        "stopped": read(os.path.join(run, "STOPPED")).strip(),
        "verdict": read(os.path.join(run, "verdict.txt")).strip(),
        "records": records,
        "load": engine_load_seconds(read(os.path.join(run, "run.log")), records),
        "moved_to": other_nodes(failure, study_nodes) if archived else None,
    }


def cell_lines(session: str, facts: dict) -> list[str]:
    run = study_dir(session)
    lines = []
    for name, rec in facts["records"].items():
        if rec.get("outcome") != "complete":
            lines.append(f"  {name}: {rec.get('outcome', 'no record')}")
            continue
        rows = cell_rows(run, name) or []
        short = [r for r in rows if frame_short(r)]
        events = coalescing_events(rows)
        load = facts["load"].get(name)
        text = ", ".join(f"{n} rows ({p} premium) at {t:.3f} s" for t, n, p in events) or "none"
        lines.append(f"  {name}: engine load and warm-up {load:.0f} s; " if load is not None else f"  {name}: ")
        lines[-1] += f"{len(short)} frame-short row(s) served by the engine's count; coalescing events: {text}"
    return lines


def spread_table(sessions: list[dict], runs: list[str]) -> list[str]:
    """Per block and arm, the premium p99 across bound-Off product sessions, beside the Off-to-HoldCap difference."""
    values: dict[tuple[int, str], list[float]] = {}
    diffs = []
    for facts, run in zip(sessions, runs):
        if facts["study"] not in BOUND_OFF_STUDIES:
            continue
        p99 = {}
        for name, rec in facts["records"].items():
            seed, _, arm = name.partition("-")
            rows = cell_rows(run, name)
            if rec.get("outcome") == "complete" and rows and arm in score.ARMS:
                p99[(int(seed), arm)] = premium_p99_ms(rows)
                values.setdefault((int(seed), arm), []).append(p99[(int(seed), arm)])
        diffs += [p99[(s, "Off")] - p99[(s, "HoldCap")] for s in score.SEEDS
                  if (s, "Off") in p99 and (s, "HoldCap") in p99]
    lines = ["| Block | Arm | Sessions | Premium TTFT p99, min to max | Range |", "|---|---|---:|---|---:|"]
    for (seed, arm), v in sorted(values.items()):
        lines.append(f"| {seed} | {arm} | {len(v)} | {min(v):.1f} to {max(v):.1f} ms | {max(v) - min(v):.1f} ms |")
    if diffs:
        lines.append(f"Off less HoldCap in the {len(diffs)} blocks where both cells are complete: "
                     f"{min(diffs):.1f} to {max(diffs):.1f} ms")
    return lines


def posthoc_lines(facts: dict, run: str) -> list[str]:
    """Registered lines 1 to 3 re-read under the engine-token definition; post hoc, so never a verdict."""
    if facts["study"] not in BOUND_OFF_STUDIES:
        return []
    out = []
    for seed in score.SEEDS:
        off, hc = cell_rows(run, f"{seed}-Off"), cell_rows(run, f"{seed}-HoldCap")
        if not off or not hc:
            out.append(f"  block {seed}: a cell has no rows")
            continue
        ratio = premium_p99_ms(hc) / premium_p99_ms(off)
        lat_hc, lat_off = score_saved.contender_latency_ms(hc), score_saved.contender_latency_ms(off)
        done = sum(not math.isinf(x) for x in lat_hc) / len(lat_hc)
        p50 = nearest_rank(lat_hc, 0.5) / nearest_rank(lat_off, 0.5)
        p95 = nearest_rank(lat_hc, 0.95)
        loss = sum(not score_saved.served(r) for r in off if r["tenant"] == PREMIUM) / sum(
            r["tenant"] == PREMIUM for r in off)
        out.append(f"  block {seed}: Off premium loss {loss:.4f}; premium p99 ratio {ratio:.3f} (line 0.85), "
                   f"contender completion {done:.4f} (line 0.95), p50 ratio {p50:.3f} (line 1.5), "
                   f"p95 {p95:.0f} ms (line 25000)")
    return out


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print(__doc__)
        return 2
    sessions, runs = [], []
    for session in argv[1:]:
        if not os.path.isdir(study_dir(session)):
            print(f"{session}: not a session or study directory")
            return 2
        sessions.append(session_facts(session))
        runs.append(study_dir(session))
    for session, facts in zip(argv[1:], sessions):
        print(f"== {facts['session']} ({facts['study']})")
        print(f"  tooling {facts['tooling']}, harness {facts['harness']}, gateway {facts['gateway']}, "
              f"engine {facts['engine']}, zone {facts['zone']}, kernel {facts['kernel']}")
        moved = facts["moved_to"]
        print(f"  GPU instances at teardown: {len(facts['instances']) or 'not recorded'}; engine Pods on nodes the cells "
              f"never ran on: " + ("unknown, no failure-state was archived" if moved is None else ", ".join(moved) or "none"))
        print(f"  stopped: {facts['stopped'] or 'no'}; archived verdict: "
              + (facts["verdict"].splitlines()[0] if facts["verdict"] else "none"))
        print("\n".join(cell_lines(session, facts)))
        post = posthoc_lines(facts, study_dir(session))
        if post:
            print("  post hoc, engine-token definition, not a verdict:")
            print("\n".join(post))
    print("== premium TTFT p99 across the bound-Off product sessions, engine-token definition")
    print("\n".join(spread_table(sessions, runs)))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
