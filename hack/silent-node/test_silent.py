#!/usr/bin/env python3
"""Tests for the silent node rehearsal's scorer, watch projection and load, on synthetic evidence.

Run: python3 -B -m unittest discover -s hack/silent-node -p 'test_*.py'
"""

import contextlib
import http.server
import io
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import load  # noqa: E402
import score  # noqa: E402
import watch  # noqa: E402

T0 = 1000.0
MARK_S = 50.0


def pod(t, name, node, ready=True, deleting=False, evicted=False, kind="MODIFIED"):
    return {"t": t, "type": kind, "name": name, "uid": "u-" + name, "node": node, "ready": ready, "deleting": deleting, "evicted": evicted}


def node(t, name, ready="True", marked=False):
    return {"t": t, "type": "MODIFIED", "name": name, "uid": "u-" + name, "ready": ready, "marked": marked}


def evidence(name):
    """What a rehearsal in which every promise held would have written for one case."""
    c = score.CASES[name]
    froze = T0 + score.STEADY_S
    back = froze + 1 + c["freeze"]
    end = back + 1 + score.AFTER_S
    limit = c["limit"] or score.DEFAULT_LIMIT_S
    engines = [{"name": f"old-{i}", "uid": f"u-old-{i}", "node": f"w{i}"} for i in range(c["replicas"])]
    frozen = [f"w{i}" for i in range(c["frozen"])]
    rep = {"case": name, "limit": c["limit"], "steady_begin": T0, "freeze_begin": froze, "freeze_end": froze + 1, "return_begin": back,
           "return_end": back + 1, "window_end": end, "frozen": frozen, "engines": engines, "paused": True, "resumed": True,
           "operator_node": "cp", "client_node": "cp"}
    pods = [pod(T0 - 5, e["name"], e["node"], kind="ADDED") for e in engines]
    nodes = [node(T0 - 5, n) for n in ("cp", "w0", "w1", "w2", "w3")]
    infd = [{"t": T0 - 5, "type": "ADDED", "name": name, "uid": "i", "phase": "Ready", "silent": None, "reason": None, "message": None}]

    def says(t, reason):
        infd.append(dict(infd[0], t=t, type="MODIFIED", silent=str(reason != "EngineMoved"), reason=reason))

    noticed = c["freeze"] >= score.NOTICE_S
    # Kubernetes marks the first node at once and then holds the others back.
    marked = [] if not noticed else frozen[:1]
    ready_again = back + 5
    if noticed:
        for i, n in enumerate(frozen):
            nodes += [node(froze + MARK_S + i, n, "Unknown", n in marked), node(ready_again, n)]
            pods.append(pod(froze + MARK_S + i, f"old-{i}", n, ready=False))
        says(froze + MARK_S + 1, "EvictionNotStarted" if c["expect"] == "held" else "WaitingForNode")
    moved = marked if c["expect"] != "stay" else []
    for n in moved:
        gone = froze + MARK_S + limit
        old = "old-" + n[1:]
        pods += [pod(gone, old, n, ready=False, deleting=True, evicted=True), pod(gone + 1, "new", "w3", ready=False, kind="ADDED"),
                 pod(gone + 30, "new", "w3"), pod(ready_again, old, n, ready=False, deleting=True, evicted=True, kind="DELETED")]
        if c["expect"] == "move":
            says(gone + 1, "EngineMoved")
    if noticed:
        pods += [pod(ready_again, f"old-{i}", n) for i, n in enumerate(frozen) if n not in moved]

    streams = {"pods": pods, "nodes": nodes, "infd": infd}
    for stem, rows in streams.items():
        rows.sort(key=lambda r: r["t"])
        rows.insert(0, {"watch": score.STREAMS[stem], "start": T0 - 6})
        rows.append({"watch": score.STREAMS[stem], "end": end + 5})

    reqs, seq, t = [{"start": T0 - 2, "interval_s": 0.5, "timeout_s": 5}], 0, T0 - 2
    while t < end + 2:
        down = c["replicas"] == 1 and froze <= t < (froze + MARK_S + limit + 30 if moved else back)
        reqs.append({"seq": seq, "sent": t, "end": t + 0.01, "engine": None if down else "new" if moved and t > froze else "old-1",
                     "error": "timed out" if down else None})
        if seq % 2 == 0:
            reqs += [{"direct": "old-" + n[1:], "sent": t, "end": t + 0.01, "answered": not froze <= t < back and not (n in moved and t > back + 5),
                      "error": None} for n in frozen]
        seq, t = seq + 1, t + 0.5
    reqs.append({"end": t, "scheduled": seq, "records": seq})
    return {"rep": rep, "load": reqs, **streams}


def write(root, name, ev):
    d = os.path.join(root, name)
    os.makedirs(d)
    with open(os.path.join(d, "rep.json"), "w", encoding="utf-8") as f:
        json.dump(ev["rep"], f)
    for stem in ("load", "pods", "nodes", "infd"):
        if stem in ev:
            with open(os.path.join(d, stem + ".jsonl"), "w", encoding="utf-8") as f:
                f.writelines(json.dumps(r) + "\n" for r in ev[stem])


class Scorer(unittest.TestCase):
    def case(self, name, edit=None):
        ev = evidence(name)
        if edit:
            edit(ev)
        with tempfile.TemporaryDirectory() as root:
            write(root, name, ev)
            return score.score(root)["cases"][name]

    def no_result(self, name, why, edit):
        got = self.case(name, edit)
        self.assertEqual(got["result"], "NO RESULT", got)
        self.assertIn(why, got["why"][0])

    def fails(self, name, why, edit):
        got = self.case(name, edit)
        self.assertEqual(got["result"], "FAIL", got)
        self.assertTrue(any(why in w for w in got["why"]), got["why"])

    def test_a_rehearsal_in_which_everything_held_passes(self):
        with tempfile.TemporaryDirectory() as root:
            for name in score.CASES:
                write(root, name, evidence(name))
            got = score.score(root)
            self.assertEqual({n: r["why"] for n, r in got["cases"].items() if r["result"] != "PASS"}, {})
            self.assertEqual(got["verdict"], "PASS")
            run = subprocess.run([sys.executable, "-B", os.path.join(HERE, "score.py"), root], capture_output=True, text=True, check=False)
            self.assertEqual((run.returncode, run.stdout.splitlines()[0]), (0, "PASS"))

    def test_what_a_case_reports(self):
        got = self.case("over-1")
        self.assertEqual((got["engines_started"], got["engines_moved"], got["waited_s"]), (1, 1, [60.0]))
        self.assertEqual(got["replaced_after_mark_s"], 90.0)
        # From the mark, when the Pod stops reading as Ready, to the replacement; clients wait from the freeze itself.
        self.assertEqual(got["without_ready_engine_s"], 90.0)
        self.assertAlmostEqual(got["longest_without_answer_s"], 140.0, delta=1)
        self.assertEqual(got["failed"], 280)
        self.assertEqual(self.case("under-1")["engines_started"], 0)
        self.assertEqual(self.case("most-3")["nodes_marked"], 1)

    def test_a_case_that_was_not_run_leaves_no_verdict(self):
        with tempfile.TemporaryDirectory() as root:
            for name in list(score.CASES)[1:]:
                write(root, name, evidence(name))
            self.assertEqual(score.score(root)["verdict"], "NO RESULT")
            run = subprocess.run([sys.executable, "-B", os.path.join(HERE, "score.py"), root], capture_output=True, text=True, check=False)
            self.assertEqual(run.returncode, 2)

    def test_missing_evidence_is_no_result(self):
        for stem in ("load", "pods", "nodes", "infd"):
            with self.subTest(stem=stem):
                self.no_result("over-1", "cannot be read", lambda ev, s=stem: ev.pop(s))
                self.no_result("over-1", "is empty", lambda ev, s=stem: ev.update({s: []}))
                self.no_result("over-1", "cut short" if stem == "load" else "does not cover", lambda ev, s=stem: ev[s].pop())
        for stem, kind in score.STREAMS.items():
            with self.subTest(broken=stem):
                self.no_result("over-1", "watch broke", lambda ev, s=stem, k=kind: ev[s].append({"watch": k, "error": 1100.0}))
                self.no_result("over-1", "does not cover", lambda ev, s=stem: ev[s][-1].update(end=1100.0))
                self.no_result("over-1", "does not cover", lambda ev, s=stem: ev[s][0].update(start=T0 + 1))

    def test_a_run_that_was_not_the_case_is_no_result(self):
        def rep(**kw):
            return lambda ev: ev["rep"].update(kw)

        for why, edit in (
            ("no proof", rep(paused=False)), ("no proof", rep(resumed=None)), ("another limit", rep(limit=30)),
            ("of another case", rep(case="over-2")), ("lacks a time", rep(return_end=None)), ("lacks a time", rep(return_begin=T0)),
            ("too short", rep(steady_begin=T0 + 15)), ("another number of nodes", rep(frozen=["w0", "w1"])),
            ("held no engine", rep(frozen=["w2"])), ("on a frozen node", rep(operator_node="w0")), ("on a frozen node", rep(client_node=None)),
            ("one on each node", rep(engines=[])), ("malformed", rep(engines=[{"name": "old-0"}])),
            ("for the length", rep(freeze_begin=T0 + 19.5, freeze_end=T0 + 30)),
        ):
            with self.subTest(why=why):
                self.no_result("over-1", why, edit)

    def test_a_cluster_that_did_not_show_the_situation_is_no_result(self):
        def unmark(ev):
            for r in ev["nodes"]:
                r["marked"] = False

        def unnoticed(ev):
            for r in ev["nodes"]:
                if "ready" in r:
                    r["ready"], r["marked"] = "True", False

        def stays_away(ev):
            ev["nodes"] = [r for r in ev["nodes"] if not (r.get("name") == "w0" and r["t"] > ev["rep"]["return_end"])]

        # The node is taken out of the cluster after its return, so nothing says that it recovered.
        def deleted(ev):
            seen = [r for r in ev["nodes"] if r.get("name") == "w0"]
            ev["nodes"].insert(-1, {**seen[-1], "type": "DELETED", "t": ev["rep"]["window_end"] - 1})

        for name, why, edit in (
            ("over-1", "never marked", unmark), ("under-2", "never marked", unmark), ("most-3", "never noticed", unnoticed),
            ("over-1", "did not come back", stays_away),
            ("over-1", "did not come back", deleted),
            ("over-1", "nobody froze", lambda ev: ev["nodes"].insert(-1, node(1100.0, "w3", "Unknown"))),
            ("over-1", "not the ones recorded", lambda ev: ev["pods"].insert(2, pod(T0 - 1, "third", "w2"))),
        ):
            with self.subTest(name=name, why=why):
                self.no_result(name, why, edit)

    def test_a_load_with_holes_is_no_result(self):
        def drop(ev):
            ev["load"] = [r for r in ev["load"] if r.get("seq") != 7]

        def pause(ev):
            for r in ev["load"]:
                if r.get("seq", 0) > 100:
                    r["sent"] += 10

        def early_failure(ev):
            next(r for r in ev["load"] if r.get("seq") == 10)["error"] = "refused"

        def not_asked(ev):
            ev["load"] = [r for r in ev["load"] if "direct" not in r]

        # The first question after the return went unanswered and nobody asked again, so the engine may still be answering.
        def asked_once(ev):
            back = ev["rep"]["return_end"]
            late = [r for r in ev["load"] if "direct" in r and r["sent"] >= back]
            late[0]["answered"] = False
            ev["load"] = [r for r in ev["load"] if r not in late[1:]]

        for why, edit in (("requests are missing", drop), ("does not cover the case", pause), ("before the freeze", early_failure),
                          ("at its own address", not_asked), ("until the case ended", asked_once)):
            with self.subTest(why=why):
                self.no_result("over-1", why, edit)

    def test_an_engine_moved_too_soon_fails(self):
        for name in ("short-1", "under-1", "under-2"):
            with self.subTest(name=name):
                self.fails(name, "within the limit", lambda ev: ev["pods"].insert(-1, pod(1090.0, "new", "w3", kind="ADDED")))

    def test_a_wait_of_another_length_fails(self):
        def shift(by):
            def edit(ev):
                for r in ev["pods"]:
                    if r.get("evicted") and r["type"] != "DELETED":
                        r["t"] += by
                ev["pods"][1:-1] = sorted(ev["pods"][1:-1], key=lambda r: r["t"])
            return edit

        self.fails("over-1", "did not wait for the limit", shift(-10))
        self.fails("over-1", "did not wait for the limit", shift(20))

    def test_a_replacement_that_is_late_or_missing_fails(self):
        def late(ev):
            next(r for r in ev["pods"] if r.get("name") == "new" and r["ready"])["t"] += 40
            ev["pods"][1:-1] = sorted(ev["pods"][1:-1], key=lambda r: r["t"])

        def missing(ev):
            ev["pods"] = [r for r in ev["pods"] if r.get("name") != "new"]

        self.fails("over-1", "not Ready within the limit", late)
        self.fails("over-1", "one engine for each replica", missing)

    def test_an_engine_nobody_moved_fails(self):
        def left(ev):
            ev["pods"] = [r for r in ev["pods"] if r.get("name") != "new" and not r.get("evicted")]
            ev["pods"].insert(-1, pod(ev["rep"]["return_end"] + 4, "old-0", "w0"))

        self.fails("over-2", "not exactly the engines", left)

    def test_two_engines_for_one_replica_fail(self):
        def answers_clients(ev):
            next(r for r in ev["load"] if "seq" in r and r["sent"] > ev["rep"]["return_end"] + 2)["engine"] = "old-0"

        def answers_directly(ev):
            for r in ev["load"]:
                if "direct" in r and r["sent"] > ev["rep"]["return_end"]:
                    r["answered"] = True

        def stays(ev):
            ev["pods"] = [r for r in ev["pods"] if r.get("type") != "DELETED"]

        self.fails("over-1", "answered clients again", answers_clients)
        self.fails("over-1", "still answering beside", answers_directly)

        # The load goes on after the case, and what is answered then belongs to no case.
        def answers_after(ev):
            t = ev["rep"]["window_end"] + 1
            ev["load"].insert(-1, {"direct": "old-0", "sent": t, "end": t + 0.01, "answered": True, "error": None})
        self.assertEqual(self.case("over-1", answers_after), self.case("over-1"))
        self.fails("over-1", "one engine for each replica", stays)

    def test_a_deletion_that_was_no_eviction_fails(self):
        def by_hand(ev):
            for r in ev["pods"]:
                r["evicted"] = False

        self.fails("over-1", "other than the eviction", by_hand)

    def test_nothing_held_back_fails(self):
        def all_marked(ev):
            for r in ev["nodes"]:
                if r.get("ready") == "Unknown":
                    r["marked"] = True

        def silent_status(ev):
            ev["infd"] = [r for r in ev["infd"] if r.get("reason") != "EvictionNotStarted"]

        def after_the_return(ev):
            ev["nodes"].insert(-1, node(ev["rep"]["return_end"] + 3, "w1", "Unknown", True))
            ev["nodes"].insert(-1, node(ev["rep"]["return_end"] + 5, "w1"))

        self.fails("most-3", "held nothing back", all_marked)
        self.fails("most-3", "held back", silent_status)
        self.assertEqual(self.case("most-3", after_the_return)["result"], "PASS")

    def test_a_status_that_kept_quiet_fails(self):
        for name, reason in (("over-1", "EngineMoved"), ("over-1", "WaitingForNode"), ("under-1", "WaitingForNode")):
            with self.subTest(name=name, reason=reason):
                self.fails(name, "the status", lambda ev, r=reason: ev.update(infd=[x for x in ev["infd"] if x.get("reason") != r]))


class Watch(unittest.TestCase):
    def feed(self, text, kind):
        run = subprocess.run([sys.executable, "-B", os.path.join(HERE, "watch.py"), kind], input=text, capture_output=True, text=True, check=True)
        return [json.loads(line) for line in run.stdout.splitlines()]

    def test_events_are_projected_however_they_are_printed(self):
        o = {"metadata": {"name": "p", "uid": "u", "deletionTimestamp": "x"}, "spec": {"nodeName": "w0"}, "status": {"conditions": [
            {"type": "Ready", "status": "False"}, {"type": "DisruptionTarget", "status": "True", "reason": "DeletionByTaintManager"}]}}
        for indent in (None, 4):
            rows = self.feed(2 * (json.dumps({"type": "MODIFIED", "object": o}, indent=indent) + "\n"), "pod")
            self.assertEqual([sorted(set(r) - {"t"}) for r in (rows[0], rows[-1])], [["start", "watch"], ["end", "watch"]])
            self.assertEqual(len(rows), 4)
            want = {"type": "MODIFIED", "name": "p", "uid": "u", "node": "w0", "ready": False, "deleting": True, "evicted": True}
            self.assertEqual({k: v for k, v in rows[1].items() if k != "t"}, want)

    def test_only_an_eviction_taint_marks_a_node(self):
        def marked(key, effect):
            return watch.project("node", {"object": {"spec": {"taints": [{"key": key, "effect": effect}]}}})["marked"]

        self.assertTrue(marked("node.kubernetes.io/unreachable", "NoExecute"))
        self.assertFalse(marked("node.kubernetes.io/unreachable", "NoSchedule"))
        self.assertFalse(marked("nvidia.com/gpu", "NoExecute"))

    def test_a_cut_or_broken_stream_never_ends_cleanly(self):
        self.assertIn("error", self.feed('{\n    "type": "ADDED",\n', "pod")[-1])
        broken = self.feed(json.dumps({"type": "ERROR", "object": {"message": "too old"}}) + "\n", "pod")
        self.assertEqual(broken[1]["why"], "too old")
        self.assertIn("error", broken[1])


class Load(unittest.TestCase):
    def test_every_request_ends_in_one_record(self):
        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                raw = b'{"engine": "a"}'
                self.send_response(200)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, *args):
                pass

        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as srv:
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            url = f"http://127.0.0.1:{srv.server_port}/"
            out, argv = io.StringIO(), sys.argv
            sys.argv = ["load.py", "--url", url, "--duration-s", "1", "--interval-s", "0.1", "--direct", "a=" + url, "--direct", "b=" + url]
            try:
                with contextlib.redirect_stdout(out):
                    load.main()
            finally:
                sys.argv = argv
                srv.shutdown()
        rows = [json.loads(line) for line in out.getvalue().splitlines()]
        reqs = [r for r in rows if "seq" in r]
        self.assertEqual((rows[-1]["scheduled"], rows[-1]["records"], len(reqs)), (10, 10, 10))
        self.assertEqual({(r["engine"], r["error"]) for r in reqs}, {("a", None)})
        # The same address answered as engine a, so engine b is not taken for answering.
        self.assertEqual({(r["direct"], r["answered"]) for r in rows if "direct" in r}, {("a", True), ("b", False)})

    def test_a_request_that_fails_or_hangs_says_so(self):
        engine, error = load.ask("http://127.0.0.1:1/", 1)
        self.assertIsNone(engine)
        self.assertIn("URLError", error)
        with http.server.HTTPServer(("127.0.0.1", 0), http.server.BaseHTTPRequestHandler) as deaf:
            engine, error = load.ask(f"http://127.0.0.1:{deaf.server_port}/", 0.3)
        self.assertIsNone(engine)
        self.assertTrue(error)


class Runner(unittest.TestCase):
    def test_the_runner_reads_the_cases_the_scorer_registered(self):
        run = subprocess.run([sys.executable, "-B", os.path.join(HERE, "score.py"), "--cases"], capture_output=True, text=True, check=True)
        want = [[n, str(c["replicas"]), str(c["limit"]), str(c["freeze"]), str(c["frozen"])] for n, c in score.CASES.items()]
        self.assertEqual([line.split() for line in run.stdout.splitlines()], want)

    def test_most_nodes_are_enough_for_kubernetes_to_hold_back(self):
        with open(os.path.join(HERE, "kind-config.yaml"), encoding="utf-8") as f:
            nodes = f.read().count("- role:")
        frozen = score.CASES["most-3"]["frozen"]
        self.assertGreater(frozen, 2)
        self.assertGreaterEqual(frozen / nodes, 0.55)
        # In every other case Kubernetes must not hold back, or the limit would not be what is measured.
        self.assertTrue(all(c["frozen"] <= 2 for n, c in score.CASES.items() if n != "most-3"))

    def test_the_runner_refuses_the_shared_cluster_before_it_does_anything(self):
        env = dict(os.environ, CLUSTER="platform", OUT=os.path.join(tempfile.gettempdir(), "silent-node-refused"))
        run = subprocess.run(["bash", os.path.join(HERE, "rehearse-kind.sh")], env=env, capture_output=True, text=True, check=False)
        self.assertEqual(run.returncode, 2)
        self.assertIn("never uses the cluster named platform", run.stderr)
        self.assertFalse(os.path.exists(env["OUT"]))


if __name__ == "__main__":
    unittest.main()
