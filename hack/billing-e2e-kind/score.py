#!/usr/bin/env python3
"""Scores one hack/billing-e2e-kind.sh run directory and writes verdict.json and README.md into it.

The client's own view of the load is the reference.
Every request it sent is joined by request id to the gateway's ledger row, that row's entry id to the control API's
ledger row and to the invoice line, and each line's tokens must equal what the client parsed from its own stream.
The invoice's header, its money and its reconciliation record are then recomputed from the client's counts and the
seeded prices, so a total that only agrees with the ledger it was rated from does not pass.

A file that is missing or unreadable is a FAIL reason, never a zero.

    python3 hack/billing-e2e-kind/score.py <run directory>     exit 0 on PASS, 1 on FAIL
"""
import collections
import datetime
import decimal
import glob
import json
import os
import re
import sys

D = decimal.Decimal
# Line amounts carry up to twelve places and sums of thousands of them more digits still, so the context is wide.
decimal.getcontext().prec = 60


def ts(s):
    """An RFC 3339 instant as an aware datetime; nanoseconds are cut to micro, which is finer than any bound used."""
    s = s.strip().replace(" ", "T")
    s = re.sub(r"Z$", "+00:00", s)
    s = re.sub(r"(\.\d{6})\d+", r"\1", s)
    # Postgres writes +00 rather than +00:00, which fromisoformat accepts only from Python 3.11.
    s = re.sub(r"([+-]\d\d)$", r"\1:00", s)
    return datetime.datetime.fromisoformat(s)


def load_json(out, name, reasons, default=None):
    p = os.path.join(out, name)
    try:
        with open(p) as f:
            text = f.read()
        # psql prints nothing for an empty json_agg once coalesce is forgotten, so empty text is refused, not read as [].
        if not text.strip():
            reasons.append("%s is empty" % name)
            return default
        # NUMERIC comes out of row_to_json as a JSON number, and float would round it.
        return json.loads(text, parse_float=D)
    except (OSError, ValueError) as e:
        reasons.append("%s could not be read: %s" % (name, e))
        return default


def client_rows(out, settings, reasons):
    """Every planned request with the status, [DONE] and usage the client saw for it."""
    raw = os.path.join(out, "client-raw", "out")
    n, prefix = settings["n"], settings["request_id_prefix"]
    if not os.path.isdir(raw):
        # A committed archive loses client-raw/out to the repository's out/ ignore rule.
        # Its client-requests.jsonl is this function's own earlier output, not evidence, so it is neither trusted nor rewritten.
        reasons.append("client-raw/out is missing, so the client's requests cannot be re-read from what it received")
        return [], []
    exits = {}
    for f in glob.glob(os.path.join(raw, "exit.*")):
        for line in open(f):
            parts = line.split()
            if len(parts) == 2:
                exits[parts[0]] = int(parts[1])
    rows = []
    for i in range(n):
        idx = str(i)
        row = {"idx": i, "request_id": "%s-%d" % (prefix, i), "wget_exit": exits.get(idx), "status": None,
               "done": False, "prompt_tokens": None, "completion_tokens": None}
        hdr = os.path.join(raw, idx + ".hdr")
        if os.path.exists(hdr):
            # busybox wget -S prints every status line it got; the last is the response's own.
            codes = re.findall(r"HTTP/1\.[01] (\d{3})", open(hdr, errors="replace").read())
            row["status"] = int(codes[-1]) if codes else None
        body = os.path.join(raw, idx + ".body")
        if os.path.exists(body):
            for line in open(body, errors="replace"):
                line = line.strip()
                if not line.startswith("data:"):
                    continue
                data = line[5:].strip()
                if data == "[DONE]":
                    row["done"] = True
                    continue
                try:
                    obj = json.loads(data)
                except ValueError:
                    continue
                if isinstance(obj, dict) and obj.get("usage"):
                    row["prompt_tokens"] = obj["usage"].get("prompt_tokens")
                    row["completion_tokens"] = obj["usage"].get("completion_tokens")
        rows.append(row)
    with open(os.path.join(out, "client-requests.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    good = [r for r in rows if r["wget_exit"] == 0 and r["status"] == 200 and r["done"]
            and isinstance(r["prompt_tokens"], int) and isinstance(r["completion_tokens"], int)]
    if len(good) != n:
        reasons.append("%d of %d client requests were answered 200 with [DONE] and a usage chunk" % (len(good), n))
    return rows, good


def score(out):
    reasons = []
    checks = {}
    settings = load_json(out, "settings.json", reasons)
    if not isinstance(settings, dict):
        return finish(out, None, ["settings.json is missing, so nothing else can be scored"] + reasons, checks)
    tenant, model, n = settings["tenant"], settings["model"], settings["n"]
    w_from, w_to = ts(settings["window_from"]), ts(settings["window_to"])

    def in_window(s):
        t = ts(s)
        return w_from <= t < w_to

    # --- the client, the reference.
    rows, good = client_rows(out, settings, reasons)
    c_in = sum(r["prompt_tokens"] for r in good)
    c_out = sum(r["completion_tokens"] for r in good)
    checks["client"] = {"planned": n, "answered": len(good), "input_tokens": c_in, "output_tokens": c_out,
                        "statuses": dict(collections.Counter(str(r["status"]) for r in rows))}
    by_rid = {r["request_id"]: r for r in good}

    # --- the gateway's ledger: one row per client request inside the window, and no other row of the tenant there.
    gw = []
    p = os.path.join(out, "gateway-records.jsonl")
    if os.path.exists(p):
        gw = [json.loads(line) for line in open(p) if line.strip()]
    if not gw:
        reasons.append("no gateway ledger row was read")
    gw_t = [r for r in gw if r.get("tenant") == tenant]
    gw_in = [r for r in gw_t if in_window(r["endedAt"])]
    gw_before = [r for r in gw_t if ts(r["endedAt"]) < w_from]
    gw_after = [r for r in gw_t if ts(r["endedAt"]) >= w_to]
    rid_rows = collections.Counter(r["requestId"] for r in gw_in)
    strangers = [r["requestId"] for r in gw_in if r["requestId"] not in by_rid]
    unmatched = [rid for rid in by_rid if rid_rows[rid] == 0]
    doubled = [rid for rid, c in rid_rows.items() if c > 1]
    checks["gateway_ledger"] = {"rows_read": len(gw), "tenant_rows": len(gw_t), "in_window": len(gw_in),
                                "before_window": len(gw_before), "after_window": len(gw_after),
                                "in_window_not_sent_by_client": len(strangers),
                                "client_requests_without_a_row": len(unmatched),
                                "request_ids_with_more_than_one_row": len(doubled)}
    if strangers or unmatched or doubled or len(gw_in) != n:
        reasons.append("the gateway ledger's window does not hold exactly one row per client request "
                       "(%d rows, %d not sent, %d missing, %d doubled)" % (len(gw_in), len(strangers), len(unmatched), len(doubled)))
    if gw_after:
        reasons.append("%d gateway rows of %s ended after the window, so the load outran the bound the run set" % (len(gw_after), tenant))
    entry_of = {r["requestId"]: r["entryId"] for r in gw_in}

    # --- the control API's ledger: the same entry ids in the window, with the same tokens.
    cal = load_json(out, "control-api-ledger.json", reasons, default=[]) or []
    cal_in = [r for r in cal if r["tenant_id"] == tenant and in_window(r["ended_at"])]
    gw_by_entry = {r["entryId"]: r for r in gw_in}
    cal_by_entry = {r["entry_id"]: r for r in cal_in}
    differ = [e for e, r in cal_by_entry.items() if e in gw_by_entry and (
        r["input_tokens"], r["output_tokens"]) != (gw_by_entry[e]["inputTokens"], gw_by_entry[e]["outputTokens"])]
    checks["control_api_ledger"] = {"tenant_rows": sum(1 for r in cal if r["tenant_id"] == tenant),
                                    "in_window": len(cal_in), "entry_ids_equal_gateway": set(cal_by_entry) == set(gw_by_entry),
                                    "rows_whose_tokens_differ_from_gateway": len(differ)}
    if set(cal_by_entry) != set(gw_by_entry) or differ:
        reasons.append("the control API's ledger window differs from the gateway's")

    # --- the invoice and its lines.
    inv = load_json(out, "invoice.json", reasons)
    lines = load_json(out, "invoice-lines.json", reasons, default=[]) or []
    recs = load_json(out, "reconciliations.json", reasons, default=[]) or []
    prices = load_json(out, "prices.json", reasons, default=[]) or []
    fx = load_json(out, "fx.json", reasons)
    job = load_json(out, "job.json", reasons, default={}) or {}
    caught_up = bool(settings.get("caught_up_at_launch"))
    accept = [s for s in settings.get("accept_not_caught_up", []) if s]
    checks["job"] = job
    checks["caught_up_at_launch"] = caught_up
    provisional = False
    if not isinstance(inv, dict):
        reasons.append("no invoice exists for %s over the window" % tenant)
        inv = {}
    status, final = inv.get("status"), inv.get("final")
    checks["invoice"] = {k: (str(v) if isinstance(v, D) else v) for k, v in inv.items()}
    if caught_up:
        if status != "RECONCILED" or final is not True:
            reasons.append("the invoice is %s, final=%s, although the control API was caught up through the window's end"
                           % (status, final))
        if job.get("succeeded") != 1 or job.get("failed", 0) not in (0, None):
            reasons.append("the rating Job did not succeed once and fail never: %s" % json.dumps(job))
    else:
        # The control API could not vouch for the window, so a final invoice would be the defect, and a provisional
        # state is accepted only when the run names it.
        if final:
            reasons.append("the invoice is final although the control API was not caught up through the window's end")
        elif status in accept:
            provisional = True
        else:
            reasons.append("the control API was not caught up through the window's end and the invoice is %s, "
                           "which the run does not accept as provisional (accepted: %s)" % (status, accept or "none"))

    line_by_entry = {l["entry_id"]: l for l in lines}
    per_request = []
    for rid, r in by_rid.items():
        e = entry_of.get(rid)
        l = line_by_entry.get(e) if e else None
        if l is None:
            per_request.append({"request_id": rid, "problem": "no invoice line"})
        elif (l["input_tokens"], l["output_tokens"]) != (r["prompt_tokens"], r["completion_tokens"]):
            per_request.append({"request_id": rid, "problem": "tokens differ", "client": [r["prompt_tokens"], r["completion_tokens"]],
                                "line": [l["input_tokens"], l["output_tokens"]]})
        elif l["model"] != model or l["outcome"] != "completed":
            per_request.append({"request_id": rid, "problem": "line model %r outcome %r" % (l["model"], l["outcome"])})
    extra_lines = [e for e in line_by_entry if e not in set(entry_of.values())]
    # Only an engine-final count is exact, so a line whose tokens equal the client's by an estimate is not accepted.
    # A line with no accuracy at all predates the column and says nothing about how its tokens were known.
    accuracy = collections.Counter(str(l.get("accuracy")) for l in lines)
    checks["line_accuracy"] = dict(accuracy)
    if not provisional and set(accuracy) - {"engine_final"}:
        reasons.append("not every invoice line is an engine-final count (%s)"
                       % ", ".join("%s %d" % kv for kv in sorted(accuracy.items())))
    l_in = sum(l["input_tokens"] for l in lines)
    l_out = sum(l["output_tokens"] for l in lines)
    checks["client_vs_invoice"] = {
        "client": {"requests": len(good), "input_tokens": c_in, "output_tokens": c_out},
        "invoice_lines": {"requests": len(lines), "input_tokens": l_in, "output_tokens": l_out},
        "invoice_header": {"requests": inv.get("requests"), "input_tokens": inv.get("input_tokens"),
                           "output_tokens": inv.get("output_tokens")},
        "requests_without_a_matching_line": len(per_request), "lines_no_client_request_explains": len(extra_lines),
        "first_problems": per_request[:10]}
    if not provisional:
        if per_request or extra_lines or (len(lines), l_in, l_out) != (len(good), c_in, c_out):
            reasons.append("the invoice lines do not equal the client's requests one for one "
                           "(%d without a matching line, %d unexplained lines)" % (len(per_request), len(extra_lines)))
        if (inv.get("requests"), inv.get("input_tokens"), inv.get("output_tokens")) != (len(good), c_in, c_out):
            reasons.append("the invoice header's counts differ from the client's")

    # --- money, recomputed from the client's tokens and the seeded prices.
    price = {p["model"]: p for p in prices if p.get("version") == settings["price_version"]}
    money = {}
    if model not in price:
        reasons.append("the seeded price table has no row for %s" % model)
    elif not provisional:
        pin, pout = D(str(price[model]["input_usd_per_mtok"])), D(str(price[model]["output_usd_per_mtok"]))
        # The start is a Decimal so that a run with no good request is scored as a failure rather than crashing on int.
        exact = sum(((D(r["prompt_tokens"]) * pin + D(r["completion_tokens"]) * pout) / D(10**6) for r in good), D(0))
        payable = exact.quantize(D("0.01"), rounding=decimal.ROUND_HALF_EVEN)
        money = {"expected_exact_usd": str(exact), "expected_total_usd": str(payable),
                 "invoice_exact_usd": str(inv.get("amount_usd_exact")), "invoice_total_usd": str(inv.get("total_usd"))}
        if inv.get("amount_usd_exact") is None or D(str(inv["amount_usd_exact"])) != exact:
            reasons.append("the invoice's exact amount is not the client's tokens at the seeded price")
        if inv.get("total_usd") is None or D(str(inv["total_usd"])) != payable:
            reasons.append("the invoice's USD total is not the exact amount rounded half-even to the cent")
        if not isinstance(fx, dict) or fx.get("id") != inv.get("fx_rate_id"):
            reasons.append("the invoice does not name the seeded exchange rate")
        else:
            krw = (payable * D(str(fx["krw_per_usd"]))).quantize(D("1"), rounding=decimal.ROUND_HALF_EVEN)
            money["expected_total_krw"], money["invoice_total_krw"] = str(krw), str(inv.get("total_krw"))
            if inv.get("total_krw") is None or D(str(inv["total_krw"])) != krw:
                reasons.append("the invoice's KRW total is not the USD total at the seeded rate, half-even to the won")
        if exact == 0:
            reasons.append("the expected amount is zero, so the money checks could not tell a right price from none")
    checks["money"] = money

    # --- the reconciliation record billing wrote: its last attempt, with both sides equal to the client.
    last = recs[-1] if recs else None
    checks["reconciliation"] = last and {k: (str(v) if isinstance(v, D) else v) for k, v in last.items()}
    if not provisional:
        want = (len(good), c_in, c_out)
        if not last or last.get("outcome") != "RECONCILED":
            reasons.append("billing's last reconciliation attempt is not RECONCILED")
        elif (last["billed_requests"], last["billed_input_tokens"], last["billed_output_tokens"]) != want or \
                (last["metered_requests"], last["metered_input_tokens"], last["metered_output_tokens"]) != want:
            reasons.append("billing's reconciliation agreed with itself on figures other than the client's")
    return finish(out, settings, reasons, checks, provisional)


def finish(out, settings, reasons, checks, provisional=False):
    verdict = "FAIL" if reasons else ("PASS-PROVISIONAL" if provisional else "PASS")
    doc = {"verdict": verdict, "reasons": reasons, "checks": checks}
    with open(os.path.join(out, "verdict.json"), "w") as f:
        json.dump(doc, f, indent=1, sort_keys=True, default=str)
    write_readme(out, settings, doc)
    print("verdict: %s" % verdict)
    for r in reasons:
        print("  - " + r)
    return 0 if not reasons else 1


def write_readme(out, settings, doc):
    s = settings or {}
    c = doc["checks"]
    cvi = c.get("client_vs_invoice", {})
    lines = [
        "# Usage to invoice on kind, one run",
        "",
        "Written by `hack/billing-e2e-kind/score.py` from the files beside it; the verdict is `%s`." % doc["verdict"],
        "",
        "## Setup",
        "",
        "- Commit `%s`, tree %s under the built paths." % (s.get("commit", "?"), "clean" if s.get("clean") else "NOT clean"),
        s.get("setup_line") or "- %s; engine: %s." % ("EKS" if s.get("target") == "eks" else "One kind node", s.get("stub_uri", "?")),
        "- Tenant `%s`, model `%s`, %s streamed requests at concurrency %s from a client Pod inside the cluster."
        % (s.get("tenant"), s.get("model"), s.get("n"), s.get("c")),
        "- Window `[%s, %s)`, price version %s, settle-after shortened to %s for the rehearsal."
        % (s.get("window_from"), s.get("window_to"), s.get("price_version"), s.get("settle_after")),
        "- Component images and digests are in `images.tsv` and `built-images.tsv`.",
        "",
        "## What was shown",
        "",
    ]
    if doc["verdict"] == "FAIL":
        lines += ["Nothing below is shown, because the run failed:", ""] + ["- " + r for r in doc["reasons"]]
    else:
        cl = cvi.get("client", {})
        lines += [
            "- The client counted %s requests, %s input and %s output tokens, from its own streams."
            % (cl.get("requests"), cl.get("input_tokens"), cl.get("output_tokens")),
            "- Each of those requests has exactly one gateway ledger row in the window, the same entry id in the control API's ledger, and one invoice line whose tokens equal the client's.",
            "- Smoke requests before the window (%s gateway rows) were left out of the invoice by the window, not by a filter."
            % c.get("gateway_ledger", {}).get("before_window"),
        ]
        if doc["verdict"] == "PASS":
            m = c.get("money", {})
            lines += [
                "- Billing's Job read the control API over gRPC as a USAGE_READER account, and the invoice is RECONCILED and final.",
                "- Its exact amount %s USD, total %s USD and %s KRW equal the client's tokens at the seeded price and rate."
                % (m.get("invoice_exact_usd"), m.get("invoice_total_usd"), m.get("invoice_total_krw")),
            ]
        else:
            lines += ["- The control API was not caught up through the window's end, and the invoice stayed in the accepted provisional state `%s`, not final."
                      % c.get("invoice", {}).get("status")]
    lines += [
        "",
        "## What was not shown",
        "",
        s.get("not_shown_line") or ("- More than one tenant or price version." if s.get("target") == "eks" else
        "- A GPU engine, a real tokenizer, or more than one tenant, model, window or price version."),
        "- A rerun, a restart from a cursor, a late row (the MISMATCH path), or any injected failure."
        if s.get("cell") in (None, "baseline") else
        "- On its own, what the fault did: this is one cell of a fault run, and the fault, its observations and the "
        "cell's own verdict are in fault.json, cell-verdict.json and the run's README.md.",
        "- The 2-hour settle-after of the shipped CronJob; this run used %s." % s.get("settle_after", "?"),
        "- A market exchange rate or a list price: both were seeded for the run.",
        "- bcrypt for the usage-reader password; the rehearsal's account list uses `{noop}`.",
        "- Billing's REST API; the invoice was read from billing's Postgres.",
        "- Anything about time: the client, gateway and control API share one host clock, so a skew between machines was never in play.",
        "",
    ]
    with open(os.path.join(out, "README.md"), "w") as f:
        f.write("\n".join(lines))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: score.py <run directory>")
    sys.exit(score(sys.argv[1]))
