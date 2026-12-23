#!/usr/bin/env python3
"""Prints the premium tenant's TTFT p50 and p99 on one A10G in three conditions, from two archived EKS sessions.

  python3 -I hack/eks-serve/holdcap-study/isolation_table.py

The conditions are both tenants on one engine without admission control (Off), both on one engine under HoldCap, and the
premium tenant alone on its own engine (DedicatedPremium), each on the diagnostic's blocks 851 to 853.
Off and HoldCap come from the 2026-12-09 session; HoldCap again and DedicatedPremium from the 2026-12-11 session.
Every cell replays the same premium rows at the same offsets: the shared cells the full two-tenant trace, the dedicated
cell the premium tenant's rows of it, which is checked here, so the premium load is the same in all four.
The sessions are different clusters on different days, so the table is exploratory and carries no interval.
TTFT and served are score_saved.py's: from the scheduled instant, and +inf for a request not served.
"""
import gzip
import hashlib
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score  # noqa: E402
import score_saved as saved  # noqa: E402
from score import PREMIUM, Unscorable, nearest_rank  # noqa: E402

SEEDS = (851, 852, 853)
CONDITIONS = (
    ("shared, Off", "eks-session-20261209T014315Z", "Off"),
    ("shared, HoldCap", "eks-session-20261209T014315Z", "HoldCap"),
    ("shared, HoldCap", "eks-session-20261211T161335Z", "Shared"),
    ("premium alone", "eks-session-20261211T161335Z", "DedicatedPremium"),
)


def premium_load(rows: list[dict]) -> list[tuple[int, int]]:
    """The premium rows' trace indices and scheduled offsets, which must match across conditions."""
    return sorted((r["index"], r["scheduledOffsetMs"]) for r in rows if r["tenant"] == PREMIUM)


def table(runs: str = os.path.join(HERE, "runs")) -> list[str]:
    lines = ["block | condition | session | premium TTFT p50 ms | premium TTFT p99 ms | premium served"]
    for seed in SEEDS:
        load = None
        for label, session, arm in CONDITIONS:
            cell = os.path.join(runs, session, "holdcap-study", "cells", f"{seed}-{arm}")
            rows = score.read_jsonl(os.path.join(cell, "raw.jsonl"))
            # The archive's own checksum list, which names the uncompressed rows, so a changed row file is refused.
            with open(os.path.join(cell, "SHA256SUMS")) as f:
                sums = dict(reversed(line.split()) for line in f if line.strip())
            if os.path.exists(os.path.join(cell, "raw.jsonl")):
                with open(os.path.join(cell, "raw.jsonl"), "rb") as f:
                    data = f.read()
            else:
                with gzip.open(os.path.join(cell, "raw.jsonl.gz"), "rb") as f:
                    data = f.read()
            if hashlib.sha256(data).hexdigest() != sums.get("raw.jsonl"):
                raise Unscorable(f"{cell}: the rows do not match SHA256SUMS")
            this = premium_load(rows)
            if load is None:
                load = this
            elif this != load:
                raise Unscorable(f"block {seed}: {session} {arm} replayed other premium rows than the first condition")
            ttft = saved.premium_ttft_ms(rows)
            served = sum(x != float("inf") for x in ttft)
            lines.append(f"{seed} | {label} | {session[12:20]} {arm} | {nearest_rank(ttft, 0.5):.1f} | "
                         f"{nearest_rank(ttft, 0.99):.1f} | {served} of {len(ttft)}")
    return lines


if __name__ == "__main__":
    print("\n".join(table()))
