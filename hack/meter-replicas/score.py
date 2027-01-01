#!/usr/bin/env python3
"""Scores the metered replicas rehearsal: whether every replica's usage reached one correct invoice through each fault.

Each cell directory holds rep.json (the window), fault.json (what the runner did and saw), client.jsonl (load.sh), one
ledger-<replica>.jsonl and -file.json per replica that could still be read, and first/ and last/: the invoice, its lines,
the control API's copy, its gaps and its sources after the first billing run and at the end.

The client's own record is the reference: a request it saw end whole, with status 200 and [DONE], was served.
A cell is NO RESULT when its evidence is missing, cut short, or does not show the fault the cell is about.
Only a cell with a result can PASS or FAIL.
The rehearsal FAILs when a cell does, and PASSes only when every registered cell does.

What the platform cannot account for is counted and explained beside each verdict, never folded into it: a request with
no row anywhere, whose client got no answer or only a part of one.

On EKS (--target eks) three more cells close the node of one replica, so its Pod has to come back on another one.
Every cell there also needs the same two nodes at both of its ends, each replica's node and volume, and a bound on how far the runner's clock and the cluster's are
apart, and four registered predictions are judged beside the cells.
docs/superpowers/specs/2026-12-28-kind-studies-eks-registration.md says what would refute each of them.

Usage: score.py DIR [--target kind|eks] [--json OUT]   exit 0 PASS, 1 FAIL, 2 NO RESULT
       score.py --cells [--target kind|eks]            the registered cells for the runner, in order
       score.py --limits [--target kind|eks]           each cell and the seconds it may take
"""

import argparse
import collections
import hashlib
import datetime
import json
import math
import os
import sys

# gap: "none" when nothing may be missing, "needed" when the invoice has to be held for the target's span, and "either"
# when the replica may or may not have closed its ledger in time, and the invoice only has to agree with what it did.
# lost: rows that were recorded and never read are part of the cell.
# last: the state the invoice must end in.
# limit: the seconds after which the runner ends the cell.
# On kind a cell took 74 to 138 s, and on EKS every call crosses a network and a volume has to be attached.
MOVE = {"gap": "either", "lost": False, "last": "either", "api_down": False, "limit": 1020}
CELLS = {
    "steady": {"gap": "none", "lost": False, "last": "RECONCILED", "api_down": False, "limit": 420},
    "move-1": MOVE,
    "move-2": MOVE,
    "move-3": MOVE,
    "kill": {"gap": "needed", "lost": False, "last": "SETTLED", "api_down": False, "limit": 660},
    "replace": {"gap": "either", "lost": False, "last": "either", "api_down": False, "limit": 600},
    "volume-lost": {"gap": "needed", "lost": True, "last": "OPEN", "api_down": True, "limit": 780},
    "roll": {"gap": "none", "lost": False, "last": "RECONCILED", "api_down": True, "limit": 1200},
    "scale-down": {"gap": "needed", "lost": True, "last": "SETTLED", "api_down": True, "limit": 780},
    "after": {"gap": "none", "lost": False, "last": "RECONCILED", "api_down": False, "limit": 420},
}
GAP_KEY = {"volume-lost": "replaced:", "scale-down": "retired:"}
MIN_COMPLETED = 100
MIN_EACH_SIDE = 10
# The client's clock is read in whole seconds.
# On kind it is the same host's as every other clock here.
CLOCK_S = 1.0
# On EKS the runner's clock is not the cluster's, and a cell whose two clocks may be further apart than this is no result.
MAX_OFFSET_S = 1.0
# A guess made before any run on EKS: detaching and attaching a volume that was unmounted cleanly takes tens of seconds.
MOVED_BACK_S = 120
# How long the runner waits for a moved replica, so a look before it says nothing about whether the replica comes back.
MOVE_WAIT_S = 600


def moves(name):
    return name.startswith("move-")


def registered(target):
    """The cells of one target, in order: kind has no volume that can follow a Pod to another node."""
    return [name for name in CELLS if target == "eks" or not moves(name)]


class NoResult(Exception):
    pass


def need(ok, why):
    if not ok:
        raise NoResult(why)


def load(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)} cannot be read: {e}") from e


def load_lines(path):
    try:
        with open(path, encoding="utf-8") as f:
            rows = [json.loads(line) for line in f if line.strip()]
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)} cannot be read: {e}") from e
    need(all(isinstance(r, dict) for r in rows), f"{os.path.basename(path)} holds something else than objects")
    return rows


def number(x):
    return isinstance(x, (int, float)) and not isinstance(x, bool) and math.isfinite(x)


def when(text):
    """Seconds since the epoch; a ledger's nanoseconds are cut to what datetime holds."""
    need(isinstance(text, str), "a time is missing")
    head, dot, tail = text.replace("Z", "+00:00").partition(".")
    if dot:
        digits = tail[: len(tail) - len(tail.lstrip("0123456789"))]
        head += "." + digits[:6].ljust(6, "0") + tail[len(digits):]
    try:
        t = datetime.datetime.fromisoformat(head)
    except ValueError as e:
        raise NoResult(f"{text!r} is not a time") from e
    need(t.tzinfo is not None, f"{text!r} has no zone")
    return t.timestamp()


def read_client(path, prefix, workers):
    rows = load_lines(path)
    need(rows and rows[-1].get("workers") == workers and number(rows[-1].get("end")), "the client's record has no end, so it was cut short")
    sent = [r["rid"] for r in rows if "sent" in r]
    ended = {r["rid"]: r for r in rows if "exit" in r}
    need(len(set(sent)) == len(sent) and all(r.startswith(prefix + "-") for r in sent), "the client's request IDs are not this cell's own")
    need(set(sent) == set(ended), "a request the client sent has no end")
    for r in ended.values():
        need(all(number(r.get(k)) for k in ("start", "end", "exit", "status", "done")), "a request of the client lacks a figure")
    return ended


def whole(r):
    return r["status"] == 200 and r["exit"] == 0 and r["done"] == 1


def read_ledger(cell_dir, replica, begin, end):
    rows = load_lines(os.path.join(cell_dir, f"ledger-{replica}.jsonl"))
    head = load(os.path.join(cell_dir, f"ledger-{replica}-file.json"))
    # The header is of the last page, so a dump that stopped early or read two files does not match it.
    need(head.get("ledgerId") and head.get("maxSeq") == max((r["seq"] for r in rows), default=0), f"the dump of {replica}'s ledger is not whole")
    # The whole file too, because a row whose time lies outside the window still names a request of this cell.
    return head["ledgerId"], {r["entryId"]: r for r in rows if begin <= when(r["endedAt"]) < end}, rows


def by_name(state, what, target="kind"):
    keys = ("uid", "claim", "node", "volume") if target == "eks" else ("uid", "claim")
    need(isinstance(state, list) and state and all(r.get(k) for r in state for k in keys), f"the replicas {what} the fault were not recorded")
    return {r["name"]: r for r in state}


def check_seal(cell_dir):
    """NO RESULT unless every file of the cell is as the runner sealed it when the cell ended."""
    try:
        with open(os.path.join(cell_dir, "SHA256SUMS"), encoding="utf-8") as f:
            sealed = {name: digest for digest, name in (line.rstrip("\n").split("  ", 1) for line in f)}
        found = {}
        for at, _, files in os.walk(cell_dir):
            for name in files:
                path = os.path.join(at, name)
                if path != os.path.join(cell_dir, "SHA256SUMS"):
                    with open(path, "rb") as f:
                        found["./" + os.path.relpath(path, cell_dir)] = hashlib.sha256(f.read()).hexdigest()
    except (OSError, ValueError) as e:
        raise NoResult(f"the cell's seal cannot be read: {e}") from e
    need(sealed and sealed == found, "the cell's files are not the ones that were sealed when it ended")


def check_clock(cell_dir):
    """NO RESULT unless the runner's clock and the cluster's are shown to agree at both ends of the cell."""
    clock = load(os.path.join(cell_dir, "clock.json"))
    for end in ("open", "close"):
        bounds = clock.get(end)
        need(isinstance(bounds, list) and len(bounds) == 2 and all(number(b) for b in bounds) and bounds[0] <= bounds[1],
             f"the clocks were not compared at the cell's {end}")
        need(-MAX_OFFSET_S <= bounds[0] and bounds[1] <= MAX_OFFSET_S, f"the runner's clock may be {bounds} s from the cluster's")


def check_nodes(cell_dir):
    """NO RESULT unless the same two nodes were there, Ready and open without a break from before the cell until after it.

    A Spot node can be taken away at any time, and a cell that lost one was disturbed by that and not by its own fault.
    """
    looks = [load(os.path.join(cell_dir, f"nodes-{end}.json")) for end in ("open", "close")]
    for nodes in looks:
        need(isinstance(nodes, list) and len(nodes) == 2 and all(isinstance(n, dict) and n.get("uid") and n.get("ready_since") and n.get("open") is True for n in nodes),
             f"there were not two nodes Ready and open at both ends of the cell: {nodes}")
    need(looks[0] == looks[1], "a node was replaced or was not Ready while the cell ran")


def move_times(cell_dir, before, after):
    """How long a moved replica took, from the API server's and the kubelet's own times, which are in whole seconds.

    The volume's steps have no such time, so they are the reader's, and the reader's delay is reported with them.
    They are left out when the reader missed one, because the prediction is about the replica's readiness and the Pods' own times carry that.
    """
    events = load_lines(os.path.join(cell_dir, "watch.ndjson"))
    old = [e for e in events if e.get("kind") == "pod" and e.get("uid") == before["uid"]]
    new = [e for e in events if e.get("kind") == "pod" and e.get("uid") == after["uid"]]
    asked = next((when(e["deletion"]) - (e.get("grace") or 0) for e in old if e.get("deletion")), None)
    need(asked is not None, "the reader did not see the old Pod's deletion")
    ready = next((e for e in new if (e.get("ready") or [None])[0] == "True"), None)
    need(ready is not None, "the reader did not see the new Pod ready")
    # A Pod that was ready while a watch was closed may be seen ready only for the second time, which is later than it was.
    # The new Pod cannot exist while the old one does, so a watch that ended before the old one was last seen hid nothing.
    still = max((e["seen"] for e in old if e.get("type") != "DELETED"), default=-math.inf)
    need(not any(e.get("kind") == "gap" and e.get("of") != "attachment" and still < e["seen"] <= ready["seen"] for e in events),
         "the reader's watch of the Pods ended before the new Pod was seen ready")
    need(ready.get("created") and ready.get("scheduled") and ready.get("started"), "the new Pod's own times are missing")
    volumes = [e for e in events if e.get("kind") == "attachment" and e.get("volume") == after["volume"]]
    gone = next((e["seen"] for e in volumes if e["type"] == "DELETED" and e["node"] == before["node"]), None)
    there = next((e["seen"] for e in volumes if e.get("attached") and e["node"] == after["node"]), None)
    times = {
        "ready_s": when(ready["ready"][1]) - asked, "created_s": when(ready["created"]) - asked, "scheduled_s": when(ready["scheduled"]) - asked,
        "started_s": when(ready["started"]) - asked, "reader_delay_s": round(ready["seen"] - when(ready["ready"][1]), 1),
    }
    # After a cut watch a step may be seen later than it was.
    if gone is not None and there is not None and not any(e.get("kind") == "gap" and e["seen"] <= max(gone, there) for e in events):
        times |= {"detached_seen_s": round(gone - asked, 1), "attached_seen_s": round(there - asked, 1)}
    need(times["ready_s"] >= times["started_s"] >= times["scheduled_s"] >= times["created_s"] >= 0, f"the new Pod's times are out of order: {times}")
    return times


def check_fault(name, fault, replicas, where="kind"):
    """NO RESULT unless the replicas before and after differ in the way the cell is about, and in no other."""
    begin, end = fault.get("begin"), fault.get("end")
    need(number(begin) and number(end) and begin < end, "the fault did not complete")
    before, after = by_name(fault.get("before"), "before", where), by_name(fault.get("after"), "after", where)
    target = fault.get("target")
    need(set(after) == set(replicas), "the replicas after the fault are not the ones the window ended with")
    if name == "scale-down":
        need(target and target not in after, "the replica that was to go is still there")
    need(set(before) == set(after) | ({target} if name == "scale-down" else set()), "the replicas before the fault are not the expected ones")

    def same(r, *keys):
        return all(before[r][k] == after[r][k] for k in keys)

    for r in after:
        hit = name == "roll" or r == target
        if not hit:
            need(same(r, "uid", "claim", "restarts"), f"{r} changed, and the cell is not about it")
        elif name == "kill":
            need(same(r, "uid", "claim") and after[r]["restarts"] > before[r]["restarts"], f"{r} was not killed in place")
        elif name in ("replace", "roll"):
            need(not same(r, "uid") and same(r, "claim"), f"{r} is not a new Pod on its old volume")
        elif moves(name):
            need(not same(r, "uid") and same(r, "claim", "volume"), f"{r} is not a new Pod on its old volume")
            need(before[r]["node"] == fault.get("closed") and not same(r, "node"), f"{r} did not leave the node that was closed")
        elif name == "volume-lost":
            need(not same(r, "uid") and not same(r, "claim"), f"{r} did not lose its volume")
    if name in ("kill", "replace", "volume-lost", "scale-down") or moves(name):
        need(target in before, "no replica was named as the target")
    if CELLS[name]["api_down"]:
        need(number(fault.get("down_at")) and number(fault.get("up_at")) and fault["down_at"] < begin and end <= fault["up_at"],
             "the control API was not down for the whole fault")
        need(fault.get("marks_down") and fault["marks_down"] == fault.get("marks_up"), "a ledger was read while the control API was to be down")
    return begin, end, target


def came_back(cell_dir, fault):
    """What a finished move shows by itself, whatever its peers did and whatever the billing evidence beside it is worth; empty when it shows no move."""
    def only(part):
        rows = [r for r in fault.get(part) or [] if r.get("name") == fault.get("target")]
        return rows[0] if len(rows) == 1 and all(rows[0].get(k) for k in ("uid", "claim", "node", "volume")) else None

    old, new = only("before"), only("after")
    if not (old and new and number(fault.get("begin")) and number(fault.get("end")) and fault["begin"] < fault["end"]):
        return {}
    if old["uid"] == new["uid"] or any(old[k] != new[k] for k in ("claim", "volume")) or old["node"] != fault.get("closed") or new["node"] == old["node"]:
        return {}
    try:
        return {"came_back": True, "times": move_times(cell_dir, old, new)}
    except (NoResult, KeyError, TypeError, IndexError) as e:
        return {"came_back": True, "times_no_result": f"{type(e).__name__}: {e}"}


def what_every_cell_saw(root, names):
    """Every invoice line, every copied row and every ledger row that any sealed cell saw.

    A later job can put a row of an earlier cell on a second invoice, or copy a request again, and only a later cell's record shows that.
    A cell whose files are not as they were sealed shows nothing, here or for itself.
    One whose clocks were apart still counts, because neither a line nor a row depends on the runner's clock, and dropping it would hide a second bill.
    """
    lines, rows, recorded = [], [], []
    for name in names:
        cell_dir = os.path.join(root, "cells", name)
        try:
            check_seal(cell_dir)
        except NoResult:
            continue
        # The first look stands in only for a last one that could not be read, because a line that is gone by the last look bills nobody.
        parts = [(lines, load, ("last/all-lines.json", "first/all-lines.json"), ("entry_id", "window_from")),
                 (rows, load, ("last/all-copy.json", "first/all-copy.json"), ("entry_id", "request_id"))]
        # A dump that stopped early still names the requests that are in it.
        parts += [(recorded, load_lines, (f,), ("entryId", "requestId")) for f in sorted(os.listdir(cell_dir)) if f.startswith("ledger-") and f.endswith(".jsonl")]
        for into, read, files, keys in parts:
            # Each by itself, so a copy that could not be read does not hide a second bill.
            for file in files:
                try:
                    part = read(os.path.join(cell_dir, file))
                except NoResult:
                    continue
                if isinstance(part, list):
                    into += [r for r in part if isinstance(r, dict) and all(k in r for k in keys)]
                    break
    return lines, rows, recorded


def score_cell(cell_dir, name, where="kind", moved=None, seen=((), (), ())):
    """(failures, notes) of one cell; NoResult when its evidence does not carry a verdict.

    What a move showed is also put into `moved`, so a later NoResult about the bills does not take it away.
    """
    moved = {} if moved is None else moved
    want = CELLS[name]
    slack = CLOCK_S + (MAX_OFFSET_S if where == "eks" else 0)
    fault = load(os.path.join(cell_dir, "fault.json"))
    if where == "eks":
        check_seal(cell_dir)
        check_clock(cell_dir)
        check_nodes(cell_dir)
    if moves(name) and fault.get("returned") is False:
        # A volume that never follows its replica is what the cell asks about, so it is an answer and not missing evidence.
        # It counts only when the other node was open and Ready and nothing but the volume kept the Pod from it.
        need(fault.get("other_ready") is True and fault.get("only_volume_held") is True, "no other node was shown ready and held back by the volume alone")
        need(number(fault.get("waited_s")) and fault["waited_s"] >= MOVE_WAIT_S, f"the replica was not waited for {MOVE_WAIT_S} s")
        need(number(fault.get("begin")) and number(fault.get("deletion_asked")) and fault["begin"] <= fault["deletion_asked"],
             "the replica's deletion was not shown to have been asked for")
        need(number(fault.get("last_look")) and fault["last_look"] - fault["deletion_asked"] >= MOVE_WAIT_S - CLOCK_S, f"the last look was not shown to be {MOVE_WAIT_S} s after the deletion")
        old = by_name(fault.get("before"), "before", where).get(fault.get("target"))
        need(old and old["node"] == fault.get("closed"), "the replica was not shown on the node that was closed")
        # The reader sees a readiness that came and went between two looks.
        need(not any(e.get("kind") == "pod" and e.get("name") == fault["target"] and e.get("uid") != old["uid"] and (e.get("ready") or [None])[0] == "True"
                     for e in load_lines(os.path.join(cell_dir, "watch.ndjson"))), "the reader saw the new Pod ready before the deadline")
        return [f"the replica did not come back on another node within {fault['waited_s']} s"], {"came_back": False}
    if moves(name):
        # Before anything about the other replicas, because a peer that changed or stayed away says nothing about how this one moved.
        moved |= came_back(cell_dir, fault)
    rep = load(os.path.join(cell_dir, "rep.json"))
    need(rep.get("cell") == name and rep.get("replicas"), "rep.json is of another cell")
    lo, hi = when(rep["from"]), when(rep["to"])
    begin, end, target = check_fault(name, fault, rep["replicas"], where)
    client = read_client(os.path.join(cell_dir, "client.jsonl"), rep["prefix"], rep["workers"])
    done = {rid: r for rid, r in client.items() if whole(r)}
    need(len(done) >= MIN_COMPLETED, f"only {len(done)} requests completed")
    need(all(lo <= r["start"] and r["end"] < hi for r in client.values()), "a request was sent or answered outside the window")
    need(sum(r["end"] < begin for r in done.values()) >= MIN_EACH_SIDE and sum(r["start"] > end for r in done.values()) >= MIN_EACH_SIDE,
         "the load did not run on both sides of the fault")
    need(any(r["end"] >= begin and r["start"] <= end for r in client.values()), "no request was in flight during the fault")

    ledgers, ids, recorded = {}, set(), []
    for replica in rep["replicas"]:
        file_id, ledgers[replica], every_row = read_ledger(cell_dir, replica, lo, hi)
        recorded += every_row
        need(ledgers[replica], f"{replica} recorded no request, so the load did not reach every replica")
        ids.add(file_id)
    need(len(ids) == len(rep["replicas"]), "two replicas answered with one ledger file")

    states = {}
    for part in ("first", "last"):
        d = os.path.join(cell_dir, part)
        states[part] = {k: load(os.path.join(d, k + ".json")) for k in ("invoice", "lines", "all-lines", "copy", "gaps", "sources")}
        need(isinstance(states[part]["invoice"], dict), f"there is no invoice in {part}/")
        need(all(isinstance(states[part][k], list) for k in ("lines", "all-lines", "copy", "gaps", "sources")), f"{part}/ holds an answer of another shape")
    first, last = states["first"], states["last"]
    # The record of the kind run that is already published was made before the runner kept this file.
    path = os.path.join(cell_dir, "last", "all-copy.json")
    every_copy = load(path) if where == "eks" or os.path.exists(path) else []
    need(isinstance(every_copy, list) and (every_copy or where != "eks"), "the control API's whole copy is empty or has another shape")
    every_line, later_copy, later_rows = seen
    recorded += later_rows
    every_copy = [*every_copy, *later_copy]
    copy = {r["entry_id"]: r for r in last["copy"]}
    need(copy, "the control API's copy is empty")

    fails = []

    def check(ok, what):
        if not ok:
            fails.append(what)

    # The spans the invoice was held for.
    gaps = last["gaps"]
    if want["gap"] == "none":
        check(not gaps, f"{len(gaps)} gap(s) hold a window in which nothing was lost")
    elif want["gap"] == "needed":
        check(gaps, "no gap names the span in which records may be missing")
    check(all(g["source"] == target for g in gaps), "a gap names a replica that nothing happened to")
    check(all(g.get("to") for g in gaps), "a gap has no end although its replica was read or retired since")
    spans = [(when(g["from"]), when(g["to"]) if g.get("to") else math.inf) for g in gaps]
    if want["gap"] == "needed" and gaps:
        check(any(a <= begin + slack and b >= begin - (slack - CLOCK_S) for a, b in spans), "no gap covers the time of the fault")
        if name in GAP_KEY:
            check(any(g["key"].startswith(GAP_KEY[name]) for g in gaps), f"no gap says {GAP_KEY[name].rstrip(':')}")

    def in_a_gap(r):
        return any(r["end"] >= a - slack and r["start"] <= b + slack for a, b in spans)

    # Each request the client saw completed is one row and one line, with the client's own token counts.
    rows_of = collections.defaultdict(list)
    for r in last["copy"]:
        rows_of[r["request_id"]].append(r)
    lines = collections.Counter(ln["entry_id"] for ln in last["lines"])
    # The lines of the tenant's every invoice, because the cell's own cannot show that another one bills the row too.
    # Those lines are of every cell of the tenant, and only the ones of this cell's rows are judged here.
    ours = set(lines) | {r["entry_id"] for r in last["copy"]} | {e for ledger in ledgers.values() for e in ledger}
    # A line without a window is from a record whose runner had already chosen this cell's lines, so all of those are judged.
    ours |= {ln["entry_id"] for ln in last["all-lines"] if "window_from" not in ln}
    seen_lines = collections.Counter(ln["entry_id"] for ln in last["all-lines"])
    held = {r.get("requestId") for r in recorded}
    # The invoices each request is on, because the prediction is about bills and not about how many rows or lines there are.
    # A ledger names a request's entries too, so a row the copy misses does not hide a bill.
    windows = collections.defaultdict(set)
    for ln in [*last["all-lines"], *every_line]:
        windows[ln["entry_id"]].add((ln.get("window_from"), ln.get("window_to")))
    billed = {e: max(seen_lines[e], len(windows[e])) for e in ours if e in windows}
    invoices_of = collections.defaultdict(set)
    for rid, entry in [(r["request_id"], r["entry_id"]) for r in [*last["copy"], *every_copy]] + [(r.get("requestId"), r["entryId"]) for r in recorded]:
        invoices_of[rid] |= windows.get(entry, set())
    copied = {r["request_id"] for r in every_copy}
    lost, wrong, other_tokens = [], [], []
    for rid, r in done.items():
        rows = rows_of.get(rid, [])
        # The answer does not say which replica gave it, so the span is all that ties a lost request to the target.
        # A row that a ledger still holds was not lost with the volume, so the control API missed it and the request is not excused.
        # Neither was one that is copied under another time.
        if not rows and want["lost"] and in_a_gap(r) and rid not in held and rid not in copied:
            lost.append(rid)
        elif len(rows) != 1 or lines[rows[0]["entry_id"]] != 1 or billed.get(rows[0]["entry_id"], 0) != 1:
            wrong.append(f"{rid} has {len(rows)} row(s) and {sum(lines[x['entry_id']] for x in rows)} line(s), and {sum(billed.get(x['entry_id'], 0) for x in rows)} over all invoices")
        elif (rows[0]["input_tokens"], rows[0]["output_tokens"]) != (r.get("input"), r.get("output")):
            other_tokens.append(f"{rid} is recorded with other tokens than its client counted")
    # Told apart, so the reason says whether the bill is missing or its count is wrong.
    check(not wrong, f"{len(wrong)} of {len(done)} completed requests are not billed exactly once: {'; '.join(wrong[:3])}")
    check(not other_tokens, f"{len(other_tokens)} of {len(done)} completed requests are not billed as served: {'; '.join(other_tokens[:3])}")
    if want["lost"]:
        # A completed request that is wrong without being excused already decides the cell.
        need(lost or wrong or other_tokens, "every recorded request had been read, so the cell shows no loss")

    # Each ledger, the copy and the invoice hold the same rows.
    for replica, ledger in ledgers.items():
        mine = {e: r for e, r in copy.items() if r["source"] == replica}
        # The request's id is part of the row: two rows of one size that swapped theirs would each be billed for the other.
        missing = [e for e, r in ledger.items()
                   if e not in mine or tuple(mine[e][k] for k in ("request_id", "input_tokens", "output_tokens")) != (r["requestId"], r["inputTokens"], r["outputTokens"])]
        check(not missing, f"{len(missing)} rows of {replica}'s ledger are not in the control API's copy as they are")
        extra = [e for e in mine if e not in ledger]
        check(not extra or (name == "volume-lost" and replica == target), f"{len(extra)} rows are copied from {replica} and not in its ledger")
    strangers = {r["source"] for r in copy.values()} - set(rep["replicas"]) - {target}
    check(not strangers, f"rows came from {sorted(strangers)}, which is no replica")
    check(set(lines) == set(copy) and all(n == 1 for n in lines.values()), "the invoice's lines are not the copied rows, each once")
    # Two lines that swapped their counts keep the same entries and the same totals.
    other = [ln["entry_id"] for ln in last["lines"] if ln["entry_id"] in copy and any(ln.get(k) != copy[ln["entry_id"]][k] for k in ("input_tokens", "output_tokens"))]
    check(not other, f"{len(other)} lines are billed for other tokens than their copied row: {'; '.join(other[:3])}")
    check(all(n == 1 for n in billed.values()), "a row is on two invoices")
    # A later cell can show another row of a request of this one, which no count of this cell's own rows sees.
    twice = [rid for rid in done if len(invoices_of[rid]) > 1]
    check(not twice, f"{len(twice)} completed requests are on more than one invoice: {'; '.join(twice[:3])}")
    money = tuple(sum(r[k] for r in last["copy"]) for k in ("input_tokens", "output_tokens"))
    check((last["invoice"].get("requests"), last["invoice"].get("input_tokens"), last["invoice"].get("output_tokens")) == (len(copy), *money)
          or not last["invoice"].get("final"), "the invoice's totals are not those of its rows")

    # The invoice closes by itself when nothing is missing, and only by a decision or never when something may be.
    f, z = first["invoice"], last["invoice"]
    if gaps or first["gaps"] or name == "scale-down":
        check(f.get("status") == "OPEN" and f.get("final") is False, f"the invoice was {f.get('status')} before anyone decided on the gap")
        expected = "OPEN" if want["last"] == "OPEN" else "SETTLED"
    else:
        check(f.get("status") == "RECONCILED" and f.get("final") is True, f"the invoice was {f.get('status')} although nothing was missing")
        expected = "RECONCILED"
    check(want["last"] in ("either", expected), f"the cell has to end {want['last']}, and its gaps make it {expected}")
    check(z.get("status") == expected and z.get("final") is (expected != "OPEN"), f"the invoice ended {z.get('status')}, not {expected}")
    if name == "scale-down":
        seen = {s["source"]: s for s in fault.get("sources_lowered") or []}.get(target, {})
        check(seen.get("configured") is False and seen.get("holdsInvoices") is True and seen.get("caughtUp") and when(seen["caughtUp"]) > fault["lowered_at"],
              "the replica above the configured count was not read")
        held = {s["source"]: s for s in first["sources"]}.get(target, {})
        check(held.get("holdsInvoices") is True, "the removed replica did not hold the invoice")
        check({s["source"]: s for s in last["sources"]}.get(target, {}).get("holdsInvoices") is False, "the retired replica still holds invoices")

    # What has no row anywhere: the platform cannot tell these from requests that never came.
    rowless = [r for rid, r in client.items() if rid not in done and not rows_of.get(rid)]
    unanswered = [r for r in rowless if r["status"] == 0]
    cut = [r for r in rowless if r["status"] == 200]
    refused = len(rowless) - len(unanswered) - len(cut)
    outside = [r for r in cut if not in_a_gap(r)]
    check(not outside, f"{len(outside)} answers were cut without a row, and no gap covers them")
    notes = {
        "requests": len(client), "completed": len(done), "rows": len(copy), "lines": sum(lines.values()),
        "rows_per_replica": {s: n for s, n in sorted(collections.Counter(r["source"] for r in copy.values()).items())},
        "invoice": z.get("status"), "gaps": [[g["source"], g["from"], g.get("to")] for g in gaps],
        "unaccounted": {
            "cut when the process died, before the gateway could record them": len(cut),
            "recorded on a volume that nobody can read": len(lost),
            "no answer at all, so nothing shows that a gateway served them": len(unanswered),
            "answered with an error and no row": refused,
        },
        "recorded_though_the_client_got_no_whole_answer": sum(1 for rid in client if rid not in done and rows_of.get(rid)),
        "not_billed_once": sum(1 for rid in done if rid not in lost and len(invoices_of[rid]) != 1),
    }
    # Apart from the verdict, because an invoice is right or wrong whether or not the reader saw the volume move.
    return fails, notes | moved


def predictions(cells):
    """The four registered statements about EKS: each holds, is refuted, or has no result."""
    def judge(what, parts):
        # One counterexample refutes a statement about every cell, and a missing cell can only take away a "holds".
        return {"says": what, "is": "refuted" if False in parts else "no result" if None in parts else "holds"}

    moved = [c for name, c in cells.items() if moves(name)]
    back = [False if c.get("came_back") is False else c["times"]["ready_s"] <= MOVED_BACK_S if "times" in c else None for c in moved]
    billed = [c["not_billed_once"] == 0 if "not_billed_once" in c else None for c in cells.values()]
    again = [{"PASS": True, "FAIL": False}.get(c["verdict"]) for name, c in cells.items() if not moves(name)]
    return [
        judge("a replaced replica gets its ledger volume back on another node", [c.get("came_back") for c in moved]),
        judge(f"it is ready within {MOVED_BACK_S} s of the deletion each time", back),
        judge("every completed request whose row was not lost on purpose is on exactly one invoice", billed),
        judge("the seven cells of the kind run end as they did on kind", again),
    ]


def score(root, target="kind"):
    verdicts = {}
    seen = what_every_cell_saw(root, registered(target)) if target == "eks" else ((), (), ())
    for name in registered(target):
        moved = {}
        try:
            fails, notes = score_cell(os.path.join(root, "cells", name), name, target, moved, seen)
            verdicts[name] = {"verdict": "FAIL" if fails else "PASS", "why": fails, **notes}
        except NoResult as e:
            verdicts[name] = {"verdict": "NO RESULT", "why": [str(e)], **moved}
        except (KeyError, TypeError, AttributeError, IndexError) as e:
            verdicts[name] = {"verdict": "NO RESULT", "why": [f"the evidence has another shape: {type(e).__name__} {e}"], **moved}
    got = {v["verdict"] for v in verdicts.values()}
    out = {"verdict": "FAIL" if "FAIL" in got else "NO RESULT" if "NO RESULT" in got else "PASS", "cells": verdicts}
    if target == "eks":
        out["predictions"] = predictions(verdicts)
        # Every cell can pass while a move was too slow or could not be timed, and the run then did not show what it was registered for.
        said = {p["is"] for p in out["predictions"]}
        if "refuted" in said:
            out["verdict"] = "FAIL"
        elif "no result" in said and out["verdict"] == "PASS":
            out["verdict"] = "NO RESULT"
    return out


def main():
    p = argparse.ArgumentParser()
    p.add_argument("dir", nargs="?")
    p.add_argument("--json")
    p.add_argument("--target", choices=("kind", "eks"), default="kind")
    p.add_argument("--cells", action="store_true")
    p.add_argument("--limits", action="store_true")
    a = p.parse_args()
    if a.cells:
        print(" ".join(registered(a.target)))
        return 0
    if a.limits:
        for name in registered(a.target):
            print(name, CELLS[name]["limit"])
        return 0
    if not a.dir:
        p.error("name the run's directory")
    out = score(a.dir, a.target)
    if a.json:
        with open(a.json, "w", encoding="utf-8") as f:
            json.dump(out, f, indent=1, sort_keys=True)
            f.write("\n")
    for name, v in out["cells"].items():
        print(f"{v['verdict']:9} {name}" + "".join(f"\n            {w}" for w in v["why"]))
        if "completed" in v:
            print(f"            {v['completed']} of {v['requests']} requests completed, {v['rows']} rows {v['rows_per_replica']}, invoice {v['invoice']}")
            for what, n in v["unaccounted"].items():
                if n:
                    print(f"            unaccounted: {n} {what}")
        if "times" in v:
            print("            " + ", ".join(f"{k} {t:g}" for k, t in v["times"].items()))
            if "detached_seen_s" not in v["times"]:
                print("            when its volume left and arrived is NO RESULT: the reader did not see both steps")
        if "times_no_result" in v:
            print(f"            its times are NO RESULT: {v['times_no_result']}")
    for i, said in enumerate(out.get("predictions", []), 1):
        print(f"prediction {i}: {said['is']}: {said['says']}")
    print(out["verdict"])
    return {"PASS": 0, "FAIL": 1, "NO RESULT": 2}[out["verdict"]]


if __name__ == "__main__":
    sys.exit(main())
