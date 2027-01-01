"""Tests for score.py on hand-made evidence; each case breaks one criterion and checks the scorer says so.

    python3 -m unittest hack/gie-epp/test_score.py
"""

import atexit
import io
import json
import os
import shutil
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402

A, B = "10.244.1.5:8000", "10.244.1.6:8000"
IPS = {"gie-engines/qwen-a": A, "gie-engines/qwen-b": B}


def row(cell, i, backend=None, sha="h", status=200):
    return {"index": i, "requestId": f"study-{cell}-{i}", "httpStatus": status, "streamTerminated": status == 200,
            "outputTokens": 64, "finishReason": "length", "outputSHA256": sha, "routedBackend": backend,
            "sendUnixNanos": 1_000_000_000, "firstTokenUnixNanos": 1_000_000_000 + (i + 1) * 1_000_000,
            "clock": {"sendNanos": 0, "firstContentNanos": (i + 1) * 1_000_000}, "contentGapsMicros": [5000, 6000]}


def line(rid, self_, dest, t=1):
    return json.dumps({"stubRequest": {"requestId": rid, "destination": dest, "self": self_, "unixNanos": t}})


class Run:
    """A run directory built cell by cell."""

    def __init__(self):
        self.dir = tempfile.mkdtemp()
        atexit.register(shutil.rmtree, self.dir, True)

    def cell(self, name, arm, rows=None, stub=(), probes=(), mode="FailClose", stats=True):
        d = os.path.join(self.dir, "cells", name)
        os.makedirs(d)
        with open(os.path.join(d, "cell.json"), "w") as f:
            json.dump({"cell": name, "arm": arm, "failureMode": mode, "armReadyMs": 1, "ips": IPS}, f)
        if rows is not None:
            with open(os.path.join(d, "raw.jsonl"), "w") as f:
                f.writelines(json.dumps(r) + "\n" for r in rows)
        with open(os.path.join(d, "stub-qwen-a-x.log"), "w") as f:
            f.write("stub backend listening on :8000\n")
            f.writelines(s + "\n" for s in stub)
        if probes:
            with open(os.path.join(d, "probes.jsonl"), "w") as f:
                f.writelines(json.dumps(p) + "\n" for p in probes)
        if stats and rows is not None:
            with open(os.path.join(d, "stats.jsonl"), "w") as f:
                f.write(json.dumps({"t": 1, "node": "w", "stats": []}) + "\n")

    def score(self, *args):
        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = score.main(["score.py", self.dir, *args])
        text = buf.getvalue()
        return rc, json.loads(text[text.index("\n") + 1:]) if rc != 2 else text


def clean_probes(name, arm, fail_open=False):
    """Every probe rehearse-kind.sh runs for such a cell, each with a passing result, and the stub lines they need."""
    pre, dest = f"probe-{name}", (lambda e: [] if arm == "A" else [e])
    new = "10.244.1.9:8000"
    probes = [{"probe": "isolation", "target": A, "outside": "000", "inside": "200"},
              {"probe": "header", "id": f"{pre}-hdr-out-1", "injected": score.NOT_IN_POOL, "code": "200", "done": "1"}]
    lines = [line(f"{pre}-hdr-out-1", A, dest(A))]
    if arm != "A":
        probes += [{"probe": "epp-gone", "gone": "1", "pods": "0", "endpoints": "0"},
                   {"probe": "epp-down", "id": f"{pre}-eppdown-1", "code": "503", "done": "0"},
                   {"probe": "epp-recover", "recovered": "1", "rolloutComplete": "1", "rollout": "1", "ready": "1",
                    "endpoints": "1", "ms": "900", "lastId": f"{pre}-epprecover-3"}]
        lines.append(line(f"{pre}-epprecover-3", A, [A]))
    if not fail_open:
        probes += [{"probe": "recreate", "oldIp": "10.244.1.7", "newIp": "10.244.1.9", "deletedAtNs": "5"},
                   {"probe": "old-pod-log", "pod": "qwen-b-1", "deleted": "1", "followerExit": "0"},
                   {"probe": "churn", "id": f"{pre}-churn-1", "code": "200", "done": "1"},
                   {"probe": "after-recreate", "id": f"{pre}-after-1", "code": "200", "done": "1"},
                   {"probe": "cancel", "id": f"{pre}-cancel", "code": "200", "inflightAfter": "0", "msToIdle": "300"},
                   {"probe": "long-stream", "id": f"{pre}-long", "code": "200", "done": "1", "secs": "61"}]
        lines += [line(f"{pre}-after-1", new, dest(new), 9), line(f"{pre}-cancel", A, dest(A))]
    return probes, lines


def good_replays(run):
    rows_a = [row("A-LeastQueue", i, "gie-engines/qwen-a" if i % 2 else "gie-engines/qwen-b") for i in range(4)]
    stub_a = [line(r["requestId"], A if i % 2 else B, []) for i, r in enumerate(rows_a)]
    pa, la = clean_probes("A-LeastQueue", "A")
    run.cell("A-LeastQueue", "A", rows_a, stub_a + la, pa)
    rows_b = [row("B", i) for i in range(4)]
    stub_b = [line(r["requestId"], A, [A]) for r in rows_b]
    pb, lb = clean_probes("B", "B")
    run.cell("B", "B", rows_b, stub_b + lb, pb)
    return rows_a, rows_b


class ScoreTest(unittest.TestCase):
    def test_clean_run_passes(self):
        run = Run()
        good_replays(run)
        rc, out = run.score()
        self.assertEqual(rc, 0, out)
        self.assertEqual(out["cells"]["B"]["routing"]["verdict"], "pass")
        self.assertEqual(out["sseIdentity"]["verdict"], "pass")
        self.assertEqual(out["cells"]["B"]["latency"]["firstContentMs"]["p50"], 2.0)

    def test_request_reaching_another_engine_than_the_picker_named_fails(self):
        run = Run()
        rows = [row("B", i) for i in range(2)]
        run.cell("B", "B", rows, [line(rows[0]["requestId"], A, [A]), line(rows[1]["requestId"], A, [B])])
        run.cell("C", "C", [row("C", i) for i in range(2)], [line(f"study-C-{i}", B, [B]) for i in range(2)])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["B"]["routing"]["wrongEndpoint"], 1)

    def test_arm_a_checks_the_gateways_own_choice(self):
        run = Run()
        rows = [row("A-LeastQueue", 0, "gie-engines/qwen-a")]
        run.cell("A-LeastQueue", "A", rows, [line(rows[0]["requestId"], B, [])])
        rc, out = run.score()
        self.assertEqual(out["cells"]["A-LeastQueue"]["routing"]["wrongEndpoint"], 1)

    def test_request_ids_lost_on_the_way_are_unverifiable_not_a_pass(self):
        run = Run()
        rows = [row("B", i) for i in range(2)]
        run.cell("B", "B", rows, [line("48080cf0-6e01-4fef-95fe-b2fdd3780da5", A, [A]), line("", B, [B])])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["B"]["routing"]["verdict"], "unverifiable")

    def test_a_request_seen_twice_fails(self):
        run = Run()
        rows = [row("B", 0)]
        run.cell("B", "B", rows, [line(rows[0]["requestId"], A, [A], 1), line(rows[0]["requestId"], B, [B], 2)])
        _, out = run.score()
        self.assertEqual(out["cells"]["B"]["routing"]["seenTwice"], 1)

    def test_repeated_log_saves_are_not_duplicates(self):
        run = Run()
        good_replays(run)
        d = os.path.join(run.dir, "cells", "B")
        with open(os.path.join(d, "stub-qwen-a-x.log")) as f, open(os.path.join(d, "stub-qwen-a-y.log"), "w") as g:
            g.write(f.read())
        rc, _ = run.score()
        self.assertEqual(rc, 0)

    def test_different_events_between_arms_fail(self):
        run = Run()
        good_replays(run)
        rows = [row("C", i, sha="other" if i == 2 else "h") for i in range(4)]
        run.cell("C", "C", rows, [line(r["requestId"], B, [B]) for r in rows])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["sseIdentity"]["indicesDiffering"]["C"], 1)

    def test_fail_closed_epp_down_must_reach_nothing(self):
        run = Run()
        good_replays(run)
        probes = [{"probe": "epp-down", "id": "probe-X-eppdown-1", "code": "503", "secs": "0.1", "done": "0"},
                  {"probe": "epp-down", "id": "probe-X-eppdown-2", "code": "200", "secs": "0.1", "done": "1"}]
        run.cell("X", "B", None, [line("probe-X-eppdown-2", A, [])], probes)
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["probes"]["eppDown"]["verdict"], "fail")

    def test_fail_open_is_recorded_unless_the_caller_chose_the_engine(self):
        run = Run()
        good_replays(run)
        probes = [{"probe": "epp-down", "id": "probe-X-eppdown-1", "code": "200", "done": "1"},
                  {"probe": "epp-down", "id": "probe-X-eppdown-hdr-1", "code": "200", "done": "1", "injected": B}]
        rest, rest_lines = clean_probes("X", "B", fail_open=True)
        rest = [p for p in rest if p["probe"] != "epp-down"]
        run.cell("X", "B", None, [line("probe-X-eppdown-1", A, []), line("probe-X-eppdown-hdr-1", A, [])] + rest_lines,
                 probes + rest, mode="FailOpen")
        rc, out = run.score()
        self.assertEqual(out["cells"]["X"]["probes"]["eppDown"]["verdict"], "recorded")
        self.assertEqual(rc, 0)
        run2 = Run()
        good_replays(run2)
        run2.cell("X", "B", None, [line("probe-X-eppdown-hdr-1", B, [B])], probes[1:], mode="FailOpen")
        rc, out = run2.score()
        self.assertEqual(out["cells"]["X"]["probes"]["eppDown"]["verdict"], "fail")

    def test_caller_header_and_isolation(self):
        run = Run()
        good_replays(run)
        probes = [{"probe": "isolation", "target": A, "outside": "000", "inside": "200"},
                  {"probe": "isolation", "target": "gie-proxy", "outside": "200", "inside": "200"},
                  {"probe": "header", "id": "probe-X-hdr-out-1", "injected": score.NOT_IN_POOL, "code": "200", "done": "1"}]
        run.cell("X", "C", None, [line("probe-X-hdr-out-1", A, [A])], probes)
        _, out = run.score()
        p = out["cells"]["X"]["probes"]
        self.assertEqual(p["isolation"]["notIsolatedOrDead"], ["gie-proxy"])
        self.assertEqual(p["callerHeader"]["verdict"], "pass")

    def test_cancel_that_leaves_a_stub_busy_fails(self):
        run = Run()
        good_replays(run)
        run.cell("X", "A", None, [line("probe-X-cancel", A, [])],
                 [{"probe": "cancel", "id": "probe-X-cancel", "code": "200", "inflightAfter": "1", "msToIdle": "30000"}])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["probes"]["clientCancel"]["verdict"], "fail")

    def test_overhead_sums_containers_and_takes_cpu_deltas(self):
        def st(cid, pod, cpu, mem, ns="gie-engines"):
            return {"attributes": {"id": cid, "labels": {"io.kubernetes.pod.namespace": ns, "io.kubernetes.pod.name": pod}},
                    "cpu": {"usageCoreNanoSeconds": {"value": str(cpu)}}, "memory": {"workingSetBytes": {"value": str(mem)}}}
        samples = [{"t": 1, "node": "w", "stats": [st("e1", "gie-b-epp-1", 0, 2**20), st("p1", "gie-b-proxy-1", 5, 2**20)]},
                   {"t": 2, "node": "w", "stats": [st("e1", "gie-b-epp-1", 2 * 10**9, 3 * 2**20),
                                                   st("x", "kube-proxy", 9, 9, ns="kube-system")]}]
        o = score.overhead(samples)
        self.assertEqual(o["epp"], {"cpuSeconds": 2.0, "peakWorkingSetMiB": 3.0})
        self.assertNotIn(None, o)
        with self.assertRaises(score.Unscorable):
            score.overhead(samples + [{"t": 3, "node": "w", "stats": [st("e1", "gie-b-epp-1", 1, 1)]}])

    def test_missing_probes_are_unverifiable_not_skipped(self):
        run = Run()
        rows_a, _ = good_replays(run)
        os.remove(os.path.join(run.dir, "cells", "B", "probes.jsonl"))
        rc, out = run.score()
        self.assertEqual(rc, 1)
        p = out["cells"]["B"]["probes"]
        self.assertEqual(p["eppDown"]["verdict"], "unverifiable")
        self.assertEqual(p["isolation"]["verdict"], "unverifiable")
        self.assertEqual(out["cells"]["A-LeastQueue"]["probes"]["clientCancel"]["verdict"], "pass")
        self.assertNotIn("eppDown", out["cells"]["A-LeastQueue"]["probes"])

    def test_cancel_of_a_refused_request_proves_nothing(self):
        run = Run()
        good_replays(run)
        run.cell("X", "A", None, [], [{"probe": "cancel", "id": "probe-X-cancel", "code": "503", "inflightAfter": "0", "msToIdle": "1"}])
        _, out = run.score()
        self.assertEqual(out["cells"]["X"]["probes"]["clientCancel"]["verdict"], "unverifiable")

    def test_endpoints_without_a_port_are_refused(self):
        run = Run()
        good_replays(run)
        path = os.path.join(run.dir, "cells", "B", "cell.json")
        with open(path) as f:
            c = json.load(f)
        c["ips"] = {k: v.rsplit(":", 1)[0] for k, v in c["ips"].items()}
        with open(path, "w") as f:
            json.dump(c, f)
        rc, out = run.score()
        self.assertEqual(rc, 2)
        self.assertIn("not address:port", out)

    def test_recreate_with_a_cut_off_old_log_is_unverifiable(self):
        run = Run()
        good_replays(run)
        p, ls = clean_probes("X", "A")
        p = [dict(q, followerExit="124") if q["probe"] == "old-pod-log" else q for q in p]
        run.cell("X", "A", None, ls, p)
        _, out = run.score()
        self.assertEqual(out["cells"]["X"]["probes"]["endpointRecreate"]["verdict"], "unverifiable")

    def test_probe_ids_replaced_by_a_proxy_make_arrival_counts_unverifiable(self):
        run = Run()
        good_replays(run)
        p, _ = clean_probes("X", "B", fail_open=True)
        p = [dict(q, code="200", done="1") if q["probe"] == "epp-down" else q for q in p]
        run.cell("X", "B", None, [line("48080cf0-6e01-4fef-95fe-b2fdd3780da5", A, [A])], p, mode="FailOpen")
        _, out = run.score()
        probes = out["cells"]["X"]["probes"]
        self.assertEqual(probes["eppDown"]["verdict"], "unverifiable")
        self.assertEqual(probes["callerHeader"]["verdict"], "unverifiable")

    def test_fail_open_recovery_needs_the_pickers_destination(self):
        run = Run()
        good_replays(run)
        p, ls = clean_probes("X", "B", fail_open=True)
        ls = [line("probe-X-epprecover-3", A, []) if "epprecover" in l else l for l in ls]
        run.cell("X", "B", None, ls, p, mode="FailOpen")
        _, out = run.score()
        self.assertEqual(out["cells"]["X"]["probes"]["eppRecovery"]["verdict"], "unverifiable")
        self.assertEqual(out["cells"]["B"]["probes"]["eppRecovery"]["verdict"], "recorded")

    def test_a_replay_cell_without_rows_is_unverifiable(self):
        run = Run()
        good_replays(run)
        p, ls = clean_probes("C", "C")
        run.cell("C", "C", None, ls, p)
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["C"]["routing"]["verdict"], "unverifiable")

    def _cell_x(self, run, edit, arm="B", mode="FailClose"):
        """Adds a cell X built from clean_probes, with edit applied to its probe records."""
        p, ls = clean_probes("X", arm, fail_open=mode == "FailOpen")
        run.cell("X", arm, None, ls, edit(p), mode=mode)

    def test_epp_still_present_after_stop_fails_the_cell(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: [dict(q, gone="0", pods="1") if q["probe"] == "epp-gone" else q for q in p])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["probes"]["eppGone"]["verdict"], "fail")

    def test_epp_gone_probe_missing_is_not_a_pass(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: [q for q in p if q["probe"] != "epp-gone"])
        _, out = run.score()
        self.assertEqual(out["cells"]["X"]["probes"]["eppGone"]["verdict"], "unverifiable")

    def test_recovery_without_a_complete_rollout_fails(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: [dict(q, rolloutComplete="0") if q["probe"] == "epp-recover" else q for q in p])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["probes"]["eppRecovery"]["verdict"], "fail")

    def test_an_exec_failure_aborts_the_cell_and_is_not_a_service_failure(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: p + [{"probe": "churn", "id": "probe-X-churn-2", "code": "infra", "done": "0"}])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        cell = out["cells"]["X"]
        self.assertEqual(cell["evidence"]["verdict"], "incomplete")
        self.assertEqual(cell["evidence"]["infraFailureRecords"], 1)
        for name, r in cell["probes"].items():
            self.assertEqual(r["verdict"], "incomplete", name)

    def test_an_exec_failure_on_the_isolation_probe_is_not_a_refused_target(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: [dict(q, outside="infra") if q["probe"] == "isolation" else q for q in p])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["probes"]["isolation"]["verdict"], "incomplete")

    def test_missing_stats_make_the_cell_incomplete(self):
        run = Run()
        good_replays(run)
        os.remove(os.path.join(run.dir, "cells", "B", "stats.jsonl"))
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["B"]["evidence"]["verdict"], "incomplete")
        self.assertIn("stats.jsonl is missing or empty", out["cells"]["B"]["evidence"]["missing"])

    def test_empty_stats_make_the_cell_incomplete(self):
        run = Run()
        good_replays(run)
        with open(os.path.join(run.dir, "cells", "B", "stats.jsonl"), "w"):
            pass
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["B"]["evidence"]["verdict"], "incomplete")

    def test_no_request_after_the_replacement_is_incomplete_not_a_pass(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: [q for q in p if q["probe"] != "after-recreate"], arm="A")
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["probes"]["endpointRecreate"]["verdict"], "incomplete")

    def test_a_log_that_could_not_be_saved_makes_the_cell_incomplete(self):
        run = Run()
        good_replays(run)
        with open(os.path.join(run.dir, "cells", "B", "log-save-failures"), "w") as f:
            f.write("stub-qwen-b\n")
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["B"]["evidence"]["verdict"], "incomplete")

    def test_an_empty_replay_file_makes_the_cell_incomplete(self):
        run = Run()
        good_replays(run)
        with open(os.path.join(run.dir, "cells", "B", "raw.jsonl"), "w"):
            pass
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertIn("raw.jsonl is missing or empty", out["cells"]["B"]["evidence"]["missing"])

    def test_an_exec_failure_in_an_early_recovery_attempt_is_not_hidden_by_a_later_success(self):
        run = Run()
        good_replays(run)
        self._cell_x(run, lambda p: [dict(q, execFailures="infra") if q["probe"] == "epp-recover" else q for q in p])
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["cells"]["X"]["evidence"]["infraFailureRecords"], 1)

    def test_one_completed_row_among_failures_does_not_pass_routing(self):
        run = Run()
        rows_a, rows_b = good_replays(run)
        d = os.path.join(run.dir, "cells", "B", "raw.jsonl")
        failed = [rows_b[0]] + [row("B", i, status=503) for i in range(1, 4)]
        with open(d, "w") as f:
            f.writelines(json.dumps(r) + "\n" for r in failed)
        rc, out = run.score()
        self.assertEqual(rc, 1)
        routing = out["cells"]["B"]["routing"]
        self.assertEqual((routing["verdict"], routing["okRows"], routing["rows"]), ("fail", 1, 4))

    def test_the_same_failure_in_every_arm_is_not_an_identical_stream(self):
        run = Run()
        good_replays(run)
        for name in ("A-LeastQueue", "B"):
            d = os.path.join(run.dir, "cells", name, "raw.jsonl")
            with open(d) as f:
                rows = [json.loads(x) for x in f]
            rows[2] = row(name, 2, status=503)
            with open(d, "w") as f:
                f.writelines(json.dumps(r) + "\n" for r in rows)
        rc, out = run.score()
        self.assertEqual(rc, 1)
        self.assertEqual(out["sseIdentity"]["verdict"], "fail")
        self.assertEqual(out["sseIdentity"]["indicesDiffering"], {"B": 1})

    # Mutation that turns it red: compare the rows of an index without counting them.
    def test_a_failed_row_beside_a_good_one_of_its_index_is_not_an_identical_stream(self):
        good = [row("A-LeastQueue", 0), row("A-LeastQueue", 1)]
        mine = [row("B", 0), row("B", 1)]
        bad = dict(mine[1], httpStatus=503)
        self.assertEqual(score.score_sse([("A-LeastQueue", good), ("B", mine)])["verdict"], "pass")
        out = score.score_sse([("A-LeastQueue", good), ("B", mine + [bad])])
        self.assertEqual((out["verdict"], out["indicesDiffering"]["B"]), ("fail", 1))

    def test_a_complete_cell_reports_complete_evidence(self):
        run = Run()
        good_replays(run)
        _, out = run.score()
        self.assertEqual(out["cells"]["B"]["evidence"], {"verdict": "pass"})

    def test_nearest_rank(self):
        self.assertEqual(score.pct([1, 2, 3, 4], 50), 2)
        self.assertEqual(score.pct([1, 2, 3, 4], 99), 4)
        self.assertIsNone(score.pct([], 50))


class RequiredCells(unittest.TestCase):
    def test_a_study_without_a_required_cell_fails(self):
        run = Run()
        good_replays(run)
        rc, out = run.score("--require", "A-LeastQueue,B,B-failopen")
        self.assertEqual(rc, 1)
        self.assertEqual(out["requiredCells"], {"verdict": "fail", "required": ["A-LeastQueue", "B", "B-failopen"], "missing": ["B-failopen"]})

    def test_a_study_with_every_required_cell_passes(self):
        run = Run()
        good_replays(run)
        rc, out = run.score("--require", "A-LeastQueue,B")
        self.assertEqual((rc, out["requiredCells"]["missing"]), (0, []), out)

    def test_a_one_arm_run_still_scores_and_names_what_it_left_out(self):
        run = Run()
        good_replays(run)
        rc, out = run.score()
        self.assertEqual(rc, 0, out)
        self.assertNotIn("requiredCells", out)
        self.assertEqual(out["absentNotRequired"], ["A-PrefixAffinity", "B-failopen", "C", "C-failopen"])

    def test_a_list_that_names_no_cell_is_a_usage_error(self):
        run = Run()
        good_replays(run)
        for args in (["--require"], ["--require", ""], ["--require", "B,,C"], ["--other", "B"]):
            with self.subTest(args=args), redirect_stderr(io.StringIO()), redirect_stdout(io.StringIO()):
                self.assertEqual(score.main(["score.py", run.dir, *args]), 2)


class PublishedRuns(unittest.TestCase):
    """The verdict file each published run is read by is what the scorer prints from the committed rows."""

    RUNS = {"20261205T050253Z": "verdict-rescored-20261223.txt", "20261205T060757Z": "verdict-rescored-20261228.txt",
            "20261206T020755Z": "verdict.txt"}

    def test_each_run_rescored_matches_its_verdict_file(self):
        here = os.path.dirname(os.path.abspath(__file__))
        for name, verdict in self.RUNS.items():
            run = os.path.join(here, "runs", name)
            buf = io.StringIO()
            with redirect_stdout(buf):
                rc = score.main(["score.py", run])
            with open(os.path.join(run, verdict)) as f:
                self.assertEqual(buf.getvalue(), f.read(), name)
            self.assertEqual(rc, 1, name)


if __name__ == "__main__":
    unittest.main()
