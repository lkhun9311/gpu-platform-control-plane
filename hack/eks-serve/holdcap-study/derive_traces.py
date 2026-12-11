"""Derives the GPU-hours-saved study's dedicated-arm traces from the hold-cap study's three frozen traces.

    python3 hack/eks-serve/holdcap-study/derive_traces.py <diagnostic dir> <out dir>

The registration is docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md.
Each block's trace is split by tenant: trace-premium-<i>.jsonl holds the premium tenant's rows and
trace-contender-<i>.jsonl the contender's, each line byte for byte as it is in trace-off-<i>.jsonl.
A line is copied, never re-serialised, so the index, offset and frozen token count the replay checks are the ones the
shared arm replays.
The outputs are checked against saved/derived-traces.sha256, which the registration froze; the exit status is 0 only when the
full traces match diagnostic/SHA256SUMS and every derived trace matches its frozen sum.
"""

from __future__ import annotations

import hashlib
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
FROZEN_SUMS = os.path.join(HERE, "saved", "derived-traces.sha256")
BLOCKS = (1, 2, 3)
SPLITS = (("premium", "premium-1"), ("contender", "standard-noisy"))


def read_sums(path: str) -> dict[str, str]:
    with open(path) as handle:
        return {name.strip(): digest for digest, name in (line.split(None, 1) for line in handle if line.strip())}


def split(full: bytes, tenant: str) -> bytes:
    """The lines of one tenant, in their original order and bytes; a line that does not parse is an error."""
    kept = []
    for n, line in enumerate(full.splitlines(keepends=True), 1):
        if not line.strip():
            continue
        try:
            row = json.loads(line)
        except ValueError as exc:
            raise ValueError(f"line {n} does not parse") from exc
        if row.get("tenant") not in ("premium-1", "standard-noisy"):
            raise ValueError(f"line {n} names tenant {row.get('tenant')!r}, which the study does not have")
        if row["tenant"] == tenant:
            kept.append(line)
    if not kept:
        raise ValueError(f"no rows of {tenant}")
    return b"".join(kept)


def derive(diagnostic: str, out: str, frozen: dict[str, str]) -> list[str]:
    """Writes every derived trace into out and returns what does not match; an empty list is success."""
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
        for label, tenant in SPLITS:
            derived = f"trace-{label}-{i}.jsonl"
            try:
                data = split(full, tenant)
            except ValueError as exc:
                problems.append(f"{name}: {exc}")
                continue
            with open(os.path.join(out, derived), "wb") as handle:
                handle.write(data)
            if hashlib.sha256(data).hexdigest() != frozen.get(derived):
                problems.append(f"{derived} does not match the registered sum in saved/derived-traces.sha256")
    return problems


def main(argv: list[str]) -> int:
    if len(argv) != 3:
        print(__doc__, file=sys.stderr)
        return 2
    problems = derive(argv[1], argv[2], read_sums(FROZEN_SUMS))
    for p in problems:
        print(f"derive_traces: {p}", file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
