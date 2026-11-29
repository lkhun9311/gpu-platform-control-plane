"""Synthetic stage directories for the analysis: one that passes each rule and one that must fail it.

    fixtures.py OUT_DIR     writes every fixture under OUT_DIR and prints the manifest of expected verdicts

A fixture is the same files `capacityrun stage` writes (meta.json and raw.jsonl), with rows built here, so the analysis
is tested on the shape it reads on the instance.
"""

import json
import os
import random
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
CONTRACT = os.path.join(HERE, "..", "kit", "contract.json")
MS = 1_000_000


def load_contract():
    with open(CONTRACT) as f:
        return json.load(f)


def row(index, tenant, offset_ms, ttft_ms=60.0, e2e_ms=None, outcome="done", lag_ms=0.5, prompt=512, completion=128, finish="length",
        usage=True, lag_ns=None):
    """One raw row in bench.RawRow's JSON shape; outcome picks the HTTP status and stream result.

    usage is engineUsageReported, which Replay sets on every sent row; None leaves the key out, as rows older than the flag do.
    lag_ns, when given, sets the dispatch lag to the nanosecond, so a boundary is tested exactly rather than through a float.
    """
    # The stream ends after its first content, so by default E2E is TTFT plus 1,440 ms of decoding.
    e2e_ms = ttft_ms + 1440.0 if e2e_ms is None else e2e_ms
    r = {"index": index, "tenant": tenant, "scheduledOffsetMs": offset_ms, "study": "fixture", "arm": "a10g"}
    send = offset_ms * MS + (lag_ns if lag_ns is not None else int(lag_ms * MS))
    clock = {"originUnixNanos": 1_700_000_000 * 10**9, "intendedNanos": offset_ms * MS, "sendNanos": send}
    if outcome == "unsent":
        r.update(disposition="unsent", errorKind="unsent", httpStatus=0)
        r["clock"] = {"originUnixNanos": clock["originUnixNanos"]}
        return r
    if outcome == "done":
        # Content ends 1 ms before [DONE], so TPOT is (e2e - ttft - 1) / (completion - 1).
        clock.update(firstContentNanos=send + int(ttft_ms * MS), lastContentNanos=send + int((e2e_ms - 1) * MS), doneNanos=send + int(e2e_ms * MS))
        r.update(disposition="completed", httpStatus=200, streamTerminated=True, engineInputTokens=prompt,
                 engineOutputTokens=completion, finishReason=finish)
    elif outcome == "timeout":
        r.update(disposition="timeout", httpStatus=200, errorKind="timeout")
    elif outcome == "429":
        r.update(disposition="rejected", httpStatus=429, errorKind="rejected")
    elif outcome == "transport":
        r.update(disposition="transport", httpStatus=0, errorKind="transport")
    if usage is not None:
        r["engineUsageReported"] = usage if outcome == "done" else False
    r["clock"] = clock
    return r


S2_CYCLE = [("baseline", 2, 0, 150_000, 286), ("saturation", 8, 150_000, 300_000, 1220),
            ("overload", 12, 300_000, 390_000, 1083), ("recovery", 2, 390_000, 630_000, 477)]


def lag_cycle(path, lagged=(), lag_ns=101_000_000, outcome=lambda i: "done", unsent=(), counts=None, with_pilot=True):
    """A cycle with S2's segment sizes and evenly spaced arrivals, and a dispatch lag of lag_ns on the rows in lagged.

    lagged, unsent and outcome take a (segment name, position within the segment) pair, so a test says which rows of which stage.
    counts replaces S2's per-stage row counts.
    with_pilot writes the pilot beside it, because a session with no rung recorded is X2.
    """
    if with_pilot:
        pilot(os.path.dirname(path))
    rows, spans = [], []
    for k, (name, rate, a, b, n) in enumerate(S2_CYCLE):
        n = counts[k] if counts else n
        spans.append((name, rate, a, b))
        for j in range(n):
            off = a + (b - a) * j // n
            key = (name, j)
            o = "unsent" if key in unsent else outcome(key)
            rows.append(row(len(rows), name, off, outcome=o, lag_ns=lag_ns if key in lagged else None))
    write_stage(path, spans, rows)
    return rows


def pilot(out):
    """Two rungs that saturate at 3 req/s: the 4 req/s rung loses 2% of its requests."""
    rung(f"{out}/pilot/rung-01", 3, seed=11)
    rung(f"{out}/pilot/rung-02", 4, seed=12, outcome=lambda i, off: "timeout" if i % 50 == 0 else "done")


def results_dir(out, cycle_kw=None, probes=None):
    """A whole session's results directory as run.sh leaves it: pilot rungs with their stored verdicts and plan, a cycle and a restart.

    The pilot saturates at 3 req/s (the 4 req/s rung loses 2% of its requests), so the plan is R_low 1.5, R_sat 3, R_over 4.5,
    and the cycle is run at those rates.
    """
    pilot(out)
    cycle(f"{out}/cycle", **dict({"baseline_rate": 1.5, "sat": 3, "over": 4.5}, **(cycle_kw or {})))
    if probes is None:
        probes = [{"sentMs": 900.0, "returnedMs": 901.0, "httpStatus": 0, "errorKind": "transport", "streamTerminated": False,
                   "promptTokens": 0, "completionTokens": 0, "ok": False},
                  {"sentMs": 30_000.0, "returnedMs": 30_400.0, "endMs": 30_400.0, "httpStatus": 200, "streamTerminated": True,
                   "promptTokens": 512, "completionTokens": 16, "finishReason": "length", "ok": True}]
    with open(f"{out}/restart-1.json", "w") as f:
        json.dump({"contract": "fixture", "index": 1, "probes": probes, "windowMs": 30_400.0, "outcome": "serving"}, f)


def write_stage(path, segments, rows, reconciled=True, output_tokens=128, planned_override=None):
    """Writes meta.json and raw.jsonl; segments are (name, rate, start_ms, end_ms)."""
    os.makedirs(path)
    segs = []
    for name, rate, a, b in segments:
        segs.append({"name": name, "rateRps": rate, "durationS": (b - a) / 1000, "startMs": a, "endMs": b,
                     "planned": sum(1 for r in rows if r["tenant"] == name)})
    # The fields capacityrun stage writes from the contract: its id, the stage's seed and the request timeout.
    c = load_contract()
    name = os.path.basename(path.rstrip("/"))
    seed = {"warmup": c["warmup"]["seed"], "cycle": c["cycle"]["seed"]}.get(name)
    if name.startswith("rung-") and name[5:].isdigit():
        seed = c["pilot"]["rung_seeds"][int(name[5:]) - 1]
    meta = {"contract": c["contract"], "seed": seed, "timeoutS": c["workload"]["request_timeout_s"], "segments": segs,
            "rows": planned_override if planned_override is not None else len(rows), "outputTokens": output_tokens, "reconciled": reconciled}
    if not reconciled:
        meta["unreconciled"] = "1 request(s) scheduled but not recorded (7)"
    with open(os.path.join(path, "meta.json"), "w") as f:
        json.dump(meta, f)
    with open(os.path.join(path, "raw.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    # The trace capacityrun replayed, in its own shape, so the analysis can check the rows against it.
    with open(os.path.join(path, "trace.jsonl"), "w") as f:
        for r in sorted(rows, key=lambda r: r["index"]):
            f.write(json.dumps({"index": r["index"], "offsetMs": r["scheduledOffsetMs"], "tenant": r["tenant"], "maxOutputTokens": output_tokens}) + "\n")


def arrivals(rate, start_ms, end_ms, rng):
    t, out = float(start_ms), []
    while True:
        t += rng.expovariate(rate) * 1000
        if t >= end_ms:
            return out
        out.append(int(t))


def rung(path, rate, ttft=lambda i, off: 60.0, outcome=lambda i, off: "done", seed=1, rung_s=60, lag=lambda i: 0.5):
    rng = random.Random(seed)
    offs = arrivals(rate, 0, rung_s * 1000, rng)
    rows = [row(i, "rung", o, ttft_ms=ttft(i, o), outcome=outcome(i, o), lag_ms=lag(i)) for i, o in enumerate(offs)]
    write_stage(path, [("rung", rate, 0, rung_s * 1000)], rows)
    return rows


def cycle(path, recover_after_s=40.0, baseline_rate=2.5, sat=10, over=15, seed=3, tokens=lambda i: (512, 128), fail_every=0, baseline_outcome="done"):
    """A cycle whose recovery-stage TTFT stays high until recover_after_s after the overload ends."""
    rng = random.Random(seed)
    spans = [("baseline", baseline_rate, 0, 150_000), ("saturation", sat, 150_000, 300_000),
             ("overload", over, 300_000, 390_000), ("recovery", baseline_rate, 390_000, 630_000)]
    rows = []
    for name, rate, a, b in spans:
        for off in arrivals(rate, a, b, rng):
            ttft = 60.0 + rng.random() * 20
            if name == "overload":
                ttft = 3000.0
            if name == "recovery" and off < 390_000 + recover_after_s * 1000:
                ttft = 2000.0
            p, c = tokens(len(rows))
            # A failed request in every recovery window, with fast TTFT on the rest, is not recovery.
            failed = name == "recovery" and fail_every and len(rows) % fail_every == 0
            outcome = "timeout" if failed else (baseline_outcome if name == "baseline" else "done")
            rows.append(row(len(rows), name, off, ttft_ms=ttft, prompt=p, completion=c, outcome=outcome))
    write_stage(path, spans, rows)
    return rows


def build(out):
    """Every fixture, with the analysis command and the exit status it must give."""
    m = []

    def add(name, cmd, want, why, want_text=None):
        m.append({"name": name, "cmd": cmd, "want_exit": want, "why": why, "want_text": want_text})

    rung(f"{out}/stable/rung-01", 5)
    add("stable", "rung", 0, "every rule holds")
    rung(f"{out}/s1-completion/rung-01", 5, outcome=lambda i, off: "timeout" if i % 50 == 0 else "done")
    add("s1-completion", "rung", 10, "saturation rule S1: 2% of sent requests timed out")
    rung(f"{out}/s2-p99/rung-01", 5, ttft=lambda i, off: 2500.0 if i % 40 == 0 else 60.0)
    add("s2-p99", "rung", 10, "saturation rule S2: p99 TTFT above 2,000 ms")
    rung(f"{out}/s3-growth/rung-01", 5, ttft=lambda i, off: 20.0 + max(off - 26_700, 0) / 30)
    add("s3-growth", "rung", 10, "saturation rule S3: TTFT grows across the window while p99 stays under 2,000 ms")
    rung(f"{out}/few-samples/rung-01", 1.5)
    add("few-samples", "rung", 10, "too few samples: fewer than 100 completed, so no p99 and no stability")
    rung(f"{out}/ledger-missing-row/rung-01", 5)
    path = f"{out}/ledger-missing-row/rung-01/raw.jsonl"
    with open(path) as f:
        lines = f.readlines()
    with open(path, "w") as f:
        f.writelines(lines[:7] + lines[8:])
    add("ledger-missing-row", "rung", 2, "ledger mismatch: a planned row is missing from the recording")
    rows = rung(f"{out}/ledger-unreconciled/rung-01", 5)
    os.remove(f"{out}/ledger-unreconciled/rung-01/meta.json")
    os.remove(f"{out}/ledger-unreconciled/rung-01/raw.jsonl")
    os.remove(f"{out}/ledger-unreconciled/rung-01/trace.jsonl")
    os.rmdir(f"{out}/ledger-unreconciled/rung-01")
    write_stage(f"{out}/ledger-unreconciled/rung-01", [("rung", 5, 0, 60_000)], rows, reconciled=False)
    add("ledger-unreconciled", "rung", 2, "ledger mismatch: the replay's own reconciliation failed")
    write_stage(f"{out}/ledger-planned/rung-01", [("rung", 5, 0, 60_000)], rows, planned_override=len(rows) + 3)
    add("ledger-planned", "rung", 2, "ledger mismatch: the trace planned more rows than were recorded")

    rung(f"{out}/lagged/pilot/rung-01", 3, lag=lambda i: 150.0 if i % 25 == 0 else 0.5)
    add("lagged", "report", 3, "exclusion X5: 4% of sent requests left more than 100 ms late")
    rung(f"{out}/on-time/pilot/rung-01", 3, lag=lambda i: 150.0 if i == 3 else 0.5)
    add("on-time", "report", 0, "exclusion X5 not met: one late request of about 180 is under 1%")
    cycle(f"{out}/recovers/cycle", recover_after_s=40)
    add("recovers", "cycle", 0, "recovery at 40 s")
    cycle(f"{out}/never-recovers/cycle", recover_after_s=10_000)
    add("never-recovers", "cycle", 10, "recovery rule: never three recovered windows inside 180 s")
    cycle(f"{out}/recovers-late/cycle", recover_after_s=185)
    add("recovers-late", "cycle", 10, "recovery rule: recovery would start at 200 s, past the last countable window")
    cycle(f"{out}/recovery-with-failures/cycle", recover_after_s=0, fail_every=12)
    add("recovery-with-failures", "cycle", 10, "recovery rule: fast windows that still lose requests are not recovered")
    cycle(f"{out}/baseline-empty/cycle", baseline_outcome="timeout")
    add("baseline-empty", "cycle", 2, "too few samples: a baseline with no completed request is no recovery reference")
    # The pilot is there so that X2 cannot give the exit status this fixture is about.
    pilot(f"{out}/token-contract")
    cycle(f"{out}/token-contract/cycle", tokens=lambda i: (512, 127) if i == 30 else (512, 128))
    add("token-contract", "report", 3, "exclusion X3: a [DONE] stream with 127 completion tokens", "X3 cycle: 1 [DONE] stream(s) broke the token contract (rows [30])")
    return m


if __name__ == "__main__":
    out = sys.argv[1]
    manifest = build(out)
    with open(os.path.join(out, "manifest.json"), "w") as f:
        json.dump(manifest, f, indent=2)
    print(json.dumps(manifest, indent=2))
