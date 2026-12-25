"""Tests for the runner's shell parts that decide before or without a cluster, driven through a fake kubectl."""

import os
import stat
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))

FAKE_KUBECTL = """#!/bin/sh
echo "$*" >>"$FAKE_LOG"
case "$*" in
  *" exec "*) printf '%s' "$FAKE_EXEC_OUT"; exit "${FAKE_EXEC_RC:-0}" ;;
  *"get application"*) printf '%s' "$FAKE_APP"; exit 0 ;;
  *"patch application"*) exit 0 ;;
  *"get --raw"*) exit 1 ;;
esac
exit 1
"""


class Runner(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        bin_dir = os.path.join(self.tmp, "bin")
        os.makedirs(bin_dir)
        k = os.path.join(bin_dir, "kubectl")
        with open(k, "w") as f:
            f.write(FAKE_KUBECTL)
        os.chmod(k, os.stat(k).st_mode | stat.S_IEXEC)
        self.log = os.path.join(self.tmp, "calls")
        self.env = {**os.environ, "PATH": bin_dir + os.pathsep + os.environ["PATH"], "FAKE_LOG": self.log}

    def calls(self):
        if not os.path.exists(self.log):
            return []
        with open(self.log) as f:
            return f.read().splitlines()

    def run_sh(self, out, **env):
        e = {**self.env, "TARGET": "kind", "CONTEXT": "kind-x", "DEADLINE": "9999999999", **env}
        return subprocess.run(["bash", os.path.join(HERE, "run.sh"), out], env=e, capture_output=True, text=True, timeout=60)

    def test_a_used_output_directory_is_refused_before_the_cluster(self):
        out = os.path.join(self.tmp, "out")
        os.makedirs(os.path.join(out, "saved"))
        open(os.path.join(out, "saved", "injected"), "w").close()
        r = self.run_sh(out)
        self.assertEqual(r.returncode, 2, r.stderr)
        self.assertIn("not empty", r.stderr)
        self.assertEqual(self.calls(), [], "the cluster was touched before the refusal")

    def test_the_closed_study_is_refused_on_eks_before_the_cluster(self):
        r = self.run_sh(os.path.join(self.tmp, "closed"), TARGET="eks", CONTEXT="c", CONFIRM_CONTEXT="c", OPERATOR_IMAGE="x")
        self.assertEqual(r.returncode, 2, r.stderr)
        self.assertIn("closed on EKS", r.stderr)
        self.assertEqual(self.calls(), [])

    def test_a_short_paid_control_is_refused(self):
        r = self.run_sh(os.path.join(self.tmp, "fresh"), TARGET="eks", CONTEXT="c", CONFIRM_CONTEXT="c",
                        OPERATOR_IMAGE="x", CTRL_WINDOW="60")
        self.assertEqual(r.returncode, 2, r.stderr)
        self.assertIn("300", r.stderr)
        self.assertEqual(self.calls(), [])

    def counter(self, exec_out, rc=0):
        env = {**self.env, "FAKE_EXEC_OUT": exec_out, "FAKE_EXEC_RC": str(rc)}
        return subprocess.run(["bash", os.path.join(HERE, "engine-success.sh"), "c", "ns", "pod", "8000"],
                              env=env, capture_output=True, text=True, timeout=30)

    def test_the_counter_is_read_inside_the_engine(self):
        r = self.counter('vllm:request_success_total{finished_reason="stop"} 3.0\n'
                         'vllm:request_success_total{finished_reason="length"} 4.0\nother 9\n')
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "7"), r.stderr)
        self.assertTrue(all(" exec " in c for c in self.calls()), self.calls())

    def test_the_runner_reads_the_counter_through_the_reader(self):
        # The reader's tests say nothing if the runner goes back to the Pod proxy for the engine's port.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertIn('engine-success.sh" "$CONTEXT" "$NS" "$pod" "$PORT"', src)
        self.assertNotIn("$pod:$PORT/proxy", src)

    def test_node_identity_covers_the_study_nodes_only(self):
        # V5 compares these snapshots, so a CPU node joining the cluster must not appear in them.
        with open(os.path.join(HERE, "run.sh")) as f:
            line = next(x for x in f if x.startswith("node_uids()"))
        self.assertIn("node_selector", line)
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertIn('eks) echo "-l $GPU_LABEL=true"', src)

    def test_the_exporter_is_restored_from_what_was_saved(self):
        # The cleanup must not assume which exporter configuration the cluster ran before the study.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertNotIn("kubectl kustomize config/dcgm-exporter |", src)
        self.assertIn('k create -f "$SAVED/exporter-before.json"', src)

    def test_a_pinned_archive_records_its_supplied_commit_as_clean(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        start = src.index("provenance_revision() {")
        fn = src[start:src.index("\n}\n", start) + 3]
        script = fn + '\ngit() { echo "git was called" >&2; return 1; }\nprovenance_revision\n'
        commit = "1" * 40
        r = subprocess.run(["bash", "-c", script], env={**os.environ, "PINNED_COMMIT": commit},
                           capture_output=True, text=True, timeout=30)
        self.assertEqual((r.returncode, r.stdout.splitlines(), r.stderr),
                         (0, [f"commit={commit}", "dirty=0"], ""))

    def test_a_missing_counter_is_not_zero(self):
        for out, rc in (("other 9\n", 0), ("", 1)):
            r = self.counter(out, rc)
            self.assertEqual((r.returncode, r.stdout), (1, ""), (out, rc))


    def argo(self, verb, app_json=""):
        env = {**self.env, "FAKE_APP": app_json}
        return subprocess.run(["bash", os.path.join(HERE, "argo-auto.sh"), verb, "c", "app",
                               os.path.join(self.tmp, "argo-app")],
                              env=env, capture_output=True, text=True, timeout=30)

    def test_argo_automation_is_restored_exactly(self):
        # An Application that pruned nothing before the study must not prune after it.
        app = '{"spec":{"syncPolicy":{"automated":{"enabled":false,"selfHeal":true}}}}'
        self.assertEqual(self.argo("save", app).returncode, 0)
        self.assertEqual(self.argo("restore").returncode, 0)
        patches = [c for c in self.calls() if "patch application" in c]
        self.assertEqual(len(patches), 2, patches)
        self.assertIn('"op":"remove"', patches[0])
        self.assertIn('{"spec":{"syncPolicy":{"automated":{"enabled":false,"selfHeal":true}}}}', patches[1])

    def test_argo_without_automation_is_left_alone(self):
        # Nothing was removed, so nothing is turned on afterwards.
        self.assertEqual(self.argo("save", '{"spec":{"syncPolicy":{}}}').returncode, 0)
        self.assertEqual(self.argo("restore").returncode, 0)
        self.assertEqual([c for c in self.calls() if "patch application" in c], [])

    def test_a_node_that_could_not_be_read_is_not_clear(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        body = src[src.index("tainted() {"):src.index("# clear_quarantine:")]
        for answer, want in (("echo other/taint", 0), ("echo", 0),
                             ("echo other/taint platform.lkhun9311.github.io/gpu-fault", 1), ("return 1", 1)):
            r = subprocess.run(["bash", "-c", f"k() {{ {answer}; }}\n{body}\nuntainted n"], capture_output=True, text=True)
            self.assertEqual(r.returncode, want, f"{answer}: {r.stderr}")

    def test_the_new_engines_counter_is_first_read_after_the_old_pod_is_gone(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        move = src[src.index("    E | S)\n      local deadline"):]
        self.assertLess(move.index('! pod_gone "$old_name" "$old_uid"'), move.index('"$other" before)'))
        body = src[src.index("pod_gone() {"):src.index("# untainted needs")]
        for answer, want in (("echo old", 1), ("echo", 0), ("echo newer", 0), ("return 1", 1)):
            r = subprocess.run(["bash", "-c", f"NS=n LOG=/dev/null\nk() {{ {answer}; }}\n{body}\npod_gone eng old"])
            self.assertEqual(r.returncode, want, answer)

    def grant_and_clean(self, existing):
        """Runs the grant and the cleanup's removal against a store of objects, and returns what is left of it."""
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        grant = src[src.index("grant_operator_moves() {"):]
        grant = grant[:grant.index("\n}\n") + 3]
        clean = src[src.index('    if [[ -e "$SAVED/rbac-run" ]]; then'):]
        clean = clean[:clean.index("\n    fi\n") + 8]
        store = os.path.join(self.tmp, "store")
        with open(store, "w") as f:
            f.writelines(f"{kind} theirs\n" for kind in existing)
        stub = f"""
        SAVED={self.tmp} SYS=s LOG=/dev/null STORE={store}
        source {HERE}/lib.sh
        operator_dep() {{ echo deploy/op; }}
        k() {{
          case "$*" in
            *"get deploy/op"*) echo operator ;;
            "create -f -"|"apply -f -") python3 -I -c '
import sys, re
store, verb = sys.argv[1:]
have = dict(l.split(" ", 1) for l in open(store).read().splitlines())
rc = 0
for doc in sys.stdin.read().split("---"):
    kind = re.search("kind: (ClusterRole(Binding)?)$", doc, re.M).group(1)
    label = re.search("failover-run: \\"?([0-9a-f]+)", doc)
    if kind in have and verb == "create":
        rc = 1
        continue
    have[kind] = label.group(1) if label else have.get(kind, "none")
open(store, "w").writelines(f"{{k}} {{v}}\\n" for k, v in have.items())
sys.exit(rc)' "$STORE" "$1" ;;
            "delete clusterrolebinding,clusterrole -l failover-run="*)
              run=${{4#failover-run=}}; run=${{run%% *}}; sed -i "/ $run$/d" "$STORE" ;;
            "delete clusterrolebinding,clusterrole failover-serving-eviction"*) : >"$STORE" ;;
          esac
        }}
        """
        r = subprocess.run(["bash", "-c", stub + grant + "grant_operator_moves; rc=$?\n" + clean + "exit $rc"],
                           capture_output=True, text=True, timeout=30)
        with open(store) as f:
            return r.returncode, f.read().split("\n")[:-1], r.stderr

    def test_the_grant_is_removed_again(self):
        self.assertEqual(self.grant_and_clean([]), (0, [], ""))

    def test_a_grant_that_was_there_already_survives_the_cleanup(self):
        # The run stops, and only what it created goes: a leftover of an interrupted run or another study is not its own.
        for existing in (["ClusterRole", "ClusterRoleBinding"], ["ClusterRole"], ["ClusterRoleBinding"]):
            rc, left, err = self.grant_and_clean(existing)
            self.assertNotEqual(rc, 0, f"{existing}: the run went on over a grant it did not make")
            self.assertEqual(left, [f"{kind} theirs" for kind in existing], err)

    def test_cleanup_confirms_the_clear_before_turning_the_fault_path_off(self):
        # A latched fault outlives an operator that no longer reads it, so the restore waits for the taint to go.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        body = src[src.index("cleanup() {"):src.index("trap cleanup EXIT")]
        self.assertIn("clear_quarantine", body)
        self.assertLess(body.index("clear_quarantine"), body.index('operator-deploy.json" ]]'))
        # Each step that turns part of the fault path off is guarded, not only the exit code.
        for marker in ('operator-deploy.json" ]]', 'exporter-touched" ]]', 'nodehealths-created" ]]', 'argo-$app" ]]'):
            line = next(x for x in body.splitlines() if marker in x)
            self.assertIn('-z "$quarantined" &&', line, line)
        self.assertIn('[[ -z "$quarantined" ]] || exit 1', body)

    def test_cleanup_marks_an_incomplete_clear_for_every_target(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        body = src[src.index("cleanup() {"):src.index("trap cleanup EXIT")]
        common = body[:body.index('if [[ "$TARGET" == eks ]]')]
        self.assertIn('if [[ -n "$quarantined" ]]; then', common)
        self.assertIn('echo "$quarantined" >"$OUT/CLEANUP-INCOMPLETE"', common)

    def test_the_repetitions_directory_exists_before_any_repetition(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertLess(src.index('mkdir -p "$OUT/reps"'), src.index("for tag in $ARMS; do"))

    def test_a_load_that_will_not_stop_is_bounded(self):
        # A lost stop file would otherwise hold the repetition for the client's whole hour, past the deadline.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertNotIn('wait "$load_pid"', src)
        self.assertIn('stop_load "$stopfile" "$load_pid" || load_stuck=1', src)
        fn = src[src.index("stop_load() {"):]
        fn = fn[:fn.index("\n}\n")]
        self.assertIn("TEARDOWN_RESERVE", fn)
        self.assertIn("kill_load", fn)
        rep = src[src.index("run_rep() {"):src.index("clock_probe() {")]
        self.assertLess(rep.index('inject "$faulted" "$field" 0'), rep.index('[[ -z "$load_stuck" ]]'))

    def test_stop_load_confirms_the_client_process_is_gone(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertIn("load_running() {", src)
        running = src[src.index("load_running() {"):src.index("\n}\n", src.index("load_running() {"))]
        self.assertIn('|| return 0', running)
        self.assertIn('[[ "$state" != stopped ]]', running)
        stop = src[src.index("stop_load() {"):src.index("\n}\n", src.index("stop_load() {"))]
        self.assertIn("if load_running; then", stop)
        self.assertIn("kill_load || return 1", stop)
        self.assertIn("load_running && return 1", stop)

    def test_stop_load_timeout_returns_immediately_after_killing_the_client(self):
        # A timed-out load is already invalid, so another status probe cannot change the result.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        stop = src[src.index("stop_load() {"):src.index("\n}\n", src.index("stop_load() {"))]
        timed_out = stop[stop.index('if [[ -n "$timed_out" ]]'):stop.index("  fi", stop.index('if [[ -n "$timed_out" ]]'))]
        self.assertNotIn("load_running", timed_out)

    def test_stop_load_fails_after_its_bound_even_when_cleanup_succeeds(self):
        # Killing the local stream at the bound can truncate load.jsonl, so later cleanup cannot make the sample valid.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        stop = src[src.index("stop_load() {"):src.index("\n}\n", src.index("stop_load() {"))] + "\n}\n"
        script = stop + r'''
kl() { return 0; }
kill_load() { echo kill >>"$TRACE"; return 0; }
load_running() { echo check >>"$TRACE"; return 1; }
LOG=/dev/null
RUNNER_NS=test
LOAD_TIMEOUT_S=0
DEADLINE=0
TEARDOWN_RESERVE=0
sleep 30 &
pid=$!
stop_load /tmp/stop-test "$pid"
rc=$?
wait "$pid" 2>/dev/null || true
exit "$rc"
'''
        trace = os.path.join(self.tmp, "stop-trace")
        r = subprocess.run(["bash", "-c", script], env={**os.environ, "TRACE": trace},
                           capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 1, (r.stdout, r.stderr))
        with open(trace) as f:
            self.assertEqual(f.read().splitlines(), ["kill"])

    def test_a_repetition_refuses_a_surviving_load_client(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        rep = src[src.index("run_rep() {"):src.index("clock_probe() {")]
        refusal = 'echo "NOT RUN: a load client is still running"\n    return 1'
        self.assertIn(refusal, rep)
        self.assertLess(rep.index(refusal), rep.index('/scripts/load.py'))

    def test_a_repetition_cleans_up_a_load_client_three_times_before_refusing(self):
        # A previous client can take several observations to disappear, so a transient survivor must not forfeit the repetition.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        rep = src[src.index("run_rep() {"):src.index("\n}\n", src.index("run_rep() {"))] + "\n}\n"
        script = rep + r'''
OUT=$1
DEADLINE=9999999999
TEARDOWN_RESERVE=0
RUNNER_NS=test
LOG=/dev/null
set_operator() { return 0; }
set_rollout() { return 0; }
rep_budget() { echo 0; }
engine_pod() { echo "pod uid node-a"; }
other_node() { echo node-b; }
log() { return 0; }
node_uids() { echo '{}'; }
load_checks=0
load_running() {
  load_checks=$((load_checks + 1))
  echo check >>"$OUT/trace"
  ((load_checks < 4))
}
kill_load() { echo kill >>"$OUT/trace"; return 0; }
sleep() { echo "sleep:$1" >>"$OUT/trace"; }
start_watches() { echo started >>"$OUT/trace"; return 1; }
run_rep E1
'''
        out = os.path.join(self.tmp, "rep")
        os.makedirs(out)
        subprocess.run(["bash", "-c", script, "test", out], capture_output=True, text=True, timeout=30)
        with open(os.path.join(out, "trace")) as f:
            trace = f.read().splitlines()
        self.assertEqual(trace, ["check", "kill", "check", "sleep:5", "kill", "check", "sleep:5", "kill", "check", "started"])

    def test_every_repetition_reapplies_operator_and_rollout_settings(self):
        # Each cell must repeat the convergence setup rehearsed on kind even when the requested settings are unchanged.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        rep = src[src.index("run_rep() {"):src.index("\n}\n", src.index("run_rep() {"))] + "\n}\n"
        script = rep + r'''
OUT=$1
SAVED=$OUT/saved
mkdir -p "$SAVED"
DEADLINE=9999999999
TEARDOWN_RESERVE=0
set_operator() { printf 'operator:%s\n' "$1" >>"$OUT/trace"; printf '%s\n' "$1" >"$SAVED/operator-evict"; }
set_rollout() { printf 'rollout:%s\n' "$1" >>"$OUT/trace"; printf '%s\n' "$1" >"$SAVED/rollout"; }
rep_budget() { echo 0; }
engine_pod() { return 1; }
run_rep C1 >/dev/null || true
run_rep C2 >/dev/null || true
'''
        out = os.path.join(self.tmp, "repeat-setup")
        os.makedirs(out)
        r = subprocess.run(["bash", "-c", script, "test", out], capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 0, (r.stdout, r.stderr))
        with open(os.path.join(out, "trace")) as f:
            self.assertEqual(f.read().splitlines(),
                             ["operator:no", "rollout:Recreate", "operator:no", "rollout:Recreate"])
        self.assertNotIn('$SAVED/operator-evict', src)
        self.assertNotIn('$SAVED/rollout', src)

    def test_repetition_rollouts_have_a_ten_minute_cap(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertIn("REP_ROLL_WAIT_S=600", src)
        rep = src[src.index("run_rep() {"):src.index("\n}\n", src.index("run_rep() {"))]
        self.assertIn('set_rollout Surge "$REP_ROLL_WAIT_S"', rep)
        self.assertIn('set_rollout Recreate "$REP_ROLL_WAIT_S"', rep)
        prepare = src[src.index("prepare() {"):src.index("# One repetition.")]
        self.assertIn("set_rollout Recreate", prepare)
        self.assertNotIn("REP_ROLL_WAIT_S", prepare)

    def test_a_rollout_timeout_is_a_not_run(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        start = src.index("set_rollout() {")
        rollout = src[start:src.index("\n}\n", start) + 3]
        start = src.index("run_rep() {")
        rep = src[start:src.index("\n}\n", start) + 3]
        script = rollout + rep + r'''
TARGET=kind
NS=test
ENGINE=engine
LOG=/dev/null
ROLL_WAIT_S=300
REP_ROLL_WAIT_S=600
OUT=$1
mkdir -p "$OUT/reps"
k() { return 0; }
wait_until() { return 1; }
converged() { return 0; }
set_operator() { return 0; }
run_rep E1
'''
        r = subprocess.run(["bash", "-c", script, "test", self.tmp], capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 2, (r.stdout, r.stderr))
        self.assertTrue(r.stdout.startswith("NOT RUN: the engine did not settle within 600 s"), r.stdout)
        self.assertIn('echo "NOT RUN: $rollout_why"', rep)
        self.assertIn("return 2", rep)

    def test_not_run_records_include_the_reason(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        loop = src[src.index("for tag in $ARMS; do"):src.index("done\nnode_uids")]
        self.assertIn('log "$tag $why"', loop)
        self.assertIn('echo "$tag $why" >>"$OUT/not-run.txt"', loop)

    def test_watch_covers_explains_how_each_interval_handles_truncation(self):
        # The comment must identify the stamp precisely because different rules read different intervals.
        with open(os.path.join(HERE, "score.py")) as f:
            src = f.read()
        comment = """    # A truncated stamp records when watch.py read the end of input, so it is the stream's end-of-input time.
    # Each rule checks its interval separately: validity checks the window for V4, and score_return checks the clear.
"""
        self.assertIn(comment, src)

    def test_the_clock_probe_comment_describes_clock_probe(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        comment = """# clock_probe: the client Pod's clock against this host's, as offset = client - midpoint, within half the round trip.
# load.py stamps on the client's clock; score.py moves those stamps onto this host's with these two probes.
clock_probe() {"""
        self.assertIn(comment, src)

    def test_the_injected_sample_outlives_every_repetition(self):
        # DCGM's own samples overtake an injected one once its offset passes, which would end the fault mid-measurement.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        consts = "".join(x + "\n" for x in src.splitlines() if x.split("=")[0] in
                         ("STEADY_S", "SUSTAIN_S", "MOVE_BOUND_S", "QUIET_S", "LOAD_TIMEOUT_S"))
        fns = "".join(src[src.index(name + "() {"):].split("\n}\n")[0] + "\n}\n" for name in ("rep_budget", "fault_offset"))
        for window in ("300", "1200"):
            script = consts + f"CTRL_WINDOW={window}\n" + fns + 'o=$(fault_offset); for a in C N B E S; do ' \
                '(( o > $(rep_budget $a) )) || { echo "short for $a"; exit 1; }; done; echo "$o"'
            r = subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=30)
            self.assertEqual(r.returncode, 0, (window, r.stdout, r.stderr))
        self.assertNotIn("OFFSET_S=900", src)
        self.assertIn("--offset \"$(fault_offset)\"", src)

    def test_prepare_preflights_the_offset_with_a_benign_sample_and_clear(self):
        # Either node can receive a fault, so preparation must prove the offset on both before running a cell.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        prepare = src[src.index("prepare() {"):src.index("\n}\n", src.index("prepare() {"))] + "\n}\n"
        baseline = 'inject "$n" "$FIELD_SBE" 0 >>"$LOG" 2>&1 || stop "baseline injection on $n"'
        loop = 'for n in "${NODES[@]}"; do'
        fault = 'inject "$n" "$FIELD_SBE" 1'
        seen_fault = 'wait_until 60 readback_is "$n" "$FIELD_SBE" 1'
        clear = 'inject "$n" "$FIELD_SBE" 0'
        seen_clear = 'wait_until 60 readback_is "$n" "$FIELD_SBE" 0'
        for marker in (fault, seen_fault, clear, seen_clear):
            self.assertIn(marker, prepare)
        fault_pos = prepare.index(fault)
        preflight = prepare[prepare.rfind(loop, 0, fault_pos):prepare.index("  done", fault_pos)]
        self.assertLess(preflight.index(loop), preflight.index(fault))
        self.assertLess(prepare.index(baseline), prepare.index(fault))
        self.assertLess(preflight.index(fault), preflight.index(seen_fault))
        self.assertLess(preflight.index(seen_fault), preflight.index(clear))
        self.assertLess(preflight.index(clear), preflight.index(seen_clear))
        for line in preflight.splitlines()[1:]:
            self.assertIn('$n', line, line)

    def test_eks_prepare_refuses_any_non_spot_gpu_node_before_mutation(self):
        # The owner permits the paid cell only when every selected GPU node is Spot capacity.
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        prepare = src[src.index("prepare() {"):src.index("\n}\n", src.index("prepare() {"))] + "\n}\n"
        self.assertIn(r'eks\.amazonaws\.com/capacityType', prepare)
        self.assertIn('[[ "$capacity" == SPOT ]] || stop', prepare)
        self.assertLess(prepare.index('[[ "$capacity" == SPOT ]] || stop'),
                        prepare.index('k create namespace "$RUNNER_NS"'))

    def test_the_runner_restores_argo_through_the_helper(self):
        with open(os.path.join(HERE, "run.sh")) as f:
            src = f.read()
        self.assertNotIn('"automated":{"prune":true,"selfHeal":true}', src)
        self.assertIn('argo-auto.sh" restore', src)
        self.assertIn('argo-auto.sh" save', src)


if __name__ == "__main__":
    unittest.main()
