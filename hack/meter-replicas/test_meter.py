"""Tests of the metered replicas rehearsal: the scorer on evidence made here, and load.sh against a server of its own.

Each cell starts from evidence that passes, and a test changes one thing in it.
"""

import datetime
import hashlib
import http.server
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score  # noqa: E402

T0 = 1_800_000_000
BEGIN, END, TO = T0 + 30, T0 + 50, T0 + 90


def iso(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).isoformat()


class Cell:
    """The evidence of one cell as the runner leaves it, in memory until save() writes it."""

    def __init__(self, name):
        want = score.CELLS[name]
        n = 2 if name in ("scale-down", "after") else 3
        self.name, self.replicas = name, [f"gateway-{i}" for i in range(n)]
        self.where = "kind"
        self.target = "gateway-1" if score.moves(name) else {"kill": "gateway-1", "replace": "gateway-1", "volume-lost": "gateway-2", "scale-down": "gateway-2"}.get(name)
        self.rep = {"cell": name, "from": iso(T0), "to": iso(TO), "prefix": f"p-{name}", "replicas": self.replicas, "workers": 2}
        names = sorted({*self.replicas, *([self.target] if self.target else [])})
        before = [{"name": r, "uid": f"u-{r}", "claim": f"c-{r}", "restarts": 0, "ready": True} for r in names]
        after = [dict(r) for r in before if r["name"] in self.replicas]
        for r in after:
            if r["name"] == self.target and name == "kill":
                r["restarts"] = 1
            if name == "roll" or (r["name"] == self.target and name in ("replace", "volume-lost")) or (r["name"] == self.target and score.moves(name)):
                r["uid"] += "-new"
            if r["name"] == self.target and name == "volume-lost":
                r["claim"] += "-new"
        self.fault = {"begin": BEGIN, "end": END, "before": before, "after": after}
        if self.target:
            self.fault["target"] = self.target
        if want["api_down"]:
            marks = {r: iso(BEGIN - 12) for r in names}
            self.fault |= {"down_at": BEGIN - 11, "up_at": END + 1, "marks_down": marks, "marks_up": dict(marks)}
        self.client, self.ledgers, self.copy = {}, {r: [] for r in names}, []
        for i in range(150):
            start = T0 + 1 + i // 2
            self.client[f"p-{self.name}-{i % 2}-{i}"] = {"rid": f"p-{self.name}-{i % 2}-{i}", "start": start, "end": start + 1, "exit": 0, "status": 200, "done": 1, "input": i, "output": 60}
            self.row(names[i % len(names)], i, start + 1)
        # Requests in flight at the fault, one of which ends with no row.
        if name in ("kill", "volume-lost"):
            self.client[f"p-{name}-0-cut"] = {"rid": f"p-{name}-0-cut", "start": BEGIN, "end": BEGIN + 1, "exit": 1, "status": 200, "done": 0, "input": None, "output": None}
        self.client[f"p-{name}-0-refused"] = {"rid": f"p-{name}-0-refused", "start": BEGIN + 1, "end": BEGIN + 1, "exit": 1, "status": 0, "done": 0, "input": None, "output": None}
        if want["lost"]:
            # Read to BEGIN - 12, so the target's later rows went with the volume.
            self.copy = [r for r in self.copy if r["source"] != self.target or score.when(r["ended_at"]) < BEGIN - 12 or score.when(r["ended_at"]) > END]
            self.ledgers[self.target] = [r for r in self.ledgers[self.target] if score.when(r["endedAt"]) > END]
        if name == "scale-down":
            gone = {r["request_id"] for r in self.copy}
            self.copy = [r for r in self.copy if r["source"] != self.target or score.when(r["ended_at"]) < BEGIN]
            # Nobody could be served by it after it stopped, so those requests were never sent.
            for rid in gone - {r["request_id"] for r in self.copy}:
                del self.client[rid]
            del self.ledgers[self.target]
            self.fault["lowered_at"] = BEGIN - 25
            self.fault["sources_lowered"] = [{"source": self.target, "configured": False, "holdsInvoices": True, "caughtUp": iso(BEGIN - 13)}]
        self.gaps = []
        if want["gap"] == "needed":
            key = {"kill": "file:1", "volume-lost": "replaced:a->b:0", "scale-down": "retired:x"}[name]
            self.gaps = [{"source": self.target, "key": key, "from": iso(BEGIN - (12 if want["lost"] else 1)), "to": iso(END + 1), "records": None}]
        self.first = self.state("OPEN" if self.gaps else "RECONCILED")
        self.last = self.state({"either": "RECONCILED"}.get(want["last"], want["last"]))
        if name == "scale-down":
            self.first["sources"] = [{"source": self.target, "holdsInvoices": True}]
            self.last["sources"] = [{"source": self.target, "holdsInvoices": False}]

    def row(self, replica, i, ended):
        self.ledgers[replica].append({"seq": len(self.ledgers[replica]) + 1, "entryId": f"{self.name}-e{i}", "requestId": f"p-{self.name}-{i % 2}-{i}", "endedAt": iso(ended), "inputTokens": i, "outputTokens": 60})
        self.copy.append({"source": replica, "entry_id": f"{self.name}-e{i}", "request_id": f"p-{self.name}-{i % 2}-{i}", "outcome": "completed", "accuracy": "engine_final",
                          "input_tokens": i, "output_tokens": 60, "ended_at": iso(ended)})

    def state(self, status):
        final = status in ("RECONCILED", "SETTLED")
        invoice = {"status": status, "final": final, "requests": None, "input_tokens": None, "output_tokens": None}
        if final:
            invoice |= {"requests": len(self.copy), "input_tokens": sum(r["input_tokens"] for r in self.copy), "output_tokens": sum(r["output_tokens"] for r in self.copy)}
        lines = [{k: r[k] for k in ("entry_id", "input_tokens", "output_tokens")} for r in self.copy]
        return {"invoice": invoice, "lines": lines, "all-lines": [{**ln, "window_from": iso(T0)} for ln in lines],
                "copy": [dict(r) for r in self.copy], "gaps": [dict(g) for g in self.gaps], "sources": []}

    def save(self, root):
        d = os.path.join(root, "cells", self.name)
        for part in ("first", "last"):
            os.makedirs(os.path.join(d, part))
            for k, v in getattr(self, part).items():
                self.write(d, os.path.join(part, k + ".json"), json.dumps(v))
        self.write(d, "rep.json", json.dumps(self.rep))
        self.write(d, "fault.json", json.dumps(self.fault))
        sent = [{"rid": r["rid"], "sent": r["start"]} for r in self.client.values()]
        self.write(d, "client.jsonl", "".join(json.dumps(r) + "\n" for r in [*sent, *self.client.values(), {"end": TO - 5, "workers": 2}]))
        for r, rows in self.ledgers.items():
            self.write(d, f"ledger-{r}.jsonl", "".join(json.dumps(x) + "\n" for x in rows))
            self.write(d, f"ledger-{r}-file.json", json.dumps({"ledgerId": "L" + r, "maxSeq": max(x["seq"] for x in rows)}))
        return d

    @staticmethod
    def write(d, name, text):
        with open(os.path.join(d, name), "w", encoding="utf-8") as f:
            f.write(text)


class Score(unittest.TestCase):
    def judge(self, cell, after_save=None):
        with tempfile.TemporaryDirectory() as root:
            d = cell.save(root)
            if after_save:
                after_save(d)
            return score.score(root)["cells"][cell.name]

    def fails(self, cell, why):
        v = self.judge(cell)
        self.assertEqual(v["verdict"], "FAIL", v)
        self.assertIn(why, " ".join(v["why"]))

    def no_result(self, cell, why, after_save=None):
        v = self.judge(cell, after_save)
        self.assertEqual(v["verdict"], "NO RESULT", v)
        self.assertIn(why, " ".join(v["why"]))

    def test_every_registered_cell_passes_on_whole_evidence(self):
        with tempfile.TemporaryDirectory() as root:
            for name in score.registered("kind"):
                Cell(name).save(root)
            out = score.score(root)
        self.assertEqual({n: v["why"] for n, v in out["cells"].items()}, {n: [] for n in score.registered("kind")})
        self.assertEqual(out["verdict"], "PASS")
        cut = "cut when the process died, before the gateway could record them"
        self.assertEqual(out["cells"]["kill"]["unaccounted"][cut], 1)
        self.assertGreater(out["cells"]["volume-lost"]["unaccounted"]["recorded on a volume that nobody can read"], 0)

    def test_a_missing_cell_leaves_the_rehearsal_without_a_result(self):
        with tempfile.TemporaryDirectory() as root:
            for name in score.CELLS:
                if name != "after":
                    Cell(name).save(root)
            self.assertEqual(score.score(root)["verdict"], "NO RESULT")
            bad = Cell("after")
            bad.last["invoice"]["final"] = False
            bad.save(root)
            self.assertEqual(score.score(root)["verdict"], "FAIL")
        with tempfile.TemporaryDirectory() as root:
            self.assertEqual(score.score(root)["verdict"], "NO RESULT")

    def test_each_missing_file_is_no_result_and_never_a_zero(self):
        for name in ("steady", "volume-lost"):
            with tempfile.TemporaryDirectory() as root:
                d = Cell(name).save(root)
                files = [os.path.relpath(os.path.join(at, f), d) for at, _, fs in os.walk(d) for f in fs]
            self.assertGreater(len(files), 15)
            for f in files:
                with self.subTest(cell=name, file=f):
                    self.no_result(Cell(name), "cannot be read", lambda d, f=f: os.remove(os.path.join(d, f)))
                    # An answer that was lost leaves an empty file, which is not an empty list.
                    v = self.judge(Cell(name), lambda d, f=f: Cell.write(d, f, ""))
                    self.assertEqual(v["verdict"], "NO RESULT", (f, v))

    def test_a_completed_request_without_a_row_fails_where_nothing_may_be_lost(self):
        for name in ("steady", "kill", "roll", "after"):
            with self.subTest(name):
                c = Cell(name)
                gone = c.last["copy"].pop(3)
                c.last["lines"] = [x for x in c.last["lines"] if x["entry_id"] != gone["entry_id"]]
                self.fails(c, "not billed exactly once")

    def test_a_row_that_a_ledger_still_holds_is_not_excused_as_lost(self):
        # A time after the window does not hide the row either.
        for name, late in (("volume-lost", False), ("volume-lost", True), ("scale-down", False)):
            with self.subTest(name, late=late):
                c = Cell(name)
                row = next(r for r in c.ledgers["gateway-0"] if BEGIN <= score.when(r["endedAt"]) <= END)
                if late:
                    row["endedAt"] = iso(TO + 5)
                c.copy = [r for r in c.copy if r["request_id"] != row["requestId"]]
                for part in (c.first, c.last):
                    part["copy"] = [r for r in part["copy"] if r["request_id"] != row["requestId"]]
                    for k in ("lines", "all-lines"):
                        part[k] = [ln for ln in part[k] if ln["entry_id"] != row["entryId"]]
                got = self.judge(c)
                self.assertEqual((got["verdict"], got["not_billed_once"]), ("FAIL", 1), got["why"])

    def test_a_lost_request_outside_the_gap_fails(self):
        for name in ("volume-lost", "scale-down"):
            with self.subTest(name):
                c = Cell(name)
                gone = next(r for r in c.last["copy"] if r["source"] == "gateway-0" and score.when(r["ended_at"]) < BEGIN - 20)
                c.last["copy"].remove(gone)
                c.last["lines"] = [x for x in c.last["lines"] if x["entry_id"] != gone["entry_id"]]
                self.fails(c, "not billed exactly once")

    def test_a_request_billed_twice_fails(self):
        c = Cell("steady")
        c.last["lines"].append(dict(c.last["lines"][0]))
        self.fails(c, "2 line(s)")
        c = Cell("steady")
        c.last["all-lines"].append(dict(c.last["all-lines"][0]))
        self.fails(c, "2 over all invoices")
        c = Cell("steady")
        c.last["copy"].append({**c.last["copy"][0], "entry_id": "again"})
        c.last["lines"].append({"entry_id": "again"})
        self.fails(c, "2 row(s)")
        c = Cell("steady")
        c.last["all-lines"].append({**c.last["all-lines"][0], "window_from": iso(T0 - 500)})
        self.fails(c, "two invoices")

    def test_tokens_that_differ_from_the_clients_or_the_ledgers_fail(self):
        c = Cell("steady")
        c.client[f"p-{c.name}-0-4"]["output"] = 61
        self.fails(c, "other tokens than its client counted")
        c = Cell("steady")
        c.ledgers["gateway-0"][2]["outputTokens"] = 61
        self.fails(c, "not in the control API's copy as they are")
        # Two requests of one size that swapped their ids keep every count, so only the replica's own row shows it.
        c = Cell("steady")
        x, y = [r for r in c.last["copy"] if r["source"] == "gateway-0"][:2]
        for r in c.ledgers["gateway-0"]:
            if r["entryId"] in (x["entry_id"], y["entry_id"]):
                r["inputTokens"] = 7
        for r in c.last["copy"] + c.last["lines"]:
            if r["entry_id"] in (x["entry_id"], y["entry_id"]):
                r["input_tokens"] = 7
        for rid in (x["request_id"], y["request_id"]):
            c.client[rid]["input"] = 7
        c.last["invoice"]["input_tokens"] = sum(r["input_tokens"] for r in c.last["copy"])
        x["request_id"], y["request_id"] = y["request_id"], x["request_id"]
        self.fails(c, "2 rows of gateway-0's ledger are not in the control API's copy")
        # The entries and the totals stay the same, so only a comparison line by line sees it.
        c = Cell("steady")
        x, y = c.last["lines"][:2]
        x["input_tokens"], y["input_tokens"] = y["input_tokens"], x["input_tokens"]
        self.fails(c, "2 lines are billed for other tokens")
        c = Cell("steady")
        c.last["lines"][0]["output_tokens"] += 1
        self.fails(c, "1 lines are billed for other tokens")
        c = Cell("steady")
        c.last["invoice"]["output_tokens"] += 1
        self.fails(c, "totals")

    def test_a_row_only_one_side_holds_fails(self):
        c = Cell("steady")
        c.ledgers["gateway-0"].append({"seq": 51, "entryId": "unread", "endedAt": iso(T0 + 60), "inputTokens": 1, "outputTokens": 1})
        self.fails(c, "not in the control API's copy as they are")
        c = Cell("kill")
        c.ledgers["gateway-1"].pop(0)
        self.fails(c, "not in its ledger")
        c = Cell("steady")
        c.last["copy"][0]["source"] = "gateway"
        self.fails(c, "which is no replica")

    def test_a_volume_loss_that_no_gap_names_fails(self):
        for name in ("kill", "volume-lost", "scale-down"):
            with self.subTest(name):
                c = Cell(name)
                c.first["gaps"], c.last["gaps"] = [], []
                self.fails(c, "no gap names the span")
        c = Cell("kill")
        c.last["gaps"][0]["from"], c.last["gaps"][0]["to"] = iso(T0 + 1), iso(T0 + 5)
        self.fails(c, "no gap covers the time of the fault")
        c = Cell("volume-lost")
        c.last["gaps"][0]["key"] = "before:x"
        self.fails(c, "no gap says replaced")
        c = Cell("volume-lost")
        c.last["gaps"][0]["to"] = None
        self.fails(c, "a gap has no end")
        c = Cell("kill")
        c.last["gaps"][0]["source"] = "gateway-0"
        self.fails(c, "nothing happened to")

    def test_an_invoice_that_closed_over_a_gap_or_stayed_open_without_one_fails(self):
        c = Cell("volume-lost")
        c.first["invoice"] |= {"status": "RECONCILED", "final": True}
        self.fails(c, "before anyone decided")
        c = Cell("volume-lost")
        c.last["invoice"] |= {"status": "RECONCILED", "final": True}
        self.fails(c, "ended RECONCILED, not OPEN")
        c = Cell("roll")
        c.first["invoice"] |= {"status": "OPEN", "final": False}
        self.fails(c, "although nothing was missing")
        c = Cell("roll")
        c.first["gaps"] = c.last["gaps"] = [{"source": "gateway-0", "key": "k", "from": iso(BEGIN), "to": iso(END)}]
        self.fails(c, "a window in which nothing was lost")

    def test_a_replica_that_closed_in_time_or_not_is_judged_by_its_own_gap(self):
        self.assertEqual(self.judge(Cell("replace"))["verdict"], "PASS")
        c = Cell("replace")
        gap = {"source": "gateway-1", "key": "f:1", "from": iso(BEGIN), "to": iso(END)}
        c.first["gaps"], c.last["gaps"] = [gap], [gap]
        self.fails(c, "was RECONCILED before anyone decided")
        c.first["invoice"] |= {"status": "OPEN", "final": False}
        c.last["invoice"]["status"] = "SETTLED"
        self.assertEqual(self.judge(c)["verdict"], "PASS")

    def test_an_answer_cut_without_a_row_needs_a_gap(self):
        cut = {"rid": "p-x", "start": T0 + 70, "end": T0 + 71, "exit": 1, "status": 200, "done": 0, "input": None, "output": None}
        for name in ("steady", "roll", "kill"):
            with self.subTest(name):
                c = Cell(name)
                c.client[f"p-{c.name}-0-x"] = cut | {"rid": f"p-{c.name}-0-x"}
                self.fails(c, "no gap covers them")

    def test_a_scale_down_is_followed_from_the_lowered_count_to_the_retirement(self):
        c = Cell("scale-down")
        c.fault["sources_lowered"][0]["caughtUp"] = iso(BEGIN - 26)
        self.fails(c, "above the configured count was not read")
        c = Cell("scale-down")
        c.first["sources"][0]["holdsInvoices"] = False
        self.fails(c, "did not hold the invoice")
        c = Cell("scale-down")
        c.last["sources"][0]["holdsInvoices"] = True
        self.fails(c, "still holds")

    def test_a_fault_that_did_not_happen_as_registered_is_no_result(self):
        def after(name, replica, **change):
            c = Cell(name)
            next(r for r in c.fault["after"] if r["name"] == replica).update(change)
            return c

        self.no_result(after("kill", "gateway-1", restarts=0), "not killed in place")
        self.no_result(after("kill", "gateway-0", restarts=1), "the cell is not about it")
        self.no_result(after("replace", "gateway-1", uid="u-gateway-1"), "not a new Pod")
        self.no_result(after("replace", "gateway-1", claim="other"), "not a new Pod")
        self.no_result(after("volume-lost", "gateway-2", claim="c-gateway-2"), "did not lose its volume")
        self.no_result(after("roll", "gateway-0", uid="u-gateway-0"), "not a new Pod")
        # Naming a replica that stayed as the target would otherwise pass with nothing removed.
        c = Cell("scale-down")
        c.fault["target"] = "gateway-1"
        c.fault["before"] = [r for r in c.fault["before"] if r["name"] in c.replicas]
        self.no_result(c, "still there")
        c = Cell("roll")
        c.fault["marks_up"]["gateway-0"] = iso(BEGIN)
        self.no_result(c, "was to be down")
        c = Cell("roll")
        c.fault["up_at"] = END - 1
        self.no_result(c, "not down for the whole fault")
        c = Cell("kill")
        del c.fault["end"]
        self.no_result(c, "did not complete")
        c = Cell("volume-lost")
        whole = json.loads(json.dumps(Cell("steady").last).replace("steady-", "volume-lost-"))
        c.last |= {k: whole[k] for k in ("copy", "lines", "all-lines")}
        self.no_result(c, "shows no loss")

    def test_a_load_that_shows_nothing_is_no_result(self):
        c = Cell("steady")
        c.client = dict(list(c.client.items())[:90])
        self.no_result(c, "only 90 requests completed")
        c = Cell("steady")
        c.fault["end"] = TO - 1
        self.no_result(c, "both sides")
        c = Cell("steady")
        c.ledgers["gateway-2"] = [{"seq": 1, "entryId": "old", "endedAt": iso(T0 - 9), "inputTokens": 1, "outputTokens": 1}]
        self.no_result(c, "did not reach every replica")
        c = Cell("steady")
        c.client[f"p-{c.name}-0-0"]["start"] = T0 - 1
        self.no_result(c, "outside the window")

    def test_a_record_cut_short_is_no_result(self):
        def drop_last(name):
            def change(d):
                with open(os.path.join(d, name), encoding="utf-8") as f:
                    lines = f.readlines()[:-1]
                Cell.write(d, name, "".join(lines))
            return change

        self.no_result(Cell("steady"), "cut short", drop_last("client.jsonl"))
        self.no_result(Cell("steady"), "not whole", drop_last("ledger-gateway-1.jsonl"))
        self.no_result(Cell("steady"), "one ledger file",
                       lambda d: Cell.write(d, "ledger-gateway-1-file.json", json.dumps({"ledgerId": "Lgateway-0", "maxSeq": 50})))
        c = Cell("steady")
        c.last["invoice"] = None
        self.no_result(c, "no invoice")

    def test_a_client_record_that_does_not_add_up_is_no_result(self):
        def edit(change):
            def go(d):
                path = os.path.join(d, "client.jsonl")
                with open(path, encoding="utf-8") as f:
                    rows = [json.loads(line) for line in f]
                Cell.write(d, "client.jsonl", "".join(json.dumps(r) + "\n" for r in change(rows)))
            return go

        # A worker that died in its request leaves the line before it and none after.
        self.no_result(Cell("kill"), "has no end", edit(lambda rows: [r for r in rows if not (r.get("rid") == "p-kill-0-cut" and "exit" in r)]))
        self.no_result(Cell("steady"), "not this cell's own", edit(lambda rows: [rows[0], *rows]))
        self.no_result(Cell("steady"), "lacks a figure", edit(lambda rows: [{k: v for k, v in r.items() if k != "status"} for r in rows]))
        c = Cell("steady")
        c.rep["prefix"] = "other"
        self.no_result(c, "not this cell's own")

    def test_evidence_of_another_cell_or_shape_is_no_result(self):
        c = Cell("steady")
        c.rep["cell"] = "after"
        self.no_result(c, "another cell")
        c = Cell("steady")
        c.last["copy"] = {}
        self.no_result(c, "another shape")
        c = Cell("steady")
        c.last["copy"], c.last["lines"] = [], []
        self.no_result(c, "copy is empty")
        c = Cell("steady")
        c.fault["before"] = []
        self.no_result(c, "before the fault were not recorded")
        c = Cell("steady")
        c.fault["before"].pop()
        self.no_result(c, "before the fault are not the expected")
        c = Cell("scale-down")
        c.fault["after"] = c.fault["before"]
        self.no_result(c, "not the ones the window ended with")
        c = Cell("kill")
        c.fault["target"] = "gateway-9"
        self.no_result(c, "cell is not about it")
        c = Cell("steady")
        c.fault["begin"], c.fault["end"] = T0 + 40.2, T0 + 40.4
        c.client = {k: r for k, r in c.client.items() if r["end"] < T0 + 40 or r["start"] > T0 + 41}
        self.no_result(c, "in flight during the fault")
        c = Cell("steady")
        c.last["copy"][0]["ended_at"] = c.ledgers["gateway-0"][0]["endedAt"] = "2027-01-15T08:00:02"
        self.no_result(c, "has no zone")

    def test_a_line_that_no_row_explains_fails(self):
        c = Cell("steady")
        c.last["lines"].append({"entry_id": "nobody"})
        self.fails(c, "not the copied rows")

    def test_a_cell_has_to_end_in_its_registered_state(self):
        c = Cell("kill")
        c.first["gaps"], c.last["gaps"] = [], []
        for part in (c.first, c.last):
            part["invoice"] = c.state("RECONCILED")["invoice"]
        self.fails(c, "has to end SETTLED")

    def test_the_command_exits_by_the_verdict(self):
        run = [sys.executable, "-I", "-B", os.path.join(HERE, "score.py")]
        with tempfile.TemporaryDirectory() as root:
            self.assertEqual(subprocess.run([*run, root], capture_output=True).returncode, 2)
            for name in score.registered("kind"):
                Cell(name).save(root)
            self.assertEqual(subprocess.run([*run, root], capture_output=True).returncode, 0)
        listed = subprocess.run([*run, "--cells"], capture_output=True, text=True).stdout.split()
        self.assertEqual(listed, ["steady", "kill", "replace", "volume-lost", "roll", "scale-down", "after"])
        listed = subprocess.run([*run, "--cells", "--target", "eks"], capture_output=True, text=True).stdout.split()
        self.assertEqual(listed, list(score.CELLS))
        with open(os.path.join(HERE, "cells.sh"), encoding="utf-8") as f:
            runner = f.read()
        for name in listed:
            self.assertIn(f"fault_{name.replace('-', '_')}() {{", runner)


def on_eks(name):
    """The same cell as its EKS runner leaves it: nodes, volumes, the two clocks and, for a move, the reader's record."""
    c = Cell(name)
    c.where = "eks"
    c.copied_elsewhere = []
    for part in ("before", "after"):
        for r in c.fault[part]:
            r |= {"node": "n1", "volume": "v-" + r["claim"]}
    c.clock = {"open": [-0.2, 0.1], "close": [-0.1, 0.3]}
    c.nodes = {end: [{"name": n, "uid": "u-" + n, "open": True, "ready_since": iso(BEGIN - 900)} for n in ("n1", "n2")] for end in ("open", "close")}
    c.watch = []
    if score.moves(name):
        new = next(r for r in c.fault["after"] if r["name"] == "gateway-1")
        new["node"] = "n2"
        c.fault |= {"closed": "n1", "returned": True}
        pod = {"kind": "pod", "type": "MODIFIED", "name": "gateway-1", "deletion": None, "grace": None}
        volume = {"kind": "attachment", "volume": new["volume"]}
        c.watch = [
            {"seen": BEGIN + 0.4, **pod, "uid": "u-gateway-1", "deletion": iso(BEGIN + 1), "grace": 1},
            {"seen": BEGIN + 6.5, **volume, "type": "DELETED", "node": "n1", "attached": True},
            {"seen": BEGIN + 9.0, **volume, "type": "MODIFIED", "node": "n2", "attached": True},
            {"seen": BEGIN + 18.9, **pod, "uid": "u-gateway-1-new", "created": iso(BEGIN + 2), "scheduled": iso(BEGIN + 3), "started": iso(BEGIN + 15),
             "ready": ["True", iso(BEGIN + 18)]},
        ]
    return c


def save_on_eks(c, root):
    d = c.save(root)
    if c.clock is not None:
        Cell.write(d, "clock.json", json.dumps(c.clock))
    for end, nodes in c.nodes.items():
        Cell.write(d, f"nodes-{end}.json", json.dumps(nodes))
    Cell.write(d, "watch.ndjson", "".join(json.dumps(e) + "\n" for e in c.watch))
    # Every copied row of the tenant: this cell's, and what a test puts beside them.
    rows = [{k: r[k] for k in ("entry_id", "request_id")} for r in c.last["copy"]] + c.copied_elsewhere
    Cell.write(d, "last/all-copy.json", json.dumps(rows))
    seal(d)
    return d


def seal(d):
    sums = []
    for at, _, files in os.walk(d):
        for f in files:
            path = os.path.join(at, f)
            if f != "SHA256SUMS":
                with open(path, "rb") as h:
                    sums.append(f"{hashlib.sha256(h.read()).hexdigest()}  ./{os.path.relpath(path, d)}\n")
    Cell.write(d, "SHA256SUMS", "".join(sums))


class Eks(unittest.TestCase):
    def judge(self, c, after_save=None):
        with tempfile.TemporaryDirectory() as root:
            d = save_on_eks(c, root)
            if after_save:
                after_save(d)
            return score.score(root, "eks")["cells"][c.name]

    def test_files_that_are_not_as_they_were_sealed_are_no_result(self):
        def longer(d):
            with open(os.path.join(d, "client.jsonl"), "a", encoding="utf-8") as f:
                f.write("\n")
        for spoil in (lambda d: os.remove(os.path.join(d, "SHA256SUMS")), lambda d: Cell.write(d, "SHA256SUMS", ""), longer,
                      lambda d: Cell.write(d, "later.txt", ""), lambda d: os.remove(os.path.join(d, "last", "all-copy.json"))):
            got = self.judge(on_eks("steady"), spoil)
            self.assertEqual(got["verdict"], "NO RESULT")
            self.assertIn("seal", got["why"][0])

    def test_a_copy_that_was_not_read_whole_is_no_result(self):
        def empty(d):
            Cell.write(d, "last/all-copy.json", "[]")
            seal(d)
        self.assertEqual(self.judge(on_eks("volume-lost"), empty)["verdict"], "NO RESULT")

    def test_a_request_that_is_copied_under_another_time_was_not_lost(self):
        c = on_eks("volume-lost")
        rows = {r["request_id"] for r in c.last["copy"]}
        rid = next(r for r, x in c.client.items() if x["done"] and r not in rows)
        c.copied_elsewhere = [{"entry_id": "e-late", "request_id": rid}]
        got = self.judge(c)
        self.assertEqual((got["verdict"], got["not_billed_once"]), ("FAIL", 1), got["why"])
        for windows, times in ((1, 0), (2, 1)):
            c.last["all-lines"] = [ln for ln in c.last["all-lines"] if ln["entry_id"] != "e-late"] + [{"entry_id": "e-late", "window_from": iso(T0 - 500 * i)} for i in range(1, windows + 1)]
            got = self.judge(c)
            self.assertEqual((got["verdict"], got["not_billed_once"]), ("FAIL", times), got["why"])

    def test_every_cell_passes_on_whole_evidence_and_a_move_says_how_long_it_took(self):
        for name in score.CELLS:
            with self.subTest(name):
                got = self.judge(on_eks(name))
                self.assertEqual((got["verdict"], got["why"]), ("PASS", []))
        got = self.judge(on_eks("move-2"))
        self.assertEqual(got["times"], {"ready_s": 18, "created_s": 2, "scheduled_s": 3, "started_s": 15, "detached_seen_s": 6.5, "attached_seen_s": 9.0, "reader_delay_s": 0.9})

    @staticmethod
    def stayed_away():
        c = on_eks("move-1")
        c.fault = {"target": "gateway-1", "closed": "n1", "begin": BEGIN, "before": c.fault["before"], "deletion_asked": BEGIN + 1, "returned": False, "waited_s": 600, "last_look": BEGIN + 601, "other_ready": True, "only_volume_held": True}
        return c

    def test_a_replica_that_never_comes_back_fails_only_when_another_node_could_take_it(self):
        c = self.stayed_away()
        before = c.fault["before"]
        # The reader saw the new Pod ready, so it did come back and went away again.
        got = self.judge(c)
        self.assertEqual(got["verdict"], "NO RESULT")
        self.assertIn("saw the new Pod ready", got["why"][0])
        c.watch = c.watch[:1]
        got = self.judge(c)
        self.assertEqual((got["verdict"], got["came_back"]), ("FAIL", False))
        self.assertIn("within 600 s", got["why"][0])
        for unready in (False, None):
            c.fault["other_ready"] = unready
            self.assertEqual(self.judge(c)["verdict"], "NO RESULT")
        c.fault["other_ready"] = True
        for change in ({"only_volume_held": False}, {"only_volume_held": None}, {"waited_s": 599}, {"waited_s": None}, {"last_look": None}, {"last_look": BEGIN + 500}, {"begin": None}, {"deletion_asked": None}, {"deletion_asked": BEGIN - 1}):
            was = dict(c.fault)
            c.fault |= change
            got = self.judge(c)
            self.assertEqual(got["verdict"], "NO RESULT", change)
            self.assertNotIn("came_back", got)
            c.fault = was
        # A replica that was never read, or was read on another node, was not shown to have been sent away from this one.
        for state in (None, [r for r in before if r["name"] != "gateway-1"], [r | {"node": "n2"} for r in before]):
            c.fault["before"] = state
            got = self.judge(c)
            self.assertEqual(got["verdict"], "NO RESULT")
            self.assertNotIn("came_back", got)
        c.fault["before"] = before
        for clock in (None, {"open": [0, 0.1]}, {"open": [-0.1, 1.2], "close": [0, 0]}):
            c.clock = clock
            got = self.judge(c)
            self.assertEqual(got["verdict"], "NO RESULT")
            self.assertNotIn("came_back", got)
        c.clock = {"open": [0, 0.1], "close": [0, 0.1]}
        # What the runner leaves when it could not read the cluster at the deadline.
        for k in ("returned", "waited_s", "other_ready"):
            del c.fault[k]
        got = self.judge(c)
        self.assertEqual(got["verdict"], "NO RESULT")
        self.assertNotIn("came_back", got)

    def test_a_replica_that_did_not_move_or_came_with_another_volume_is_no_result(self):
        for change, want in (({"node": "n1"}, "did not leave the node"), ({"volume": "other"}, "not a new Pod on its old volume"),
                             ({"node": None}, "not recorded")):
            with self.subTest(want):
                c = on_eks("move-1")
                next(r for r in c.fault["after"] if r["name"] == "gateway-1").update(change)
                got = self.judge(c)
                self.assertEqual(got["verdict"], "NO RESULT")
                self.assertIn(want, got["why"][0])

    def test_a_node_that_came_or_went_leaves_the_cell_without_a_result(self):
        def replaced(n):
            n["close"][1] |= {"name": "n3", "uid": "u-n3"}
        def same_name(n):
            n["close"][1]["uid"] = "u-again"
        def flapped(n):
            n["close"][1]["ready_since"] = iso(BEGIN + 5)
        def not_ready(n):
            n["open"][1]["ready_since"] = n["close"][1]["ready_since"] = None
        def closed(n):
            n["open"][1]["open"] = n["close"][1]["open"] = False
        def third(n):
            for end in n.values():
                end.append({"name": "n3", "uid": "u-n3", "open": True, "ready_since": iso(BEGIN - 900)})
        changed, count = "a node was replaced", "not two nodes"
        for change, want in ((replaced, changed), (same_name, changed), (flapped, changed), (not_ready, count), (closed, count), (third, count),
                             (lambda n: n.pop("open"), "nodes-open.json"), (lambda n: n.pop("close"), "nodes-close.json")):
            for back in (True, False):
                with self.subTest(want=want, back=back):
                    c = on_eks("move-1")
                    # A replica that did not come back would refute the claim, and it does not when a node was taken away.
                    if not back:
                        c = self.stayed_away()
                        c.watch = c.watch[:1]
                    change(c.nodes)
                    got = self.judge(c)
                    self.assertEqual(got["verdict"], "NO RESULT")
                    self.assertIn(want, got["why"][0])

    def test_clocks_that_may_be_apart_or_were_not_compared_are_no_result(self):
        for clock, want in ((None, "clock.json"), ({"open": [0, 0.1]}, "at the cell's close"), ({"open": [-0.1, 1.2], "close": [0, 0]}, "s from the cluster's"),
                            ({"open": [-1.2, 0.1], "close": [0, 0]}, "s from the cluster's")):
            with self.subTest(want):
                c = on_eks("steady")
                c.clock = clock
                got = self.judge(c)
                self.assertEqual(got["verdict"], "NO RESULT")
                self.assertIn(want, got["why"][0])

    def test_a_reader_that_missed_a_step_takes_away_the_time_and_not_the_verdict(self):
        for i in (0, 3):
            with self.subTest(i):
                c = on_eks("move-1")
                del c.watch[i]
                got = self.judge(c)
                self.assertEqual(got["verdict"], "PASS")
                self.assertNotIn("times", got)
                self.assertIn("did not see", got["times_no_result"])
        def cut(kind, seen):
            c = on_eks("move-1")
            c.watch.insert(2, {"seen": BEGIN + seen, "kind": "gap", "of": kind, "why": "it ended"})
            return self.judge(c)

        self.assertIn("watch of the Pods ended", cut("pod", 8)["times_no_result"])
        # The old Pod was seen after this one, so the new Pod did not exist while the watch was closed.
        c = on_eks("move-1")
        c.watch.insert(0, {"seen": BEGIN + 0.1, "kind": "gap", "of": "pod", "why": "it ended"})
        self.assertEqual(self.judge(c)["times"]["ready_s"], 18)
        # Its end alone does not show that, because the new Pod may be there by then.
        c.watch.insert(2, {"seen": BEGIN + 0.7, "kind": "gap", "of": "pod", "why": "it ended"})
        c.watch.insert(3, c.watch[1] | {"seen": BEGIN + 0.9, "type": "DELETED"})
        self.assertIn("watch of the Pods ended", self.judge(c)["times_no_result"])
        # The volume's steps are the reader's alone, so missing one takes them away and leaves the readiness.
        whole = self.judge(on_eks("move-1"))["times"]
        rest = {k: v for k, v in whole.items() if k not in ("detached_seen_s", "attached_seen_s")}
        self.assertEqual(len(rest), len(whole) - 2)
        for i in (1, 2):
            c = on_eks("move-1")
            del c.watch[i]
            self.assertEqual(self.judge(c)["times"], rest)
        self.assertEqual(cut("attachment", 8)["times"], rest)
        self.assertEqual(cut("attachment", 9.5)["times"], whole)
        c = on_eks("move-1")
        c.watch.append({"seen": BEGIN + 60, "kind": "gap", "of": "pod", "why": "it ended"})
        self.assertIn("times", self.judge(c))
        c = on_eks("move-1")
        c.watch[3]["started"] = iso(BEGIN + 1)
        self.assertIn("out of order", self.judge(c)["times_no_result"])

    def test_the_predictions_hold_fall_or_have_no_result(self):
        def judged(change=None, without=()):
            with tempfile.TemporaryDirectory() as root:
                for name in score.CELLS:
                    if name in without:
                        continue
                    c = on_eks(name)
                    if change:
                        change(c)
                    save_on_eks(c, root)
                out = score.score(root, "eks")
                return [p["is"] for p in out["predictions"]], out["verdict"], {v["verdict"] for v in out["cells"].values()}

        def said(*args, **kw):
            return judged(*args, **kw)[0]

        def twice(c):
            if c.name == "move-3":
                c.last["all-lines"].append({**c.last["all-lines"][0], "window_from": iso(T0 - 500)})

        def slow(c):
            if c.name == "move-3":
                c.watch[3]["ready"][1] = iso(BEGIN + 121)

        def slow_and_volume_unseen(c):
            slow(c)
            if c.name == "move-3":
                del c.watch[1]

        def unbilled(c):
            if c.name == "move-3":
                gone = c.last["lines"].pop()["entry_id"]
                c.last["all-lines"] = [ln for ln in c.last["all-lines"] if ln["entry_id"] != gone]

        def in_another_window(c):
            # The bill is there once, and only the cell's own invoice misses it.
            if c.name == "move-3":
                c.last["lines"].pop()

        def beside_another_cell(c):
            # The tenant's other windows are read too, and what is wrong in them is judged in their own cells.
            c.last["all-lines"] += [{"entry_id": "other-cell", "window_from": iso(T0 - 500)}, {"entry_id": "other-cell", "window_from": iso(T0 - 900)}]

        def copied_twice(c):
            # Two rows of one request, of which one is billed.
            if c.name == "move-3":
                c.last["copy"].append({**c.last["copy"][0], "entry_id": "e-again"})

        def on_one_invoice_twice(c):
            # Two rows of one request, and both are lines of the same invoice.
            if c.name == "move-3":
                c.last["copy"].append({**c.last["copy"][0], "entry_id": "e-again"})
                c.last["all-lines"].append({**c.last["all-lines"][0], "entry_id": "e-again"})

        def on_two_invoices_as_two_rows(c):
            on_one_invoice_twice(c)
            if c.name == "move-3":
                c.last["all-lines"][-1]["window_from"] = iso(T0 - 500)

        def billed_and_not_copied(c):
            if c.name == "move-3":
                c.last["copy"].pop()

        def other_count(c):
            # Only the client disagrees, so every request is still on exactly one invoice.
            if c.name == "move-3":
                c.client[f"p-{c.name}-0-4"]["output"] = 61

        def broken(c):
            if c.name == "roll":
                c.last["invoice"] |= {"status": "OPEN", "final": False}

        self.assertEqual(said(), ["holds"] * 4)
        self.assertEqual(said(slow), ["holds", "refuted", "holds", "holds"])
        self.assertEqual(said(slow_and_volume_unseen), ["holds", "refuted", "holds", "holds"])
        for change in (other_count, in_another_window, copied_twice, on_one_invoice_twice, billed_and_not_copied):
            self.assertEqual(judged(change)[:2], (["holds"] * 4, "FAIL"), change.__name__)
        self.assertEqual(judged(beside_another_cell), judged())
        self.assertEqual(said(unbilled), ["holds", "holds", "refuted", "holds"])
        self.assertEqual(said(twice), ["holds", "holds", "refuted", "holds"])
        self.assertEqual(said(on_two_invoices_as_two_rows), ["holds", "holds", "refuted", "holds"])
        self.assertEqual(said(broken), ["holds", "holds", "holds", "refuted"])

        def no_invoice(c):
            if c.name == "move-3":
                c.last["invoice"] = None

        def slow_and_no_invoice(c):
            slow(c)
            no_invoice(c)

        # The move was seen whole, so missing billing evidence takes away what the bills say and not what the move showed.
        self.assertEqual(said(no_invoice), ["holds", "holds", "no result", "holds"])
        self.assertEqual(judged(slow_and_no_invoice)[:2], (["holds", "refuted", "no result", "holds"], "FAIL"))
        self.assertEqual(said(without=("move-2",)), ["no result", "no result", "no result", "holds"])
        self.assertEqual(said(slow, without=("move-2",))[1], "refuted")

        def slow_beside_a_restart(c):
            slow(c)
            if c.name == "move-3":
                next(r for r in c.fault["after"] if r["name"] == "gateway-0")["restarts"] = 1

        # The cell has no result, and the replica was seen to come back late all the same.
        self.assertEqual(judged(slow_beside_a_restart)[:2], (["holds", "refuted", "no result", "holds"], "FAIL"))

        def billed_again_later(c):
            # Only the last cell's record is late enough to hold the second bill of a row of the first one.
            if c.name == "after":
                c.last["all-lines"].append({"entry_id": "steady-e0", "window_from": iso(T0 + 900)})

        self.assertEqual(judged(billed_again_later)[:2], (["holds", "holds", "refuted", "refuted"], "FAIL"))

        def copied_and_billed_later(c):
            # A second entry of a request of the first cell, which only the last cell's record holds.
            if c.name == "after":
                c.copied_elsewhere = [{"entry_id": "e-again", "request_id": "p-steady-0-0"}]
                c.last["all-lines"].append({"entry_id": "e-again", "window_from": iso(T0 + 900)})

        # The cell of that request does not end as it did on kind either.
        self.assertEqual(judged(copied_and_billed_later)[:2], (["holds", "holds", "refuted", "refuted"], "FAIL"))

        def recorded_outside_the_window(c):
            # The control API missed it, its replica's ledger holds it under a time after the window, and it is billed.
            if c.name == "steady":
                row = c.last["copy"].pop(0)
                c.last["lines"].pop(0)
                next(r for rows in c.ledgers.values() for r in rows if r["entryId"] == row["entry_id"])["endedAt"] = iso(TO + 5)

        self.assertEqual(judged(recorded_outside_the_window)[0][2:], ["holds", "refuted"])

        def without_the_copy(d):
            os.remove(os.path.join(d, "last", "all-copy.json"))
            seal(d)

        # The last cell's copy could not be read, and its lines still show the second bill.
        with tempfile.TemporaryDirectory() as root:
            for name in score.CELLS:
                c = on_eks(name)
                billed_again_later(c)
                save_on_eks(c, root)
            without_the_copy(os.path.join(root, "cells", "after"))
            self.assertEqual(score.score(root, "eks")["predictions"][2]["is"], "refuted")

        def recorded_and_billed_later(c):
            # The second entry of that request is in no copy, and only a ledger that the last cell dumped names it.
            if c.name == "after":
                row = {**c.ledgers["gateway-0"][0], "seq": len(c.ledgers["gateway-0"]) + 1, "entryId": "e-again", "requestId": "p-steady-0-0", "endedAt": iso(T0 - 900)}
                c.ledgers["gateway-0"].append(row)
                c.last["all-lines"].append({"entry_id": "e-again", "window_from": iso(T0 + 900)})

        self.assertEqual(judged(recorded_and_billed_later)[:2], (["holds", "holds", "refuted", "refuted"], "FAIL"))

        def without_the_last_look(d):
            os.remove(os.path.join(d, "last", "all-lines.json"))
            seal(d)

        # The last cell's second look failed, and its first one already shows the second bill.
        with tempfile.TemporaryDirectory() as root:
            for name in score.CELLS:
                c = on_eks(name)
                if name == "after":
                    c.first["all-lines"].append({"entry_id": "steady-e0", "window_from": iso(T0 + 900)})
                save_on_eks(c, root)
            without_the_last_look(os.path.join(root, "cells", "after"))
            self.assertEqual(score.score(root, "eks")["predictions"][2]["is"], "refuted")

        def lost_and_copied_later(c):
            if c.name == "volume-lost":
                rows = {r["request_id"] for r in c.last["copy"]}
                found.append(next(r for r, x in c.client.items() if x["done"] and r not in rows))
            if c.name == "after":
                c.copied_elsewhere = [{"entry_id": "e-found", "request_id": rid} for rid in found]

        found = []
        self.assertEqual(judged(lost_and_copied_later)[1], "FAIL")

        def tampered(d):
            with open(os.path.join(d, "last", "all-lines.json"), encoding="utf-8") as f:
                lines = json.load(f)
            Cell.write(d, "last/all-lines.json", json.dumps([*lines, {"entry_id": "steady-e0", "window_from": iso(T0 + 900)}]))

        # A line that was put into a sealed cell says nothing about the cell it names.
        with tempfile.TemporaryDirectory() as root:
            for name in score.CELLS:
                save_on_eks(on_eks(name), root)
            tampered(os.path.join(root, "cells", "after"))
            out = score.score(root, "eks")
            self.assertEqual((out["cells"]["steady"]["verdict"], out["cells"]["after"]["verdict"], out["predictions"][2]["is"]), ("PASS", "NO RESULT", "no result"))

        with tempfile.TemporaryDirectory() as root:
            for name in score.CELLS:
                c = on_eks(name)
                slow(c)
                d = save_on_eks(c, root)
                if name == "move-3":
                    os.remove(os.path.join(d, "rep.json"))
                    seal(d)
            # The runner stops before rep.json when a peer stays away, and the late replica is kept all the same.
            out = score.score(root, "eks")
            self.assertEqual((out["cells"]["move-3"]["verdict"], out["predictions"][1]["is"]), ("NO RESULT", "refuted"))

        def untimed(c):
            if c.name == "move-3":
                c.watch[3]["started"] = iso(BEGIN + 1)

        # Every cell passes here, so only the predictions can keep the run from passing.
        self.assertEqual(judged()[1:], ("PASS", {"PASS"}))
        self.assertEqual(judged(slow)[1:], ("FAIL", {"PASS"}))
        self.assertEqual(judged(untimed)[1:], ("NO RESULT", {"PASS"}))
        self.assertEqual(judged(slow, without=("move-2",))[1], "FAIL")
        self.assertEqual(judged(broken, without=("move-2",))[1], "FAIL")

        def open_after_a_move(c):
            if c.name == "move-3":
                c.last["invoice"] |= {"status": "OPEN", "final": False}

        # A failed move that refutes no prediction stays a failure beside a cell that has no result.
        got = judged(open_after_a_move, without=("move-2",))
        self.assertNotIn("refuted", got[0])
        self.assertEqual(got[1], "FAIL")


class Readers(unittest.TestCase):
    def test_the_clock_bounds_hold_the_offset_however_slow_the_answer_is(self):
        with tempfile.TemporaryDirectory() as d:
            Cell.write(d, "psql", "import sys, time\nfor line in sys.stdin:\n    if 'epoch' in line:\n        time.sleep(0.05)\n        print(time.time() + 5)\n        time.sleep(0.05)\n"
                       "    else:\n        print(1)\n    sys.stdout.flush()\n")
            run = [sys.executable, "-I", "-B", os.path.join(HERE, "clock.py"), sys.executable]
            low, high = json.loads(subprocess.run([*run, os.path.join(d, "psql")], capture_output=True, text=True, timeout=30).stdout)
            self.assertLessEqual(low, 5)
            self.assertGreaterEqual(high, 5)
            self.assertLess(high - low, 1)
            # An offset of exactly one second plus a tenth of a millisecond must not be printed as one second.
            Cell.write(d, "exact", "import runpy, sys\nm = runpy.run_path(sys.argv[1])\nm['main'].__globals__['bounds'] = lambda psql: (-1.0001, 1.0001)\nsys.argv = ['clock.py', sys.executable, '-c', 'pass']\nm['main']()\n")
            wide = subprocess.run([sys.executable, "-I", "-B", os.path.join(d, "exact"), os.path.join(HERE, "clock.py")], capture_output=True, text=True, timeout=30).stdout
            self.assertEqual(json.loads(wide), [-1.001, 1.001])
            # A database that does not answer gives no bounds rather than zero.
            gone = subprocess.run([*run, "-c", "pass"], capture_output=True, text=True, timeout=30)
            self.assertEqual((gone.returncode, gone.stdout), (1, ""))

    def test_the_watch_keeps_each_change_with_both_times_and_says_when_it_was_cut(self):
        pod = {"type": "MODIFIED", "object": {"metadata": {"name": "gateway-1", "uid": "u", "creationTimestamp": "t0", "deletionTimestamp": "t9", "deletionGracePeriodSeconds": 1},
               "spec": {"nodeName": "n1"}, "status": {"conditions": [{"type": "PodScheduled", "status": "True", "lastTransitionTime": "t1"}, {"type": "Ready", "status": "True", "lastTransitionTime": "t3"}],
                                                      "containerStatuses": [{"state": {"running": {"startedAt": "t2"}}}]}}}
        held = {"type": "ADDED", "object": {"metadata": {"name": "a", "creationTimestamp": "t0"}, "spec": {"nodeName": "n1", "source": {"persistentVolumeName": "pv"}}, "status": {"attached": True}}}
        with tempfile.TemporaryDirectory() as d:
            # The Pods' watch ends after one line, and the volumes' stays open.
            Cell.write(d, "kubectl", f"import json, sys, time\npath = sys.argv[-1]\nopen({os.path.join(d, 'asked')!r}, 'a').write(path + '\\n')\n"
                       f"print(json.dumps({pod!r} if '/pods?' in path else {held!r}), flush=True)\ntime.sleep(0 if '/pods?' in path else 60)\n")
            out = os.path.join(d, "watch.ndjson")
            p = subprocess.Popen([sys.executable, "-I", "-B", os.path.join(HERE, "watch.py"), out, "ns", "a=b,c=d", sys.executable, os.path.join(d, "kubectl")])
            time.sleep(1.5)
            p.terminate()
            self.assertEqual(p.wait(timeout=10), 0)
            with open(out, encoding="utf-8") as f:
                lines = [json.loads(line) for line in f]
            with open(os.path.join(d, "asked"), encoding="utf-8") as f:
                asked = f.read()
        kinds = {line["kind"] for line in lines}
        self.assertEqual(kinds, {"pod", "attachment", "gap"})
        seen = next(line for line in lines if line["kind"] == "pod")
        self.assertAlmostEqual(seen.pop("seen"), time.time(), delta=30)
        self.assertEqual(seen, {"kind": "pod", "type": "MODIFIED", "name": "gateway-1", "uid": "u", "node": "n1", "created": "t0", "deletion": "t9", "grace": 1,
                                "scheduled": "t1", "started": "t2", "ready": ["True", "t3"]})
        self.assertEqual([line["volume"] for line in lines if line["kind"] == "attachment"], ["pv"])
        self.assertIn("/api/v1/namespaces/ns/pods?watch=1&timeoutSeconds=3600&labelSelector=a%3Db%2Cc%3Dd", asked)


class Engine(http.server.BaseHTTPRequestHandler):
    """Streams like the gateway in front of the stub, and cuts or refuses the requests it is told to."""

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        n = int(self.headers["X-Request-Id"].rsplit("-", 1)[1])
        self.send_response(503 if n == 1 else 200)
        self.end_headers()
        if n == 1:
            return
        self.wfile.write(b'data: {"choices":[{"delta":{"content":"x"}}]}\n\n')
        if n != 2:
            self.wfile.write(b'data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":60}}\n\ndata: [DONE]\n\n')

    def log_message(self, *args):
        pass


class Load(unittest.TestCase):
    def test_the_client_records_what_each_request_came_to(self):
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Engine)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        with tempfile.TemporaryDirectory() as d:
            out = os.path.join(d, "cell")
            p = subprocess.Popen(["sh", os.path.join(HERE, "load.sh"), out, "2", "p", "key", "m",
                                  f"http://127.0.0.1:{server.server_port}/v1/chat/completions", str(int(time.time()) + 60)])
            time.sleep(3)
            Cell.write(out, "stop", "")
            self.assertEqual(p.wait(timeout=60), 0)
            with open(os.path.join(d, "client.jsonl"), "w", encoding="utf-8") as f:
                for name in ("worker.0", "worker.1", "done"):
                    with open(os.path.join(out, name), encoding="utf-8") as part:
                        f.write(part.read())
            got = score.read_client(os.path.join(d, "client.jsonl"), "p", 2)
        self.assertGreater(len(got), 8)
        for rid, r in got.items():
            n = int(rid.rsplit("-", 1)[1])
            with self.subTest(rid=rid):
                self.assertEqual(r["status"], 503 if n == 1 else 200)
                self.assertEqual(score.whole(r), n not in (1, 2))
                self.assertEqual((r["input"], r["output"]), (None, None) if n in (1, 2) else (7, 60))


if __name__ == "__main__":
    unittest.main()
