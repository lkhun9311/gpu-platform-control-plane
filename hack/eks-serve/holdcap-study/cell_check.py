"""Checks one finished cell with its study's own validity checks, so the runner can stop before buying the next cell.

    python3 hack/eks-serve/holdcap-study/cell_check.py <run dir> <cell name> [--traces <diagnostic dir>]

Exits 0 and prints "valid" when the cell passes every check its study's scorer applies to it; exits 1 and prints each
reason otherwise; exits 2 on a usage error.
A cell that is valid but misses a registered line passes here: a miss is an outcome, and only the scorer judges it.
"""

from __future__ import annotations

import os
import shutil
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import derive_traces  # noqa: E402
import scale_traces  # noqa: E402
import score  # noqa: E402
import score_capacity  # noqa: E402
import score_reproduce  # noqa: E402
import score_saved  # noqa: E402
from score import Unscorable  # noqa: E402

# Each study builds its cells with its own name, mode, trace and tolerated refusals; the product studies' cells are
# named by their mode and built by score.Cell directly.
BUILDERS = {score.SAVED: score_saved.cell, score.CAPACITY: score_capacity.cell, score.REPRODUCE: score_reproduce.cell}


def check(run: str, name: str, diagnostic: str = score.DEFAULT_TRACES) -> list[str]:
    """The reasons the cell is invalid, or an empty list."""
    # A run without study-id.txt is the product study's first run, as score.py reads it.
    study = score.STUDY
    try:
        if os.path.exists(os.path.join(run, "study-id.txt")):
            study = score.read_text(os.path.join(run, "study-id.txt"))
        identity_start = score.read_json(os.path.join(run, "identity-start.json"))
    except Unscorable as exc:
        return [f"the run's records cannot be read: {exc}"]
    seed_text, _, arm = name.partition("-")
    if not seed_text.isdigit() or not arm:
        return [f"{name!r} is not a <block>-<arm> cell name"]
    traces = tempfile.mkdtemp(prefix="cell-check-traces-")
    try:
        problems = prepare_traces(diagnostic, traces, study)
        if problems:
            return [f"the registered traces cannot be derived: {p}" for p in problems]
        build = BUILDERS.get(study)
        try:
            c = build(run, int(seed_text), arm, traces) if build else score.Cell(run, int(seed_text), arm, traces, study)
            why = list(c.validity(identity_start))
            # The product study also voids a block whose Off cell lost premium requests or contender completions, or
            # whose Off denominators are not finite; that is the Off cell's own state, so it is checked here.
            if study in score.STUDIES and arm == "Off":
                why += score.off_validity(c)
            # A cell can pass its validity checks and still lack a figure the scorer needs, which voids its block after
            # the next cell has been paid for.
            if study == score.REPRODUCE and not why:
                why += score_reproduce.unusable(c, int(seed_text), arm)
            return why
        except (Unscorable, KeyError, OSError) as exc:
            return [f"unscorable: {exc}"]
    finally:
        shutil.rmtree(traces, ignore_errors=True)


def prepare_traces(diagnostic: str, traces: str, study: str) -> list[str]:
    """Lays out the traces a study's cells replay, as its scorer does, and returns any derivation problem.

    The derived traces are derived again from the frozen ones and checked against their frozen sums, never read from a
    run directory, so a run that dropped or altered its copies is judged as its scorer judges it.
    A directory that already holds a derived trace, as a test's synthetic one does, is used as it is.
    """
    for f in os.listdir(diagnostic):
        if f.startswith("trace-") and f.endswith(".jsonl"):
            shutil.copy(os.path.join(diagnostic, f), traces)
    have = set(os.listdir(traces))
    problems = []
    if study in (score.SAVED, score.CAPACITY) and "trace-premium-1.jsonl" not in have:
        problems += derive_traces.derive(diagnostic, traces, derive_traces.read_sums(derive_traces.FROZEN_SUMS))
    if study == score.CAPACITY and "trace-off-1-x150.jsonl" not in have:
        problems += scale_traces.derive(diagnostic, traces, scale_traces.read_sums(scale_traces.FROZEN_SUMS))
    return problems


def main(argv: list[str]) -> int:
    if len(argv) not in (3, 5) or (len(argv) == 5 and argv[3] != "--traces"):
        print(__doc__)
        return 2
    why = check(argv[1], argv[2], argv[4] if len(argv) == 5 else score.DEFAULT_TRACES)
    print("valid" if not why else "\n".join(why))
    return 1 if why else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
