"""The A10G capacity study's analysis: every rule of experiments/a10g-capacity/CONTRACT.md, on the raw rows.

Commands (each reads the contract the kit ships, never a copy of its numbers):

    analysis.py rung CONTRACT STAGE_DIR           one pilot rung's stability verdict; exit 0 stable, 10 unstable
    analysis.py plan CONTRACT PILOT_DIR           the saturation rule over the rung verdicts; writes cycle-plan.json
    analysis.py cycle CONTRACT STAGE_DIR          the recovery rule on one cycle; exit 0 recovered, 10 not recovered
    analysis.py report CONTRACT RESULTS_DIR       the session's ledgers, quantiles, recovery, restarts and exclusion rules
    analysis.py rescore CONTRACT RESULTS_DIR OUT_DIR [DEPLOYED_ANALYSIS]
                                                  the same report rebuilt from raw into OUT_DIR, with this scorer's version
                                                  and the hash of every input; RESULTS_DIR is only read

Any input the rules cannot be applied to is refused with exit 2 and a reason, rather than scored.
It uses only the standard library, because it runs on the instance under the session's bare Python.
"""

import hashlib
import importlib.util
import json
import math
import os
import sys

EXIT_STABLE, EXIT_UNSTABLE, EXIT_REFUSED = 0, 10, 2

# Scorer 1 is the analysis.py the v1 sessions ran.
# Scorer 2 corrects how it applied v1's rules (X5 per stage, the contract's own lengths, the usage flag, missing clocks) and adds no rule, so the contract id stays v1.
SCORER_VERSION = "a10g-capacity-673-v1/scorer-3"


class Refused(Exception):
    """The evidence does not support applying a rule; the message says why."""


class NotScorable(Refused):
    """A sent row lacks an instant a rule needs, so the rule has no answer for it, neither a pass nor a breach."""


def load_contract(path):
    with open(path) as f:
        return json.load(f)


# ---------------------------------------------------------------- rows and the ledger


def read_stage(stage_dir):
    """Reads one stage's meta and rows, and refuses a recording that does not account for its trace."""
    for n in ("meta.json", "raw.jsonl"):
        if not os.path.isfile(os.path.join(stage_dir, n)):
            raise Refused(f"{stage_dir}: no {n}")
    with open(os.path.join(stage_dir, "meta.json")) as f:
        meta = json.load(f)
    rows = []
    with open(os.path.join(stage_dir, "raw.jsonl")) as f:
        for line in f:
            if line.strip():
                rows.append(json.loads(line))
    if meta.get("reconciled") is not True:
        raise Refused(f"{stage_dir}: the replay did not reconcile its recording: {meta.get('unreconciled', 'no verdict recorded')}")
    planned = sum(s["planned"] for s in meta["segments"])
    indices = sorted(r["index"] for r in rows)
    if planned != meta["rows"] or indices != list(range(planned)):
        raise Refused(f"{stage_dir}: {len(rows)} rows with indices that are not 0..{planned - 1}; the trace planned {planned}")
    for s in meta["segments"]:
        got = sum(1 for r in rows if r["tenant"] == s["name"])
        if got != s["planned"]:
            raise Refused(f"{stage_dir}: segment {s['name']} planned {s['planned']} and recorded {got}")
        for r in rows:
            if r["tenant"] == s["name"] and not (s["startMs"] <= r["scheduledOffsetMs"] < s["endMs"]):
                raise Refused(f"{stage_dir}: row {r['index']} lies outside its segment {s['name']}")
    # meta.reconciled is the replay's own verdict, so the rows are also held to the trace they replayed, row by row.
    # capacityrun writes the trace beside every recording, so a stage without one cannot be reconciled.
    trace_path = os.path.join(stage_dir, "trace.jsonl")
    if not os.path.exists(trace_path):
        raise Refused(f"{stage_dir}: no trace.jsonl to hold the rows to")
    with open(trace_path) as f:
        listed = [json.loads(line) for line in f if line.strip()]
    trace = {t["index"]: t for t in listed}
    # A dictionary keeps one row per index, so a repeated trace row is counted before it can disappear.
    if len(listed) != len(trace) or sorted(trace) != indices:
        raise Refused(f"{stage_dir}: the trace has {len(trace)} rows and the recording {len(rows)}")
    for r in rows:
        t = trace[r["index"]]
        if (t.get("tenant"), t.get("offsetMs")) != (r["tenant"], r["scheduledOffsetMs"]):
            raise Refused(f"{stage_dir}: row {r['index']} is {r['tenant']} at {r['scheduledOffsetMs']} ms and its trace row {t.get('tenant')} at {t.get('offsetMs')} ms")
        # The lag is measured from the trace's instant, so a recorded intended instant that moved with its send would hide it.
        intended = nanos(r, "intendedNanos")
        if is_instant(intended) and intended != t["offsetMs"] * 1_000_000:
            raise Refused(f"{stage_dir}: row {r['index']} records its intended instant at {intended} ns and its trace at {t['offsetMs']} ms")
    return meta, rows


def output_tokens(contract):
    """The output length every stage's rows are held to: the contract's workload, never what a recording declares."""
    return contract["workload"]["output_tokens"]


def stage_seed(d, contract):
    """The seed the contract fixes for a stage: warm-up, rung k (counted from 1) or the cycle."""
    if d == "warmup":
        return contract["warmup"]["seed"]
    if d == "cycle":
        return contract["cycle"]["seed"]
    name = d.rsplit("/", 1)[-1]
    if name.startswith("rung-") and name[5:].isdigit() and 1 <= int(name[5:]) <= len(contract["pilot"]["rung_seeds"]):
        return contract["pilot"]["rung_seeds"][int(name[5:]) - 1]
    return None


def declared_mismatch(meta, contract, d=None):
    """Where a stage's meta declares something other than the contract: the length, the contract id, the timeout, the seed and,
    given the stage's name d, the segments; each is a recording of another workload, so its rows are not scored as this one."""
    out = []
    want = output_tokens(contract)
    if meta.get("outputTokens") != want:
        out.append(f"meta declares outputTokens {meta.get('outputTokens')}, the contract fixes {want}")
    if meta.get("contract") != contract["contract"]:
        out.append(f"meta declares contract {meta.get('contract')}, this is {contract['contract']}")
    if meta.get("timeoutS") != contract["workload"]["request_timeout_s"]:
        out.append(f"meta declares timeoutS {meta.get('timeoutS')}, the contract fixes {contract['workload']['request_timeout_s']}")
    if d is not None:
        seed = stage_seed(d, contract)
        if meta.get("seed") != seed:
            out.append(f"meta declares seed {meta.get('seed')}, the contract fixes {seed}")
        out += declared_shape(d, meta, contract)
    return out


def stage_name(stage_dir):
    """The report's name for a stage directory: warmup, cycle or pilot/rung-NN."""
    name = os.path.basename(os.path.normpath(stage_dir))
    return f"pilot/{name}" if name.startswith("rung-") else name


def declared_shape(d, meta, contract):
    """Where a stage's segments are not the contract's: names in order, contiguous from 0, each the contract's length.

    Rates are checked elsewhere (the ladder by the saturation rule, the cycle against the rebuilt plan), because they follow from the pilot.
    """
    if d == "warmup":
        want = [("warmup", contract["warmup"]["duration_s"])]
    elif d.startswith("pilot/rung-"):
        want = [("rung", contract["pilot"]["rung_s"])]
    elif d == "cycle":
        c = contract["cycle"]
        want = [(n, c[f"{n}_s"]) for n in ("baseline", "saturation", "overload", "recovery")]
    else:
        return []
    got, at, out = meta["segments"], 0, []
    if [s["name"] for s in got] != [n for n, _ in want]:
        return [f"segments {[s['name'] for s in got]}, the contract's are {[n for n, _ in want]}"]
    for s, (n, length_s) in zip(got, want):
        if s["startMs"] != at or s["endMs"] - s["startMs"] != length_s * 1000:
            out.append(f"{n} spans {s['startMs']} to {s['endMs']} ms, the contract's is {at} to {at + length_s * 1000} ms")
        at = s["endMs"]
    return out


def contract_ok(row, contract, output_tokens):
    """The token contract on a stream that ended with [DONE]."""
    return (
        # An explicit false means the engine sent no usage chunk, so the counts beside it are not the engine's.
        # A missing key is a row older than the flag, which ledger() counts as unknown rather than reading as false.
        row.get("engineUsageReported") is not False
        and row.get("engineInputTokens") == contract["workload"]["input_tokens"]
        and row.get("engineOutputTokens") == output_tokens
        and row.get("finishReason") == "length"
    )


def breaks_token_contract(row, contract, output_tokens):
    """X3: a completed-looking row (200, [DONE], no error) whose counts, usage or finish reason break the token contract.

    It is judged apart from the timeout, so a late [DONE] counts as failed in the ledger and still shows its contract break.
    """
    return (
        row.get("disposition") == "completed"
        and row.get("httpStatus") == 200
        and bool(row.get("streamTerminated"))
        and not row.get("streamError")
        and not row.get("errorKind")
        and not contract_ok(row, contract, output_tokens)
    )


def classify(row, contract, output_tokens):
    """Returns (outcome, http axis, stream axis) for one row; outcome is unsent, completed, rejected or failed."""
    d = row.get("disposition", "")
    if not d:
        raise Refused(f"row {row['index']} has no disposition, so it cannot be placed in the ledger")
    if d == "unsent":
        return "unsent", "none", "not-sent"
    status = row.get("httpStatus", 0)
    kind = row.get("errorKind", "")
    if status == 200:
        http = "200"
        s, done = nanos(row, "sendNanos"), nanos(row, "doneNanos")
        # The contract counts a [DONE] only within the request timeout, measured from the send.
        late = is_instant(s) and is_instant(done) and done - s > contract["workload"]["request_timeout_s"] * 1_000_000_000
        if d == "completed" and row.get("streamTerminated") and not row.get("streamError") and not row.get("errorKind") and not late:
            stream = "done" if contract_ok(row, contract, output_tokens) else "contract"
        elif late:
            stream = "timeout"
        elif kind == "timeout":
            stream = "timeout"
        elif row.get("streamError"):
            stream = "error"
        elif kind == "cancelled":
            stream = "transport"
        else:
            stream = "truncated"
    elif status == 0:
        http = "none"
        stream = "timeout" if kind == "timeout" else "transport"
    else:
        http = str(status)
        stream = "not-read"
    if http == "200" and stream == "done":
        return "completed", http, stream
    if http not in ("200", "none"):
        return "rejected", http, stream
    return "failed", http, stream


def ledger(rows, contract, output_tokens):
    """The outcome ledger with its two identities checked, and the HTTP-by-stream cross table."""
    led = {"planned": len(rows), "unsent": 0, "sent": 0, "completed": 0, "rejected": 0, "failed": 0, "usage_unknown": 0, "cross": {}}
    for r in rows:
        outcome, http, stream = classify(r, contract, output_tokens)
        if outcome == "unsent":
            led["unsent"] += 1
            continue
        led["sent"] += 1
        led[outcome] += 1
        if outcome == "completed" and "engineUsageReported" not in r:
            led["usage_unknown"] += 1
        key = f"{http}/{stream}"
        led["cross"][key] = led["cross"].get(key, 0) + 1
    if led["planned"] != led["unsent"] + led["sent"]:
        raise Refused(f"planned {led['planned']} != unsent {led['unsent']} + sent {led['sent']}")
    if led["sent"] != led["completed"] + led["rejected"] + led["failed"]:
        raise Refused(f"sent {led['sent']} != completed + rejected + failed")
    return led


def nanos(row, field):
    c = row.get("clock")
    return c.get(field) if isinstance(c, dict) else None


def ttft_ms(row):
    s, f = nanos(row, "sendNanos"), nanos(row, "firstContentNanos")
    return None if s is None or f is None else (f - s) / 1e6


def tpot_ms(row):
    """(last content - first content) / (completion tokens - 1); None when there is no gap to divide."""
    f, l = nanos(row, "firstContentNanos"), nanos(row, "lastContentNanos")
    n = row.get("engineOutputTokens") or 0
    return None if f is None or l is None or n < 2 else (l - f) / 1e6 / (n - 1)


def e2e_ms(row):
    s, d = nanos(row, "sendNanos"), nanos(row, "doneNanos")
    return None if s is None or d is None else (d - s) / 1e6


def lag_ms(row):
    s, i = nanos(row, "sendNanos"), nanos(row, "intendedNanos")
    return None if s is None or i is None else (s - i) / 1e6


def is_instant(v):
    return isinstance(v, int) and not isinstance(v, bool)


LAG_PROBLEMS = ("no clock", "no clock.intendedNanos", "no clock.sendNanos", "no clock.sendNanos in order: the send precedes the intended instant")


def clock_problems(rows, contract):
    """Each sent row that lacks an instant a rule reads, as (row index, what is missing).

    Every sent row needs its intended and send instants for X5, and a completed one its first content and [DONE] for TTFT and E2E.
    An unsent row has no send instant by definition, and a send equal to its intended instant is a real lag of 0.
    """
    out = []
    for r in rows:
        if r.get("disposition") == "unsent":
            continue
        c = r.get("clock")
        if not isinstance(c, dict):
            out.append((r["index"], "no clock"))
            continue
        need = ["intendedNanos", "sendNanos"]
        if classify(r, contract, output_tokens(contract))[0] == "completed":
            need += ["firstContentNanos", "doneNanos"]
        absent = [field for field in need if not is_instant(c.get(field))]
        out += [(r["index"], f"no clock.{field}") for field in absent]
        if absent:
            continue
        # The instants are one monotonic clock, so a first content before its send, or a send before its intended instant, is not an observation.
        if c["sendNanos"] < c["intendedNanos"]:
            out.append((r["index"], "no clock.sendNanos in order: the send precedes the intended instant"))
        if "firstContentNanos" in need:
            order = [c["sendNanos"], c["firstContentNanos"]] + ([c["lastContentNanos"]] if is_instant(c.get("lastContentNanos")) else []) + [c["doneNanos"]]
            if order != sorted(order):
                out.append((r["index"], "clock out of order: send, first content, last content and [DONE] are not ascending"))
    return out


def scorable_stage(stage_dir, contract):
    """read_stage, then the two checks every command shares: the declared length, and every instant the rules read."""
    meta, rows = read_stage(stage_dir)
    bad = declared_mismatch(meta, contract, stage_name(stage_dir))
    if bad:
        raise Refused(f"{stage_dir}: {'; '.join(bad)}")
    missing = clock_problems(rows, contract)
    if missing:
        listed = "; ".join(f"row {i} {what}" for i, what in missing[:5])
        raise NotScorable(f"{stage_dir}: {len(missing)} sent row(s) cannot be scored: {listed}")
    return meta, rows


def quantile(values, q):
    """Nearest rank: the smallest value with at least q of the population at or below it."""
    if not values:
        return None
    v = sorted(values)
    return v[max(math.ceil(q * len(v)) - 1, 0)]


def quantiles(values, min_p99):
    """p99 first, then p90 and p50, each with the count; a p99 under the minimum is refused, not printed."""
    n = len(values)
    return {
        "n": n,
        "p99": quantile(values, 0.99) if n >= min_p99 else None,
        "p90": quantile(values, 0.90),
        "p50": quantile(values, 0.50),
    }


def fmt_q(name, q):
    p99 = f"{q['p99']:.1f}" if q["p99"] is not None else f"insufficient (n={q['n']})"
    p90 = f"{q['p90']:.1f}" if q["p90"] is not None else "-"
    p50 = f"{q['p50']:.1f}" if q["p50"] is not None else "-"
    return f"{name}: p99 {p99} ms, p90 {p90} ms, p50 {p50} ms, n={q['n']}"


def completed_rows(rows, contract, output_tokens):
    return [r for r in rows if classify(r, contract, output_tokens)[0] == "completed"]


def window(rows, start_ms, end_ms):
    return [r for r in rows if start_ms <= r["scheduledOffsetMs"] < end_ms]


# ---------------------------------------------------------------- stability, saturation and the cycle plan


def stability(rows, start_ms, end_ms, contract, output_tokens):
    """S1 to S3 over a measured window [start_ms, end_ms), by intended arrival."""
    st = contract["stability"]
    min_p99 = contract["metrics"]["min_samples_p99"]
    w = window(rows, start_ms, end_ms)
    led = ledger(w, contract, output_tokens)
    done = completed_rows(w, contract, output_tokens)
    ttfts = [ttft_ms(r) for r in done]
    q = quantiles(ttfts, min_p99)
    reasons = []
    frac = led["completed"] / led["sent"] if led["sent"] else 0.0
    if frac < st["min_completed_fraction"]:
        reasons.append(f"S1 completed {led['completed']} of {led['sent']} sent ({frac:.4f} < {st['min_completed_fraction']})")
    if q["p99"] is None:
        reasons.append(f"S2 insufficient samples for p99 (n={q['n']} < {min_p99})")
    elif q["p99"] > st["max_p99_ttft_ms"]:
        reasons.append(f"S2 p99 TTFT {q['p99']:.1f} ms > {st['max_p99_ttft_ms']} ms")
    third = (end_ms - start_ms) / 3
    first = [ttft_ms(r) for r in done if r["scheduledOffsetMs"] < start_ms + third]
    last = [ttft_ms(r) for r in done if r["scheduledOffsetMs"] >= end_ms - third]
    if not first or not last:
        reasons.append("S3 a third of the window has no completed request")
        m1 = m3 = None
    else:
        m1, m3 = quantile(first, 0.5), quantile(last, 0.5)
        if m3 > st["trend_ratio"] * m1 + st["trend_slack_ms"]:
            reasons.append(f"S3 last-third median TTFT {m3:.1f} ms > {st['trend_ratio']} x {m1:.1f} + {st['trend_slack_ms']} ms")
    return {
        "stable": not reasons,
        "reasons": reasons,
        "ledger": led,
        "completed_fraction": frac,
        "ttft": q,
        "first_third_median_ms": m1,
        "last_third_median_ms": m3,
    }


def rung_verdict(contract, stage_dir):
    meta, rows = scorable_stage(stage_dir, contract)
    if len(meta["segments"]) != 1:
        raise Refused(f"{stage_dir}: a pilot rung has one segment, this has {len(meta['segments'])}")
    seg = meta["segments"][0]
    start = seg["startMs"] + contract["pilot"]["rung_warmup_s"] * 1000
    v = stability(rows, start, seg["endMs"], contract, output_tokens(contract))
    v["rate_rps"] = seg["rateRps"]
    name = os.path.basename(stage_dir.rstrip("/"))
    if not name.startswith("rung-") or not name[5:].isdigit():
        raise Refused(f"{stage_dir}: a pilot rung's directory is rung-NN")
    v["rung"] = int(name[5:])
    return v


def saturation(verdicts, contract):
    """The saturation rule over the rung verdicts in ladder order, which must be a prefix of the contract's ladder."""
    ladder = contract["pilot"]["rungs_rps"]
    rates = [v["rate_rps"] for v in verdicts]
    if not rates or rates != ladder[: len(rates)]:
        raise Refused(f"the pilot's rungs {rates} are not a prefix of the contract's ladder {ladder}")
    for v in verdicts[:-1]:
        if not v["stable"]:
            raise Refused("the pilot continued past an unstable rung")
    last = verdicts[-1]
    if not last["stable"]:
        if len(verdicts) == 1:
            return {"status": "saturation below the ladder", "r_sat": None, "first_unstable": last["rate_rps"]}
        return {"status": "saturated", "r_sat": verdicts[-2]["rate_rps"], "first_unstable": last["rate_rps"]}
    if len(verdicts) == len(ladder):
        return {"status": f"saturation at or above {ladder[-1]} req/s", "r_sat": ladder[-1], "first_unstable": None}
    return {"status": "pilot budget exhausted", "r_sat": last["rate_rps"], "first_unstable": None}


def cycle_plan(sat, contract):
    """The cycle's rates and segments from R_sat, or the reason no cycle runs."""
    c = contract["cycle"]
    if sat["r_sat"] is None:
        return {"run": False, "reason": sat["status"], **sat}
    r_sat = sat["r_sat"]
    r_low = max(c["low_fraction_of_sat"] * r_sat, c["low_min_rps"])
    if r_low > c["low_max_fraction_of_sat"] * r_sat:
        return {"run": False, "reason": f"R_low {r_low:g} exceeds {c['low_max_fraction_of_sat']} x R_sat {r_sat:g}", **sat}
    r_over = c["overload_factor"] * r_sat
    segs = [
        ("baseline", r_low, c["baseline_s"]),
        ("saturation", r_sat, c["saturation_s"]),
        ("overload", r_over, c["overload_s"]),
        ("recovery", r_low, c["recovery_s"]),
    ]
    return {
        "run": True,
        "r_low": r_low,
        "r_sat": r_sat,
        "r_over": r_over,
        "overload_is_overload": sat["status"] == "saturated",
        "segments": ",".join(f"{n}:{r:g}:{d:g}" for n, r, d in segs),
        **{k: v for k, v in sat.items() if k != "r_sat"},
    }


def plan_command(contract, pilot_dir):
    names = sorted(d for d in os.listdir(pilot_dir) if d.startswith("rung-") and d.endswith(".verdict.json"))
    verdicts = []
    for n in names:
        with open(os.path.join(pilot_dir, n)) as f:
            verdicts.append(json.load(f))
    verdicts.sort(key=lambda v: v["rung"])
    return cycle_plan(saturation(verdicts, contract), contract)


# ---------------------------------------------------------------- the cycle's stages and the recovery rule


def stage_summary(rows, seg, measured_start, contract, output_tokens):
    min_p99 = contract["metrics"]["min_samples_p99"]
    w = window(rows, measured_start, seg["endMs"])
    led = ledger(w, contract, output_tokens)
    done = completed_rows(w, contract, output_tokens)
    seconds = (seg["endMs"] - measured_start) / 1000
    return {
        "segment": seg["name"],
        "rate_rps": seg["rateRps"],
        "measured_from_ms": measured_start,
        "ledger": led,
        "completed_fraction": led["completed"] / led["sent"] if led["sent"] else None,
        "ttft": quantiles([ttft_ms(r) for r in done], min_p99),
        "e2e": quantiles([e2e_ms(r) for r in done], min_p99),
        "tpot": quantiles([t for t in (tpot_ms(r) for r in done) if t is not None], min_p99),
        "completed_rps": len(done) / seconds,
        "output_tokens_per_s": sum(r["engineOutputTokens"] for r in done) / seconds,
    }


def recovery(rows, base, rec_seg, contract, output_tokens):
    """The recovery rule: tumbling windows by intended arrival from the end of overload."""
    rc = contract["recovery"]
    # The rule compares p90s and sets no baseline minimum, so only a baseline with no completed request has no reference.
    if base["ttft"]["p90"] is None:
        raise Refused("the baseline completed no request, so there is no p90 to recover to")
    limit = rc["p90_ratio"] * base["ttft"]["p90"] + rc["p90_slack_ms"]
    w_ms = rc["window_s"] * 1000
    count = int((rec_seg["endMs"] - rec_seg["startMs"]) // w_ms)
    windows = []
    for k in range(count):
        a = rec_seg["startMs"] + k * w_ms
        w = window(rows, a, a + w_ms)
        led = ledger(w, contract, output_tokens)
        done = completed_rows(w, contract, output_tokens)
        p90 = quantile([ttft_ms(r) for r in done], 0.90)
        if led["sent"] < rc["min_window_sent"]:
            state = "insufficient"
        elif led["completed"] == led["sent"] and p90 is not None and p90 <= limit:
            state = "recovered"
        else:
            state = "not recovered"
        windows.append({"start_s": k * rc["window_s"], "sent": led["sent"], "completed": led["completed"], "p90_ttft_ms": p90, "state": state})
    need = rc["consecutive_windows"]
    for k in range(len(windows) - need + 1):
        if all(w["state"] == "recovered" for w in windows[k : k + need]):
            return {"recovered": True, "recovery_s": windows[k]["start_s"], "limit_p90_ms": limit, "windows": windows}
    longest = (len(windows) - need) * rc["window_s"]
    return {"recovered": False, "result": f"not recovered within {longest} s", "limit_p90_ms": limit, "windows": windows}


def read_samples(path):
    out = []
    if os.path.exists(path):
        with open(path) as f:
            for line in f:
                if line.strip():
                    out.append(json.loads(line))
    return out


def engine_peaks(samples, origin_s, seg):
    """Peaks of the 1 s scrapes whose time lies in the segment's wall-clock span."""
    a, b = origin_s + seg["startMs"] / 1000, origin_s + seg["endMs"] / 1000
    inside = [s for s in samples if a <= s["t"] < b]
    peak = {"scrapes": len(inside)}
    for key in ("waiting", "running", "kv"):
        vals = [s[key] for s in inside if s.get(key) is not None]
        peak[key] = max(vals) if vals else "not recorded"
    names = sorted({s["kv_name"] for s in inside if s.get("kv_name")})
    peak["kv_name"] = names[0] if len(names) == 1 else (names or "not recorded")
    return peak


def read_gpu_samples(path):
    """nvidia-smi's CSV, timestamp first, as wall-clock seconds; the instance's clock is UTC."""
    import datetime

    out = []
    if not os.path.exists(path):
        return out
    with open(path) as f:
        for line in f:
            parts = [p.strip() for p in line.split(",")]
            if len(parts) < 4 or parts[0] == "timestamp":
                continue
            try:
                t = datetime.datetime.strptime(parts[0], "%Y/%m/%d %H:%M:%S.%f").replace(tzinfo=datetime.timezone.utc).timestamp()
                out.append({"t": t, "util": float(parts[1].split()[0]), "mem_mib": float(parts[2].split()[0]), "mem_total_mib": float(parts[3].split()[0])})
            except ValueError:
                continue
    return out


def gpu_peaks(samples, origin_s, seg):
    a, b = origin_s + seg["startMs"] / 1000, origin_s + seg["endMs"] / 1000
    inside = [s for s in samples if a <= s["t"] < b]
    if not inside:
        return {"samples": 0, "util_pct": "not recorded", "mem_mib": "not recorded"}
    return {"samples": len(inside), "util_pct": max(s["util"] for s in inside), "mem_mib": max(s["mem_mib"] for s in inside)}


def lag_check(rows, contract):
    """X5 over one stage's sent rows, whose instants clock_problems has already checked; rejected and failed sends count, unsent ones do not."""
    m = contract["metrics"]
    bound_ns = m["max_dispatch_lag_ms"] * 1_000_000
    sent = [r for r in rows if r.get("disposition") != "unsent"]
    # Integer nanoseconds, so exactly 100 ms is on time and one nanosecond more is late, with no float in between.
    lagged = [r for r in sent if r["clock"]["sendNanos"] - r["clock"]["intendedNanos"] > bound_ns]
    frac = len(lagged) / len(sent) if sent else 0.0
    return {"sent": len(sent), "lagged": len(lagged), "fraction": frac, "ok": frac <= m["max_lagged_fraction"]}


def probe_breaks(p, contract):
    """Whether one restart probe broke the token contract, read from the fields it recorded rather than from its stored ok.

    A probe that looks completed (200 and [DONE]), or is stored as ok, broke it when its recorded counts or finish reason say so.
    The probe record keeps no usage flag and no stream error, so those two are unknown here, not passed.
    """
    recorded_ok = (
        p.get("httpStatus") == 200
        and p.get("streamTerminated") is True
        and not p.get("errorKind")
        and p.get("promptTokens") == contract["workload"]["input_tokens"]
        and p.get("completionTokens") == contract["restart"]["probe_output_tokens"]
        and p.get("finishReason") == "length"
    )
    looks_completed = p.get("httpStatus") == 200 and p.get("streamTerminated")
    # X3 is a recorded break of the counts or the finish reason; a stored ok of false over correct fields may be a stream error, which is not X3.
    return bool((looks_completed or p.get("ok")) and not recorded_ok)


def restart_from_probes(probes, contract):
    """The restart's outcome and window from its probes: the end of the first successful probe that ended inside the bound.

    A probe before it must have got no answer, because otherwise nothing shows that the engine went away.
    """
    bound_ms = contract["restart"]["bound_s"] * 1000
    timeout_ms = contract["restart"]["probe_timeout_s"] * 1000
    outage = False
    for p in probes:
        end = p.get("endMs") or 0
        # Each probe has its own timeout, so one that ended later than that after its send was not a success.
        sent = p.get("sentMs")
        in_time = isinstance(sent, (int, float)) and 0 <= sent <= end and end - sent <= timeout_ms
        if p.get("ok") and not probe_breaks(p, contract) and 0 < end < bound_ms and in_time:
            if not outage:
                return "no outage before the first successful probe", None
            return "serving", end / 1000
        # An HTTP status is an answer, so an engine that refuses is still there.
        outage = outage or not p.get("httpStatus")
    return f"not serving within {contract['restart']['bound_s']} s", None


def rebuild_plan(contract, results_dir, rung_dirs):
    """The saturation rule and the cycle plan from the rungs' raw rows, and how they compare with what the session stored and ran."""
    check = {"stored_verdicts_differ": [], "stored_plan_differs": []}
    verdicts = []
    for d in rung_dirs:
        try:
            v = rung_verdict(contract, os.path.join(results_dir, d))
        except Refused as e:
            check["not_rebuilt"] = f"{d}: {e}"
            return None, check
        verdicts.append(v)
        stored = os.path.join(results_dir, f"{d}.verdict.json")
        if os.path.exists(stored):
            with open(stored) as f:
                s = json.load(f)
            # Every field the stored verdict has is compared, numbers included; later scorers only add keys.
            def differs(a, b):
                if isinstance(a, dict) and isinstance(b, dict):
                    return any(k not in b or differs(a[k], b[k]) for k in a)
                return a != b

            if differs(s, json.loads(json.dumps(v))):
                check["stored_verdicts_differ"].append(os.path.basename(d))
        else:
            check["stored_verdicts_differ"].append(os.path.basename(d) + " (no stored verdict)")
    try:
        plan = cycle_plan(saturation(verdicts, contract), contract)
    except Refused as e:
        check["not_rebuilt"] = str(e)
        return None, check
    stored_path = os.path.join(results_dir, "pilot", "cycle-plan.json")
    if os.path.exists(stored_path):
        with open(stored_path) as f:
            stored = json.load(f)
        check["stored_plan_differs"] = sorted(k for k in set(stored) | set(plan) if stored.get(k) != plan.get(k))
    else:
        check["stored_plan_differs"] = ["(no stored plan)"]
    return plan, check


def read_outcome(path):
    """The session's outcome.txt as key=value pairs; it is written off the instance, so only an offline rescore has it."""
    with open(path) as f:
        return dict(line.strip().split("=", 1) for line in f if "=" in line)


def report(contract, results_dir, outcome=None, offline=False):
    """The whole session: each stage's ledger and quantiles, the saturation, overload and recovery, the restarts, and X1 to X5.

    The verdict is excluded when any of X1 to X5 is observed, not scorable when a stage cannot be scored and nothing excludes,
    and included otherwise.
    X1 needs the session's outcome.txt; without it (on the instance, whose results are whole by definition) it is not checked.
    offline is a rescore of returned evidence, where a missing outcome.txt leaves X1 unanswered and so the verdict not scorable.
    """
    rep = {"contract": contract["contract"], "scorer": SCORER_VERSION, "exclusions": [], "not_scorable": [], "declared_mismatches": [], "stages": {}}
    evidence = read_outcome(outcome).get("evidence") if outcome else None
    rep["evidence"] = evidence if outcome else "not checked: no outcome.txt given"
    if outcome and evidence != "returned":
        rep["exclusions"].append(f"X1 the session's evidence is {evidence}, not returned")
    if offline and not outcome:
        rep["not_scorable"].append("no outcome.txt beside the results, so X1 is not checked")
    pilot = os.path.join(results_dir, "pilot")
    rungs = sorted(f"pilot/{d}" for d in os.listdir(pilot) if os.path.isdir(os.path.join(pilot, d))) if os.path.isdir(pilot) else []
    # A stage counts as recorded when any of its files is there, so one that lost its meta.json is refused rather than skipped.
    stage_dirs = [d for d in ["warmup", *rungs, "cycle"] if any(os.path.isfile(os.path.join(results_dir, d, n)) for n in ("meta.json", "raw.jsonl", "trace.jsonl"))]
    samples = read_samples(os.path.join(results_dir, "engine-samples.jsonl"))
    gpu = read_gpu_samples(os.path.join(results_dir, "gpu-samples.csv"))
    out_tokens = output_tokens(contract)
    for d in stage_dirs:
        path = os.path.join(results_dir, d)
        try:
            meta, rows = read_stage(path)
            ledger(rows, contract, out_tokens)
        except Refused as e:
            rep["exclusions"].append(f"X4 {e}")
            continue
        mismatch = declared_mismatch(meta, contract, d)
        rep["declared_mismatches"] += [f"{d}: {m}" for m in mismatch]
        bad = [r["index"] for r in rows if breaks_token_contract(r, contract, out_tokens)]
        if bad:
            rep["exclusions"].append(f"X3 {d}: {len(bad)} [DONE] stream(s) broke the token contract (rows {bad[:5]})")
        missing = clock_problems(rows, contract)
        stage_of = {r["index"]: r["tenant"] for r in rows}
        rep["not_scorable"] += [f"{d}/{stage_of[i]} row {i}: {what}" for i, what in missing]
        # Only a missing intended or send instant leaves X5 without an answer, and only for that row's stage.
        # A missing first content or [DONE] leaves the latency without one, so an observed X5 elsewhere still excludes.
        no_lag = {i for i, what in missing if what in LAG_PROBLEMS}
        lag = {}
        max_frac = contract["metrics"]["max_lagged_fraction"]
        for s in meta["segments"]:
            w = window(rows, s["startMs"], s["endMs"])
            unknown = [r for r in w if r["index"] in no_lag]
            if unknown:
                # The denominator is fixed by the dispositions, so the known rows can still settle X5 either way.
                sent = sum(1 for r in w if r.get("disposition") != "unsent")
                known = lag_check([r for r in w if r["index"] not in no_lag], contract)["lagged"]
                if sent and known / sent > max_frac:
                    lag[s["name"]] = {"sent": sent, "lagged": known, "unknown": len(unknown), "fraction": known / sent, "ok": False}
                    rep["exclusions"].append(
                        f"X5 {d}/{s['name']}: at least {known} of {sent} sent requests left more than {contract['metrics']['max_dispatch_lag_ms']} ms late"
                    )
                elif not sent or (known + len(unknown)) / sent <= max_frac:
                    lag[s["name"]] = {"sent": sent, "lagged": known, "unknown": len(unknown), "fraction": known / sent if sent else 0.0, "ok": True}
                else:
                    lag[s["name"]] = {"not_scorable": len(unknown)}
                continue
            lg = lag_check(w, contract)
            lag[s["name"]] = lg
            if not lg["ok"]:
                rep["exclusions"].append(
                    f"X5 {d}/{s['name']}: {lg['lagged']} of {lg['sent']} sent requests left more than {contract['metrics']['max_dispatch_lag_ms']} ms late"
                )
        if missing:
            rep["stages"][d] = {"lag": lag, "not_scorable": f"{len(missing)} sent row(s) lack an instant the rules read or have them out of order"}
            continue
        # A stage recorded under another declaration keeps its X3 and X5 above, and its latency is not reported as this workload's.
        if mismatch:
            rep["stages"][d] = {"lag": lag, "not_scorable": "its meta declares another workload"}
            continue
        entry = {"lag": lag, "segments": {}}
        origin = next((r["clock"]["originUnixNanos"] / 1e9 for r in rows if r.get("clock")), None)
        cw = contract["cycle"]["stage_warmup_s"] * 1000
        for seg in meta["segments"]:
            if d == "cycle":
                skip = cw if seg["name"] in ("baseline", "saturation") else 0
            elif d.startswith("pilot/rung-"):
                skip = contract["pilot"]["rung_warmup_s"] * 1000
            else:
                skip = seg["endMs"] - seg["startMs"]
            if skip >= seg["endMs"] - seg["startMs"]:
                entry["segments"][seg["name"]] = {"excluded": "warm-up", "ledger": ledger(window(rows, seg["startMs"], seg["endMs"]), contract, out_tokens)}
                continue
            s = stage_summary(rows, seg, seg["startMs"] + skip, contract, out_tokens)
            if origin is not None:
                s["engine"] = engine_peaks(samples, origin, seg)
                s["gpu"] = gpu_peaks(gpu, origin, seg)
            entry["segments"][seg["name"]] = s
        if d == "cycle":
            segs = {s["name"]: s for s in meta["segments"]}
            base = entry["segments"]["baseline"]
            sat_seg = segs["saturation"]
            entry["saturation_held"] = stability(rows, sat_seg["startMs"] + cw, sat_seg["endMs"], contract, out_tokens)
            try:
                entry["recovery"] = recovery(rows, base, segs["recovery"], contract, out_tokens)
            except Refused as e:
                entry["recovery"] = {"refused": str(e)}
            if origin is not None:
                end_over = origin + segs["overload"]["endMs"] / 1000
                zero = [s["t"] for s in samples if s["t"] >= end_over and s.get("waiting") == 0]
                entry["engine_drain_s"] = (min(zero) - end_over) if zero else "waiting never read 0"
        rep["stages"][d] = entry
    rep["restarts"] = []
    for name in sorted(n for n in os.listdir(results_dir) if n.startswith("restart-") and n.endswith(".json")):
        with open(os.path.join(results_dir, name)) as f:
            r = json.load(f)
        probes = r.get("probes", [])
        bad_probe = [i for i, p in enumerate(probes) if probe_breaks(p, contract)]
        if bad_probe:
            rep["exclusions"].append(f"X3 {name}: {len(bad_probe)} probe(s) broke the token contract (probes {bad_probe[:5]})")
        outcome, window_s = restart_from_probes(probes, contract)
        stored = (r.get("outcome"), (r["windowMs"] / 1000) if r.get("windowMs") is not None else None)
        # A record that failed before any probe (a kill or start command, the sampling) keeps its own outcome.
        if not probes and r.get("outcome") not in ("serving", None) and not str(r.get("outcome")).startswith("not serving"):
            outcome, window_s = stored
        elif (outcome, window_s) != stored:
            rep["not_scorable"].append(f"{name}: the record says {stored[0]} at {stored[1]} s and its probes say {outcome} at {window_s} s")
        rep["restarts"].append({"index": r["index"], "outcome": outcome, "window_s": window_s,
                                "probes": len(probes), "probe_usage": "unknown: the probe record has no usage flag"})
    # The plan is rebuilt from the rungs' rows, so a stored verdict or plan is compared with, never read back as, the result.
    rung_dirs = [d for d in rungs if os.path.isfile(os.path.join(results_dir, d, "meta.json"))]
    # X2 is the kit stopping before the pilot's first rung, which a whole results directory with no rung recorded shows.
    # Partial evidence is X1 instead, because the rungs may have run and not come back.
    if not rung_dirs and not (outcome and evidence != "returned"):
        rep["exclusions"].append("X2 no pilot rung was recorded, so the kit stopped before the pilot's first rung")
    plan, check = rebuild_plan(contract, results_dir, rung_dirs) if rung_dirs else (None, {"not_rebuilt": "no pilot rung was recorded"})
    if rung_dirs and plan is None:
        rep["not_scorable"].append(f"the pilot plan cannot be rebuilt from the rungs: {check['not_rebuilt']}")
    status = os.path.join(results_dir, "status.txt")
    if plan is not None and os.path.exists(status):
        with open(status) as f:
            stopped = [line.strip() for line in f if line.startswith("STOPPED the engine did not drain")]
        # A rung whose engine does not drain ends the pilot as not drained, which the rung rows alone would call a budget exhaustion.
        if stopped:
            check["stopped"] = stopped[0]
            plan = dict(plan, status="not drained", overload_is_overload=False)
    if plan is not None:
        rep["plan"] = plan
    cyc = os.path.join(results_dir, "cycle", "meta.json")
    if os.path.exists(cyc):
        with open(cyc) as f:
            run = {s["name"]: s["rateRps"] for s in json.load(f)["segments"]}
        check["cycle_rates_run"] = run
        if plan is not None and plan.get("run"):
            want = {"baseline": plan["r_low"], "saturation": plan["r_sat"], "overload": plan["r_over"], "recovery": plan["r_low"]}
            check["cycle_matches_plan"] = run == want
    rep["plan_check"] = check
    # The saturation stage asks whether the pilot's R_sat held, so a cycle run at other rates answers a different question.
    if "cycle_rates_run" in check and check.get("cycle_matches_plan") is not True:
        rep["not_scorable"].append(f"the cycle ran at {check['cycle_rates_run']}, not at the rates of the rebuilt plan")
        for k in ("saturation_held", "recovery", "engine_drain_s"):
            rep["stages"].get("cycle", {}).pop(k, None)
    if rep["exclusions"]:
        rep["verdict"] = "excluded"
    elif rep["not_scorable"] or rep["declared_mismatches"]:
        rep["verdict"] = "not scorable"
    else:
        rep["verdict"] = "included"
    rep["included_by_x3_x5"] = rep["verdict"] == "included"
    return rep


def render(rep):
    out = [f"contract {rep['contract']}, scorer {rep.get('scorer')}"]
    # When the pilot did not establish saturation the contract forbids the word overload for the stage above R_sat.
    # The stage is also only overload when the cycle ran at the rates the rebuilt plan gives.
    established = rep.get("plan", {}).get("overload_is_overload") and rep.get("plan_check", {}).get("cycle_matches_plan")
    over = "overload" if established else "higher-rate stage (not established as overload)"
    if "plan" in rep:
        p = rep["plan"]
        out.append(f"pilot: {p.get('status')}, R_sat {p.get('r_sat')}, first unstable {p.get('first_unstable')} (rebuilt from raw)")
    pc = rep.get("plan_check", {})
    if pc:
        out.append(
            f"plan check: not rebuilt {pc.get('not_rebuilt', '-')}; stored verdicts differ {pc.get('stored_verdicts_differ', [])}; "
            f"stored plan differs {pc.get('stored_plan_differs', [])}; cycle rates run {pc.get('cycle_rates_run')}, match the plan {pc.get('cycle_matches_plan')}"
        )
    for d, e in rep["stages"].items():
        out.append(f"[{d}] dispatch lag per stage: " + ", ".join(
            f"{n} not scorable ({lg['not_scorable']} row(s))" if "not_scorable" in lg else f"{n} {lg['lagged']} of {lg['sent']}{'' if lg['ok'] else ' (X5)'}"
            for n, lg in e["lag"].items()))
        if "not_scorable" in e:
            out.append(f"  NOT SCORABLE: {e['not_scorable']}, so no latency is reported")
            continue
        for name, s in e["segments"].items():
            if d == "cycle" and name == "overload":
                name = over
            led = s["ledger"]
            out.append(f"  {name}: planned {led['planned']} = unsent {led['unsent']} + sent {led['sent']}; sent = completed {led['completed']} + rejected {led['rejected']} + failed {led['failed']}; http/stream {led['cross']}")
            if led.get("usage_unknown"):
                out.append(f"    usage flag unknown (absent) on {led['usage_unknown']} completed row(s)")
            if "ttft" in s:
                out.append("    " + fmt_q("TTFT", s["ttft"]) + f"; completed fraction {s['completed_fraction']}")
                out.append("    " + fmt_q("E2E", s["e2e"]) + f"; {s['completed_rps']:.2f} completed req/s, {s['output_tokens_per_s']:.1f} output tok/s")
                out.append("    " + fmt_q("TPOT", s["tpot"]))
                if "gpu" in s:
                    out.append(f"    GPU peak of 1 s samples: {s['gpu']}")
                if "engine" in s:
                    out.append(f"    engine peak of 1 s scrapes: {s['engine']}")
        if "saturation_held" in e:
            out.append(f"  saturation held: {e['saturation_held']['stable']} {e['saturation_held']['reasons']}")
            rec = e["recovery"]
            if rec.get("recovered"):
                out.append(f"  recovery: {rec['recovery_s']} s after the {over} ended (p90 limit {rec['limit_p90_ms']:.1f} ms)")
            else:
                out.append(f"  recovery: {rec.get('result', rec.get('refused'))}")
            out.append(f"  engine drain: {e.get('engine_drain_s')}")
    for r in rep["restarts"]:
        out.append(f"restart {r['index']}: {r['outcome']}, window {r['window_s']} s, {r['probes']} probe(s)")
    for m in rep.get("declared_mismatches", []):
        out.append(f"declared mismatch: {m}")
    for n in rep.get("not_scorable", [])[:20]:
        out.append(f"not scorable: {n}")
    x1_checked = rep.get("evidence") in (None, "returned") or not str(rep.get("evidence")).startswith("not checked")
    none = "none under X1 to X5" if x1_checked else "none under X2 to X5 (X1 not checked: no outcome.txt)"
    out.append("exclusions: " + ("; ".join(rep["exclusions"]) if rep["exclusions"] else none))
    out.append(f"verdict: {rep.get('verdict')}")
    return "\n".join(out)


VERDICT_EXIT = {"included": 0, "excluded": 3, "not scorable": EXIT_REFUSED}


def sha256_file(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def input_files(results_dir):
    """Every file report() reads, relative to the results directory, so a rescore names the exact bytes it scored."""
    names = ["engine-samples.jsonl", "gpu-samples.csv", "status.txt"]
    for top, dirs, files in os.walk(results_dir):
        dirs.sort()
        rel = os.path.relpath(top, results_dir)
        for n in sorted(files):
            p = n if rel == "." else f"{rel}/{n}"
            if n in ("meta.json", "raw.jsonl", "trace.jsonl") or (rel == "." and n.startswith("restart-") and n.endswith(".json")):
                names.append(p)
            elif rel == "pilot" and (n.endswith(".verdict.json") or n == "cycle-plan.json"):
                names.append(p)
    return sorted(p for p in set(names) if os.path.isfile(os.path.join(results_dir, p)))


def tree_snapshot(root):
    """Every file under root with its hash, so a check after the rescore also sees a file that appeared, not only one that changed."""
    out = {}
    for top, _, files in os.walk(root):
        for n in files:
            p = os.path.join(top, n)
            out[os.path.relpath(p, root)] = sha256_file(p)
    return out


def rescore(contract_path, results_dir, out_dir, deployed=None):
    """report() rebuilt from raw into out_dir, which must be new or empty and outside the results; the results are only read."""
    res, out = os.path.realpath(results_dir), os.path.realpath(out_dir)
    if os.path.commonpath([res, out]) == res:
        raise Refused(f"{out_dir} is inside the results directory {results_dir}; a rescore writes beside the evidence, never into it")
    if deployed:
        kit = os.path.dirname(os.path.realpath(deployed))
        if os.path.commonpath([kit, out]) == kit:
            raise Refused(f"{out_dir} is inside the deployed kit {kit}; the scorer a session ran is evidence and is never written into")
    if os.path.exists(out) and os.listdir(out):
        raise Refused(f"{out_dir} is not empty; each rescore writes a new directory")
    contract = load_contract(contract_path)
    # run.sh's caller writes the session's outcome two levels above the results (runs/sN/outcome.txt beside runs/sN/run/results).
    outcome = os.path.join(res, "..", "..", "outcome.txt")
    outcome = outcome if os.path.isfile(outcome) else None
    watched = [res] + ([os.path.dirname(os.path.realpath(deployed))] if deployed else [])
    snapshot = {w: tree_snapshot(w) for w in watched}
    inputs = {p: sha256_file(os.path.join(res, p)) for p in input_files(res)}
    originals = {n: sha256_file(os.path.join(res, n)) for n in ("report.json", "report.txt", "report-stdout.txt") if os.path.isfile(os.path.join(res, n))}
    rep = report(contract, res, outcome, offline=True)
    rep["provenance"] = {
        "outcome_sha256": sha256_file(outcome) if outcome else "no outcome.txt beside the results, so X1 is not checked",
        "scorer_version": SCORER_VERSION,
        "scorer_sha256": sha256_file(os.path.abspath(__file__)),
        "contract": contract["contract"],
        "contract_sha256": sha256_file(contract_path),
        "results_dir": results_dir,
        "inputs": inputs,
        "original_reports": originals,
    }
    os.makedirs(out, exist_ok=True)
    if deployed:
        # The scorer the session ran, applied again in memory, shows the original report is reproduced from the same bytes.
        spec = importlib.util.spec_from_file_location("deployed_analysis", deployed)
        old = importlib.util.module_from_spec(spec)
        # Loading it would otherwise write __pycache__ beside the deployed copy, which is evidence; python -I ignores PYTHONDONTWRITEBYTECODE.
        sys.dont_write_bytecode = True
        spec.loader.exec_module(old)
        orig = old.report(old.load_contract(contract_path), res)
        with open(os.path.join(out, "original-reproduced.json"), "w") as f:
            json.dump(orig, f, indent=2)
        with open(os.path.join(out, "original-reproduced.txt"), "w") as f:
            f.write(old.render(orig) + "\n")
        stored = os.path.join(res, "report.json")
        same = None
        if os.path.isfile(stored):
            with open(stored) as f:
                same = json.load(f) == json.loads(json.dumps(orig))
        rep["provenance"]["deployed_scorer"] = {"path": deployed, "sha256": sha256_file(deployed), "reproduces_stored_report_json": same}
    changed = [w for w in watched if tree_snapshot(w) != snapshot[w]]
    if changed:
        raise Refused(f"{changed} changed while the results were rescored")
    rep["provenance"]["inputs_unchanged"] = True
    with open(os.path.join(out, "report.json"), "w") as f:
        json.dump(rep, f, indent=2)
    with open(os.path.join(out, "report.txt"), "w") as f:
        f.write(render(rep) + "\n")
    return rep


def scaled(contract, s):
    """The contract with time compressed by s, for the CPU rehearsal: durations and latency bounds times s, rates over s.

    Request counts per stage and window stay what the GPU run plans, so every sample-count rule is rehearsed at its real size.
    Integers the Go side reads stay integers.
    """
    c = json.loads(json.dumps(contract))
    c["contract"] += f"-rehearsal-x{s:g}"
    t = lambda v: v * s
    whole = lambda v: max(int(round(v * s)), 1)
    c["workload"]["request_timeout_s"] = whole(c["workload"]["request_timeout_s"])
    c["warmup"]["rate_rps"] = round(c["warmup"]["rate_rps"] / s, 6)
    c["warmup"]["duration_s"] = t(c["warmup"]["duration_s"])
    p = c["pilot"]
    p["rungs_rps"] = [round(r / s, 6) for r in p["rungs_rps"]]
    for k in ("rung_s", "rung_warmup_s", "drain_idle_s", "drain_gauge_timeout_s", "budget_s"):
        p[k] = t(p[k])
    st = c["stability"]
    st["max_p99_ttft_ms"] = t(st["max_p99_ttft_ms"])
    st["trend_slack_ms"] = t(st["trend_slack_ms"])
    cy = c["cycle"]
    cy["low_min_rps"] = round(cy["low_min_rps"] / s, 6)
    for k in ("baseline_s", "saturation_s", "overload_s", "recovery_s", "stage_warmup_s"):
        cy[k] = t(cy[k])
    rc = c["recovery"]
    rc["window_s"] = t(rc["window_s"])
    rc["p90_slack_ms"] = t(rc["p90_slack_ms"])
    rs = c["restart"]
    rs["idle_before_s"] = t(rs["idle_before_s"])
    rs["probe_interval_ms"] = whole(rs["probe_interval_ms"])
    rs["probe_timeout_s"] = whole(rs["probe_timeout_s"])
    rs["bound_s"] = whole(rs["bound_s"])
    c["session"]["budget_s"] = t(c["session"]["budget_s"])
    return c


def main(argv):
    if len(argv) < 4:
        print(__doc__, file=sys.stderr)
        return EXIT_REFUSED
    cmd, contract = argv[1], load_contract(argv[2])
    try:
        if cmd == "scale":
            print(json.dumps(scaled(contract, float(argv[3])), indent=2))
            return 0
        if cmd == "rung":
            v = rung_verdict(contract, argv[3])
            print(json.dumps(v, indent=2))
            return EXIT_STABLE if v["stable"] else EXIT_UNSTABLE
        if cmd == "plan":
            # The stored plan is the one the cycle ran, so it is written once and never replaced.
            path = os.path.join(argv[3], "cycle-plan.json")
            if os.path.exists(path):
                raise Refused(f"{path} exists; the plan a cycle ran is not overwritten")
            p = plan_command(contract, argv[3])
            with open(path, "w") as f:
                json.dump(p, f, indent=2)
            print(json.dumps(p, indent=2))
            return 0
        if cmd == "cycle":
            meta, rows = scorable_stage(argv[3], contract)
            segs = {s["name"]: s for s in meta["segments"]}
            if list(segs) != ["baseline", "saturation", "overload", "recovery"]:
                raise Refused(f"{argv[3]}: a cycle's segments are baseline, saturation, overload and recovery, not {list(segs)}")
            cw = contract["cycle"]["stage_warmup_s"] * 1000
            base = stage_summary(rows, segs["baseline"], segs["baseline"]["startMs"] + cw, contract, output_tokens(contract))
            rec = recovery(rows, base, segs["recovery"], contract, output_tokens(contract))
            print(json.dumps(rec, indent=2))
            return EXIT_STABLE if rec["recovered"] else EXIT_UNSTABLE
        if cmd == "report":
            # A session's report is its original evidence; rescoring writes elsewhere with the rescore command.
            for n in ("report.json", "report.txt"):
                if os.path.exists(os.path.join(argv[3], n)):
                    raise Refused(f"{os.path.join(argv[3], n)} exists; use rescore to score these results again into a new directory")
            rep = report(contract, argv[3])
            with open(os.path.join(argv[3], "report.json"), "w") as f:
                json.dump(rep, f, indent=2)
            text = render(rep)
            with open(os.path.join(argv[3], "report.txt"), "w") as f:
                f.write(text + "\n")
            print(text)
            return VERDICT_EXIT[rep["verdict"]]
        if cmd == "rescore":
            if len(argv) < 5:
                raise Refused("rescore needs CONTRACT RESULTS_DIR OUT_DIR [DEPLOYED_ANALYSIS]")
            rep = rescore(argv[2], argv[3], argv[4], argv[5] if len(argv) > 5 else None)
            print(render(rep))
            return VERDICT_EXIT[rep["verdict"]]
    except NotScorable as e:
        print(f"NOT SCORABLE: {e}", file=sys.stderr)
        return EXIT_REFUSED
    except Refused as e:
        print(f"REFUSED: {e}", file=sys.stderr)
        return EXIT_REFUSED
    print(f"unknown command {cmd}", file=sys.stderr)
    return EXIT_REFUSED


if __name__ == "__main__":
    sys.exit(main(sys.argv))
