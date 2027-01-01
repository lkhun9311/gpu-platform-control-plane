"""Tests of the lost log line study's scorer: each builds a whole cell's record and changes one thing in it."""

import bisect
import contextlib
import datetime
import io
import json
import os
import sys
import tempfile
import time
import types
import unittest
import unittest.mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import client  # noqa: E402
import score as s  # noqa: E402
from cells import AFTER_S, BEFORE_S, CELLS, DRAIN_S, FAULT_S, TENANTS  # noqa: E402

# A fifth of the registered rate, so a record is small and the suite quick; no rule reads the rate as a constant.
for _c in CELLS.values():
    _c["rate"] = 4
LOAD_S = BEFORE_S + FAULT_S + AFTER_S
SENT = 3 * 4 * LOAD_S
T0 = 1798000000.0
FAULT, RESTORED, END = T0 + BEFORE_S, T0 + BEFORE_S + FAULT_S, T0 + LOAD_S + DRAIN_S
POD = "gateway-1"


def iso(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f000Z")


def stamp(t):
    """The time as the kubelet puts it in the name of a rotated log file."""
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%Y%m%d-%H%M%S")


class Cell:
    """A record in which every prediction of its cell holds."""

    def __init__(self, name):
        self.name, c = name, CELLS[name]
        self.cell = c
        self.meta = {"cell": name, "prefix": "p", "pod": POD, "begin": T0, "fault": FAULT, "restored": RESTORED, "end": END, "rotated": [stamp(FAULT + 20), stamp(FAULT + 90)] if "rotations" in c else [], "collector_restarts": int(c["fault"] == "collector-kill"), "store_started": RESTORED + 1 if c["fault"] == "store" else T0 - 600}
        self.load, self.ledger, self.stored = {}, {}, []
        stop = FAULT if c["fault"] == "node" else T0 + LOAD_S
        for t in TENANTS:
            for i in range(int(c["rate"] * LOAD_S)):
                at, rid = T0 + i / c["rate"], f"p-{t}-{i}"
                ok = at + 0.02 < stop
                self.load[rid] = {"id": rid, "tenant": t, "sent": at, "ended": at + 0.02 if ok else at + 10, "status": 200 if ok else None, "done": ok, "error": None if ok else "timeout"}
                if not ok:
                    continue
                self.ledger[rid] = {"id": rid, "tenant": t, "status": 200, "ended_at": iso(at + 0.015)}
                for msg in s.WRITES:
                    self.stored.append({"_time": iso(at + 0.01), "_msg": msg, "request_id": rid, "entry_id": "e", "tenant": t, "pod": POD, "namespace": "sys", "service": "gateway", "log_writer": "w"})
        # The gateway numbers its lines as it writes them, whoever sent the request.
        for n, r in enumerate(sorted(self.stored, key=lambda r: r["_time"]), 1):
            r["line_no"] = str(n)
        self.arrive = {}
        self.pulls = [{"pull": FAULT - 0.4, "ok": True}, {"pull": END, "ok": False}] if name == "node" else [{"pull": END, "ok": True}]
        self.missing, self.alerts, self.gaps = 0, [c["alert"]] if c["alert"] else [], []
        if name == "rotate-stopped":
            self.lose(lambda t: FAULT - 2 < t < FAULT + 20)
        self.edit, self.ask = {}, None
        self.unscraped = lambda series, t: False
        self.failures, self.last, self.checked = "0", END + 5, END - 5

    def lose(self, when, tenant=None):
        """Takes the lines of a time away, and lets the numbers, an alert and the report say so."""
        def gone(r):
            return when(s.seconds(r["_time"])) and tenant in (None, r["tenant"])
        times = [s.seconds(r["_time"]) for r in self.stored if gone(r)]
        n = len(times)
        self.stored = [r for r in self.stored if not gone(r)]
        self.missing += n
        self.gaps = [f'{n} lines that gateway Pod "{POD}" wrote between {iso(min(times))} and {iso(max(times))} are not in the log store']
        self.alerts = sorted({*self.alerts, "GatewayLogLinesMissing"})
        return n

    def watch(self):
        """The store answers with what is old enough, and with nothing new while the log path is broken."""
        times = sorted(s.seconds(r["_time"]) for r in {(r["log_writer"], r["line_no"]): r for r in self.stored}.values())

        def answer(t, reach):
            held = bisect.bisect_right(times, reach)
            return {"t": t, "until": t + 0.1, "held": {"team-a": held}, "cutoff": t - s.FRESH_S, "old": {"team-a": min(held, bisect.bisect_left(times, t - s.FRESH_S))}}
        out, t = [], T0
        while t < END:
            broken = self.cell["fault"] in ("store", "collector") and FAULT <= t < RESTORED + 4
            if broken and self.cell["fault"] == "store":
                out.append({"t": t, "error": "502"})
            else:
                out.append(answer(t, (FAULT if broken else t) - 1))
            t += 2
        return out

    def write(self, d):
        alerts = [{"metric": {"alertname": a, **({} if a == "GatewayLogNotChecked" else {"pod": POD})}, "values": [[END, "1"]]} for a in self.alerts]
        # The gateway's own series ends with it, and the check's go on.
        gone = FAULT if self.name == "node" else T0 + LOAD_S if self.name == "healthy" else END
        scraped = {k: [{"metric": {"pod": POD}, "values": [[t, str(self.missing)] for t in range(int(T0) + 15, int(to) + 1, 15) if not self.unscraped(k, t)]}]
                   for k, to in (("written", gone), ("newest", END), ("missing", END), ("silent", END))}
        # One scrape reads the evaluations and their failures, so a missed one is missing of both.
        ran = [[t, str(t - 2)] for t in [*range(int(T0) - 5, int(END) + 1, 15), self.last] if t <= self.last and not self.unscraped("evaluated", t)]
        prometheus = {"instance": "prometheus-1:9090", "rule_group": "rules;gateway.logs"}
        scraped |= {"evaluated": [{"metric": {"__name__": "last", **prometheus}, "values": ran}], "failed": [{"metric": {"__name__": "failures", **prometheus}, "values": [[t, self.failures] for t, _ in ran]}],
                    "checked": [{"metric": {}, "values": [[t, str(min(t - 5, self.checked))] for t, _ in scraped["missing"][0]["values"] if not self.unscraped("checked", t)]}]}
        prom = {"alerts": {"status": "success", "data": {"result": alerts}}, **{k: {"status": "success", "data": {"result": r}} for k, r in scraped.items()}}
        files = {
            "meta.json": self.meta, "samples.json": prom, "report.json": self.report(self.ask or self.asked()),
            "load.jsonl": [r for v in self.load.values() for r in ({k: v[k] for k in ("id", "tenant", "sent")}, {k: x for k, x in v.items() if k != "sent"})],
            "ledger.jsonl": [*self.ledger.values(), *self.pulls], "stored.jsonl": self.stored, "watch.jsonl": self.watch(),
        }
        for name, value in files.items():
            if name in self.edit:
                value = self.edit[name](value)
            with open(os.path.join(d, name), "w", encoding="utf-8") as f:
                if name.endswith(".jsonl"):
                    value = [*value, {"closed": len(value)}]
                    f.writelines(json.dumps(r) + "\n" for r in value)
                else:
                    json.dump(value, f)

    def asked(self):
        """The request with a stored line that ended last before the first loss, as the runner chooses."""
        have = {}
        for r in self.stored:
            have.setdefault(r["request_id"], set()).add(r["_msg"])
        ended = {i: r["ended"] for i, r in self.load.items() if r["done"]}
        before = min((self.load[i]["sent"] for i in ended if len(have.get(i, ())) < 3), default=FAULT)
        return max(((t, i) for i, t in ended.items() if i in have and t < before), default=(0, next(iter(self.load))))[1]

    def report(self, asked):
        """What platformctl says of the request: it shows the lines it found, or says that it found none."""
        at = [r["_time"] for r in self.stored if r["request_id"] == asked]
        return {"id": asked, "exit": 0, "stderr": "", "report": {
            "requestId": asked, "sources": {"logs": {"state": "answered" if at else "empty"}}, "leftOut": self.gaps,
            "timeline": [{"at": t, "source": 'log "gateway"'} for t in at] or None}}

    def score(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d)
            return s.score(d, self.name)


class Holds(unittest.TestCase):
    def test_every_cell_as_predicted(self):
        for name in CELLS:
            with self.subTest(name):
                got = Cell(name).score()
                self.assertEqual(got["refuted"], [])
                for t in got["tenants"].values():
                    self.assertEqual(t["sent"], t["stored"] + t["lost"])

    def test_counts(self):
        c = Cell("collector")
        n = c.lose(lambda t: T0 + 40 < t < T0 + 41, "team-b")
        c.stored += [r for r in c.stored if r["tenant"] == "team-a"][:30]
        got = c.score()
        self.assertEqual(got["tenants"]["team-a"], {"sent": SENT, "stored": SENT, "lost": 0, "twice": 30})
        self.assertEqual(got["tenants"]["team-b"], {"sent": SENT, "stored": SENT - n, "lost": n, "twice": 0})
        self.assertGreater(n, 5)
        self.assertEqual(got["refuted"], [f"{n} lines were lost where none may be"])

    def test_catch_up_is_when_all_that_comes_has_come(self):
        got = Cell("store").score()["catch_up_s"]
        self.assertTrue(4 <= got <= 6, got)

    def test_a_watch_that_stops_after_its_first_match_gives_no_time(self):
        c = Cell("store")
        caught = RESTORED + c.score()["catch_up_s"]
        c.edit["watch.jsonl"] = lambda watch: [w for w in watch if w["t"] <= caught + 2]
        with self.assertRaisesRegex(s.NoResult, "until the end of the cell"):
            c.score()
        c.edit["watch.jsonl"] = lambda watch: [w for w in watch if w["t"] <= END - s.WATCH_GAP_S + 2]
        self.assertAlmostEqual(RESTORED + c.score()["catch_up_s"], caught)

    def test_questions_that_fail_after_the_first_answer_do_not_watch(self):
        c = Cell("store")
        caught = RESTORED + c.score()["catch_up_s"]
        for until in (END + 1, caught + 40):
            with self.subTest(until=until - T0):
                c.edit["watch.jsonl"] = lambda watch, until=until: [{"t": w["t"], "error": "URLError"} if caught + 2 < w["t"] < until else w for w in watch]
                with self.assertRaisesRegex(s.NoResult, "the store was not asked"):
                    c.score()
        # One question that fails is no hole.
        c.edit["watch.jsonl"] = lambda watch: [{"t": w["t"], "error": "URLError"} if caught + 2 < w["t"] < caught + 8 else w for w in watch]
        self.assertAlmostEqual(RESTORED + c.score()["catch_up_s"], caught)

    def test_answers_that_are_far_apart_do_not_watch(self):
        """Each question is asked in time, and the answers leave longer than that open."""
        def apart(since):
            def edit(watch):
                near = [w for w in watch if since - 1 <= w["t"] < since + 21]
                first, second = near[0], near[5]
                self.assertAlmostEqual(second["t"] - first["t"], 10)
                return [{**w, "until": w["t"] + 9} if w is second else w for w in watch if w not in near[1:5] + near[6:10]]
            return edit
        # The last one is asked in the last 15 s, and its answer says nothing of what came after the question.
        for name, since, why in (("store", RESTORED + 30, "often enough after"), ("collector", FAULT + 40, "often enough during")):
            with self.subTest(cell=name):
                c = Cell(name)
                c.edit["watch.jsonl"] = apart(since)
                with self.assertRaisesRegex(s.NoResult, why):
                    c.score()
        # Questions ten seconds apart that are answered at once are often enough.
        for since, end, longest in ((0, 30, 10), (0, 34, 14)):
            self.assertEqual(s.unwatched(since, [{"t": 10, "until": 10}, {"t": 20, "until": 20}], end), longest)
        self.assertEqual(s.unwatched(0, [{"t": 5, "until": 14}, {"t": 20, "until": 29}], 30), 24)
        self.assertEqual(s.unwatched(0, [], 30), 30)

    def test_a_store_that_is_slow_to_start_is_asked_all_the_same(self):
        c = Cell("store")
        c.edit["watch.jsonl"] = lambda watch: [{"t": w["t"], "error": "URLError"} if RESTORED <= w["t"] < RESTORED + 20 else w for w in watch]
        self.assertTrue(20 <= c.score()["catch_up_s"] <= 23)

    def test_new_lines_do_not_stand_for_old_ones(self):
        """The store takes the newest lines first and the backlog ten seconds later; the totals fit long before."""
        c = Cell("store")
        times = [s.seconds(r["_time"]) for r in c.stored]
        late = sum(RESTORED - 7 <= t < RESTORED - 5 for t in times)

        def newest_first(watch):
            for w in watch:
                if RESTORED + 4 <= w["t"] < RESTORED + 14:
                    self.assertGreater(sum(w["t"] - s.FRESH_S < t <= w["t"] for t in times), late)
                    w["held"] = {"team-a": sum(t <= w["t"] for t in times) - late}
                    w["old"] = {"team-a": sum(t < w["cutoff"] for t in times) - late}
            return watch
        c.edit["watch.jsonl"] = newest_first
        got = c.score()["catch_up_s"]
        self.assertTrue(14 <= got <= 16, got)
        # The check's numbers count only when it had an answer after that.
        c.checked = RESTORED + got + s.SETTLE_S - 1
        with unittest.mock.patch.object(s, "CHECKED_S", END - RESTORED), self.assertRaisesRegex(s.NoResult, "after the store caught up"):
            c.score()

    def test_the_number_and_the_time_of_its_check_are_of_one_scrape(self):
        """The last scrape has the time of a new check and no number, so the number before it is as old as its own check."""
        c = Cell("store")

        def apart(prom):
            count, at = prom["missing"]["data"]["result"][0]["values"], prom["checked"]["data"]["result"][0]["values"]
            count.pop()
            at[-2][1] = str(END - s.CHECKED_S - 1)
            return prom
        c.edit["samples.json"] = apart
        with self.assertRaisesRegex(s.NoResult, "no answer near the end"):
            c.score()

    def test_a_store_that_started_again_has_not_kept_its_lines_for_certain(self):
        for name in ("store", "collector", "collector-kill"):
            with self.subTest(cell=name):
                c = Cell(name)
                c.meta["store_started"] = END - 40
                with self.assertRaisesRegex(s.NoResult, "started again"):
                    c.score()

    def test_a_store_that_started_in_the_second_of_an_answer_may_have_started_after_it(self):
        c = Cell("store")
        c.meta["store_started"] = next(w["t"] for w in c.watch() if w["t"] >= RESTORED and "held" in w)
        with self.assertRaisesRegex(s.NoResult, "started again after it had answered"):
            c.score()

    def test_an_answer_that_was_long_on_its_way_counts_from_its_end(self):
        """What it holds can have come until the answer was complete."""
        c = Cell("store")
        first = c.score()["catch_up_s"]
        asked = RESTORED + first - 0.1
        c.edit["watch.jsonl"] = lambda w: [{**x, "until": x["t"] + 9} if abs(x["t"] - asked) < 0.01 else x for x in w if not asked + 0.01 < x["t"] < asked + 9]
        self.assertAlmostEqual(c.score()["catch_up_s"], first + 8.9, places=1)

    def test_lines_that_come_after_a_first_match_move_the_catch_up(self):
        c = Cell("store")

        def late(watch):
            for w in watch:
                if RESTORED + 20 <= w["t"] < RESTORED + 30:
                    w["old"] = {"team-a": w["old"]["team-a"] - 1}
            return watch
        c.edit["watch.jsonl"] = late
        self.assertTrue(30 <= c.score()["catch_up_s"] <= 32.2)

    def test_a_store_that_lost_what_it_held_has_not_caught_up(self):
        c = Cell("store")
        c.edit["watch.jsonl"] = lambda w: [{**x, "held": {"team-a": max(x["held"]["team-a"], x["old"]["team-a"] + 1)}, "old": {"team-a": x["old"]["team-a"] + 1}} if "old" in x and RESTORED + 20 < x["t"] < RESTORED + 40 else x for x in w]
        with self.assertRaisesRegex(s.NoResult, "no longer has"):
            c.score()

    def test_an_unanswered_request_with_a_row_is_proven(self):
        c = Cell("healthy")
        c.load["p-team-a-5"].update(done=False, status=None)
        self.assertEqual(c.score()["tenants"]["team-a"]["sent"], SENT)
        del c.ledger["p-team-a-5"]
        got = c.score()
        self.assertEqual((got["tenants"]["team-a"]["sent"], got["unsettled_requests"]), (SENT - 3, 1))

    def test_the_last_second_of_a_killed_gateway_is_not_expected(self):
        c = Cell("node")
        got = c.score()
        self.assertEqual(got["tenants"]["team-a"]["sent"], 3 * 4 * (BEFORE_S - 1))
        self.assertGreater(got["unsettled_requests"], 6)


class Refuted(unittest.TestCase):
    def refuted(self, c, word):
        got = c.score()["refuted"]
        self.assertTrue(any(word in x for x in got), got)
        return got

    def test_a_loss_where_none_may_be(self):
        for name in ("healthy", "rotate", "store", "collector"):
            c = Cell(name)
            c.lose(lambda t: T0 + 50 < t < T0 + 51)
            self.assertEqual(len(self.refuted(c, "where none may be")), 1)

    def test_the_flood_may_cost_only_the_flooder(self):
        c = Cell("flood")
        c.lose(lambda t: T0 + 50 < t < T0 + 51, "team-b")
        self.assertEqual(c.score()["refuted"], [])
        c = Cell("flood")
        c.lose(lambda t: T0 + 50 < t < T0 + 51, "team-a")
        self.refuted(c, "where none may be")

    def test_no_loss_where_one_must_be(self):
        c = Cell("rotate-stopped")
        whole = Cell("rotate")
        c.stored, c.missing, c.gaps = whole.stored, 0, []
        self.refuted(c, "no line was lost")

    def test_a_kill_may_cost_only_what_was_in_memory(self):
        c = Cell("collector-kill")
        self.assertLessEqual(c.lose(lambda t: FAULT < t < FAULT + 4), 5 * 3 * 2 * 4)
        self.assertEqual(c.score()["refuted"], [])
        c = Cell("collector-kill")
        c.lose(lambda t: FAULT < t < FAULT + 6)
        self.refuted(c, "more than 5 s")

    def test_a_loss_that_nobody_is_told_of(self):
        for what, word in (("alerts", "no alert"), ("gaps", "did not name")):
            c = Cell("collector-kill")
            c.lose(lambda t: FAULT < t < FAULT + 1)
            setattr(c, what, [])
            self.assertEqual(len(self.refuted(c, word)), 1)

    def test_an_alert_about_another_gateway_is_no_word_about_this_one(self):
        c = Cell("collector-kill")
        c.lose(lambda t: FAULT < t < FAULT + 1)
        def other(prom):
            for a in prom["alerts"]["data"]["result"]:
                a["metric"]["pod"] = "gateway-0"
            return prom
        c.edit["samples.json"] = other
        self.refuted(c, "no alert")
        c = Cell("collector-kill")
        c.lose(lambda t: FAULT < t < FAULT + 1)
        c.gaps = [g.replace(POD, "gateway-0") for g in c.gaps]
        self.refuted(c, "did not name")

    def test_an_alert_about_the_store_is_no_word_about_a_loss(self):
        c = Cell("store")
        c.lose(lambda t: T0 + 50 < t < T0 + 51)
        c.alerts = ["GatewayLogNotChecked"]
        self.refuted(c, "no alert")

    def test_an_alert_that_had_to_fire(self):
        for name in ("store", "collector", "node"):
            c = Cell(name)
            c.alerts = ["GatewayLogLinesMissing"] if name == "node" else []
            self.refuted(c, "did not fire")

    def test_a_false_word_in_a_healthy_cell(self):
        for name in ("healthy", "rotate", "flood"):
            c = Cell(name)
            c.alerts = ["GatewayLogSilent"]
            self.assertEqual(len(self.refuted(c, "GatewayLogSilent fired")), 1)
            c = Cell(name)
            c.gaps = [f'gateway Pod "{POD}" has no stored line after {iso(FAULT)} and did not say that it ended, so anything it wrote since is missing']
            self.assertEqual(len(self.refuted(c, "names a gap")), 1)

    def test_the_numbers_must_fit_the_loss(self):
        c = Cell("rotate-stopped")
        c.missing -= 1
        self.refuted(c, "the numbers show")
        c = Cell("rotate-stopped")
        c.missing += 36
        self.assertEqual(c.score()["refuted"], [])
        c.missing += 20
        self.refuted(c, "only")
        # The lines after the last stored one have no number.
        c = Cell("node")
        c.lose(lambda t: FAULT - 3 < t)
        c.missing = 0
        self.assertEqual(c.score()["refuted"], [])


class Pick(unittest.TestCase):
    """Which request the report is asked about."""

    def pick(self, short=(), unseen=(), unproven=(), killed=0, gone=()):
        with tempfile.TemporaryDirectory() as d:
            with open(d + "/load", "w", encoding="utf-8") as f, open(d + "/stored", "w", encoding="utf-8") as g, open(d + "/ledger", "w", encoding="utf-8") as h:
                for i in range(100):
                    f.write(json.dumps({"id": f"r{i}", "sent": T0 + i}) + "\n" + json.dumps({"id": f"r{i}", "ended": T0 + i + 0.5, "done": i not in unseen}) + "\n")
                    for msg in s.WRITES[: 0 if i in gone else 1 if i in short else 3]:
                        g.write(json.dumps({"request_id": f"r{i}", "_msg": msg}) + "\n")
                    if i not in unproven:
                        h.write(json.dumps({"id": f"r{i}", "ended_at": iso(T0 + i + 0.4)}) + "\n")
                h.write(json.dumps({"pull": T0 + 200, "ok": True}) + "\n" + json.dumps({"closed": 101}) + "\n")
                f.write(json.dumps({"closed": 200}) + "\n")
                g.write(json.dumps({"closed": 0}) + "\n")
            return client.pick(types.SimpleNamespace(load=d + "/load", ledger=d + "/ledger", stored=d + "/stored", at=T0 + 30, killed=killed))

    # Mutations that turn this red: ask about the time given although lines were lost later; ask about a request that lost one.
    # The time given is that of the fault in a cell with one, and a loss long after it is outside the minute that a report covers.
    def test_a_loss_is_asked_about_at_its_own_time(self):
        self.assertEqual(self.pick(short=range(80, 90)), "r79")
        self.assertEqual(self.pick(short=range(5)), "r0")

    # Mutation that turns this red: look for the loss among the requests whose end the client saw.
    def test_a_loss_of_a_request_that_only_the_ledger_proves_is_asked_about_too(self):
        self.assertEqual(self.pick(short=[80], unseen=[80]), "r79")

    def test_a_cell_without_a_loss_is_asked_about_at_the_time_given(self):
        self.assertEqual(self.pick(), "r34")

    # Mutation that turns this red: take a request that ended with its node for the first loss.
    def test_a_request_that_ended_with_its_node_is_no_loss_to_ask_about(self):
        self.assertEqual(self.pick(short=[20], killed=T0 + 20.9), "r34")
        self.assertEqual(self.pick(short=[10, 20], killed=T0 + 20.9), "r9")

    # Mutations that turn this red: choose among the requests whose end the client saw; choose among the proven ones alone.
    def test_a_cell_whose_client_saw_no_answer_is_asked_about_too(self):
        everything = range(100)
        self.assertEqual(self.pick(unseen=everything), "r34")
        self.assertEqual(self.pick(unseen=everything, short=[0]), "r0")
        self.assertEqual(self.pick(unseen=everything, unproven=everything), "r34")

    # Mutations that turn this red: take the last one before the loss however old it is; ask about one without a stored line.
    def test_the_request_is_near_the_loss_and_has_a_stored_line(self):
        self.assertEqual(self.pick(short=[90], unseen=range(20, 90), unproven=range(20, 90)), "r90")
        self.assertEqual(self.pick(gone=range(5)), "r5")
        self.assertEqual(self.pick(gone=range(5, 9)), "r4")


class Refuses(unittest.TestCase):
    def no_result(self, c, word):
        with self.assertRaises(s.NoResult) as e:
            c.score()
        self.assertIn(word, str(e.exception))

    def test_a_cut_or_missing_file(self):
        for name in ("load.jsonl", "ledger.jsonl", "stored.jsonl", "watch.jsonl"):
            c = Cell("healthy")
            with tempfile.TemporaryDirectory() as d:
                c.write(d)
                p = os.path.join(d, name)
                with open(p, encoding="utf-8") as f:
                    lines = f.readlines()
                with open(p, "w", encoding="utf-8") as f:
                    f.writelines(lines[:-1])
                with self.assertRaisesRegex(s.NoResult, "cut short"):
                    s.score(d, "healthy")
                with open(p, "w", encoding="utf-8") as f:
                    f.writelines(lines[1:])
                with self.assertRaisesRegex(s.NoResult, "cut short"):
                    s.score(d, "healthy")
                os.remove(p)
                with self.assertRaises(s.NoResult):
                    s.score(d, "healthy")

    def test_the_record_of_another_cell(self):
        c = Cell("healthy")
        c.meta["cell"] = "flood"
        self.no_result(c, "record is of flood")

    def test_the_load(self):
        c = Cell("healthy")
        c.load["p-team-a-3"].update(status=429, done=False)
        self.no_result(c, "were refused")
        c = Cell("healthy")
        for i in range(LOAD_S // 4):
            del c.load[f"p-team-a-{i}"]
        self.no_result(c, "team-a sent")
        c = Cell("healthy")
        c.edit["load.jsonl"] = lambda rows: rows[:-1]
        self.no_result(c, "no end in the client's record")

    def test_the_two_records_must_agree(self):
        c = Cell("healthy")
        del c.ledger["p-team-a-3"]
        self.no_result(c, "no row of 1 answered")
        c = Cell("healthy")
        c.ledger["x"] = {"id": "p-team-c-1", "tenant": "team-c"}
        self.no_result(c, "did not send")
        c = Cell("healthy")
        for i in range(40):
            c.load[f"p-team-a-{i}"].update(done=False, status=None)
            del c.ledger[f"p-team-a-{i}"]
        self.no_result(c, "no answer and no row")

    def test_what_the_store_holds(self):
        c = Cell("healthy")
        c.stored[0]["request_id"] = "p-team-c-9"
        self.no_result(c, "did not send")
        for k in ("line_no", "log_writer", "service"):
            c = Cell("healthy")
            c.stored[0][k] = ""
            self.no_result(c, "no number or is not the gateway's")

    def test_a_lost_node_is_judged_only_on_a_ledger_that_was_read_to_the_end(self):
        c = Cell("node")
        c.pulls = [{"pull": FAULT - 6, "ok": True}, {"pull": FAULT - 1, "ok": False}]
        self.no_result(c, "not read until its node was lost")
        c = Cell("node")
        c.pulls = []
        self.no_result(c, "not read until its node was lost")
        early = [i for i, r in Cell("node").load.items() if r["ended"] < FAULT - 5]
        c = Cell("node")
        del c.ledger[early[0]]
        self.no_result(c, "no row of 1 answered requests")
        # What was answered after the last reading cannot be asked for.
        c = Cell("node")
        for i in [i for i, r in c.load.items() if FAULT - 1 < r["ended"] < FAULT]:
            del c.ledger[i]
        c.score()
        c = Cell("node")
        for i in early[:20]:
            del c.ledger[i]
            c.load[i] |= {"done": False, "status": None, "error": "timeout"}
        self.no_result(c, f"22 of {2 * 4 * BEFORE_S + 2} requests")

    # Mutation that turns this red: ask whether the check covers the end that the client saw of a request the ledger ended later.
    def test_the_check_must_cover_the_end_that_the_ledger_gives(self):
        c = Cell("healthy")
        i = max((r["ended"], i) for i, r in c.load.items())[1]
        c.load[i] |= {"done": False, "status": None, "error": "timeout"}
        c.score()
        c.ledger[i]["ended_at"] = iso(c.checked - s.SETTLE_S + 1)
        self.no_result(c, "after the last lines had settled")

    # Mutation that turns this red: round the catch-up before it is compared.
    def test_the_catch_up_is_compared_as_it_was_seen(self):
        c = Cell("store")
        c.edit["watch.jsonl"] = lambda watch: [w | {"until": w["t"] + 0.14} if "until" in w else w for w in watch]
        with tempfile.TemporaryDirectory() as d:
            c.write(d)
            lines, watch = s.rows(d + "/stored.jsonl"), s.ended(s.rows(d + "/watch.jsonl"))
        got = s.catch_up(c.meta, lines, watch)
        self.assertAlmostEqual(got * 100 % 10, 4, places=3)
        self.assertEqual(c.score()["catch_up_s"], round(got, 1))

    # Mutation that turns this red: judge a request that only the ledger proves by the time its client gave up.
    def test_a_request_that_the_ledger_ended_before_the_kill_is_judged_whenever_its_client_gave_up(self):
        def with_loss(ended_at):
            c = Cell("node")
            i = max((r["ended"], i) for i, r in c.load.items() if r["done"] and r["ended"] < FAULT - 5)[1]
            c.load[i] |= {"done": False, "status": None, "error": "timeout", "ended": FAULT + 5}
            c.ledger[i]["ended_at"] = ended_at
            c.stored = [r for r in c.stored if r["request_id"] != i]
            c.gaps = c.gaps or [f'gateway Pod "{POD}" has no stored line after {iso(FAULT)} and did not say that it ended, so anything it wrote since is missing']
            return sum(t["lost"] for t in c.score()["tenants"].values())
        self.assertEqual(with_loss(iso(FAULT - 5)) - with_loss(iso(FAULT - 0.5)), 3)
        c = Cell("node")
        i = next(i for i, r in c.load.items() if r["ended"] < FAULT - 5)
        c.load[i]["done"] = False
        del c.ledger[i]["ended_at"]
        self.no_result(c, "is no time")

    def test_a_gateway_that_was_not_scraped_all_the_time_is_not_taken_for_a_quiet_one(self):
        for name in ("store", "healthy", "node", "rotate", "flood"):
            for series in ("written", "newest", "missing", "silent", "checked"):
                for lo, hi in ((0, 95), (100, 140), (END - T0 - 40, END - T0 + 1), (16, END - T0 + 1)):
                    if series == "written" and (name == "node" or name == "healthy" and lo > LOAD_S):
                        continue
                    with self.subTest(cell=name, series=series, hole=lo):
                        c = Cell(name)
                        c.unscraped = lambda s_, t, series=series, lo=lo, hi=hi: s_ == series and lo <= t - T0 <= hi
                        self.no_result(c, f"did not read '{series}'")
        # Rules that were not evaluated fire nothing, whatever was scraped.
        for name in CELLS:
            for lo, hi in ((0, 60), (100, 160), (END - T0 - 40, END - T0 + 1)):
                with self.subTest(cell=name, hole=lo):
                    c = Cell(name)
                    c.unscraped = lambda s_, t, lo=lo, hi=hi: s_ == "evaluated" and lo <= t - T0 <= hi
                    self.no_result(c, "did not evaluate")
        c = Cell("healthy")
        c.failures = "1"
        self.no_result(c, "evaluation of the log alerts failed")
        c = Cell("healthy")
        c.last = END - 1
        self.no_result(c, "was not recorded")
        # The node is lost soon after the first minute, and a scrape from before that minute's end does not reach into it.
        c = Cell("node")
        c.unscraped = lambda s_, t: s_ == "written" and t - T0 > 59
        c.edit["samples.json"] = lambda p: p["written"]["data"]["result"][0]["values"].append([T0 + 59.5, "0"]) or p
        self.no_result(c, "did not read 'written'")
        for name in CELLS:
            c = Cell(name)
            c.checked = END - 61
            self.no_result(c, "no answer near the end")
        # One failed scrape is no hole, and neither is the first one after the minute in which the Pod is found.
        for missed in ([120], [15, 45, 60], [15, 30, 45, 60]):
            with self.subTest(missed=missed):
                c = Cell("store")
                c.unscraped = lambda s_, t, missed=missed: t - T0 in missed
                self.assertEqual(c.score()["refuted"], [])

    def test_the_check_must_cover_the_last_line_that_is_wanted(self):
        c = Cell("store")
        c.load["p-team-a-3"]["ended"] = END - 60
        self.no_result(c, "after the last lines had settled")

    def test_every_request_after_the_kill_is_counted_as_unsettled(self):
        c = Cell("node")
        got = c.score()
        self.assertGreater(got["unsettled_requests"], sum(r["sent"] > FAULT for r in c.load.values()) - 1)

    # The scorer trusts the ledger up to this time, and a page that took long shows it as it was before.
    def test_a_ledger_page_is_as_old_as_its_question(self):
        asked = []

        def slow(request, timeout):
            asked.append(time.time())
            time.sleep(0.05)
            return io.BytesIO(json.dumps({"ledgerId": "", "records": [], "maxSeq": 0}).encode())
        with tempfile.TemporaryDirectory() as d:
            open(d + "/stop", "w").close()
            with unittest.mock.patch.object(client, "open", lambda *a, **k: io.StringIO("token"), create=True), unittest.mock.patch.object(client.urllib.request, "urlopen", slow), \
                    unittest.mock.patch.object(client, "Out", lambda path: self.Kept()):
                client.ledger(types.SimpleNamespace(out="", stop=d + "/stop", namespace="n"))
        self.assertLessEqual(self.Kept.rows[0]["pull"], asked[0])

    class Kept:
        rows = []

        def write(self, rec):
            self.rows.append(rec)

        def close(self):
            pass

    def test_a_failed_question_says_when_it_ended(self):
        with tempfile.TemporaryDirectory() as d:
            def refuse(query, timeout):
                open(d + "/stop", "w").close()
                time.sleep(0.05)
                raise OSError("refused")
            with unittest.mock.patch.object(client, "store", refuse):
                client.watch(types.SimpleNamespace(out=d + "/watch", stop=d + "/stop", cell="p", flood=False))
            [look] = s.rows(d + "/watch")
        self.assertIn("refused", look["error"])
        self.assertGreaterEqual(look["until"], look["t"] + 0.05)

    def test_a_fault_that_did_not_happen(self):
        def answers(watch):
            return [{"t": w["t"], "until": w["t"] + 0.1, "held": {"team-a": i}, "cutoff": w["t"] - s.FRESH_S, "old": {"team-a": i}} for i, w in enumerate(watch)]
        for name, word in (("store", "answered while"), ("collector", "lines arrived")):
            c = Cell(name)
            c.edit["watch.jsonl"] = answers
            self.no_result(c, word)
            # Each hole is longer than the store may go unasked, at either end of the fault and within it.
            for lo, hi in ((0, 40), (60, 90), (150, 181), (0, 181)):
                c = Cell(name)
                c.edit["watch.jsonl"] = lambda w, lo=lo, hi=hi: [x for x in w if not FAULT + lo <= x["t"] <= FAULT + hi]
                self.no_result(c, "not asked often enough during the fault")
            c = Cell(name)
            c.meta["fault"] += 30
            self.no_result(c, "lasted 150 s")
        c = Cell("collector")
        c.edit["watch.jsonl"] = lambda w: [{"t": x["t"], "error": "timeout"} if FAULT + 60 <= x["t"] <= FAULT + 90 else x for x in w]
        self.no_result(c, "not asked often enough during the fault")
        # An answer in the first seconds of the fault counts like one in the middle.
        c = Cell("store")
        first = min(w["t"] for w in c.watch() if w["t"] >= FAULT)
        c.edit["watch.jsonl"] = lambda w: [{"t": x["t"], "until": x["t"] + 0.1, "cutoff": x["t"] - s.FRESH_S, "held": {"team-a": 1}, "old": {"team-a": 1}} if x["t"] == first else x for x in w]
        self.no_result(c, "answered while")
        # A failed question leaves as much open as an answer that took as long, and the next question ends one that names no end.
        for end in ({"until": 9}, {}):
            def slow(watch, end=end):
                down = [x for x in watch if FAULT <= x["t"] <= RESTORED]
                kept = [x | {k: x["t"] + v for k, v in end.items()} for x in down[::5]]
                return sorted([*kept, *(x for x in watch if x["t"] < FAULT or x["t"] >= max(RESTORED + 0.001, kept[-1].get("until", 0)))], key=lambda x: x["t"])
            c = Cell("store")
            c.edit["watch.jsonl"] = slow
            self.no_result(c, "not asked often enough during the fault")
        c = Cell("collector-kill")
        c.meta["collector_restarts"] = 0
        self.no_result(c, "was not killed")
        c = Cell("node")
        c.stored[-1]["_time"] = iso(FAULT + 5)
        self.no_result(c, "went on after")
        for name in ("rotate", "rotate-stopped"):
            c = Cell(name)
            c.meta["rotated"] = [stamp(FAULT + 20)]
            self.no_result(c, "was rotated 1 times")
        # Before the collector goes and after it is back, a rotation costs nothing.
        for t in (FAULT - 5, FAULT - 0.5, RESTORED, RESTORED + 5):
            c = Cell("rotate-stopped")
            c.meta["rotated"] = [stamp(FAULT + 20), stamp(t)]
            self.no_result(c, "was rotated 1 times")
        c = Cell("rotate")
        c.meta["rotated"] = [stamp(T0 + 5), stamp(T0 + LOAD_S - 5)]
        self.assertEqual(c.score()["rotations"], 2)
        c.meta["rotated"][1] = stamp(T0 + LOAD_S + 10)
        self.no_result(c, "was rotated 1 times")

    def test_a_question_that_was_answered_after_the_restoration_is_not_one_of_the_fault(self):
        for name in ("store", "collector"):
            c = Cell(name)
            asked = {"t": RESTORED - 1, "until": RESTORED + 3, "held": {"team-a": 1}, "cutoff": RESTORED - 1 - s.FRESH_S, "old": {"team-a": 1}}
            c.edit["watch.jsonl"] = lambda w, asked=asked: sorted([*(x for x in w if not asked["t"] - 0.1 < x["t"] < asked["until"]), asked], key=lambda x: x["t"])
            # It raises when the fault is judged not to have happened.
            c.score()
            asked["until"] = RESTORED - 0.5
            self.no_result(c, "meant to be")

    def test_the_catch_up(self):
        c = Cell("store")
        c.edit["watch.jsonl"] = lambda w: [x for x in w if x["t"] < RESTORED or x["t"] > RESTORED + 20]
        self.no_result(c, "not asked often enough")
        c = Cell("store")
        c.edit["watch.jsonl"] = lambda w: [{**x, "held": {"team-a": 5}, "old": {"team-a": 5}} if x["t"] > RESTORED and "held" in x else x for x in w]
        self.no_result(c, "never caught up")
        # A record from before the watch counted old lines apart cannot say it.
        c = Cell("store")
        c.edit["watch.jsonl"] = lambda w: [{k: v for k, v in x.items() if k != "old"} for x in w]
        self.no_result(c, "did not count the old lines apart")
        c.edit["watch.jsonl"] = lambda w: [{k: v for k, v in x.items() if k not in ("cutoff", "old")} for x in w]
        self.no_result(c, "did not count the old lines apart")
        c = Cell("store")

    # Mutations that turn this red: hold the age only to one side, only where the catch-up is read, or to the whole second.
    def test_an_answer_that_counted_by_another_age(self):
        for name in ("store", "healthy", "node"):
            for off in (s.FRESH_S, 0.002, -0.002, -60):
                with self.subTest(cell=name, off=off):
                    c = Cell(name)
                    c.edit["watch.jsonl"] = lambda w, off=off: [{**x, "cutoff": x["cutoff"] + off} if "held" in x else x for x in w]
                    self.no_result(c, "did not count the old lines apart")
        c = Cell("healthy")
        c.edit["watch.jsonl"] = lambda w: [{**x, "t": x["t"] + 0.0004, "cutoff": round(x["t"] + 0.0004 - s.FRESH_S, 3)} if "held" in x else x for x in w]
        c.score()

    # Mutations that turn this red: let a question end after the next one began.
    def test_two_questions_at_once(self):
        for name in ("healthy", "collector"):
            for end, good in ((lambda a, b: b["t"] + 0.001, False), (lambda a, b: b["t"], True)):
                c = Cell(name)
                c.edit["watch.jsonl"] = lambda w, end=end: [*w[:5], {**w[5], "until": end(w[5], w[6])}, *w[6:]]
                if good:
                    c.score()
                else:
                    self.no_result(c, "ended after the next one began")

    def test_silence_that_nobody_evaluated(self):
        for name in ("written", "newest", "missing", "silent"):
            c = Cell("healthy")
            def drop(prom, name=name):
                prom[name]["data"]["result"] = []
                return prom
            c.edit["samples.json"] = drop
            self.no_result(c, "its silence says nothing")
        c = Cell("healthy")
        c.edit["samples.json"] = lambda p: {**p, "alerts": {"status": "error"}}
        self.no_result(c, "did not answer about alerts")

    # Mutations that turn this red: take any gap of the Pod for the loss; judge a report whatever it was asked about.
    def test_a_report_must_name_the_loss_itself(self):
        def cell(gap="", asked=None):
            c = Cell("rotate")
            c.lose(lambda t: FAULT + 100 < t < FAULT + 101)
            c.gaps = [gap] if gap else c.gaps
            c.ask = asked
            return c

        def of(t, u):
            return f'9 lines that gateway Pod "{POD}" wrote between {iso(t)} and {iso(u)} are not in the log store'
        named = "the report did not name them"
        self.assertNotIn(named, " ".join(cell().score()["refuted"]))
        for gap in (of(FAULT + 90, FAULT + 98), of(FAULT + 103, FAULT + 110), f'gateway Pod "{POD}" has no stored line after {iso(FAULT + 110)} and did not say that it ended, so anything it wrote since is missing'):
            self.assertIn(named, " ".join(cell(gap).score()["refuted"]))
        # A gap that holds the loss names it, whatever the report was asked about.
        c = cell()
        early = next(i for i, r in c.load.items() if r["done"] and r["sent"] < FAULT + 30)
        self.assertNotIn(named, " ".join(cell(asked=early).score()["refuted"]))
        self.no_result(cell(of(FAULT, FAULT + 5), early), "which it does not cover")
        gone = next(i for i, r in c.load.items() if FAULT + 100.2 < r["sent"] < FAULT + 100.8)
        self.no_result(cell(of(FAULT, FAULT + 5), gone), "without a stored line")
        self.assertNotIn(named, " ".join(cell(asked=gone).score()["refuted"]))

    # Mutations that turn this red: read a time with milliseconds as a whole second, or one without them as a millisecond.
    def test_two_gaps_within_one_second(self):
        t = float(int(FAULT)) + 0.3
        def gap(a, b, cut):
            return f'2 lines that gateway Pod "{POD}" wrote between {cut(a)} and {cut(b)} are not in the log store'
        def second(x):
            return iso(x)[:19] + "Z"
        def names(text, since, until):
            g = s.gap(text)
            return g.since <= until and since < g.until
        # The lost request ended before this gap began.
        later = (t + 0.2, t + 0.4)
        self.assertFalse(names(gap(*later, iso), t, t + 0.02))
        # Nor does one that had ended before the request began.
        self.assertFalse(names(gap(t - 0.2, t - 0.1, iso), t, t + 0.02))
        self.assertTrue(names(gap(t - 0.01, t + 0.05, iso), t, t + 0.02))
        # A record from before the milliseconds ends somewhere in the second that it names.
        self.assertTrue(names(gap(t - 5, t, second), t + 0.1, t + 0.12))
        # So it is not the gap of the loss for certain, also where it counts as many lines as the dump lacks there.
        c = Cell("rotate")
        n = c.lose(lambda t: FAULT + 100.3 < t < FAULT + 101.3)
        c.gaps = [f'{n} lines that gateway Pod "{POD}" wrote between {second(FAULT + 100)} and {second(FAULT + 101)} are not in the log store']
        self.no_result(c, "too short to tell")

    # Mutations that turn this red: take a time that was cut as exact; call every time a cut one.
    def test_a_gap_that_only_the_cut_off_part_places_at_the_loss(self):
        def cut(digits):
            return s.gap(f'2 lines that gateway Pod "{POD}" wrote between {iso(FAULT)[:20 + digits]}Z and {iso(FAULT + 1)[:20 + digits]}Z are not in the log store')
        g, exact = cut(3), cut(9)
        self.assertEqual((g.step, exact.step), (0.001, 0.000001))
        first, last = FAULT, FAULT + 1
        for since, until, sure in (
            (first - 1, first + 0.0002, False), (first - 1, first + 0.0012, True),
            (last + 0.0002, last + 1, False), (last - 0.0002, last + 1, True),
        ):
            args = POD, {"r": {"sent": since}}, {"r": until}, []
            if sure:
                self.assertEqual(s.of_the_loss(s.Report(None, None, (g,)), *args), [g])
            else:
                with self.assertRaisesRegex(s.NoResult, "too short to tell"):
                    s.of_the_loss(s.Report(None, None, (g,)), *args)
        # A whole time tells what a cut one leaves open.
        self.assertEqual(s.of_the_loss(s.Report(None, None, (exact,)), POD, {"r": {"sent": first - 1}}, {"r": first + 0.0002}, []), [exact])
        self.assertFalse(exact.since <= last + 1 and last + 0.0002 < exact.until)

    # Mutations that turn this red: read a part of an answer only where the cell needs it.
    def test_an_answer_that_lost_a_part(self):
        for name in ("healthy", "flood", "node", "collector"):
            for part in ("old", "cutoff", "until"):
                c = Cell(name)
                c.edit["watch.jsonl"] = lambda w, part=part: [{k: v for k, v in x.items() if k != part} if "held" in x else x for x in w]
                self.no_result(c, "did not count the old lines apart")

    # Mutations that turn this red: read the values of an answer only where the cell compares them.
    def test_an_answer_without_values(self):
        for name in ("healthy", "flood", "node", "collector"):
            for part, value, why in (("old", None, "no usable count"), ("held", {"team-a": float("nan")}, "no usable count"), ("cutoff", None, "no usable time"), ("cutoff", END * 2, "no usable time"),
                                     ("t", True, "no usable time"), ("until", 1.0, "no usable time"), ("until", float("inf"), "no usable time")):
                with self.subTest(cell=name, part=part, value=value):
                    c = Cell(name)
                    c.edit["watch.jsonl"] = lambda w, part=part, value=value: [{**x, part: value} if "held" in x else x for x in w]
                    self.no_result(c, why)
        for name in ("healthy", "collector"):
            for old in (lambda w: {"team-a": w["held"]["team-a"] + 1}, lambda w: {}, lambda w: {**w["old"], "team-c": 0}):
                c = Cell(name)
                c.edit["watch.jsonl"] = lambda w, old=old: [{**x, "old": old(x)} if "held" in x else x for x in w]
                self.no_result(c, "more old lines than lines")
        c = Cell("healthy")
        c.edit["watch.jsonl"] = lambda w: [*w[:5], w[6], w[5], *w[7:]]
        self.no_result(c, "not in order")

    # Mutations that turn this red: take a record without an answer for a store that is down.
    def test_a_question_without_an_answer_or_an_error(self):
        for change in (
            lambda w: {k: v for k, v in w.items() if k not in ("held", "error")},
            lambda w: {**w, "held": {"team-a": 1}, "error": "URLError"},
            lambda w: {**w, "cutoff": w["t"]} if "error" in w else w,
            lambda w: {**w, "old": {"team-a": 1}} if "error" in w else w,
            # A failure that names nothing could be an answer whose text was lost.
            lambda w: {**w, "error": None} if "error" in w else w,
            lambda w: {**w, "error": " "} if "error" in w else w,
        ):
            c = Cell("store")
            c.edit["watch.jsonl"] = lambda watch, change=change: [change(w) if FAULT <= w["t"] < RESTORED else w for w in watch]
            self.no_result(c, "neither an answer nor an error")

    # Mutations that turn this red: take what the client saw for the time the report looked at.
    def test_a_report_looks_around_the_stored_lines_of_its_request(self):
        c = Cell("rotate")
        c.lose(lambda t: FAULT + 100 < t < FAULT + 101)
        c.gaps = [f'9 lines that gateway Pod "{POD}" wrote between {iso(FAULT)} and {iso(FAULT + 5)} are not in the log store']
        early = next(i for i, r in c.load.items() if r["done"] and r["sent"] >= FAULT + 30)
        # Its lines are from its beginning, 70 s before the loss, and its client had the answer 20 s before it.
        c.load[early]["ended"] = FAULT + 80
        c.ask = early
        self.no_result(c, "which it does not cover")

    # Mutations that turn this red: take a count that is not there, or that is no number, as it is.
    def test_an_answer_without_a_usable_count(self):
        for old in (None, {"team-a": None}, {"team-a": "7"}, [7]):
            with self.subTest(old=old):
                c = Cell("store")
                def change(watch, old=old):
                    for w in watch:
                        if "old" in w and w["t"] > RESTORED:
                            w["old"] = old
                    return watch
                c.edit["watch.jsonl"] = change
                self.no_result(c, "no usable count")

    def test_a_report_that_failed(self):
        c = Cell("healthy")
        c.edit["report.json"] = lambda r: {**r, "exit": 1, "report": None}
        self.no_result(c, "the report failed")
        c = Cell("healthy")
        c.gaps = ["whether lines of a gateway were lost could not be read: x"]
        self.no_result(c, "something that is no gap")

    # Mutations that turn this red: accept a report by what it does not say.
    def test_a_report_must_say_that_it_looked(self):
        def said(**change):
            return lambda r: {**r, "report": {**r["report"], **change}}
        for change, word in (
            (said(sources={"logs": {"state": "missing", "reason": "timeout"}}), "could not read the store: timeout"),
            (said(sources={"logs": {"state": "empty"}}), "does not show the lines"),
            (said(timeline=None), "does not show the lines"),
            (said(requestId="p-team-a-0"), "was asked about"),
            (lambda r: {**r, "id": "p-x", "report": {**r["report"], "requestId": "p-x"}}, "was asked about"),
        ):
            with self.subTest(word):
                c = Cell("healthy")
                c.edit["report.json"] = change
                self.no_result(c, word)

    # A sentence that is not one of the four gaps says that the report could not look, however it is worded.
    def test_a_report_that_left_something_out(self):
        for text in ("whether the last lines a gateway wrote after 2026-12-30T12:00:05Z were lost cannot be said yet",
                     "the log store sent its limit of 1000 lines, so it can hold more", "7 more spans of lost gateway lines are not listed",
                     "the log store holds no numbered line of a gateway from that time, so lost lines would not show",
                     f'gateway Pod "{POD}" has no stored line after {iso(FAULT)}',
                     f'the lines that gateway Pod "{POD}" wrote before {iso(FAULT)} are not in the log store, or the store did not say'):
            with self.subTest(text):
                c = Cell("healthy")
                c.gaps = [text]
                self.no_result(c, "something that is no gap")

    # The lines of the last look and the report's own can differ, and the report answers for what it saw itself.
    def test_the_time_a_report_looked_at_is_its_own(self):
        c = Cell("rotate")
        c.lose(lambda t: FAULT + 100 < t < FAULT + 101)
        c.gaps = []
        self.assertIn("lines were lost and the report did not name them", c.score()["refuted"])
        c.edit["report.json"] = lambda r: {**r, "report": {**r["report"], "timeline": [{"at": iso(FAULT + 30), "source": 'log "gateway"'}]}}
        self.no_result(c, "which it does not cover")

    def test_a_report_without_a_time_is_shown_as_one(self):
        c = Cell("rotate")
        c.lose(lambda t: FAULT + 100 < t < FAULT + 101)
        self.assertTrue(c.score()["report_had_a_time"])
        c.ask = next(i for i, r in c.load.items() if FAULT + 100.2 < r["sent"] < FAULT + 100.8)
        self.assertFalse(c.score()["report_had_a_time"])

    def test_an_alert_from_before_the_fault_is_no_word_about_it(self):
        for name in ("store", "collector"):
            c = Cell(name)
            c.edit["samples.json"] = lambda p: (p["alerts"]["data"]["result"][0].update(values=[[FAULT - 5, "1"], [FAULT + 90, "1"]]), p)[1]
            self.no_result(c, "fired before the fault")
        c = Cell("store")
        c.edit["samples.json"] = lambda p: (p["alerts"]["data"]["result"][0].update(values=[]), p)[1]
        self.assertEqual(c.score()["refuted"], ["GatewayLogNotChecked did not fire"])

    def test_the_lines_that_were_read_are_all_that_the_store_counted(self):
        for name in ("healthy", "flood", "node"):
            c = Cell(name)
            c.edit["stored.jsonl"] = lambda lines: lines[:-60]
            self.no_result(c, "which had counted")
            c = Cell(name)
            c.edit["watch.jsonl"] = lambda watch: [w for w in watch if w["t"] < END - s.WATCH_GAP_S - 2]
            self.no_result(c, "for its count until the end of the cell")

    def test_a_flood_is_counted_with_the_lines_that_are_stored_twice(self):
        c = Cell("flood")
        twice = [r for r in c.stored if r["tenant"] == "team-a"][:30]
        c.edit["watch.jsonl"] = lambda watch: [{**w, "held": {"team-a": w["held"]["team-a"] + 30}} for w in watch]
        self.no_result(c, "which had counted")
        c.stored += twice
        self.assertEqual(c.score()["refuted"], [])

    def test_one_store_one_gateway_and_one_prometheus(self):
        for name in ("healthy", "node", "collector"):
            c = Cell(name)
            c.meta["store_started"] = T0
            self.no_result(c, "the store started again during the cell")
        c = Cell("healthy")
        c.stored[5]["pod"] = "gateway-2"
        self.no_result(c, "gateway Pod 'gateway-2'")
        c = Cell("healthy")
        c.stored[5]["log_writer"] = "w2"
        self.no_result(c, "the gateway started again")
        for first in (END + 5, T0 + 32):
            c = Cell("healthy")
            c.edit["samples.json"] = lambda p, first=first: (p["failed"]["data"]["result"][0].update(values=[[first, "0"], [END + 5, "0"]]), p)[1]
            self.no_result(c, "were not read together")
        # The count alone at one scrape is the same sign from the other side.
        c = Cell("healthy")
        c.edit["samples.json"] = lambda p: (p["evaluated"]["data"]["result"][0]["values"].pop(8), p)[1]
        self.no_result(c, "were not read together")
        # Each question asks for whole seconds back from its own end, so one of them can reach a scrape from just before the cell.
        for name in ("evaluated", "failed"):
            c = Cell("healthy")
            c.edit["samples.json"] = lambda p, name=name: (p[name]["data"]["result"][0]["values"].insert(0, [T0 - 0.449, p[name]["data"]["result"][0]["values"][0][1]]), p)[1]
            self.assertEqual(c.score()["refuted"], [])
        # An evaluation 15 s before the first one that is seen would be of a process whose count is gone.
        for seen, lost in ((T0 + 20, True), (T0 + 8, False)):
            c = Cell("healthy")
            c.unscraped = lambda name, t, seen=seen: name == "evaluated" and t < seen
            if lost:
                self.no_result(c, "does not go back to the start")
            else:
                c.score()
        # One from before the cell can be of a process that ended since.
        c = Cell("healthy")
        c.unscraped = lambda name, t: name == "evaluated" and T0 <= t < T0 + 20
        self.no_result(c, "does not go back to the start")
        # The scrape times of two instances can be equal, and then only their labels tell them apart.
        for name, metric in (("failed", {"instance": "prometheus-2:9090"}), ("evaluated", {"rule_group": "other"}), ("failed", None)):
            c = Cell("healthy")
            def other(p, name=name, metric=metric):
                for of in (name,) if metric else ("evaluated", "failed"):
                    p[of]["data"]["result"][0]["metric"] = {**p[of]["data"]["result"][0]["metric"], **metric} if metric else {}
                return p
            c.edit["samples.json"] = other
            self.no_result(c, "not of one Prometheus")
        for name in ("evaluated", "failed"):
            for change in (lambda r: r + r, lambda r: []):
                c = Cell("healthy")
                c.edit["samples.json"] = lambda p, name=name, change=change: (p[name]["data"].update(result=change(p[name]["data"]["result"])), p)[1]
                self.no_result(c, "are not one series")
        c = Cell("healthy")
        c.failures = "NaN"
        self.no_result(c, "failed or was not recorded")

    def test_a_refused_request_that_only_the_ledger_has(self):
        c = Cell("healthy")
        i = next(iter(c.load))
        c.load[i].update(done=False, status=None)
        c.ledger[i]["status"] = 429
        self.no_result(c, "refused by the ledger")


class Study(unittest.TestCase):
    def run_main(self, reps, change=None, cost=(100, 30000)):
        with tempfile.TemporaryDirectory() as d:
            for rep in range(1, reps + 1):
                for name in CELLS:
                    c = Cell(name)
                    if change:
                        change(rep, name, c)
                    os.mkdir(os.path.join(d, f"{rep}-{name}"))
                    c.write(os.path.join(d, f"{rep}-{name}"))
            with open(os.path.join(d, "cost.json"), "w", encoding="utf-8") as f:
                json.dump({"before": {"bytes": 0, "rows": 0}, "after": {"bytes": cost[0] * cost[1], "rows": cost[1]}}, f)
            out = io.StringIO()
            with contextlib.redirect_stdout(out), unittest.mock.patch.object(sys, "argv", ["score.py", d, "--reps", str(reps)]):
                code = s.main()
            return code, out.getvalue()

    def test_a_rehearsal_is_called_one(self):
        code, out = self.run_main(1)
        self.assertEqual((code, out.splitlines()[-1]), (0, "REHEARSAL, no result: HOLDS"))
        self.assertIn('"gib_per_million_requests": 0.279', out)

    def test_a_refutation_comes_before_a_missing_cell(self):
        def change(rep, name, c):
            if name == "healthy":
                c.alerts = ["GatewayLogSilent"]
            if name == "node":
                c.meta["cell"] = "x"
        code, out = self.run_main(1, change)
        self.assertEqual(code, 1)
        self.assertIn("NO RESULT 1-node", out)

    def test_a_record_of_another_shape_is_no_result(self):
        def change(rep, name, c):
            if name == "node":
                del c.meta["end"]
            if name == "healthy":
                c.alerts = ["GatewayLogSilent"]
        code, out = self.run_main(1, change)
        self.assertEqual(code, 1)
        self.assertIn("NO RESULT 1-node: the record has another shape", out)

    def test_every_cell_is_needed(self):
        code, out = self.run_main(1, lambda rep, name, c: c.meta.update(cell="x") if name == "node" else None)
        self.assertEqual((code, out.splitlines()[-1]), (2, "REHEARSAL, no result: NO RESULT"))

    def test_too_few_lines_say_nothing_of_the_cost(self):
        code, out = self.run_main(1, cost=(100, 9000))
        self.assertEqual(code, 2)
        self.assertIn("NO RESULT cost", out)


if __name__ == "__main__":
    unittest.main()
