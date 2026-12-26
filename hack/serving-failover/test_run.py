"""Tests for run.sh and lib.sh without a cluster.

run.sh's own functions run here with the calls that reach a cluster replaced, so what is tested is what a run would do.
"""

import json
import os
import re
import signal
import subprocess
import sys
import tempfile
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import score  # noqa: E402

with open(os.path.join(HERE, "run.sh")) as _f:
    SRC = _f.read()
# Everything before the run begins: the settings, the refusals and every function.
BEFORE, AFTER = SRC.split("trap cleanup EXIT\n")
NODES = {"gpu-a": "n-a", "gpu-b": "n-b"}
EKS = {"TARGET": "eks", "CONTEXT": "c", "CONFIRM_CONTEXT": "c", "OPERATOR_IMAGE": "r/controller@sha256:0", "FAILOVER_STUDY_CONFIRM": "yes"}
CALLS = 'k() { echo "k $*" >>"$OUT/calls"; }\nchg() { echo "chg $*" >>"$OUT/calls"; }\n'
SESSION = f"NODES=(gpu-a gpu-b) SESSION_NODES='{json.dumps(NODES)}' CARDS='{{\"gpu-a\": \"GPU-a\", \"gpu-b\": \"GPU-b\"}}' KEY=k URL=u\n"


class Case(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name
        self.out = os.path.join(self.tmp, "out")
        kubectl = os.path.join(self.tmp, "kubectl")
        with open(kubectl, "w") as f:
            f.write('#!/bin/sh\nprintf "%s\\n" "$@" >>"$KUBECTL_LOG"\nexit 1\n')
        os.chmod(kubectl, 0o755)
        self.env = {**os.environ, "PATH": self.tmp + os.pathsep + os.environ["PATH"], "KUBECTL_LOG": os.path.join(self.tmp, "kubectl.log"),
                    "TARGET": "kind", "CONTEXT": "kind-x", "DEADLINE": str(int(time.time()) + 10 ** 6), "STUB_IMAGE": "stub"}

    def bash(self, script, timeout=60, **env):
        return subprocess.run(["bash", "-c", BEFORE + script, os.path.join(HERE, "run.sh"), self.out], env={**self.env, **env},
                              capture_output=True, text=True, timeout=timeout)

    def read(self, name):
        path = os.path.join(self.out, name)
        if not os.path.exists(path):
            return ""
        with open(path) as f:
            return f.read()

    def calls(self):
        return self.read("calls").splitlines()


class Refusals(Case):
    def refused(self, want, **env):
        r = subprocess.run(["bash", os.path.join(HERE, "run.sh"), self.out], env={**self.env, **env}, capture_output=True, text=True, timeout=60)
        self.assertEqual(r.returncode, 2, (env, r.stdout, r.stderr))
        self.assertIn(want, r.stderr)
        self.assertFalse(os.path.exists(self.env["KUBECTL_LOG"]), "the cluster was touched before the refusal")

    def test_the_paid_target_needs_its_confirmation(self):
        self.refused("FAILOVER_STUDY_CONFIRM=yes", **{**EKS, "FAILOVER_STUDY_CONFIRM": ""})
        self.refused("CONFIRM_CONTEXT", **{**EKS, "CONFIRM_CONTEXT": "other"})
        self.refused("by digest", **{**EKS, "OPERATOR_IMAGE": "r/controller:tag"})

    def test_the_paid_target_runs_only_what_is_registered(self):
        self.refused("registered repetitions", **EKS, ARMS="N1 B1")
        self.refused("CTRL_WINDOW", **EKS, CTRL_WINDOW="300")
        self.refused("always cleans up", **EKS, KEEP="1")

    def test_a_tag_that_is_not_registered_or_comes_twice_or_out_of_order_is_refused(self):
        for arms in ("E1 E1", "E1 N1", "../../x", "E4", "E1 *"):
            self.refused("ARMS must be registered", ARMS=arms)

    def test_a_deadline_without_room_for_preparation_and_cleanup_is_refused(self):
        for left in (-10, 600, 5880 + 900 - 60):
            self.refused("DEADLINE leaves no room", DEADLINE=str(int(time.time()) + left))
        self.refused("epoch seconds", DEADLINE="a[$(touch x)]")

    def test_a_used_directory_is_refused(self):
        os.makedirs(os.path.join(self.out, "saved"))
        self.refused("not empty")


class Registered(Case):
    def lib(self, script):
        r = subprocess.run(["bash", "-c", f"source {HERE}/lib.sh\n" + script], capture_output=True, text=True, timeout=30)
        self.assertEqual((r.returncode, r.stderr), (0, ""))
        return r.stdout.split()

    def test_the_runner_and_the_scorer_hold_the_same_registration(self):
        self.assertEqual(tuple(self.lib("echo $STUDY_TAGS")), score.REGISTERED)
        self.assertEqual([float(x) for x in self.lib("echo $SUSTAIN_S $RECOVER_BOUND_S $CONTROL_S $LOAD_INTERVAL_S")],
                         [score.SUSTAIN_S, score.RECOVER_BOUND_S, score.CONTROL_S, score.INTERVAL_S])
        steady, quiet = (float(x) for x in self.lib("echo $STEADY_S $QUIET_S"))
        self.assertGreater(steady, score.STEADY_S)
        self.assertGreater(quiet, score.QUIET_S)

    def test_each_pair_differs_in_the_recovery_alone_and_the_order_alternates(self):
        got = self.lib('for t in $STUDY_TAGS; do arm_recovers $t && r=on || r=off; echo "$t:$r:$(arm_rollout $t)"; done')
        by = {x.split(":")[0]: x.split(":")[1:] for x in got}
        order = list(by)
        firsts = []
        for off, on in score.PAIRS:
            for i in "123":
                self.assertEqual((by[off + i][0], by[on + i][0]), ("off", "on"))
                self.assertEqual(by[off + i][1], by[on + i][1])
                self.assertEqual(abs(order.index(off + i) - order.index(on + i)), 1)
                firsts.append(order.index(off + i) < order.index(on + i))
        self.assertEqual(firsts, [True, False, True] * 2)

    def test_every_wait_of_the_runner_is_in_the_budget(self):
        with open(os.path.join(HERE, "lib.sh")) as f:
            lib = f.read()
        budgets = lib[lib.index("prepare_budget_s() {"):lib.index("# study_budget_s:")]
        waits = set(re.findall(r'wait_until "\$(\w+)"', SRC)) - {"wait_s"}
        self.assertEqual({w for w in waits if w not in budgets}, set())
        self.assertEqual(set(re.findall(r'set_rollout \S+(?: "\$tag"\)")? "\$(\w+)"', SRC)), {"ENGINE_START_WAIT_S", "ROLL_WAIT_S"})

    def test_the_fault_outlives_every_repetition(self):
        got = [int(x) for x in self.lib("for t in $STUDY_TAGS; do measure_budget_s $t; done; fault_offset_s")]
        self.assertGreater(got[-1], max(got[:-1]))

    def test_the_readme_states_the_budget_the_code_computes(self):
        with open(os.path.join(HERE, "README.md")) as f:
            readme = f.read()
        self.assertIn(f"{int(self.lib('study_budget_s')[0]):,} s", readme)
        self.assertIn(" ".join(score.REGISTERED), readme)


class Changing(Case):
    """What the runner reads before it writes, and what it writes down before it changes."""

    def cluster(self, bend=lambda c: None):
        label = {"platform.lkhun9311.github.io/gpu": "true"}
        c = {"nodes": [{"metadata": {"name": n, "uid": u, "labels": label}, "status": {"conditions": [{"type": "Ready", "status": "True"}]}}
                       for n, u in NODES.items()],
             "pods": [{"metadata": {"name": "e", "namespace": "serve-a", "labels": {"app.kubernetes.io/instance": "qwen25-3b-holdcap"}},
                       "spec": {"nodeName": "gpu-a", "containers": [{"resources": {"limits": {"nvidia.com/gpu": "1"}}}]}, "status": {"phase": "Running"}}],
             "labels": "gpu SPOT g5.xlarge", "engines": "qwen25-3b-holdcap gpu-platform-serving"}
        bend(c)
        for kind in ("nodes", "pods"):
            with open(os.path.join(self.tmp, kind), "w") as f:
                json.dump({"items": c[kind]}, f)
        return CALLS + f"""
k() {{
  echo "k $*" >>"$OUT/calls"
  case "$*" in
    "get nodes "*) cat {self.tmp}/nodes ;;
    "get pods -A"*) cat {self.tmp}/pods ;;
    *allocatable*) echo 1 ;;
    *taints*) echo "node {c.get("taint", "")}" ;;
    *nodegroup*) echo "{c["labels"]}" ;;
    *inferencedeployments*) printf '{c["engines"]}\\n' ;;
    *"get deploy"*) echo op ;;
    *"get svc"*) echo gateway ;;
    *application*) echo "app {c.get("phase", "Succeeded")}" ;;
  esac
}}
check_cluster
echo checked
"""

    def test_a_cluster_that_is_the_studys_passes_and_nothing_is_written(self):
        r = self.bash(self.cluster(), **EKS)
        self.assertEqual(r.stdout, "checked\n", r.stderr)
        self.assertFalse([c for c in self.calls() if not c.startswith("k get") and " get " not in c], self.calls())

    def test_a_cluster_that_is_not_is_refused_before_any_write(self):
        def not_ready(c):
            c["nodes"][1]["status"]["conditions"][0]["status"] = "False"

        def foreign(c):
            c["pods"].append(json.loads(json.dumps(c["pods"][0]).replace("serve-a", "theirs")))
        for want, bend in (("exactly two Ready", not_ready), ("does not know", foreign),
                           ("not a Spot g5.xlarge", lambda c: c.update(labels="gpu ON_DEMAND g5.xlarge")),
                           ("not a Spot g5.xlarge", lambda c: c.update(labels="gpu_single SPOT g5.xlarge")),
                           ("not a Spot g5.xlarge", lambda c: c.update(labels="gpu SPOT g4dn.xlarge")),
                           ("not just the GitOps one", lambda c: c.update(engines="qwen25-3b-holdcap gpu-platform-serving\\ntheirs ")),
                           ("not just the GitOps one", lambda c: c.update(engines="qwen25-3b-holdcap ")),
                           ("gpu-fault taint", lambda c: c.update(taint="platform.lkhun9311.github.io/gpu-fault")),
                           ("is syncing", lambda c: c.update(phase="Running"))):
            self.out = os.path.join(self.tmp, "out" + str(len(os.listdir(self.tmp))))
            r = self.bash(self.cluster(bend), **EKS)
            self.assertEqual((r.returncode, r.stdout), (1, ""), (want, r.stderr))
            self.assertIn(want, r.stderr)
            self.assertFalse([c for c in self.calls() if c.startswith("chg") or " create" in c or " patch" in c])

    def test_the_run_checks_before_it_prepares_and_deletes_nothing_by_name(self):
        self.assertLess(AFTER.index("\ncheck_cluster\n"), AFTER.index("\nprepare\n"))
        # The client's own Pods live in a namespace this run made; everything else goes through the journal.
        deletes = [x.strip() for x in SRC.splitlines() if re.search(r"\bk\b.* delete ", x)]
        self.assertTrue(all('"$RUNNER_NS" delete pod' in x for x in deletes), deletes)
        self.assertNotIn("k apply", SRC)
        self.assertNotIn("sh -c", SRC)

    def test_a_context_name_is_never_run_as_shell(self):
        ctx = f"kind-x'; touch {self.tmp}/pwned; '"
        self.bash("k get nodes\nwait_until 0 pod_phase_is p Running\nexit 0", CONTEXT=ctx)
        self.assertFalse(os.path.exists(os.path.join(self.tmp, "pwned")))
        with open(self.env["KUBECTL_LOG"]) as f:
            self.assertEqual(f.read().splitlines().count(ctx), 2)

    def test_a_reading_this_run_did_not_make_stops_it(self):
        for value, rc in (("0", 0), ("N/A", 0), ("79", 1), ("2", 1)):
            self.out = os.path.join(self.tmp, "o" + value.replace("/", ""))
            r = self.bash(f'readback() {{ echo {value}; }}\nnever_faulted gpu-a; rc=$?; echo "$WHY"; exit $rc')
            self.assertEqual(r.returncode, rc, value)
        self.out = os.path.join(self.tmp, "o-unread")
        self.assertEqual(self.bash("readback() { return 1; }\nnever_faulted gpu-a").returncode, 1)
        prepare = SRC[SRC.index("\nprepare() {"):SRC.index("\nquota_is_two() {")]
        self.assertLess(prepare.index("never_faulted"), prepare.index("inject "))

    def test_an_injection_is_written_down_first_or_not_made(self):
        body = SESSION + CALLS + "exporter_pod() { echo pod; }\n"
        self.assertEqual(self.bash(body + "inject gpu-a 230 79").returncode, 0)
        self.assertEqual(self.read("saved/injections.tsv"), "gpu-a\tn-a\t230\t79\n")
        self.assertEqual(len(self.calls()), 1)
        self.out = os.path.join(self.tmp, "full")
        self.assertEqual(self.bash(body + 'rm -r "$SAVED"\ninject gpu-a 230 79').returncode, 1)
        self.assertEqual(self.calls(), [])

    def test_a_card_is_the_runs_to_clear_until_a_zero_was_accepted(self):
        body = SESSION + "exporter_pod() { echo pod; }\nk() { [[ -z \"$FAIL\" ]]; }\n"
        r = self.bash(body + "FAIL=\ninject gpu-a 230 79; inject gpu-b 310 0; FAIL=1; inject gpu-a 230 0; injected pending; "
                      "FAIL=; inject gpu-a 230 0; echo -; injected pending; echo -; injected")
        self.assertEqual(r.stdout, "gpu-a\tn-a\t230\t79\n-\n-\ngpu-a\tn-a\t230\t0\ngpu-b\tn-b\t310\t0\n", r.stderr)

    def test_the_operator_keeps_its_own_flags_and_one_recovery_switch(self):
        for want in ("yes", "no"):
            self.out = os.path.join(self.tmp, want)
            r = self.bash("""OPERATOR=op
k() { echo '["--leader-elect", "--gpu-fault-source=old"]'; }
chg() { printf '%s\\n' "${@: -1}"; }
operator_runs() { [[ "$1" == """ + want + """ ]]; }
set_operator """ + want)
            args = json.loads(r.stdout)
            self.assertEqual(args[:2], ["--leader-elect", "--gpu-fault-source=dcgm"])
            self.assertEqual("--gpu-fault-evict-serving" in args, want == "yes")

    def test_the_operator_has_settled_only_when_a_current_pod_holds_the_lease(self):
        flags = ["--gpu-fault-source=dcgm", "--gpu-fault-evict-serving"]
        c = {"containers": [{"args": flags, "image": "new"}]}
        dep = {"metadata": {"generation": 3}, "spec": {"replicas": 1, "template": {"spec": c}},
               "status": {"observedGeneration": 3, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1}}
        pod = {"metadata": {"name": "op-2"}, "spec": c}
        old = {"metadata": {"name": "op-1"}, "spec": {"containers": [{"args": flags, "image": "old"}]}}
        for ask, pods, holder, gen, rc in (("yes", [pod], "op-2_x", 3, 0), ("no", [pod], "op-2_x", 3, 1), ("yes", [pod], "op-1_x", 3, 1),
                                           ("yes", [pod, old], "op-2_x", 3, 1), ("yes", [old], "op-1_x", 3, 1), ("yes", [pod], "op-2_x", 4, 1)):
            self.out = tempfile.mkdtemp(dir=self.tmp)
            dep["metadata"]["generation"] = gen
            r = self.bash(f"""OPERATOR=op
k() {{ case "$*" in *lease*) echo {holder} ;; *pods*) echo '{json.dumps({"items": pods})}' ;; *) echo '{json.dumps(dep)}' ;; esac; }}
operator_runs {ask}""")
            self.assertEqual(r.returncode, rc, (ask, holder, gen, r.stderr))

    def test_every_uuid_the_exporter_gives_is_read(self):
        out = 'M{gpu="0",UUID="GPU-b",modelName="NVIDIA A10G"} 0\\nM{gpu="1",UUID="GPU-a",modelName="NVIDIA A10G"} 0\\n'
        r = self.bash(f"exporter_pod() {{ echo p; }}\nk() {{ printf '{out}'; }}\ncard_label n UUID; card_label n modelName")
        self.assertEqual(r.stdout.splitlines(), ["GPU-a", "GPU-b", "NVIDIA A10G"])
        self.out = os.path.join(self.tmp, "o2")
        r = self.bash(f"exporter_pod() {{ echo p; }}\nk() {{ printf '{out}'; return 1; }}\ncard_label n UUID")
        self.assertEqual((r.returncode, r.stdout), (1, ""))


    def test_each_node_has_one_card_and_real_ones_differ(self):
        for i, (env, a, b, rc) in enumerate((({}, "x", "x", 0), (EKS, "x", "y", 0), (EKS, "x", "x", 1), (EKS, "x\\nz", "y", 1), (EKS, "x", "", 1))):
            self.out = os.path.join(self.tmp, f"c{i}")
            r = self.bash(SESSION + f"""card_label() {{ if [[ "$1" == gpu-a ]]; then printf '{a}\\n'; else printf '{b}\\n'; fi; }}
cards_json""", **env)
            self.assertEqual((r.returncode, r.stdout), (rc, json.dumps({"gpu-a": a, "gpu-b": b}) + "\n" if rc == 0 else ""), (i, r.stderr))


class Cleaning(Case):
    TAGS = "engine operator-args operator-image gateway-key quota gitops-engine exporter nodehealth-gpu-a rbac argo-operator argo-root runner-ns"

    def clean(self, faulted="", stuck="", rc=0):
        """Runs the cleanup over a journal of every change, and returns its result and what it undid, in order."""
        r = self.bash(f"""echo {self.TAGS} | tr ' ' '\\n' >"$OUT/journal"
still_faulted() {{ echo "{faulted}"; }}
chg() {{
  case "$1" in
    tags) cat "$OUT/journal" ;;
    undo) echo "$2" >>"$OUT/undone"; [[ "$2" != "{stuck}" ]] && sed -i "/^$2$/d" "$OUT/journal" ;;
  esac
}}
trap cleanup EXIT
exit {rc}""")
        return r, self.read("undone").split()

    def test_everything_is_undone_newest_first(self):
        r, undone = self.clean()
        self.assertEqual((r.returncode, undone), (0, self.TAGS.split()), r.stderr)
        self.assertEqual(self.read("CLEANUP-INCOMPLETE"), "")

    def test_a_change_that_was_not_undone_fails_a_passing_run(self):
        for stuck in ("engine", "quota", "gateway-key", "gitops-engine", "exporter", "argo-root"):
            self.out = os.path.join(self.tmp, stuck)
            r, undone = self.clean(stuck=stuck)
            self.assertEqual((r.returncode, len(undone)), (1, 12), stuck)
            self.assertIn(f"not undone: {stuck}", self.read("CLEANUP-INCOMPLETE"))

    def test_the_fault_path_stays_whole_while_a_card_is_still_faulted(self):
        r, undone = self.clean(faulted="gpu-a (field 230)")
        self.assertEqual((r.returncode, undone), (1, ["engine", "gateway-key", "quota", "gitops-engine", "runner-ns"]))
        # The operator keeps the rights it needs for as long as it runs with the fault path on.
        self.assertIn("rbac", self.read("CLEANUP-INCOMPLETE"))

    def faulted(self, body, last=79):
        r = self.bash(SESSION + f"""printf 'gpu-a\\tn-a\\t230\\t{last}\\n' >"$SAVED/injections.tsv"
""" + """
date() { if [[ "$*" == +%s ]]; then echo $((SECONDS * 100)); else command date "$@"; fi; }
sleep() { command sleep 1; }
k() { echo n-a; }
inject() { echo "$*" >>"$OUT/wrote"; }
readback() { if [[ -s "$OUT/wrote" ]]; then echo 0; else echo 79; fi; }
untainted() { return 0; }
""" + body + "\nstill_faulted")
        return r.stdout.strip()

    def test_a_card_counts_as_cleared_only_when_zero_was_accepted_read_and_its_node_is_clear(self):
        for i, (body, want) in enumerate((("", ""), ("inject() { return 1; }", "gpu-a (field 230)"), ("readback() { return 1; }", "gpu-a (field 230)"),
                                          ("untainted() { return 1; }", "gpu-a (field 230)"), ("k() { return 1; }", "gpu-a (not read)"),
                                          # The node that held the value is gone, and the value was in its memory.
                                          ("k() { echo n-new; }\ninject() { return 1; }", ""))):
            self.out = os.path.join(self.tmp, f"f{i}")
            self.assertEqual(self.faulted(body), want, body)

    def test_a_reading_that_replaced_the_runs_own_is_reported_and_kept(self):
        self.assertEqual(self.faulted("readback() { echo 48; }", last=79), "gpu-a (field 230)")
        self.assertEqual(self.read("wrote"), "")

    def test_a_reading_that_came_after_the_run_cleared_its_own_is_reported_and_kept(self):
        self.assertEqual(self.faulted("readback() { echo 48; }", last=0), "gpu-a (field 230)")
        self.assertEqual(self.read("wrote"), "")

    def test_a_node_that_could_not_be_read_is_not_clear(self):
        taint = "platform.lkhun9311.github.io/gpu-fault"
        for i, (answer, want) in enumerate((("echo n other/taint", 0), ("echo n", 0), (f"echo n other/taint {taint}", 1), ("return 1", 1), ("true", 1))):
            self.out = os.path.join(self.tmp, f"u{i}")
            self.assertEqual(self.bash(f"k() {{ {answer}; }}\nuntainted n").returncode, want, answer)

    def test_a_signal_ends_the_wait_at_once_and_then_cleans_up_with_no_child_left(self):
        script = BEFORE + """
chg() { [[ "$1" != undo ]] || echo "$2" >>"$OUT/undone"; [[ "$1" != tags || -e "$OUT/undone" ]] || echo engine; }
""" + "trap cleanup EXIT\n" + "\n".join(x for x in AFTER.splitlines() if x.startswith("trap ")) + """
sleep 300 & LOAD_PID=$!
sleep 300 & WATCH_PIDS=("$!")
echo "$LOAD_PID ${WATCH_PIDS[*]}" >"$OUT/pids"
nap 300
"""
        p = subprocess.Popen(["bash", "-c", script, os.path.join(HERE, "run.sh"), self.out], env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        for _ in range(100):
            if self.read("pids").strip():
                break
            time.sleep(0.1)
        time.sleep(0.5)
        t = time.monotonic()
        p.send_signal(signal.SIGTERM)
        _, err = p.communicate(timeout=30)
        self.assertLess(time.monotonic() - t, 10)
        self.assertEqual((p.returncode, self.read("undone")), (143, "engine\n"), err)
        for pid in self.read("pids").split():
            with self.assertRaises(ProcessLookupError):
                os.kill(int(pid), 0)


class Repetition(Case):
    STUBS = SESSION + """
trace() { echo "$*" >>"$OUT/trace"; }
set_operator() { trace "operator $1"; }
set_rollout() { trace "rollout $1"; }
nodes_json() { echo "$SESSION_NODES"; }
engine_pod() { echo "eng u-old gpu-a"; }
readback() { cat "$OUT/$1.$2" 2>/dev/null || echo 0; }
inject() { trace "inject $*"; echo "$3" >"$OUT/$1.$2"; }
untainted() { return 0; }
load_running() { return 1; }
kill_load() { trace kill; }
start_watches() { trace watches; }
stop_watches() { trace "watches end"; }
clock_probe() { trace clock; echo '{"offset_s": 0, "half_rtt_s": 0.1}'; }
client() { trace load; echo '{"start": true}'; sleep 60; }
stop_load() { trace "load end"; kill "$LOAD_PID"; LOAD_PID=""; }
follow_recovery() { trace recover; }
return_probe() { trace probe; }
nap() { trace "nap $1"; }
echo '[]' >"$OUT/questions.json"
"""

    def trace(self):
        return self.read("trace").splitlines()

    def test_the_load_runs_from_before_the_fault_to_after_the_clear(self):
        r = self.bash(self.STUBS + "run_rep E1")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.trace(), ["operator yes", "rollout Recreate", "watches", "clock", "load", "nap 35", "inject gpu-a 230 79", "recover",
                                        "inject gpu-a 230 0", "probe", "load end", "clock", "watches end"])
        m = json.loads(self.read("reps/E1/rep.json"))
        self.assertEqual((m["complete"], m["protocol"], m["value"], m["stimulus_seen"], m["inject_ok"], m["clear_ok"], len(m["clock"])),
                         (True, score.PROTOCOL, "79", "79", True, True, 2))
        self.assertLessEqual({"session_nodes", "nodes_start", "nodes_end", "t_inj0", "t_inj1", "t_window_end", "t_clear0", "old_pod", "cards"}, set(m))

    def test_the_arms_differ_as_registered(self):
        for tag, first, wait in (("C1", ["operator no", "rollout Recreate"], "nap 601"), ("D1", ["operator no", "rollout Surge"], "nap 601"),
                                 ("S1", ["operator yes", "rollout Surge"], "recover"), ("N1", ["operator yes", "rollout Recreate"], "nap 130")):
            self.out = os.path.join(self.tmp, tag)
            self.bash(self.STUBS + f"run_rep {tag}")
            self.assertEqual(self.trace()[:2], first)
            self.assertIn(wait, self.trace())
            self.assertEqual(any(x.startswith("inject") for x in self.trace()), tag != "N1")

    def test_the_clear_does_not_write_over_a_reading_that_is_not_the_runs(self):
        self.bash(self.STUBS + 'follow_recovery() { echo 48 >"$OUT/gpu-a.230"; }\nrun_rep E1')
        self.assertEqual([x for x in self.trace() if x.startswith("inject")], ["inject gpu-a 230 79"])
        self.assertIs(json.loads(self.read("reps/E1/rep.json"))["clear_ok"], False)

    def test_an_injection_that_failed_is_recorded_as_one(self):
        self.bash(self.STUBS + 'inject() { trace "inject $*"; return 1; }\nrun_rep C1')
        m = json.loads(self.read("reps/C1/rep.json"))
        self.assertEqual((m["inject_ok"], m["clear_ok"], m["stimulus_seen"]), (False, False, "0"))

    def test_a_replaced_node_or_a_leftover_reading_stops_it_before_the_fault(self):
        for i, (body, want) in enumerate((("nodes_json() { echo '{\"gpu-a\": \"n-a\", \"gpu-b\": \"n-new\"}'; }", "not the two the session began with"),
                                          ('echo 1 >"$OUT/gpu-b.310"', "does not read 0"), ("untainted() { return 1; }", "is tainted"),
                                          ("load_running() { return 0; }", "still running"))):
            self.out = os.path.join(self.tmp, f"r{i}")
            r = self.bash(self.STUBS + body + '\nrun_rep E1; rc=$?; echo "$WHY"; exit $rc')
            self.assertEqual(r.returncode, 1)
            self.assertIn(want, r.stdout)
            self.assertFalse([x for x in self.trace() if x.startswith("inject")])

    def test_a_stopped_repetition_keeps_its_directory_says_why_and_leaves_no_fault(self):
        r = self.bash(self.STUBS + 'follow_recovery() { return 0; }\nclock_probe() { return 1; }\necho 79 >"$OUT/x"\nARMS="E1 E2"\nrun_study')
        self.assertEqual(r.returncode, 0, r.stderr)
        for tag in ("E1", "E2"):
            m = json.loads(self.read(f"reps/{tag}/rep.json"))
            self.assertEqual((m["complete"], m["stopped"]), (False, "the client's clock could not be read"))
        self.assertEqual(len(self.read("rep-stops.txt").splitlines()), 2)

    def test_end_rep_clears_what_a_stopped_repetition_left_and_nothing_else(self):
        self.bash(self.STUBS + """k() { [[ "$*" == *gpu-a* ]] && echo n-a || echo n-new; }
printf '%s\\tn-%s\\t%s\\t%s\\n' gpu-a a 230 79 gpu-a a 310 1 gpu-a a 310 0 gpu-b b 230 79 gpu-a a 311 1 >"$SAVED/injections.tsv"
echo 7 >"$OUT/gpu-a.311"
echo 79 >"$OUT/gpu-a.230"; echo 48 >"$OUT/gpu-b.230"; echo 5 >"$OUT/gpu-a.310"
end_rep""")
        self.assertEqual([x for x in self.trace() if x.startswith("inject")], ["inject gpu-a 230 0"])

    def test_a_repetition_that_does_not_fit_is_not_begun(self):
        r = self.bash(self.STUBS + 'CAP=$(($(date +%s) + 700))\nARMS="N1 E1"\nrun_study')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((os.listdir(os.path.join(self.out, "reps")), self.read("not-run.txt")[:3]), (["N1"], "E1 "))

    def test_the_two_gpu_readings_are_taken_around_the_recovery(self):
        body = self.STUBS.replace("follow_recovery() { trace recover; }\n", "") + """
mkdir -p "$OUT/d"; clock_probe >"$OUT/d/clock-before.json"
TARGET=eks n=0
engine_pod() { n=$((n + 1)); [[ -s "$OUT/moved" ]] && echo "new u-new gpu-b" || { echo 1 >"$OUT/moved"; echo "eng u-old gpu-a"; }; }
python3() { if [[ "$*" == *--progress* ]]; then echo x >>"$OUT/asked"; case $(wc -l <"$OUT/asked") in 1) echo waiting ;; 2) echo answered ;; *) echo sustained ;; esac; else command python3 "$@"; fi; }
gpu_sample() { trace "sample $1 $2"; echo "{\\"n\\": \\"$(wc -l <"$OUT/asked")\\"}"; }
follow_recovery "$OUT/d" E1 u-old gpu-a gpu-b "$(date +%s)"
"""
        r = self.bash(body)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([s["n"] for s in json.loads(self.read("d/rep.json"))["gpu_samples"]], ["2", "3"])
        self.assertEqual([x for x in self.trace() if x.startswith("sample")], ["sample new u-new"] * 2)

    def test_a_load_that_will_not_stop_is_killed_at_its_bound(self):
        r = self.bash("""STOP_LOAD_WAIT_S=2
k() { return 1; }
kill_load() { echo kill >>"$OUT/trace"; }
sleep 60 & LOAD_PID=$!; p=$LOAD_PID
stop_load /tmp/x; rc=$?
wait "$p" 2>/dev/null
echo "$rc [$LOAD_PID]\"""")
        self.assertEqual((r.stdout, self.trace()), ("1 []\n", ["kill"]), r.stderr)

    def test_a_verdict_that_could_not_be_written_is_not_a_pass(self):
        r = self.bash('python3() { echo "SERVING FAILOVER: PASS"; echo {} >"$OUT/verdict.json"; }\npublish')
        self.assertEqual((r.returncode, self.read("verdict.txt")), (0, "SERVING FAILOVER: PASS\n"))
        self.out = os.path.join(self.tmp, "o2")
        self.assertEqual(self.bash('python3() { echo "SERVING FAILOVER: PASS"; }\npublish').returncode, 1)


class Counter(Case):
    def counter(self, out, rc=0):
        with open(os.path.join(self.tmp, "kubectl"), "w") as f:
            f.write(f"#!/bin/sh\necho \"$*\" >>\"$KUBECTL_LOG\"\nprintf '%s' '{out}'\nexit {rc}\n")
        return subprocess.run(["bash", os.path.join(HERE, "engine-success.sh"), "c", "ns", "pod", "8000"], env=self.env,
                              capture_output=True, text=True, timeout=30)

    def test_the_counter_is_summed_inside_the_engine(self):
        r = self.counter('vllm:request_success_total{finished_reason="stop"} 3.0\nvllm:request_success_total{finished_reason="length"} 4.0\nother 9\n')
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "7"), r.stderr)
        with open(self.env["KUBECTL_LOG"]) as f:
            self.assertIn(" exec ", f.read())

    def test_a_missing_counter_is_not_zero(self):
        for out, rc in (("other 9\n", 0), ("", 1)):
            r = self.counter(out, rc)
            self.assertEqual((r.returncode, r.stdout), (1, ""), (out, rc))


if __name__ == "__main__":
    unittest.main()
