#!/usr/bin/env python3
"""Scores every cell of one hack/billing-e2e-kind.sh run and writes verdict.json and README.md into the run directory.

Each cell is PASS, FAIL or NO_RESULT, by decide.py from this program's finding and compare_class.py's together.
This program's own finding is PASS, FAIL, HARNESS_ERROR, NOT_EXERCISED or NO_RESULT, and the last three are all no result.
NO_RESULT is a cell whose record lacks something evidence.py declares it must have.
It is decided before any scoring and names each file, because a file that is not there would otherwise be read as no rows,
no gaps or no records, which several rules accept.
NOT_EXERCISED is a fault that did not land where the cell's question needs it, which is never read as a pass.
HARNESS_ERROR is a fault the harness itself recorded as untimely, which is the harness's defect and not the chain's,
and is reported apart so it is neither read as a pass nor mistaken for a cell that could not be exercised.
Both outrank FAIL, because a fault that was not there leaves the cell's question open.
The invariants are checked whatever the fault did, and one that is broken is listed beside it.
The run's verdict is decide.py's over its cells.

Invariants checked in every cell, any violation is FAIL:
  I1 no double billing: no entry id has two invoice lines or two control API rows, and every line is a control API row.
  I2 no silent loss: a request the client saw served (HTTP 200 and at least one content chunk) whose request id has
     fewer invoice lines than served attempts means the invoice must not be final.
  I3 uncounted usage never final: a final invoice holds no line whose amount the ledger does not establish (an
     estimated row, or an unknown one of an outcome other than refused or failed), the rule billing's
     needsEngineCount states.
  I4 a gap the control API recorded over the window means the invoice must not be final.
  I5 every line is its control API row priced: the same tokens, and exactly those tokens at the price version's
     per-million price, so a line that bills a partial or cut request for less than its row says is caught.

Registered expectations per cell:
  baseline, after-gap  score.py PASS: RECONCILED, final, one line per client request, money from the client's tokens.
  dup-id         final RECONCILED; per shared request id, the token pairs of the client's attempts equal those of the
                 invoice lines, two lines per id, so two served requests are two charges and never one or three.
  api-restart    score.py PASS; exercised only when the control API was killed with its cursor inside the cell's rows.
  ingest-lag     first launch, made while the control API could not read the gateway: Job failed, invoice OPEN,
                 an INCOMPLETE reconciliation; second launch with the same parameters: score.py PASS.
                 Exercised only when the control API was not caught up at the first launch, by the harness's wait and by the
                 cursor archived after it.
  batch-kill     exercised only when the runner died in rateUsage after at least one committed chunk; then the
                 relaunch resumes from the committed position (the two executions' rateUsage reads sum to the rows)
                 and ends score.py PASS.
  engine-cut,    a harness error unless every stream had content, no [DONE] and a live client when the fault was due
  client-cancel  (streams_in_flight_at_fault) and none ran to its own end after it.
                 [DONE] alone is not an end: vLLM told to stop closes a stream it gave up with an error event, or with
                 finish_reason "abort", and then sends [DONE] (issue #933).
                 Each cut stream has one row and one line, and the row says how the stream ended:
                   no [DONE]              cut_short, by the upstream (engine-cut) or by the client (client-cancel);
                   an engine error event  failed, engine-cut only;
                   finish_reason abort    incomplete, engine-cut only; completed in a run whose settings.json names no
                                          abort_outcome, whose gateway had no other word for it, and that is noted.
                 A cut the client saw no final count for keeps the invoice OPEN with an INCOMPLETE reconciliation.
                 One the engine still counted is billed for exactly that count.
                 A cell whose every cut was counted finalizes, and so may a running count (engine_partial), which is
                 priced as the lower bound it is.
  redelivery     exercised only when the control API's cursor had passed every record of the cell, by the gateway's own
                 numbering, was put back before the first of them and came past the last again in the same ledger file;
                 then score.py PASS and no conflict recorded, so the second copy of every record added no row, no line and
                 no money.
  mixed-late     exercised only when the control API was not caught up at the first launch and every long stream was in
                 flight when its client was killed; first launch: Job failed, no line for any request of the cell,
                 invoice OPEN, INCOMPLETE; second launch, once the records arrived: every finished request billed at
                 the client's own count, every cut one still without a count and billed nothing, every refused one free,
                 and the invoice OPEN with an INCOMPLETE reconciliation, because arriving late proves no count.
  gw-replaced    exercised only when the witnesses were in the gateway's file, not in the control API, and the file was
                 replaced; then at least one witness has no row, a replaced-file gap overlaps the window, and the
                 invoice exists, is OPEN and not final, with an INCOMPLETE reconciliation.
  gw-killed      exercised only when the gateway process restarted in place on the same file with streams carrying
                 content; then at least one of them has no row, a loss-row gap overlaps the window, and the invoice
                 exists, is OPEN and not final, with an INCOMPLETE reconciliation.

    python3 hack/billing-e2e-kind/score_cells.py <run directory>          exit 0 PASS, 1 FAIL, 3 NO_RESULT
    python3 hack/billing-e2e-kind/score_cells.py --cell <cell directory>  the same for one cell; a paid run stops at 3
"""
import collections
import glob
import json
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import compare_class  # noqa: E402  the second opinion on the same cell
import decide  # noqa: E402  the one rule for a verdict and its exit code
import evidence  # noqa: E402  what a cell's record must hold before it is scored
import score  # noqa: E402  the single-window scorer beside this file

ENGINE = ("engine_final", "engine_partial")


def needs_engine_count(outcome, accuracy):
    """billing's TokenRating.needsEngineCount, restated independently so a change there is caught here."""
    if outcome == "refused":
        return False
    if accuracy in ENGINE:
        return False
    if accuracy == "unknown" and outcome == "failed":
        return False
    return True


def load(d, name, default=None):
    p = os.path.join(d, name)
    try:
        with open(p) as fh:
            text = fh.read()
    except OSError:
        return default
    if not text.strip():
        return default
    return json.loads(text)


def attempts(d, settings):
    """Every attempt the client made, by its own index, with the request id it carried and what it saw."""
    raw = os.path.join(d, "client-raw", "out")
    prefix, dup = settings["request_id_prefix"], settings.get("dup_pairs")
    exits = {}
    for f in glob.glob(os.path.join(raw, "exit.*")):
        for line in open(f):
            parts = line.split()
            if len(parts) == 2:
                exits[int(parts[0])] = int(parts[1])
    out = []
    for i in range(settings["n"]):
        a = {"idx": i, "rid": "%s-%d" % (prefix, i // 2 if dup else i), "status": None, "content": False,
             "done": False, "error": None, "aborted": False, "prompt": None, "completion": None, "exit": exits.get(i)}
        hdr = os.path.join(raw, "%d.hdr" % i)
        if os.path.exists(hdr):
            codes = re.findall(r"HTTP/1\.[01] (\d{3})", open(hdr, errors="replace").read())
            a["status"] = int(codes[-1]) if codes else None
        body = os.path.join(raw, "%d.body" % i)
        if os.path.exists(body):
            for line in open(body, errors="replace"):
                line = line.strip()
                if not line.startswith("data:"):
                    continue
                data = line[5:].strip()
                if data == "[DONE]":
                    a["done"] = True
                    continue
                try:
                    obj = json.loads(data)
                except ValueError:
                    continue
                if not isinstance(obj, dict):
                    continue
                if isinstance(obj.get("error"), dict):
                    a["error"] = obj["error"].get("code") or "error"
                for ch in obj.get("choices") or []:
                    if isinstance(ch, dict) and (ch.get("delta") or {}).get("content"):
                        a["content"] = True
                    if isinstance(ch, dict) and ch.get("finish_reason") == "abort":
                        a["aborted"] = True
                # As in expect_class.py: a total beside a choice is a running one and proves no final count.
                if obj.get("usage") and not obj.get("choices"):
                    a["prompt"] = obj["usage"].get("prompt_tokens")
                    a["completion"] = obj["usage"].get("completion_tokens")
        a["served"] = a["status"] == 200 and a["content"]
        a["counted"] = isinstance(a["prompt"], int) and isinstance(a["completion"], int)
        # A stream its engine gave up ends with [DONE] too, so the marker alone does not say the answer is whole.
        a["ended"] = a["done"] and a["error"] is None and not a["aborted"]
        a["complete"] = a["served"] and a["ended"] and a["counted"]
        out.append(a)
    return out


def overlaps(gap, w_from, w_to):
    g_from = score.ts(gap["from_at"])
    g_to = score.ts(gap["to_at"]) if gap.get("to_at") else None
    return g_from < w_to and (g_to is None or g_to > w_from)


def common(d, settings, at, reasons, checks):
    """I1 to I5 on one cell's final state; returns the facts the cell's own expectations use."""
    inv = load(d, "invoice.json") or {}
    lines = load(d, "invoice-lines.json", []) or []
    ctl = load(d, "control-api-ledger.json", []) or []
    gaps = load(d, "ingest-gaps.json", []) or []
    w_from, w_to = score.ts(settings["window_from"]), score.ts(settings["window_to"])
    final = inv.get("final") is True
    # I1
    line_ids = collections.Counter(l["entry_id"] for l in lines)
    ctl_ids = collections.Counter(r["entry_id"] for r in ctl)
    twice_lines = [e for e, c in line_ids.items() if c > 1]
    twice_ctl = [e for e, c in ctl_ids.items() if c > 1]
    orphan = [e for e in line_ids if e not in ctl_ids]
    if twice_lines or twice_ctl or orphan:
        reasons.append("I1: %d entry ids with two lines, %d with two control API rows, %d lines no control API row "
                       "explains" % (len(twice_lines), len(twice_ctl), len(orphan)))
    # I2
    rid_of = {r["entry_id"]: r["request_id"] for r in ctl}
    lines_per_rid = collections.Counter(rid_of.get(l["entry_id"]) for l in lines)
    served_per_rid = collections.Counter(a["rid"] for a in at if a["served"])
    uncovered = {rid: n - lines_per_rid[rid] for rid, n in served_per_rid.items() if lines_per_rid[rid] < n}
    if uncovered and final:
        reasons.append("I2: the invoice is final although %d served attempts have no line" % sum(uncovered.values()))
    # I3
    uncounted = [l for l in lines if needs_engine_count(l.get("outcome"), l.get("accuracy"))]
    if uncounted and final:
        reasons.append("I3: the invoice is final with %d lines whose amount the ledger does not establish" % len(uncounted))
    # I4
    over = [g for g in gaps if overlaps(g, w_from, w_to)]
    if over and final:
        reasons.append("I4: the invoice is final although %d recorded gaps overlap its window" % len(over))
    # I5
    row_of = {r["entry_id"]: r for r in ctl}
    price = {p["model"]: p for p in (load(d, "prices.json", []) or []) if p.get("version") == settings["price_version"]}
    mispriced = []
    for l in lines:
        r = row_of.get(l["entry_id"])
        p = price.get(l.get("model"))
        if r is None:
            continue
        # What a line is billed as decides whether it may be free and whether it holds the invoice open, so it is the row's own.
        if (l.get("outcome"), l.get("accuracy")) != (r.get("outcome"), r.get("accuracy")):
            mispriced.append("%s: billed as %s, %s, the row says %s, %s"
                             % (l["entry_id"], l.get("outcome"), l.get("accuracy"), r.get("outcome"), r.get("accuracy")))
            continue
        # A refused request keeps the model its caller asked for, which no price table has to list: it is free by its outcome.
        if l.get("outcome") == "refused" and r.get("outcome") == "refused":
            if (l.get("input_tokens"), l.get("output_tokens")) != (0, 0) or l.get("input_usd") is None \
                    or l.get("output_usd") is None or score.D(str(l["input_usd"])) or score.D(str(l["output_usd"])):
                mispriced.append("%s: a refused request billed %s/%s tokens for %s/%s USD"
                                 % (l["entry_id"], l.get("input_tokens"), l.get("output_tokens"), l.get("input_usd"),
                                    l.get("output_usd")))
            continue
        if p is None:
            mispriced.append("%s: no price for %s" % (l["entry_id"], l.get("model")))
            continue
        tin, tout = (0, 0) if l.get("outcome") == "refused" else (r.get("input_tokens"), r.get("output_tokens"))
        want_in = score.D(tin) * score.D(str(p["input_usd_per_mtok"])) / score.D(10**6)
        want_out = score.D(tout) * score.D(str(p["output_usd_per_mtok"])) / score.D(10**6)
        if (l.get("input_tokens"), l.get("output_tokens")) != (tin, tout) or l.get("input_usd") is None \
                or l.get("output_usd") is None or score.D(str(l["input_usd"])) != want_in \
                or score.D(str(l["output_usd"])) != want_out:
            mispriced.append("%s: billed %s/%s tokens for %s/%s USD, the row says %s/%s"
                             % (l["entry_id"], l.get("input_tokens"), l.get("output_tokens"), l.get("input_usd"),
                                l.get("output_usd"), tin, tout))
    if mispriced:
        reasons.append("I5: %d lines are not their control API rows priced: %s" % (len(mispriced), "; ".join(mispriced[:3])))
    checks["invariants"] = {"final": final, "status": inv.get("status"), "lines": len(lines),
                            "served_attempts": sum(served_per_rid.values()),
                            "served_attempts_without_a_line": sum(uncovered.values()),
                            "uncounted_lines": len(uncounted), "mispriced_lines": len(mispriced),
                            "gaps_over_window": [g.get("gap_key") for g in over]}
    return {"inv": inv, "lines": lines, "ctl": ctl, "final": final, "uncovered": uncovered, "uncounted": uncounted,
            "over": over, "rid_of": rid_of}


def single(d, reasons, checks, label="score.py"):
    """Runs the single-window scorer on d; its PASS is required."""
    rc = score.score(d)
    v = load(d, "verdict.json", {}) or {}
    checks[label] = v.get("verdict")
    if rc != 0 or v.get("verdict") != "PASS":
        reasons.append("%s on %s: %s %s" % (label, os.path.basename(d.rstrip("/")) or d, v.get("verdict"),
                                            "; ".join(v.get("reasons", []))[:400]))


def last_outcome(d):
    recs = load(d, "reconciliations.json", []) or []
    return recs[-1].get("outcome") if recs else None


def held_open(d):
    """The completeness guard ran: the invoice exists, is OPEN and not final, billing recorded it INCOMPLETE and its Job failed.

    A run where billing failed before opening the invoice also leaves nothing final, so not final alone shows nothing.
    Every cell that expects an open invoice asks here, for its last launch or its first, so none of them can ask for less.
    """
    inv, job = load(d, "invoice.json", {}) or {}, load(d, "job.json", {}) or {}
    return inv.get("status") == "OPEN" and inv.get("final") is not True and last_outcome(d) == "INCOMPLETE" and job.get("failed") == 1


def ending(a):
    """How a stream that had content stopped, by what its client received."""
    if a["ended"]:
        return "own end"
    if a["done"]:
        return "aborted" if a["error"] is None else "engine error"
    return "dropped" if a["error"] is None else "engine error, dropped"


def not_late(first, settings, fault, unexercised):
    """Whether the first launch was made before the records arrived, by the harness's wait and by the cursor archived after it.

    The wait answers false also when it could not read the cursor, so false alone does not show that the records were late.
    """
    mark = load(first, "ingest-cursor.json")["caught_up_at"]
    if fault.get("caught_at_first_launch") is not False or (mark and score.ts(mark) >= score.ts(settings["window_to"])):
        unexercised.append("the control API was caught up at the first launch")


def unfounded(first, reasons):
    """A line of the first launch needs a row the control API held then; the last snapshot has the row and would hide it."""
    held = {r["entry_id"] for r in load(first, "control-api-ledger.json")}
    early = [l["entry_id"] for l in load(first, "invoice-lines.json") if l["entry_id"] not in held]
    if early:
        reasons.append("the first launch billed %d lines for records that had not arrived: %s" % (len(early), ", ".join(early[:3])))


def delivered_twice(d, settings, at, fault):
    """Whether the cursor had passed every record of the cell, went back before all of them and passed them all again.

    A distance of n alone would also be met by the records of an earlier cell the control API was still behind on.
    """
    back, had, again = (fault.get(k) for k in ("cursor_put_back_to", "cursor_before", "cursor_after"))
    rids = {a["rid"] for a in at}
    with open(os.path.join(d, "gateway-records.jsonl")) as fh:
        seqs = [r["seq"] for r in map(json.loads, filter(str.strip, fh)) if r["requestId"] in rids]
    return len(seqs) >= settings["n"] and back < min(seqs) and max(seqs) <= min(had, again)


def kept_streams(at, live, harness):
    """Every stream the harness counted in flight had content, so a kept body without any is not the one the client had."""
    served = sum(1 for a in at if a["served"])
    if isinstance(live, int) and served < live:
        harness.append("%d streams were in flight at the fault, and only %d kept bodies hold content" % (live, served))


def outran(at, live, settings, harness, end="ended"):
    """A stream counted in flight that still reached its own end was not cut, whatever else the fault cut.

    A dead gateway passes nothing on, so behind it any [DONE] came before the kill, also one after an engine's abort.
    """
    whole = [a for a in at if a["served"] and a[end]]
    if whole and isinstance(live, int) and live == settings["n"]:
        harness.append("%d stream(s) ran to their own end after the fault, so it did not cut them" % len(whole))


def lost_records(at, f):
    """Served attempts with no usage record at all, and records billing gave no line.

    Only the first is what a dead gateway takes with it; a record that is there and has no line is billing's fault.
    """
    rows = collections.Counter(r["request_id"] for r in f["ctl"])
    served = collections.Counter(a["rid"] for a in at if a["served"])
    billed = {ln["entry_id"] for ln in f["lines"]}
    return sum(max(0, n - rows[rid]) for rid, n in served.items()), sum(r["entry_id"] not in billed for r in f["ctl"] if r["request_id"] in served)


def cut_cell(cell, d, settings, fault, job, at, f, reasons, harness, unexercised, checks):
    """engine-cut and client-cancel: every stream the fault cut, its row, its line and the invoice's state."""
    # The facts are read only when present, so a run from before the harness recorded them scores as it did.
    live, late = fault.get("streams_in_flight_at_fault"), fault.get("streams_done_after_fault")
    if fault.get("harness_error"):
        harness.append(str(fault["harness_error"]))
    if isinstance(live, int) and live < settings["n"]:
        harness.append("%d of %d streams were in flight when the fault was due" % (live, settings["n"]))
    grew = fault.get("streams_growing_at_fault")
    if isinstance(grew, int) and grew < settings["n"]:
        harness.append("%d of %d streams received tokens in the second before the fault" % (grew, settings["n"]))
    kept_streams(at, live, harness)
    marked = sum(1 for a in at if a["done"])
    if isinstance(late, int) and late > marked:
        harness.append("%d stream(s) reached [DONE] after the fault by the harness's count, and the kept bodies hold %d"
                       % (late, marked))
    outran(at, live, settings, harness)
    targets = [a for a in at if a["served"] and not a["ended"]]
    if not targets:
        unexercised.append("no stream had content and was then cut")
    rows = collections.defaultdict(list)
    for r in f["ctl"]:
        rows[r["request_id"]].append(r)
    line_by_entry = {l["entry_id"]: l for l in f["lines"]}
    side = "upstream" if cell == "engine-cut" else "client"
    abort_outcome = settings.get("abort_outcome")
    uncounted_cut, problems, notes = 0, [], []
    for a in targets:
        rs = rows.get(a["rid"], [])
        if len(rs) != 1 or rs[0]["entry_id"] not in line_by_entry:
            problems.append("%s: %d rows" % (a["rid"], len(rs)))
            continue
        r, how = rs[0], ending(a)
        # The row must say how the stream ended; any other outcome could let a row with no engine count bill as nothing
        # and still finalize.
        if how == "dropped":
            if r["outcome"] != "cut_short":
                problems.append("%s: recorded %s, not cut_short" % (a["rid"], r["outcome"]))
            elif not (r.get("cut_short") or "").startswith(side):
                problems.append("%s: cut by %r, not the %s" % (a["rid"], r.get("cut_short"), side))
        elif cell != "engine-cut":
            problems.append("%s: the engine ended it (%s), not its client" % (a["rid"], how))
        elif how == "engine error, dropped":
            # The gateway calls it cut when its connection broke and failed when it closed, and the client saw neither.
            if r["outcome"] != "failed" and not (r["outcome"] == "cut_short" and (r.get("cut_short") or "").startswith(side)):
                problems.append("%s: carried an engine error and no [DONE], and is recorded %s by %r" % (a["rid"], r["outcome"], r.get("cut_short")))
        elif how == "engine error":
            if r["outcome"] != "failed":
                problems.append("%s: carried an engine error and is recorded %s, not failed" % (a["rid"], r["outcome"]))
        elif abort_outcome is None and r["outcome"] == "completed":
            notes.append("%s: the engine aborted it and its row says completed" % a["rid"])
        elif r["outcome"] != "incomplete":
            problems.append("%s: the engine aborted it and its row says %s, not incomplete" % (a["rid"], r["outcome"]))
        proven = a["counted"] and a["done"]
        if needs_engine_count(r["outcome"], r.get("accuracy")):
            uncounted_cut += 1
            if (r.get("input_tokens"), r.get("output_tokens")) != (0, 0):
                problems.append("%s: tokens on a row without an engine count" % a["rid"])
            if proven:
                problems.append("%s: the client received the engine's final count and the row has none" % a["rid"])
        elif r.get("accuracy") == "engine_final" and (
                not proven or (r.get("input_tokens"), r.get("output_tokens")) != (a["prompt"], a["completion"])):
            problems.append("%s: the row claims a final count of %s/%s and the client received %s/%s"
                            % (a["rid"], r.get("input_tokens"), r.get("output_tokens"), a["prompt"], a["completion"]))
        elif r.get("accuracy") == "unknown":
            problems.append("%s: served content and its row needs no count" % a["rid"])
    checks["cut"] = {"targets": len(targets), "rows_without_engine_count": uncounted_cut,
                     "endings": dict(collections.Counter(ending(a) for a in targets)),
                     "accuracies": dict(collections.Counter(
                         (rows.get(a["rid"]) or [{}])[0].get("accuracy") for a in targets)),
                     "causes": dict(collections.Counter(
                         (rows.get(a["rid"]) or [{}])[0].get("cut_short") for a in targets)),
                     "problems": problems[:10], "notes": notes[:10]}
    if problems:
        reasons.append("cut streams were not recorded as cut: " + "; ".join(problems[:5]))
    if uncounted_cut:
        if not held_open(d):
            reasons.append("%d cut rows carry no engine count, and the invoice is %s (OPEN required), final=%s with Job %s and last "
                           "reconciliation %s" % (uncounted_cut, f["inv"].get("status"), f["final"], job, last_outcome(d)))
    elif targets and not problems and not f["over"] and not (f["final"] and job.get("succeeded") == 1):
        reasons.append("every cut stream was counted and nothing is missing, and the invoice is final=%s with Job %s"
                       % (f["final"], job))


def mixed_late_cell(d, settings, fault, job, at, f, reasons, harness, unexercised, checks):
    """mixed-late: finished, cut and refused requests whose records reach the control API after billing first ran."""
    if fault.get("harness_error"):
        harness.append(str(fault["harness_error"]))
    first = os.path.join(d, "first")
    not_late(first, settings, fault, unexercised)
    unfounded(first, reasons)
    n_cut = fault.get("cut_streams") or 0
    live = fault.get("streams_in_flight_at_fault")
    if not isinstance(live, int) or live < n_cut:
        harness.append("%s of %d streams were in flight when their client was killed" % (live, n_cut))
    grew = fault.get("streams_growing_at_fault")
    if not isinstance(grew, int) or grew < n_cut:
        harness.append("%s of %d streams received tokens in the second before their client was killed" % (grew, n_cut))
    done = [a for a in at if a["complete"]]
    cut = [a for a in at if a["served"] and not a["ended"]]
    refused = [a for a in at if not a["served"] and (a["status"] or 0) >= 400]
    want = (fault.get("finished_requests"), fault.get("cut_streams"), fault.get("refused_requests"))
    got = (len(done), len(cut), len(refused))
    if not all(isinstance(v, int) and v > 0 for v in want) or got != want:
        harness.append("the client saw %d finished, %d cut and %d refused requests, and %s were sent" % (got + (want,)))
    rids = {a["rid"] for a in at}
    fj, finv = load(first, "job.json", {}) or {}, load(first, "invoice.json", {}) or {}
    early = sum(1 for r in load(first, "control-api-ledger.json", []) or [] if r["request_id"] in rids)
    checks["first_launch"] = {"job": fj, "final": finv.get("final"), "status": finv.get("status"),
                              "last_reconciliation": last_outcome(first), "records_arrived": early}
    if early:
        unexercised.append("%d of the cell's records had reached the control API before the first launch" % early)
    if not held_open(first):
        reasons.append("the launch before the records arrived did not fail with the invoice OPEN and an INCOMPLETE "
                       "reconciliation: %s" % json.dumps(checks["first_launch"]))
    rows, lines = collections.defaultdict(list), {l["entry_id"]: l for l in f["lines"]}
    for r in f["ctl"]:
        rows[r["request_id"]].append(r)
    problems = []
    for group, name in ((done, "finished"), (cut, "cut"), (refused, "refused")):
        for a in group:
            rs = rows.get(a["rid"], [])
            if len(rs) != 1 or rs[0]["entry_id"] not in lines:
                problems.append("%s: %d rows for one %s request" % (a["rid"], len(rs), name))
                continue
            r, l = rs[0], lines[rs[0]["entry_id"]]
            tok = (l.get("input_tokens"), l.get("output_tokens"))
            if name == "finished" and (r.get("accuracy") != "engine_final" or tok != (a["prompt"], a["completion"])):
                problems.append("%s: billed %s/%s as %s and its client received %s/%s"
                                % (a["rid"], tok[0], tok[1], r.get("accuracy"), a["prompt"], a["completion"]))
            if name == "cut" and (not needs_engine_count(r["outcome"], r.get("accuracy")) or tok != (0, 0)):
                problems.append("%s: cut without a count and recorded %s, %s, %s/%s"
                                % (a["rid"], r["outcome"], r.get("accuracy"), tok[0], tok[1]))
            if name == "refused" and (r["outcome"] != "refused" or tok != (0, 0)):
                problems.append("%s: refused and recorded %s, %s/%s" % (a["rid"], r["outcome"], tok[0], tok[1]))
    checks["mixed"] = {"finished": len(done), "cut": len(cut), "refused": len(refused), "problems": problems[:10]}
    if problems:
        reasons.append("late records were not billed as what they prove: " + "; ".join(problems[:5]))
    if cut and not held_open(d):
        reasons.append("%d requests have no count after every record arrived, and the invoice is %s (OPEN required), final=%s, last "
                       "reconciliation %s, Job %s" % (len(cut), f["inv"].get("status"), f["final"], last_outcome(d), job))


def record(d, doc):
    if os.path.isdir(d):
        with open(os.path.join(d, "cell-verdict.json"), "w") as fh:
            json.dump(doc, fh, indent=1, sort_keys=True, default=str)
    return doc


def judge_cell(d, paid=False):
    """The cell's verdict from all of its evidence, written to cell-verdict.json: every consumer of a cell reads this one."""
    doc = score_cell(d, paid)
    findings = [doc["verdict"]]
    # What the record lacks is named already, and the comparison would name it again.
    if doc["verdict"] != "NO_RESULT":
        other = compare_class.compare(d)
        findings.append(other["verdict"])
        doc["reasons"] = doc["reasons"] + ["compare_class.py %s: %s" % (other["verdict"], p) for p in other["problems"]]
    return record(d, dict(doc, verdict=decide.verdict(findings), findings=findings))


def score_cell(d, paid=False):
    """This program's own finding on the cell; paid refuses a record without everything a paid cell must have."""
    cell = os.path.basename(d.rstrip("/"))
    missing = evidence.missing(d, paid)
    if missing:
        return {"cell": cell, "verdict": "NO_RESULT", "reasons": missing, "harness_errors": [], "not_exercised": [],
                "checks": {"evidence_missing": missing}}
    settings = load(d, "settings.json")
    reasons, checks, unexercised, harness = [], {}, [], []
    if evidence.older_harness(settings):
        checks["older_harness"] = "it wrote no sent.* and no abort_outcome, and may lack %s" % ", ".join(evidence.LATER_FACTS)
    fault = load(d, "fault.json", {}) or {}
    job = load(d, "job.json", {}) or {}
    at = attempts(d, settings)
    f = common(d, settings, at, reasons, checks)
    checks["fault"] = fault
    checks["job"] = job

    if cell in ("baseline", "after-gap"):
        single(d, reasons, checks)
    elif cell == "api-restart":
        k, s0, end = fault.get("cursor_at_kill"), fault.get("start_seq"), fault.get("gateway_max_seq_after_load")
        if not (isinstance(k, int) and isinstance(s0, int) and isinstance(end, int) and s0 < k < end
                and fault.get("how") not in (None, "none")):
            unexercised.append("the control API was not killed with its cursor inside the cell's rows "
                               "(start %s, at kill %s, gateway end %s)" % (s0, k, end))
        single(d, reasons, checks)
    elif cell == "ingest-lag":
        first = os.path.join(d, "first")
        not_late(first, settings, fault, unexercised)
        unfounded(first, reasons)
        fj = load(first, "job.json", {}) or {}
        finv = load(first, "invoice.json", {}) or {}
        checks["first_launch"] = {"job": fj, "final": finv.get("final"), "status": finv.get("status"),
                                  "last_reconciliation": last_outcome(first)}
        if not held_open(first):
            reasons.append("the launch before the control API caught up did not fail with the invoice OPEN and an "
                           "INCOMPLETE reconciliation: %s" % json.dumps(checks["first_launch"]))
        single(d, reasons, checks)
    elif cell == "batch-kill":
        if fault.get("killed_at") in (None, "none"):
            unexercised.append("the runner was not killed inside rateUsage after a committed chunk")
        b = load(d, "batch.json", []) or []
        rate = [r for r in b if r.get("step_name") == "rateUsage"]
        execs = sorted({r["job_execution_id"] for r in b})
        reads = sum(r.get("read_count") or 0 for r in rate)
        n_lines = len(f["lines"])
        checks["batch"] = {"executions": execs, "rate_steps": rate, "reads_summed": reads, "lines": n_lines}
        if not unexercised:
            if len(execs) < 2 or len(rate) < 2:
                reasons.append("the relaunch made no second execution of the same job instance")
            elif reads != n_lines or (rate[0].get("commit_count") or 0) < 1:
                reasons.append("the relaunch did not resume from the committed position: rateUsage read %d rows over %d "
                               "executions for %d lines" % (reads, len(rate), n_lines))
        single(d, reasons, checks)
    elif cell == "dup-id":
        comp = collections.defaultdict(list)
        for a in at:
            if a["complete"]:
                comp[a["rid"]].append((a["prompt"], a["completion"]))
        billed = collections.defaultdict(list)
        for l in f["lines"]:
            billed[f["rid_of"].get(l["entry_id"])].append((l["input_tokens"], l["output_tokens"]))
        bad = [rid for rid in set(comp) | set(billed) if sorted(comp[rid]) != sorted(billed[rid])]
        not_two = [rid for rid in comp if len(billed[rid]) != 2]
        checks["dup"] = {"request_ids": len(comp), "complete_attempts": sum(len(v) for v in comp.values()),
                         "lines": len(f["lines"]), "ids_whose_pairs_differ": len(bad), "ids_without_two_lines": len(not_two)}
        if len(comp) * 2 != settings["n"] or sum(len(v) for v in comp.values()) != settings["n"]:
            reasons.append("not every attempt completed, so the pairs cannot all be compared")
        if bad or not_two:
            reasons.append("%d shared request ids are billed with token pairs other than the client's, %d without two "
                           "lines" % (len(bad), len(not_two)))
        if f["inv"].get("status") != "RECONCILED" or not f["final"]:
            reasons.append("the invoice is %s, final=%s" % (f["inv"].get("status"), f["final"]))
    elif cell in ("engine-cut", "client-cancel"):
        cut_cell(cell, d, settings, fault, job, at, f, reasons, harness, unexercised, checks)
    elif cell == "redelivery":
        start, end, again = (fault.get(k) for k in ("cursor_put_back_to", "cursor_before", "cursor_after"))
        if not (delivered_twice(d, settings, at, fault) and again >= end
                and fault.get("ledger_before") and fault.get("ledger_before") == fault.get("ledger_after")
                and fault.get("resets_before") is not None and fault.get("resets_before") == fault.get("resets_after")):
            unexercised.append("the cell's records were not all delivered a second time from the same file (cursor %s, "
                               "put back to %s, then %s)" % (end, start, again))
        if fault.get("conflicts_after") != fault.get("conflicts_before") or fault.get("conflicts_after") is None:
            reasons.append("the second delivery left conflicts: %s before, %s after"
                           % (fault.get("conflicts_before"), fault.get("conflicts_after")))
        single(d, reasons, checks)
    elif cell == "mixed-late":
        mixed_late_cell(d, settings, fault, job, at, f, reasons, harness, unexercised, checks)
    elif cell == "gw-replaced":
        if not (fault.get("witnesses_in_gateway_file", 0) >= 1 and fault.get("witnesses_in_control_api") == 0
                and fault.get("ledger_after") and fault.get("ledger_after") != fault.get("ledger_before")):
            unexercised.append("the witnesses were not all unread in a gateway file that was then replaced")
        lost, unbilled = lost_records(at, f)
        replaced = [g for g in f["over"] if str(g.get("gap_key", "")).startswith("replaced:")]
        checks["replaced"] = {"served_attempts_lost": lost, "rows_without_a_line": unbilled, "replaced_gaps_over_window": len(replaced)}
        if not unexercised:
            if unbilled:
                reasons.append("%d usage records have no invoice line" % unbilled)
            if lost < 1:
                reasons.append("no witness was lost although its file was replaced unread")
            if not replaced or not held_open(d):
                reasons.append("the window lost rows and its invoice is %s (OPEN required), final=%s, last "
                               "reconciliation %s, Job %s, with %d replaced-file gaps over it"
                               % (f["inv"].get("status"), f["final"], last_outcome(d), job, len(replaced)))
    elif cell == "gw-killed":
        # Read only when present, as for the cut cells: the first kind runs recorded neither.
        for key, what in (("streams_in_flight_at_fault", "were in flight when the gateway was killed"),
                          ("streams_growing_at_fault", "received tokens in the second before the gateway was killed")):
            if isinstance(fault.get(key), int) and fault[key] < settings["n"]:
                harness.append("%d of %d streams %s" % (fault[key], settings["n"], what))
        kept_streams(at, fault.get("streams_in_flight_at_fault"), harness)
        outran(at, fault.get("streams_in_flight_at_fault"), settings, harness, end="done")
        if fault.get("harness_error"):
            harness.append(str(fault["harness_error"]))
        ra, rb = fault.get("restarts_after"), fault.get("restarts_before")
        if not (fault.get("streams_with_content_at_fault", 0) >= 1 and isinstance(ra, int) and isinstance(rb, int)
                and ra > rb and fault.get("ledger_after") == fault.get("ledger_before")):
            unexercised.append("the gateway did not restart in place on the same file with streams in flight")
        lost, unbilled = lost_records(at, f)
        lid = fault.get("ledger_after") or ""
        loss_gaps = [g for g in f["over"] if str(g.get("gap_key", "")).startswith(lid + ":")]
        checks["killed"] = {"served_attempts_lost": lost, "rows_without_a_line": unbilled, "loss_gaps_over_window": len(loss_gaps)}
        if not unexercised:
            if unbilled:
                reasons.append("%d usage records have no invoice line" % unbilled)
            if lost < 1:
                unexercised.append("every stream in flight at the kill still has a row, so nothing was lost to detect")
            elif not loss_gaps or not held_open(d):
                reasons.append("the window lost rows and its invoice is %s (OPEN required), final=%s, last "
                               "reconciliation %s, Job %s, with %d loss-row gaps over it"
                               % (f["inv"].get("status"), f["final"], last_outcome(d), job, len(loss_gaps)))

    finding = "HARNESS_ERROR" if harness else "NOT_EXERCISED" if unexercised else "FAIL" if reasons else "PASS"
    return {"cell": cell, "verdict": finding, "reasons": reasons, "harness_errors": harness, "not_exercised": unexercised,
            "checks": checks}


def main(out):
    try:
        cells = [c.strip() for c in open(os.path.join(out, "cells.txt")) if c.strip()]
    except OSError:
        cells = []
    docs = [judge_cell(os.path.join(out, "cells", c)) for c in cells]
    verdict = decide.verdict(d["verdict"] for d in docs)
    with open(os.path.join(out, "verdict.json"), "w") as fh:
        json.dump({"verdict": verdict, "cells": {d["cell"]: d["verdict"] for d in docs}}, fh, indent=1, sort_keys=True)
    write_readme(out, verdict, docs)
    print("verdict: %s" % verdict)
    for d in docs:
        print("  %-14s %s" % (d["cell"], d["verdict"]))
        for r in d["reasons"] + d.get("harness_errors", []) + d["not_exercised"]:
            print("      - " + r)
    return decide.EXIT[verdict]


def write_readme(out, verdict, docs):
    prov = {}
    try:
        for line in open(os.path.join(out, "provenance.txt")):
            for part in line.split():
                if "=" in part:
                    k, v = part.split("=", 1)
                    prov.setdefault(k, v)
        engine = [line.split("=", 1)[1].strip() for line in open(os.path.join(out, "provenance.txt")) if line.startswith("engine=")]
    except OSError:
        engine = []
    lines = ["# Usage to invoice under faults, one run", "",
             "Written by `hack/billing-e2e-kind/score_cells.py` from the files beside it; the verdict is `%s`." % verdict, "",
             "- Commit `%s`, target `%s`." % (prov.get("commit", "?"), prov.get("target", "?")),
             "- Engine: %s." % (engine[0] if engine else "?"),
             "- Each cell is its own window and invoice; its files, `fault.json` and `cell-verdict.json` are under `cells/<cell>/`.",
             "", "| Cell | Verdict | Final | Status | Served attempts | Without a line | Uncounted lines | Gaps over window |",
             "|---|---|---|---|---|---|---|---|"]
    for d in docs:
        i = d["checks"].get("invariants", {})
        lines.append("| %s | %s | %s | %s | %s | %s | %s | %s |" % (
            d["cell"], d["verdict"], i.get("final"), i.get("status"), i.get("served_attempts"),
            i.get("served_attempts_without_a_line"), i.get("uncounted_lines"), len(i.get("gaps_over_window") or [])))
    lines += ["", "## Reasons", ""]
    for d in docs:
        for r in d["reasons"]:
            lines.append("- %s: %s" % (d["cell"], r))
        for r in d.get("harness_errors", []):
            lines.append("- %s (harness error): %s" % (d["cell"], r))
        for r in d["not_exercised"]:
            lines.append("- %s (not exercised): %s" % (d["cell"], r))
    lines += ["", "## What this run does not show", "",
              "- More than one gateway replica, a Postgres failure, clock skew between machines, or a network partition.",
              "- Recovery of a lost row: the chain detects a loss and keeps the invoice open; it does not bring the row back.",
              "- How an open invoice is resolved: no operator path exists, so a window with a loss or an uncounted line stays open.",
              "- Load or scale: each cell runs once, at the sizes in its settings.json.", ""]
    with open(os.path.join(out, "README.md"), "w") as fh:
        fh.write("\n".join(lines))


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--cell":
        one = judge_cell(sys.argv[2], paid=True)
        print(json.dumps({k: one.get(k) for k in ("cell", "verdict", "findings", "reasons", "harness_errors", "not_exercised")}))
        sys.exit(decide.EXIT[one["verdict"]])
    if len(sys.argv) != 2:
        sys.exit("usage: score_cells.py <run directory> | --cell <cell directory>")
    sys.exit(main(sys.argv[1]))
