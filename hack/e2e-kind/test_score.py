"""Tests for score.py on hand-made evidence; each case breaks one thing and checks the scorer fails on it.

    python3 -m unittest discover -s hack/e2e-kind -p 'test_*.py'
"""

import atexit
import io
import json
import os
import shutil
import sys
import tempfile
import unittest
from contextlib import redirect_stdout

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402

LABEL = "a" * 8
TENANT = "e2e"


def stream_row(rid, done=True, events=64, usage=(20, 64)):
    return {"requestId": rid, "model": "m", "httpStatus": 200, "done": done, "contentEvents": events,
            "usage": {"promptTokens": usage[0], "completionTokens": usage[1]} if usage else None,
            "finishReason": "length" if done else None, "errorEvents": [], "transportError": None}


def ledger_pair(seq, rid, outcome="completed", inp=20, out=64, events=64, tenant=TENANT):
    eid = f"entry-{seq}"
    g = {"seq": seq, "entryId": eid, "requestId": rid, "tenant": tenant, "model": "m", "status": 200,
         "outcome": outcome, "cutShort": "upstream_eof" if outcome == "cut_short" else "", "accuracy": "engine_final",
         "inputTokens": inp, "outputTokens": out, "contentEvents": events}
    p = {"entry_id": eid, "source": "gateway", "seq": seq, "request_id": rid, "tenant_id": tenant, "model": "m",
         "status": 200, "outcome": outcome, "cut_short": g["cutShort"], "accuracy": "engine_final",
         "input_tokens": inp, "output_tokens": out, "content_events": events}
    return g, p


def good():
    """Every artifact of a run that passes, as a dict of file name to content."""
    serve = [stream_row(f"s-{i}") for i in range(3)]
    recovery = [stream_row("rec-0")]
    kill_req = stream_row("kill-0", done=False, events=25, usage=None)
    polls = [{"requestId": "rv-1", "phase": "before", "status": 404},
             {"requestId": "rv-2", "phase": "until-401", "status": 404, "ms": 3.0},
             {"requestId": "rv-3", "phase": "until-401", "status": 401, "ms": 9.0},
             {"requestId": "rv-4", "phase": "after", "status": 401},
             {"requestId": "rv-5", "phase": "after", "status": 401},
             {"requestId": "rv-6", "phase": "stream", "status": 401}]
    revoke = {"revokeStatus": 200, "revokeAnswerMs": 8.0, "beforeStatus": 404, "firstUnauthorizedMs": 9.0,
              "afterStatuses": [401, 401], "polls": polls, "revokedStreamStatus": 401}
    gw, pg = [], []
    seq = 0
    for r in serve + recovery:
        seq += 1
        g, p = ledger_pair(seq, r["requestId"])
        gw.append(g)
        pg.append(p)
    for rid in ("rv-1", "rv-2", "acc-2", "acc-k1"):
        seq += 1
        g, p = ledger_pair(seq, rid, outcome="refused", inp=0, out=0, events=0)
        gw.append(g)
        pg.append(p)
    seq += 1
    g, p = ledger_pair(seq, "kill-0", outcome="cut_short", inp=0, out=0, events=25)
    gw.append(g)
    pg.append(p)
    # A probe tenant's row is in both ledgers too; it is not the workload's and must not be counted as one.
    seq += 1
    g, p = ledger_pair(seq, "", outcome="refused", inp=0, out=0, events=0, tenant="probe")
    gw.append(g)
    pg.append(p)
    rounds = [{"round": i, "revokeToRefusedMs": 10.0 + i, "issueToAcceptedMs": 1.0} for i in range(30)]
    return {
        "run.json": {"target": "kind", "cluster": "e2e-x", "tenant": TENANT, "serveCount": 3, "revokeProbes": 2,
                     "propagationRounds": 30, "killAfterEvents": 20, "killOutcome": "cut_short",
                     "mainKeyHashLabel": LABEL},
        "steps.tsv": "".join(f"{s}\t0\n" for s in score.REQUIRED_STEPS),
        "serve.jsonl": serve,
        "recovery.jsonl": recovery,
        "revoke.json": revoke,
        "kill.json": {"request": kill_req, "kill": {"exit": 0, "firedAtEvent": 20, "afterEvents": 20}},
        "kill-pods.json": {"before": ["slow-a"], "after": ["slow-b"]},
        "propagation.jsonl": rounds + [{"summary": True, "rounds": 30, "failedRounds": 0}],
        "gateway-records.json": gw,
        "pg-ledger.json": pg,
        "reconcile.json": {"matched": True, "gatewayLostRecords": 0, "conflicts": 0},
        "replay.json": {"pages": 1, "inserted": 0, "duplicates": len(gw), "conflicts": 0},
        "stub-stats.json": {"requestsServed": 3},
        "accept-main.json": {"accepted": True, "polls": [{"requestId": "acc-1", "status": 401, "ms": 0.4},
                                                         {"requestId": "acc-2", "status": 404, "ms": 50.9}]},
        "accept-kill.json": {"accepted": True, "polls": [{"requestId": "acc-k1", "status": 404, "ms": 0.4}]},
        "secret-after-issue.json": {"annotations": {}, "entries": ["sha256-" + LABEL]},
        "pg-api-keys.json": [{"key_hash_label": LABEL, "tenant_id": TENANT, "status": "revoked"}],
        "evidence-scan.json": {"gitleaksExit": 0, "scannedFiles": 30, "keyOrHashHits": 0},
        "plaintext-scan.json": {"secretDump": {"bytes": 900, "hits": 0}, "postgresDump": {"bytes": 9000, "hits": 0}},
    }


def write(files):
    d = tempfile.mkdtemp()
    atexit.register(shutil.rmtree, d, True)
    for name, content in files.items():
        if content is None:
            continue
        with open(os.path.join(d, name), "w") as f:
            if isinstance(content, str):
                f.write(content)
            elif name.endswith(".jsonl"):
                f.writelines(json.dumps(r) + "\n" for r in content)
            else:
                json.dump(content, f)
    return d


def run(files):
    results, _ = score.score(write(files))
    return {r["check"]: r for r in results}, results


class ScoreTest(unittest.TestCase):
    def assertFails(self, files, check, words=""):
        by, results = run(files)
        self.assertFalse(all(r["pass"] for r in results), "the run passed")
        self.assertIn(check, by, f"no {check} result: {results}")
        self.assertFalse(by[check]["pass"], f"{check} passed: {by[check]}")
        self.assertIn(words, by[check]["detail"])

    def test_good_run_passes(self):
        by, results = run(good())
        self.assertTrue(all(r["pass"] for r in results), results)
        self.assertEqual(len(results), len(score.CHECKS))

    def test_main_exit_code(self):
        d = write(good())
        sys.argv = ["score.py", d]
        with redirect_stdout(io.StringIO()):
            self.assertEqual(score.main(), 0)
        f = good()
        f["serve.jsonl"][0]["done"] = False
        d = write(f)
        sys.argv = ["score.py", d]
        with redirect_stdout(io.StringIO()):
            self.assertEqual(score.main(), 1)
        with open(os.path.join(d, "verdict.json")) as fh:
            self.assertEqual(json.load(fh)["verdict"], "FAIL")

    # Missing and empty artifacts.
    def test_missing_artifact(self):
        for name in ("accept-main.json", "accept-kill.json", "serve.jsonl", "pg-ledger.json", "gateway-records.json", "kill.json", "propagation.jsonl",
                     "replay.json", "stub-stats.json", "recovery.jsonl", "revoke.json", "reconcile.json"):
            f = good()
            f[name] = None
            by, _ = run(f)
            self.assertFalse(by["artifacts"]["pass"], name)

    def test_empty_jsonl(self):
        f = good()
        f["serve.jsonl"] = []
        by, _ = run(f)
        self.assertIn("artifacts", by)
        self.assertFalse(by["artifacts"]["pass"])

    def test_missing_step(self):
        f = good()
        f["steps.tsv"] = "".join(f"{s}\t0\n" for s in score.REQUIRED_STEPS if s != "replay")
        self.assertFails(f, "steps", "replay")

    def test_failed_step(self):
        f = good()
        f["steps.tsv"] += "engine-kill\t1\n"
        self.assertFails(f, "steps", "non-zero")

    def test_missing_secret_artifacts(self):
        f = good()
        f["plaintext-scan.json"] = None
        self.assertFails(f, "issue", "plaintext-scan.json")

    # Issue.
    def test_plaintext_entry_in_secret(self):
        f = good()
        f["secret-after-issue.json"]["entries"].append("unhashed-1")
        self.assertFails(f, "issue", "not hashes")

    def test_hash_absent_from_secret(self):
        f = good()
        f["secret-after-issue.json"]["entries"] = ["sha256-" + "b" * 8]
        self.assertFails(f, "issue", "not in the gateway Secret")

    def test_plaintext_hit(self):
        f = good()
        f["plaintext-scan.json"]["postgresDump"]["hits"] = 1
        self.assertFails(f, "issue", "appears")

    def test_empty_dump(self):
        f = good()
        f["plaintext-scan.json"]["secretDump"]["bytes"] = 0
        self.assertFails(f, "issue", "empty")

    def test_key_not_revoked(self):
        f = good()
        f["pg-api-keys.json"][0]["status"] = "active"
        self.assertFails(f, "issue", "not revoked")

    # Serve.
    def test_short_run(self):
        f = good()
        f["run.json"]["serveCount"] = 4
        self.assertFails(f, "serve", "planned")

    def test_stream_without_done(self):
        f = good()
        f["serve.jsonl"][1]["done"] = False
        self.assertFails(f, "serve", "[DONE]")

    def test_stream_without_usage(self):
        f = good()
        f["serve.jsonl"][1]["usage"] = None
        self.assertFails(f, "serve", "usage")

    # Ledger.
    def test_lost_row(self):
        f = good()
        f["pg-ledger.json"] = [p for p in f["pg-ledger.json"] if p["request_id"] != "s-1"]
        self.assertFails(f, "ledger", "s-1")

    def test_duplicate_row(self):
        f = good()
        dup = dict(f["pg-ledger.json"][0], entry_id="entry-dup")
        f["pg-ledger.json"].append(dup)
        self.assertFails(f, "ledger")

    def test_synthesized_row(self):
        f = good()
        g, p = ledger_pair(99, "nobody-sent-this")
        f["gateway-records.json"].append(g)
        f["pg-ledger.json"].append(p)
        self.assertFails(f, "ledger", "no request behind them")

    def test_entry_id_mismatch(self):
        f = good()
        f["pg-ledger.json"][0]["entry_id"] = "entry-other"
        self.assertFails(f, "ledger", "entry id differs")

    def test_token_mismatch_with_engine_usage(self):
        f = good()
        f["serve.jsonl"][0]["usage"]["completionTokens"] = 63
        self.assertFails(f, "ledger", "engine usage")

    def test_gateway_and_postgres_disagree(self):
        f = good()
        f["pg-ledger.json"][1]["output_tokens"] = 65
        self.assertFails(f, "ledger", "outputTokens")

    def test_refused_probe_left_a_row(self):
        f = good()
        g, p = ledger_pair(98, "rv-4", outcome="refused", inp=0, out=0, events=0)
        f["gateway-records.json"].append(g)
        f["pg-ledger.json"].append(p)
        self.assertFails(f, "ledger", "rv-4")

    def test_refused_probe_row_with_no_tenant(self):
        f = good()
        for rid in ("rv-4", "acc-1"):
            g, p = ledger_pair(96, rid, outcome="refused", inp=0, out=0, events=0, tenant="")
            g["entryId"] = p["entry_id"] = "entry-" + rid
            f["gateway-records.json"].append(g)
            f["pg-ledger.json"].append(p)
            f["replay.json"]["duplicates"] += 1
            self.assertFails(f, "ledger", rid)

    def test_probe_recorded_completed(self):
        f = good()
        for r in f["pg-ledger.json"] + f["gateway-records.json"]:
            if r.get("request_id", r.get("requestId")) == "rv-1":
                r["outcome"] = "completed"
        self.assertFails(f, "ledger", "not refused")

    def test_stub_count_differs(self):
        f = good()
        f["stub-stats.json"]["requestsServed"] = 4
        self.assertFails(f, "ledger", "stub served")

    def test_reconciliation_unmatched(self):
        f = good()
        f["reconcile.json"]["matched"] = False
        self.assertFails(f, "ledger", "reconciliation")

    def test_replay_inserted(self):
        f = good()
        f["replay.json"]["inserted"] = 1
        self.assertFails(f, "ledger", "replay")

    def test_partial_replay(self):
        f = good()
        f["replay.json"]["duplicates"] = 1
        self.assertFails(f, "ledger", "replay")

    def test_replay_that_read_nothing(self):
        f = good()
        f["replay.json"]["duplicates"] = 0
        self.assertFails(f, "ledger", "replay")

    def test_no_workload_rows(self):
        f = good()
        f["pg-ledger.json"] = [p for p in f["pg-ledger.json"] if p["tenant_id"] != TENANT]
        self.assertFails(f, "ledger", "no ledger rows")

    def test_key_never_accepted(self):
        f = good()
        f["accept-kill.json"] = {"accepted": False, "polls": [{"requestId": "acc-k1", "status": 401, "ms": 0.4}]}
        f["gateway-records.json"] = [g for g in f["gateway-records.json"] if g["requestId"] != "acc-k1"]
        f["pg-ledger.json"] = [p for p in f["pg-ledger.json"] if p["request_id"] != "acc-k1"]
        self.assertFails(f, "ledger", "never accepted")

    def test_accept_probe_without_row(self):
        f = good()
        f["pg-ledger.json"] = [p for p in f["pg-ledger.json"] if p["request_id"] != "acc-2"]
        self.assertFails(f, "ledger", "acc-2")

    def test_refused_accept_probe_with_row(self):
        f = good()
        g, p = ledger_pair(97, "acc-1", outcome="refused", inp=0, out=0, events=0)
        f["gateway-records.json"].append(g)
        f["pg-ledger.json"].append(p)
        self.assertFails(f, "ledger", "acc-1")

    # Evidence.
    def test_gitleaks_finding(self):
        f = good()
        f["evidence-scan.json"]["gitleaksExit"] = 1
        self.assertFails(f, "evidence", "gitleaks")

    def test_full_hash_in_record(self):
        f = good()
        f["evidence-scan.json"]["keyOrHashHits"] = 2
        self.assertFails(f, "evidence", "appears")

    def test_search_read_nothing(self):
        f = good()
        f["evidence-scan.json"]["scannedFiles"] = 0
        self.assertFails(f, "evidence", "read no file")

    def test_no_evidence_scan(self):
        f = good()
        f["evidence-scan.json"] = None
        self.assertFails(f, "evidence", "evidence-scan.json")

    # Revoke.
    def test_no_401(self):
        f = good()
        f["revoke.json"]["firstUnauthorizedMs"] = None
        self.assertFails(f, "revoke", "no 401")

    def test_accepted_after_first_401(self):
        f = good()
        f["revoke.json"]["afterStatuses"] = [401, 404]
        self.assertFails(f, "revoke", "after the first 401")

    def test_fewer_after_probes(self):
        f = good()
        f["revoke.json"]["afterStatuses"] = [401]
        self.assertFails(f, "revoke", "after the first 401")

    def test_key_refused_before_revoke(self):
        f = good()
        f["revoke.json"]["beforeStatus"] = 401
        self.assertFails(f, "revoke", "not accepted before")

    def test_revoked_stream_served(self):
        f = good()
        f["revoke.json"]["revokedStreamStatus"] = 200
        self.assertFails(f, "revoke", "revoked key answered")

    def test_too_few_rounds(self):
        f = good()
        f["run.json"]["propagationRounds"] = 29
        self.assertFails(f, "revoke", "at least 30")

    def test_missing_round(self):
        f = good()
        f["propagation.jsonl"] = f["propagation.jsonl"][1:]
        self.assertFails(f, "revoke", "29 of 30")

    def test_timed_out_round(self):
        f = good()
        f["propagation.jsonl"][3]["revokeToRefusedMs"] = None
        self.assertFails(f, "revoke", "1 failed")

    def test_percentiles_from_rows(self):
        _, numbers = score.score(write(good()))
        self.assertEqual(numbers["revokeToFirst401Ms"]["p50"], 24.0)
        self.assertEqual(numbers["revokeToFirst401Ms"]["max"], 39.0)
        self.assertEqual(numbers["revokeToFirst401Ms"]["n"], 30)

    # Engine kill.
    def test_kill_not_fired(self):
        f = good()
        f["kill.json"]["kill"]["exit"] = 1
        self.assertFails(f, "engine-kill", "did not run")

    def test_kill_saw_done(self):
        f = good()
        f["kill.json"]["request"]["done"] = True
        self.assertFails(f, "engine-kill", "[DONE]")

    def test_kill_before_stream(self):
        f = good()
        f["kill.json"]["request"]["httpStatus"] = 502
        self.assertFails(f, "engine-kill", "not cut mid-stream")

    def test_pod_not_replaced(self):
        f = good()
        f["kill-pods.json"]["after"] = ["slow-a"]
        self.assertFails(f, "engine-kill", "not replaced")

    def test_kill_recorded_completed(self):
        f = good()
        for r in f["pg-ledger.json"] + f["gateway-records.json"]:
            if r.get("request_id", r.get("requestId")) == "kill-0":
                r["outcome"] = "completed"
        by, _ = run(f)
        self.assertFalse(by["engine-kill"]["pass"])

    def test_kill_events_differ(self):
        f = good()
        for r in f["pg-ledger.json"]:
            if r["request_id"] == "kill-0":
                r["content_events"] = 24
        by, _ = run(f)
        self.assertFalse(by["engine-kill"]["pass"])

    def test_no_recovery(self):
        f = good()
        f["recovery.jsonl"][0]["done"] = False
        by, _ = run(f)
        self.assertFalse(by["engine-kill"]["pass"])

    def test_unreadable_field_fails(self):
        f = good()
        del f["revoke.json"]["polls"]
        self.assertFails(f, "ledger", "unreadable")

    def test_repeated_entry_id(self):
        f = good()
        for r in f["gateway-records.json"]:
            if r["requestId"] == "s-1":
                r["entryId"] = "entry-1"
        for r in f["pg-ledger.json"]:
            if r["request_id"] == "s-1":
                r["entry_id"] = "entry-1"
        self.assertFails(f, "ledger", "repeat")

    def test_served_stream_recorded_cut(self):
        f = good()
        for r in f["pg-ledger.json"] + f["gateway-records.json"]:
            if r.get("request_id", r.get("requestId")) == "s-2":
                r["outcome"] = "cut_short"
        self.assertFails(f, "ledger", "saw complete")

    def test_revoke_refused(self):
        f = good()
        f["revoke.json"]["revokeStatus"] = 500
        self.assertFails(f, "revoke", "answered 500")


if __name__ == "__main__":
    unittest.main()
