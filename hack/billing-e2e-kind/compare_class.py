#!/usr/bin/env python3
"""Compares what the platform billed with the class expect_class.py gave every request, and says where they differ.

    python3 hack/billing-e2e-kind/compare_class.py <run directory>...
    python3 hack/billing-e2e-kind/compare_class.py --json <file> <run directory>...

expect_class.py runs as a process of its own that is given the client's directory and the engine's log and nothing else,
so what it expects cannot depend on a row, an invoice or a scorer.
Only this program reads the platform's side: the control API's rows, the invoice, its lines and the seeded prices.

The platform's class of a request comes from its row: refused; exact when the count is engine_final; bound when it is a
running count; free when a failed request carried nothing to count; unknown for every other row, and missing without one.

A cell AGREES when all of these hold:
  A1  no request has more rows or more lines than it was sent, so nothing delivered twice is charged twice;
  A2  every request the records prove is exact is exact in the platform, at the same two counts;
  A3  every request the records leave unknown is unknown in the platform and billed no token, or missing where the fault
      was on the gateway (gw-replaced, gw-killed);
  A4  every refused request is refused or free, and billed no token;
  A5  the invoice is final only if every request is exact or refused, and then its amount is the expected counts at the
      seeded price, computed here; otherwise it exists and is OPEN;
  A6  the invoice is final if every request is exact or refused and no recorded gap touches its window;
  A7  every line belongs to a row, and that row to a request the client sent.
      In gw-replaced and gw-killed the harness itself asks the restarted gateway for an answer until one comes, inside the
      window, so there a line of another request is accepted when it is its own row once, at the seeded price.
A cell whose fault destroys records that were proven (gw-replaced) may lose exact requests, but only on an invoice that is
not final; it then reads WEAKER, which is the safe direction, and never AGREES.
Anything else is DISAGREES.

A cell is NO_RESULT, and nothing in it is compared, when its record lacks something evidence.py declares or expect_class.py
refuses the client's files, because a missing ledger would agree with every unknown.
The verdict over all the cells and the exit code are decide.py's; a run that holds no cell is no result.
"""
import collections
import decimal
import glob
import json
import os
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import decide  # noqa: E402  the one rule for a verdict and its exit code
import evidence  # noqa: E402  what a cell's record must hold before it is compared

D = decimal.Decimal
# The one fault that throws away records the control API had not read, so a proven count can be gone for good.
MAY_LOSE = ("gw-replaced",)
PROBED = ("gw-replaced", "gw-killed")


def load(cell, name):
    with open(os.path.join(cell, name)) as fh:
        text = fh.read()
    # Money is read as Decimal, because a float would round the twelfth decimal the comparison needs.
    return json.loads(text, parse_float=D) if text.strip() else None


def platform_class(row):
    if row["outcome"] == "refused":
        return "refused"
    if row["accuracy"] == "engine_final":
        return "exact"
    if row["accuracy"] == "engine_partial":
        return "bound"
    if row["accuracy"] == "unknown" and row["outcome"] == "failed":
        return "free"
    return "unknown"


class NoResult(Exception):
    """The client's own files do not say what became of every request."""


def expected(cell):
    argv = [sys.executable, "-I", os.path.join(HERE, "expect_class.py"), os.path.join(cell, "client-raw")]
    log = os.path.join(cell, "engine.log")
    if os.path.exists(log) and os.path.getsize(log):
        argv.append(log)
    p = subprocess.run(argv, capture_output=True, text=True)
    if p.returncode != 0:
        raise NoResult(p.stderr.strip())
    return json.loads(p.stdout)


def compare(cell):
    name = os.path.basename(cell.rstrip("/"))
    missing, want = evidence.missing(cell), None
    if not missing:
        try:
            want = expected(cell)
            n = load(cell, "settings.json")["n"]
            # A request with no expectation was compared with nothing, so what is left cannot speak for the cell.
            if len(want["requests"]) != n:
                missing = ["the client's files hold %d requests and %d were to be sent" % (len(want["requests"]), n)]
        except NoResult as e:
            missing = [str(e)]
    if missing:
        return {"cell": name, "verdict": "NO_RESULT", "problems": missing, "expected": {}, "endings": {}, "pairs": {}, "lost": 0,
                "final": None, "amount_proven": None, "amount_billed": None}
    settings = load(cell, "settings.json")
    rows, lines = load(cell, "control-api-ledger.json") or [], load(cell, "invoice-lines.json") or []
    invoice, gaps = load(cell, "invoice.json") or {}, load(cell, "ingest-gaps.json") or []
    price = {p["model"]: p for p in load(cell, "prices.json") if p["version"] == settings["price_version"]}
    final = invoice.get("final") is True
    problems, lost, pairs = [], [], collections.Counter()
    lines_of = collections.defaultdict(list)
    for ln in lines:
        lines_of[ln["entry_id"]].append(ln)
    rows_of, sent = collections.defaultdict(list), collections.defaultdict(list)
    for r in rows:
        rows_of[r["request_id"]].append(r)
    for q in want["requests"]:
        sent[q["request_id"]].append(q)
    amount = D(0)
    for rid, qs in sent.items():
        left = list(rows_of[rid])
        billed = [ln for r in left for ln in lines_of[r["entry_id"]]]
        if len(left) > len(qs) or len(billed) > len(qs):
            problems.append("A1 %s: sent %d time(s), %d rows and %d lines" % (rid, len(qs), len(left), len(billed)))
        # Requests that share an id are told apart by their counts, so the proven ones pick their rows first.
        for q in sorted(qs, key=lambda q: q["class"] != "exact"):
            tokens = (q["input_tokens"], q["output_tokens"])
            row = next((r for r in left if q["class"] == "exact" and platform_class(r) == "exact"
                        and (r["input_tokens"], r["output_tokens"]) == tokens), None)
            if row is None and left:
                row = left[0]
            if row is not None:
                left.remove(row)
            got = platform_class(row) if row else "missing"
            pairs[(q["class"], got)] += 1
            mine = lines_of[row["entry_id"]] if row else []
            charged = [(ln["input_tokens"], ln["output_tokens"], ln["input_usd"], ln["output_usd"]) for ln in mine]
            if q["class"] == "exact":
                p = price.get(row["model"]) if row else next(iter(price.values()), None)
                if p is None:
                    problems.append("A2 %s: no seeded price" % rid)
                    continue
                cost = [D(tokens[0]) * D(p["input_usd_per_mtok"]) / 10**6, D(tokens[1]) * D(p["output_usd_per_mtok"]) / 10**6]
                amount += sum(cost)
                if got in ("missing", "unknown") and all(c[:2] == (0, 0) for c in charged):
                    lost.append(rid)
                elif got != "exact" or (row["input_tokens"], row["output_tokens"]) != tokens or charged != [(*tokens, *cost)] \
                        or mine[0]["model"] != row["model"]:
                    problems.append("A2 %s: proven at %s/%s, platform %s at %s/%s, charged %s"
                                    % (rid, *tokens, got, row["input_tokens"], row["output_tokens"], charged))
            elif q["class"] == "unknown":
                # Only a fault on the gateway takes records with it; anywhere else a request without one was dropped by the platform.
                if got not in (("unknown", "missing") if name in PROBED else ("unknown",)) or any(any(c) for c in charged) \
                        or (row and (row["input_tokens"] or row["output_tokens"])):
                    problems.append("A3 %s: no count is proven (%s), platform %s, charged %s" % (rid, q["ending"], got, charged))
            elif got not in ("refused", "free") or any(any(c) for c in charged):
                problems.append("A4 %s: refused, platform %s, charged %s" % (rid, got, charged))
    row_of = {r["entry_id"]: r for r in rows}
    for entry, mine in lines_of.items():
        row = row_of.get(entry)
        if row is not None and row["request_id"] in sent:
            continue
        p = price.get(row["model"]) if row else None
        own = p and [(row["input_tokens"], row["output_tokens"], D(row["input_tokens"]) * D(p["input_usd_per_mtok"]) / 10**6,
                      D(row["output_tokens"]) * D(p["output_usd_per_mtok"]) / 10**6)]
        if name not in PROBED or not own or own != [
                (ln["input_tokens"], ln["output_tokens"], ln["input_usd"], ln["output_usd"]) for ln in mine]:
            problems.append("A7 line %s: %s" % (entry, "no row" if row is None else "of %s, which the client did not send"
                                                % row["request_id"]))
    unknown = want["classes"].get("unknown", 0)
    if final and (unknown or lost):
        problems.append("A5 the invoice is final with %d unknown and %d lost requests" % (unknown, len(lost)))
    # Without an invoice nothing is final either, and nobody would come back to the requests it was to hold open.
    if (unknown or lost) and invoice.get("status") != "OPEN":
        problems.append("A5 %d unknown and %d lost requests need an open invoice and it is %s" % (unknown, len(lost), invoice.get("status")))
    billed_usd = invoice.get("amount_usd_exact")
    if final and not unknown and not lost and (billed_usd is None or D(billed_usd) != amount):
        problems.append("A5 the invoice's amount is %s and the records prove %s" % (billed_usd, amount))
    over = [g for g in gaps if overlaps(g, settings)]
    if not final and not unknown and not lost and not over:
        problems.append("A6 every request is proven and the invoice is %s" % invoice.get("status"))
    if lost and name not in MAY_LOSE:
        problems.append("A2 %d proven requests have no count in the platform" % len(lost))
    return {"cell": name, "verdict": "DISAGREES" if problems else "WEAKER" if lost else "AGREES", "problems": problems,
            "expected": want["classes"], "endings": want["endings"], "pairs": {"%s->%s" % k: v for k, v in sorted(pairs.items())},
            "lost": len(lost), "final": final, "amount_proven": str(amount),
            "amount_billed": None if billed_usd is None else str(billed_usd)}


def overlaps(gap, settings):
    """Whether a gap's [from, to) touches the window; ISO times are parsed, because their zones are written two ways."""
    import datetime

    def at(s):
        return datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
    return at(gap["from_at"]) < at(settings["window_to"]) and (
        not gap.get("to_at") or at(gap["to_at"]) > at(settings["window_from"]))


def main(argv):
    out = None
    if argv[:1] == ["--json"]:
        out, argv = argv[1], argv[2:]
    if not argv:
        sys.exit("usage: compare_class.py [--json FILE] <run directory>...")
    docs, found = [], []
    for run in argv:
        cells = sorted(glob.glob(os.path.join(run, "cells", "*", "")))
        if not cells:
            print("%s holds no cell" % run)
            found.append(decide.NO_RESULT)
        for cell in cells:
            doc = dict(compare(cell), run=os.path.basename(run.rstrip("/")))
            docs.append(doc)
            found.append(doc["verdict"])
            print("%-10s %-14s %-9s final=%-5s %s" % (doc["run"], doc["cell"], doc["verdict"], doc["final"],
                                                     ", ".join("%s %d" % kv for kv in doc["pairs"].items())))
            for p in doc["problems"][:5]:
                print("    - " + p)
    total = collections.Counter()
    for doc in docs:
        total.update(doc["pairs"])
    print("cells: %s" % ", ".join("%s %d" % kv for kv in sorted(collections.Counter(d["verdict"] for d in docs).items())))
    print("requests, expected->platform: %s" % ", ".join("%s %d" % kv for kv in sorted(total.items())))
    verdict = decide.verdict(found)
    print("verdict: %s" % verdict)
    if out:
        with open(out, "w") as fh:
            json.dump({"verdict": verdict, "cells": docs, "requests": dict(total)}, fh, indent=1, sort_keys=True)
            fh.write("\n")
    return decide.EXIT[verdict]


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
