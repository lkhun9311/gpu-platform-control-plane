"""The sustained capacity cell: which rate one engine holds for 15 minutes, straight at it and through the gateway.

Commands (each reads the contract given, never a copy of its numbers):

    ladder.py next CONTRACT OUT            the next step as one JSON line: a hold, a cycle, or done
    ladder.py hold CONTRACT HOLD_DIR       scores one hold; writes HOLD_DIR/verdict.json
    ladder.py cycle CONTRACT CYCLE_DIR     scores one baseline, overload and recovery cycle; writes CYCLE_DIR/verdict.json
    ladder.py report CONTRACT OUT          every hold and cycle, by path and repetition; writes OUT/report.json
    ladder.py scaled CONTRACT S            the contract with time compressed by S, for a rehearsal on the stub

The rows are capacityrun's, and the ledger, the classification of a row and the recovery rule are the A10G study's
own functions (experiments/a10g-capacity/kit/analysis.py), so a hold here and a rung there are judged alike.
Only the standard library is used, so it runs in the client Pod's bare Python.
"""

import importlib.util
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location(
    "a10g_analysis", os.path.join(HERE, "..", "a10g-capacity", "kit", "analysis.py"))
A = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(A)

Refused = A.Refused


def load(path):
    with open(path) as f:
        return json.load(f)


def dump(obj, path):
    with open(path, "w") as f:
        json.dump(obj, f, indent=1, sort_keys=True)
        f.write("\n")


# ---------------------------------------------------------------- one hold


def hold_seed(c, rep, rate):
    """The same arrivals for both paths at a rung of one repetition, so the paths are compared on one trace."""
    return c["ladder"]["seed_base"] + 100 * (rep - 1) + int(round(rate * 10))


def client_shortfalls(w, c, led):
    """Where the load client, not the server, fell short in window w: arrivals never sent, or too many sent late.

    Either makes the window's goodput a measure of the client, so neither a hold nor an overload can rest on it.
    Returns the reasons and the count of late requests.
    """
    sent = [r for r in w if r.get("disposition") != "unsent"]
    lags = [A.lag_ms(r) for r in sent]
    lagged = sum(1 for x in lags if x is not None and x > c["metrics"]["max_dispatch_lag_ms"])
    reasons = []
    if led["unsent"]:
        reasons.append(f"{led['unsent']} planned arrivals were never sent")
    if sent and lagged > c["metrics"]["max_lagged_fraction"] * len(sent):
        reasons.append(f"{lagged} of {len(sent)} sent requests left more than {c['metrics']['max_dispatch_lag_ms']} ms late")
    return reasons, lagged


def hold_verdict(c, d):
    """Whether one hold held: goodput over the whole measured window and in each sub-window, and no TTFT trend.

    Goodput is completed requests with TTFT within the bound over planned arrivals, so a request never sent, refused,
    failed or slow counts against it, and a hold cannot pass on the requests that happened to finish.
    """
    lad, st = c["ladder"], c["stability"]
    meta, rows = A.read_stage(d)
    if meta.get("contract") != c["contract"]:
        raise Refused(f"{d}: meta declares contract {meta.get('contract')}, this is {c['contract']}")
    if len(meta["segments"]) != 1:
        raise Refused(f"{d}: a hold has one segment, this has {len(meta['segments'])}")
    seg = meta["segments"][0]
    if seg["endMs"] - seg["startMs"] != lad["hold_s"] * 1000:
        raise Refused(f"{d}: the hold lasted {(seg['endMs'] - seg['startMs']) / 1000} s, the contract fixes {lad['hold_s']}")
    missing = A.clock_problems(rows, c)
    if missing:
        raise A.NotScorable(f"{d}: {len(missing)} sent row(s) lack an instant a rule reads")
    out_tokens = A.output_tokens(c)
    start, end = seg["startMs"] + lad["hold_warmup_s"] * 1000, seg["endMs"]
    w = A.window(rows, start, end)
    led = A.ledger(w, c, out_tokens)
    valid, lagged = client_shortfalls(w, c, led)

    def good(rows_):
        done = A.completed_rows(rows_, c, out_tokens)
        return sum(1 for r in done if A.ttft_ms(r) <= st["max_p99_ttft_ms"])

    reasons = []
    gp = good(w) / led["planned"] if led["planned"] else 0.0
    # No gate on the whole window's goodput: the sub-windows partition it, so a whole below the bound has a part below it.
    n = lad["subwindows"]
    span = (end - start) / n
    subs = []
    for k in range(n):
        sw = A.window(rows, start + k * span, start + (k + 1) * span)
        sled = A.ledger(sw, c, out_tokens)
        sgp = good(sw) / sled["planned"] if sled["planned"] else 0.0
        q = A.quantiles([A.ttft_ms(r) for r in A.completed_rows(sw, c, out_tokens)], c["metrics"]["min_samples_p99"])
        subs.append({"k": k, "planned": sled["planned"], "goodput": sgp, "ttft": q})
        if sgp < lad["min_goodput_fraction"]:
            reasons.append(f"goodput {sgp:.4f} in sub-window {k + 1} of {n}")
        if q["p99"] is None or q["p99"] > st["max_p99_ttft_ms"]:
            reasons.append(f"p99 TTFT {q['p99']} ms in sub-window {k + 1} of {n} (n={q['n']})")
    stab = A.stability(rows, start, end, c, out_tokens)
    reasons += [r for r in stab["reasons"] if r.startswith("S3")]
    done = A.completed_rows(w, c, out_tokens)
    secs = (end - start) / 1000
    return {
        "dir": os.path.basename(d.rstrip("/")),
        "rate_rps": seg["rateRps"],
        "seed": meta.get("seed"),
        "target": meta.get("target"),
        "valid": not valid,
        "invalid_reasons": valid,
        "held": not valid and not reasons,
        "reasons": reasons,
        "goodput": gp,
        "ledger": led,
        "lagged": lagged,
        "ttft": A.quantiles([A.ttft_ms(r) for r in done], c["metrics"]["min_samples_p99"]),
        "e2e": A.quantiles([A.e2e_ms(r) for r in done], c["metrics"]["min_samples_p99"]),
        "subwindows": subs,
        "first_third_median_ms": stab["first_third_median_ms"],
        "last_third_median_ms": stab["last_third_median_ms"],
        "offered_rps": led["planned"] / secs,
        "completed_rps": len(done) / secs,
        "output_tokens_per_s": sum(r.get("engineOutputTokens") or 0 for r in done) / secs,
    }


# ---------------------------------------------------------------- the search


def holds_of(out):
    """Every scored hold under OUT/holds, as (rep, path, verdict)."""
    got = []
    base = os.path.join(out, "holds")
    if os.path.isdir(base):
        for name in sorted(os.listdir(base)):
            vp = os.path.join(base, name, "verdict.json")
            if os.path.exists(vp):
                rep, path, _ = name.split("-", 2)
                got.append((int(rep[1:]), path, load(vp)))
    return got


def bracket(tried, grid):
    """(highest rung held, lowest rung that did not), each None when there is none."""
    held = [r for r, h in tried if h]
    failed = [r for r, h in tried if not h]
    return (max(held) if held else None), (min(failed) if failed else None)


def search_next(tried, grid, start, cap=None):
    """The next rung of one path's search, or None when its bracket is closed.

    A hold that did not hold sends the search down the grid and one that held sends it up, so the result is the highest
    rung that held below the lowest that did not, both on the grid; cap bounds the holds of a confirming repetition.
    """
    if cap is not None and len(tried) >= cap:
        return None
    if not tried:
        return start
    h, f = bracket(tried, grid)
    if h is not None and f is not None and f <= h:
        return None  # a lower rung failed after a higher one held: the bracket is not monotone, and the report says so
    up = [r for r in grid if h is not None and r > h]
    down = [r for r in grid if f is not None and r < f]
    if h is None:
        return max(down) if down else None
    if f is None:
        return min(up) if up else None
    return None if f == min(up) else min(up)


def rep_order(c, rep):
    """Repetition 1 runs direct first at each step and repetition 2 the gateway first, so neither path always goes first."""
    paths = list(c["ladder"]["paths"])
    return paths if rep % 2 == 1 else paths[::-1]


def next_step(c, out):
    lad = c["ladder"]
    grid = lad["grid_rps"]
    hs = holds_of(out)
    for rep in range(1, lad["repetitions"] + 1):
        order = rep_order(c, rep)
        pending = []
        for path in order:
            tried = [(v["rate_rps"], v["held"]) for r, p, v in hs if r == rep and p == path]
            if any(not v["valid"] for r, p, v in hs if r == rep and p == path):
                return {"kind": "done", "why": f"an invalid hold in repetition {rep} on {path} stops the cell"}
            if rep == 1:
                nxt = search_next(tried, grid, lad["start_rps"])
            else:
                first = [(v["rate_rps"], v["held"]) for r, p, v in hs if r == 1 and p == path]
                h1, _ = bracket(first, grid)
                nxt = search_next(tried, grid, h1 if h1 is not None else min(grid), cap=lad["rep2_max_holds"])
            if nxt is not None:
                pending.append((len(tried), order.index(path), path, nxt))
        if pending:
            _, _, path, rate = min(pending)
            name = f"r{rep}-{path}-{rate:g}"
            return {"kind": "hold", "rep": rep, "path": path, "rate_rps": rate, "seed": hold_seed(c, rep, rate),
                    "segments": f"hold:{rate:g}:{lad['hold_s']}", "dir": os.path.join("holds", name),
                    "request_id_prefix": name}
        for path in order:
            name = f"r{rep}-{path}"
            if os.path.exists(os.path.join(out, "cycles", name, "verdict.json")):
                continue
            tried = [(v["rate_rps"], v["held"]) for r, p, v in hs if r == rep and p == path]
            h, _ = bracket(tried, grid)
            if h is None:
                continue  # no demonstrated holding rate, so no baseline to overload from
            plan = cycle_plan(c, h)
            return {"kind": "cycle", "rep": rep, "path": path, "sat_rps": h, "seed": c["overload"]["seed_base"] + rep,
                    "segments": plan["segments"], "dir": os.path.join("cycles", name), "request_id_prefix": name}
    return {"kind": "done", "why": "every search closed and every cycle with a holding rate ran"}


def cycle_plan(c, sat):
    o = c["overload"]
    low = max(o["baseline_fraction"] * sat, o["baseline_min_rps"])
    if low > 0.5 * sat:
        raise Refused(f"a baseline of {low} req/s is over half the holding rate {sat}")
    over = o["factor"] * sat
    return {"low_rps": low, "over_rps": over,
            "segments": f"baseline:{low:g}:{o['baseline_s']},overload:{over:g}:{o['overload_s']},recovery:{low:g}:{o['recovery_s']}"}


# ---------------------------------------------------------------- one cycle


def read_samples(d):
    """The engine's queue as the driver's sampler saw it during the cycle, as (wall seconds, waiting)."""
    p = os.path.join(d, "samples.jsonl")
    out = []
    if os.path.exists(p):
        with open(p) as f:
            for line in f:
                s = json.loads(line) if line.strip() else {}
                w = (s.get("engine") or {}).get("vllm:num_requests_waiting")
                if isinstance(w, (int, float)):
                    out.append((s["t"], w))
    return out


def utc_seconds(ts):
    """capacityrun's startedUtc, which carries up to nanoseconds, as wall seconds."""
    import datetime
    head, _, frac = ts.rstrip("Z").partition(".")
    t = datetime.datetime.strptime(head, "%Y-%m-%dT%H:%M:%S").replace(tzinfo=datetime.timezone.utc).timestamp()
    return t + (float("0." + frac) if frac else 0.0)


def cycle_verdict(c, d):
    """The baseline's reference, whether the high stage was overload, and the recovery rule on what followed."""
    o = c["overload"]
    meta, rows = A.read_stage(d)
    segs = {s["name"]: s for s in meta["segments"]}
    if set(segs) != {"baseline", "overload", "recovery"}:
        raise Refused(f"{d}: a cycle has baseline, overload and recovery, this has {sorted(segs)}")
    out_tokens = A.output_tokens(c)
    b = segs["baseline"]
    base_w = A.window(rows, b["startMs"] + o["stage_warmup_s"] * 1000, b["endMs"])
    base_done = A.completed_rows(base_w, c, out_tokens)
    base = {"ledger": A.ledger(base_w, c, out_tokens),
            "ttft": A.quantiles([A.ttft_ms(r) for r in base_done], c["metrics"]["min_samples_p99"])}
    ov = segs["overload"]
    ow = A.window(rows, ov["startMs"], ov["endMs"])
    oled = A.ledger(ow, c, out_tokens)
    # A starved client lowers goodput as surely as an overloaded server, so a cycle it starved is refused, not scored.
    rw = A.window(rows, segs["recovery"]["startMs"], segs["recovery"]["endMs"])
    for name, w in (("baseline", base_w), ("overload", ow), ("recovery", rw)):
        reasons, _ = client_shortfalls(w, c, A.ledger(w, c, out_tokens))
        if reasons:
            raise Refused(f"{d}: the load client fell short in the {name} stage: {'; '.join(reasons)}")
    good = sum(1 for r in A.completed_rows(ow, c, out_tokens) if A.ttft_ms(r) <= c["stability"]["max_p99_ttft_ms"])
    ogp = good / oled["planned"] if oled["planned"] else 0.0
    # The engine's own queue, when the driver sampled it, is the second sign of overload.
    # The stage's start is its trace's origin to within the replay's own start-up, which is far under a scrape interval.
    waiting_peak = None
    samples = read_samples(d)
    if samples and meta.get("startedUtc"):
        origin = utc_seconds(meta["startedUtc"])
        t0, t1 = origin + ov["startMs"] / 1000, origin + ov["endMs"] / 1000
        vals = [w for t, w in samples if t0 <= t <= t1]
        waiting_peak = max(vals) if vals else None
    established = ogp < c["ladder"]["min_goodput_fraction"] or bool(waiting_peak and waiting_peak > 0)
    try:
        rec = A.recovery(rows, base, segs["recovery"], c, out_tokens)
    except Refused as e:
        rec = {"recovered": False, "result": str(e)}
    return {"dir": os.path.basename(d.rstrip("/")), "baseline": base, "overload_ledger": oled, "overload_goodput": ogp,
            "overload_waiting_peak": waiting_peak,
            "overload": "established" if established else "higher-rate stage, overload not established",
            "recovery": rec}


# ---------------------------------------------------------------- the report


def report(c, out):
    lad = c["ladder"]
    grid = lad["grid_rps"]
    hs = holds_of(out)
    paths = {}
    for rep in range(1, lad["repetitions"] + 1):
        for path in lad["paths"]:
            mine = [v for r, p, v in hs if r == rep and p == path]
            # An invalid hold measured the client and not the server, so it neither held nor failed; it stays in the list below and under "invalid".
            tried = [(v["rate_rps"], v["held"]) for v in mine if v["valid"]]
            h, f = bracket(tried, grid)
            if h is None and f is None:
                res = "no valid hold" if mine else "not run"
            elif h is None:
                res = f"below {f:g} req/s: {f:g} did not hold"
            elif f is None:
                res = f"at least {h:g} req/s: {h:g} held" + (" (top of the grid)" if h == max(grid) else ", higher not run")
            elif f > h:
                res = f"{h:g} req/s held, {f:g} did not"
            else:
                res = f"not monotone: {h:g} held and {f:g} did not"
            cyc = os.path.join(out, "cycles", f"r{rep}-{path}", "verdict.json")
            paths[f"r{rep}-{path}"] = {"result": res, "highest_held": h, "lowest_failed": f,
                                       "holds": [{"rate_rps": v["rate_rps"], "held": v["held"], "valid": v["valid"], "goodput": v["goodput"],
                                                  "ttft_p99_ms": v["ttft"]["p99"], "ttft_p50_ms": v["ttft"]["p50"],
                                                  "reasons": v["reasons"]} for v in mine],
                                       "cycle": load(cyc) if os.path.exists(cyc) else None}
    # The paths compared only at a rung both ran in the same repetition, since only there do they share a trace.
    pairs = []
    for rep in range(1, lad["repetitions"] + 1):
        by = {p: {v["rate_rps"]: v for r, pp, v in hs if r == rep and pp == p and v["valid"]} for p in lad["paths"]}
        for rate in sorted(set(by[lad["paths"][0]]) & set(by[lad["paths"][1]])):
            a, b = by[lad["paths"][0]][rate], by[lad["paths"][1]][rate]
            pairs.append({"rep": rep, "rate_rps": rate,
                          lad["paths"][0]: {"held": a["held"], "goodput": a["goodput"], "ttft": a["ttft"]},
                          lad["paths"][1]: {"held": b["held"], "goodput": b["goodput"], "ttft": b["ttft"]}})
    invalid = [f"r{r}-{p}-{v['rate_rps']:g}: {'; '.join(v['invalid_reasons'])}" for r, p, v in hs if not v["valid"]]
    nxt = next_step(c, out)
    complete = nxt["kind"] == "done" and not invalid
    rep = {"contract": c["contract"], "complete": complete, "invalid": invalid, "paths": paths, "paired": pairs}
    if lad["repetitions"] == 1:
        rep["repetitions"] = 1
    else:
        rep["repetitions_are"] = "within one session on one engine, not independent sessions"
    dump(rep, os.path.join(out, "report.json"))
    return rep


def scaled(c, s):
    """The contract with time compressed by s: durations and latency bounds times s, rates over s.

    Request counts per hold stay what the GPU run plans, so every sample-count rule is rehearsed at its real size.
    """
    c = json.loads(json.dumps(c))
    c["contract"] += f"-rehearsal-x{s:g}"
    whole = lambda v: max(int(round(v * s)), 1)  # noqa: E731
    c["workload"]["request_timeout_s"] = whole(c["workload"]["request_timeout_s"])
    st = c["stability"]
    st["max_p99_ttft_ms"] *= s
    st["trend_slack_ms"] *= s
    lad = c["ladder"]
    lad["grid_rps"] = [round(r / s, 6) for r in lad["grid_rps"]]
    lad["start_rps"] = round(lad["start_rps"] / s, 6)
    for k in ("hold_s", "hold_warmup_s", "drain_idle_s", "budget_s"):
        lad[k] = whole(lad[k])
    o = c["overload"]
    o["baseline_min_rps"] = round(o["baseline_min_rps"] / s, 6)
    for k in ("baseline_s", "overload_s", "recovery_s", "stage_warmup_s"):
        o[k] = whole(o[k])
    tl = c["timeline"]
    tl["warmup_s"], tl["phase_s"] = whole(tl["warmup_s"]), whole(tl["phase_s"])
    tl["warmup_rps"] = round(tl["warmup_rps"] / s, 6)
    tl["rates_rps"] = {k: round(v / s, 6) for k, v in tl["rates_rps"].items()}
    rc = c["recovery"]
    rc["window_s"] *= s
    rc["p90_slack_ms"] *= s
    return c


def main(argv):
    if len(argv) < 4:
        print(__doc__, file=sys.stderr)
        return 2
    cmd, c = argv[1], load(argv[2])
    try:
        if cmd == "next":
            print(json.dumps(next_step(c, argv[3])))
        elif cmd == "hold":
            v = hold_verdict(c, argv[3])
            dump(v, os.path.join(argv[3], "verdict.json"))
            print(f"{v['dir']}: {'held' if v['held'] else 'did not hold'} at {v['rate_rps']:g} req/s, goodput {v['goodput']:.4f}"
                  + ("" if v["valid"] else f"; INVALID: {'; '.join(v['invalid_reasons'])}")
                  + ("" if not v["reasons"] else f"; {'; '.join(v['reasons'])}"))
        elif cmd == "cycle":
            v = cycle_verdict(c, argv[3])
            dump(v, os.path.join(argv[3], "verdict.json"))
            print(f"{v['dir']}: overload {v['overload']}; recovery {v['recovery'].get('recovery_s', v['recovery'].get('result'))}")
        elif cmd == "report":
            r = report(c, argv[3])
            for k, v in r["paths"].items():
                print(f"{k}: {v['result']}")
            print("complete" if r["complete"] else "INCOMPLETE: " + "; ".join(r["invalid"] or ["the search did not finish"]))
            return 0 if r["complete"] else 1
        elif cmd == "scaled":
            print(json.dumps(scaled(c, float(argv[3])), indent=2))
        else:
            print(__doc__, file=sys.stderr)
            return 2
    except Refused as e:
        print(f"refused: {e}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
