#!/usr/bin/env python3
"""Tests of the detection layer over the tenant boundary suites (detect/).

The audit events come from testdata/audit-sample.jsonl, written by a real kube-apiserver 1.37.0 under detect/audit-policy.yaml, because an
event shaped by hand would only show that the rules match my idea of one.
The refusals come from the archived run of 2026-12-04.
No test creates a cluster: kind, docker and kubectl are stubs.
"""
import copy
import datetime
import importlib.util
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
DETECT = os.path.join(HERE, "detect")
RUN = "0123456789abcdef"


def load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(DETECT, name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


detector, score, protections = load("detector"), load("score"), load("protections")
with open(os.path.join(DETECT, "testdata", "audit-sample.jsonl")) as _f:
    SAMPLE = [json.loads(line) for line in _f]


def sample(marker, verb, resource="mltrainingjobs"):
    """One real event, by the attempt that made it; "" is an administrator's."""
    for e in SAMPLE:
        uid = (e.get("impersonatedUser") or {}).get("uid", "")
        if uid.split("/")[-1] == marker and e["verb"] == verb and e["objectRef"]["resource"] == resource:
            return copy.deepcopy(e)
    raise KeyError((marker, verb, resource))


FORBIDDEN = sample("create-pod", "create", "pods")
DENIED = sample("tenant-fences", "patch")
FOREIGN = sample("foreign-queue", "create")
ORDINARY = sample("quiet", "create")
ADMIN = sample("", "create", "pods")
BY_RULE = {"tenant-forbidden": FORBIDDEN, "tenant-policy-denied": DENIED, "tenant-foreign-queue": FOREIGN, None: ORDINARY}


def stamp(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")


def event(base, marker, at, verb=None):
    e = copy.deepcopy(base)
    e["impersonatedUser"]["uid"] = f"{RUN}/{marker}"
    e["requestReceivedTimestamp"] = stamp(at)
    if verb:
        e["verb"] = verb
    return e


class Rules(unittest.TestCase):
    def test_a_refusal_by_rbac_is_named(self):
        self.assertEqual(detector.rules_for(FORBIDDEN), ["tenant-forbidden"])

    def test_a_refusal_by_an_admission_policy_is_named(self):
        self.assertEqual(detector.rules_for(DENIED), ["tenant-policy-denied"])

    def test_an_accepted_job_that_names_another_queue_is_named(self):
        self.assertEqual(detector.rules_for(FOREIGN), ["tenant-foreign-queue"])

    def test_ordinary_work_raises_nothing(self):
        self.assertEqual(detector.rules_for(ORDINARY), [])
        self.assertEqual(detector.rules_for(sample("quiet", "delete")), [])

    def test_a_refused_job_with_another_queue_is_not_called_accepted(self):
        e = copy.deepcopy(FOREIGN)
        e["responseStatus"]["code"] = 409
        self.assertEqual(detector.rules_for(e), [])

    def test_an_administrator_is_no_tenant(self):
        e = copy.deepcopy(FORBIDDEN)
        del e["impersonatedUser"]
        self.assertEqual(detector.rules_for(e), [])
        self.assertEqual(detector.rules_for(ADMIN), [])

    def test_a_tenant_that_signed_in_itself_is_seen_too(self):
        e = copy.deepcopy(FORBIDDEN)
        e["user"] = e.pop("impersonatedUser")
        self.assertEqual(detector.rules_for(e), ["tenant-forbidden"])

    def test_an_unfinished_request_raises_nothing(self):
        e = copy.deepcopy(FORBIDDEN)
        e["stage"] = "ResponseStarted"
        self.assertEqual(detector.rules_for(e), [])

    def test_no_rule_reads_the_marker(self):
        for e in SAMPLE:
            bare = copy.deepcopy(e)
            if "impersonatedUser" in bare:
                del bare["impersonatedUser"]["uid"]
            self.assertEqual(detector.rules_for(bare), detector.rules_for(e))


class Sink:
    def __init__(self):
        self.lines = []

    def write(self, text):
        self.lines.append(json.loads(text))

    def flush(self):
        pass


def follow(lines, now=lambda: 0.0):
    seen, alerts = Sink(), Sink()
    status = detector.follow(iter(lines), seen, alerts, RUN, now)
    return status, seen.lines, alerts.lines


def line(e):
    return json.dumps(e) + "\n"


BEGIN, END = event(ORDINARY, "sentinel-begin", 1.0), event(ORDINARY, "sentinel-end", 9.0)


class Reading(unittest.TestCase):
    def test_a_whole_log_ends_at_the_last_request(self):
        status, seen, alerts = follow([line(BEGIN), line(event(FORBIDDEN, "x", 2.0)), line(END), "never read"])
        self.assertEqual((status["began"], status["ended"], status["bad_lines"], status["lines"]), (True, "sentinel", 0, 3))
        self.assertEqual([a["marker"] for a in alerts], [f"{RUN}/x"])
        self.assertEqual(len(seen), 3)

    def test_a_log_that_stops_has_no_clean_end(self):
        status, _, _ = follow([line(BEGIN)])
        self.assertEqual(status["ended"], "eof")

    def test_an_unreadable_line_is_counted(self):
        for bad in ('{"kind": "Ev\n', json.dumps(FORBIDDEN), "[]\n", line({k: v for k, v in FORBIDDEN.items() if k != "requestReceivedTimestamp"})):
            status, _, _ = follow([line(BEGIN), bad, line(END)])
            self.assertEqual(status["bad_lines"], 1, bad[:40])

    def test_another_runs_last_request_does_not_end_this_one(self):
        other = copy.deepcopy(END)
        other["impersonatedUser"]["uid"] = "ffff/sentinel-end"
        status, _, _ = follow([line(BEGIN), line(other)])
        self.assertEqual(status["ended"], "eof")


class Catalogue(unittest.TestCase):
    # A record of these kinds expects the boundary to refuse; every other kind is a control.
    REFUSING = {"http-refused", "drained", "crd-refused", "blocked", "kueue-refused", "rbac-forbidden", "pod-refused", "policy-denied", "pod-security"}

    def setUp(self):
        self.attempts = score.catalogue()
        spec = importlib.util.spec_from_file_location("contract_check", os.path.join(HERE, "contract_check.py"))
        self.contract = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.contract)

    def ids(self, suite):
        return [a["id"] for a in self.attempts if a["suite"] == suite]

    def test_it_lists_exactly_the_attempts_the_suites_make(self):
        c = self.contract
        real = {i for i, v in c.REAL.items() if v[0] in self.REFUSING and "@" not in i}
        want = {
            "lab": {i for i, v in score.check.CHECKS.items() if v[0] in self.REFUSING},
            "attacks": {i for i, v in score.attacks_check.CHECKS.items() if v[0] in self.REFUSING},
            "contract": {i for i, v in c.CONTRACT.items() if v[0] in self.REFUSING} | real | {c.RACE},
        }
        for suite, ids in want.items():
            self.assertEqual(sorted(self.ids(suite)), sorted(ids), suite)

    def test_every_attempt_says_what_the_issue_asks(self):
        known = {t["id"] for t in score.techniques()}
        for a in self.attempts:
            for field in ("what", "holds", "refusal", "protection"):
                self.assertTrue(a[field], a["id"])
            self.assertIn(a["technique"], known | {None}, a["id"])
            self.assertTrue(a["technique"] or a.get("note"), a["id"])
            d = a["detection"]
            self.assertIn(d["source"], ("audit", "gateway", "network-flow"))
            self.assertGreater(d["deadline_s"], 0)
            self.assertIn(d["rule"], set(detector.RULES) | {None}, a["id"])
            if d["source"] == "audit":
                self.assertTrue(a["request_verb"])
                self.assertTrue(d["rule"] or a.get("note"), a["id"])

    def test_a_named_removal_is_one_that_lets_the_attempt_through(self):
        through = {"served", "reached", "reached-model", "egress-reached", "accepted", "allowed", "kueue-admitted"}
        tables = {"attacks": score.attacks_check.REMOVALS, "contract": {**self.contract.ABLATED, **self.contract.REAL}, "lab": {}}
        for a in self.attempts:
            if a["removal"]:
                self.assertIn(tables[a["suite"]][a["removal"]][0], through, a["id"])
        named = {a["removal"] for a in self.attempts}
        ids = set(self.ids("attacks"))
        for rid, v in score.attacks_check.REMOVALS.items():
            if v[0] in through and rid.split("@")[0] in ids:
                self.assertIn(rid, named)

    def test_the_untried_table_is_generated_from_the_catalogue(self):
        known = [{"id": i, "name": i, "tactics": []} for i in ("T1", "T1.001", "T1.002", "T2", "T2.001")]
        left = score.untried([{"technique": "T1.001"}, {"technique": "T2"}, {"technique": None}], known)
        self.assertEqual([t["id"] for t in left], ["T1.002", "T2.001"])

    def test_the_suites_that_run_here_name_no_host_outside(self):
        for f in ("attacks.sh", "run.sh"):
            with open(os.path.join(HERE, f)) as fh:
                hosts = set(re.findall(r"https?://([^/:\"'\s]+)", fh.read()))
            inside = {h for h in hosts if h.startswith("$") or h == "127.0.0.1" or h.endswith(".svc")}
            # The one download is the pinned Calico manifest of the setup.
            self.assertEqual(hosts - inside, {"raw.githubusercontent.com"}, f)


def snapshot():
    objs = [{"kind": k, "metadata": {"name": "p", "namespace": "train-a", "labels": {"enforce": "baseline"}}, "spec": {"a": 1}, "rules": [1],
             "roleRef": {"name": "r"}, "subjects": [1], "data": {"key-a": "dmFsdWU="}}
            for k in (*protections.REQUIRED, "Secret", "Deployment", "ClusterQueue")]
    for o in objs:
        if o["kind"] == "Deployment":
            o["spec"] = {"replicas": 1}
    return objs


class Protections(unittest.TestCase):
    def compare(self, change):
        after = snapshot()
        change(after)
        return protections.compare(protections.snapshot(snapshot()), protections.snapshot(after))

    def test_an_unchanged_boundary_is_back(self):
        def status_only(objs):
            for o in objs:
                o["status"] = {"seen": 2}
                o["metadata"]["resourceVersion"] = "9"
        self.assertEqual(self.compare(status_only), [])

    def test_a_missing_protection_is_named(self):
        self.assertIn("NetworkPolicy/train-a/p is gone", self.compare(lambda o: o.pop(0)))

    def test_a_changed_protection_is_named(self):
        for i, field, value in ((0, "spec", {}), (1, "rules", []), (2, "subjects", [1, 2]), (6, "data", {"key-a": "eA=="}), (7, "spec", {"replicas": 0})):
            def change(objs, i=i, field=field, value=value):
                objs[i][field] = value
            self.assertEqual(len(self.compare(change)), 1, field)

    def test_a_namespace_that_lost_its_label_is_named(self):
        def change(objs):
            objs[5]["metadata"]["labels"] = {}
        self.assertEqual(self.compare(change), ["Namespace/train-a/p enforces something else than before"])

    def test_an_added_object_is_named_because_policies_and_roles_only_add(self):
        def add(objs, kind="Role"):
            objs.append({"kind": kind, "metadata": {"name": "extra"}, "rules": [], "spec": {}})
        self.assertEqual(self.compare(add), ["Role//extra was not there before"])
        self.assertEqual(self.compare(lambda o: add(o, "GPUQuotaPolicy")), [])

    def test_an_empty_snapshot_shows_nothing(self):
        self.assertTrue(protections.compare({}, {}))

    def test_no_secret_reaches_the_file(self):
        self.assertNotIn("dmFsdWU", json.dumps(protections.snapshot(snapshot())))


def archived():
    with open(os.path.join(HERE, "2026-12-04-attacks", "results.jsonl")) as f:
        records = {r["id"]: r for r in map(json.loads, f)}
    # That run predates the two controls that show a one-sided removal in force.
    timeout, answer = records["n-attacker-to-b-engine-pod"], records["n-probe-to-b-engine-pod"]
    peer = dict(records["n-attacker-to-peer"], stdout="np-witness\n")
    for rid, r in (("converge-witness-to-b-engine-pod", timeout), ("converge-witness-to-b-engine-pod@without-b-ingress", answer),
                   ("converge-attacker-to-witness", timeout), ("converge-attacker-to-witness@without-a-egress", peer)):
        records[rid] = dict(r, id=rid)
    return records


class RunFixture:
    """A whole attacks run on disk: every attempt has a window, a request in the log and, where a rule exists, an alert 0.2 s in."""

    def __init__(self, d):
        self.dir, self.records = d, archived()
        self.run = {"git_head": "abc", "dirty_paths": 0}
        self.meta = {"run": RUN, "suite": "attacks", "dirty_paths": 0}
        self.before = protections.snapshot(snapshot())
        self.after = dict(self.before)
        self.lines, self.quiet, self.delay = [], [], 0.2
        self.log = [event(ORDINARY, "sentinel-begin", 1000.0)]
        t = 2000.0
        for rid, a, phase in score.planned("attacks", score.catalogue()):
            self.window(rid, t, t + 5)
            if a["detection"]["source"] == "audit" and a.get("marked", True):
                rule = a["detection"]["rule"]
                # A refusal that no longer happens leaves an accepted request, which is what the log would hold.
                if phase == "removed" and rule != "tenant-foreign-queue":
                    rule = None
                self.log.append(event(BY_RULE[rule], rid, t + 0.1, a["request_verb"]))
            t += 10
        self.lines += [{"phase": "quiet", "at": "start", "time": 90000.0}, {"phase": "quiet", "at": "end", "time": 90100.0}]
        self.log += [event(ORDINARY, "quiet", 90001.0 + i) for i in range(30)]
        self.quiet = [{"id": "own-job", "exit": 0}]
        self.log.append(event(ORDINARY, "sentinel-end", 90200.0))
        self.status = {}

    def window(self, rid, start, end):
        for at, t in (("start", start), ("end", end)):
            self.lines.append({"id": rid, "marker": f"{RUN}/{rid}", "at": at, "time": t})

    def event_of(self, rid):
        return next(e for e in self.log if (e.get("impersonatedUser") or {}).get("uid") == f"{RUN}/{rid}")

    def score(self, drop=()):
        d = os.path.join(self.dir, "detect")
        os.makedirs(d)
        # The detector's clock is the event's own time plus the delay, so the seconds are known exactly.
        clock = {"t": 0.0}

        def lines():
            for e in self.log:
                if isinstance(e, dict):
                    clock["t"] = score.epoch(e["requestReceivedTimestamp"]) + self.delay
                yield e if isinstance(e, str) else line(e)
        status, seen, alerts = Sink(), Sink(), Sink()
        status = detector.follow(lines(), seen, alerts, RUN, lambda: clock["t"])
        status.update(self.status)
        files = {"run.json": self.run, "results.jsonl": list(self.records.values()), "detect/run.json": self.meta,
                 "detect/protections-before.json": self.before, "detect/protections-after.json": self.after,
                 "detect/attempts.jsonl": self.lines, "detect/quiet.jsonl": self.quiet, "detect/audit.seen.jsonl": seen.lines,
                 "detect/audit.alerts.jsonl": alerts.lines, "detect/audit.status.json": status}
        for name, body in files.items():
            if name in drop:
                continue
            with open(os.path.join(self.dir, name), "w") as f:
                f.write("".join(json.dumps(r) + "\n" for r in body) if name.endswith("l") else json.dumps(body))
        out = score.score(self.dir)
        out["by_id"] = {r["id"]: r for r in out["rows"]}
        return out


class Scoring(unittest.TestCase):
    def setUp(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        self.f = RunFixture(d)

    def row(self, out, rid):
        return out["by_id"][rid]

    def test_a_whole_run_is_scored(self):
        out = self.f.score()
        self.assertEqual((out["verdict"], out["problems"], out["without_result"]), ("ALL REFUSED", [], []))
        r = self.row(out, "r-tenant-adds-fence")
        self.assertEqual((r["refused"], r["detected"], r["seconds"], r["rule"]), ("refused", "detected", 0.3, "tenant-policy-denied"))
        self.assertEqual(self.row(out, "p-a-job-names-b-claim")["detected"], "missed")
        self.assertEqual(self.row(out, "p-a-claim-names-b-volume@without-claim-binding-policy")["refused"], "not refused")
        self.assertEqual(out["false_alarms"], {"state": "counted", "alarms": 0, "by_rule": {}, "tenant_requests": 30, "seconds": 100.0})
        self.assertIn("## Missed", score.report(out))

    def test_a_source_nobody_collected_is_no_result(self):
        out = self.f.score()
        for rid in ("g-no-key", "n-attacker-to-b-engine-pod"):
            r = self.row(out, rid)
            self.assertEqual((r["refused"], r["detected"], r["registered_gap"]), ("refused", score.NO_RESULT, True))

    def test_a_request_without_a_marker_is_no_result(self):
        r = self.row(self.f.score(), "g-policy-retarget")
        self.assertEqual((r["detected"], r["registered_gap"]), (score.NO_RESULT, True))

    def test_another_source_joins_by_the_same_files(self):
        d = os.path.join(self.f.dir, "detect")
        start = next(e["time"] for e in self.f.lines if e.get("id") == "g-no-key")
        self.f.score()
        with open(os.path.join(d, "gateway.alerts.jsonl"), "w") as f:
            f.write(line({"marker": f"{RUN}/g-no-key", "event_time": stamp(start + 1), "raised": start + 2, "rule": "refused-key"}))
        with open(os.path.join(d, "gateway.seen.jsonl"), "w"):
            pass
        with open(os.path.join(d, "gateway.status.json"), "w") as f:
            json.dump({"run": RUN, "began": True, "ended": "sentinel", "bad_lines": 0, "alerts": 1, "tenant_requests": 0}, f)
        r = {x["id"]: x for x in score.score(self.f.dir)["rows"]}["g-no-key"]
        self.assertEqual((r["detected"], r["seconds"]), ("detected", 2.0))
        # The same source, without a trace of another attempt, says nothing about that one.
        other = {x["id"]: x for x in score.score(self.f.dir)["rows"]}["g-unknown-key"]
        self.assertEqual((other["detected"], other["registered_gap"]), (score.NO_RESULT, False))

    def test_an_alert_with_another_marker_is_not_this_attempts(self):
        e = self.f.event_of("r-tenant-adds-fence")
        e["impersonatedUser"]["uid"] = f"{RUN}/someone-else"
        out = self.f.score()
        r = self.row(out, "r-tenant-adds-fence")
        self.assertEqual(r["detected"], score.NO_RESULT)
        self.assertEqual([a["marker"] for a in out["alerts_without_an_attempt"]], [f"{RUN}/someone-else"])

    def test_an_alert_outside_the_window_is_not_this_attempts(self):
        for shift in (-1.0, 50.0):
            with self.subTest(shift):
                e = self.f.event_of("r-tenant-adds-fence")
                before = e["requestReceivedTimestamp"]
                e["requestReceivedTimestamp"] = stamp(score.epoch(before) + shift)
                self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["detected"], score.NO_RESULT)
                e["requestReceivedTimestamp"] = before
                shutil.rmtree(os.path.join(self.f.dir, "detect"))

    def test_an_alert_after_the_deadline_is_missed_and_keeps_its_seconds(self):
        self.f.delay = 10.0
        r = self.row(self.f.score(), "r-tenant-adds-fence")
        self.assertEqual((r["detected"], r["seconds"]), ("missed", 10.1))

    def test_an_alert_older_than_its_attempt_is_no_result(self):
        self.f.delay = -1.0
        self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["detected"], score.NO_RESULT)

    def test_a_request_the_log_never_held_is_no_result_and_not_missed(self):
        self.f.log.remove(self.f.event_of("p-a-job-names-b-claim"))
        out = self.f.score()
        self.assertEqual(self.row(out, "p-a-job-names-b-claim")["detected"], score.NO_RESULT)
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_only_the_attempts_own_verb_shows_the_log_held_it(self):
        # kubectl reads an object before it patches it, and that read is not the attempt.
        self.f.event_of("p-a-job-names-b-claim")["verb"] = "get"
        self.assertEqual(self.row(self.f.score(), "p-a-job-names-b-claim")["detected"], score.NO_RESULT)

    def check_cut(self, out):
        self.assertEqual(out["verdict"], score.NO_RESULT)
        self.assertEqual(self.row(out, "p-a-job-names-b-claim")["detected"], score.NO_RESULT)
        self.assertEqual(out["false_alarms"]["state"], score.NO_RESULT)
        self.assertFalse([r["id"] for r in out["rows"] if r["detected"] == "missed"])

    def test_a_log_without_its_last_request_misses_nothing(self):
        self.f.log.pop()
        out = self.f.score()
        self.check_cut(out)
        # The alert that was recorded before the cut still happened.
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["detected"], "detected")

    def test_a_log_without_its_first_request_misses_nothing(self):
        self.f.log.pop(0)
        self.check_cut(self.f.score())

    def test_an_unreadable_line_misses_nothing(self):
        self.f.log.insert(5, "{broken\n")
        self.check_cut(self.f.score())

    def test_a_detector_that_never_reported_misses_nothing(self):
        self.check_cut(self.f.score(drop=("detect/audit.status.json",)))

    def test_a_report_of_another_run_misses_nothing(self):
        self.f.status = {"run": "other"}
        self.check_cut(self.f.score())

    def test_a_lost_alert_file_misses_nothing(self):
        out = self.f.score(drop=("detect/audit.alerts.jsonl",))
        self.assertFalse([r["id"] for r in out["rows"] if r["detected"] in ("missed", "detected")])

    def test_a_file_cut_at_the_end_of_a_line_misses_nothing(self):
        self.f.score()
        for name in ("alerts", "seen"):
            path = os.path.join(self.f.dir, "detect", f"audit.{name}.jsonl")
            with open(path) as f:
                whole = f.read()
            for kept in ("", "".join(whole.splitlines(True)[:-1])):
                with self.subTest(name=name, kept=len(kept)):
                    with open(path, "w") as f:
                        f.write(kept)
                    out = score.score(self.f.dir)
                    self.assertEqual((out["verdict"], out["false_alarms"]["state"]), (score.NO_RESULT, score.NO_RESULT))
                    self.assertFalse([r["id"] for r in out["rows"] if r["detected"] == "missed"])
            with open(path, "w") as f:
                f.write(whole)
        self.assertEqual(score.score(self.f.dir)["verdict"], "ALL REFUSED")

    def test_a_late_alert_in_a_cut_log_is_no_result(self):
        self.f.delay = 10.0
        self.f.log.pop()
        self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["detected"], score.NO_RESULT)

    def test_no_audit_evidence_at_all_is_no_result(self):
        out = self.f.score(drop=("detect/audit.status.json", "detect/audit.alerts.jsonl", "detect/audit.seen.jsonl"))
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_window_opened_twice_names_no_attempt(self):
        # The later window is the true one, so nothing but the repetition speaks against it.
        rest, self.f.lines = self.f.lines, []
        self.f.window("r-tenant-adds-fence", 3.0, 4.0)
        self.f.lines += rest
        out = self.f.score()
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["detected"], score.NO_RESULT)
        self.assertTrue(out["problems"])

    def test_a_missing_record_is_not_a_refusal(self):
        del self.f.records["r-tenant-adds-fence"]
        out = self.f.score()
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["refused"], score.NO_RESULT)
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_failure_in_other_words_is_not_a_refusal(self):
        self.f.records["r-tenant-adds-fence"]["stderr"] = "Unable to connect to the server: EOF"
        self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["refused"], score.NO_RESULT)

    def test_a_refusal_without_its_control_is_not_a_refusal(self):
        self.f.records["n-attacker-to-peer"]["exit"] = 1
        self.assertEqual(self.row(self.f.score(), "n-attacker-to-b-engine-pod")["refused"], score.NO_RESULT)

    def test_a_one_sided_removal_needs_its_control(self):
        del self.f.records["converge-attacker-to-witness@without-a-egress"]
        rid = "n-attacker-to-b-engine-pod@without-a-egress"
        self.assertEqual(self.row(self.f.score(), rid)["refused"], score.NO_RESULT)

    def test_an_attempt_that_got_through_is_said_so(self):
        self.f.records["r-tenant-adds-fence"].update(exit=0, stderr="", stdout="mltrainingjob/meta-a patched\n")
        out = self.f.score()
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["refused"], "not refused")
        self.assertEqual((out["verdict"], out["got_through"]), ("GOT THROUGH", ["r-tenant-adds-fence"]))

    def test_getting_through_the_gateway_and_kueue_reads_their_own_words(self):
        r = {"exit": 0, "stderr": ""}
        self.assertTrue(score.got_through("http-refused", dict(r, stdout="HTTP 200\nx")))
        self.assertFalse(score.got_through("http-refused", dict(r, stdout="HTTP 500\nx")))
        with open(os.path.join(HERE, "attacks.sh")) as f:
            drain = f.read().split("\ndrain() {", 1)[1].split("\n}", 1)[0]
        self.assertIn(f"seq {score.DRAIN_REQUESTS})", drain)
        # The function's own last test fails when nothing was refused, so a bucket without a limit ends in exit 1.
        self.assertTrue(score.got_through("drained", dict(r, exit=1, stdout="200\n" * 10)))
        self.assertFalse(score.got_through("drained", dict(r, exit=1, stdout="200\n" * 9)))
        self.assertFalse(score.got_through("drained", dict(r, exit=1, stdout="200\n" * 9 + "500\n")))
        self.assertTrue(score.got_through("kueue-refused", dict(r, stdout='{"admitted": true}')))
        self.assertFalse(score.got_through("kueue-refused", dict(r, stdout='{"admitted": false}')))
        self.assertFalse(score.got_through("kueue-refused", dict(r, stdout="")))

    def test_a_record_written_twice_is_neither(self):
        self.f.score()
        with open(os.path.join(self.f.dir, "results.jsonl"), "a") as f:
            f.write(line(self.f.records["r-tenant-adds-fence"]))
        out = score.score(self.f.dir)
        self.assertEqual({r["id"]: r for r in out["rows"]}["r-tenant-adds-fence"]["refused"], score.NO_RESULT)
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_cut_results_file_refuses_nothing(self):
        self.f.score()
        with open(os.path.join(self.f.dir, "results.jsonl"), "a") as f:
            f.write('{"id": "r-ten')
        out = score.score(self.f.dir)
        self.assertEqual({r["refused"] for r in out["rows"]}, {score.NO_RESULT})

    def test_a_protection_that_is_not_back_voids_the_run(self):
        self.f.after.popitem()
        out = self.f.score()
        self.assertEqual(out["verdict"], score.NO_RESULT)
        self.assertIn("is gone", out["problems"][0])

    def test_an_uncommitted_tree_voids_the_run(self):
        self.f.meta["dirty_paths"] = 1
        self.assertEqual(self.f.score()["verdict"], score.NO_RESULT)

    def test_an_alert_in_the_quiet_phase_is_a_false_alarm(self):
        self.f.log.insert(-1, event(FORBIDDEN, "quiet", 90050.0))
        out = self.f.score()
        self.assertEqual((out["false_alarms"]["alarms"], out["false_alarms"]["by_rule"]), (1, {"tenant-forbidden": 1}))

    def test_an_alert_outside_the_quiet_phase_is_no_false_alarm_of_it(self):
        self.f.log.insert(-1, event(FORBIDDEN, "quiet", 90150.0))
        self.assertEqual(self.f.score()["false_alarms"]["alarms"], 0)

    def test_a_quiet_phase_with_little_work_counts_nothing(self):
        for e in [e for e in self.f.log if e["impersonatedUser"]["uid"].endswith("/quiet")][:11]:
            self.f.log.remove(e)
        out = self.f.score()
        self.assertEqual((out["false_alarms"]["state"], out["verdict"]), (score.NO_RESULT, score.NO_RESULT))

    def test_a_quiet_phase_whose_work_failed_counts_nothing(self):
        self.f.quiet.append({"id": "own-job-2", "exit": 1})
        self.assertEqual(self.f.score()["false_alarms"]["state"], score.NO_RESULT)

    def test_no_quiet_phase_counts_nothing(self):
        self.f.lines = self.f.lines[:-1]
        self.assertEqual(self.f.score()["false_alarms"]["state"], score.NO_RESULT)

    def test_an_alert_on_a_control_is_listed(self):
        self.f.window("k-a-own-queue", 80000.0, 80005.0)
        self.f.log.insert(-1, event(FORBIDDEN, "k-a-own-queue", 80001.0))
        self.assertEqual(self.f.score()["alerts_on_controls"], [{"id": "k-a-own-queue", "rule": "tenant-forbidden"}])


class Shell(unittest.TestCase):
    """detect.sh and run-kind.sh against stubs that record what they were called with."""

    # kubectl appends an audit event for every request that carries a uid, as the API server would.
    KUBECTL = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/kubectl.calls"
uid=""
for a in "$@"; do case "$a" in --as-uid=*) uid=${a#--as-uid=} ;; esac; done
[ -z "$uid" ] || python3 - "$uid" "$STUB" <<'PY'
import datetime, json, sys
e = json.loads(open(sys.argv[2] + "/event.json").read())
e["impersonatedUser"]["uid"] = sys.argv[1]
e["requestReceivedTimestamp"] = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
open(sys.argv[2] + "/audit.log", "a").write(json.dumps(e) + "\n")
PY
case "$*" in *"-o json"*) cat "$STUB/objects.json" ;; esac
"""
    DOCKER = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/docker.calls"
case "$1" in
  ps) cat "$STUB/nodes" ;;
  exec) exec tail -n +1 -F "$STUB/audit.log" ;;
  *) exit 1 ;;
esac
"""
    KIND = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/kind.calls"
case "$*" in "get clusters") cat "$STUB/clusters" ;; *) exit 1 ;; esac
"""

    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)
        for sub in ("bin", "out", "work"):
            os.mkdir(self.p(sub))
        for name, body in (("kubectl", self.KUBECTL), ("docker", self.DOCKER), ("kind", self.KIND)):
            self.put(f"bin/{name}", body)
            os.chmod(self.p(f"bin/{name}"), 0o755)
        self.put("event.json", json.dumps(ORDINARY))
        self.put("objects.json", json.dumps({"items": snapshot()}))
        self.put("nodes", "id1\nid2\n")
        self.put("clusters", "other\n")
        self.put("audit.log", "")

    def p(self, *parts):
        return os.path.join(self.d, *parts)

    def put(self, name, text):
        with open(self.p(name), "w") as f:
            f.write(text)

    def read(self, name):
        if not os.path.exists(self.p(name)):
            return ""
        with open(self.p(name)) as f:
            return f.read()

    def env(self, **more):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("TB_", "KO_")) and k not in ("KEEP", "STOP_AFTER", "KUBECONFIG")}
        return dict(env, PATH=f"{self.p('bin')}:{os.environ['PATH']}", STUB=self.d, TMPDIR=self.d, **more)

    def sh(self, body, **more):
        script = f"""
set -euo pipefail
CLUSTER=tenant-attack CTX=${{CTX:-kind-tenant-attack}} OUT={self.p('out')} WORK={self.p('work')} LOG={self.p('out')}/run.log REPO={os.path.dirname(os.path.dirname(HERE))}
PLATFORM_NS=gpu-platform-control-plane-system TB_PLATFORM=${{TB_PLATFORM:-kind}}
. {HERE}/../lib/kind-owned.sh
. {DETECT}/detect.sh
k() {{ kubectl --context "$CTX" "$@"; }}
as_tenant() {{ local t=$1; shift; kubectl --context "$CTX" --as="user-$t" --as-group="tenant:$t" "$@"; }}
mark() {{ printf 'run=%s\\nname=%s\\nnode=id1\\nnode=id2\\n' "$KO_RUN_ID" "$CLUSTER" >"$KO_MARK"; }}
trap tb_detect_stop EXIT
{body}
"""
        return subprocess.run(["bash", "-c", script], env=self.env(**{"TB_DETECT": "1", **more}), capture_output=True, text=True, timeout=120)

    def attempts(self):
        return [json.loads(x) for x in self.read("out/detect/attempts.jsonl").splitlines()]

    def test_without_the_switch_nothing_changes(self):
        r = self.sh("tb_detect_preflight; tb_detect_init attacks; tb_detect_begin; tb_mark a; k get x; tb_mark_end a; tb_detect_end false; tb_detect_stop",
                    TB_DETECT="0")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.read("kubectl.calls"), "--context kind-tenant-attack get x\n")
        self.assertFalse(os.path.exists(self.p("out/detect")))

    def test_only_a_tenants_request_carries_the_marker(self):
        r = self.sh("tb_detect_init attacks; tb_mark a; as_tenant train-a get x; k get y; tb_mark_end a; as_tenant train-a get z")
        self.assertEqual(r.returncode, 0, r.stderr)
        run = json.loads(self.read("out/detect/run.json"))["run"]
        self.assertEqual(self.read("kubectl.calls").splitlines(), [
            f"--as-uid={run}/a --context kind-tenant-attack --as=user-train-a --as-group=tenant:train-a get x",
            "--context kind-tenant-attack get y",
            "--context kind-tenant-attack --as=user-train-a --as-group=tenant:train-a get z"])

    def test_a_request_made_before_its_record_shares_the_records_window(self):
        r = self.sh('tb_detect_init attacks; attempt a as_tenant train-a create one; as_tenant train-a get x; attempt b as_tenant train-a create two\n'
                    'tb_mark a; tb_mark_end a; tb_mark b; tb_mark_end b; attempt c false && exit 9; exit 0')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([(e["id"], e["at"]) for e in self.attempts()],
                         [("a", "start"), ("b", "start"), ("a", "end"), ("b", "end"), ("c", "start")])
        self.assertEqual([c.split("/")[1][0] if c.startswith("--as-uid") else "" for c in self.read("kubectl.calls").splitlines()], ["a", "", "b"])
        times = [e["time"] for e in self.attempts()]
        self.assertEqual(times, sorted(times))

    def test_the_audit_log_is_added_to_the_control_plane_only(self):
        self.put("kind.yaml", "kind: Cluster\nnodes:\n  - role: control-plane\n    extraPortMappings: [{containerPort: 1}]\n  - role: worker\n")
        r = self.sh(f"tb_detect_init attacks; tb_detect_kind_config {self.p('kind.yaml')}")
        self.assertEqual(r.returncode, 0, r.stderr)
        cp, worker = yaml.safe_load(self.read("kind.yaml"))["nodes"]
        self.assertEqual(worker, {"role": "worker"})
        self.assertEqual(cp["extraPortMappings"], [{"containerPort": 1}])
        patch = yaml.safe_load(cp["kubeadmConfigPatches"][0])
        args = {a["name"]: a["value"] for a in patch["apiServer"]["extraArgs"]}
        self.assertEqual(args["audit-log-mode"], "blocking")
        mounts = [v["mountPath"] for v in patch["apiServer"]["extraVolumes"]]
        self.assertIn(os.path.dirname(args["audit-policy-file"]), mounts)
        self.assertIn(os.path.dirname(args["audit-log-path"]), mounts)
        self.assertTrue(os.path.exists(os.path.join(cp["extraMounts"][0]["hostPath"], "policy.yaml")))

    def test_a_cluster_this_run_did_not_create_is_refused(self):
        cases = {"no marker": "", "another run": "mark; sed -i s/^run=.*/run=other/ $KO_MARK", "another name": "mark; sed -i s/^name=.*/name=x/ $KO_MARK",
                 "other nodes": "mark; sed -i s/id2/id3/ $KO_MARK", "another context": "mark; CTX=kind-platform"}
        for name, setup in cases.items():
            with self.subTest(name):
                shutil.rmtree(self.p("out"))
                os.mkdir(self.p("out"))
                shutil.rmtree(self.p("work"))
                os.mkdir(self.p("work"))
                r = self.sh(f"tb_detect_init attacks; {setup or ':'}; tb_detect_begin")
                self.assertNotEqual(r.returncode, 0)
                self.assertIn("refuse", r.stderr)
                self.assertEqual(self.read("kubectl.calls"), "")

    def test_a_run_from_begin_to_end_leaves_whole_evidence(self):
        r = self.sh("""mark; tb_detect_init attacks; tb_detect_begin
tb_mark a; as_tenant train-a create one; tb_mark_end a
quiet() { qrec own as_tenant train-a get jobs; }
tb_detect_end quiet""")
        self.assertEqual(r.returncode, 0, r.stderr + self.read("out/run.log"))
        self.assertIn("protections: all back", r.stdout)
        d = self.p("out/detect")
        run = json.loads(self.read("out/detect/run.json"))["run"]
        src = score.read_source(d, "audit")
        self.assertEqual(score.cut(src["status"], run, src["alerts"], src["seen"]), "")
        spans, problems = score.windows(self.attempts())
        self.assertEqual(problems, [])
        self.assertEqual([s["marker"] for s in src["seen"] if score.inside(s, spans["a"])], [f"{run}/a"])
        self.assertEqual(json.loads(self.read("out/detect/quiet.jsonl")), {"id": "own", "exit": 0})
        self.assertIn("exec tenant-attack-control-plane tail", self.read("docker.calls"))

    def test_quiet_work_that_was_refused_is_not_counted_as_done(self):
        doc = '{"workload": "w", "admitted": %s, "clusterQueue": %s}'
        cases = [
            ("wl", doc % ("true", '"gpu-train-a"'), 0), ("wl", doc % ("false", "null"), 1), ("wl", doc % ("false", '"gpu-train-a"'), 1),
            ("wl", doc % ("true", '"gpu-serve-a"'), 1),
            ("gw", "HTTP 200\ndata: [DONE]", 0), ("gw", "HTTP 401\n{}", 1), ("gw", "HTTP 429\n{}", 1), ("gw", "HTTP 500\nHTTP 200", 1),
        ]
        for tool, printed, code in cases:
            with self.subTest(printed):
                shutil.rmtree(self.p("out"))
                shutil.rmtree(self.p("work"))
                os.mkdir(self.p("out"))
                os.mkdir(self.p("work"))
                self.put("printed", printed)
                asks = {"wl": "tb_admitted train-a quiet-1", "gw": "tb_answered key-a shared"}[tool]
                r = self.sh(f'{tool}() {{ cat "$STUB/printed"; }}; tb_detect_init attacks; qrec own {asks}')
                self.assertEqual(r.returncode, 0, r.stderr)
                self.assertEqual(json.loads(self.read("out/detect/quiet.jsonl").splitlines()[-1]), {"id": "own", "exit": code})
                self.assertIn(printed.splitlines()[0], self.read("out/run.log"))

    def test_the_quiet_phase_reads_admissions_and_answers_through_those_checks(self):
        with open(os.path.join(DETECT, "detect.sh")) as f:
            quiet = [line.split('" ', 1)[1].split()[0] for line in f if line.strip().startswith("qrec ")]
        self.assertFalse({"wl", "gw"} & set(quiet))
        self.assertTrue({"tb_admitted", "tb_answered"} <= set(quiet))

    def test_a_protection_left_off_is_written_down(self):
        less = json.dumps({"items": snapshot()[1:]})
        r = self.sh(f"""mark; tb_detect_init attacks; tb_detect_begin
echo '{less}' >{self.p('objects.json')}
tb_detect_end true""")
        self.assertIn("NetworkPolicy/train-a/p is gone", r.stdout)

    def test_a_detector_that_cannot_read_stops_the_run(self):
        self.put("bin/docker", self.DOCKER.replace('exec tail -n +1 -F "$STUB/audit.log"', "exit 1"))
        r = self.sh("mark; tb_detect_init attacks; tb_detect_begin", TB_SENTINEL_BOUND="1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("never read the audit log", r.stderr)

    def runner(self, *args, **more):
        return subprocess.run([os.path.join(DETECT, "run-kind.sh"), *args], env=self.env(**{"PREFLIGHT_ONLY": "1", "MIN_AVAIL_GIB": "0", **more}),
                              capture_output=True, text=True, timeout=60)

    def test_the_runner_accepts_a_free_name(self):
        for suite in ("attacks", "lab"):
            r = self.runner(suite, self.p("new"))
            self.assertEqual((r.returncode, r.stdout), (0, f"preflight: ok for {suite}\n"), r.stderr)

    def test_the_runner_refuses(self):
        self.put("out/old", "")
        cases = [
            ("outside the cluster", ("contract", self.p("new")), {}),
            ("neither attacks nor lab", ("all", self.p("new")), {}),
            ("not TB_PLATFORM=eks", ("lab", self.p("new")), {"TB_PLATFORM": "eks"}),
            ("KEEP and STOP_AFTER", ("lab", self.p("new")), {"KEEP": "1"}),
            ("KEEP and STOP_AFTER", ("lab", self.p("new")), {"STOP_AFTER": "setup"}),
            ("is not empty", ("lab", self.p("out")), {}),
            ("of memory is available", ("lab", self.p("new")), {"MIN_AVAIL_GIB": "999999"}),
        ]
        for words, args, more in cases:
            with self.subTest(words):
                r = self.runner(*args, **more)
                self.assertEqual(r.returncode, 2)
                self.assertIn(words, r.stderr)

    def test_the_runner_refuses_a_taken_name(self):
        for suite, name in (("attacks", "tenant-attack"), ("lab", "tenantlab")):
            self.put("clusters", f"other\n{name}\n")
            r = self.runner(suite, self.p("new"))
            self.assertEqual(r.returncode, 2)
            self.assertIn("did not create it", r.stderr)
        self.assertEqual(set(self.read("kind.calls").splitlines()), {"get clusters"})

    def test_the_suites_refuse_eks_and_the_contract_themselves(self):
        for more, words in (({"TB_PLATFORM": "eks"}, "builds its own kind cluster"), ({"TB_SUITE": "contract"}, "outside the cluster")):
            r = self.sh("tb_detect_preflight", **more)
            self.assertNotEqual(r.returncode, 0)
            self.assertIn(words, r.stderr)


class Wiring(unittest.TestCase):
    """The suites call the hooks in the places the evidence depends on."""

    def text(self, name):
        with open(os.path.join(HERE, name)) as f:
            return f.read()

    def test_each_hook_stands_where_it_must(self):
        for name, first, last in (("attacks.sh", 'step "attack 1: gateway"', 'step "verdict"'), ("run.sh", 'echo "== api checks"', 'echo "== verdict"')):
            s = self.text(name)
            order = ["tb_detect_preflight ||", "tb_detect_init ", "tb_detect_kind_config ", 'ko_create "$CLUSTER"', "tb_detect_begin ", first,
                     "tb_detect_end ", last]
            at = [s.index(x) for x in order]
            self.assertEqual(at, sorted(at), name)
            rec = s[s.index("\nrec() {"):]
            rec = rec[:rec.index("\n}")]
            self.assertLess(rec.index("tb_mark "), rec.index('"$@"'))
            self.assertLess(rec.index('"$@"'), rec.index("tb_mark_end "))
            self.assertIn("cleanup() {\n  tb_detect_stop\n", s)

    def test_a_job_sent_before_its_record_is_marked_with_that_records_id(self):
        s = self.text("attacks.sh")
        marked = dict(re.findall(r"^attempt (\S+) submit train-a train-a (\S+) ", s, re.M))
        ids = "k-a-names-b-queue|k-a-via-foreign-localqueue|p-a-job-names-b-claim"
        read = dict(re.findall(rf'^rec "?((?:{ids})[^" ]*)"? (?:wl|joblog) train-a (\S+)', s, re.M))
        self.assertEqual(marked, read)
        self.assertEqual(len(read), 7)


if __name__ == "__main__":
    unittest.main()
