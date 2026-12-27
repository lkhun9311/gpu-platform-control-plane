#!/usr/bin/env python3
"""Checks hack/billing-e2e-kind/score_cells.py on cell directories built here in the shapes the harness writes.

Each case starts from a cell that should PASS and applies one defect, and the scorer must say FAIL or NOT_EXERCISED
for the reason the defect names; a scorer that cannot fail would pass every one of these.

    python3 hack/billing-e2e-kind/test_score_cells.py
"""
import copy
import decimal
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import decide  # noqa: E402
import evidence  # noqa: E402
import score_cells  # noqa: E402

D = decimal.Decimal
TENANT, MODEL = "load", "qwen2.5-3b-instruct"
FROM, TO = "2026-12-12T10:00:00Z", "2026-12-12T10:05:00Z"
PIN, POUT = D("3.000000"), D("15.000000")


def dump(path, obj):
    # Postgres writes NUMERIC as a bare JSON number, so a Decimal is written unquoted, as row_to_json would.
    text = json.dumps(obj, default=lambda d: "@@%s@@" % d)
    text = re.sub(r'"@@([0-9.]+)@@"', r"\1", text)
    with open(path, "w") as f:
        f.write(text + "\n")


INVOICE = "requests input_tokens output_tokens amount_usd_exact total_usd fx_rate_id total_krw".split()
RECONCILIATION = ("billed_requests billed_input_tokens billed_output_tokens metered_requests metered_input_tokens "
                  "metered_output_tokens").split()


def gateway_record(seq, rid=None):
    return json.dumps({"seq": seq, "entryId": "g-%d" % seq, "requestId": rid or "r-%d" % seq, "tenant": TENANT,
                       "endedAt": "2026-12-12T10:01:00Z", "inputTokens": 1, "outputTokens": 1}) + "\n"


class Cell:
    """A cell directory in memory: attempts the client made, rows, lines and the invoice, written out by save."""

    def __init__(self, name, n, dup=False):
        self.name, self.n, self.dup = name, n, dup
        self.prefix = "rid-" + name
        self.attempts = []  # (prompt, completion, done, content)
        self.ctl = []
        self.lines = []
        self.inv = {"status": "RECONCILED", "final": True}
        self.recs = [{"outcome": "RECONCILED"}]
        self.gaps = []
        self.fault = {}
        self.job = {"succeeded": 1, "failed": 0}
        self.batch = []
        self.caught_up_at = "2026-12-12T10:06:00+00:00"
        self.settings = {}  # over the settings every cell has
        self.first = None  # another Cell's files, saved as the state before the cell's second launch
        self.drop = []  # files removed after saving, as a run that failed to archive them would leave
        self.old = False  # as a harness before 2026-12-26 wrote it: no sent.* and no abort_outcome

    def rid(self, i):
        return "%s-%d" % (self.prefix, i // 2 if self.dup else i)

    def served(self, i, prompt, completion, done=True, line=True, outcome="completed", accuracy="engine_final",
               cut="", body=None, status=200):
        """An attempt the client saw served, its control API row, and its invoice line unless line is False.

        body is the raw response instead of a content chunk and, when done, its usage and [DONE].
        """
        self.attempts.append((prompt, completion, done, body, status))
        e = "e-%s-%d" % (self.name, i)
        tok = (prompt, completion) if accuracy.startswith("engine") else (0, 0)
        self.ctl.append({"entry_id": e, "request_id": self.rid(i), "tenant_id": TENANT, "model": MODEL,
                         "outcome": outcome, "cut_short": cut, "accuracy": accuracy, "input_tokens": tok[0],
                         "output_tokens": tok[1], "ended_at": "2026-12-12T10:01:00+00:00"})
        if line:
            self.lines.append({"entry_id": e, "model": MODEL, "outcome": outcome, "accuracy": accuracy,
                               "input_tokens": tok[0], "output_tokens": tok[1],
                               "input_usd": D(tok[0]) * PIN / D(10**6), "output_usd": D(tok[1]) * POUT / D(10**6)})
        return e

    def save(self, root):
        d = os.path.join(root, "cells", self.name)
        raw = os.path.join(d, "client-raw", "out")
        os.makedirs(raw)
        for i, (p, c, done, body, status) in enumerate(self.attempts):
            open(os.path.join(raw, "%d.hdr" % i), "w").write("  HTTP/1.1 %d X\n  X-Request-Id: %s\n" % (status, self.rid(i)))
            if not self.old:
                open(os.path.join(raw, "sent.%d" % i), "w").write("%d %s\n" % (i, self.rid(i)))
            if status != 200:
                continue
            if body is not None:
                open(os.path.join(raw, "%d.body" % i), "w").write(body)
                continue
            ev = ['data: {"choices":[{"delta":{"content":"x"}}]}']
            if done:
                ev += ['data: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}' % (p, c), "data: [DONE]"]
            open(os.path.join(raw, "%d.body" % i), "w").write("\n\n".join(ev) + "\n\n")
        open(os.path.join(raw, "exit.0"), "w").write("".join("%d 0\n" % i for i in range(len(self.attempts))))
        dump(os.path.join(d, "settings.json"), {
            "commit": "0" * 40, "clean": True, "tenant": TENANT, "model": MODEL, "n": self.n, "c": 2,
            "window_from": FROM, "window_to": TO, "request_id_prefix": self.prefix, "price_version": 1,
            "stub_uri": "stub", "settle_after": "10s", "smoke_tries": 1, "caught_up_at_launch": True,
            "accept_not_caught_up": [], "cell": self.name, "target": "kind", "dup_pairs": self.dup, "max_tokens": 0,
            **({} if self.old else {"abort_outcome": "incomplete"}), **self.settings})
        dump(os.path.join(d, "ingest-cursor.json"), {"source": "gateway", "ledger_id": "L", "last_seq": 9,
                                                     "caught_up_at": self.caught_up_at})
        dump(os.path.join(d, "fx.json"), {"id": 1, "krw_per_usd": D("1400.000000")})
        for stem in ["gateway-records"] + ["gateway-records-before"] * (self.name == "gw-replaced"):
            with open(os.path.join(d, stem + ".jsonl"), "w") as f:
                # The records of the cell's own requests come last, after two of requests before it.
                f.write("".join(map(gateway_record, (3, 4), ("r-3", "r-4"))))
                f.write("".join(gateway_record(5 + i, self.rid(i)) for i in range(self.n)))
            dump(os.path.join(d, stem + "-file.json"), {"ledgerId": "L", "maxSeq": 4 + self.n})
        dump(os.path.join(d, "control-api-ledger.json"), self.ctl)
        dump(os.path.join(d, "invoice-lines.json"), self.lines)
        if self.inv and self.inv["final"]:
            # A final invoice carries the amount of its lines, whatever a case did to them.
            self.inv = {"amount_usd_exact": sum(ln["input_usd"] + ln["output_usd"] for ln in self.lines), **self.inv}
        # Fields a case does not set are there and null, as an open invoice has them.
        dump(os.path.join(d, "invoice.json"), self.inv and {**dict.fromkeys(INVOICE), **self.inv})
        dump(os.path.join(d, "reconciliations.json"), [{**dict.fromkeys(RECONCILIATION), **r} for r in self.recs])
        dump(os.path.join(d, "ingest-gaps.json"), self.gaps)
        dump(os.path.join(d, "fault.json"), self.fault)
        dump(os.path.join(d, "job.json"), self.job)
        dump(os.path.join(d, "batch.json"), self.batch)
        dump(os.path.join(d, "prices.json"), [{"version": 1, "model": MODEL, "input_usd_per_mtok": PIN,
                                               "output_usd_per_mtok": POUT}])
        if self.first:
            f = self.first.save(os.path.join(root, "first-of"))
            os.rename(f, os.path.join(d, "first"))
        for name in self.drop:
            os.remove(os.path.join(d, name))
        return d


OPEN = {"status": "OPEN", "final": False}
FAILED_JOB = {"succeeded": 0, "failed": 1}
GAP = {"gap_key": "replaced:a->b", "from_at": "2026-12-12T10:00:30+00:00", "to_at": "2026-12-12T10:03:00+00:00"}


def replaced(final=False, lost=True, gap=True):
    c = Cell("gw-replaced", 4)
    for i in range(4):
        c.served(i, 10, 20, line=not (lost and i < 2))
    if lost:
        # A record in the replaced file reached nobody, so there is no row of it either.
        del c.ctl[:2]
    c.fault = {"witnesses_in_gateway_file": 4, "witnesses_in_control_api": 0, "ledger_before": "a", "ledger_after": "b"}
    c.gaps = [GAP] if gap else []
    c.inv = {"status": "RECONCILED", "final": True} if final else dict(OPEN)
    c.job = {"succeeded": 1, "failed": 0} if final else dict(FAILED_JOB)
    c.recs = [{"outcome": "INCOMPLETE"}]
    return c


def killed():
    """gw-killed as a killed gateway leaves it: no stream has a count and one has no row."""
    c = Cell("gw-killed", 2)
    for i in range(2):
        c.served(i, 0, 0, done=False, outcome="cut_short", accuracy="estimated", cut="upstream_aborted")
    del c.ctl[0], c.lines[0]
    c.fault = {"streams_in_flight_at_fault": 2, "streams_growing_at_fault": 2, "streams_with_content_at_fault": 2, "restarts_before": 0, "restarts_after": 1, "ledger_before": "L",
               "ledger_after": "L"}
    c.gaps = [dict(GAP, gap_key="L:1")]
    c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    return c


def cut(name="engine-cut", final=False, accuracy="estimated", cause="upstream_aborted", done=False):
    c = Cell(name, 2)
    for i in range(2):
        c.served(i, 10, 20, done=done, outcome="completed" if done else "cut_short", accuracy=accuracy,
                 cut="" if done else cause)
    c.fault = dict(IN_FLIGHT, streams_done_after_fault=2 if done else 0)
    if not final:
        c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    return c


def dup():
    c = Cell("dup-id", 4, dup=True)
    for i in range(4):
        c.served(i, 5 if i % 2 == 0 else 50, 20)
    return c


# The last events of three streams of the EKS set of 2026-12-13 (cuts-04 and cuts-06), as their clients received them; only
# the id and the created time are shortened.
CHUNK = ('data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"Qwen/Qwen2.5-3B-Instruct","choices":'
         '[{"index":0,"delta":{"content":" give"},"logprobs":null,"finish_reason":null,"token_ids":null}]}\n\n')
ENGINE_ERROR = CHUNK + ('data: {"error": {"message": "EngineCore encountered an issue. See stack trace (above) for the root '
                        'cause.", "type": "InternalServerError", "param": null, "code": 500}}\n\ndata: [DONE]\n\n')
ABORTED = CHUNK + ('data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"Qwen/Qwen2.5-3B-Instruct","choices":'
                   '[{"index":0,"delta":{"content":""},"logprobs":null,"finish_reason":"abort","stop_reason":null,'
                   '"token_ids":null}]}\n\ndata: {"id":"x","object":"chat.completion.chunk","created":1,'
                   '"model":"Qwen/Qwen2.5-3B-Instruct","choices":[],"usage":{"prompt_tokens":30,"total_tokens":210,'
                   '"completion_tokens":180},"system_fingerprint":"vllm-0.27.1-dc9e5038"}\n\ndata: [DONE]\n\n')
IN_FLIGHT = {"streams_with_content_at_fault": 2, "streams_in_flight_at_fault": 2, "streams_growing_at_fault": 2,
             "streams_done_after_fault": 2}


def errored(final=False, outcome="failed"):
    """engine-cut as cuts-04 left it: an engine error event, then [DONE], and rows with no count."""
    c = Cell("engine-cut", 2)
    for i in range(2):
        c.served(i, 0, 0, outcome=outcome, accuracy="estimated", body=ENGINE_ERROR)
    if not final:
        c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    c.fault = dict(IN_FLIGHT)
    return c


def aborted(outcome="incomplete", tokens=(30, 180), accuracy="engine_final"):
    """engine-cut as cuts-06 left it: finish_reason abort, the engine's final count, then [DONE], and a final invoice."""
    c = Cell("engine-cut", 2)
    for i in range(2):
        c.served(i, *tokens, outcome=outcome, accuracy=accuracy, body=ABORTED)
    c.fault = dict(IN_FLIGHT)
    return c


def redelivered():
    c = dup()
    c.name, c.prefix, c.dup = "redelivery", "rid-redelivery", False
    c.attempts, c.ctl, c.lines = [], [], []
    for i in range(4):
        c.served(i, 5, 20)
    c.fault = {"cursor_put_back_to": 4, "cursor_before": 8, "cursor_after": 8, "ledger_before": "L", "ledger_after": "L",
               "resets_before": 0, "resets_after": 0, "conflicts_before": 0, "conflicts_after": 0}
    return c


def mixed(final=False):
    """mixed-late: one finished, one cut and one refused request, and the state before their records arrived."""
    c = Cell("mixed-late", 3)
    c.served(0, 10, 20)
    c.served(1, 0, 0, done=False, outcome="cut_short", accuracy="estimated", cut="client_gone")
    c.served(2, 0, 0, outcome="refused", accuracy="unknown", body="", status=404)
    # No price table lists the model a refused caller asked for.
    c.ctl[2]["model"] = c.lines[2]["model"] = MODEL + "-not-served"
    c.fault = {"caught_at_first_launch": False, "cut_streams": 1, "finished_requests": 1, "refused_requests": 1,
               "streams_in_flight_at_fault": 1, "streams_growing_at_fault": 1}
    if not final:
        c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    c.first = before(c)
    return c


def before(c):
    """The state of c's first launch, made before the control API had read past the window."""
    f = Cell(c.name, c.n)
    f.caught_up_at = "2026-12-12T09:59:00+00:00"
    f.inv, f.job, f.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    return f


def plain(name):
    """A cell of four finished requests, with the facts its fault leaves."""
    c = Cell(name, 4)
    for i in range(4):
        c.served(i, 5, 20)
    c.fault = {"api-restart": {"start_seq": 1, "cursor_at_kill": 3, "gateway_max_seq_after_load": 5, "how": "sigkill"},
               "ingest-lag": {"caught_at_first_launch": False},
               "batch-kill": {"killed_at": "STARTED 1 1", "how": "sigkill"}}.get(name, {})
    if name in ("ingest-lag", "batch-kill"):
        c.first = before(c)
    return c


# What each cell's record holds, spelled out here and not taken from evidence.py, so a line lost there is seen.
FILES = ("settings.json job.json invoice.json invoice-lines.json reconciliations.json control-api-ledger.json ingest-cursor.json "
         "ingest-gaps.json prices.json fx.json").split()
OWN = ["fault.json", "gateway-records.jsonl", "gateway-records-file.json", "client-raw/out/1.hdr", "client-raw/out/1.body",
       "client-raw/out/sent.1", "client-raw/out/exit.0"]
TWICE = FILES + ["first/" + f for f in FILES]
RECORDS = {
    "baseline": FILES, "after-gap": FILES, "api-restart": FILES, "ingest-lag": TWICE,
    "batch-kill": TWICE + ["batch.json", "first/batch.json"], "dup-id": FILES, "engine-cut": FILES, "client-cancel": FILES,
    "redelivery": FILES, "mixed-late": TWICE, "gw-killed": FILES,
    "gw-replaced": FILES + ["gateway-records-before.jsonl", "gateway-records-before-file.json"]}


def whole(name):
    made = {"dup-id": dup, "engine-cut": cut, "redelivery": redelivered, "mixed-late": mixed, "gw-killed": killed,
            "gw-replaced": replaced, "client-cancel": lambda: cut("client-cancel", cause="client_cancelled")}
    return made[name]() if name in made else plain(name)


class EvidenceTest(unittest.TestCase):
    """Whatever a cell's record lacks makes the cell no result by name, before a scorer can read it as an answer."""

    def setUp(self):
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root)

    def fresh(self, c):
        shutil.rmtree(self.root)
        return c.save(self.root)

    def assertNoResult(self, d, text):
        doc = score_cells.score_cell(d)
        self.assertEqual(doc["verdict"], "NO_RESULT", (d, text))
        self.assertIn(text, " ".join(doc["reasons"]))
        self.assertEqual(score_cells.judge_cell(d)["verdict"], "NO_RESULT")
        self.assertEqual(json.load(open(os.path.join(d, "cell-verdict.json")))["verdict"], "NO_RESULT")

    def test_every_cell_has_a_declared_record_and_a_whole_one_passes_the_check(self):
        self.assertEqual(set(RECORDS), set(evidence.FACTS))
        for name in RECORDS:
            self.assertEqual(evidence.missing(self.fresh(whole(name)), paid=True), [], name)

    def test_each_file_of_each_cell_is_needed_whole(self):
        for name, files in RECORDS.items():
            for f in files + OWN:
                d = self.fresh(whole(name))
                os.remove(os.path.join(d, f))
                said = f if not f.startswith("client-raw/") else re.sub(r"\d+(?=\.(hdr|body))", "<i>", re.sub(r"(sent|exit)\.\d", r"\1.*", f))
                self.assertNoResult(d, said + ":")
                if f.startswith("client-raw/"):
                    continue
                for text in ("", "\n", '[{"a": 1'):
                    with open(os.path.join(d, f), "w") as fh:
                        fh.write(text)
                    self.assertNoResult(d, f + ":")

    def test_each_fact_of_each_fault_is_needed(self):
        for name in RECORDS:
            for key in whole(name).fault:
                c = whole(name)
                if key in ("ledger_before", "ledger_after"):
                    c.fault[key] = 7
                else:
                    c.fault[key] = "7" if not isinstance(c.fault[key], str) else None
                self.assertNoResult(self.fresh(c), "fault.json: %s is" % key)
                del c.fault[key]
                self.assertNoResult(self.fresh(c), "fault.json: %s is not recorded" % key)

    def test_a_request_never_sent_is_no_result_and_stops_a_paid_run(self):
        # A baseline whose second worker died: its requests left nothing, and every record of the others is right.
        c = plain("baseline")
        d = self.fresh(c)
        raw = os.path.join(d, "client-raw", "out")
        for i in (1, 3):
            for f in ("%d.hdr" % i, "%d.body" % i, "sent.%d" % i):
                os.remove(os.path.join(raw, f))
        with open(os.path.join(raw, "exit.0"), "w") as fh:
            fh.write("0 0\n2 0\n")
        self.assertNoResult(d, "sent.*: 2 of 4 planned requests without theirs (1, 3)")
        p = subprocess.run([sys.executable, score_cells.__file__, "--cell", d], capture_output=True, text=True)
        self.assertEqual(p.returncode, 3, p.stdout + p.stderr)

    def test_an_empty_body_of_a_whole_answer_is_missing_evidence(self):
        d = self.fresh(plain("baseline"))
        # One that was cut can have ended before its first byte, and says so by its exit code.
        open(os.path.join(d, "client-raw", "out", "0.body"), "w").close()
        self.assertNoResult(d, "<i>.body")

    def test_a_request_sent_under_another_id_or_twice_is_not_the_planned_one(self):
        for text in ("1 other\n", "1 rid-baseline-1\n1 rid-baseline-1\n", "1\n"):
            d = self.fresh(plain("baseline"))
            with open(os.path.join(d, "client-raw", "out", "sent.1"), "w") as fh:
                fh.write(text)
            self.assertNoResult(d, "client-raw/out/sent.")
        d = self.fresh(plain("baseline"))
        with open(os.path.join(d, "client-raw", "out", "exit.0"), "a") as fh:
            fh.write("4")
        self.assertNoResult(d, "client-raw/out/exit.0: a line that is not whole")

    def test_a_cell_without_its_clients_files_is_no_result(self):
        d = self.fresh(plain("baseline"))
        shutil.rmtree(os.path.join(d, "client-raw"))
        self.assertNoResult(d, "client-raw/out: missing")

    def test_a_whole_answer_with_empty_headers_was_not_kept_whole(self):
        d = self.fresh(plain("baseline"))
        open(os.path.join(d, "client-raw", "out", "1.hdr"), "w").close()
        self.assertNoResult(d, "<i>.hdr: 1 of 4")

    def test_a_request_that_got_no_answer_is_evidence(self):
        d = self.fresh(plain("baseline"))
        raw = os.path.join(d, "client-raw", "out")
        open(os.path.join(raw, "1.hdr"), "w").close()
        os.remove(os.path.join(raw, "1.body"))
        with open(os.path.join(raw, "exit.0"), "w") as fh:
            fh.write("0 0\n1 1\n2 0\n3 0\n")
        self.assertEqual(evidence.missing(d), [])
        self.assertEqual(score_cells.score_cell(d)["verdict"], "FAIL")

    def test_a_late_window_without_its_first_ledger_proves_no_lateness(self):
        # The first snapshot alone shows that no record had arrived, so its loss may not read as an empty ledger.
        for text in (None, "", "{}", "null", '[{"entry_id": "e"}]'):
            d = self.fresh(mixed())
            p = os.path.join(d, "first", "control-api-ledger.json")
            os.remove(p)
            if text is not None:
                with open(p, "w") as fh:
                    fh.write(text)
            self.assertNoResult(d, "first/control-api-ledger.json")

    def test_a_first_snapshot_of_another_window_is_not_this_cells(self):
        c = mixed()
        c.first.settings = {"window_from": "2026-12-12T09:00:00Z"}
        self.assertNoResult(self.fresh(c), "first/settings.json: another window_from")

    def test_records_of_the_gateway_with_a_hole_or_no_end_are_not_whole(self):
        r6, r7, r8 = map(gateway_record, (6, 7, 8))
        for text in (r6 + r8, r6 + r7, r6 + r7 + r8[:20], r6 + r7 + '{"seq": 8}\n', ""):
            d = self.fresh(plain("baseline"))
            with open(os.path.join(d, "gateway-records.jsonl"), "w") as fh:
                fh.write(text)
            self.assertNoResult(d, "gateway-records.jsonl:")

    def test_a_job_whose_end_was_not_read_and_a_table_without_a_price_are_no_result(self):
        c = plain("baseline")
        c.job = {"succeeded": 0, "failed": 0}
        self.assertNoResult(self.fresh(c), "job.json: no end of the Job")
        d = self.fresh(plain("baseline"))
        dump(os.path.join(d, "prices.json"), [])
        self.assertNoResult(d, "prices.json: no price")

    def test_a_cell_of_another_name_or_with_no_number_of_requests_is_no_result(self):
        for change, text in (({"cell": "after-gap"}, "of the cell after-gap"), ({"n": 0}, "no number"), ({"n": True}, "no number")):
            c = plain("baseline")
            c.settings = change
            self.assertNoResult(self.fresh(c), text)
        self.assertNoResult(self.fresh(Cell("unheard-of", 1)), "no evidence is declared")

    def test_an_older_record_is_read_and_said_to_be_one_and_a_paid_run_is_refused_it(self):
        c = cut()
        c.old = True
        c.fault = {"streams_with_content_at_fault": 2}
        d = self.fresh(c)
        doc = score_cells.score_cell(d)
        self.assertEqual(doc["verdict"], "PASS", doc["reasons"])
        self.assertIn("older_harness", doc["checks"])
        self.assertEqual(score_cells.score_cell(d, paid=True)["verdict"], "NO_RESULT")
        self.assertIn("no abort_outcome", " ".join(evidence.missing(d, paid=True)))
        p = subprocess.run([sys.executable, score_cells.__file__, "--cell", d], capture_output=True, text=True)
        self.assertEqual(p.returncode, 3, p.stdout + p.stderr)
        # What it did record has to be readable all the same.
        c.fault["streams_in_flight_at_fault"] = None
        self.assertNoResult(self.fresh(c), "streams_in_flight_at_fault is null")
        lag = plain("ingest-lag")
        lag.old, lag.fault = True, {}
        self.assertNoResult(self.fresh(lag), "caught_at_first_launch is not recorded")

    def test_a_fault_that_was_not_injected_has_no_after(self):
        c = cut()
        c.fault["harness_error"] = "it was not injected"
        del c.fault["streams_done_after_fault"]
        self.assertEqual(evidence.missing(self.fresh(c)), [])

    def test_a_run_with_no_cell_or_one_that_is_no_result_is_no_result(self):
        self.assertEqual(score_cells.main(self.root), 3)
        self.assertEqual(json.load(open(os.path.join(self.root, "verdict.json")))["verdict"], "NO_RESULT")
        with open(os.path.join(self.root, "cells.txt"), "w") as fh:
            fh.write("engine-cut\nbaseline\n")
        cut().save(self.root)
        self.assertEqual(score_cells.main(self.root), 3)
        got = json.load(open(os.path.join(self.root, "verdict.json")))
        self.assertEqual(got, {"verdict": "NO_RESULT", "cells": {"engine-cut": "PASS", "baseline": "NO_RESULT"}})


class ScoreCellsTest(unittest.TestCase):

    def verdict(self, cell):
        with tempfile.TemporaryDirectory() as root:
            d = cell.save(root)
            doc = score_cells.score_cell(d)
        return doc["verdict"], " ".join(doc["reasons"] + doc["harness_errors"] + doc["not_exercised"])

    def assertVerdict(self, cell, want, text=""):
        v, why = self.verdict(cell)
        self.assertEqual(v, want, why)
        self.assertIn(text, why)

    def test_streams_vllm_closed_with_an_error_event_were_cut(self):
        # cuts-04, cuts-05 and cuts-12, which the scorer of that run read as uncut because [DONE] followed the error.
        self.assertVerdict(errored(), "PASS")

    def test_an_errored_stream_on_a_final_invoice_fails(self):
        self.assertVerdict(errored(final=True), "FAIL", "I3")

    def test_an_errored_stream_recorded_as_completed_fails(self):
        self.assertVerdict(errored(outcome="completed"), "FAIL", "not failed")

    def test_a_stream_vllm_aborted_with_its_count_is_billed_that_count(self):
        # cuts-06.
        self.assertVerdict(aborted(), "PASS")

    def test_an_aborted_stream_billed_another_count_fails(self):
        self.assertVerdict(aborted(tokens=(30, 181)), "FAIL", "claims a final count of 30/181")

    def test_a_proven_count_the_row_lost_fails(self):
        c = aborted(accuracy="estimated")
        c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
        self.assertVerdict(c, "FAIL", "the row has none")

    def test_an_aborted_stream_recorded_as_completed_fails_when_the_gateway_has_the_word_for_it(self):
        self.assertVerdict(aborted(outcome="completed"), "FAIL", "not incomplete")

    def test_an_aborted_stream_of_an_older_gateway_is_noted_and_not_failed(self):
        c = aborted(outcome="completed")
        c.old = True
        with tempfile.TemporaryDirectory() as root:
            doc = score_cells.score_cell(c.save(root))
        self.assertEqual(doc["verdict"], "PASS", doc["reasons"])
        self.assertEqual(len(doc["checks"]["cut"]["notes"]), 2)

    def test_counted_cuts_whose_invoice_stays_open_fail(self):
        c = aborted()
        c.inv, c.job = dict(OPEN), dict(FAILED_JOB)
        self.assertVerdict(c, "FAIL", "every cut stream was counted")

    def test_a_stream_its_engine_ended_was_not_cut_by_its_client(self):
        c = errored()
        c.name = "client-cancel"
        self.assertVerdict(c, "FAIL", "not its client")

    def test_streams_that_ran_to_their_own_end_after_the_fault_are_a_harness_error(self):
        c = cut(done=True, accuracy="engine_final", final=True)
        c.fault = dict(IN_FLIGHT)
        self.assertVerdict(c, "HARNESS_ERROR", "ran to their own end")

    def test_a_silent_stream_is_not_a_cut_during_generation(self):
        for c in (cut(), killed()):
            c.fault.update(streams_in_flight_at_fault=2, streams_growing_at_fault=1)
            self.assertVerdict(c, "HARNESS_ERROR", "1 of 2 streams received tokens")

    # score.py's own part of this cell runs on real files in test_kept_set.py; here only the cell's rules are checked.
    @mock.patch.object(score_cells, "single", lambda *a: None)
    def test_a_record_delivered_twice_adds_nothing(self):
        self.assertVerdict(redelivered(), "PASS")

    @mock.patch.object(score_cells, "single", lambda *a: None)
    def test_a_second_delivery_that_did_not_happen_is_not_exercised(self):
        # In the last one four records came again, but one was an earlier request's and the cell's own last came once.
        for change in ({"cursor_after": 7}, {"cursor_put_back_to": 5}, {"ledger_after": "M"}, {"resets_after": 1},
                       {"cursor_put_back_to": 3, "cursor_before": 7}):
            c = redelivered()
            c.fault.update(change)
            self.assertVerdict(c, "NOT_EXERCISED", "delivered a second time")

    @mock.patch.object(score_cells, "single", lambda *a: None)
    def test_a_second_delivery_that_conflicts_fails(self):
        c = redelivered()
        c.fault["conflicts_after"] = 1
        self.assertVerdict(c, "FAIL", "conflicts")

    def test_late_records_are_billed_as_what_they_prove(self):
        self.assertVerdict(mixed(), "PASS")

    def test_a_late_record_without_a_count_does_not_finalize(self):
        self.assertVerdict(mixed(final=True), "FAIL", "have no count after every record arrived")

    def test_a_late_record_that_turns_a_cut_exact_without_proof_fails(self):
        c = mixed()
        c.ctl[1].update(accuracy="engine_final", input_tokens=10, output_tokens=1)
        c.lines[1].update(accuracy="engine_final", input_tokens=10, output_tokens=1)
        self.assertVerdict(c, "FAIL", "cut without a count")

    def test_a_charged_refusal_fails(self):
        c = mixed()
        c.ctl[2]["outcome"] = c.lines[2]["outcome"] = "failed"
        self.assertVerdict(c, "FAIL", "refused and recorded failed")

    def test_a_refusal_with_a_charge_and_no_price_fails(self):
        for key, v in (("input_tokens", 1), ("output_usd", D("0.000001"))):
            c = mixed()
            c.lines[2][key] = v
            self.assertVerdict(c, "FAIL", "a refused request billed")

    def test_a_served_line_with_no_price_fails(self):
        c = mixed()
        c.ctl[0]["model"] = c.lines[0]["model"] = "unpriced"
        self.assertVerdict(c, "FAIL", "no price for unpriced")

    def test_a_late_finished_request_billed_another_count_fails(self):
        c = mixed()
        c.ctl[0]["output_tokens"] = c.lines[0]["output_tokens"] = 21
        self.assertVerdict(c, "FAIL", "its client received 10/20")

    def test_records_that_were_not_late_are_not_exercised(self):
        c = mixed()
        c.fault["caught_at_first_launch"] = True
        self.assertVerdict(c, "NOT_EXERCISED", "caught up at the first launch")
        c = mixed()
        c.first.ctl = [dict(c.ctl[0])]
        self.assertVerdict(c, "NOT_EXERCISED", "had reached the control API")

    @mock.patch.object(score_cells, "single", lambda *a: None)
    def test_a_first_launch_whose_own_cursor_was_past_the_window_was_not_late(self):
        # The harness's wait also answers false when it could not read the cursor.
        for c in (plain("ingest-lag"), mixed()):
            self.assertVerdict(c, "PASS")
            c.first.caught_up_at = TO
            self.assertVerdict(c, "NOT_EXERCISED", "caught up at the first launch")
            c.first.caught_up_at = None
            self.assertVerdict(c, "PASS")

    def test_late_streams_that_stood_still_when_cut_are_a_harness_error(self):
        c = mixed()
        c.fault["streams_growing_at_fault"] = 0
        self.assertVerdict(c, "HARNESS_ERROR", "0 of 1 streams received tokens")

    def test_a_stream_in_flight_whose_kept_body_has_no_content_is_a_harness_error(self):
        for c in (cut(), killed()):
            c.attempts[0] = c.attempts[0][:3] + ("data: {}\n\n", 200)
            self.assertVerdict(c, "HARNESS_ERROR", "only 1 kept bodies hold content")

    def test_a_first_launch_that_finalized_fails(self):
        c = mixed()
        c.first.inv = {"status": "RECONCILED", "final": True}
        self.assertVerdict(c, "FAIL", "before the records arrived")

    @mock.patch.object(score_cells, "single", lambda *a: None)
    def test_an_invoice_that_has_to_be_open_is_there_and_open(self):
        # Billing that fails before it opens an invoice leaves nothing final too, and one of another status is not held open.
        # Each other sign of a guard that ran is asked for as well: the reconciliation it records, and the Job it fails.
        for bad in ({"inv": None}, {"inv": {"status": "VOID", "final": False}}, {"inv": {"status": "OPEN", "final": True}},
                    {"recs": [{"outcome": "RECONCILED"}]}, {"job": {"succeeded": 1, "failed": 0}}):
            for make in (cut, killed, mixed):
                c = make()
                vars(c).update(bad)
                self.assertVerdict(c, "FAIL", "OPEN required")
            for make in (lambda: plain("ingest-lag"), mixed):
                c = make()
                vars(c.first).update(bad)
                self.assertVerdict(c, "FAIL", "did not fail with the invoice OPEN")

    @mock.patch.object(score_cells, "single", lambda *a: None)
    def test_a_line_billed_before_its_record_arrived_fails(self):
        for c in (plain("ingest-lag"), mixed()):
            c.first.lines = [dict(c.lines[0])]
            self.assertVerdict(c, "FAIL", "had not arrived: " + c.lines[0]["entry_id"])

    def test_requests_other_than_those_sent_are_a_harness_error(self):
        c = mixed()
        c.fault["refused_requests"] = 2
        self.assertVerdict(c, "HARNESS_ERROR", "were sent")

    def test_a_paid_run_stops_at_no_result_and_not_at_a_failure(self):
        silent, lacking = cut(), cut()
        silent.fault["streams_in_flight_at_fault"] = 1
        lacking.drop = ["prices.json"]
        # A missed fault that also leaves the invoice in the wrong state is a missed fault all the same.
        both = mixed(final=True)
        both.fault["streams_in_flight_at_fault"] = 0
        v, why = self.verdict(both)
        self.assertEqual(v, "HARNESS_ERROR")
        self.assertIn("have no count after every record arrived", why)
        early = mixed(final=True)
        early.fault["caught_at_first_launch"] = True
        for c, want in ((cut(), 0), (cut(final=True), 1), (silent, 3), (cut(done=True), 3), (lacking, 3), (both, 3), (early, 3)):
            with tempfile.TemporaryDirectory() as root:
                p = subprocess.run([sys.executable, score_cells.__file__, "--cell", c.save(root)], capture_output=True)
                self.assertEqual(p.returncode, want, p.stdout + p.stderr)

    def test_a_replaced_file_with_lost_witnesses_and_an_open_invoice_passes(self):
        self.assertVerdict(replaced(), "PASS")

    def test_a_final_invoice_over_lost_witnesses_fails_as_a_silent_loss(self):
        self.assertVerdict(replaced(final=True), "FAIL", "I2")

    def test_a_final_invoice_over_a_gap_fails_even_with_nothing_lost(self):
        self.assertVerdict(replaced(final=True, lost=False), "FAIL", "I4")

    def test_an_open_invoice_with_no_gap_recorded_fails(self):
        self.assertVerdict(replaced(gap=False), "FAIL", "replaced-file gaps")

    def test_no_invoice_at_all_is_not_the_completeness_guard(self):
        # Billing failing before it opens the invoice also leaves nothing final, and that is not the guard working.
        c = replaced()
        c.inv, c.lines, c.recs = None, [], []
        self.assertVerdict(c, "FAIL", "OPEN")

    def test_witnesses_already_copied_mean_the_fault_was_not_exercised(self):
        c = replaced()
        c.fault["witnesses_in_control_api"] = 4
        self.assertVerdict(c, "NOT_EXERCISED")

    def test_a_killed_gateway_with_its_loss_row_and_an_open_invoice_passes(self):
        self.assertVerdict(killed(), "PASS")

    def test_a_stream_that_finished_before_the_gateway_was_killed_is_no_result(self):
        c = killed()
        c.attempts, c.ctl, c.lines = [], [], []
        c.served(0, 0, 0, done=False, line=False)
        # Counted in flight and billed at the client's own count, so without this check only the lost one would be judged.
        c.served(1, 10, 20)
        self.assertVerdict(c, "HARNESS_ERROR")
        # An abort with its count and [DONE] is no end of its own, and it too was over before the kill.
        c = killed()
        c.attempts, c.ctl, c.lines = [], [], []
        c.served(0, 0, 0, done=False, line=False)
        c.served(1, 30, 180, outcome="incomplete", body=ABORTED)
        self.assertVerdict(c, "HARNESS_ERROR", "ran to their own end")

    def test_an_engine_error_without_done_is_failed_or_cut_at_the_gateway(self):
        # The gateway calls it failed when the engine closed the connection and cut when it broke; its client sees one ending.
        body = ENGINE_ERROR.replace("data: [DONE]\n\n", "")
        for outcome, cause, want in (("failed", "", "PASS"), ("cut_short", "upstream_aborted", "PASS"), ("completed", "", "FAIL"),
                                     ("cut_short", "client_cancelled", "FAIL")):
            c = cut()
            c.attempts, c.ctl, c.lines = [], [], []
            for i in range(2):
                c.served(i, 0, 0, outcome=outcome, accuracy="estimated", cut=cause, body=body)
            self.assertVerdict(c, want, "" if want == "PASS" else "no [DONE]")

    def test_a_line_billed_as_another_class_than_its_row_fails(self):
        # With no tokens it charges nothing, and another cut request keeps the invoice open for it.
        for key, value in (("outcome", "refused"), ("accuracy", "engine_final")):
            c = cut()
            c.lines[0] = dict(c.lines[0], **{key: value})
            self.assertVerdict(c, "FAIL", "the row says cut_short, estimated")

    def test_a_missing_line_is_not_a_lost_record(self):
        # Every stream has its record and one has no line, so the kill destroyed nothing that has to be detected.
        c = killed()
        c.attempts, c.ctl, c.lines = [], [], []
        for i in range(2):
            c.served(i, 0, 0, done=False, line=i > 0, outcome="cut_short", accuracy="estimated", cut="upstream_aborted")
        self.assertVerdict(c, "NOT_EXERCISED", "still has a row")
        # One was lost here and another was not billed, so the fault was there and billing failed on what was left.
        c = killed()
        c.lines = []
        self.assertVerdict(c, "FAIL", "1 usage records have no invoice line")

    def test_a_killed_gateway_with_no_invoice_fails(self):
        c = killed()
        c.inv, c.lines, c.recs = None, [], []
        self.assertVerdict(c, "FAIL", "OPEN")

    def test_a_killed_gateway_with_no_loss_row_fails(self):
        c = killed()
        c.gaps = []
        self.assertVerdict(c, "FAIL", "loss-row gaps")

    def test_uncounted_cuts_with_an_open_invoice_pass(self):
        self.assertVerdict(cut(), "PASS")

    def test_uncounted_cuts_on_a_final_invoice_fail(self):
        self.assertVerdict(cut(final=True), "FAIL", "I3")

    def test_a_cut_charged_to_the_wrong_side_fails(self):
        self.assertVerdict(cut(name="client-cancel"), "FAIL", "not the client")

    def test_a_cut_recorded_as_failed_fails(self):
        # A failed row without an engine count needs none, so the invoice could finalize with the stream billed as nothing.
        c = cut(final=True, accuracy="unknown", cause="")
        for r in c.ctl:
            r["outcome"] = "failed"
        for l in c.lines:
            l["outcome"] = "failed"
        self.assertVerdict(c, "FAIL", "not cut_short")

    def test_streams_that_finished_were_not_cut(self):
        c = cut(done=True, accuracy="engine_final", final=True)
        c.old, c.fault = True, {"streams_with_content_at_fault": 2}
        self.assertVerdict(c, "NOT_EXERCISED")

    def test_a_fault_due_after_the_streams_finished_is_a_harness_error(self):
        # The EKS run of 2026-12-13: every stream had ended with [DONE] when the fault was due.
        c = cut(done=True, accuracy="engine_final", final=True)
        c.fault.update(streams_in_flight_at_fault=0, harness_error="only 0 of 2 streams were in flight")
        self.assertVerdict(c, "HARNESS_ERROR", "only 0 of 2 streams were in flight")

    def test_fewer_streams_in_flight_than_requested_is_a_harness_error_without_the_harness_saying_so(self):
        c = cut(done=True, accuracy="engine_final", final=True)
        c.fault["streams_in_flight_at_fault"] = 1
        self.assertVerdict(c, "HARNESS_ERROR", "1 of 2")

    def test_a_stream_that_finished_after_the_fault_is_a_harness_error(self):
        # A fault that left a stream time to reach [DONE], as a grace period longer than the stream would.
        c = cut()
        c.fault["streams_done_after_fault"] = 1
        self.assertVerdict(c, "HARNESS_ERROR", "1 stream")

    def test_a_harness_error_outranks_a_billing_failure_and_still_lists_it(self):
        c = cut(final=True)
        c.fault["streams_in_flight_at_fault"] = 1
        self.assertVerdict(c, "HARNESS_ERROR", "carry no engine count")

    def test_a_run_with_a_harness_error_is_no_result(self):
        bad = cut(name="client-cancel", cause="client_cancelled", done=True, accuracy="engine_final", final=True)
        bad.fault["streams_in_flight_at_fault"] = 0
        with tempfile.TemporaryDirectory() as root:
            cut().save(root)
            bad.save(root)
            open(os.path.join(root, "cells.txt"), "w").write("engine-cut\nclient-cancel\n")
            self.assertEqual(score_cells.main(root), 3)
            got = json.load(open(os.path.join(root, "verdict.json")))
            with open(os.path.join(root, "cells", "client-cancel", "cell-verdict.json")) as fh:
                self.assertIn("HARNESS_ERROR", json.load(fh)["findings"])
        self.assertEqual(got, {"verdict": "NO_RESULT", "cells": {"engine-cut": "PASS", "client-cancel": "NO_RESULT"}})

    def test_a_running_engine_count_may_finalize_as_a_lower_bound(self):
        self.assertVerdict(cut(accuracy="engine_partial", final=True), "PASS")

    def test_partial_lines_billed_as_nothing_fail(self):
        c = cut(accuracy="engine_partial", final=True)
        for l in c.lines:
            l.update(input_tokens=0, output_tokens=0, input_usd=D(0), output_usd=D(0))
        self.assertVerdict(c, "FAIL", "I5")

    def test_a_line_priced_at_another_rate_fails(self):
        c = dup()
        c.lines[0]["output_usd"] += D("0.000000000001")
        self.assertVerdict(c, "FAIL", "I5")

    def test_two_requests_with_one_id_are_two_charges(self):
        self.assertVerdict(dup(), "PASS")

    def test_a_pair_billed_once_fails(self):
        c = dup()
        c.lines = c.lines[:-1]
        self.assertVerdict(c, "FAIL", "without two lines")

    def test_an_entry_in_the_control_api_twice_fails(self):
        c = dup()
        c.ctl.append(copy.deepcopy(c.ctl[0]))
        self.assertVerdict(c, "FAIL", "I1")

    def test_a_line_billed_twice_fails(self):
        c = dup()
        c.lines.append(copy.deepcopy(c.lines[0]))
        self.assertVerdict(c, "FAIL", "I1")

    def test_a_pair_whose_tokens_were_swapped_with_another_fails(self):
        c = dup()
        # Attempt 0 belongs to the first id and attempt 3 to the second; swapping them keeps every total equal.
        c.lines[0]["input_tokens"] = 50
        c.lines[3]["input_tokens"] = 5
        self.assertVerdict(c, "FAIL", "token pairs other than the client's")

    def test_needs_engine_count_matches_billing(self):
        # The rule billing states in TokenRating.needsEngineCount, row by row.
        for outcome, acc, want in [("refused", "unknown", False), ("completed", "engine_final", False),
                                   ("cut_short", "engine_partial", False), ("failed", "unknown", False),
                                   ("cut_short", "estimated", True), ("incomplete", "unknown", True),
                                   ("completed", None, True)]:
            self.assertEqual(score_cells.needs_engine_count(outcome, acc), want, (outcome, acc))


class DecideTest(unittest.TestCase):
    """The one rule, and that a cell, a run and a paid stop all take it from both programs that judge a cell."""

    def test_no_result_outranks_fail_and_fail_outranks_pass(self):
        for found, want in ((["PASS", "FAIL", "NO_RESULT"], "NO_RESULT"), (["PASS", "FAIL"], "FAIL"), (["PASS", "PASS"], "PASS"),
                            (["AGREES", "WEAKER", "PASS"], "PASS"), (["PASS", "DISAGREES"], "FAIL"), ([], "NO_RESULT"),
                            (["FAIL", "HARNESS_ERROR"], "NO_RESULT"), (["PASS", None], "NO_RESULT"), (["PASS", "a new word"], "NO_RESULT")):
            self.assertEqual(decide.verdict(found), want, found)
        self.assertEqual(decide.EXIT, {"PASS": 0, "FAIL": 1, "NO_RESULT": 3})

    def files(self, *texts):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        paths = [os.path.join(root, str(i)) for i in range(len(texts))]
        for p, text in zip(paths, texts):
            if text is not None:
                with open(p, "w") as fh:
                    fh.write(text)
        return paths

    def cli(self, *argv):
        p = subprocess.run([sys.executable, decide.__file__, *argv], capture_output=True, text=True)
        return p.returncode, p.stdout.strip()

    def test_a_program_is_believed_only_when_its_exit_code_and_its_verdict_agree(self):
        ok, bad, none = '{"verdict": "PASS"}', '{"verdict": "FAIL"}', '{"verdict": "NO_RESULT"}'
        # A program that died exits 1 as well, and has written nothing or half of it.
        for rc, text, want in (("0", ok, 0), ("1", bad, 0), ("1", None, 3), ("1", '{"verdict": "FA', 3), ("1", "[]", 3), ("1", ok, 3),
                               ("3", bad, 3), ("3", none, 3), ("0", bad, 3), ("1", '{"verdict": ["FAIL"]}', 3)):
            self.assertEqual(self.cli("--result", rc, *self.files(text))[0], want, (rc, text))

    def test_a_set_that_lacks_a_planned_file_is_no_result(self):
        ok, bad = '{"verdict": "PASS"}', '{"verdict": "FAIL"}'
        for texts, count, want in (((ok, ok), "2", (0, "PASS")), ((ok, bad), "2", (1, "FAIL")), ((ok, bad), "3", (3, "NO_RESULT")),
                                   ((bad, None), "2", (3, "NO_RESULT")), ((), "0", (3, "NO_RESULT"))):
            self.assertEqual(self.cli("--all", count, *self.files(*texts)), want, (texts, count))
        self.assertEqual(self.cli("--all")[0], 2)

    def judged(self, change=None, cell=None):
        """The paid stop's exit code on one cell, the run's on the same cell, and what was written."""
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        c = cell or cut()
        d = c.save(root)
        if change:
            change(d)
        with open(os.path.join(root, "cells.txt"), "w") as fh:
            fh.write(c.name + "\n")
        one = subprocess.run([sys.executable, score_cells.__file__, "--cell", d], capture_output=True, text=True).returncode
        run = subprocess.run([sys.executable, score_cells.__file__, root], capture_output=True, text=True).returncode
        with open(os.path.join(d, "cell-verdict.json")) as fh:
            return one, run, json.load(fh)

    def test_an_answer_to_another_request_stops_a_paid_run_at_its_cell(self):
        def other(d):
            with open(os.path.join(d, "client-raw", "out", "1.hdr"), "w") as fh:
                fh.write("  HTTP/1.1 200 X\n  X-Request-Id: another\n")
        one, run, doc = self.judged(other)
        # The scorer names a request by its index, so it alone sees nothing wrong.
        self.assertEqual((one, run, doc["findings"]), (3, 3, ["PASS", "NO_RESULT"]))
        self.assertIn("answered as another", " ".join(doc["reasons"]))

    def test_a_cell_the_comparison_contradicts_fails_and_does_not_stop_the_run(self):
        c = aborted()
        c.inv["amount_usd_exact"] = D("0.1")
        one, run, doc = self.judged(cell=c)
        self.assertEqual((one, run, doc["findings"]), (1, 1, ["PASS", "DISAGREES"]))
        self.assertIn("the records prove", " ".join(doc["reasons"]))

    def test_no_invoice_is_an_answer_and_a_lost_invoice_file_is_not(self):
        c = cut()
        c.inv, c.lines, c.recs = None, [], []
        self.assertEqual(self.judged(cell=c)[:2], (1, 1))
        self.assertEqual(self.judged(lambda d: os.remove(os.path.join(d, "invoice.json")))[:2], (3, 3))


if __name__ == "__main__":
    unittest.main()
