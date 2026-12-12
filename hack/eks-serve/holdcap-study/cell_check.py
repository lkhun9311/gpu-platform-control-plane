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
    try:
        study = score.read_text(os.path.join(run, "study-id.txt"))
        identity_start = score.read_json(os.path.join(run, "identity-start.json"))
    except Unscorable as exc:
        return [f"the run's records cannot be read: {exc}"]
    seed_text, _, arm = name.partition("-")
    if not seed_text.isdigit() or not arm:
        return [f"{name!r} is not a <block>-<arm> cell name"]
    # The derived traces the runner wrote and checked against their frozen sums sit beside the frozen ones here, as the
    # scorers lay them out.
    traces = tempfile.mkdtemp(prefix="cell-check-traces-")
    try:
        for src in (diagnostic, os.path.join(run, "traces")):
            if os.path.isdir(src):
                for f in os.listdir(src):
                    if f.startswith("trace-") and f.endswith(".jsonl"):
                        shutil.copy(os.path.join(src, f), traces)
        build = BUILDERS.get(study)
        try:
            c = build(run, int(seed_text), arm, traces) if build else score.Cell(run, int(seed_text), arm, traces, study)
            return list(c.validity(identity_start))
        except (Unscorable, KeyError, OSError) as exc:
            return [f"unscorable: {exc}"]
    finally:
        shutil.rmtree(traces, ignore_errors=True)


def main(argv: list[str]) -> int:
    if len(argv) not in (3, 5) or (len(argv) == 5 and argv[3] != "--traces"):
        print(__doc__)
        return 2
    why = check(argv[1], argv[2], argv[4] if len(argv) == 5 else score.DEFAULT_TRACES)
    print("valid" if not why else "\n".join(why))
    return 1 if why else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
