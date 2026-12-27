#!/usr/bin/env python3
"""Scores the GPU study against its registration (issue 1011).

Usage: score_gpu.py RUN_DIR
Prints every cell, every arm and one line per prediction, and exits 0 when all hold, 1 when one does not, and 2 when something is no result.
The registration is docs/superpowers/specs/2026-12-26-scheduling-policies-gpu-design.md, and the numbers below are its numbers.
"""
import datetime
import glob
import json
import os
import statistics
import sys

import cells
import usage

ADMIT_S, RUN_S, RUN_SHORTER_S = 5, 60, 60
NEVER_ADMIT_S = (100, 200)
FREE_S, FREE_TERM_S = 15, 30
OVERHEAD = 0.10
USEFUL_APART, USED_ALIKE = 0.04, 0.05
CLOCK_S = 0.5
# A create that took longer leaves the moment of the request in doubt.
CREATE_S = 5


class NoResult(Exception):
    pass


class Disturbed(NoResult):
    """The host or the timing was off, which says nothing about the policy, so the cell may be run again."""


def lines(d, name):
    with open(os.path.join(d, name), encoding="utf-8") as f:
        return [json.loads(x) for x in f if x.strip()]


class Cell:
    def __init__(self, d):
        self.name = os.path.basename(os.path.normpath(d))
        try:
            with open(os.path.join(d, "cell.json"), encoding="utf-8") as f:
                self.head = h = json.load(f)
            watch, events = lines(d, "watch.jsonl"), lines(d, "events.jsonl")
            self.series, self.failed_scrapes = usage.load(os.path.join(d, "dcgm.jsonl"))
        except (OSError, ValueError, usage.Unreadable) as e:
            raise NoResult(f"{self.name}: {type(e).__name__}: {e}") from None
        self.arm, self.config, self.per_node = cells.arm(h["arm"]), h["config"], cells.SHAPES[h["shape"]]
        if h["stuck"] or h["broken_watches"]:
            raise NoResult(f"{self.name}: stuck={h['stuck']} broken={h['broken_watches']}")
        if not h["rehearsal"] and any(r["model"] == "FAKE" for s in self.series.values() for _, r in s):
            raise NoResult(f"{self.name}: its GPU readings were made up for a rehearsal")
        self.lent, self.asked = cells.borrowers(self.per_node), cells.owners(self.per_node, self.arm["whole"])
        if h["succeeded"] != {j: True for j in self.lent + self.asked}:
            raise NoResult(f"{self.name}: the jobs ended as {h['succeeded']}")
        self.clocks(h["clock"], events)
        self.request = h["request"] + self.shift
        if h["request_done"] - h["request"] > CREATE_S:
            raise Disturbed(f"{self.name}: creating the owner's jobs took {h['request_done'] - h['request']:.1f} s")
        self.jobs = {j: {"admitted": [], "evicted": 0, "going": False} for j in self.lent + self.asked}
        self.pods = {}
        for e in watch:
            e["t"] += self.shift
            if e["kind"] == "Workload" and e["job"] in self.jobs:
                self.workload(self.jobs[e["job"]], e)
            elif e["kind"] == "Pod":
                self.pod(e)
        self.training(events)
        self.comparable()

    def clocks(self, clock, events):
        off = [c["offset"] for c in clock]
        doubt = max([c["rtt"] / 2 for c in clock] + [e["rtt"] / 2 for e in events if e["event"] == "start"])
        if doubt > CLOCK_S or abs(off[0] - off[1]) > CLOCK_S:
            raise Disturbed(f"{self.name}: the clocks are known to {doubt:.2f} s and moved {abs(off[0] - off[1]):.2f} s")
        self.shift = statistics.mean(off)

    def workload(self, j, e):
        c = {x["type"]: x["status"] for x in e["conditions"]}
        why = next((x["reason"] for x in e["conditions"] if x["type"] == "Preempted"), None)
        on, was_on = c.get("Admitted") == "True", bool(j["admitted"]) and j["admitted"][-1][1] is None
        if on and not was_on and c.get("Finished") != "True":
            j["admitted"].append([e["t"], None])
        elif was_on and not on:
            j["admitted"][-1][1] = e["t"]
        # The condition stays up over several events, and each time it rises is one reclaim.
        if c.get("Preempted") == "True" and not j["going"]:
            j["evicted"] += 1
            # A preemption for anyone but the owner would charge its lost steps to the policy.
            if why != "InCohortReclamation" or e["t"] < self.request - CLOCK_S:
                raise NoResult(f"{self.name}: {e['job']} was preempted for {why} {e['t'] - self.request:+.1f} s from the owner's request, which is no reclaim by the owner")
        j["going"] = c.get("Preempted") == "True"

    def pod(self, e):
        p = self.pods.setdefault(e["name"], {"job": e["job"], "ns": e["namespace"], "cards": e["cards"], "node": None, "placed": None, "ran": None, "end": None})
        if e["node"] and p["placed"] is None:
            p["placed"], p["node"] = e["t"], e["node"]
        state = e["state"] or {}
        if ("running" in state or "terminated" in state) and p["ran"] is None:
            p["ran"] = e["t"]
        if ("terminated" in state or e["change"] == "DELETED") and p["end"] is None:
            p["end"] = e["t"]
            said = state.get("terminated", {}).get("finishedAt")
            if said:
                late = e["t"] - datetime.datetime.fromisoformat(said.replace("Z", "+00:00")).timestamp()
                if not -1.5 <= late <= 3:
                    raise Disturbed(f"{self.name}: the end of {e['name']} was heard {late:.1f} s away from its own time")

    def training(self, events):
        """What each Pod did, and which steps of each job were done once and which again."""
        self.runs = {}
        seen = set()
        for e in sorted(events, key=lambda e: (e["pod"], e["seq"])):
            # A batch whose answer was lost is sent again.
            if (e["pod"], e["seq"]) not in seen:
                seen.add((e["pod"], e["seq"]))
                self.runs.setdefault(e["pod"], []).append(e)
        self.of = {}
        for pod, es in self.runs.items():
            if [e["seq"] for e in es] != list(range(len(es))) or es[-1]["event"] not in ("done", "stopped"):
                raise NoResult(f"{self.name}: the report of {pod} is not whole; it ends with {es[-1]['event']}")
            if pod not in self.pods or self.pods[pod]["placed"] is None or self.pods[pod]["end"] is None:
                raise NoResult(f"{self.name}: {pod} trained and was not watched from its placement to its end")
            self.of.setdefault(es[0]["job"], []).append(pod)
        # A Pod stopped before its first line held a GPU too, and left no report to say what it did with it.
        silent = [p for p, v in self.pods.items() if v["ran"] is not None and p not in self.runs]
        if silent:
            raise NoResult(f"{self.name}: {silent} ran and reported nothing")
        self.done, self.again, self.lost_s = {}, {}, {}
        for j in self.jobs:
            pods = self.of.get(j, [])
            pods.sort(key=lambda p: self.runs[p][0]["t"])
            last, count, seconds = {}, 0, 0.0
            for p in pods:
                for e in self.runs[p]:
                    if e["event"] == "step":
                        if e["step"] in last:
                            count, seconds = count + 1, seconds + last[e["step"]]
                        last[e["step"]] = e["dur"]
            want = self.config["owner_steps" if j in self.asked else "steps"]
            if sorted(last) != list(range(1, want + 1)):
                raise NoResult(f"{self.name}: {j} did not do each of its {want} steps")
            self.done[j], self.again[j], self.lost_s[j] = sum(last.values()), count, seconds
        self.reclaimed = [j for j in self.lent if self.jobs[j]["evicted"]]
        if self.arm["policy"] == "never" and self.reclaimed:
            raise NoResult(f"{self.name}: {self.reclaimed} were reclaimed under the baseline that reclaims nothing")
        for j, v in self.jobs.items():
            if not v["admitted"]:
                raise NoResult(f"{self.name}: no admission of {j} was heard")
            # Each run beyond the first needs a reclaim of its own, or steps lost to another cause would be counted as the policy's.
            if len(self.of[j]) != v["evicted"] + 1:
                raise NoResult(f"{self.name}: {j} ran {len(self.of[j])} times and was reclaimed {v['evicted']} times")

    def comparable(self):
        self.at_request = {}
        for j in self.lent:
            self.at_request[j] = max([e["step"] for e in self.runs[self.of[j][0]] if e["event"] == "step" and e["t"] <= self.request], default=0)
        lo = self.config["trigger"]
        # Beyond half an interval the next save would come first, and what is lost would depend on the host's delay.
        if not all(lo <= s < lo + self.config["every"] / 2 for s in self.at_request.values()):
            raise Disturbed(f"{self.name}: the borrowers were at steps {self.at_request} and not between {lo} and {lo + self.config['every'] / 2:.0f} when the owner asked")

    def admission_waits(self):
        return {o: self.jobs[o]["admitted"][0][0] - self.request for o in self.asked}

    def execution_waits(self):
        """To the end of the owner's first step, since a step that has not ended may never have run."""
        return {o: min(e["t"] for e in self.runs[self.of[o][0]] if e["event"] == "step") - self.request for o in self.asked}

    def owner_parts(self):
        """Where an owner's wait went: until it was admitted, had a node, had a container, was ready, and had done a step."""
        o = max(self.execution_waits(), key=self.execution_waits().get)
        p, es = self.pods[self.of[o][0]], self.runs[self.of[o][0]]
        ready = next(e["t"] for e in es if e["event"] == "ready")
        marks = [self.request, self.jobs[o]["admitted"][0][0], p["placed"], p["ran"], ready, self.request + self.execution_waits()[o]]
        return dict(zip(("admitted", "placed", "started", "ready", "first step"), (round(b - a, 1) for a, b in zip(marks, marks[1:]))))

    def reclaim_latency(self):
        """Until the last reclaimed device was free, as (at least, at most), or None when the readings do not say."""
        got = [usage.free_after(self.series, (self.pods[self.of[j][0]]["ns"], self.of[j][0]), self.request) for j in self.reclaimed]
        if not got or None in got:
            return None
        return max(g[0] for g in got) - self.request, max(g[1] for g in got) - self.request

    def unmeasured(self):
        """What the readings of this cell do not say although a prediction asks for it, or None."""
        if self.gpu_time()["used_share"] is None:
            return "the GPU use"
        if self.reclaimed and self.reclaim_latency() is None:
            return "the time until the reclaimed GPUs were free"
        return None

    def gpu_time(self):
        """GPU-seconds of the cell: held, read as busy, not read, spent on steps that lasted, spent on steps done again, and on saving and restoring."""
        out = dict.fromkeys(("allocated", "covered", "busy", "gap", "useful", "again", "saving"), 0.0)
        for name, p in self.pods.items():
            if p["placed"] is None:
                continue
            u = usage.used(self.series, (p["ns"], name), p["placed"], p["end"], p["cards"])
            for k in ("allocated", "covered", "busy", "gap"):
                out[k] += u[k]
            out["saving"] += p["cards"] * sum(e["seconds"] for e in self.runs.get(name, []) if e["event"] in ("save", "restore"))
        cards = {j: self.pods[self.of[j][0]]["cards"] for j in self.jobs}
        out["useful"] = sum(self.done[j] * cards[j] for j in self.jobs)
        out["again"] = sum(self.lost_s[j] * cards[j] for j in self.jobs)
        out["used_share"] = out["busy"] / out["covered"] if out["gap"] <= usage.MAX_MISSING * out["allocated"] else None
        out["useful_share"] = out["useful"] / out["allocated"]
        return out

    def rate(self):
        """Steps a second of the borrowers that ran through, saves included, from the common start to the last step."""
        got = []
        for j in self.lent:
            if len(self.of[j]) == 1:
                es = self.runs[self.of[j][0]]
                steps = [e for e in es if e["event"] == "step"]
                got.append((len(steps) - 1) / (steps[-1]["t"] - steps[0]["t"]))
        return statistics.mean(got)

    def line(self):
        g, r = self.gpu_time(), self.reclaim_latency()
        share = "not measured" if g["used_share"] is None else f"{g['used_share']:.2f}"
        return (f"admitted {max(self.admission_waits().values()):.1f} s, first step {max(self.execution_waits().values()):.1f} s, "
                f"free {'-' if not self.reclaimed else 'not measured' if r is None else f'{r[0]:.1f} to {r[1]:.1f} s'}, "
                f"reclaimed {len(self.reclaimed)}, steps again {sum(self.again.values())}, used {share}, useful {g['useful_share']:.2f}, "
                f"held {g['allocated']:.0f} GPU-s of which {g['gap']:.0f} not read, {g['saving']:.1f} saving and {g['again']:.1f} repeated")


class Study:
    def __init__(self, run):
        self.problems, self.arms, self.shape = [], {}, None
        done = {}
        for d in sorted(glob.glob(os.path.join(run, "cells", "*"))):
            try:
                c = Cell(d)
            except Disturbed as e:
                # Kept and named; the repeat beside it is what counts, and its absence is found below.
                print(f"disturbed: {e}")
                continue
            except NoResult as e:
                self.problems.append(str(e))
                continue
            if (c.head["rep"], c.head["arm"]) in done:
                self.problems.append(f"{c.name} repeats a cell that was already a result")
            done[c.head["rep"], c.head["arm"]] = c
            self.shape = c.head["shape"]
        self.rehearsal = any(c.head["rehearsal"] for c in done.values())
        if len({json.dumps([c.config, c.head["shape"], c.head["rehearsal"]]) for c in done.values()}) > 1:
            self.problems.append("the cells do not share one configuration")
        for rep, arm in cells.cells(self.shape) if self.shape else []:
            if (rep, arm) in done:
                self.arms.setdefault(arm, []).append(done[rep, arm])
            else:
                self.problems.append(f"r{rep}-{arm} is missing")
        self.cells = done

    def middle(self, arm, value):
        got = [value(c) for c in self.arms[arm]]
        return None if None in got else statistics.median(got)

    def predictions(self):
        a, out = self.arms, []
        every = next(iter(self.cells.values())).config["every"]
        single = [n for n in a if not n.endswith("whole")]
        takes, lends = [n for n in single if n.startswith("any")], [n for n in single if n.startswith("never")]

        def add(n, holds, text):
            out.append((n, holds, text))

        def worst(names, value, pick=max):
            got = [value(c) for n in names for c in a[n]]
            return None if None in got else pick(got)

        def admit(c, pick=max):
            return pick(c.admission_waits().values())

        def begin(c):
            return max(c.execution_waits().values())

        slow, soon, late = worst(takes, admit), worst(lends, lambda c: admit(c, min), min), worst(lends, admit)
        add(1, slow <= ADMIT_S and NEVER_ADMIT_S[0] <= soon and late <= NEVER_ADMIT_S[1],
            f"an owner was admitted after at most {slow:.1f} s with reclaim, and after {soon:.1f} to {late:.1f} s without")
        slow = worst(takes, begin)
        apart = statistics.median(begin(c) for n in lends for c in a[n]) - statistics.median(begin(c) for n in takes for c in a[n])
        add(2, slow <= RUN_S and apart >= RUN_SHORTER_S, f"the first step came after at most {slow:.1f} s with reclaim, and the medians are {apart:.1f} s apart")

        def free(c):
            # A device that was never given back is measured as never free, and is not a missing measurement.
            if not c.reclaimed:
                return float("inf")
            r = c.reclaim_latency()
            return r and r[1]

        quick, term = worst(["any-off", "any-interval"], free), worst(["any-term"], free)
        add(3, None if None in (quick, term) else quick <= FREE_S and term <= FREE_TERM_S, f"the devices were free after at most {quick} s, and {term} s with a last save")
        counts = [len(c.reclaimed) for n in takes for c in a[n]]
        each = {n: [c.again[j] for c in a[n] for j in c.reclaimed] for n in takes}
        trigger = next(iter(self.cells.values())).config["trigger"]
        right = all(n == c.per_node for n, c in zip(counts, (c for n in takes for c in a[n])))
        add(4, right and min(each["any-off"], default=0) >= trigger and max(each["any-interval"], default=0) <= every and max(each["any-term"], default=0) == 0,
            f"steps repeated by each reclaimed job: {each}; jobs reclaimed by cell: {counts}")
        slower = 1 - self.middle("never-interval", Cell.rate) / self.middle("never-off", Cell.rate)
        add(5, slower <= OVERHEAD, f"saving every {every} steps cost {slower:.1%} of the throughput")
        useful = {n: self.middle(n, lambda c: c.gpu_time()["useful_share"]) for n in single}
        add(6, useful["any-interval"] - useful["any-off"] >= USEFUL_APART and min(useful, key=useful.get) == "any-off",
            "useful share of the allocated time: " + ", ".join(f"{n} {v:.3f}" for n, v in useful.items()))
        used = {n: self.middle(n, lambda c: c.gpu_time()["used_share"]) for n in single}
        both = (used["any-off"], used["any-interval"])
        add(7, None if None in both else abs(both[0] - both[1]) <= USED_ALIKE,
            "used share of the time that was read: " + ", ".join(f"{n} {'not measured' if v is None else f'{v:.3f}'}" for n, v in used.items()))
        if cells.WHOLE in a:
            begun = [begin(c) for c in a[cells.WHOLE]]
            taken = [[c.again[j] for j in c.reclaimed] for c in a[cells.WHOLE]]
            # Each of them, since one job that lost much would hide three that lost nothing.
            add(8, min(begun) > RUN_S and all(len(t) == c.per_node and min(t) > 0 for t, c in zip(taken, a[cells.WHOLE])),
                f"an owner of a whole node began after {[round(b, 1) for b in begun]} s although its reclaimed jobs repeated {taken} steps")
        return out


def main(run):
    s = Study(run)
    for (rep, arm), c in sorted(s.cells.items()):
        print(f"r{rep} {arm}: {c.line()}")
        print(f"   the owner's wait: {c.owner_parts()}")
    if s.problems:
        for p in s.problems:
            print(f"no result: {p}")
        return 2
    if not s.cells:
        print("no result: there is no cell")
        return 2
    code = 0
    for (rep, arm), c in sorted(s.cells.items()):
        # Asked of every cell, because no prediction reads the use of every arm and a hole in one is still a hole in the study.
        hole = c.unmeasured()
        if hole:
            print(f"not measured: {hole} of r{rep}-{arm}")
            code = 2
    for n, holds, text in s.predictions():
        print(f"prediction {n}: {'NOT MEASURED' if holds is None else 'holds' if holds else 'REFUTED'}: {text}")
        code = max(code, 2 if holds is None else 0 if holds else 1)
    if s.rehearsal:
        # Made-up GPU readings and a shortened job say that the apparatus works and nothing else.
        print("REHEARSAL: none of this is a result")
    # A crash exits with 1 as a refutation does, so the runner looks for this line before it believes a 1.
    print("scored to the end")
    return code


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(__doc__)
    sys.exit(main(sys.argv[1]))
