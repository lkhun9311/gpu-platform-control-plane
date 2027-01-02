#!/usr/bin/env python3
"""Judges the lost log line study: what the client and the usage ledger prove was written, against what the store holds.

  score.py DIR [--reps N]     DIR holds one directory for each repetition and cell, as run.sh leaves them

Exit 0 every prediction holds, 1 one is refuted, 2 no result.
Missing evidence is no result, never a zero: a cell whose fault did not happen, whose records were cut or whose alerts
nobody evaluated says nothing about lost lines.
A record is read by what it must say and not by what it must not: a state, a sentence or a shape this does not know is no result.
It guards against evidence that is missing, not against a record that somebody made up.
Fewer than REPS repetitions are a rehearsal and are printed as one.
"""

import argparse
import dataclasses
import datetime
import glob
import json
import math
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
# The rules are evaluated every 15 s at a fixed moment of that time, so at most one evaluation falls between two that are this close.
EVERY_S = 16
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
    # The client can lose the answer to a refused request, and the ledger then has the row of one that owes no three lines.
    if refused := [r for r in ledger if r.get("id") in unseen and r["status"] != 200]:
        raise NoResult(f"{len(refused)} requests were refused by the ledger, the first with {refused[0]['status']}, and refused ones do not always have lines")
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


def stored(d, meta, sent):
    out = rows(os.path.join(d, "stored.jsonl"))
    for r in out:
        if r["request_id"] not in sent:
            raise NoResult(f"the store holds a line of {r['request_id']!r}, which the client did not send")
        if r["service"] != "gateway" or not r["log_writer"] or not r["line_no"]:
            raise NoResult("a stored line has no number or is not the gateway's")
        if r["pod"] != meta["pod"]:
            raise NoResult(f"the store holds a line of gateway Pod {r['pod']!r}, and the alerts and the report are read of {meta['pod']!r}")
    if len({r["log_writer"] for r in out}) > 1:
        raise NoResult("the gateway started again during the cell")
    return out


def complete(meta, cell, lines, watch):
    """That the lines read at the end are all that the store held, by its own count shortly before."""
    held = [w for w in watch if "held" in w]
    if not held or held[-1]["t"] < meta["end"] - WATCH_GAP_S:
        raise NoResult("the store was not asked for its count until the end of the cell")
    # A flood's lines are counted as often as they are stored; watch in client.py.
    have = len(lines) if cell.get("flood") else len({(r["log_writer"], r["line_no"]) for r in lines})
    if have < count(held[-1]["held"]):
        raise NoResult(f"{have} lines were read from the store, which had counted {count(held[-1]['held'])}")


def count(value):
    """How many lines the store said it held of all tenants."""
    if not isinstance(value, dict) or not all(finite(n) and n >= 0 for n in value.values()):
        raise NoResult("an answer of the store has no usable count")
    return sum(value.values())


def finite(value):
    return type(value) in (int, float) and math.isfinite(value)


def ended(watch):
    """The watch with the end of every question.

    A failed question of an older record has none.
    The next one was asked only after it, so it had ended by then, and nothing bounds the last one.
    """
    # A record that is neither an answer nor a failure would pass for a failure, and so for a store that was down.
    if any(("held" in w) == ("error" in w) or ("error" in w and ("old" in w or "cutoff" in w or not isinstance(w["error"], str) or not w["error"].strip())) for w in watch):
        raise NoResult("a question to the store has neither an answer nor an error, or parts of both")
    # Every cell reads the watch, and a question that lost a part of its answer may have lost another.
    if any("held" in w and not {"old", "cutoff", "until"} <= w.keys() for w in watch):
        raise NoResult("the watch did not count the old lines apart")
    # A cell that compares no counts would let an answer without values pass for one that was read.
    for w in watch:
        if "held" in w:
            count(w["held"]), count(w["old"])
            # One question counts both, and the old lines are some of the held ones.
            if w["held"].keys() != w["old"].keys() or any(n > w["held"][t] for t, n in w["old"].items()):
                raise NoResult("an answer of the store counts more old lines than lines")
        if not all(finite(w[k]) for k in ("t", "cutoff", "until") if k in w) or w.get("until", w["t"]) < w["t"] or w.get("cutoff", w["t"]) > w["t"]:
            raise NoResult("a question to the store has no usable time")
        # An answer that counted by another age than the registered one says nothing of the old lines, and the client writes the time in milliseconds.
        if "held" in w and abs(w["cutoff"] - (w["t"] - FRESH_S)) > 0.001:
            raise NoResult("the watch did not count the old lines apart")
    if any(b["t"] < a["t"] for a, b in zip(watch, watch[1:])):
        raise NoResult("the questions to the store are not in order")
    # One client asks, and it waits for an answer before it asks again.
    if any(w.get("until", w["t"]) > after["t"] for w, after in zip(watch, watch[1:])):
        raise NoResult("a question to the store ended after the next one began")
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
    # Kubernetes gives the start in whole seconds, so it can have been up to one second later than it says.
    if kind != "store" and meta["store_started"] + 1 > meta["begin"]:
        raise NoResult("the store started again during the cell, and what it held then can be gone")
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
    # Lines can still be on their way after the last question; that one came near the end of the cell, which complete saw to.
    if unwatched(meta["restored"], looks, meta["end"]) > WATCH_GAP_S:
        raise NoResult("the store was not asked often enough after the fault")
    caught = None
    for w in looks[first:]:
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
    """What an operator was told of this gateway: the alerts, the lines missing by number and the time of that check."""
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
    # Two series would be of two processes or two groups, and one of them says nothing of the other's evaluations.
    if any(len(series[name]) != 1 for name in ("evaluated", "failed")):
        raise NoResult("the evaluations of the log alerts are not one series, so their count is not of one process")
    # Equal times alone would pair the evaluations of one Prometheus with the count of another.
    of = [{k: v for k, v in series[name][0]["metric"].items() if k != "__name__"} for name in ("evaluated", "failed")]
    if of[0] != of[1] or not of[0].get("instance"):
        raise NoResult("the evaluations of the log alerts and their failures are not of one Prometheus")
    # One scrape reads both, so a time that only one of them has is of another process or of samples that were lost.
    # The failures are asked for last and can have scrapes that came after the other answer.
    # The two questions reach back to slightly different times before the cell, so a scrape from before it can be in one answer alone.
    read = [{v[0] for v in series[name][0]["values"] if v[0] >= meta["begin"]} for name in ("evaluated", "failed")]
    if read[0] != {t for t in read[1] if t <= max(read[0], default=0)}:
        raise NoResult("the evaluations of the log alerts and their failures were not read together, so the count may be of another process")
    # The value is the time of the evaluation itself, so a scrape that repeats an old one adds nothing.
    ran = sorted({float(v[1]) for s in series["evaluated"] for v in s["values"]})
    seen = [meta["begin"], *(t for t in ran if meta["begin"] < t <= meta["end"]), meta["end"]]
    if any(b - a > EVAL_GAP_S for a, b in zip(seen, seen[1:])):
        raise NoResult("Prometheus did not evaluate the log alerts for the whole cell, so their silence says nothing")
    # The counter only grows while its process lives, so a zero that was read after the end covers every evaluation before it.
    # Its Pod is never started again (restartPolicy Never in run.sh) and its samples go with its container, so every evaluation seen above is of the process that kept this count.
    failed = [v for s in series["failed"] for v in s["values"]]
    if any(float(v) != 0 for _, v in failed) or not any(t >= meta["end"] for t, _ in failed):
        raise NoResult("an evaluation of the log alerts failed or was not recorded")
    # An evaluation of a process before it would be lost with its count, so the first one seen has to be the first of the cell.
    # One from before the cell says nothing of that, because the process that ran it may have ended since.
    if min((t for t in ran if t >= meta["begin"]), default=math.inf) > meta["begin"] + EVERY_S:
        raise NoResult("the count of failed evaluations does not go back to the start of the cell, so Prometheus may have started again")
    # The number that is judged, and the time of the check it is from, which one scrape shows together.
    # While the store does not answer, the check goes on showing the numbers it had.
    read, missing = max((v for s in mine["missing"] for v in s["values"]), key=lambda v: v[0])
    checked = max((float(v[1]) for s in series["checked"] for v in s["values"] if v[0] == read), default=0)
    if checked < meta["end"] - CHECKED_S:
        raise NoResult("the log check had no answer near the end, so its numbers are old")
    fired = {}
    for s in series["alerts"]:
        name = s["metric"]["alertname"]
        if name.startswith("GatewayLog") and (s["metric"].get("pod") == pod or name == "GatewayLogNotChecked"):
            fired.setdefault(name, []).extend(v[0] for v in s["values"] if meta["begin"] <= v[0] <= meta["end"])
    alerts = sorted(name for name, at in fired.items() if at)
    # One alert belongs to no Pod, so it can still be firing for the cell before and say nothing of this one's fault.
    if cell["fault"] and (early := [name for name in alerts if min(fired[name]) < meta["fault"]]):
        raise NoResult(f"{', '.join(early)} fired before the fault, so it is no word about it")
    return alerts, int(float(missing)), checked


@dataclasses.dataclass(frozen=True)
class Gap:
    """What a report says is missing of one gateway Pod; an end it does not know is infinite."""

    text: str
    pod: str
    since: float
    until: float
    # How much later than it says each end can be.
    step: float

    def surely_meets(self, since, until):
        """That it and this time overlap wherever in their steps its own ends are."""
        return self.since + self.step <= until and since < self.until - self.step


@dataclasses.dataclass(frozen=True)
class Report:
    """What platformctl said, with the time it says it looked at, which is None where no line of the request was stored."""

    since: float | None
    until: float | None
    gaps: tuple[Gap, ...]


# The four sentences of LineGap.String in internal/incident/lines.go.
TIME = r"(\d{4}-\S+Z)"
GAPS = tuple(re.compile(x) for x in (
    rf'gateway Pod "(?P<pod>[^"]+)" has no stored line after (?P<since>{TIME}) and did not say that it ended, so anything it wrote since is missing',
    rf'the lines that gateway Pod "(?P<pod>[^"]+)" wrote before (?P<until>{TIME}) are not in the log store',
    rf'no line of gateway Pod "(?P<pod>[^"]+)" is stored between (?P<since>{TIME}) and (?P<until>{TIME}), although it ran then',
    rf'\d+ lines that gateway Pod "(?P<pod>[^"]+)" wrote between (?P<since>{TIME}) and (?P<until>{TIME}) are not in the log store',
))


def gap(text):
    """The gap a sentence of a report names.

    Any other sentence says that the report could not look at something, and which gap it then lacks nobody knows.
    """
    m = next((m for g in GAPS if (m := g.fullmatch(text))), None)
    if not m:
        raise NoResult(f"the report left out something that is no gap: {text}")
    at = m.groupdict()
    times = [t for t in (at.get("since"), at.get("until")) if t]
    # A report of an older build cuts its times, to the millisecond or to the second, so a gap can begin and end that much later than it says.
    # A float of a time in this century is good to a quarter of a microsecond, so no time is taken for more exact than a whole one.
    step = max(1e-6, *(10.0 ** -len(t.partition(".")[2].rstrip("Z")) for t in times))
    until = seconds(at["until"]) + step if at.get("until") else float("inf")
    return Gap(text, at["pod"], seconds(at["since"]) if at.get("since") else float("-inf"), until, step)


def reported(d, sent):
    """The report, once it says that it asked the log store about the request it was asked about."""
    r = whole(os.path.join(d, "report.json"))
    if r["exit"] != 0:
        raise NoResult(f"the report failed: {r['stderr']}")
    said = r["report"]
    if said["requestId"] != r["id"] or r["id"] not in sent:
        raise NoResult(f"the report is about {said['requestId']!r} and was asked about {r['id']!r}")
    state = said["sources"]["logs"]["state"]
    # Without the store's answer the report looks for no gap, and says so only here.
    if state not in ("answered", "empty"):
        raise NoResult(f"the report could not read the store: {said['sources']['logs'].get('reason')}")
    at = [seconds(e["at"]) for e in said["timeline"] or [] if e["source"] == 'log "gateway"']
    if (state == "answered") != bool(at):
        raise NoResult("the report does not show the lines it says it found")
    return Report(min(at, default=None), max(at, default=None), tuple(gap(x) for x in said["leftOut"] or []))


def of_the_loss(report, pod, sent, sure, lines):
    """The gaps in the report that hold the first loss, because another gap of the same Pod says nothing of it."""
    named = [g for g in report.gaps if g.pod == pod]
    have = {(r["request_id"], r["_msg"]) for r in lines}
    lost = [i for i in sure if any((i, w) not in have for w in WRITES)]
    if not lost:
        return named
    first = min(lost, key=lambda i: sent[i]["sent"])
    since, until = sent[first]["sent"], sure[first]
    # A report without a time looks through a week, and a gap it names there at the time of the loss is named all the same.
    held = [g for g in named if g.since <= until and since < g.until]
    # Within what a report cuts off, a gap can begin after the loss or end before it.
    # The lines that were read before the report cannot tell which, because a late one can have filled the hole they show and the report names the next.
    if held and not any(g.surely_meets(since, until) for g in held):
        raise NoResult("the report cuts its times too short to tell the gap of the loss from another one")
    if held:
        return held
    if report.since is None:
        raise NoResult("the report was asked about a request without a stored line, so it had no time to look at")
    # The report is at fault only if it had to look at the whole time in which the lost line can have been written.
    # It looks around the lines it found of its request, and the client can have seen that request end much later than they say.
    apart = max(until - report.until, report.since - since)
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
    lines = stored(d, meta, sent)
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
    complete(meta, cell, lines, watch)
    alerts, missing, checked = told(d, meta, cell)
    report = reported(d, sent)
    named = [g.text for g in of_the_loss(report, meta["pod"], sent, sure, lines)]
    catch = None if cell["fault"] in (None, "node") else catch_up(meta, lines, watch)
    if catch is not None and checked < meta["restored"] + catch + SETTLE_S:
        raise NoResult("the log check had no answer after the store caught up, so its numbers are old")
    # A match can come at once and hold while requests go on, so the check must also cover the last line that is wanted.
    if checked < max(sure.values()) + SETTLE_S:
        raise NoResult("the log check had no answer after the last lines had settled, so its numbers are old")
    refuted = judge(cell, tenants, alerts, missing, named, len(unsettled), meta["end"] - meta["begin"])
    return {"tenants": tenants, "unsettled_requests": len(unsettled), "catch_up_s": None if catch is None else round(catch, 1), "alerts": alerts,
            "missing_by_number": missing, "report": named, "report_had_a_time": report.since is not None, "rotations": len(rotations(meta, cell)), "refuted": refuted}


def cost(path):
    """What a million requests take of the store, from its own counters over the whole run."""
    c = whole(path)
    lines = c["after"]["rows"] - c["before"]["rows"]
    size = c["after"]["bytes"] - c["before"]["bytes"]
    if lines < 10000 or size <= 0:
        raise NoResult(f"{lines} lines took {size} bytes, too few to say what one takes")
    return {"bytes_per_line": round(size / lines, 1), "gib_per_million_requests": round(size / lines * len(WRITES) * 1e6 / 2**30, 3)}


def known(read, *args):
    """What read makes of a record, where one that lacks a field or has another shape is no result and no verdict of its own."""
    try:
        return read(*args)
    except (KeyError, TypeError, ValueError, AttributeError, IndexError, OverflowError) as e:
        raise NoResult(f"the record has another shape than this study's: {type(e).__name__}: {e}") from e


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
                out[key] = known(score, os.path.join(a.dir, key), name)
                refuted += [f"{key}: {why}" for why in out[key]["refuted"]]
            except NoResult as e:
                out[key] = {"no_result": str(e)}
                open_.append(f"{key}: {e}")
    try:
        out["cost"] = known(cost, os.path.join(a.dir, "cost.json"))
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
