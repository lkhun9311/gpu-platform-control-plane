#!/usr/bin/env python3
"""Score one incident rehearsal: every verdict against billing's tables, every alert against the receiver.

Usage: score.py DIR
Exits 1 when any check fails, and prints each one, so a check that did not run is seen as absent.
"""

import json
import pathlib
import sys
from datetime import datetime

# The alert each fault must raise; the control raises none.
ALERTS = {
    "engine": "GatewayResponsesCutShort",
    "ingest": "GatewayUsageNotCollected",
    "gateway": "GatewayRestartedInPlace",
}
WINDOWS = ["control", *ALERTS]


def when(text):
    return datetime.fromisoformat(text.replace("Z", "+00:00"))


def expected(entry, billing):
    """The verdict billing's own rows give one ledger entry, worked out here and not by the command."""
    rows = [r for r in billing if r["entry_id"] == entry]
    if len(rows) != 1 or not rows[0]["final"]:
        return "unknown"
    return "charged" if rows[0]["paid"] else "not charged"


def firing(sink):
    """Every (alert, started, received) of a firing notification."""
    out = []
    for line in sink.splitlines():
        if not line.startswith("{"):
            continue
        body = json.loads(line)
        for alert in body["payload"].get("alerts", []):
            if alert["status"] == "firing":
                out.append(
                    (
                        alert["labels"]["alertname"],
                        when(alert["startsAt"]),
                        when(body["received_at"]),
                    )
                )
    return out


def score(directory):
    d = pathlib.Path(directory)
    checks = []
    events = {}
    for line in (d / "events.tsv").read_text().splitlines():
        at, window, what = line.split("\t")
        events[window, what] = when(at)
    alerts = firing((d / "sink.jsonl").read_text())
    for w in WINDOWS:
        report = json.loads((d / f"{w}.json").read_text())
        billing = json.loads((d / f"{w}-billing.json").read_text())
        checks.append((f"{w}: a handling was found", len(report["handlings"]) > 0))
        for h in report["handlings"]:
            want = expected(h["entryId"], billing)
            checks.append(
                (
                    f"{w}: {h['verdict']} agrees with billing's {want}",
                    h["verdict"] == want,
                )
            )
        checks.append(
            (
                f"{w}: logs answered after the Pods were gone",
                report["sources"]["logs"]["state"] == "answered",
            )
        )
        opened, closed = events[w, "window-open"], events[w, "window-closed"]
        start = min(opened, events.get((w, "fault"), opened))
        during = [a for a in alerts if start <= a[1] <= closed]
        if w == "control":
            checks.append(
                (f"control: no alert, got {sorted({a[0] for a in during})}", not during)
            )
            checks.append(("control: charged", report["verdict"] == "charged"))
            continue
        mine = sorted(a for a in during if a[0] == ALERTS[w])
        checks.append((f"{w}: {ALERTS[w]} reached the receiver", bool(mine)))
        if mine:
            fault = events[w, "fault"]
            detected, delivered = (
                (mine[0][1] - fault).total_seconds(),
                (mine[0][2] - fault).total_seconds(),
            )
            print(
                f"time {w}: detected after {detected:.1f}s, delivered after {delivered:.1f}s"
            )
    cut = json.loads((d / "engine.json").read_text())["handlings"]
    checks.append(
        (
            "engine: the cause is the upstream",
            any("upstream_aborted" in h["cause"] for h in cut),
        )
    )
    gone = json.loads((d / "gateway.json").read_text())
    checks.append(("gateway: unknown, never not charged", gone["verdict"] == "unknown"))
    checks.append(("gateway: a ledger gap is named", bool(gone["ledgerGaps"])))
    return checks + reused(d) + access(d)


def reused(d):
    """The first tenant's request keeps its answer whoever else sends or prints its ID."""
    forged, shared, first, second = (
        json.loads((d / f"{name}.json").read_text())
        for name in ("forged", "shared", "shared-first", "shared-second")
    )
    stored = (d / "stored-lines.jsonl").read_text()
    facts = [json.loads(line) for line in stored.splitlines()]
    tenants = sorted(h["tenant"] for h in forged["handlings"])
    owners = [h for h in forged["handlings"] if h["tenant"]]
    billing = json.loads((d / "shared-billing.json").read_text())
    return [
        (
            "forged: the engine's lines were read, as a fact",
            any(
                f.get("pod") == "gateway-planted-engine"
                and f.get("fact") == "out of memory"
                for f in facts
            ),
        ),
        ("forged: nothing the engine wrote is stored", "PLANTED" not in stored),
        (
            f"forged: the killed handling and the refused call, got tenants {tenants}",
            len(tenants) == 2 and tenants[0] == "" and tenants[1] != "",
        ),
        (
            "forged: the killed handling still has no end",
            bool(owners) and all("no end is stored" in h["cause"] for h in owners),
        ),
        (
            f"forged: unknown, got {forged['verdict']}",
            forged["verdict"] == "unknown"
            and all(h["verdict"] == "unknown" for h in forged["handlings"]),
        ),
        (
            f"shared: no verdict without a tenant, got {shared['verdict']}",
            shared["verdict"] == "no verdict",
        ),
        (
            f"shared: the first tenant's is unknown, got {first['verdict']}",
            first["verdict"] == "unknown" and len(first["handlings"]) == 1,
        ),
        (
            f"shared: the second tenant's is charged, got {second['verdict']}",
            second["verdict"] == "charged"
            and [expected(h["entryId"], billing) for h in second["handlings"]]
            == ["charged"],
        ),
    ]


# Fewer rows than this means that a try was not made, which must not read as a door that is shut.
ACCESS_TRIES = 7


def access(d):
    rows = [line.split("\t") for line in (d / "access.tsv").read_text().splitlines()]
    return [(f"access: {len(rows)} tries were made", len(rows) == ACCESS_TRIES)] + [
        (f"access: {name}: {got}", got == want) for name, want, got in rows
    ]


def main():
    checks = score(sys.argv[1])
    for name, ok in checks:
        print("PASS" if ok else "FAIL", name)
    bad = sum(not ok for _, ok in checks)
    print(f"{len(checks) - bad} of {len(checks)} checks passed")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
