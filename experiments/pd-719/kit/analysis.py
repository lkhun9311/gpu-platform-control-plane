"""Per-cell figures, the pilot's go/no-go and the registered decision rules R1 to R4 for the #719 P/D kit.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md ("Metrics", "Registered decision rules").
A figure the rows cannot support is None and printed as such; nothing is filled in with a default.
"""

import math

from metrics import hist_quantile_bound

S2_P99_TTFT_S = 2.0
MIN_P99 = 100
MAX_LAG_S = 0.100
MAX_LAGGED = 0.01
EBS_IP_RATE = 0.0683


def pct(xs, q):
    """Nearest-rank percentile; None when the population is empty."""
    xs = sorted(xs)
    if not xs:
        return None
    return xs[max(0, math.ceil(q * len(xs)) - 1)]


def median(xs):
    return pct(xs, 0.5)


def completed(row, prompt_len, out_len):
    """The contract's completion: HTTP 200, [DONE], no in-band error, the registered token counts and finish reason length."""
    u = row.get("usage") or {}
    return (row.get("status") == 200 and row.get("done") and not row.get("error")
            and u.get("prompt_tokens") == prompt_len and u.get("completion_tokens") == out_len
            and row.get("finish_reason") == "length")


def contract_broken(row, prompt_len, out_len):
    """A row that ended like a success but carries other token counts or finish reason: the contract's X3 condition."""
    u = row.get("usage") or {}
    return (row.get("status") == 200 and row.get("done") and not row.get("error")
            and (u.get("prompt_tokens") != prompt_len or u.get("completion_tokens") != out_len
                 or row.get("finish_reason") != "length"))


def ttft(row):
    if row.get("first_frame_t") is None or row.get("sent_abs") is None:
        return None
    return row["first_frame_t"] - row["sent_abs"]


def tpot(row):
    u = row.get("usage") or {}
    n = u.get("completion_tokens") or 0
    if n < 2 or row.get("last_frame_t") is None or row.get("first_frame_t") is None:
        return None
    return (row["last_frame_t"] - row["first_frame_t"]) / (n - 1)


def summarize_cell(cell, slo=None, price_per_h=None, prompt_len=4096, out_len=256):
    """The figures of one cell from its rows, proxy records and engine deltas."""
    rows = cell["rows"]
    ev = [r for r in rows if r.get("population") == "eval"]
    win = cell["window_s"]
    planned = len(ev)
    unsent = sum(1 for r in ev if r.get("error_kind") == "unsent")
    sent = planned - unsent
    done = [r for r in ev if completed(r, prompt_len, out_len)]
    rejected = sum(1 for r in ev if r.get("status") not in (None, 200))
    failed = sent - len(done) - rejected
    broken = sum(1 for r in ev if contract_broken(r, prompt_len, out_len))
    lagged = sum(1 for r in ev if r.get("lag_s") is not None and r["lag_s"] > MAX_LAG_S)
    # A completed row with no content frame has no latency; it is counted and makes the cell invalid, never imputed.
    no_frame = sum(1 for r in done if ttft(r) is None)
    ttfts = [t for t in (ttft(r) for r in done) if t is not None]
    gaps = [r["worst_gap_s"] for r in done if r.get("worst_gap_s") is not None]
    tpots = [t for t in (tpot(r) for r in done) if t is not None]
    timeouts = [r for r in ev if r.get("error_kind") == "timeout"]
    timeout_bounds = [r["timeout_abs"] - r["last_frame_t"] for r in timeouts
                      if r.get("timeout_abs") is not None and r.get("last_frame_t") is not None]
    before_first = sum(1 for r in ev if r.get("error_kind") not in (None, "unsent") and r.get("first_frame_t") is None)
    s = {"planned": planned, "unsent": unsent, "sent": sent, "completed": len(done), "rejected": rejected, "failed": failed,
         "contract_broken": broken, "lagged": lagged, "completion": (len(done) / sent) if sent else None,
         "n": len(done), "window_s": win,
         "ttft_p99": pct(ttfts, 0.99) if len(ttfts) >= MIN_P99 else None, "ttft_p50": median(ttfts),
         "worst_gap_p99": pct(gaps, 0.99) if len(gaps) >= MIN_P99 else None,
         "tpot_p99": pct(tpots, 0.99) if len(tpots) >= MIN_P99 else None, "tpot_p50": median(tpots),
         "timeout_gap_lower_bounds": sorted(timeout_bounds), "failed_before_first_frame": before_first,
         "errors": {}}
    for r in ev:
        if r.get("error_kind"):
            s["errors"][r["error_kind"]] = s["errors"].get(r["error_kind"], 0) + 1
    # S1 to S3, the contract's stability rule, on rows by intended arrival in the measured window.
    s1 = sent > 0 and len(done) / sent >= 0.99
    s2 = s["ttft_p99"] is not None and s["ttft_p99"] <= S2_P99_TTFT_S
    third = win / 3.0
    w0 = cell["warmup_s"]
    first = [t for t in (ttft(r) for r in done if r["offset"] < w0 + third) if t is not None]
    last = [t for t in (ttft(r) for r in done if r["offset"] >= w0 + 2 * third) if t is not None]
    s3 = bool(first) and bool(last) and median(last) <= 2.0 * median(first) + 0.100
    s.update({"S1": s1, "S2": s2, "S3": s3, "stable": bool(s1 and s2 and s3 and unsent == 0)})
    out_tokens = sum(r["usage"]["completion_tokens"] for r in done)
    s["output_tok_s"] = out_tokens / win
    if slo:
        good = [r for r in done if ttft(r) is not None and ttft(r) <= slo["ttft_s"]
                and tpot(r) is not None and tpot(r) <= slo["tpot_s"]]
        s["goodput"] = len(good) / win
        slo_tokens = sum(r["usage"]["completion_tokens"] for r in good)
    else:
        s["goodput"], slo_tokens = None, 0
    # Cost charges from the window's start to the end of its last request, so a drained backlog is paid for.
    ends = [r["end_abs"] for r in ev if r.get("end_abs") is not None]
    t_cost = (max(ends) - (cell["origin_abs"] + w0)) if ends else None
    s["cost_time_s"] = t_cost
    if price_per_h is not None and t_cost and out_tokens:
        node = (price_per_h + EBS_IP_RATE) * t_cost / 3600.0 / out_tokens * 1e6
        s["cost_node_per_1m"] = node
        s["cost_share_per_1m"] = node * cell["gpus"] / 4.0
        s["cost_slo_per_1m"] = (node * out_tokens / slo_tokens) if slo_tokens else "no SLO tokens"
    validity = []
    if unsent:
        validity.append(f"{unsent} planned request(s) never sent")
    if broken:
        validity.append(f"{broken} completed-looking row(s) broke the token contract")
    if no_frame:
        validity.append(f"{no_frame} completed row(s) have no content frame to time")
    if sent and lagged / sent > MAX_LAGGED:
        validity.append(f"{lagged} of {sent} sent more than 100 ms late")
    if cell.get("drain_ok") is False:
        validity.append("an engine had running or waiting requests when the cell started")
    s.update(pd_accounting(cell, ev, t_cost))
    if cell.get("mode") == "pd":
        rids = {r["rid"] for r in ev if r.get("sent_abs") is not None}
        logged = {p["rid"] for p in cell.get("proxy", [])}
        missing = len(rids - logged)
        if missing:
            validity.append(f"{missing} sent request(s) have no proxy record")
    s["valid"] = not validity
    s["invalid_because"] = validity
    return s


def pd_accounting(cell, ev, t_cost):
    """The P/D stages counted apart, and the consumers' NIXL deltas; they are reported, never required to be equal."""
    out = {}
    if cell.get("mode") != "pd":
        return out
    recs = {p["rid"]: p for p in cell.get("proxy", [])}
    evr = [recs[r["rid"]] for r in ev if r["rid"] in recs]
    out["acct"] = {"to_producer": sum(1 for p in evr if "prefill_sent" in p),
                   "prefill_ok": sum(1 for p in evr if p.get("prefill_status") == 200),
                   "with_kv_params": sum(1 for p in evr if p.get("kv_params")),
                   "no_kv_params": sum(1 for p in evr if p.get("kind") == "no_kv_params"),
                   "to_decode": sum(1 for p in evr if "decode_sent" in p)}
    xs, bs, n, failed, expired = 0.0, 0.0, 0.0, 0.0, 0.0
    seen = False
    for name, d in (cell.get("deltas") or {}).items():
        if name.startswith("producer"):
            # vLLM 0.34.0 counts KV that expired before decode read it on the prefill instance.
            expired += d.get("nixl_expired") or 0
            continue
        if not name.startswith("consumer"):
            continue
        h = d["hists"].get("vllm:nixl_xfer_time_seconds")
        hb = d["hists"].get("vllm:nixl_bytes_transferred")
        if h is not None and hb is not None:
            seen = True
            xs += h["sum"]
            n += h["count"]
            bs += hb["sum"]
            out["xfer_p50_bound_s"] = hist_quantile_bound(h, 0.5)
            out["xfer_p99_bound_s"] = hist_quantile_bound(h, 0.99)
        failed += d.get("nixl_failed") or 0
    out["nixl"] = None if not seen else {
        "transfers": n, "bytes": bs, "time_s": xs, "failed": failed, "expired": expired,
        "per_transfer_bytes": (bs / n) if n else None,
        "per_transfer_rate_Bps": (bs / xs) if xs else None,
        # The byte delta spans the snapshots before and after the cell, warm-up included, so it is divided by that interval.
        "wall_volume_Bps": (bs / cell["snap_interval_s"]) if cell.get("snap_interval_s") else None}
    return out


# ---------------------------------------------------------------- the gate


def gate_word(rows, ref_ids, deltas, producer, n_expected):
    """PASSED, OUTPUT MISMATCH, REMOTE TRANSFER FAILED or NOT CONFIRMABLE for one producer's gate requests."""
    why = []
    match = 0
    mism = []
    for r in rows:
        ids = (r.get("token_ids") or [])[:16]
        if r.get("error_kind") == "no_kv_params" or r.get("status") != 200:
            why.append(f"{r['rid']}: {r.get('error') or r.get('status')}")
            continue
        if ids == (ref_ids.get(r["rid"]) or [])[:16] and len(ids) == 16:
            match += 1
        else:
            mism.append(r["rid"])
    cons = [d for k, d in deltas.items() if k.startswith("consumer")]
    h = cons[0]["hists"].get("vllm:nixl_xfer_time_seconds") if cons else None
    hb = cons[0]["hists"].get("vllm:nixl_bytes_transferred") if cons else None
    ext = cons[0].get("by_source_external") if cons else None
    loc = cons[0].get("by_source_local") if cons else None
    failed = (cons[0].get("nixl_failed") or 0) if cons else 0
    facts = {"producer": producer, "matched": match, "of": len(rows), "mismatched": mism, "request_errors": why,
             "xfer_count": h["count"] if h else None, "bytes": hb["sum"] if hb else None, "external_tokens": ext,
             "local_tokens": loc, "failed_transfers": failed}
    if why or failed:
        return "REMOTE TRANSFER FAILED", facts
    if ext is None or loc is None:
        return "NOT CONFIRMABLE", facts
    total = ext + loc
    # Local compute is independent evidence that the remote path was not used; empty NIXL telemetry alone is not.
    if total and loc / total > 0.01:
        return "REMOTE TRANSFER FAILED", facts
    if not total or h is None or hb is None:
        return "NOT CONFIRMABLE", facts
    # The external source must account for 99% of the gate's own prompt tokens, not only of what was counted.
    if ext < 0.99 * n_expected * 4096:
        return "NOT CONFIRMABLE", facts
    # vLLM creates the per-engine NIXL histograms at start and records nothing when a handle has no telemetry, so a short
    # count is unconfirmed, not a failure.
    if h["count"] < n_expected or hb["sum"] < n_expected * 4096 * 36864:
        return "NOT CONFIRMABLE", facts
    if match < 7:
        return "OUTPUT MISMATCH", facts
    return "PASSED", facts


def gate_group(per_producer):
    """A group passes only if every producer passed and no prompt mismatched through every producer."""
    words = [w for w, _ in per_producer]
    if any(w != "PASSED" for w in words):
        for w in ("REMOTE TRANSFER FAILED", "NOT CONFIRMABLE", "OUTPUT MISMATCH"):
            if w in words:
                return w
    sets = [set(f["mismatched"]) for _, f in per_producer]
    if sets and set.intersection(*sets):
        return "OUTPUT MISMATCH"
    return "PASSED"


# ---------------------------------------------------------------- the pilot


def knee(rungs):
    """(last passing rate, first failing rate) of an ascending ladder that stops at its first failure; None if unbracketed."""
    last_pass = None
    for r in rungs:
        if not r["valid"]:
            # Only a valid, unstable rung is an engine failure; an invalid one is the apparatus's and brackets nothing.
            return None
        if r["stable"]:
            last_pass = r["rate"]
        else:
            return (last_pass, r["rate"]) if last_pass is not None else None
    return None


# ---------------------------------------------------------------- the rules


def ratio_word(ratios, lower_better, words):
    """The registered ratio rule: wins, losses and the band between them, over the comparable seeds."""
    rs = [r for r in ratios if r is not None]
    if len(rs) < 2:
        return "NOT COMPARABLE"
    if lower_better:
        wins = sum(1 for r in rs if r <= 0.80)
        losses = sum(1 for r in rs if r >= 1.25)
    else:
        wins = sum(1 for r in rs if r >= 1.10)
        losses = sum(1 for r in rs if r <= 0.90)
    if wins >= 1 and losses >= 1:
        return "DIRECTIONS DISAGREE"
    if wins >= 2:
        return words[0]
    if losses >= 2:
        return words[1]
    if wins == 0 and losses == 0:
        return "WITHIN THE BAND"
    return "INSUFFICIENT EVIDENCE"


def comparable(a, b):
    return all(x is not None and x["valid"] and x["unsent"] == 0 and x["completion"] is not None
               and x["completion"] >= 0.99 and x["n"] >= MIN_P99 for x in (a, b))


def r1_at_rate(pairs):
    """R1 at one rate: pairs is a list over seeds of (pd summary, agg summary)."""
    ratios, sensitive = [], False
    for pd, agg in pairs:
        if not comparable(pd, agg) or pd["worst_gap_p99"] is None or agg["worst_gap_p99"] is None:
            ratios.append(None)
            continue
        ratios.append(pd["worst_gap_p99"] / agg["worst_gap_p99"] if agg["worst_gap_p99"] > 0 else None)
        for mine, other in ((pd, agg), (agg, pd)):
            if mine["timeout_gap_lower_bounds"] and max(mine["timeout_gap_lower_bounds"]) > other["worst_gap_p99"]:
                sensitive = True
    w = ratio_word(ratios, True, ("P/D SHORTENS DECODE STALLS", "P/D LENGTHENS DECODE STALLS"))
    if sensitive and w != "NOT COMPARABLE":
        w = "TIMEOUT-SENSITIVE"
    return w, ratios


def r3_at_rate(pairs):
    ratios = []
    for pd, agg in pairs:
        if pd is None or agg is None or not pd["valid"] or not agg["valid"] or pd["goodput"] is None:
            ratios.append(None)
        elif agg["goodput"] == 0:
            ratios.append(1.0 if pd["goodput"] == 0 else float("inf"))
        else:
            ratios.append(pd["goodput"] / agg["goodput"])
    return ratio_word(ratios, False, ("P/D RAISES GOODPUT AT THIS SLO", "P/D LOWERS GOODPUT AT THIS SLO")), ratios


def block_word(per_rate):
    """A block-level word only if one word holds at every comparable rate and at least two rates are comparable."""
    ws = [w for w, _ in per_rate.values() if w != "NOT COMPARABLE"]
    if len(ws) >= 2 and len(set(ws)) == 1:
        return ws[0]
    return None


def r2(diffs_s):
    """R2 over the three main sessions: PD11's idle TTFT p50 minus AGG's, against a fixed 50 ms line."""
    ds = [d for d in diffs_s if d is not None]
    hi = sum(1 for d in ds if d >= 0.050)
    lo = sum(1 for d in ds if d < 0.050)
    if hi >= 2:
        return "P/D ADDS 50 MS OR MORE AT IDLE"
    if lo >= 2:
        return "P/D ADDS LESS THAN 50 MS AT IDLE"
    return "INSUFFICIENT EVIDENCE"


def r4_seed(pd_rates, agg_rates):
    """One seed's comparison; each argument is [(rate, passed)] over the block's three rates, in ascending rate order.

    passed is None where the cell is missing, invalid or unpaired, and then the seed is INELIGIBLE, never a loss.
    """
    if any(p is None for _, p in pd_rates + agg_rates):
        return "INELIGIBLE"

    def last(rs):
        passes = [p for _, p in rs]
        for i in range(1, len(passes)):
            if passes[i] and not passes[i - 1]:
                return "NON-MONOTONE"
        return sum(passes) - 1
    a, b = last(pd_rates), last(agg_rates)
    if "NON-MONOTONE" in (a, b):
        return "NON-MONOTONE"
    top = len(pd_rates) - 1
    if (a == top and b == top) or (a == -1 and b == -1):
        return "NOT DECIDED"
    return "higher" if a > b else ("lower" if a < b else "equal")


def r4(per_seed):
    k = [r for r in per_seed if r in ("higher", "lower", "equal")]
    for word, key in (("PD HIGHER", "higher"), ("PD LOWER", "lower"), ("NO DIFFERENCE AT THIS GRID", "equal")):
        if k.count(key) >= 2:
            return word
    return "NOT DECIDED"
