"""Tests of replica_memory_score.py on evidence written here: python3 -m unittest hack/gateway-ha/test_replica_memory_score.py"""
import gzip
import importlib.util
import io
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from contextlib import redirect_stdout

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("replica_memory_score", os.path.join(HERE, "replica_memory_score.py"))
rms = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rms)

RATES = [800, 4000]
# Short enough that the two steps have 40 and 200 rows.
STEP_S = 0.05
T0 = 1_800_000_000_000.0
ARM_SETTINGS = {
    "asis": {"memory_limit": "256Mi", "cpu_limit": "500m", "gomemlimit": "", "bound": 0},
    "mem": {"memory_limit": "512Mi", "cpu_limit": "500m", "gomemlimit": "", "bound": 0},
    "cpu": {"memory_limit": "256Mi", "cpu_limit": "1000m", "gomemlimit": "", "bound": 0},
    "gomemlimit": {"memory_limit": "256Mi", "cpu_limit": "500m", "gomemlimit": "192MiB", "bound": 0},
    "bound": {"memory_limit": "256Mi", "cpu_limit": "500m", "gomemlimit": "", "bound": 1024},
}


def rows(refuse=0, fail=0, slow=False):
    """Steps of 40 and 200 rows; the second step's last rows are refused by the bound or fail."""
    out = []
    for step, rate in enumerate(RATES):
        n = round(rate * STEP_S)
        for i in range(n):
            r = {"step": step, "rate": rate, "seq": i, "sched_unix_ms": T0 + step * 30000 + i * 29000 / n,
                 "sent_unix_ms": T0 + step * 30000 + i * 29000 / n + 1, "ttft_ms": 400.0 if slow and step == 1 else 25.0,
                 "status": 200, "outcome": "completed"}
            if step == 1 and i >= n - refuse:
                r.update(status=503, outcome="http_5xx", code="replica_full", ttft_ms=0)
            elif step == 1 and i >= n - refuse - fail:
                r.update(status=0, outcome="transport", ttft_ms=0)
            out.append(r)
    return out


def swapped(change, step, seq):
    """The rows with one of them changed."""
    return [change(r) if (r["step"], r["seq"]) == (step, seq) else r for r in rows()]


def write_run(d, arm, rep, oom=False, **kw):
    """Writes one run's complete evidence; each keyword breaks or changes one piece of it."""
    name, runs = f"ramp-{arm}-r{rep}", os.path.join(d, "runs")
    os.makedirs(runs, exist_ok=True)
    uid = kw.get("uid", f"uid-{arm}-{rep}")
    rs = kw.get("rows", rows())
    end = max(r["sent_unix_ms"] for r in rs)
    settings = dict(ARM_SETTINGS[arm])
    applied = dict(settings, **kw.get("applied", {}))
    args = ["--rate-limit-store=memory"] + ([f"--replica-max-requests={applied['bound']}"] if applied["bound"] else [])
    env = [{"name": "GATEWAY_NAMESPACE"}] + ([{"name": "GOMEMLIMIT", "value": applied["gomemlimit"]}] if applied["gomemlimit"] else [])
    restarts = kw.get("restarts", 1 if oom else 0)
    reason = kw.get("reason", "OOMKilled" if oom else None)
    kills = kw.get("kills", 1 if oom else 0)
    status = {"restartCount": restarts, "lastState": {"terminated": {"reason": reason, "exitCode": 137,
              "finishedAt": "2026-12-30T00:00:40Z"}} if reason else {},
              "state": kw.get("state", {"running": {"startedAt": "2026-12-30T00:00:00Z"}})}
    files = {
        "gate.json": {"ok": kw.get("gate_ok", True), "attempts": [],
                      "pods": {"gw": {"uid": kw.get("gate_uid", uid), "restarts": kw.get("gate_restarts", 0)}}},
        "meta.json": {"rates": RATES, "step_s": kw.get("step_s", STEP_S), "start_unix_ms": kw.get("start_ms", T0), "steps_run": kw.get("steps_run", len(RATES)), "interrupted": kw.get("interrupted", False),
                      "rows_written": kw.get("rows_written", len(rs)), "rows_expected": kw.get("rows_expected", len(rs))},
        "arm.json": {**settings, "arm": arm, **kw.get("arm_record", {})},
        "pod-final.json": {"items": [{"metadata": {"name": "gw", "uid": uid}, "spec": {"containers": [{
            "args": args, "env": env, "resources": {"limits": {"memory": applied["memory_limit"], "cpu": applied["cpu_limit"]}}}]},
            "status": {"containerStatuses": [status]}}] * kw.get("pods", 1)},
    }
    for suffix, body in files.items():
        with open(os.path.join(runs, f"{name}.{suffix}"), "w") as f:
            json.dump(body, f)
    opener, ext = (gzip.open, ".jsonl.gz") if kw.get("gz", True) else (open, ".jsonl")
    with opener(os.path.join(runs, name + ext), "wt") as f:
        for r in rs:
            f.write(json.dumps(r) + "\n")
    limit = rms.quantity_bytes(kw.get("cgroup_limit", applied["memory_limit"]))
    readings = kw.get("readings", [(T0 - 2000, kw.get("kills_before", 0)), (T0 + 30000, kills),
                                   (kw.get("last_reading_ms", end + 3000), kills)])
    with open(os.path.join(runs, f"{name}.cgroup.tsv"), "w") as f:
        f.write("unix_ms\tscope\tkey\tvalue\n")
        for ms, k in readings:
            f.write(f"{ms}\tpod\tmemory.peak\t{limit if oom else 90 << 20}\n")
            f.write(f"{ms}\tpod\tmemory.events.oom_kill\t{k}\n")
            f.write(f"{ms}\tcri-containerd-pause.scope\tmemory.max\tmax\n")
            f.write(f"{ms}\tcri-containerd-gw.scope\tmemory.max\t{limit}\n")
            f.write(f"{ms}\tcri-containerd-gw.scope\tmemory.peak\t{80 << 20}\n")
    with open(os.path.join(runs, f"{name}.samples.tsv"), "w") as f:
        f.write("unix_ms\tpod\trestarts\tcpu_seconds\trss_bytes\theap_inuse_bytes\theld\theld_peak\trefused\n")
        if kw.get("scrapes", True):
            f.write(f"{T0}\tgw\t0\t1.5\t{60 << 20}\t{30 << 20}\t12\t40\t0\n")
            f.write(f"{T0 + 2000}\tgw\t0\t2.5\t{100 << 20}\t{70 << 20}\t900\t2100\t5\n")
        f.write(f"{T0 + 4000}\tgw\t1\t\t\t\t\t\t\n")
    for suffix in kw.get("drop", ()):
        os.remove(os.path.join(runs, f"{name}.{suffix}"))


class Dir:
    """A whole study in which today's settings are OOM killed and the listed arms are too."""

    def __init__(self, test, oom_arms=("asis", "cpu", "gomemlimit"), reps=3, dirty=0, arms=rms.ARMS, settings=rms.ARMS, step="50ms", **one):
        self.d = tempfile.mkdtemp(prefix="gwmem-score-")
        test.addCleanup(shutil.rmtree, self.d)
        with open(os.path.join(self.d, "manifest.json"), "w") as f:
            json.dump({"study": rms.STUDY, "reps": reps, "rates": RATES, "step": step, "arms": list(arms), "commit": "c0ffee",
                       "settings": [dict(ARM_SETTINGS[a], arm=a) for a in settings], "dirty_files": dirty}, f)
        for arm in rms.ARMS:
            for rep in range(1, reps + 1):
                kw = one.get(f"{arm}{rep}", {})
                write_run(self.d, arm, rep, **{"oom": arm in oom_arms, **kw})

    def score(self):
        buf = io.StringIO()
        with redirect_stdout(buf):
            code = rms.main(["x", self.d])
        out = None
        path = os.path.join(self.d, "replica-memory-score.json")
        if os.path.exists(path):
            with open(path) as f:
                out = json.load(f)
        return code, out, buf.getvalue()


class CompleteEvidenceTest(unittest.TestCase):
    def test_every_arm_gets_a_verdict_from_complete_evidence(self):
        code, out, text = Dir(self).score()
        self.assertEqual(code, 0, text)
        v = {arm: a["verdict"] for arm, a in out["arms"].items()}
        self.assertEqual(v["asis"], "REPRODUCED: OOM killed in 3 of 3")
        self.assertEqual(v["bound"], "STOPS THE RESTART: restarted in 0 of 3")
        self.assertEqual(v["mem"], "STOPS THE RESTART: restarted in 0 of 3")
        self.assertEqual(v["cpu"], "DOES NOT STOP THE RESTART: restarted in 3 of 3, 3 from an OOM kill")
        run = out["arms"]["asis"]["runs"][0]
        self.assertEqual((run["restarts"], run["cause"], run["cgroup"]["oom_kills"]), (1, "oom", 1))
        self.assertEqual(run["samples"]["max_held_peak"], 2100)
        self.assertEqual(run["samples"]["unanswered"], 1)
        self.assertEqual(run["cgroup"]["pod_peak_bytes"], 256 << 20)

    def test_a_container_that_is_dead_at_the_end_did_not_stop_the_restart(self):
        dead = {"state": {"terminated": {"reason": "OOMKilled", "exitCode": 137}}, "kills": 1}
        code, out, _ = Dir(self, bound2=dead).score()
        self.assertEqual(code, 0)
        self.assertEqual(out["arms"]["bound"]["verdict"], "DOES NOT STOP THE RESTART: restarted in 1 of 3, 1 from an OOM kill")
        run = out["arms"]["bound"]["runs"][1]
        self.assertEqual((run["restarts"], run["stops"], run["cause"]), (0, 1, "oom"))

    def test_one_pod_is_not_the_evidence_of_two_repetitions(self):
        code, out, _ = Dir(self, bound3={"uid": "uid-bound-2"}).score()
        self.assertEqual(code, 1)
        self.assertIn("the same Pod is the evidence of ramp-bound-r2, ramp-bound-r3", out["arms"]["bound"]["verdict"])

    def test_a_step_with_part_of_a_request_is_cut_as_the_load_cuts_it(self):
        self.assertEqual(rms.scheduled(800, 1.001), 800)

    def test_a_manifest_without_an_arms_settings_is_refused(self):
        code, _, text = Dir(self, settings=("asis", "mem", "cpu", "gomemlimit")).score()
        self.assertEqual(code, 1)
        self.assertIn("NO RESULT: the manifest registers settings for", text)

    def test_one_restart_in_three_does_not_stop_the_restart(self):
        code, out, _ = Dir(self, bound2={"oom": True}).score()
        self.assertEqual(code, 0)
        self.assertEqual(out["arms"]["bound"]["verdict"], "DOES NOT STOP THE RESTART: restarted in 1 of 3, 1 from an OOM kill")

    def test_a_restart_for_another_cause_is_a_restart_and_not_an_oom_kill(self):
        code, out, _ = Dir(self, bound1={"restarts": 1, "reason": "Error", "kills": 0}).score()
        self.assertEqual(code, 0)
        self.assertEqual(out["arms"]["bound"]["verdict"], "DOES NOT STOP THE RESTART: restarted in 1 of 3, 0 from an OOM kill")
        self.assertEqual(out["arms"]["bound"]["runs"][0]["cause"], "other: Error exit 137")

    def test_requests_the_bound_refused_are_counted_apart_from_failures(self):
        _, out, _ = Dir(self, bound1={"rows": rows(refuse=30, fail=5)}).score()
        run = out["arms"]["bound"]["runs"][0]
        self.assertEqual((run["scheduled"], run["completed"], run["refused_by_bound"], run["failed"]), (240, 205, 30, 5))
        self.assertEqual(run["max_rate_meeting_objective"], 800)

    def test_the_highest_rate_meeting_the_objective_reads_latency_and_errors(self):
        _, out, _ = Dir(self, mem1={"rows": rows(slow=True)}, mem2={"gz": False}).score()
        self.assertEqual(out["arms"]["mem"]["runs"][0]["max_rate_meeting_objective"], 800)
        self.assertEqual(out["arms"]["mem"]["runs"][1]["max_rate_meeting_objective"], 4000, "uncompressed rows are read too")


class RefusalTest(unittest.TestCase):
    """Each case removes or contradicts one piece of one run's evidence; the arm must then have no result."""

    CASES = {
        "the gate record is missing": ({"drop": ["gate.json"]}, "gate.json is missing"),
        "the gate failed": ({"gate_ok": False}, "failed its health gate"),
        "the load metadata is missing": ({"drop": ["meta.json"]}, "meta.json is missing"),
        "the load was interrupted": ({"interrupted": True}, "interrupted"),
        "the load wrote fewer rows than it scheduled": ({"rows_expected": 999}, "of 999 rows"),
        "the load stopped before its last step": ({"steps_run": 1}, "not every step"),
        "the rows are missing": ({"drop": ["jsonl.gz"]}, "jsonl(.gz) is missing"),
        "the rows are fewer than the metadata says": ({"rows_written": 500, "rows_expected": 500}, "240 rows"),
        "a second copy of a request stands in for a missing one": ({"rows": swapped(lambda r: dict(r, seq=8), 1, 7)},
                                                                   "199 sequence numbers"),
        "a request is there twice and none is missing": ({"rows": rows() + rows()[-1:]}, "201 rows with 200 sequence numbers"),
        "a step's rows are another step's": ({"rows": [dict(r, step=1) for r in rows()]}, "not of every step"),
        "a row is at another step's rate": ({"rows": swapped(lambda r: dict(r, rate=800), 1, 7)}, "it was run at 4000"),
        "a step has a row too few and another one too many": ({"rows": swapped(lambda r: dict(r, step=0, rate=800, seq=40), 1, 199)},
                                                               "step 0"),
        "the rows are of an earlier run": ({"start_ms": T0 + 500}, "they are of two runs"),
        "the rows are of a later run": ({"start_ms": T0 - 60000}, "they are of two runs"),
        "the Pod was first read after the load began": ({"readings": [(T0 + 10, 0), (T0 + 90000, 0)]}, "the first cgroup reading is from after the load began"),
        "each step was shorter than registered": ({"step_s": 0.01}, "the manifest registers 0.05 s"),
        "the container waits": ({"state": {"waiting": {"reason": "ContainerCreating"}}}, "neither running nor stopped"),
        "the container has no state": ({"state": {}}, "neither running nor stopped"),
        "the arm record is another arm's": ({"arm_record": {"arm": "asis"}}, "of the arm 'asis'"),
        "the arm record and the pod agree on settings the manifest does not register": (
            {"arm_record": {"bound": 0}, "applied": {"bound": 0}}, "the settings the manifest registers"),
        "the container is dead now and the cgroup counted no kill": (
            {"state": {"terminated": {"reason": "OOMKilled", "exitCode": 137}}}, "do not agree"),
        "the arm record is missing": ({"drop": ["arm.json"]}, "arm.json is missing"),
        "the pod's last state is missing": ({"drop": ["pod-final.json"]}, "pod-final.json is missing"),
        "two gateway pods": ({"pods": 2}, "2 gateway Pods"),
        "the cgroup readings are missing": ({"drop": ["cgroup.tsv"]}, "cgroup.tsv is missing"),
        "one cgroup reading": ({"readings": [(T0 - 2000, 0)]}, "a difference needs two"),
        "the last cgroup reading is before the load ended": ({"last_reading_ms": T0 + 31000}, "before the load ended"),
        "the cgroup had a kill before the ramp": ({"kills_before": 1, "kills": 1}, "before the ramp"),
        "the metrics readings are missing": ({"drop": ["samples.tsv"]}, "samples.tsv is missing"),
        "the gateway never answered a scrape": ({"scrapes": False}, "never answered"),
        "the pod is not the one that passed the gate": ({"gate_uid": "another"}, "not the Pod that passed the gate"),
        "the pod had restarted before the ramp": ({"gate_restarts": 1}, "already restarted"),
        "the kubelet says OOMKilled and the cgroup counted none": ({"restarts": 1, "reason": "OOMKilled", "kills": 0},
                                                                   "do not agree"),
        "the cgroup counted a kill and the kubelet saw no restart": ({"restarts": 0, "reason": None, "kills": 1},
                                                                     "do not agree"),
        "the container cgroup did not have the pod's limit": ({"cgroup_limit": "128Mi"}, "no container cgroup had the limit"),
    }

    def test_each_missing_or_contradicting_piece_is_no_result(self):
        for what, (kw, want) in self.CASES.items():
            with self.subTest(what):
                code, out, text = Dir(self, bound2=kw).score()
                self.assertEqual(code, 1, what)
                verdict = out["arms"]["bound"]["verdict"]
                self.assertTrue(verdict.startswith("NO RESULT"), verdict)
                self.assertIn(want, verdict)
                self.assertIn("ramp-bound-r2", verdict)
                self.assertTrue(out["arms"]["mem"]["verdict"].startswith("STOPS"), "another arm lost its verdict")
                self.assertFalse(out["every_arm_has_a_verdict"])

    def test_an_arm_that_ran_without_its_setting_is_no_result(self):
        for arm, applied in (("bound", {"bound": 0}), ("mem", {"memory_limit": "256Mi"}), ("cpu", {"cpu_limit": "500m"}),
                             ("gomemlimit", {"gomemlimit": ""}), ("asis", {"bound": 64})):
            with self.subTest(arm):
                code, out, _ = Dir(self, **{f"{arm}1": {"applied": applied}}).score()
                self.assertEqual(code, 1)
                self.assertIn("did not carry the arm's settings", out["arms"][arm]["verdict"])

    def test_fewer_than_three_repetitions_is_no_result(self):
        code, out, _ = Dir(self, reps=2).score()
        self.assertEqual(code, 1)
        for a in out["arms"].values():
            self.assertIn("fewer than 3", a["verdict"])

    def test_no_arm_has_a_verdict_when_todays_settings_did_not_restart(self):
        code, out, _ = Dir(self, oom_arms=()).score()
        self.assertEqual(code, 1)
        self.assertEqual(out["arms"]["asis"]["verdict"], "NOT REPRODUCED: OOM killed in 0 of 3, restarted in 0")
        for arm in ("mem", "cpu", "gomemlimit", "bound"):
            self.assertTrue(out["arms"][arm]["verdict"].startswith("NO VERDICT"), arm)

    def test_no_arm_has_a_verdict_when_todays_settings_restarted_in_two_of_three(self):
        code, out, _ = Dir(self, asis3={"oom": False}).score()
        self.assertEqual(code, 1)
        self.assertTrue(out["arms"]["bound"]["verdict"].startswith("NO VERDICT"))

    def test_no_arm_has_a_verdict_when_todays_settings_have_no_result(self):
        code, out, _ = Dir(self, asis1={"drop": ["cgroup.tsv"]}).score()
        self.assertEqual(code, 1)
        self.assertTrue(out["arms"]["bound"]["verdict"].startswith("NO VERDICT"))

    def test_a_run_from_uncommitted_code_is_refused(self):
        code, out, text = Dir(self, dirty=2).score()
        self.assertEqual(code, 1)
        self.assertIn("REFUSED: 2 uncommitted", text)

    def test_a_run_with_an_arm_missing_from_its_manifest_is_refused(self):
        code, out, text = Dir(self, arms=("asis", "bound")).score()
        self.assertEqual(code, 1)
        self.assertIsNone(out)
        self.assertIn("NO RESULT", text)

    def test_an_empty_directory_is_no_result(self):
        d = tempfile.mkdtemp(prefix="gwmem-empty-")
        self.addCleanup(shutil.rmtree, d)
        buf = io.StringIO()
        with redirect_stdout(buf):
            self.assertEqual(rms.main(["x", d]), 1)
        self.assertIn("NO RESULT: manifest.json is missing", buf.getvalue())


class RunnerAgreementTest(unittest.TestCase):
    """The runner and the scorer are two files, so what one writes and the other reads is held together here."""

    @classmethod
    def setUpClass(cls):
        cls.runner = open(os.path.join(HERE, "replica-memory-kind.sh"), encoding="utf-8").read()

    def test_the_runner_runs_the_scorers_study_arms_and_repetitions(self):
        self.assertTrue(f"STUDY={rms.STUDY}\n" in self.runner, "study")
        self.assertTrue('ARMS="' + " ".join(rms.ARMS) + '"\n' in self.runner, "arms")
        self.assertTrue("REPS=${REPS:-%d}" % rms.MIN_REPS in self.runner, "repetitions")
        self.assertTrue('python3 -I hack/gateway-ha/replica_memory_score.py "$OUT"' in self.runner, "scorer")

    def test_the_runner_writes_every_file_and_key_the_scorer_reads(self):
        lib = open(os.path.join(HERE, "lib.sh"), encoding="utf-8").read()
        # The gate record is written by lib.sh's health gate, which the runner calls through gated.
        self.assertTrue("$name.gate.json" in lib and 'gated "ramp-$arm-r$rep" gw ramp' in self.runner, "gate.json")
        for suffix in ("meta.json", "arm.json", "pod-final.json", "cgroup.tsv", "samples.tsv", "jsonl.gz"):
            self.assertTrue(f"$name.{suffix}" in self.runner, suffix)
        for key in ("memory.peak", "memory.max", "memory.events"):
            self.assertTrue(key in self.text("CGROUP_READ_SH"), key)
        header = re.search(r"printf '(unix_ms\\tpod\\t[^']*)\\n'", self.runner).group(1).split("\\t")
        for col in ("rss_bytes", "heap_inuse_bytes", "held", "held_peak", "refused"):
            self.assertIn(col, header)

    def text(self, name):
        return re.search(rf"^{name}='\n(.*?)\n'$", self.runner, re.S | re.M).group(1)

    def test_the_runners_cgroup_reader_writes_what_the_scorer_reads(self):
        d = tempfile.mkdtemp(prefix="gwmem-cgroup-")
        self.addCleanup(shutil.rmtree, d)
        pod = os.path.join(d, "kubelet-kubepods-burstable-podabc.slice")

        def cgroup(path, limit, peak, kills):
            os.makedirs(path)
            for fname, body in (("memory.current", "1000\n"), ("memory.peak", f"{peak}\n"), ("memory.max", f"{limit}\n"),
                                ("memory.events", f"low 0\nhigh 0\nmax 7\noom 1\noom_kill {kills}\noom_group_kill 0\n")):
                with open(os.path.join(path, fname), "w") as f:
                    f.write(body)

        os.makedirs(os.path.join(d, "runs"))
        with open(os.path.join(d, "runs", "r.cgroup.tsv"), "w") as out:
            out.write("unix_ms\tscope\tkey\tvalue\n")
            for ms, kills in ((1000, 0), (2000, 1)):
                shutil.rmtree(pod, ignore_errors=True)
                cgroup(pod, 268435456, 268435456 if kills else 5000, kills)
                cgroup(os.path.join(pod, "cri-containerd-pause.scope"), "max", 300, 0)
                cgroup(os.path.join(pod, "cri-containerd-gateway.scope"), 268435456, 4000, 0)
                # A directory without the memory files is not a cgroup of a container and is skipped.
                os.makedirs(os.path.join(pod, "not-a-cgroup"))
                res = subprocess.run(["sh", "-c", self.text("CGROUP_READ_SH"), "sh", pod], capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, res.stderr)
                out.write("".join(f"{ms}\t{line}\n" for line in res.stdout.splitlines()))
        cg = rms.read_cgroup(d, "r")
        self.assertEqual((cg["oom_kills_before"], cg["oom_kills"], cg["readings"]), (0, 1, 2))
        self.assertEqual(cg["pod_peak_bytes"], 268435456)
        self.assertEqual(cg["container_peak_bytes"], 4000)
        self.assertEqual(cg["container_limits_bytes"], [268435456])

    def test_the_runners_metrics_filter_writes_what_the_scorer_reads(self):
        page = """# HELP x
go_memstats_heap_inuse_bytes 3.1e+07
process_cpu_seconds_total 12.5
process_resident_memory_bytes 6.4e+07
gpuaas_gateway_replica_requests 17
gpuaas_gateway_replica_requests_limit 1024
gpuaas_gateway_replica_requests_peak 230
gpuaas_gateway_replica_refusals_total{reason="replica_full"} 40
gpuaas_gateway_replica_refusals_total{reason="replica_tenant_full"} 2
"""
        d = tempfile.mkdtemp(prefix="gwmem-samples-")
        self.addCleanup(shutil.rmtree, d)
        os.makedirs(os.path.join(d, "runs"))
        header = re.search(r"printf '(unix_ms\\tpod\\t[^']*)\\n'", self.runner).group(1).replace("\\t", "\t")
        rows = []
        for body in (page, ""):
            res = subprocess.run(["awk", "-v", "t=5", "-v", "pod=gw", "-v", "restarts=0", self.text("SAMPLE_AWK")],
                                 input=body, capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            rows.append(res.stdout)
        with open(os.path.join(d, "runs", "r.samples.tsv"), "w") as f:
            f.write(header + "\n" + "".join(rows))
        sm = rms.read_samples(d, "r")
        self.assertEqual((sm["answered"], sm["unanswered"]), (1, 1), "a page the gateway did not answer must be counted")
        self.assertEqual((sm["max_held"], sm["max_held_peak"], sm["max_refused"]), (17, 230, 42))
        self.assertEqual((sm["max_rss_bytes"], sm["max_heap_inuse_bytes"]), (6.4e7, 3.1e7))
        metrics = open(os.path.join(HERE, "..", "..", "internal", "gateway", "replicabound.go"), encoding="utf-8").read()
        for name in ("replica_requests", "replica_requests_peak", "replica_refusals_total"):
            self.assertTrue(f'metricPrefix + "{name}"' in metrics, f"the gateway does not expose {name}")

    def test_the_bound_arm_passes_the_flag_the_scorer_looks_for(self):
        self.assertTrue("--replica-max-requests=$BOUND" in self.runner, "the bound arm's flag")
        gateway = open(os.path.join(HERE, "..", "..", "cmd", "gateway", "main.go"), encoding="utf-8").read()
        self.assertTrue('"replica-max-requests"' in gateway, "the gateway has no such flag")
        bound = open(os.path.join(HERE, "..", "..", "internal", "gateway", "replicabound.go"), encoding="utf-8").read()
        for code in rms.REFUSAL_CODES:
            self.assertTrue(f'"{code}"' in bound, code)


if __name__ == "__main__":
    unittest.main()
