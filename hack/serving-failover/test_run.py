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
        self.refused("registered repetitions", **EKS, ARMS="H1 K1")
        self.refused("WINDOW", **EKS, WINDOW="300")
        self.refused("WINDOW", WINDOW="601")
        self.refused("always cleans up", **EKS, KEEP="1")

    def test_a_tag_that_is_not_registered_or_comes_twice_or_out_of_order_is_refused(self):
        for arms in ("E1 E1", "E1 H1", "../../x", "E5", "E1 *"):
            self.refused("ARMS must be registered", ARMS=arms)

    def test_a_deadline_without_room_for_preparation_and_cleanup_is_refused(self):
        for left in (-10, 600, 5460 + 900 - 60):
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
        self.assertEqual([float(x) for x in self.lib("echo $WINDOW_S $QUIET_S $LOAD_INTERVAL_S")], [score.WINDOW_S, score.QUIET_S, score.INTERVAL_S])
        self.assertGreater(float(self.lib("echo $STEADY_S")[0]), score.STEADY_S)

    def test_the_arms_come_in_blocks_and_never_twice_in_a_row(self):
        tags = self.lib("echo $STUDY_TAGS")
        middle = [t[0] for t in tags if t[0] in "LES"]
        self.assertEqual([sorted(middle[i:i + 3]) for i in range(0, 12, 3)], [["E", "L", "S"]] * 4)
        self.assertFalse([a for a, b in zip(middle, middle[1:]) if a == b])
        got = self.lib('for a in H K L E S F G; do echo "$a:$(arm_flags $a):$(arm_rollout $a):$(arm_signals $a && echo signal):$(arm_stalls $a && echo stall)"; done')
        on = "--gpu-fault-evict-serving"
        self.assertEqual(got, [f"H:{on}:Recreate::", "K::Recreate:signal:stall", "L:--engine-liveness-probe:Recreate:signal:stall", f"E:{on}:Recreate:signal:stall",
                               f"S:{on}:Surge:signal:stall", f"F:{on}:Recreate:signal:", f"G:{on}:Surge:signal:"])
        self.assertEqual((score.STALLED, score.SURGE), (("K", "L", "E", "S"), ("S", "G")))

    def test_every_wait_of_the_runner_is_in_the_budget(self):
        with open(os.path.join(HERE, "lib.sh")) as f:
            lib = f.read()
        budgets = lib[lib.index("prepare_budget_s() {"):lib.index("# study_budget_s:")]
        waits = set(re.findall(r'wait_until "\$(\w+)"', SRC)) - {"wait_s"}
        self.assertEqual({w for w in waits if w not in budgets}, set())
        self.assertEqual(set(re.findall(r'set_rollout \S+(?: "\$tag"\)")? "\$(\w+)"', SRC)), {"ENGINE_START_WAIT_S", "ROLL_WAIT_S"})
        # The two short looks at a load and at a Pod that was just deleted are among the calls.
        self.assertEqual(set(re.findall(r'wait_until "?(\d+)', SRC)), {"20"})

    def test_the_fault_outlives_every_repetition(self):
        got = [int(x) for x in self.lib("for t in $STUDY_TAGS; do measure_budget_s $t; done; fault_offset_s")]
        self.assertGreater(got[-1], max(got[:-1]))

    def test_the_first_repetition_has_time_to_replace_the_engine_of_the_trial(self):
        self.assertGreaterEqual(int(self.lib('setup_budget_s H1 ""')[0]), int(self.lib("echo $ROLL_WAIT_S")[0]))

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
        # The one other delete is the frozen engine's Pod, by its UID.
        self.assertEqual([x.split(" -f ")[0] for x in deletes], ['k delete --raw "/api/v1/namespaces/$NS/pods/$name"'])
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
        # The zero that hides a real Xid is written in the same breath as the look for one, and never after a wait.
        self.assertRegex(prepare, r'never_faulted "\$n" \|\| stop "\$WHY"\n    inject "\$n" "\$FIELD_XID" 0 ')
        self.assertEqual(prepare.count('"$FIELD_XID" 0'), 1)

    def test_an_injection_is_written_down_first_or_not_made(self):
        body = SESSION + CALLS + "exporter_pod() { echo pod; }\n"
        self.assertEqual(self.bash(body + "inject gpu-a 230 79").returncode, 0)
        self.assertEqual(self.read("saved/injections.tsv"), "gpu-a\tn-a\t230\t79\n")
        self.assertEqual(len(self.calls()), 1)
        self.out = os.path.join(self.tmp, "full")
        self.assertEqual(self.bash(body + 'rm -r "$SAVED"\ninject gpu-a 230 79').returncode, 1)
        self.assertEqual(self.calls(), [])

    def test_a_card_is_the_runs_to_clear_until_a_zero_was_accepted(self):
        body = SESSION + "exporter_pod() { echo pod; }\nk() { cat >/dev/null; [[ -z \"$FAIL\" ]]; }\n"
        r = self.bash(body + "FAIL=\ninject gpu-a 230 79; inject gpu-b 310 0; FAIL=1; inject gpu-a 230 0; injected pending; "
                      "FAIL=; inject gpu-a 230 0; echo -; injected pending; echo -; injected")
        self.assertEqual(r.stdout, "gpu-a\tn-a\t230\t79\n-\n-\ngpu-a\tn-a\t230\t0\ngpu-b\tn-b\t310\t0\n", r.stderr)

    def test_the_operator_keeps_its_own_flags_and_gets_only_the_arms(self):
        for want in ("--gpu-fault-evict-serving", "--engine-liveness-probe", ""):
            self.out = tempfile.mkdtemp(dir=self.tmp)
            r = self.bash("""OPERATOR=op
k() { echo '["--leader-elect", "--gpu-fault-source=old", "--gpu-fault-evict-serving", "--engine-liveness-probe"]'; }
chg() { printf '%s\\n' "${@: -1}"; }
operator_runs() { [[ "$1" == \"""" + want + """\" ]]; }
set_operator \"""" + want + '"')
            args = json.loads(r.stdout)
            self.assertEqual(args[:2], ["--leader-elect", "--gpu-fault-source=dcgm"])
            self.assertEqual([a for a in args if "evict" in a or "liveness" in a], want.split())

    def test_the_operator_has_settled_only_when_a_current_pod_holds_the_lease(self):
        flags = ["--gpu-fault-source=dcgm", "--gpu-fault-evict-serving"]
        c = {"containers": [{"args": flags, "image": "new"}]}
        dep = {"metadata": {"generation": 3}, "spec": {"replicas": 1, "template": {"spec": c}},
               "status": {"observedGeneration": 3, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1}}
        pod = {"metadata": {"name": "op-2"}, "spec": c}
        on = "--gpu-fault-evict-serving"
        old = {"metadata": {"name": "op-1"}, "spec": {"containers": [{"args": flags, "image": "old"}]}}
        for ask, pods, holder, gen, rc in ((on, [pod], "op-2_x", 3, 0), ("", [pod], "op-2_x", 3, 1), (on + " --engine-liveness-probe", [pod], "op-2_x", 3, 1), (on, [pod], "op-1_x", 3, 1),
                                           ("yes", [pod, old], "op-2_x", 3, 1), (on, [old], "op-1_x", 3, 1), (on, [pod], "op-2_x", 4, 1)):
            self.out = tempfile.mkdtemp(dir=self.tmp)
            dep["metadata"]["generation"] = gen
            r = self.bash(f"""OPERATOR=op
k() {{ case "$*" in *lease*) echo {holder} ;; *pods*) echo '{json.dumps({"items": pods})}' ;; *) echo '{json.dumps(dep)}' ;; esac; }}
operator_runs "{ask}\"""")
            self.assertEqual(r.returncode, rc, (ask, holder, gen, r.stderr))

    def test_every_uuid_the_exporter_gives_is_read(self):
        out = 'M{gpu="0",UUID="GPU-b",modelName="NVIDIA A10G"} 0\\nM{gpu="1",UUID="GPU-a",modelName="NVIDIA A10G"} 0\\n'
        r = self.bash(f"exporter_pod() {{ echo p; }}\nk() {{ printf '{out}'; }}\ncard_label n UUID; card_label n modelName")
        self.assertEqual(r.stdout.splitlines(), ["GPU-a", "GPU-b", "NVIDIA A10G"])
        self.out = os.path.join(self.tmp, "o2")
        r = self.bash(f"exporter_pod() {{ echo p; }}\nk() {{ printf '{out}'; return 1; }}\ncard_label n UUID")
        self.assertEqual((r.returncode, r.stdout), (1, ""))


    def test_an_engine_that_was_frozen_is_deleted_by_its_uid_before_the_next_one_is_waited_for(self):
        body = """NS=n FROZEN="eng u-1"
k() { case "$*" in *delete*) cat >"$OUT/body"; echo "$*" >"$OUT/path"; [[ -z "$GONE" ]] ;; *) echo "$NOW" ;; esac; }
"""
        r = self.bash(body + 'GONE= NOW=u-2 replace_frozen; echo "$? [$FROZEN]"')
        self.assertEqual(r.stdout, "0 []\n", r.stderr)
        self.assertEqual(json.loads(self.read("body"))["preconditions"], {"uid": "u-1"})
        self.assertIn("/api/v1/namespaces/n/pods/eng", self.read("path"))
        for i, (now, want) in enumerate((("", "0 []"), ("u-2", "0 []"), ("u-1", "1 [eng u-1]"))):
            self.out = os.path.join(self.tmp, f"g{i}")
            self.assertEqual(self.bash(body + f'GONE=1 NOW={now} replace_frozen; echo "$? [$FROZEN]"').stdout.strip(), want)

    def test_a_new_rollout_waits_only_after_the_frozen_engine_was_replaced(self):
        for frozen, want in (("eng u-1", ["replace", "wait"]), ("", ["wait"])):
            self.out = os.path.join(self.tmp, "f" + frozen[-1:])
            self.bash(f"""FROZEN="{frozen}"
k() {{ :; }}
replace_frozen() {{ echo replace >>"$OUT/calls"; }}
wait_until() {{ echo wait >>"$OUT/calls"; }}
set_rollout Recreate 600 no""")
            self.assertEqual(self.calls(), want)

    def test_the_engine_is_asked_where_nothing_but_the_engine_can_be_silent(self):
        body = 'k() { echo "$*" >>"$OUT/calls"; echo pod-ip.test; }\nengine_answers eng 10 >/dev/null'
        self.bash(body, **EKS)
        self.assertTrue(self.calls()[0].startswith("-n serve-a exec eng -- python3 -c"), self.calls())
        self.assertIn("http://localhost:8000/v1/chat/completions", self.read("calls"))
        self.out = os.path.join(self.tmp, "kind")
        self.bash(body)
        self.assertIn("-n failover-client exec client", self.read("calls"))
        self.assertIn("http://pod-ip.test:8090/", self.read("calls"))

    def test_the_trial_freeze_stops_the_run_unless_silence_follows_an_answer(self):
        def trial(answers):
            self.out = tempfile.mkdtemp(dir=self.tmp)
            r = self.bash(SESSION + f"""answers=({" ".join(answers)})
engine_pod() {{ echo "eng u-old gpu-b"; }}
engine_answers() {{ echo x >>"$OUT/n"; [[ "${{answers[$(($(wc -l <"$OUT/n") - 1))]}}" == y ]] && echo '{{"token": true}}' || echo '{{"token": false}}'; }}
chg() {{ echo "$*" >>"$OUT/calls"; }}
try_freeze
echo "$FROZEN\"""")
            return r.returncode, self.calls(), r.stdout.strip()
        self.assertEqual(trial("yny"), (0, ["freeze freeze failover eng failover-client stopper-1", "undo freeze"], "eng u-old"))
        self.assertEqual([trial(a)[0] for a in ("nny", "yyy", "ynn")], [1, 1, 1])

    def test_the_pod_that_freezes_has_one_privilege(self):
        got = subprocess.run(["bash", "-c", f". {HERE}/lib.sh; stopper_manifest s ns node 0"], capture_output=True, text=True, timeout=30).stdout
        self.assertIn("hostPID: true", got)
        for line in ("privileged: false", "allowPrivilegeEscalation: false", "capabilities: {drop: [ALL]}", "automountServiceAccountToken: false"):
            self.assertIn(line, got)
        for word in ("hostPath", "hostNetwork", "add:"):
            self.assertNotIn(word, got)

    def test_an_engine_has_settled_only_with_the_probe_its_arm_asks_for(self):
        for probe, ask, env, rc in ((True, "yes", EKS, 0), (True, "no", EKS, 1), (False, "yes", EKS, 1), (False, "no", EKS, 0), (True, "no", {}, 0)):
            self.out = tempfile.mkdtemp(dir=self.tmp)
            dep = {"metadata": {"generation": 1}, "status": {k: 1 for k in ("observedGeneration", "replicas", "updatedReplicas", "readyReplicas", "availableReplicas")},
                   "spec": {"strategy": {"type": "Recreate"}, "template": {"spec": {"containers": [{"livenessProbe": {}} if probe else {}]}}}}
            r = self.bash(f"k() {{ echo '{json.dumps(dep)}'; }}\nengine_pod() {{ :; }}\nconverged Recreate {ask}", **env)
            self.assertEqual(r.returncode, rc, (probe, ask, r.stderr))

    def test_each_node_has_one_card_and_real_ones_differ(self):
        for i, (env, a, b, rc) in enumerate((({}, "x", "x", 0), (EKS, "x", "y", 0), (EKS, "x", "x", 1), (EKS, "x\\nz", "y", 1), (EKS, "x", "", 1))):
            self.out = os.path.join(self.tmp, f"c{i}")
            r = self.bash(SESSION + f"""card_label() {{ if [[ "$1" == gpu-a ]]; then printf '{a}\\n'; else printf '{b}\\n'; fi; }}
cards_json""", **env)
            self.assertEqual((r.returncode, r.stdout), (rc, json.dumps({"gpu-a": a, "gpu-b": b}) + "\n" if rc == 0 else ""), (i, r.stderr))


class Cleaning(Case):
    TAGS = "freeze engine operator-args operator-image gateway-key quota gitops-engine exporter nodehealth-gpu-a rbac argo-operator argo-root runner-ns"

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
        for stuck in ("freeze", "engine", "quota", "gateway-key", "gitops-engine", "exporter", "argo-root"):
            self.out = os.path.join(self.tmp, stuck)
            r, undone = self.clean(stuck=stuck)
            self.assertEqual((r.returncode, len(undone)), (1, 13), stuck)
            self.assertIn(f"not undone: {stuck}", self.read("CLEANUP-INCOMPLETE"))

    def test_what_thaws_stays_for_as_long_as_something_is_frozen(self):
        for fails, code, kept in ((1, 0, False), (9, 1, True)):
            self.out = os.path.join(self.tmp, f"z{fails}")
            r = self.bash(f"""printf 'freeze\\nengine\\nrunner-ns\\n' >"$OUT/journal"; : >"$SAVED/change-freeze.json"
chg() {{
  case "$1" in
    tags) cat "$OUT/journal" ;;
    undo) echo "$2" >>"$OUT/undone"
      [[ "$2" != freeze || $(grep -c freeze "$OUT/undone") -gt {fails} ]] && sed -i "/^$2$/d" "$OUT/journal" ;;
  esac
}}
trap cleanup EXIT
exit 0""")
            self.assertEqual((r.returncode, "runner-ns" in self.read("journal")), (code, kept), r.stderr)
            self.assertEqual("runner-ns" in self.read("undone"), not kept)

    def test_the_fault_path_stays_whole_while_a_card_is_still_faulted(self):
        r, undone = self.clean(faulted="gpu-a (field 230)")
        self.assertEqual((r.returncode, undone), (1, ["freeze", "engine", "gateway-key", "quota", "gitops-engine", "runner-ns"]))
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

    def test_a_fault_still_on_its_way_lands_before_the_cleanup_looks(self):
        script = BEFORE + """
chg() { [[ "$1" != undo ]] || echo "undo $2" >>"$OUT/trace"; [[ "$1" != tags || -e "$OUT/trace" && "$(tail -1 "$OUT/trace")" == undo* ]] || echo freeze; }
still_faulted() { echo looked >>"$OUT/trace"; }
trap cleanup EXIT
trap 'exit 143' TERM
(sleep 3; echo landed >>"$OUT/trace") & FAULT_PIDS=("$!")
echo ready >"$OUT/ready"
wait "${FAULT_PIDS[0]}"
sleep 60
"""
        p = subprocess.Popen(["bash", "-c", script, os.path.join(HERE, "run.sh"), self.out], env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        for _ in range(100):
            if self.read("ready"):
                break
            time.sleep(0.05)
        p.send_signal(signal.SIGTERM)
        _, err = p.communicate(timeout=40)
        self.assertEqual((p.returncode, self.read("trace").split("\n")[:3]), (143, ["landed", "looked", "undo freeze"]), err)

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
set_rollout() { trace "rollout $1 $3"; }
nodes_json() { echo "$SESSION_NODES"; }
engine_pod() { echo "eng u-old gpu-a"; }
k() { [[ "$*" != *livenessProbe* ]] || echo "${LIVE:-}"; }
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
engine_answers() { trace "ask $1"; if [[ -e "$OUT/frozen" ]]; then echo '{"token": false}'; else echo '{"token": true}'; fi; }
engine_at_end() { trace end; echo null; }
freeze_state() { trace "state $1"; echo '{"stopped": 2, "running": 0}'; }
chg() { trace "chg $1"; case "$1" in freeze) : >"$OUT/frozen"; echo '{"done": true}' ;; undo) rm -f "$OUT/frozen" ;; esac; }
nap() { (($1 < 100)) && trace "nap $1" || trace "nap window"; }
echo '[]' >"$OUT/questions.json"
"""

    def trace(self):
        return self.read("trace").splitlines()

    def test_the_fault_comes_between_two_direct_questions_and_ends_after_the_evidence(self):
        r = self.bash(self.STUBS + "run_rep K1")
        self.assertEqual(r.returncode, 0, r.stderr)
        t = self.trace()
        # The signal and the freeze are started side by side, so either can be first.
        self.assertEqual(sorted(t[7:9]), ["chg freeze", "inject gpu-a 230 79"])
        self.assertEqual(t[:7] + t[9:], ["operator ", "rollout Recreate no", "ask eng", "watches", "clock", "load", "nap 35",
                                         "ask eng", "nap window", "end", "state stopper-0", "load end", "clock", "watches end", "chg undo", "inject gpu-a 230 0"])
        m = json.loads(self.read("reps/K1/rep.json"))
        self.assertEqual([m[k] for k in ("complete", "protocol", "value", "stimulus_seen", "inject_ok", "freeze_ok", "window_s")],
                         [True, score.PROTOCOL, "79", "79", True, True, 600])
        self.assertEqual((m["direct_before"], m["direct_after"], m["freeze_end"]), ({"token": True}, {"token": False}, {"stopped": 2, "running": 0}))
        self.assertLessEqual({"session_nodes", "nodes_start", "nodes_end", "t_fault0", "t_fault1", "t_window_end", "engine_end", "old_pod", "clock"}, set(m))

    def test_the_arms_differ_as_registered(self):
        on = "--gpu-fault-evict-serving"
        for tag, first, stall, inject in (("L1", ["operator --engine-liveness-probe", "rollout Recreate yes"], True, True), ("K1", ["operator ", "rollout Recreate no"], True, True), ("E1", ["operator " + on, "rollout Recreate no"], True, True),
                                          ("S1", ["operator " + on, "rollout Surge no"], True, True), ("F1", ["operator " + on, "rollout Recreate no"], False, True),
                                          ("G1", ["operator " + on, "rollout Surge no"], False, True), ("H1", ["operator " + on, "rollout Recreate no"], False, False)):
            self.out = os.path.join(self.tmp, tag)
            r = self.bash(self.STUBS + f'run_rep {tag}; echo "$FROZEN"')
            self.assertEqual(self.trace()[:2], first)
            self.assertEqual(("chg freeze" in self.trace(), "inject gpu-a 230 79" in self.trace()), (stall, inject), tag)
            self.assertEqual(r.stdout.strip(), "eng u-old" if stall else "")
            m = json.loads(self.read(f"reps/{tag}/rep.json"))
            self.assertEqual((m["freeze_ok"], m["inject_ok"]), (True if stall else None, True if inject else None))

    def test_the_probe_is_recorded_from_the_pod_itself(self):
        for live, want in (("10", 10), ("", None)):
            self.out = os.path.join(self.tmp, "p" + live)
            self.bash(self.STUBS + "run_rep L1", LIVE=live)
            self.assertEqual(json.loads(self.read("reps/L1/rep.json")).get("liveness_period_s", "absent"), want)

    def test_every_arm_waits_to_the_same_moment_after_the_fault(self):
        for tag, want in (("K1", 602), ("G1", 602), ("H1", 122)):
            self.out = os.path.join(self.tmp, "w" + tag)
            self.bash(self.STUBS + 'nap() { echo "$1" >>"$OUT/naps"; }\nrun_rep ' + tag)
            self.assertAlmostEqual(int(self.read("naps").split()[-1]), want, delta=6)

    def test_a_fault_that_failed_is_recorded_as_one(self):
        self.bash(self.STUBS + 'inject() { return 1; }\nchg() { trace "chg $1"; [[ "$1" != freeze ]]; }\nrun_rep K1')
        m = json.loads(self.read("reps/K1/rep.json"))
        self.assertEqual((m["inject_ok"], m["freeze_ok"], m["stimulus_seen"]), (False, False, "0"))
        # A freeze that failed may still have stopped something, so it is undone all the same.
        self.assertIn("chg undo", self.trace())

    def test_the_clear_does_not_write_over_a_reading_that_is_not_the_runs(self):
        self.bash(self.STUBS + 'engine_at_end() { echo 48 >"$OUT/gpu-a.230"; echo null; }\nrun_rep E1')
        self.assertEqual([x for x in self.trace() if x.startswith("inject")], ["inject gpu-a 230 79"])

    def test_an_engine_that_cannot_be_thawed_ends_the_study(self):
        r = self.bash(self.STUBS + 'chg() { [[ "$1" != undo ]] && echo "{}"; }\nARMS="K1 E1"\nrun_study')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(os.listdir(os.path.join(self.out, "reps")), ["K1"])
        self.assertIn("could not be thawed", self.read("rep-stops.txt") + self.read("not-run.txt"))

    def test_a_replaced_node_or_a_leftover_reading_stops_it_before_the_fault(self):
        for i, (body, want) in enumerate((("nodes_json() { echo '{\"gpu-a\": \"n-a\", \"gpu-b\": \"n-new\"}'; }", "not the two the session began with"),
                                          ('echo 1 >"$OUT/gpu-b.310"', "does not read 0"), ("untainted() { return 1; }", "is tainted"),
                                          ("load_running() { return 0; }", "still running"),
                                          ("engine_answers() { echo '{\"token\": false}'; }", "did not answer a direct request"))):
            self.out = os.path.join(self.tmp, f"r{i}")
            r = self.bash(self.STUBS + body + '\nrun_rep E1; rc=$?; echo "$WHY"; exit $rc')
            self.assertEqual(r.returncode, 1)
            self.assertIn(want, r.stdout)
            self.assertFalse([x for x in self.trace() if x.startswith(("inject", "chg freeze"))])

    def test_a_stopped_repetition_keeps_its_directory_says_why_and_leaves_no_fault(self):
        r = self.bash(self.STUBS + 'clock_probe() { return 1; }\necho 79 >"$OUT/x"\nARMS="E1 E2"\nrun_study')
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
        self.assertIn("chg undo", self.trace())

    def test_a_repetition_that_does_not_fit_is_not_begun(self):
        r = self.bash(self.STUBS + 'CAP=$(($(date +%s) + 1300))\nARMS="H1 S1"\nrun_study')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual((os.listdir(os.path.join(self.out, "reps")), self.read("not-run.txt")[:3]), (["H1"], "S1 "))

    def test_the_engine_at_the_end_is_named_with_every_card_seen(self):
        body = SESSION + """TARGET=eks
engine_pod() { echo "eng u-new gpu-b"; }
k() { printf 'GPU-b\\nGPU-b\\n'; }
card_label() { [[ "$1" == gpu-a ]] && echo GPU-a || printf 'GPU-b\\nGPU-c\\n'; }
"""
        got = json.loads(self.bash(body + "engine_at_end gpu-a gpu-b").stdout)
        self.assertEqual((got["uid"], got["engine_uuids"], got["faulted_uuids"], got["other_uuids"]), ("u-new", ["GPU-b"], ["GPU-a"], ["GPU-b", "GPU-c"]))
        self.out = os.path.join(self.tmp, "none")
        self.assertEqual(self.bash(body + "k() { return 1; }\nengine_at_end gpu-a gpu-b").stdout.count('"engine_uuids": []'), 1)
        self.out = os.path.join(self.tmp, "gone")
        self.assertEqual(self.bash(body + "engine_pod() { return 1; }\nengine_at_end gpu-a gpu-b").stdout, "null\n")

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
        r = self.bash('python3() { echo "SERVING FAILOVER: COMPLETE"; echo {} >"$OUT/verdict.json"; }\npublish')
        self.assertEqual((r.returncode, self.read("verdict.txt")), (0, "SERVING FAILOVER: COMPLETE\n"))
        self.out = os.path.join(self.tmp, "o2")
        self.assertEqual(self.bash('python3() { echo "SERVING FAILOVER: COMPLETE"; }\npublish').returncode, 1)


if __name__ == "__main__":
    unittest.main()
