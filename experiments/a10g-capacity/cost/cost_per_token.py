"""Cost per 1M output tokens for each load step of the A10G capacity sessions, recomputed from each session's evidence archive (#712).

    python3 -I cost/cost_per_token.py kit/contract.json cost runs/s2 runs/s3

Run from experiments/a10g-capacity.
Each run directory's evidence.tgz is extracted into a temporary directory that is removed afterwards, so nothing extracted is left beside the evidence.
The rows are read, checked and classified by the session's contract through kit/analysis.py, the scorer that wrote rescore/, so a completed request here is one that scorer counts.
"""

import importlib.util
import json
import os
import sys
import tarfile
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
KIT = os.path.join(HERE, "..", "kit")

_spec = importlib.util.spec_from_file_location("analysis", os.path.join(KIT, "analysis.py"))
A = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(A)
Refused = A.Refused

# Where each price comes from, written next to every number that uses it.
SPOT_SOURCE = (
    "spot-prices.txt, written by hack/gpu-kit-session.sh from `aws ec2 describe-spot-price-history` (Linux/UNIX, start time = now) "
    "just before the launch; the row for the zone in zone.txt"
)
ALL_IN_SOURCE = (
    "session-provenance.txt all_in_rate: the session's Spot cap plus EBS_IP_RATE "
    "(120 GB gp3 at 500 MiB/s and 6,000 IOPS, and a public IPv4), set in hack/gpu-kit-session.sh"
)


# ---------------------------------------------------------------- inputs


def read_kv(path):
    """A key=value file such as session-provenance.txt, refusing a repeated key."""
    out = {}
    with open(path) as f:
        for line in f:
            line = line.rstrip("\n")
            if not line or "=" not in line:
                continue
            k, v = line.split("=", 1)
            if k in out:
                raise Refused(f"{path}: {k} is set twice")
            out[k] = v
    return out


def read_one_line(path):
    with open(path) as f:
        lines = [x.strip() for x in f if x.strip()]
    if len(lines) != 1:
        raise Refused(f"{path}: {len(lines)} lines, one expected")
    return lines[0]


def read_price(run_dir):
    """The hourly prices the session recorded, each with where it was read and when."""
    zone = read_one_line(os.path.join(run_dir, "zone.txt"))
    launch = read_one_line(os.path.join(run_dir, "launch-time.txt"))
    prov = read_kv(os.path.join(run_dir, "session-provenance.txt"))
    for k in ("instance_type", "region", "all_in_rate"):
        if k not in prov:
            raise Refused(f"{run_dir}: session-provenance.txt has no {k}")
    spot = []
    with open(os.path.join(run_dir, "spot-prices.txt")) as f:
        for line in f:
            parts = line.split()
            if len(parts) == 2 and parts[0] == zone:
                spot.append(float(parts[1]))
    # One zone with two prices, or none, leaves the price the instance ran at unknown, so nothing is computed from it.
    if len(spot) != 1:
        raise Refused(f"{run_dir}: spot-prices.txt lists {len(spot)} price(s) for {zone}, one expected")
    return {
        "instance_type": prov["instance_type"],
        "region": prov["region"],
        "zone": zone,
        "read_at": f"just before the launch at {launch}",
        "spot_usd_per_h": spot[0],
        "spot_source": SPOT_SOURCE,
        "all_in_cap_usd_per_h": float(prov["all_in_rate"]),
        "all_in_cap_source": ALL_IN_SOURCE,
    }


def extract_results(run_dir, into):
    """Extracts the session's evidence.tgz under `into` and returns its run/results directory."""
    archive = os.path.join(run_dir, "evidence.tgz")
    if not os.path.isfile(archive):
        raise Refused(f"{run_dir}: no evidence.tgz")
    with tarfile.open(archive) as t:
        # The data filter refuses absolute paths, links out of the tree and device files, so an archive cannot write outside `into`.
        t.extractall(into, filter="data")
    results = os.path.join(into, "run", "results")
    if not os.path.isdir(results):
        raise Refused(f"{archive}: no run/results inside")
    return results


# ---------------------------------------------------------------- the measured window and the cost


def measured_start_ms(stage, seg, contract):
    """Where the measured window of a load step starts, or None for a step the report does not measure.

    This is the rule report() in kit/analysis.py applies to each segment.
    A rung skips the pilot's warm-up, baseline and saturation skip the cycle's stage warm-up, and overload and recovery are measured whole.
    The session's warm-up stage is all warm-up, so it is not a load step.
    """
    if stage == "cycle":
        skip = contract["cycle"]["stage_warmup_s"] * 1000 if seg["name"] in ("baseline", "saturation") else 0
    elif stage.startswith("pilot/rung-"):
        skip = contract["pilot"]["rung_warmup_s"] * 1000
    else:
        return None
    if skip >= seg["endMs"] - seg["startMs"]:
        return None
    return seg["startMs"] + skip


def per_million(usd, tokens):
    """USD per 1M tokens, or None when no token was produced, rather than a division by zero or an infinite price."""
    return None if tokens == 0 else usd / tokens * 1_000_000


def emitted_tokens(done, start_ms, end_ms):
    """Output tokens emitted inside [start_ms, end_ms) as the replay client received them, over every completed request of the replay.

    The content instants are the client's, so a frame delayed in transit is counted where it arrived.

    A request that arrived in the window and finished after it emitted part of its tokens outside, and one that arrived before it emitted part inside.
    Under overload the two do not cancel, so the tokens of a window's arrivals over the window's length is the offered rate and not what the card produced.
    The rows carry the first and the last content instant and no instant per token, so a request's tokens are placed evenly between the two.
    The two bounds need no such placement: the lower counts requests whose content lies wholly inside, the upper every request with any content inside.
    """
    a, b = start_ms * 1_000_000, end_ms * 1_000_000
    est = lower = upper = 0
    for r in done:
        n = r.get("engineOutputTokens")
        first, last = A.nanos(r, "firstContentNanos"), A.nanos(r, "lastContentNanos")
        if not A.is_instant(n) or not A.is_instant(first):
            raise Refused(f"row {r['index']} is completed with no engine output count or no first content instant")
        # A one-token answer has a first content and may have no later one, so its single token sits at the first.
        if not A.is_instant(last):
            if n > 1:
                raise Refused(f"row {r['index']} is completed with {n} tokens and no last content instant")
            last = first
        if last < first:
            raise Refused(f"row {r['index']} has its last content before its first")
        if last < a or first >= b:
            continue
        upper += n
        if first >= a and last < b:
            lower += n
        if n == 1 or last == first:
            est += n if a <= first < b else 0
            continue
        # Token k of n is at first + k * (last - first) / (n - 1), compared in integers so a boundary token is not moved by rounding.
        span = last - first
        est += sum(1 for k in range(n) if a * (n - 1) <= first * (n - 1) + k * span < b * (n - 1))
    return est, lower, upper


def step_cost(rows, start_ms, end_ms, contract, price):
    """Output tokens and cost per 1M output tokens over [start_ms, end_ms), by intended arrival and as emitted inside the window.

    Tokens are the engine's usage count on completed requests, so a request that failed, was rejected or broke the token contract adds none.
    By arrival is the contract's convention (CONTRACT.md section 2): the denominator is fixed by the trace, and the rate it gives is the offered load that completed.
    That rate is the card's output only while the step keeps up; a step whose requests finish after the window has a by-arrival rate above what the card emitted.
    So the emitted tokens are given beside it, and the cost of what the instance produced in the window is the price over the emitted tokens.
    """
    out = A.output_tokens(contract)
    target = contract["stability"]["max_p99_ttft_ms"]
    w = A.window(rows, start_ms, end_ms)
    done = A.completed_rows(w, contract, out)
    emitted, emitted_lower, emitted_upper = emitted_tokens(A.completed_rows(rows, contract, out), start_ms, end_ms)
    tokens = 0
    met_tokens = 0
    met = 0
    for r in done:
        n = r.get("engineOutputTokens")
        if not A.is_instant(n):
            raise Refused(f"row {r['index']} is completed with no engine output count")
        ttft = A.ttft_ms(r)
        if ttft is None:
            raise Refused(f"row {r['index']} is completed with no TTFT")
        tokens += n
        # The contract bounds p99 TTFT at this value, so a request at or under it is one that met the target, as S2 reads its bound.
        if ttft <= target:
            met += 1
            met_tokens += n
    seconds = (end_ms - start_ms) / 1000
    res = {
        "window_s": seconds,
        "arrivals": len(w),
        "completed": len(done),
        "met_ttft": met,
        "output_tokens": tokens,
        "met_ttft_output_tokens": met_tokens,
        "arrival_output_tokens_per_s": tokens / seconds,
        "emitted_output_tokens": emitted,
        "emitted_output_tokens_lower": emitted_lower,
        "emitted_output_tokens_upper": emitted_upper,
        "emitted_output_tokens_per_s": emitted / seconds,
    }
    for key in ("spot", "all_in_cap"):
        usd = price[f"{key}_usd_per_h"] * seconds / 3600
        res[f"{key}_window_usd"] = usd
        res[f"{key}_usd_per_1m"] = per_million(usd, tokens)
        res[f"{key}_usd_per_1m_met_ttft"] = per_million(usd, met_tokens)
        res[f"{key}_usd_per_1m_emitted"] = per_million(usd, emitted)
    return res


def stage_dirs(results):
    """The pilot's rungs in order, then the cycle; the warm-up stage is not a load step."""
    pilot = os.path.join(results, "pilot")
    rungs = sorted(d for d in os.listdir(pilot) if d.startswith("rung-") and os.path.isdir(os.path.join(pilot, d))) if os.path.isdir(pilot) else []
    out = [f"pilot/{d}" for d in rungs]
    if os.path.isdir(os.path.join(results, "cycle")):
        out.append("cycle")
    if not out:
        raise Refused(f"{results}: no pilot rung and no cycle")
    return out


def session(contract, run_dir):
    """Every load step of one session, with the price it is costed at."""
    price = read_price(run_dir)
    steps = []
    with tempfile.TemporaryDirectory(prefix="a10g-cost-") as tmp:
        results = extract_results(run_dir, tmp)
        for stage in stage_dirs(results):
            meta, rows = A.scorable_stage(os.path.join(results, stage), contract)
            for seg in meta["segments"]:
                start = measured_start_ms(stage, seg, contract)
                if start is None:
                    continue
                s = step_cost(rows, start, seg["endMs"], contract, price)
                # The stability rules judge a rung and the saturation stage, and say nothing about overload or recovery.
                held = None
                if stage != "cycle" or seg["name"] == "saturation":
                    held = A.stability(rows, start, seg["endMs"], contract, A.output_tokens(contract))["stable"]
                steps.append({"stage": stage, "segment": seg["name"], "rate_rps": seg["rateRps"],
                              "step_s": (seg["endMs"] - seg["startMs"]) / 1000, "measured_from_ms": start, "held": held, **s})
    return {"run": os.path.basename(os.path.normpath(run_dir)), "price": price, "steps": steps}


# ---------------------------------------------------------------- output


def money(v):
    return "-" if v is None else f"${v:.4f}"


def render(rep):
    c = rep["ttft_target_ms"]
    lines = [
        "# Cost per 1M output tokens, A10G capacity sessions S2 and S3",
        "",
        f"Generated by `cost/cost_per_token.py` from each session's `evidence.tgz` under contract `{rep['contract']}`; do not edit by hand.",
        "",
        "- **Tokens by arrival**: the engine's usage count (`engineOutputTokens`) on requests kit/analysis.py classifies as completed, by intended arrival in the measured window, whenever they finished.",
        "  This is the contract's convention (CONTRACT.md section 2); over the window's length it is the offered load that completed, not the card's output.",
        "- **Emitted tokens** are an estimate: the tokens of every completed request of the replay that fall inside the measured window, each request's tokens placed evenly between its first and last content event, because the rows carry no instant per token.",
        "  Those two events are timed at the replay client as it received the frames, not inside the engine, so this is output as the client saw it arrive.",
        "  The bounds beside the rate need no placement: requests whose content lies wholly inside the window, and requests with any content inside it.",
        "  The two rates differ by a few percent in any step, because requests cross the window's edges; a difference alone does not show a backlog.",
        "  Where they differ widely (the 10 req/s rung, overload and recovery) the step's TTFT in RESULTS.md shows the requests waited, and there the by-arrival rate is the offered load and not what the instance produced.",
        f"- **Met TTFT**: a completed request with TTFT at or under {c:,} ms, the contract's p99 bound (`stability.max_p99_ttft_ms`) applied to each request.",
        "- **Measured window**: the step after its warm-up, as kit/analysis.py measures it: 10 s skipped from each 60 s rung, 15 s from baseline and saturation, none from overload and recovery.",
        "- **Cost**: the hourly price times the measured window. Warm-up, drain, engine start, restarts and idle time are not in it, so this is not what the session was billed.",
        "- **Held**: the step passed the contract's stability rules S1 to S3; they do not judge overload or recovery (`-`).",
        "",
        "## Price assumption",
        "",
    ]
    for s in rep["sessions"]:
        p = s["price"]
        lines += [
            f"- **{s['run']}**: {p['instance_type']} Spot in {p['zone']} ({p['region']}), read {p['read_at']}.",
            f"  Spot ${p['spot_usd_per_h']:.4f}/h from {p['spot_source']}.",
            f"  All-in cap ${p['all_in_cap_usd_per_h']:.4f}/h from {p['all_in_cap_source']}.",
        ]
    lines += [
        "",
        "The Spot figure is the price AWS listed when the session read it, not the rate it billed over the session; the all-in cap bounds the hourly rate from above.",
        "",
        "## Per load step",
        "",
        "| Session | Step | req/s | Window | Held | Completed | Met TTFT | Output tokens by arrival | Met-TTFT tokens by arrival | tok/s by arrival | tok/s emitted, estimate (bounds) | $/1M by arrival, Spot | $/1M emitted, Spot | $/1M met TTFT by arrival, Spot | $/1M by arrival, all-in cap | $/1M emitted, all-in cap | $/1M met TTFT by arrival, all-in cap |",
        "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|",
    ]
    for s in rep["sessions"]:
        for t in s["steps"]:
            name = t["stage"].split("/")[-1] if t["stage"] != "cycle" else t["segment"]
            held = "-" if t["held"] is None else ("yes" if t["held"] else "no")
            lines.append(
                f"| {s['run']} | {name} ({t['step_s']:g}s) | {t['rate_rps']:g} | {t['window_s']:g}s | {held} | {t['completed']:,} | {t['met_ttft']:,} | "
                f"{t['output_tokens']:,} | {t['met_ttft_output_tokens']:,} | {t['arrival_output_tokens_per_s']:,.1f} | "
                f"{t['emitted_output_tokens_per_s']:,.1f} ({t['emitted_output_tokens_lower'] / t['window_s']:,.1f} to {t['emitted_output_tokens_upper'] / t['window_s']:,.1f}) | "
                f"{money(t['spot_usd_per_1m'])} | {money(t['spot_usd_per_1m_emitted'])} | {money(t['spot_usd_per_1m_met_ttft'])} | "
                f"{money(t['all_in_cap_usd_per_1m'])} | {money(t['all_in_cap_usd_per_1m_emitted'])} | {money(t['all_in_cap_usd_per_1m_met_ttft'])} |"
            )
    lines += ["", "`-` in a cost column means no token met the condition, so there is no cost per token to give.", ""]
    return "\n".join(lines)


def build(contract_path, run_dirs):
    contract = A.load_contract(contract_path)
    return {
        "contract": contract["contract"],
        "ttft_target_ms": contract["stability"]["max_p99_ttft_ms"],
        "sessions": [session(contract, d) for d in run_dirs],
    }


def main(argv):
    if len(argv) < 3:
        print(__doc__, file=sys.stderr)
        return A.EXIT_REFUSED
    contract_path, out_dir, run_dirs = argv[0], argv[1], argv[2:]
    try:
        rep = build(contract_path, run_dirs)
    except Refused as e:
        print(f"refused: {e}", file=sys.stderr)
        return A.EXIT_REFUSED
    os.makedirs(out_dir, exist_ok=True)
    with open(os.path.join(out_dir, "report.json"), "w") as f:
        json.dump(rep, f, indent=2, sort_keys=True)
        f.write("\n")
    with open(os.path.join(out_dir, "REPORT.md"), "w") as f:
        f.write(render(rep))
    print(render(rep))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
