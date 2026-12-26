import contextlib
import copy
import glob
import http.client
import io
import json
import os
import tempfile
import unittest
from unittest import mock

import driver
import record
import score

HERE = os.path.dirname(os.path.abspath(__file__))
NS = "re-fix-1"
CPU = {"head": ["500m", "500m"], "workers": ["1"], "submitter": ["100m"]}


def workload(name, uid, count, granted, conds=(), replaces=None, owner="RayJob/primes"):
    w = {
        "name": name,
        "uid": uid,
        "owners": [owner],
        "podSets": [{"name": n, "count": count if n == "workers" else 1, "requests": [{"cpu": c} for c in CPU[n]]} for n in CPU],
        "conditions": [{"type": c, "status": "True"} for c in conds],
        "admission": None,
    }
    if granted:
        w["admission"] = {"podSetAssignments": [{"name": n, "count": granted if n == "workers" else 1} for n in CPU]}
    if replaces:
        w["annotations"] = {score.REPLACES: f"{NS}/{replaces}"}
    return w


def cluster(uid, replicas):
    return {"name": uid, "uid": uid, "workerGroups": [{"replicas": replicas}], "managers": ["kuberay-operator", score.AUTOSCALER]}


def rayjob(suspend, status="Running"):
    return {"name": "primes", "uid": "j", "suspend": suspend, "status": {"jobDeploymentStatus": status}}


def pod(name, owner):
    return {"name": name, "uid": name, "owners": [f"RayCluster/{owner}"], "rayType": "worker", "bound": True, "phase": "Running", "requests": [{"cpu": "1"}]}


def queue(reserved):
    return {"name": NS, "uid": "q", "nominal": {"cpu": "4100m"}, "reserved": {"cpu": reserved}}


def task(i, t, attempt, node="a"):
    return {"ev": "task", "i": i, "t": t, "t0": t - 1, "t1": t, "attempt": attempt, "node": node, "primes": 1}


def keep():
    """The first preemptor's workload, with no request of its own so that the fixture's sums stay those of the RayJob."""
    w = workload("k", "k", 1, 1, owner="Job/keep")
    for p in w["podSets"]:
        p["requests"] = [{"cpu": "0"}]
    return w


def passing():
    """A repetition as registered: readmitted at 100 with 1 of 3, runs at 130, quota freed at 220, scales up at 230."""
    ev = [
        (1, "rayjobs", "ADDED", rayjob(True)),
        (1, "clusterqueues", "ADDED", queue("0")),
        (2, "workloads", "ADDED", workload("w1", "w1", 3, 3)),
        (3, "rayjobs", "MODIFIED", rayjob(False)),
        (4, "rayclusters", "ADDED", cluster("c1", 3)),
        (4, "clusterqueues", "MODIFIED", queue("4100m")),
        (5, "pods", "ADDED", pod("p", "c1")),
        (40, "rayclusters", "MODIFIED", cluster("c1", 1)),
        (41, "workloads", "MODIFIED", workload("w1", "w1", 1, 3)),
        (50, "workloads", "ADDED", keep()),
        (60, "workloads", "MODIFIED", workload("w1", "w1", 1, 3, ["Evicted", "Preempted"])),
        (61, "rayjobs", "MODIFIED", rayjob(True)),
        (65, "rayclusters", "DELETED", cluster("c1", 1)),
        (66, "workloads", "MODIFIED", workload("w1", "w1", 3, None, ["Evicted", "Preempted"])),
        (96, "pods", "DELETED", pod("p", "c1")),
        (100, "workloads", "MODIFIED", workload("w1", "w1", 3, 1)),
        (100.2, "workloads", "ADDED", workload("w2", "w2", 3, None, replaces="w1")),
        (100.5, "rayjobs", "MODIFIED", rayjob(False)),
        (101, "rayclusters", "ADDED", cluster("c2", 3)),
        (102, "pods", "ADDED", pod("p2", "c2")),
        (120, "pods", "DELETED", pod("p2", "c2")),
        (220, "workloads", "DELETED", keep()),
        (225, "workloads", "MODIFIED", workload("w2", "w2", 3, 3, replaces="w1")),
        (225.1, "workloads", "MODIFIED", workload("w1", "w1", 3, 1, ["Finished"])),
        (300, "rayjobs", "MODIFIED", rayjob(False, "Complete")),
    ]
    rows = [{"t": 0, "kind": k, "type": "WATCHING"} for k in score.WATCHES]
    rows += [{"t": t, "kind": k, "type": e, "obj": o} for t, k, e, o in ev]
    marks = [{"mark": m, "t": t} for m, t in (("scaled-down", 45), ("keep-admitted", 50), ("evicted", 60), ("readmitted", 100), ("quota-freed", 220))]
    done = [task(i, 10 + i / 10, 1) for i in range(20)]
    done += [task(20, 130, 2)] + [task(i, 230 + i / 10, 2, "abc"[i % 3]) for i in range(21, score.TASKS)]
    progress = [{"ev": "start", "t": 9, "attempt": 1, "done_before": 0}, *done[:20], {"ev": "start", "t": 125, "attempt": 2, "done_before": 20}, *done[20:]]
    progress.append({"ev": "end", "t": 299, "attempt": 2, "total": 7, "want": 7, "tasks": score.TASKS})
    left = [{"when": "after-end", "left": []}, {"when": "after-delete", "left": []}]
    meta = {"arm": "fix", "n": 1, "image": "ray-elastic/kueue:fix", "hold": 120}
    return [meta, rows, marks, progress, left]


def drop(rep, keep):
    rep[1] = [r for r in rep[1] if keep(r)]
    return rep


class Repetition(unittest.TestCase):
    def test_a_registered_sequence_passes(self):
        r = score.score_rep(*passing())
        self.assertEqual(r["invalid"], [])
        self.assertTrue(r["runs_on_readmitted_slice"] and r["unsuspended_in_hold"] and r["probe_pending_in_hold"] and r["scaled_up"])
        self.assertEqual((r["granted"], r["asked"]), (1, 3))
        self.assertEqual(r["evicted_to_progress_s"], 70)
        self.assertEqual(r["readmitted_to_progress_s"], 30)
        self.assertEqual(r["held_while_suspended_s"], 0.5)
        self.assertEqual(r["tasks_in_hold"], 1)
        self.assertEqual((r["readmitted_to_driver_start_s"], r["workers_removed_before_driver"], r["old_pods_outlive_quota_s"]), (25, 1, 30))
        self.assertEqual((r["done_before_restart"], r["tasks_repeated"], r["answer_correct"]), (20, 0, True))
        self.assertEqual((r["max_held_m"], r["max_reported_m"], r["quota_ok"], r["leaks"]), (4100, 4100, True, []))

    def test_a_job_stuck_until_the_quota_is_freed_fails(self):
        rep = passing()
        for r in rep[1]:
            r["t"] = {100.5: 226, 101: 227}.get(r["t"], r["t"])
        rep[1].sort(key=lambda r: r["t"])
        for p in rep[3]:
            if p["t"] in (125, 130):
                p["t"] += 105
        r = score.score_rep(*rep)
        self.assertEqual(r["invalid"], [])
        self.assertFalse(r["runs_on_readmitted_slice"] or r["unsuspended_in_hold"])
        self.assertEqual(r["held_while_suspended_s"], 120)
        self.assertEqual(r["tasks_in_hold"], 0)

    def test_progress_of_the_first_attempt_is_not_new_progress(self):
        rep = passing()
        for p in rep[3]:
            if p["t"] == 130:
                p["attempt"] = 1
        self.assertFalse(score.score_rep(*rep)["runs_on_readmitted_slice"])

    def test_a_third_attempt_does_not_stand_in_for_the_second(self):
        rep = passing()
        rep[3] = [r for r in rep[3] if not (r["attempt"] == 2 and r["t"] < 220 and r["ev"] == "task")]
        rep[3] += [{"ev": "start", "t": 150, "attempt": 3, "done_before": 20}, task(20, 160, 3)]
        rep[3].sort(key=lambda r: r["t"])
        r = score.score_rep(*rep)
        self.assertFalse(r["runs_on_readmitted_slice"])

    def test_a_worker_that_never_ran_is_not_a_removed_running_worker(self):
        rep = passing()
        for r in rep[1]:
            if r["kind"] == "pods" and r.get("obj", {}).get("uid") == "p2":
                r["obj"]["phase"] = "Pending"
        self.assertEqual(score.score_rep(*rep)["workers_removed_before_driver"], 0)

    def test_unsuspended_without_progress_does_not_pass(self):
        rep = passing()
        rep[3] = [p for p in rep[3] if p["attempt"] == 1]
        r = score.score_rep(*rep)
        self.assertTrue(r["unsuspended_in_hold"])
        self.assertFalse(r["runs_on_readmitted_slice"] or r["answer_correct"])

    def test_a_third_worker_that_never_computes_is_not_a_scale_up(self):
        rep = passing()
        for p in rep[3]:
            if p.get("node") == "c":
                p["node"] = "b"
        self.assertFalse(score.score_rep(*rep)["scaled_up"])

    def test_workers_one_after_another_are_not_a_scale_up(self):
        rep = passing()
        late = [p for p in rep[3] if p.get("t0", 0) > 220]
        for k, p in enumerate(late):
            p["t0"], p["t1"] = 230 + k, 230.5 + k
        self.assertEqual({p["node"] for p in late}, set("abc"))
        self.assertFalse(score.score_rep(*rep)["scaled_up"])

    def test_an_object_without_an_owner_does_not_end_the_scoring(self):
        rep = passing()
        stray = workload("stray", "stray", 1, None)
        del stray["owners"]
        rep[1].append({"t": 220.5, "kind": "workloads", "type": "ADDED", "obj": stray})
        pod = {"name": "p", "uid": "p", "phase": "Running", "bound": True, "requests": [], "rayType": "worker"}
        rep[1] += [{"t": 221, "kind": "pods", "type": e, "obj": pod} for e in ("ADDED", "DELETED")]
        rep[1].sort(key=lambda r: r["t"])
        self.assertEqual(score.score_rep(*rep)["invalid"], [])

    def test_quota_above_nominal_is_a_breach_however_short(self):
        rep = passing()
        i = next(i for i, r in enumerate(rep[1]) if r["t"] == 225)
        extra = workload("w9", "w9", 3, 1, owner="Job/preempt")
        rep[1].insert(i, {"t": 224, "kind": "workloads", "type": "ADDED", "obj": extra})
        rep[1].insert(i + 2, {"t": 225.05, "kind": "workloads", "type": "DELETED", "obj": extra})
        r = score.score_rep(*rep)
        self.assertEqual(r["max_held_m"], 6200)
        self.assertFalse(r["quota_ok"])

    def test_the_queue_status_alone_can_show_a_breach(self):
        rep = passing()
        rep[1].append({"t": 301, "kind": "clusterqueues", "type": "MODIFIED", "obj": queue("4200m")})
        self.assertFalse(score.score_rep(*rep)["quota_ok"])

    def test_a_task_recorded_twice_is_counted(self):
        rep = passing()
        rep[3].append(task(20, 140, 2))
        self.assertEqual(score.score_rep(*rep)["tasks_repeated"], 1)

    def test_what_is_left_is_a_leak(self):
        rep = passing()
        old = {"kind": "Workload", "name": "w1", "finished": True, "owners": ["RayJob"], "ray": None}
        live = {**old, "name": "w2", "finished": False}
        rep[4][0]["left"] = [old, live, {"kind": "RayCluster", "name": "c2", "finished": False, "owners": ["RayJob"], "ray": None}]
        rep[4][1]["left"] = [old]
        self.assertEqual(
            score.score_rep(*rep)["leaks"], ["after the end: Workload/w2", "after the end: RayCluster/c2", "after deletion: Workload/w1"]
        )
        rep[4] = rep[4][:1]
        self.assertIn("no snapshot after-delete", score.score_rep(*rep)["leaks"])


class Invalid(unittest.TestCase):
    def reason(self, rep, text):
        got = score.score_rep(*rep)["invalid"]
        self.assertTrue(any(text in g for g in got), f"{text!r} not in {got}")

    def test_the_other_arms_image(self):
        rep = passing()
        rep[0]["image"] = "ray-elastic/kueue:revert"
        self.reason(rep, "image")

    def followed(self, ending):
        """The types recorded when the list succeeds and the watch then ends as given."""

        class Watch:
            def __enter__(self):
                return self

            def __exit__(self, *_):
                return False

            def __iter__(self):
                return ending()

        out = io.StringIO()
        rec = record.Recorder("http://127.0.0.1:1", out)
        rec.get = lambda path, timeout: Watch() if "watch=1" in path else contextlib.nullcontext(io.StringIO('{"metadata": {"resourceVersion": "1"}}'))
        with mock.patch.object(record.time, "sleep", side_effect=StopIteration), self.assertRaises(StopIteration):
            rec.follow("pods", "/pods")
        return [json.loads(line)["type"] for line in out.getvalue().splitlines()]

    def test_a_watch_that_was_cut_is_a_gap(self):
        def inside_a_chunk():
            raise http.client.IncompleteRead(b"")

        self.assertEqual(self.followed(inside_a_chunk), ["WATCHING", "GAP"])
        self.assertEqual(self.followed(lambda: iter(())), ["WATCHING", "GAP"])

    def test_the_runner_marks_the_freed_quota_before_it_asks(self):
        with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "run.sh"), encoding="utf-8") as f:
            text = f.read()
        self.assertLess(text.index("mark quota-freed"), text.index("delete job keep"))

    def test_a_gap_or_a_missing_watch(self):
        rep = passing()
        rep[1].append({"t": 70, "kind": "workloads", "type": "GAP"})
        self.reason(rep, "gap")
        self.reason(drop(passing(), lambda r: (r["kind"], r["type"]) != ("pods", "WATCHING")), "not every watch")

    def test_a_watch_that_brought_nothing(self):
        for kind in ("pods", "clusterqueues", "workloads", "rayclusters", "rayjobs"):
            self.reason(drop(passing(), lambda r, kind=kind: r["kind"] != kind or "obj" not in r), f"no {kind} were recorded")

    def test_quota_is_free_when_kueue_releases_it_and_not_when_the_runner_asks(self):
        rep = passing()
        for r in rep[1]:
            if r.get("obj", {}).get("name") == "k" and r["type"] == "DELETED":
                r["t"] = 224
        rep[3] = [r for r in rep[3] if not (r["attempt"] == 2 and r["ev"] == "task" and r["t"] < 220)] + [task(20, 222, 2)]
        rep[3].sort(key=lambda r: r["t"])
        rep[1].sort(key=lambda r: r["t"])
        self.assertTrue(score.score_rep(*rep)["runs_on_readmitted_slice"])
        self.reason(drop(passing(), lambda r: not (r.get("obj", {}).get("name") == "k" and r["type"] == "DELETED")), "never seen to be freed")

    def test_a_rayjob_watch_that_went_quiet(self):
        rep = drop(passing(), lambda r: r["kind"] != "rayjobs" or r["t"] < 50)
        self.reason(rep, "suspended after its eviction")

    def test_a_sequence_that_stopped(self):
        rep = passing()
        rep[2] = rep[2][:-1]
        self.reason(rep, "stopped after readmitted")

    def test_no_scale_down_or_one_after_the_other_jobs_came(self):
        self.reason(drop(passing(), lambda r: r["t"] != 40), "did not scale")
        rep = passing()
        rep[2][1]["t"] = 30
        self.reason(rep, "did not scale")

    def test_a_scale_down_that_was_undone_or_not_the_autoscalers(self):
        rep = passing()
        i = next(i for i, r in enumerate(rep[1]) if r["t"] == 41)
        rep[1].insert(i, {"t": 42, "kind": "rayclusters", "type": "MODIFIED", "obj": cluster("c1", 3)})
        self.reason(rep, "did not scale")
        rep = passing()
        for r in rep[1]:
            if r["kind"] == "rayclusters" and "obj" in r:
                r["obj"]["managers"] = ["kuberay-operator"]
        self.reason(rep, "did not scale")

    def test_the_autoscaler_writing_only_another_cluster_or_too_late(self):
        rep = passing()
        for r in rep[1]:
            if r["kind"] == "rayclusters" and r.get("obj", {}).get("uid") == "c1":
                r["obj"]["managers"] = ["kuberay-operator"]
        self.reason(rep, "did not scale")
        late = cluster("c1", 1)
        rep[1].insert(next(i for i, r in enumerate(rep[1]) if r["t"] == 60), {"t": 55, "kind": "rayclusters", "type": "MODIFIED", "obj": late})
        self.reason(rep, "did not scale")

    def test_an_eviction_that_is_not_a_preemption(self):
        rep = passing()
        for r in rep[1]:
            if "conditions" in r.get("obj", {}):
                r["obj"]["conditions"] = [c for c in r["obj"]["conditions"] if c["type"] != "Preempted"]
        self.reason(rep, "not evicted by preemption")

    def test_a_ray_cluster_that_stayed(self):
        self.reason(drop(passing(), lambda r: r["t"] != 65), "not deleted")

    def test_a_full_readmission_or_none(self):
        rep = passing()
        for r in rep[1]:
            if r["t"] == 100:
                r["obj"]["admission"]["podSetAssignments"][1]["count"] = 3
        self.reason(rep, "readmitted with 3 of 3")
        self.reason(drop(passing(), lambda r: r["t"] not in (100, 100.2)), "not readmitted")


class Verdict(unittest.TestCase):
    def reps(self, fix, revert, invalid=0):
        out = [{"arm": a, "invalid": [], "runs_on_readmitted_slice": v} for a, vs in (("fix", fix), ("revert", revert)) for v in vs]
        return out + [{"arm": "fix", "invalid": ["x"]}] * invalid

    def test_the_registered_rules(self):
        y, n = [True] * 5, [False] * 5
        self.assertEqual(score.verdict(self.reps(y, n)), "MATTERS")
        self.assertEqual(score.verdict(self.reps(y, y)), "NOT SHOWN")
        self.assertEqual(score.verdict(self.reps(y, n[:4] + [True])), "MIXED")
        self.assertEqual(score.verdict(self.reps(y[:4] + [False], n)), "MIXED")
        self.assertEqual(score.verdict(self.reps(y[:4], n, invalid=3)), "INCOMPLETE")


class Parts(unittest.TestCase):
    def test_cpu_quantities(self):
        self.assertEqual([score.millis(q) for q in ("500m", "1", "4100m", 2, "1.5")], [500, 1000, 4100, 2000, 1500])
        with self.assertRaises(ValueError):
            score.millis("1Gi")

    def test_a_scale_down_in_place_lowers_what_a_slice_holds(self):
        self.assertEqual(score.held_cpu(workload("w", "w", 1, 3)), 2100)
        self.assertEqual(score.held_cpu(workload("w", "w", 3, 1)), 2100)
        self.assertEqual(score.held_cpu(workload("w", "w", 3, 3, ["Finished"])), 0)

    def test_a_cut_line_is_skipped_and_the_rest_is_read(self):
        with tempfile.TemporaryDirectory() as d:
            p = f"{d}/progress.jsonl"
            with open(p, "w") as f:
                f.write('\n{"ev":"task","i":0}\n{"ev":"ta\n{"ev":"start"}')
            self.assertEqual([r["ev"] for r in score.progress_of(p)], ["task", "start"])
            self.assertEqual(driver.read_rows(p), score.progress_of(p))

    def test_the_driver_counts_right_by_both_methods_and_plans_every_task_once(self):
        for lo, hi in ((10**7, 10**7 + 5000), (10**6 + 1, 10**6 + 3000)):
            self.assertEqual(driver.count_primes(lo, hi), driver.sieve_count(lo, hi))
        self.assertEqual([i for i, _, _ in driver.plan()], list(range(score.TASKS)))


class Committed(unittest.TestCase):
    def test_each_committed_result_is_what_its_rows_give(self):
        for path in glob.glob(f"{HERE}/*/runs/*/result.json"):
            root = os.path.dirname(path)
            with self.subTest(root=root), open(path) as f:
                want = json.load(f)
                for r in want["repetitions"]:
                    got = score.score_rep(*score.load(f"{root}/{r['arm']}-{r['n']}"))
                    self.assertEqual(json.loads(json.dumps(got)), r)
                self.assertEqual(score.verdict(want["repetitions"]), want["verdict"])
                self.assertEqual(len(glob.glob(f"{root}/*/meta.json")), len(want["repetitions"]))
                with open(f"{root}/result.md") as md:
                    self.assertEqual(md.read(), score.report(copy.deepcopy(want["repetitions"])))


if __name__ == "__main__":
    unittest.main()
