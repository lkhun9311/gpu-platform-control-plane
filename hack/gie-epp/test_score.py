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
from contextlib import redirect_stdout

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

    def cell(self, name, arm, rows=None, stub=(), probes=(), mode="FailClose"):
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

    def score(self):
        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = score.main(["score.py", self.dir])
        text = buf.getvalue()
        return rc, json.loads(text[text.index("\n") + 1:]) if rc != 2 else text


def good_replays(run):
    rows_a = [row("A-LeastQueue", i, "gie-engines/qwen-a" if i % 2 else "gie-engines/qwen-b") for i in range(4)]
    stub_a = [line(r["requestId"], A if i % 2 else B, []) for i, r in enumerate(rows_a)]
    run.cell("A-LeastQueue", "A", rows_a, stub_a)
    rows_b = [row("B", i) for i in range(4)]
    stub_b = [line(r["requestId"], A, [A]) for r in rows_b]
    run.cell("B", "B", rows_b, stub_b)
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
        run.cell("B", "B", rows, [line("", A, [A]), line("", B, [B])])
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
        run.cell("X", "B", None, [line("probe-X-eppdown-1", A, []), line("probe-X-eppdown-hdr-1", A, [])],
                 probes, mode="FailOpen")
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
        run.cell("X", "A", None, [], [{"probe": "cancel", "id": "probe-X-cancel", "inflightAfter": "1", "msToIdle": "30000"}])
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

    def test_nearest_rank(self):
        self.assertEqual(score.pct([1, 2, 3, 4], 50), 2)
        self.assertEqual(score.pct([1, 2, 3, 4], 99), 4)
        self.assertIsNone(score.pct([], 50))


if __name__ == "__main__":
    unittest.main()
