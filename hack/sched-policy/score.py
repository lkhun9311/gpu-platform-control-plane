#!/usr/bin/env python3
"""Scores the scheduling policy study against its registration (issue 1011).

Usage: score.py RUN_DIR [RUN_DIR]     two runs also compare their admission orders
Prints every measure and one line per prediction, and exits 0 when all hold, 1 when one does not, and 2 when a segment is no result.
"""
import datetime
import itertools
import json
import os
import sys

import arrivals


class NoResult(Exception):
    pass


class Disturbed(NoResult):
    """The host was late, which says nothing about the policy, so the replay may repeat the segment."""


# Creating the longest list, 72 jobs, takes the API server about 2 s, and the first window opens 25 s in.
CREATE_LIMIT = 5


def overlap(a, b, lo, hi):
    return max(0.0, min(b, hi) - max(a, lo))


class Segment:
    def __init__(self, run, policy, name):
        self.where = f"{os.path.basename(os.path.normpath(run))} {policy} {name}"
        try:
            with open(os.path.join(run, policy, name + ".jsonl"), encoding="utf-8") as f:
                head, *events = [json.loads(line) for line in f]
        except (OSError, ValueError) as e:
            raise NoResult(f"{self.where}: {type(e).__name__}") from None
        if head["stuck"] or head["broken_watches"] or (head["policy"], head["segment"]) != (policy, name):
            raise NoResult(f"{self.where}: stuck={head['stuck']} broken={head['broken_watches']}")
        late = [s["planned"] for s in head["sent"] if s["begun"] - s["planned"] > 1 or s["sent"] - s["begun"] > CREATE_LIMIT]
        if late:
            raise Disturbed(f"{self.where}: the arrivals of {late} s were sent late")
        self.jobs = {a[1]: {"tenant": a[2], "card": a[3], "cards": a[4] * a[5], "seen": None, "admitted": [], "evicted": None, "reasons": []} for a in arrivals.SEGMENTS[name]}
        self.pods, self.end, self.start = {}, head["end"], head.get("start")
        # Every admission in the order the watch gave it, a job admitted again included, since two events can share a millisecond.
        self.order = []
        self.shares = [(e["t"], e["name"], int(e["share"] or 0)) for e in events if e["kind"] == "ClusterQueue"]
        for at, e in enumerate(events):
            if e["kind"] == "Workload" and e["job"] in self.jobs:
                j = self.jobs[e["job"]]
                before = len(j["admitted"])
                self.workload(j, e)
                # The place in the recording settles which of two events of one moment came first.
                j.setdefault("seen_at", at)
                if len(j["admitted"]) > before:
                    j.setdefault("admitted_at", at)
                    self.order.append(e["job"])
            elif e["kind"] == "Pod":
                self.pod(e)
        for n, j in self.jobs.items():
            if j["seen"] is None or not j["admitted"]:
                raise NoResult(f"{self.where}: no admission of {n} was heard")
            # A pod may end before it ran only by being deleted.
            lost = [p for p in self.of(n) if p["end"] is None and (p["run"] is not None or not p["gone"])]
            if not self.of(n) or lost:
                raise NoResult(f"{self.where}: the pods of {n} were not heard to their end")

    def workload(self, j, e):
        if j["seen"] is None:
            j["seen"] = e["t"]
        c = {x["type"]: x for x in e["conditions"]}
        on, open_ = c.get("Admitted", {}).get("status") == "True", bool(j["admitted"]) and j["admitted"][-1][1] is None
        done = c.get("Finished", {}).get("status") == "True" or e["change"] == "DELETED"
        if on and not done and not open_:
            j["admitted"].append([e["t"], None])
        elif open_ and (done or not on):
            j["admitted"][-1][1] = e["t"]
        if c.get("Evicted", {}).get("status") == "True" and j["evicted"] is None:
            j["evicted"] = e["t"]
        q = c.get("QuotaReserved")
        text = q["message"] if q and q["status"] == "False" else None
        if not j["reasons"] or j["reasons"][-1][1] != text:
            j["reasons"].append([e["t"], text])

    def pod(self, e):
        p = self.pods.setdefault(e["uid"], {"job": e["job"], "cards": e["cards"], "seen": e["t"], "placed": None, "run": None, "end": None, "ok": False, "node": None, "full": None, "gone": False})
        # The scheduler's own words tell a pod no node can hold from one it has not looked at yet.
        if any(c["status"] == "False" and "Insufficient nvidia.com/gpu" in (c["message"] or "") for c in e.get("conditions", [])) and p["full"] is None:
            p["full"] = e["t"]
        if e["node"] and p["placed"] is None:
            p["placed"], p["node"] = e["t"], e["node"]
        state = e["state"] or {}
        if ("running" in state or "terminated" in state) and p["run"] is None:
            p["run"] = e["t"]
        if ("terminated" in state or e["change"] == "DELETED") and p["run"] is not None and p["end"] is None:
            p["end"] = e["t"]
        p["gone"] = p["gone"] or e["change"] == "DELETED"
        if state.get("terminated", {}).get("exitCode") == 0:
            p["ok"] = True
        for name, key in (("running", "startedAt"), ("terminated", "finishedAt")):
            said = state.get(name, {}).get(key)
            if said and self.start and p.setdefault(key, None) is None:
                p[key] = datetime.datetime.fromisoformat(said.replace("Z", "+00:00")).timestamp() - self.start
                heard = p["run"] if name == "running" else p["end"]
                if heard is not None and not -1 <= heard - p[key] <= 3:
                    raise Disturbed(f"{self.where}: a container of {e['job']} was heard {heard - p[key]:.1f} s away from its own time")

    def of(self, job):
        return [p for p in self.pods.values() if p["job"] == job]

    def wait(self, job):
        return self.jobs[job]["admitted"][-1][0] - self.jobs[job]["seen"]

    def runs_after(self, job):
        return min(p["run"] for p in self.of(job) if p["run"] is not None) - self.jobs[job]["seen"]

    def card_time(self, tenant, card, lo, hi):
        return sum(p["cards"] * overlap(p["run"], p["end"] or self.end, lo, hi) for n, j in self.jobs.items() if (j["tenant"], j["card"]) == (tenant, card)
                   for p in self.of(n) if p["run"] is not None)

    def charged_idle(self, job):
        """Seconds from the job's admission until its last pod had a node, and whether the scheduler said no node could hold it."""
        pods = self.of(job)
        if any(p["placed"] is None for p in pods if p["ok"]):
            raise NoResult(f"{self.where}: a pod of {job} was never heard to get a node")
        return max(p["placed"] for p in pods if p["ok"]) - self.jobs[job]["admitted"][-1][0], any(p["full"] for p in pods)

    def free(self, card, at):
        """{node: free cards} of a card type at a moment, from the pods that held a node then; an unused node is not in it."""
        nodes = {p["node"] for n, j in self.jobs.items() if j["card"] == card for p in self.of(n) if p["node"]}
        return {n: 4 - sum(p["cards"] for p in self.pods.values() if p["node"] == n and p["placed"] <= at < (p["end"] or self.end)) for n in sorted(nodes)}

    def could_have_run_after(self, job):
        """Seconds until enough cards would have been free, had nothing been admitted once the job was there."""
        at, card, need = self.jobs[job]["seen"], self.jobs[job]["card"], self.jobs[job]["cards"]
        held = [p for n, j in self.jobs.items() if j["card"] == card and n != job and j["admitted_at"] < self.jobs[job]["seen_at"] for p in self.of(n) if (p["end"] or self.end) > at]
        # One node has to be empty for a job of four cards on one node, so the earliest node to empty decides.
        assert need == 4
        return min(max([p["end"] - at for p in held if p["node"] == n], default=0.0) for n in {p["node"] for p in self.pods.values() if p["node"]})

    def overtakers(self, job):
        """How many jobs of the same queue arrived later and were admitted while this one waited."""
        j, tenant = self.jobs[job], self.jobs[job]["tenant"]
        return sum(k["tenant"] == tenant and k["seen_at"] > j["seen_at"] and k["admitted_at"] < j["admitted_at"] for k in self.jobs.values())

    def mean_share(self, tenant, lo, hi):
        """The time average of the weighted share Kueue reported for the tenant's queue; None when it reports none."""
        marks = [(t, v) for t, n, v in self.shares if n == tenant]
        steps = [(max(a[0], lo), min(b[0], hi), a[1]) for a, b in zip(marks, marks[1:] + [(self.end, 0)]) if b[0] > lo and a[0] < hi]
        return sum((b - a) * v for a, b, v in steps) / (hi - lo) if steps else None

    def lost(self):
        return sum(p["cards"] * ((p["end"] or self.end) - p["run"]) for p in self.pods.values() if p["run"] is not None and not p["ok"])

    def rack_reason(self, job):
        """(seconds the first message about the racks stood, seconds the one after it stood, that message)."""
        j, until = self.jobs[job], self.jobs[job]["admitted"][-1][0]
        marks = [r for r in j["reasons"] if r[0] < until] + [[until, None], [until, None]]
        for a, b, c in zip(marks, marks[1:], marks[2:]):
            if a[1] and 'topology "racks"' in a[1]:
                return b[0] - a[0], c[0] - b[0], b[1] or ""
        return None

    def share_of_x(self):
        lo, hi = arrivals.WINDOWS[self.where.split()[-1]]
        for t in "xy":
            waiting = [n for n, j in self.jobs.items() if j["tenant"] == t and j["card"] == "b" and j["seen"] < lo and j["admitted"][0][0] >= hi]
            if not waiting:
                raise NoResult(f"{self.where}: tenant {t} had no job waiting through the whole window, so the split says nothing")
        x, y = (self.card_time(t, "b", lo, hi) for t in "xy")
        return x / (x + y), (x + y) / (8 * (hi - lo)), [self.mean_share(t, lo, hi) for t in "xy"]


def score(run):
    """[(prediction, what, held)] of one run."""
    out, fair = [], {"quota": False, "fair": True, "topology": False, "both": True}

    def say(n, what, held):
        out.append((n, what, held))
    for p in arrivals.POLICIES:
        s, racks = Segment(run, p, "fragmented"), arrivals.POLICIES[p]["topology"]
        free = s.free("a", s.jobs["pair"]["seen"])
        say(1, f"{p}: when the pair came the racks had {sorted(free.values())} cards free", sorted(free.values()) == [1, 1])
        pair, single = s.wait("pair"), s.wait("single")
        say(1, f"{p}: the pair waited {pair:.1f} s and the one-card job {single:.1f} s", (50 <= pair <= 60 and single <= 2) if racks else (pair <= 2 and 20 <= single <= 30))
        nodes = {q["node"] for q in s.of("pair") if q["ok"]}
        say(1, f"{p}: the pair ran on {len(nodes)} rack(s)", len(nodes) == (1 if racks else 2))
        if racks:
            shown = s.rack_reason("pair")
            first, then, text = shown or (0, 0, "")
            say(2, f"{p}: the first message about the racks stood for {first:.3f} s, then {text.split(': ')[-1]!r} for {then:.1f} s" if shown else f"{p}: no message named the racks",
                bool(shown) and first < 1 and then > 10 and "flavor b" in text)
        for n, name, on, off in ((3, "share", 0.375, 0.5), (4, "share-with-idle-loan", 0.25, 0.5)):
            got, used, shares = Segment(run, p, name).share_of_x()
            told = "none reported" if None in shares else f"{shares[0]:.0f} for x and {shares[1]:.0f} for y"
            say(n, f"{p} {name}: x had {got:.3f} of the card time, {100 * used:.0f}% of the cards in use, weighted share {told}", abs(got - (on if fair[p] else off)) <= 0.05)
        s = Segment(run, p, "overtake-five")
        w, could = s.wait("whole"), s.could_have_run_after("whole")
        say(5, f"{p}: the overtaken job waited {w:.1f} s behind {s.overtakers('whole')} later jobs, and four cards of one node would have been free after {could:.1f} s", w > 80 and could < 40 and s.overtakers("whole") > 0)
        s = Segment(run, p, "give-back")
        # The loan is the borrower's first two pods; those Kubernetes makes when it runs again are not part of it.
        ended, runs = [q for q in sorted(s.of("borrower"), key=lambda q: q["seen"])[:2] if not q["ok"]], s.runs_after("owner")
        called = s.jobs["borrower"]["evicted"]
        told = "the loan was never called back" if called is None else f"the loan was called back after {called - s.jobs['owner']['seen']:.1f} s"
        say(7, f"{p}: {told}, the owner ran after {runs:.1f} s, "
               f"and {len(ended)} pod(s) of the borrower lost {s.lost():.0f} card-seconds", called is not None and runs <= 5 and len(ended) == 2)
        s = Segment(run, p, "give-back-singles")
        ended, runs = [q for q in s.pods.values() if not q["ok"]], s.runs_after("owner")
        say(8, f"{p}: the owner was admitted after {s.wait('owner'):.1f} s and ran after {runs:.1f} s, and {len(ended)} one-card job(s) lost {s.lost():.0f} card-seconds",
            runs <= 8 if racks else (s.wait("owner") <= 5 and runs > 30))
    for p in arrivals.STRICT:
        s = Segment(run, p, "overtake-five")
        say(5, f"{p}: the overtaken job waited {s.wait('whole'):.1f} s behind {s.overtakers('whole')} later jobs", s.wait("whole") < 40 and s.overtakers("whole") == 0)
    for p in (*arrivals.POLICIES, *arrivals.STRICT):
        s = Segment(run, p, "overtake-four")
        idle, full = s.charged_idle("whole")
        say(6 if p in ("quota", "topology") else 0, f"{p}: the four-card job waited {s.wait('whole'):.1f} s and was charged without a place for {idle:.1f} s" + (", no node could hold it" if full else ""),
            idle > 10 and full if p == "quota" else idle <= 3 if p == "topology" else None)
    return sorted(out, key=lambda r: r[0])


def main(runs):
    if not 1 <= len(runs) <= 2:
        raise SystemExit(__doc__)
    bad = {}
    try:
        for run in runs:
            print(f"## {os.path.basename(os.path.normpath(run))}")
            for n, what, held in score(run):
                print(f"{'  -- ' if held is None else ' ok  ' if held else 'FAIL '} {n or ' '} {what}")
                # Prediction 6 asks the charge of quota in one run only, so its misses are weighed over both.
                if held is False:
                    bad.setdefault((n, what.split(":")[0]), []).append(run)
        if len(runs) == 2:
            print("## admission order")
            for p in (*arrivals.POLICIES, *arrivals.STRICT):
                for name in arrivals.segments(p):
                    a, b = (Segment(r, p, name) for r in runs)
                    moved = [f"{i + 1}: {x}/{y}" for i, (x, y) in enumerate(itertools.zip_longest(a.order, b.order, fillvalue="-")) if x != y]
                    # A job admitted again after losing its cards is part of the history that has to repeat.
                    again = [n for n in a.jobs if len(a.jobs[n]["admitted"]) != len(b.jobs[n]["admitted"])]
                    print(f"{p} {name}: " + ("the same" if not moved and not again else f"{len(moved)} of {max(len(a.order), len(b.order))} places differ"
                                             + (f" ({', '.join(moved)})" if moved else "") + (f"; admitted a different number of times: {', '.join(again)}" if again else "")))
    except NoResult as e:
        print(f"no result: {e}")
        return 2
    if len(bad.get((6, "quota"), [])) == 1 and len(runs) == 2:
        del bad[(6, "quota")]
    failed = sorted({k[0] for k in bad})
    print("predictions refuted: " + (", ".join(map(str, failed)) or "none"))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
