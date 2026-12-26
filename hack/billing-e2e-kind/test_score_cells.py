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
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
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
        self.settings = {}  # over the settings every cell has
        self.first = None  # another Cell's files, saved as the state before the cell's second launch
        self.drop = []  # files removed after saving, as a run that failed to archive them would leave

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
            **self.settings})
        dump(os.path.join(d, "control-api-ledger.json"), self.ctl)
        dump(os.path.join(d, "invoice-lines.json"), self.lines)
        dump(os.path.join(d, "invoice.json"), self.inv)
        dump(os.path.join(d, "reconciliations.json"), self.recs)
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
    c.fault = {"witnesses_in_gateway_file": 4, "witnesses_in_control_api": 0, "ledger_before": "a", "ledger_after": "b"}
    c.gaps = [GAP] if gap else []
    c.inv = {"status": "RECONCILED", "final": True} if final else dict(OPEN)
    c.job = {"succeeded": 1, "failed": 0} if final else dict(FAILED_JOB)
    c.recs = [{"outcome": "INCOMPLETE"}]
    return c


def killed():
    c = Cell("gw-killed", 2)
    c.served(0, 10, 20, line=False)
    c.served(1, 10, 20)
    c.fault = {"streams_with_content_at_fault": 2, "restarts_before": 0, "restarts_after": 1, "ledger_before": "L",
               "ledger_after": "L"}
    c.gaps = [dict(GAP, gap_key="L:1")]
    c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    return c


def cut(name="engine-cut", final=False, accuracy="estimated", cause="upstream_aborted", done=False):
    c = Cell(name, 2)
    for i in range(2):
        c.served(i, 10, 20, done=done, outcome="completed" if done else "cut_short", accuracy=accuracy,
                 cut="" if done else cause)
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
IN_FLIGHT = {"streams_in_flight_at_fault": 2, "streams_done_after_fault": 2}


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
    c.settings = {"abort_outcome": "incomplete"}
    return c


def redelivered():
    c = dup()
    c.name, c.prefix, c.dup = "redelivery", "rid-redelivery", False
    c.attempts, c.ctl, c.lines = [], [], []
    for i in range(4):
        c.served(i, 5, 20)
    c.fault = {"cursor_put_back_to": 10, "cursor_before": 14, "cursor_after": 14, "ledger_before": "L", "ledger_after": "L",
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
               "streams_in_flight_at_fault": 1}
    if not final:
        c.inv, c.job, c.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    c.first = Cell("mixed-late", 3)
    c.first.inv, c.first.job, c.first.recs = dict(OPEN), dict(FAILED_JOB), [{"outcome": "INCOMPLETE"}]
    return c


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
        c.settings = {}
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
        for change in ({"cursor_after": 13}, {"cursor_put_back_to": 11}, {"ledger_after": "M"}, {"resets_after": 1},
                       {"cursor_put_back_to": None}):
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

    def test_a_first_launch_that_finalized_fails(self):
        c = mixed()
        c.first.inv = {"status": "RECONCILED", "final": True}
        self.assertVerdict(c, "FAIL", "before the records arrived")

    def test_requests_other_than_those_sent_are_a_harness_error(self):
        c = mixed()
        c.fault["refused_requests"] = 2
        self.assertVerdict(c, "HARNESS_ERROR", "were sent")

    def test_a_paid_run_stops_at_no_result_and_not_at_a_failure(self):
        silent, lacking = cut(), cut()
        silent.fault = {"streams_in_flight_at_fault": 1}
        lacking.drop = ["prices.json"]
        # A missed fault that also leaves the invoice in the wrong state scores FAIL, and the fault was missed all the same.
        both = mixed(final=True)
        both.fault["streams_in_flight_at_fault"] = 0
        self.assertEqual(self.verdict(both)[0], "FAIL")
        early = mixed(final=True)
        early.fault["caught_at_first_launch"] = True
        for c, want in ((cut(), 0), (cut(final=True), 0), (silent, 3), (cut(done=True), 3), (lacking, 3), (both, 3), (early, 3)):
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
        c.inv, c.lines, c.recs = {}, [], []
        self.assertVerdict(c, "FAIL", "OPEN")

    def test_witnesses_already_copied_mean_the_fault_was_not_exercised(self):
        c = replaced()
        c.fault["witnesses_in_control_api"] = 4
        self.assertVerdict(c, "NOT_EXERCISED")

    def test_a_killed_gateway_with_its_loss_row_and_an_open_invoice_passes(self):
        self.assertVerdict(killed(), "PASS")

    def test_a_killed_gateway_with_no_invoice_fails(self):
        c = killed()
        c.inv, c.lines, c.recs = {}, [], []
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
        self.assertVerdict(cut(done=True, accuracy="engine_final", final=True), "NOT_EXERCISED")

    def test_a_fault_due_after_the_streams_finished_is_a_harness_error(self):
        # The EKS run of 2026-12-13: every stream had ended with [DONE] when the fault was due.
        c = cut(done=True, accuracy="engine_final", final=True)
        c.fault = {"streams_in_flight_at_fault": 0, "harness_error": "only 0 of 2 streams were in flight"}
        self.assertVerdict(c, "HARNESS_ERROR", "only 0 of 2 streams were in flight")

    def test_fewer_streams_in_flight_than_requested_is_a_harness_error_without_the_harness_saying_so(self):
        c = cut(done=True, accuracy="engine_final", final=True)
        c.fault = {"streams_in_flight_at_fault": 1}
        self.assertVerdict(c, "HARNESS_ERROR", "1 of 2")

    def test_a_stream_that_finished_after_the_fault_is_a_harness_error(self):
        # A fault that left a stream time to reach [DONE], as a grace period longer than the stream would.
        c = cut()
        c.fault = {"streams_in_flight_at_fault": 2, "streams_done_after_fault": 1}
        self.assertVerdict(c, "HARNESS_ERROR", "1 stream")

    def test_a_timely_fault_scores_as_before(self):
        c = cut()
        c.fault = {"streams_in_flight_at_fault": 2, "streams_done_after_fault": 0}
        self.assertVerdict(c, "PASS")

    def test_a_harness_error_does_not_hide_a_billing_failure(self):
        c = cut(final=True)
        c.fault = {"streams_in_flight_at_fault": 1}
        self.assertVerdict(c, "FAIL", "carry no engine count")

    def test_a_run_with_a_harness_error_is_not_incomplete(self):
        bad = cut(name="client-cancel", cause="client_cancelled", done=True, accuracy="engine_final", final=True)
        bad.fault = {"streams_in_flight_at_fault": 0}
        with tempfile.TemporaryDirectory() as root:
            cut().save(root)
            bad.save(root)
            open(os.path.join(root, "cells.txt"), "w").write("engine-cut\nclient-cancel\n")
            self.assertEqual(score_cells.main(root), 1)
            got = json.load(open(os.path.join(root, "verdict.json")))
        self.assertEqual(got["verdict"], "HARNESS_ERROR")
        self.assertEqual(got["cells"], {"engine-cut": "PASS", "client-cancel": "HARNESS_ERROR"})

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

    def test_a_cell_without_its_gap_record_fails(self):
        c = dup()
        c.drop = ["ingest-gaps.json"]
        self.assertVerdict(c, "FAIL", "ingest-gaps.json")

    def test_a_cell_without_its_invoice_fails(self):
        c = cut(accuracy="engine_partial", final=True)
        c.drop = ["invoice.json"]
        self.assertVerdict(c, "FAIL", "invoice.json")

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


if __name__ == "__main__":
    unittest.main()
