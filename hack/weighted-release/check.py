#!/usr/bin/env python3
"""Judges one scenario of the weighted release rehearsal from the files the run wrote.

Each check is a line with what was expected and what was found, and a scenario passes only when every check holds.
A file that is missing or cannot be read fails the scenario: nothing here reads an absent result as a good one.
"""
import argparse
import json
import math
import sys
from collections import Counter
from datetime import datetime


# The first step's weight, the gateway's replicas, and the bound on a rollback, as the rehearsal sets and declares them.
FIRST_WEIGHT = 10
GATEWAYS = 2
ROLLBACK_BOUND_S = 10
# The longest the client may be silent inside an interval a check speaks about.
# The load sends 20 requests a second and waits for no answer before the next one, so a longer silence is the client's own.
MAX_SILENCE_S = 2


def stamp(text):
    """The seconds since the epoch of an RFC 3339 time, as the driver writes it."""
    text = text.replace("Z", "+00:00")
    # Go writes nanoseconds and Python reads microseconds.
    if "." in text:
        head, rest = text.split(".", 1)
        frac, zone = rest[:-6], rest[-6:]
        text = head + "." + frac[:6].ljust(6, "0") + zone
    return datetime.fromisoformat(text).timestamp()


def load(path):
    with open(path) as f:
        return json.load(f)


def lines(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def window(rows, start, end):
    return [r for r in rows if start <= r["sent"] < end]


def share(rows, pred):
    """The share of rows that match, and how many rows it is of; None when there is none to take a share of."""
    if not rows:
        return None, 0
    return sum(1 for r in rows if pred(r)) / len(rows), len(rows)


def steps_once(verdicts, steps):
    """Whether the passed steps are each step once, in order, in epochs that only rise."""
    passed = [v for v in verdicts if v["verdict"] == "pass"]
    seqs = [int(v["epoch"].rsplit(".", 1)[1]) for v in verdicts]
    return [v["step"] for v in passed] == list(range(steps)) and seqs == sorted(set(seqs))


def writes_once(events):
    """Whether no decision that writes was reported twice for one epoch, over every driver process."""
    wrote = [(e["action"], e.get("epoch", "")) for e in events if e.get("action") not in ("wait", None) and not e.get("error")]
    return len(wrote) == len(set(wrote)), wrote


def silence(rows, start, end):
    """The longest time between start and end in which no request was sent."""
    marks = [start] + sorted(r["sent"] for r in window(rows, start, end)) + [end]
    return round(max(b - a for a, b in zip(marks, marks[1:])), 2)


class Checks:
    def __init__(self):
        self.rows = []

    def add(self, name, ok, found):
        self.rows.append({"check": name, "ok": bool(ok), "found": found})

    def result(self):
        return "pass" if self.rows and all(r["ok"] for r in self.rows) else "fail"


def judge(scenario, d):
    c = Checks()
    figures = {}
    final = load(d + "/status-final.json")
    rec = final["record"]
    timeline = lines(d + "/timeline.jsonl")
    rows = lines(d + "/rows.jsonl")
    events = lines(d + "/driver-events.jsonl")
    steps = len(rec["plan"]["steps"])
    weights = [t["weight"] for t in timeline if t.get("weight")]
    figures["requests"] = len(rows)
    figures["phase"] = rec["phase"]
    figures["weight"] = final["weight"]
    once, wrote = writes_once(events)
    figures["decisionsWritten"] = [" ".join(w) for w in wrote]
    # A client that died early leaves fewer rows, and fewer rows hold fewer failures.
    ended = load(d + "/loadgen.exit")
    c.add("the client sent until it was told to stop", ended == 0, ended)

    # One rule for the whole run, so that no part of a scenario is left out: every figure below counts requests that had to be there.
    # Neither end comes from the client's rows, because a client that fell silent would move it.
    # The weight watch is another process that runs until the client is told to stop.
    if scenario == "unproven":
        down = load(d + "/down.json")
        # The client starts once the old revision has gone; a run from before that time was recorded is held to the stop itself.
        begin = down.get("loadAt", down["downAt"])
    else:
        begin = stamp(load(d + "/start.json")["record"]["stepSince"])
    end = max((t["at"] for t in timeline), default=begin)
    gap = silence(rows, begin, end)
    c.add("the client was never silent for more than %d seconds from the start of the release to the last look at its weight" % MAX_SILENCE_S,
          begin < end and gap <= MAX_SILENCE_S, gap)

    # A timeout or a lost connection has status 0 and is no server's answer, so no figure below would count it as a failure.
    # An answer of another status, or one that names neither deployment, says nothing of the release either.
    strange = Counter("%s %s" % (r["status"], r["said"]) for r in rows
                      if not (r["status"] >= 500 or (r["status"] == 200 and r["said"] in ("stable", "candidate"))))
    figures["unexpectedAnswers"] = dict(strange)
    c.add("every request was answered, by one of the two deployments or by a server error", not strange, dict(strange))

    def answers_after():
        """The answers from three seconds after the last transition."""
        return window(rows, stamp(rec["since"]) + 3, math.inf)

    if scenario in ("good", "resume"):
        c.add("the release completed", rec["phase"] == "completed", rec["phase"])
        c.add("the candidate ends at weight 100", final["weight"] == 100, final["weight"])
        c.add("each step passed once, in order", steps_once(rec.get("verdicts", []), steps),
              [[v["step"], v["epoch"], v["verdict"]] for v in rec.get("verdicts", [])])
        c.add("no decision was written twice", once, figures["decisionsWritten"])
        c.add("no request of the candidate was touched by a failure", final["affected"] == 0, final["affected"])
        after = answers_after()
        s, n = share(after, lambda r: r["said"] == "candidate")
        figures["candidateShareAfterCompletion"] = {"share": s, "of": n}
        c.add("after completion every answer is the candidate's", n > 0 and s == 1.0, figures["candidateShareAfterCompletion"])
        bad = [r for r in rows if r["status"] != 200]
        figures["failedRequests"] = len(bad)
        c.add("no request failed during the release", not bad, len(bad))
        # The share the client saw inside each step, away from the two seconds around a change of weight.
        shares = []
        marks = [(t["at"], t["weight"]) for t in timeline if t.get("weight")]
        for i, step in enumerate(rec["plan"]["steps"]):
            at = [m[0] for m in marks if int(m[1].split("/")[0]) == step["weight"] and m[1].endswith("." + str(2 * i + 1))]
            if not at:
                shares.append({"weight": step["weight"], "share": None, "of": 0})
                continue
            s, n = share(window(rows, min(at) + 2, max(at) - 1), lambda r: r["said"] == "candidate")
            shares.append({"weight": step["weight"], "share": s, "of": n})
        figures["candidateShareByStep"] = shares
        for sh in shares:
            ok = sh["share"] is not None and sh["of"] >= 100 and abs(sh["share"] - sh["weight"] / 100) <= 0.05
            c.add("the client saw the candidate's share within 5 points of weight %d" % sh["weight"], ok, sh)
    if scenario == "resume":
        kill = load(d + "/kill.json")
        figures["driverKilled"] = kill
        c.add("the driver was killed inside a step, and another process finished the release",
              kill["phaseAtKill"] == "observing" and kill["podBefore"] != kill["podAfter"] and kill["stepAtKill"] < steps - 1, kill)
        # A write that the API server refused decided nothing.
        writers = sorted({e["process"] for e in events if e.get("action") not in ("wait", None) and not e.get("error")})
        c.add("the killed driver and its replacement each wrote a decision, and nobody else did",
              writers == sorted([kill["podBefore"], kill["podAfter"]]), writers)

    if scenario == "failing":
        v = rec.get("verdicts", [])
        c.add("the candidate was rolled back", rec["phase"] == "rolled-back" and final["weight"] == 0, [rec["phase"], final["weight"]])
        c.add("the first step failed and no later step ran", bool(v) and v[-1]["verdict"] == "fail" and all(x["step"] == 0 for x in v),
              [[x["step"], x["verdict"], x.get("reason", "")] for x in v])
        c.add("the weight never went above the first step", all(int(w.split("/")[0]) in (10, 0) for w in weights), sorted(set(weights)))
        start, back = stamp(rec["stepSince"]), stamp(rec["since"])
        inside = window(rows, start, back)
        s, n = share(inside, lambda r: r["status"] >= 500)
        bad = [r for r in inside if r["status"] >= 500]
        figures["failedShareBeforeRollback"] = {"share": s, "of": n, "failed": len(bad), "seconds": round(back - start, 1)}
        # The pick is a credit counter per gateway process, so the candidate's requests are the weight's share and less than one more for each process.
        allowed = n * FIRST_WEIGHT / 100 + GATEWAYS
        figures["failedAllowedBeforeRollback"] = round(allowed, 1)
        c.add("before the rollback the client's failed answers are at most the first weight's share of its requests, and one for each gateway process",
              n > 0 and 0 < len(bad) <= allowed, [len(bad), round(allowed, 1), n])
        # Declared before the first run: three looks of the driver at two seconds each, and the asking of the old revision.
        # The time is the first look that found weight 0 on the object, because the record's own time is taken before its write.
        first = min((r["ended"] for r in rows if r["status"] >= 500), default=None)
        zero = min((t["at"] for t in timeline if t.get("weight", "").startswith("0/")), default=None)
        took = None if first is None or zero is None else round(zero - first, 1)
        figures["secondsFromFirstFailureToRollback"] = took
        c.add("the weight was seen at 0 within %d seconds of the first failed answer" % ROLLBACK_BOUND_S,
              took is not None and took <= ROLLBACK_BOUND_S, took)
        late = answers_after()
        s2, n2 = share(late, lambda r: r["status"] != 200 or r["said"] != "stable")
        figures["requestsNotStableAfterRollback"] = {"share": s2, "of": n2}
        c.add("from three seconds after the rollback every answer is the old revision's", n2 >= 50 and s2 == 0.0, figures["requestsNotStableAfterRollback"])
        failed = sum(1 for r in rows if r["status"] >= 500)
        figures["clientFailures"], figures["recordAffected"] = failed, final["affected"]
        c.add("the record's count of touched requests is the client's count of failed answers", failed == final["affected"], [failed, final["affected"]])

    def stable_again():
        after = answers_after()
        s, n = share(after, lambda r: r["status"] != 200 or r["said"] != "stable")
        figures["requestsNotStableAfterRollback"] = {"share": s, "of": n}
        c.add("from three seconds after the rollback every answer is the old revision's", n >= 20 and s == 0.0, figures["requestsNotStableAfterRollback"])

    if scenario == "evidence":
        kill = load(d + "/kill.json")
        frozen = load(d + "/status-frozen.json")
        figures["gatewayReplaced"], figures["frozen"] = kill, {k: frozen["record"].get(k) for k in ("phase", "reason", "rollbackDue", "step")}
        v = frozen["record"].get("verdicts", [])
        c.add("a gateway replica of the cohort was replaced", kill["podGone"] and kill["phaseAtKill"] == "observing", kill)
        c.add("the cohort was judged not enough evidence", bool(v) and v[-1]["verdict"] == "not-enough-evidence", [[x["step"], x["verdict"]] for x in v])
        c.add("the release froze and owes no rollback", frozen["record"]["phase"] == "frozen" and not frozen["record"].get("rollbackDue"),
              figures["frozen"])
        held = [t for t in timeline if t["at"] >= kill["at"] and t["at"] <= frozen["heldUntil"]]
        c.add("the weight stayed at the first step from the replacement until the hold ended",
              len(held) >= 10 and all(t.get("weight", "").startswith("10/") for t in held), sorted({t.get("weight", "") for t in held}))
        c.add("no pass and no failure was recorded", all(x["verdict"] == "not-enough-evidence" for x in v), [x["verdict"] for x in v])
        bad = [r for r in rows if r["status"] >= 500]
        figures["failedRequests"] = len(bad)
        # What ended the freeze is a person's abort, which is the one way out the command offers.
        c.add("an abort then rolled the candidate back", rec["phase"] == "rolled-back" and rec.get("cause") == "aborted", [rec["phase"], rec.get("cause")])

        stable_again()

    if scenario == "unproven":
        blocked = load(d + "/status-blocked.json")
        b = blocked["record"]
        figures["blocked"] = {k: b.get(k) for k in ("phase", "reason", "rollbackDue", "cause")}
        figures["stableDown"] = down
        c.add("the candidate's step failed", any(x["verdict"] == "fail" for x in b.get("verdicts", [])), [x["verdict"] for x in b.get("verdicts", [])])
        c.add("the rollback is owed and not done", b["phase"] == "frozen" and b.get("rollbackDue") is True and blocked["weight"] == 10,
              [b["phase"], b.get("rollbackDue"), blocked["weight"]])
        c.add("the record says the old revision is unproven", b.get("reason") == "rollback-target-unproven", b.get("reason"))
        said = [e for e in events if e.get("action") == "freeze" and e.get("reason") == "rollback-target-unproven"]
        c.add("the driver said so in its log", len(said) >= 1, len(said))
        held = [t for t in timeline if blocked["at"] <= t["at"] <= blocked["heldUntil"]]
        c.add("the weight stayed while the old revision could not serve",
              len(held) >= 10 and all(t.get("weight", "").startswith("10/") for t in held), sorted({t.get("weight", "") for t in held}))
        # The candidate failed before the freeze was seen, so the client's requests of that time are what the owed rollback rests on.
        early = window(rows, figures["stableDown"]["downAt"], stamp(b["since"]))
        bad = [r for r in early if r["status"] >= 500]
        figures["failedBeforeFreeze"] = {"failed": len(bad), "of": len(early)}
        c.add("a client request failed after the old revision was stopped and before the release froze", len(bad) > 0, [len(bad), len(early)])
        c.add("once the old revision served again the rollback was done", rec["phase"] == "rolled-back" and final["weight"] == 0, [rec["phase"], final["weight"]])
        c.add("the rollback came after the old revision was back", stamp(rec["since"]) >= figures["stableDown"]["restoredAt"],
              [rec["since"], figures["stableDown"]["restoredAt"]])
        stable_again()
    return {"scenario": scenario, "result": c.result(), "checks": c.rows, "figures": figures}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("scenario", choices=["good", "failing", "resume", "evidence", "unproven"])
    ap.add_argument("dir")
    a = ap.parse_args()
    try:
        out = judge(a.scenario, a.dir)
    except Exception as e:  # A file the run did not write is a scenario that did not pass.
        out = {"scenario": a.scenario, "result": "fail", "checks": [{"check": "the run's files can be read", "ok": False, "found": repr(e)}], "figures": {}}
    json.dump(out, sys.stdout, indent=1)
    sys.exit(0 if out["result"] == "pass" else 1)


if __name__ == "__main__":
    main()
