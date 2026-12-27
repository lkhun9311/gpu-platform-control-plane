#!/usr/bin/env python3
"""What the record of one billing cell must hold before anything in it is judged, declared once for every cell.

    python3 hack/billing-e2e-kind/evidence.py <cell directory>     names what is missing; exit 0 when nothing is, 3 otherwise

score_cells.py and compare_class.py both ask it first, and a cell with anything missing is NO_RESULT in both.
A file that is absent, empty, cut short or without a field its reader uses says nothing about the platform.
Read as no rows, no gaps or no records it would look like an answer, so no scorer is given the chance.

An empty JSON list is evidence: the harness asked the database and it held no row.
An invoice of JSON null is evidence too: the harness asked and no invoice exists.

A cell must have:
  its client's files  for every planned request the line load.sh wrote before sending it (sent.*), the line it wrote when wget
                      ended (exit.*), what wget printed (<i>.hdr) and, when the answer was 200, its body (<i>.body);
  its snapshots       every file of SNAPSHOT as the cell ended, and once more in first/ for the cells of FIRST, whose
                      billing runs twice;
  the gateway's file  every record up to the last one the gateway said it held;
  its fault's facts   each one FACTS names, of the type it has when the harness could observe it.

Harnesses before 2026-12-26 wrote no sent.* and fewer facts, and are known by a settings.json with no abort_outcome.
Their records are read without those, and older_harness says so; a paid run is refused them (paid).
"""
import glob
import json
import os
import re
import sys

NONE = type(None)
TOKENS = ("input_tokens", "output_tokens")
# The shape of each file and the fields its readers use: of the object, or of every row of the list.
SNAPSHOT = {
    "settings.json": (dict, ("cell", "tenant", "model", "n", "window_from", "window_to", "request_id_prefix", "price_version",
                             "caught_up_at_launch")),
    "job.json": (dict, ("succeeded", "failed")),
    "invoice.json": (dict, ("status", "final", "requests", "amount_usd_exact", "total_usd", "fx_rate_id", "total_krw") + TOKENS),
    "invoice-lines.json": (list, ("entry_id", "model", "outcome", "accuracy", "input_usd", "output_usd") + TOKENS),
    "reconciliations.json": (list, ("outcome",) + tuple("%s_%s" % (side, k) for side in ("billed", "metered")
                                                        for k in ("requests",) + TOKENS)),
    "control-api-ledger.json": (list, ("entry_id", "request_id", "tenant_id", "model", "outcome", "cut_short", "accuracy",
                                       "ended_at") + TOKENS),
    "ingest-cursor.json": (dict, ("ledger_id", "last_seq", "caught_up_at")),
    "ingest-gaps.json": (list, ("gap_key", "from_at", "to_at")),
    "prices.json": (list, ("version", "model", "input_usd_per_mtok", "output_usd_per_mtok")),
    "fx.json": (dict, ("id", "krw_per_usd")),
}
BATCH = {"batch.json": (list, ("job_execution_id", "step_name", "read_count", "commit_count"))}
RECORD = ("seq", "entryId", "requestId", "tenant", "endedAt", "inputTokens", "outputTokens")

FIRST = ("ingest-lag", "mixed-late", "batch-kill")
IN_FLIGHT = {"streams_in_flight_at_fault": int, "streams_growing_at_fault": int}
CUT = dict(IN_FLIGHT, streams_with_content_at_fault=int, streams_done_after_fault=int)
FACTS = {
    "baseline": {},
    "after-gap": {},
    "dup-id": {},
    # No cursor at the kill is an observation: the control API was never seen inside the cell's rows.
    "api-restart": {"start_seq": int, "cursor_at_kill": (int, NONE), "gateway_max_seq_after_load": int, "how": str},
    "ingest-lag": {"caught_at_first_launch": bool},
    "batch-kill": {"killed_at": str, "how": str},
    "engine-cut": CUT,
    "client-cancel": CUT,
    "redelivery": dict({"cursor_put_back_to": int}, **{"%s_%s" % (k, when): t for when in ("before", "after") for k, t in (
        ("cursor", int), ("ledger", str), ("resets", int), ("conflicts", int))}),
    "mixed-late": dict(IN_FLIGHT, caught_at_first_launch=bool, cut_streams=int, finished_requests=int, refused_requests=int),
    "gw-replaced": {"witnesses_in_gateway_file": int, "witnesses_in_control_api": int, "ledger_before": str, "ledger_after": str},
    "gw-killed": dict(IN_FLIGHT, streams_with_content_at_fault=int, restarts_before=int, restarts_after=int, ledger_before=str,
                      ledger_after=str),
}
# The facts the harnesses before 2026-12-26 did not all record.
LATER_FACTS = ("streams_in_flight_at_fault", "streams_growing_at_fault", "streams_done_after_fault")


def is_a(v, kinds):
    kinds = kinds if isinstance(kinds, tuple) else (kinds,)
    # Python counts True as an int, and a flag is not a count.
    return type(v) in kinds


def read(d, name, shape, keys, out):
    """The value of one JSON file, or None with what is wrong with it added to out."""
    try:
        with open(os.path.join(d, name)) as fh:
            text = fh.read()
    except (OSError, ValueError) as e:
        out.append("%s: %s" % (name, "missing" if isinstance(e, FileNotFoundError) else e))
        return None
    if not text.strip():
        out.append("%s: empty" % name)
        return None
    try:
        v = json.loads(text)
    except ValueError as e:
        out.append("%s: not whole JSON (%s)" % (name, e))
        return None
    if v is None and name.endswith("invoice.json"):
        return None
    if not isinstance(v, shape):
        out.append("%s: not a JSON %s" % (name, "list" if shape is list else "object"))
        return None
    for i, row in enumerate(v if shape is list else [v]):
        lacks = [k for k in keys if not isinstance(row, dict) or k not in row]
        if lacks:
            out.append("%s: %swithout %s" % (name, "row %d " % i if shape is list else "", ", ".join(lacks)))
            return None
    return v


def snapshot(d, sub, files, out):
    got = {name: read(d, sub + name, *spec, out) for name, spec in files.items()}
    job, prices = got["job.json"], got["prices.json"]
    # The harness writes 0 and 0 for a Job it could not read and for one it stopped waiting for.
    if job is not None and not (is_a(job["succeeded"], int) and is_a(job["failed"], int) and job["succeeded"] + job["failed"] > 0):
        out.append("%sjob.json: no end of the Job" % sub)
    if prices == []:
        out.append("%sprices.json: no price" % sub)
    return got


def gateway(d, stem, out):
    """Every record of the gateway's file, up to the last one it said it held."""
    before = len(out)
    head = read(d, stem + "-file.json", dict, ("ledgerId", "maxSeq"), out)
    name, seqs = stem + ".jsonl", []
    try:
        with open(os.path.join(d, name)) as fh:
            # Taking every field of RECORD makes a record without one unreadable, and the first is its place in the file.
            seqs = [[r[k] for k in RECORD][0] for r in (json.loads(line) for line in fh if line.strip())]
    except FileNotFoundError:
        out.append("%s: missing" % name)
    except (OSError, ValueError, KeyError, TypeError) as e:
        out.append("%s: a record that cannot be read (%s)" % (name, e))
    if len(out) > before:
        return
    # The gateway may have pruned its oldest records, so the first one here need not be its first.
    if seqs != list(range(head["maxSeq"] - len(seqs) + 1, head["maxSeq"] + 1)) or (head["maxSeq"] and not seqs):
        out.append("%s: %d records, not every one up to %s" % (name, len(seqs), head["maxSeq"]))


def rows(raw, kind, out):
    """The lines "<i> <value>" of every <kind>.* file, as a list of values for each index."""
    got = {}
    for f in sorted(glob.glob(os.path.join(raw, kind + ".*"))):
        with open(f, errors="replace") as fh:
            for line in fh:
                parts = line.split()
                if len(parts) != 2 or not parts[0].isdigit():
                    out.append("client-raw/out/%s: a line that is not whole" % os.path.basename(f))
                    continue
                got.setdefault(int(parts[0]), []).append(parts[1])
    return got


def client(d, settings, older, out):
    raw = os.path.join(d, "client-raw", "out")
    if not os.path.isdir(raw):
        out.append("client-raw/out: missing")
        return
    n, planned = settings["n"], range(settings["n"])
    lacks = {}
    ended = rows(raw, "exit", out)
    lacks["exit.*"] = [i for i in planned if len(ended.get(i, [])) != 1]
    if not older:
        sent = rows(raw, "sent", out)
        dup = settings.get("dup_pairs")
        lacks["sent.*"] = [i for i in planned
                           if sent.get(i) != ["%s-%d" % (settings["request_id_prefix"], i // 2 if dup else i)]]
    for i in planned:
        hdr = os.path.join(raw, "%d.hdr" % i)
        if not os.path.exists(hdr):
            lacks.setdefault("<i>.hdr", []).append(i)
            continue
        with open(hdr, errors="replace") as fh:
            codes = re.findall(r"HTTP/1\.[01] (\d{3})", fh.read())
        # wget ends with 0 only after a whole answer, so headers without that answer's status were not kept whole.
        if ended.get(i) == ["0"] and not codes:
            lacks.setdefault("<i>.hdr", []).append(i)
        # busybox wget makes no body file for an error status or for no answer at all.
        body = os.path.join(raw, "%d.body" % i)
        size = os.path.getsize(body) if os.path.exists(body) else None
        # One it read to the end held something, and only a request that was cut can have ended before its first byte.
        if codes and codes[-1] == "200" and (size is None or size == 0 and ended.get(i) == ["0"]):
            lacks.setdefault("<i>.body", []).append(i)
    for name, which in lacks.items():
        if which:
            out.append("client-raw/out/%s: %d of %d planned requests without theirs (%s)"
                       % (name, len(which), n, ", ".join(map(str, which[:5])) + (", ..." if len(which) > 5 else "")))


def older_harness(settings):
    return "abort_outcome" not in settings


def missing(d, paid=False):
    """Everything the cell in directory d must have and does not, each as "<file>: <what is wrong>"; empty when it is whole."""
    cell, out = os.path.basename(os.path.normpath(d)), []
    if cell not in FACTS:
        return ["%s: no evidence is declared for a cell of this name" % cell]
    files = dict(SNAPSHOT, **(BATCH if cell == "batch-kill" else {}))
    last = snapshot(d, "", files, out)
    settings = last["settings.json"]
    first = snapshot(d, "first/", files, out)["settings.json"] if cell in FIRST else None
    for stem in ("gateway-records",) + (("gateway-records-before",) if cell == "gw-replaced" else ()):
        gateway(d, stem, out)
    fault = read(d, "fault.json", dict, (), out)
    if settings is None:
        return out
    if not is_a(settings["n"], int) or settings["n"] < 1:
        return out + ["settings.json: no number of requests"]
    if settings["cell"] != cell:
        out.append("settings.json: of the cell %s" % settings["cell"])
    if first is not None:
        other = [k for k in ("cell", "window_from", "window_to", "request_id_prefix") if first[k] != settings[k]]
        if other:
            out.append("first/settings.json: another %s than the cell's" % ", ".join(other))
    older = older_harness(settings)
    if older and paid:
        out.append("settings.json: no abort_outcome, so its harness did not record everything a paid cell must have")
    client(d, settings, older and not paid, out)
    for key, kinds in FACTS[cell].items() if fault is not None else ():
        if key in fault and is_a(fault[key], kinds):
            continue
        # Nothing was injected, so there is no after; the cell is no result by the error the harness recorded.
        if key == "streams_done_after_fault" and fault.get("harness_error"):
            continue
        if older and not paid and key in LATER_FACTS and key not in fault:
            continue
        out.append("fault.json: %s is %s" % (key, json.dumps(fault[key]) if key in fault else "not recorded"))
    return out


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: evidence.py <cell directory>")
    found = missing(sys.argv[1])
    print("\n".join(found) or "whole")
    sys.exit(3 if found else 0)
