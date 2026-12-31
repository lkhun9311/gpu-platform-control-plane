#!/usr/bin/env python3
"""Judges the lost log line study: what the client and the usage ledger prove was written, against what the store holds.

  score.py DIR [--reps N]     DIR holds one directory for each repetition and cell, as run.sh leaves them

Exit 0 every prediction holds, 1 one is refuted, 2 no result.
Missing evidence is no result, never a zero: a cell whose fault did not happen, whose records were cut or whose alerts
nobody evaluated says nothing about lost lines.
Fewer than REPS repetitions are a rehearsal and are printed as one.
"""

import argparse
import datetime
import glob
import json
import os
import re
import sys

from cells import AFTER_S, BEFORE_S, CELLS, COVERS_S, EDGE_S, FAULT_S, FLOODER, FRESH_S, LITTLE_S, TENANTS

REPS = 3
WRITES = ("request accepted", "request handed to backend", "request finished")
# The gateway writes a mark this often, and a mark can be among the lost lines and is no request's.
MARK_S = 10
UNSETTLED_SHARE = 0.01
# The ledger is read every second, so its last reading before its node was lost is not older than this.
READ_S = 5
WATCH_GAP_S = 15
# Prometheus scrapes every 15 s, so one scrape may fail; a new Pod is found within the first minute.
SCRAPE_GAP_S, FOUND_S = 31, 60
# An evaluation shows with the scrape after it, so one that is missed leaves up to 45 s between two that are seen.
EVAL_GAP_S = 46
# The age at which the alert about the check itself begins to count.
CHECKED_S = 60
# The check judges nothing younger than this, so it can judge a recovery only this long after it; settle and quiet in internal/incident/lines.go.
SETTLE_S = 30 + 3 * MARK_S
# How long every cell is under load.
LOAD_S = BEFORE_S + FAULT_S + AFTER_S


class NoResult(Exception):
    """The evidence does not say."""


def rows(path):
    """The records of a finished file."""
    try:
        with open(path, encoding="utf-8") as f:
            out = [json.loads(line) for line in f if line.strip()]
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)}: {getattr(e, 'strerror', None) or e}") from e
    if not out or out[-1] != {"closed": len(out) - 1}:
        raise NoResult(f"{os.path.basename(path)} was cut short")
    return out[:-1]


def whole(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)}: {getattr(e, 'strerror', None) or e}") from e


def seconds(text):
    """Seconds since 1970 of an RFC 3339 time; the store sends nanoseconds, which Python does not read."""
    m = re.fullmatch(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?Z", text)
    if not m:
        raise NoResult(f"{text!r} is no time")
    return datetime.datetime.fromisoformat(m[1] + "+00:00").timestamp() + float(m[2] or 0)


def requests(d, meta, cell):
    """What the client sent, by ID."""
    out = {}
    for r in rows(os.path.join(d, "load.jsonl")):
        out.setdefault(r["id"], {}).update(r)
    if any("sent" not in r or "ended" not in r for r in out.values()):
        raise NoResult("a request has no end in the client's record")
    refused = [r for r in out.values() if r["status"] not in (None, 200)]
    if refused:
        raise NoResult(f"{len(refused)} requests were refused, the first with {refused[0]['status']}, and refused ones do not always have lines")
    until = meta["fault"] if cell["fault"] == "node" else meta["begin"] + LOAD_S
    for tenant in TENANTS:
        n = sum(r["tenant"] == tenant and r["sent"] < until for r in out.values())
        owed = cell["rate"] * (until - meta["begin"])
        if n < 0.95 * owed:
            raise NoResult(f"{tenant} sent {n} of {owed:.0f} requests")
    return out


def written(d, meta, cell, sent):
    """The requests whose three lines were written for certain with the time each ended, and the others, which may have written some.

    The client saw the whole answer, or the usage ledger has the row; neither passes through a log.
    """
    ledger = rows(os.path.join(d, "ledger.jsonl"))
    held = {r["id"] for r in ledger if r.get("id", "").startswith(meta["prefix"] + "-")}
    if held - sent.keys():
        raise NoResult("the usage ledger has requests that the client did not send")
    done = {i for i, r in sent.items() if r["done"]}
    # A client that gave up says nothing of when the gateway finished, which can be earlier or later, and the ledger does.
    unseen = held - done
    finished = {r["id"]: seconds(r.get("ended_at", "")) for r in ledger if r.get("id") in unseen}
    finished |= {i: sent[i]["ended"] for i in done}
    dies = cell["fault"] == "node"
    if dies:
        # The ledger goes with the node, so what it had to hold is what was answered before its last reading.
        read = max((r["pull"] for r in ledger if r.get("ok")), default=0.0)
        if read < meta["fault"] - READ_S:
            raise NoResult("the usage ledger was not read until its node was lost")
        absent = {i for i in done - held if sent[i]["ended"] <= min(read, meta["fault"]) - EDGE_S}
        if absent:
            raise NoResult(f"the usage ledger has no row of {len(absent)} answered requests")
        before = {i for i, r in sent.items() if r["sent"] <= meta["fault"]}
        silent = before - done - held
        if len(silent) > UNSETTLED_SHARE * len(before):
            raise NoResult(f"{len(silent)} of {len(before)} requests have no answer and no row")
        sure = {i: t for i, t in finished.items() if t <= meta["fault"] - EDGE_S}
        unsettled = sent.keys() - sure
    else:
        if done - held:
            raise NoResult(f"the usage ledger has no row of {len(done - held)} answered requests")
        sure = finished
        unsettled = sent.keys() - sure
        if len(unsettled) > UNSETTLED_SHARE * len(sent):
            raise NoResult(f"{len(unsettled)} of {len(sent)} requests have no answer and no row")
    if not sure:
        raise NoResult("no request is proven")
    return sure, unsettled


def stored(d, sent):
    out = rows(os.path.join(d, "stored.jsonl"))
    for r in out:
        if r["request_id"] not in sent:
            raise NoResult(f"the store holds a line of {r['request_id']!r}, which the client did not send")
        if r["service"] != "gateway" or not r["log_writer"] or not r["line_no"]:
            raise NoResult("a stored line has no number or is not the gateway's")
    return out


def count(value):
    """How many lines the store said it held of all tenants."""
    if not isinstance(value, dict) or not all(type(n) in (int, float) and n >= 0 for n in value.values()):
        raise NoResult("an answer of the store has no usable count")
    return sum(value.values())


def ended(watch):
    """The watch with the end of every question.

    A failed question of an older record has none.
    The next one was asked only after it, so it had ended by then, and nothing bounds the last one.
    """
    after = [*(w["t"] for w in watch[1:]), float("inf")]
    return [{"until": t, **w} for w, t in zip(watch, after)]


def unwatched(since, looks, until):
    """The longest time between since and until of which no look says anything.

    An answer shows the store at some moment between its question and its end, and nobody knows at which.
    So what it leaves open runs from its question to the end of the next one, and to the end of the time after the last.
    """
    starts = [since, *(w["t"] for w in looks)]
    ends = [*(w["until"] for w in looks), until]
    return max(b - a for a, b in zip(starts, ends))


def happened(d, meta, cell, lines, watch):
    """That the fault was there, and that the store was asked often enough to say when it caught up."""
    fault, restored = meta["fault"], meta["restored"]
    kind = cell["fault"]
    # An answer that came after the restoration can hold what the store or the collector did then, so it says nothing of the fault.
    inside = [w for w in watch if fault <= w["t"] and w["until"] <= restored]
    if kind in ("store", "collector"):
        if restored - fault < FAULT_S:
            raise NoResult(f"the fault lasted {restored - fault:.0f} s and not {FAULT_S}")
        # The store says nothing while it is down, so there a failed question is the observation, and elsewhere an answer is.
        if unwatched(fault, [w for w in inside if kind == "store" or "held" in w], restored) > WATCH_GAP_S:
            raise NoResult("the store was not asked often enough during the fault")
    if kind == "store" and any("held" in w for w in inside):
        raise NoResult("the store answered while it was meant to be down")
    if kind == "collector":
        counts = {count(w["held"]) for w in inside if "held" in w}
        if len(counts) != 1:
            raise NoResult("lines arrived while the collector was meant to be stopped")
    if kind == "collector-kill" and meta["collector_restarts"] < 1:
        raise NoResult("the collector was not killed")
    if kind == "node" and any(seconds(r["_time"]) > fault + EDGE_S for r in lines):
        raise NoResult("the gateway went on after its node was lost")
    # A rotation counts only while it can cost a line: with the collector away, or under load where nothing fails.
    if "rotations" in cell and (n := len(rotations(meta, cell))) < cell["rotations"]:
        raise NoResult(f"the log was rotated {n} times, and {cell['rotations']} are needed")


def rotations(meta, cell):
    """The times the log was rotated during the fault, or during the load where there is none.
    The kubelet puts the second in the file's name, and a second that is only partly inside does not count."""
    since, until = (meta["fault"], meta["restored"]) if cell["fault"] else (meta["begin"], meta["begin"] + LOAD_S)
    at = [datetime.datetime.strptime(t, "%Y%m%d-%H%M%S").replace(tzinfo=datetime.UTC).timestamp() for t in meta["rotated"]]
    return [t for t in at if since <= t and t + 1 <= until]


def catch_up(meta, lines, watch):
    """Seconds from the end of the fault until the store held every line it would ever hold that was not brand new.

    What it held then is a part of what it holds in the end, so the same number of lines from before one time is the same lines.
    A store that held more than in the end has lost some of them, and then the number says nothing.
    """
    times = {}
    for r in lines:
        times.setdefault((r["log_writer"], r["line_no"]), seconds(r["_time"]))
    asked = [w for w in watch if w["t"] >= meta["restored"]]
    # A store that starts again can drop a line it held while another arrives, and the counts would not show it.
    # Kubernetes gives the start in whole seconds, so it can have been up to one second later than it says.
    if any("held" in w and w["t"] < meta["store_started"] + 1 for w in asked):
        raise NoResult("the store started again after it had answered")
    # A store that is starting fails the questions, and its first answer ends that; from then on only an answer shows what it holds.
    first = next((i for i, w in enumerate(asked) if "held" in w), len(asked))
    looks = [w for i, w in enumerate(asked) if i < first or "held" in w]
    # Lines can still be on their way after the last question, so it has to be from the end of the cell.
    if meta["end"] - max([meta["restored"], *(w["t"] for w in looks)]) > WATCH_GAP_S:
        raise NoResult("the store was not asked until the end of the cell")
    if unwatched(meta["restored"], looks, meta["end"]) > WATCH_GAP_S:
        raise NoResult("the store was not asked often enough after the fault")
    caught = None
    for w in looks[first:]:
        if "old" not in w or w.get("cutoff", w["t"]) > w["t"] - FRESH_S + 0.001:
            raise NoResult("the watch did not count the old lines apart")
        held, final = count(w["old"]), sum(t < w["cutoff"] for t in times.values())
        if held > final:
            raise NoResult("the store held lines that it no longer has in the end")
        # The answer can hold what came until it was complete, so its end and not its start is when the store held that much.
        # A later question that finds lines still on their way takes the first match back.
        if held < final:
            caught = None
        elif caught is None:
            caught = w["until"] - meta["restored"]
    if caught is None:
        raise NoResult("the store never caught up with what it held in the end")
    return caught


def told(d, meta, cell):
    """What an operator was told of this gateway: the alerts, the lines missing by number, and the report's words."""
    pod = meta["pod"]
    prom = whole(os.path.join(d, "samples.json"))
    series = {}
    for name, answer in prom.items():
        if answer.get("status") != "success":
            raise NoResult(f"Prometheus did not answer about {name}")
        series[name] = answer["data"]["result"]
    # An alert that nobody could evaluate is not one that stayed quiet, so each of these must have been read.
    mine = {name: [s for s in series[name] if s["metric"].get("pod") == pod] for name in ("written", "newest", "missing", "silent")}
    # GatewayLogNotChecked reads the time of the last check, which belongs to no Pod.
    mine["checked"] = series["checked"]
    # Its own series end with the gateway: with its node, or when the healthy cell stops it in good order after the load.
    gone = meta["fault"] if cell["fault"] == "node" else meta["begin"] + LOAD_S if meta["cell"] == "healthy" else meta["end"]
    for name, until in (("written", gone), ("newest", meta["end"]), ("missing", meta["end"]), ("silent", meta["end"]), ("checked", meta["end"])):
        at = sorted(v[0] for s in mine[name] for v in s["values"])
        # The first minute is for finding the Pod, and one scrape may fail from then on.
        # A node that is killed soon after that minute leaves little to read, and a scrape from before it says nothing of the time after.
        since = meta["begin"] + FOUND_S
        inside = [t for t in at if since <= t <= until]
        seen = [since, *inside, until]
        if not inside or any(b - a > SCRAPE_GAP_S for a, b in zip(seen, seen[1:])):
            raise NoResult(f"Prometheus did not read {name!r} for the whole cell, so its silence says nothing")
    # The value is the time of the evaluation itself, so a scrape that repeats an old one adds nothing.
    ran = sorted({float(v[1]) for s in series["evaluated"] for v in s["values"]})
    seen = [meta["begin"], *(t for t in ran if meta["begin"] < t <= meta["end"]), meta["end"]]
    if any(b - a > EVAL_GAP_S for a, b in zip(seen, seen[1:])):
        raise NoResult("Prometheus did not evaluate the log alerts for the whole cell, so their silence says nothing")
    # The counter only grows while its process lives, so a zero that was read after the end covers every evaluation before it.
    # It was one process: its samples are in its container and go with it, and those from the start of the cell are there, as was seen above.
    failed = [v for s in series["failed"] for v in s["values"]]
    if any(float(v) > 0 for _, v in failed) or not any(t >= meta["end"] for t, _ in failed):
        raise NoResult("an evaluation of the log alerts failed or was not recorded")
    # The number that is judged, and the time of the check it is from, which one scrape shows together.
    # While the store does not answer, the check goes on showing the numbers it had.
    read, missing = max((v for s in mine["missing"] for v in s["values"]), key=lambda v: v[0])
    checked = max((float(v[1]) for s in series["checked"] for v in s["values"] if v[0] == read), default=0)
    if checked < meta["end"] - CHECKED_S:
        raise NoResult("the log check had no answer near the end, so its numbers are old")
    alerts = sorted({s["metric"]["alertname"] for s in series["alerts"]
                     if s["metric"]["alertname"].startswith("GatewayLog") and (s["metric"].get("pod") == pod or s["metric"]["alertname"] == "GatewayLogNotChecked")})
    r = whole(os.path.join(d, "report.json"))
    if r["exit"] != 0:
        raise NoResult(f"the report failed: {r['stderr']}")
    left = r["report"]["leftOut"] or []
    if any("could not be read" in x for x in left):
        raise NoResult("the report could not read the store")
    return alerts, int(float(missing)), [x for x in left if f'gateway Pod "{pod}"' in x], checked


def exact(gap):
    """Whether a report gives the times of a gap with their milliseconds."""
    return all("." in t for t in re.findall(r" (\d{4}-\S+Z)", gap))


def names(gap, since, until):
    """Whether the time a report gives for a gap touches the one from since to until.

    A report cuts its times to the millisecond, and one of the runs before 2026-12-31 to the second, so a gap can end that much later than it says.
    """
    at = {word: seconds(t) for word, t in re.findall(r"\b(after|before|between|and) (\d{4}-\S+Z)", gap)}
    cut = 0.001 if exact(gap) else 1
    start = at.get("after", at.get("between", float("-inf")))
    end = at.get("before", at.get("and", float("inf")))
    return bool(at) and start <= until and since < end + cut


def of_the_loss(d, sent, sure, lines, named, missing):
    """The gaps in the report that hold the first loss, because another gap of the same Pod says nothing of it."""
    have = {(r["request_id"], r["_msg"]) for r in lines}
    lost = [i for i in sure if any((i, w) not in have for w in WRITES)]
    if not lost:
        return named
    first = min(lost, key=lambda i: sent[i]["sent"])
    since, until = sent[first]["sent"], sure[first]
    held = [g for g in named if names(g, since, until)]
    # Within one second a gap can begin after the loss, and only one that counts every missing line then holds it for certain.
    if held and not any(exact(g) or int((re.match(r"\d+(?= lines )", g) or [0])[0]) >= max(missing, 1) for g in held):
        raise NoResult("the report gives its times in whole seconds, which do not tell the gap of the loss from another one")
    if held:
        return held
    asked = whole(os.path.join(d, "report.json"))["id"]
    at = [seconds(r["_time"]) for r in lines if r["request_id"] == asked]
    if not at:
        raise NoResult("the report was asked about a request without a stored line, so it had no time to look at")
    # The report is at fault only if it had to look at the whole time in which the lost line can have been written.
    # It looks around the stored lines of its request, and the client can have seen that request end much later than they say.
    apart = max(until - max(at), min(at) - since)
    if apart > COVERS_S:
        raise NoResult(f"the report was asked about a time {apart:.0f} s from the first loss, which it does not cover")
    return []


def judge(cell, tenants, alerts, missing, named, unsettled, length_s):
    """Why the prediction is refuted; an empty list says that it holds."""
    lost = sum(t["lost"] for t in tenants.values())
    others = sum(t["lost"] for name, t in tenants.items() if not (cell.get("flood") and name == FLOODER))
    out = []
    if cell["loses"] == "none" and others:
        out.append(f"{others} lines were lost where none may be")
    if cell["loses"] == "some" and not lost:
        out.append("no line was lost")
    if cell["loses"] == "little" and lost > LITTLE_S * 3 * len(TENANTS) * cell["rate"]:
        out.append(f"{lost} lines were lost, more than {LITTLE_S} s of them")
    # That the store does not answer is said of the store and not of a line.
    if lost and not set(alerts) - {"GatewayLogNotChecked"}:
        out.append("lines were lost and no alert said so")
    if lost and not named:
        out.append("lines were lost and the report did not name them")
    if cell["alert"] and cell["alert"] not in alerts:
        out.append(f"{cell['alert']} did not fire")
    if not lost and not cell["fault"] and alerts:
        out.append(f"nothing was lost and {', '.join(alerts)} fired")
    if not lost and not cell["fault"] and named:
        out.append("nothing was lost and the report names a gap")
    # A silent gateway's gap has no number, and every other one must count what was lost and not much more.
    if cell["fault"] != "node":
        if missing < lost:
            out.append(f"the numbers show {missing} missing lines and {lost} were lost")
        if missing > lost + 3 * unsettled + length_s / MARK_S + 1:
            out.append(f"the numbers show {missing} missing lines and only {lost} were lost")
    return out


def score(d, name):
    cell = CELLS[name]
    meta = whole(os.path.join(d, "meta.json"))
    if meta["cell"] != name:
        raise NoResult(f"the record is of {meta['cell']}")
    sent = requests(d, meta, cell)
    sure, unsettled = written(d, meta, cell, sent)
    lines = stored(d, sent)
    watch = ended(rows(os.path.join(d, "watch.jsonl")))
    happened(d, meta, cell, lines, watch)
    have, records = set(), {t: 0 for t in TENANTS}
    distinct = {t: set() for t in TENANTS}
    for r in lines:
        have.add((r["request_id"], r["_msg"]))
        t = sent[r["request_id"]]["tenant"]
        records[t] += 1
        distinct[t].add((r["log_writer"], r["line_no"]))
    tenants = {}
    for t in TENANTS:
        want = [(i, w) for i in sure if sent[i]["tenant"] == t for w in WRITES]
        lost = sum(x not in have for x in want)
        tenants[t] = {"sent": len(want), "stored": len(want) - lost, "lost": lost, "twice": records[t] - len(distinct[t])}
    alerts, missing, named, checked = told(d, meta, cell)
    named = of_the_loss(d, sent, sure, lines, named, missing)
    catch = None if cell["fault"] in (None, "node") else catch_up(meta, lines, watch)
    if catch is not None and checked < meta["restored"] + catch + SETTLE_S:
        raise NoResult("the log check had no answer after the store caught up, so its numbers are old")
    # A match can come at once and hold while requests go on, so the check must also cover the last line that is wanted.
    if checked < max(sure.values()) + SETTLE_S:
        raise NoResult("the log check had no answer after the last lines had settled, so its numbers are old")
    refuted = judge(cell, tenants, alerts, missing, named, len(unsettled), meta["end"] - meta["begin"])
    return {"tenants": tenants, "unsettled_requests": len(unsettled), "catch_up_s": None if catch is None else round(catch, 1), "alerts": alerts,
            "missing_by_number": missing, "report": named, "rotations": len(rotations(meta, cell)), "refuted": refuted}


def cost(path):
    """What a million requests take of the store, from its own counters over the whole run."""
    c = whole(path)
    lines = c["after"]["rows"] - c["before"]["rows"]
    size = c["after"]["bytes"] - c["before"]["bytes"]
    if lines < 10000 or size <= 0:
        raise NoResult(f"{lines} lines took {size} bytes, too few to say what one takes")
    return {"bytes_per_line": round(size / lines, 1), "gib_per_million_requests": round(size / lines * len(WRITES) * 1e6 / 2**30, 3)}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("dir")
    p.add_argument("--reps", type=int, default=REPS)
    a = p.parse_args()
    out, open_, refuted = {}, [], []
    for rep in range(1, a.reps + 1):
        for name in CELLS:
            key = f"{rep}-{name}"
            try:
                out[key] = score(os.path.join(a.dir, key), name)
                refuted += [f"{key}: {why}" for why in out[key]["refuted"]]
            except NoResult as e:
                out[key] = {"no_result": str(e)}
                open_.append(f"{key}: {e}")
    try:
        out["cost"] = cost(os.path.join(a.dir, "cost.json"))
    except NoResult as e:
        out["cost"] = {"no_result": str(e)}
        open_.append(f"cost: {e}")
    extra = sorted(set(map(os.path.basename, glob.glob(os.path.join(a.dir, "[0-9]*-*")))) - out.keys())
    if extra:
        open_.append(f"not registered: {', '.join(extra)}")
    print(json.dumps(out, indent=1, sort_keys=True))
    print(table(out))
    for why in refuted:
        print("REFUTED", why)
    for why in open_:
        print("NO RESULT", why)
    word = "REFUTED" if refuted else "NO RESULT" if open_ else "HOLDS"
    print(f"{'REHEARSAL, no result: ' if a.reps < REPS else ''}{word}")
    return 1 if refuted else 2 if open_ else 0


def table(out):
    lines = ["| Cell | Tenant | Lines sent | Stored | Lost | Stored twice | Caught up after | Alerts |", "|---|---|---:|---:|---:|---:|---:|---|"]
    for key, c in out.items():
        for t, n in c.get("tenants", {}).items():
            after = "" if c["catch_up_s"] is None else f"{c['catch_up_s']} s"
            lines.append(f"| `{key}` | {t} | {n['sent']} | {n['stored']} | {n['lost']} | {n['twice']} | {after} | {', '.join(c['alerts'])} |")
    return "\n".join(lines)


if __name__ == "__main__":
    sys.exit(main())
