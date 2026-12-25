"""Derives the hold-cap capacity study's scaled traces from the hold-cap study's three frozen traces.

    python3 hack/eks-serve/holdcap-study/scale_traces.py <diagnostic dir> <out dir>

The registration is docs/superpowers/specs/2026-12-12-holdcap-capacity-registration.md.
A trace offered at k times its load is the same rows at offsets divided by k: trace-off-<i>-x<pct>.jsonl holds every line
of trace-off-<i>.jsonl, in order, with its offsetMs replaced by offsetMs * 100 // pct and every other byte unchanged.
So the index, tenant, prompt length, output limit and frozen token count of every request, and the count of each
tenant's requests, are the ones the 1x cells replay; only the instants move closer together.
trace-contender-<i>-x<pct>.jsonl is that scaled trace cut to the contender's rows, as derive_traces.py cuts the 1x one.
The outputs are checked against capacity/scaled-traces.sha256, which the registration froze; the exit status is 0 only
when the full traces match diagnostic/SHA256SUMS and every scaled trace matches its frozen sum.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
from derive_traces import read_sums, split  # noqa: E402

FROZEN_SUMS = os.path.join(HERE, "capacity", "scaled-traces.sha256")
BLOCKS = (1, 2, 3)
# Offered load in hundredths of the frozen traces' own; 1x replays the frozen traces themselves and is not derived.
SCALES = (150,)
OFFSET = re.compile(rb'"offsetMs":(\d+),')


def scaled_name(block: int, pct: int, label: str = "off") -> str:
    return f"trace-{label}-{block}-x{pct}.jsonl"


def scale(full: bytes, pct: int) -> bytes:
    """Every line with its offset divided by pct / 100, rounded down, and nothing else changed.

    Rounding down keeps the offsets non-decreasing, which the replay requires; two requests may share a millisecond.
    A line whose offset field is not exactly one plain integer that its JSON agrees with is an error, because a
    substitution that missed or doubled would change the request instead of its instant.
    """
    if pct <= 100:
        raise ValueError(f"scale {pct} is not above 100; 1x replays the frozen trace itself")
    out = []
    for n, line in enumerate(full.splitlines(keepends=True), 1):
        if not line.strip():
            continue
        found = OFFSET.findall(line)
        if len(found) != 1:
            raise ValueError(f"line {n} has {len(found)} offset fields")
        try:
            row = json.loads(line)
        except ValueError as exc:
            raise ValueError(f"line {n} does not parse") from exc
        if row.get("offsetMs") != int(found[0]):
            raise ValueError(f"line {n}: the offset field does not read as the row's offsetMs")
        new = int(found[0]) * 100 // pct
        out.append(OFFSET.sub(b'"offsetMs":%d,' % new, line, count=1))
    if not out:
        raise ValueError("no rows")
    return b"".join(out)


def derive(diagnostic: str, out: str, frozen: dict[str, str]) -> list[str]:
    """Writes every scaled trace into out and returns what does not match; an empty list is success."""
    problems = []
    full_sums = read_sums(os.path.join(diagnostic, "SHA256SUMS"))
    os.makedirs(out, exist_ok=True)
    for i in BLOCKS:
        name = f"trace-off-{i}.jsonl"
        with open(os.path.join(diagnostic, name), "rb") as handle:
            full = handle.read()
        if hashlib.sha256(full).hexdigest() != full_sums.get(name):
            problems.append(f"{name} does not match diagnostic/SHA256SUMS")
            continue
        for pct in SCALES:
            try:
                scaled = scale(full, pct)
                outputs = {scaled_name(i, pct): scaled, scaled_name(i, pct, "contender"): split(scaled, "standard-noisy")}
            except ValueError as exc:
                problems.append(f"{name} at x{pct}: {exc}")
                continue
            for derived, data in outputs.items():
                with open(os.path.join(out, derived), "wb") as handle:
                    handle.write(data)
                if hashlib.sha256(data).hexdigest() != frozen.get(derived):
                    problems.append(f"{derived} does not match the registered sum in capacity/scaled-traces.sha256")
    return problems


def main(argv: list[str]) -> int:
    if len(argv) != 3:
        print(__doc__, file=sys.stderr)
        return 2
    problems = derive(argv[1], argv[2], read_sums(FROZEN_SUMS))
    for p in problems:
        print(f"scale_traces: {p}", file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
