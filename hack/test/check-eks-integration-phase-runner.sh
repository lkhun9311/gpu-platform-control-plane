#!/usr/bin/env bash
# Checks hack/eks-integration/lib.sh's run_phases and finish_run with stand-in phases, touching no cluster.
#   1. A phase past its budget is stopped with everything it started, so no command it ran outlives it and the runner
#      moves on near the budget rather than when that command would have ended.
#   2. A phase with a zero budget, which only records why it is not run, is recorded as done, not as stopped.
#   3. A wait that times out inside a phase leaves the namespace's Pods, describe output and events and every node's
#      conditions and requests beside the phase's verdict, and names the scheduler's complaint in the FAILED reason.
#   4. A phase past its budget ends its own run's load generators in the client Pod and leaves another run's running.
#   5. A late rehearsal log is redacted and added to SHA256SUMS without invalidating the sealed archive.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d "${TMPDIR:-/tmp}/eksint-runner-XXXXXX") || exit 1
MARK=eksint-runner-check-$$
trap 'pkill -f "$MARK" 2>/dev/null; [ -n "${KEEP_TMP:-}" ] || rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

# shellcheck source=hack/eks-integration/lib.sh
. "$REPO/hack/eks-integration/lib.sh" || exit 2
# The archive lives under a path named like a home directory, so a line naming it is what redaction must catch.
OUT=$TMP/home/example/run
mkdir -p "$OUT"
LOG=$OUT/run.log
exec 3>/dev/null
DEADLINE=$(($(date +%s) + 3600))
TEARDOWN_RESERVE=0
NS_H=none
LOADGEN=/tmp/loadgen-20260101t000000z-aaaaaa
k() { :; }
skip() { mkdir -p "$OUT/$1"; printf 'SKIPPED: %s\n' "$2" >"$OUT/$1/verdict.txt"; }
budget_of() { case "$1" in hang) echo 2 ;; placeholder) echo 0 ;; esac; }
fn_of() { case "$1" in hang) echo phase_hang ;; placeholder) echo phase_placeholder ;; esac; }
# The hanging phase waits on a command substitution, as kubectl calls inside phases do, and its child holds the
# phase's output pipe; the marker names that child so a survivor can be found.
phase_hang() { local x; x=$(bash -c "exec -a $MARK sleep 120"); echo "$x"; }
phase_placeholder() { mkdir -p "$OUT/placeholder"; echo "SKIPPED: stand-in" >"$OUT/placeholder/verdict.txt"; }

PHASES="hang placeholder"
check_t0=$(date +%s)
run_phases
check_took=$(($(date +%s) - check_t0))
if ((check_took <= 20)); then ok "the runner moved on ${check_took}s after starting a phase with a 2 s budget"
else bad "the runner took ${check_took}s past a phase with a 2 s budget; a command the phase ran held it"; fi
if pgrep -f "$MARK" >/dev/null; then bad "a command the stopped phase ran is still running"
else ok "nothing the stopped phase ran is left"; fi
grep -q $'^hang\tfailed' "$OUT/phases.tsv" && ok "the hanging phase is recorded as failed" ||
  bad "the hanging phase is not recorded as failed: $(tr '\n' ';' <"$OUT/phases.tsv")"
grep -q $'^placeholder\tdone' "$OUT/phases.tsv" && ok "the zero-budget phase is recorded as done" ||
  bad "the zero-budget phase is recorded as: $(grep placeholder "$OUT/phases.tsv")"

# Two runs share the client Pod, and one of them times out.
# The Pod's /proc is a directory here and kill only records its argument, so no process of this machine is touched.
# Mutation that turns this red: match every /tmp/loadgen in end_loadgens again.
mkdir -p "$TMP/proc/11" "$TMP/proc/12" "$TMP/proc/13"
printf '%s\0-url\0http://x\0' "$LOADGEN" >"$TMP/proc/11/cmdline"
printf '%s\0-url\0http://x\0' /tmp/loadgen-20260101t000000z-bbbbbb >"$TMP/proc/12/cmdline"
printf 'sleep\0infinity\0' >"$TMP/proc/13/cmdline"
k() {
  [ "$3 $4" = "exec gwha-client" ] || return 0
  shift 5
  local -a argv=("$@")
  argv[2]="kill() { echo \"\$@\" >>$TMP/killed; }; ${argv[2]//\/proc\//$TMP/proc/}"
  "${argv[@]}"
}
: >"$TMP/killed"
PHASES=hang
run_phases
[ "$(cat "$TMP/killed")" = 11 ] && ok "a timeout ended its own run's load generator and left the other run's" ||
  bad "a timeout ended these processes, want 11 alone: $(tr '\n' ' ' <"$TMP/killed")"
# The runner starts, copies and ends its load generators by the run's own name, never by the shared one.
shared=$(grep -nE '/tmp/loadgen([^-]|$)' "$REPO/hack/eks-integration/run.sh" "$REPO/hack/eks-integration/lib.sh")
[ -z "$shared" ] && ok "the runner names no load generator without its run" || bad "a load generator without its run's name: $shared"

# An EC2 host name, assembled here so that this file holds none, for the runner's redaction to remove.
node_host=$(printf 'ip-%s' 10-0-1-2)
# A stand-in kubectl whose wait times out on a Pod the scheduler cannot place, as the client Pod's wait did on EKS.
k() {
  case "$*" in
    *" wait "*) echo "error: timed out waiting for the condition on pods/stuck" >&2; return 1 ;;
    *"describe pods"*) printf 'Name: stuck\nNode: <none>\nStatus: Pending\n' ;;
    *"get events"*) printf '%s\n' 'LAST SEEN TYPE REASON OBJECT MESSAGE' \
      '5s Warning FailedScheduling pod/stuck 0/2 nodes are available: 2 Insufficient cpu.' ;;
    *"get nodes -o json"*) sed "s/NODE_HOST/$node_host/g" <<'J'
{"items":[{"metadata":{"name":"NODE_HOST.example.internal","labels":{"node.kubernetes.io/instance-type":"t3.large"}},
 "spec":{},"status":{"allocatable":{"cpu":"1930m","memory":"7000Mi"},"conditions":[{"type":"Ready","status":"True"}]}}]}
J
      ;;
    *"get pods -A -o json"*)
      # The shell opened the snapshot's file before this ran, so a snapshot inside the archive is visible here.
      find "$OUT" -name '*.json' >"$TMP/snapshots-in-archive"
      sed "s/NODE_HOST/$node_host/g" <<'J'
{"items":[{"metadata":{"namespace":"study","name":"collector"},"spec":{"nodeName":"NODE_HOST.example.internal",
 "containers":[{"resources":{"requests":{"cpu":"1","memory":"1Gi"}}}]},"status":{"phase":"Running"}},
 {"metadata":{"namespace":"study","name":"init-heavy"},"spec":{"nodeName":"NODE_HOST.example.internal",
 "overhead":{"cpu":"50m"},
 "initContainers":[{"name":"side","restartPolicy":"Always","resources":{"requests":{"cpu":"100m"}}},
  {"name":"prep","resources":{"requests":{"cpu":"400m"}}}],
 "containers":[{"resources":{"requests":{"cpu":"200m"}}}]},"status":{"phase":"Running"}},
 {"metadata":{"namespace":"study","name":"app-heavy"},"spec":{"nodeName":"NODE_HOST.example.internal",
 "initContainers":[{"name":"side","restartPolicy":"Always","resources":{"requests":{"cpu":"100m"}}},
  {"name":"prep","resources":{"requests":{"cpu":"50m"}}}],
 "containers":[{"resources":{"requests":{"cpu":"300m"}}}]},"status":{"phase":"Running"}},
 {"metadata":{"namespace":"done","name":"job"},"spec":{"nodeName":"NODE_HOST.example.internal",
 "containers":[{"resources":{"requests":{"cpu":"500m"}}}]},"status":{"phase":"Succeeded"}}]}
J
      ;;
    *) printf 'NAME READY\nstuck 0/1\n' ;;
  esac
}
# Every wait in run.sh goes through kwait, so a timeout anywhere in a phase is diagnosed, not only the one checked here.
bare=$(grep -nE '(^|[^a-z_])run k -n [^ ]+ (wait --for|rollout status)' "$REPO/hack/eks-integration/run.sh")
[ -z "$bare" ] && ok "run.sh has no wait outside kwait" || bad "run.sh waits outside kwait: $(tr '\n' ';' <<<"$bare")"
# A phase whose loadgens fell behind their rates has no verdict, so each load phase ends on the client check.
for ph in phase_ha phase_linger phase_redis; do
  body=$(awk -v f="$ph() {" '$0 == f {on = 1} on {print} on && /^}/ {exit}' "$REPO/hack/eks-integration/run.sh")
  grep -q 'client_kept_up "$D" || return 1' <<<"$body" && ok "$ph fails when its client did not keep up" ||
    bad "$ph does not fail when its client did not keep up"
done
budget_of() { echo 60; }
fn_of() { echo phase_stall; }
phase_stall() { kwait ns wait --for=condition=Ready pod/stuck --timeout=1s || return 1; echo "not reached"; }
PHASES=stall
run_phases
S=$OUT/stall/stall-1
grep -q $'^stall\tfailed' "$OUT/phases.tsv" && ok "the phase whose wait timed out is recorded as failed" ||
  bad "the phase whose wait timed out is recorded as: $(grep stall "$OUT/phases.tsv")"
for f in pods.txt describe-pods.txt events.txt nodes.txt what.txt; do
  [ -s "$S/$f" ] && ok "the stall left $f" || bad "the stall left no $f in $S"
done
grep -q 'Insufficient cpu' "$OUT/stall/verdict.txt" && ok "the verdict names the scheduler's complaint" ||
  bad "the verdict does not name the scheduler's complaint: $(cat "$OUT/stall/verdict.txt" 2>/dev/null)"
# The init-heavy Pod reserves what the scheduler counts: its init step with the sidecar beside it (500m) exceeds its
# containers with the sidecar (300m), plus its overhead (50m), so 550m.
# The app-heavy Pod's containers run beside its sidecar, so 400m, more than its init step's 150m.
grep -q 'cpu requested 1950m of allocatable 1930m' "$S/nodes.txt" &&
  ok "the node view counts effective requests of running Pods and not the finished one's" ||
  bad "the node view is: $(tr '\n' ';' <"$S/nodes.txt" 2>/dev/null)"
[ -s "$TMP/snapshots-in-archive" ] && bad "the whole-cluster snapshot was written inside the archive: $(head -1 "$TMP/snapshots-in-archive")" ||
  ok "the whole-cluster snapshot is kept outside the archive"
grep -q 'conditions: Ready=True' "$S/nodes.txt" && ok "the node view carries the node's conditions" ||
  bad "the node view carries no conditions"

echo "a line naming $OUT" >>"$LOG"
if finish_run; then ok "the archive sealed"; else bad "the archive did not seal"; fi
REHEARSE_LOG=$TMP/rehearse.log
printf 'the operator ran from /home/example/workspace\n' >"$REHEARSE_LOG"
if add_redacted_file_to_archive "$REHEARSE_LOG" "$OUT" rehearse.log; then
  ok "the late rehearsal log was added to the archive"
else
  bad "the late rehearsal log could not be added to the archive"
fi
grep -q '/home/example' "$OUT/rehearse.log" &&
  bad "the copied rehearsal log names the operator home: $(head -1 "$OUT/rehearse.log")" ||
  ok "the copied rehearsal log names no operator home"
# sha256sum -c checks only the files it lists, so the late log must be listed for the archive to vouch for it.
grep -q '  rehearse.log$' "$OUT/SHA256SUMS" && ok "SHA256SUMS lists the late rehearsal log" ||
  bad "SHA256SUMS does not list the late rehearsal log"
(cd "$OUT" && sha256sum --quiet -c SHA256SUMS) >/dev/null 2>&1 && ok "the sealed archive verifies against SHA256SUMS" ||
  bad "the sealed archive fails its own SHA256SUMS: $(cd "$OUT" && sha256sum --quiet -c SHA256SUMS 2>&1 | head -2 | tr '\n' ';')"
grep -rq '/home/example' "$OUT" && bad "the sealed archive names a home path: $(grep -rh '/home/example' "$OUT" | head -1)" ||
  ok "the sealed archive names no home path"
grep -rqF "$node_host" "$OUT" && bad "the sealed archive names a node: $(grep -rhF "$node_host" "$OUT" | head -1)" ||
  ok "the sealed archive names no node"
exit "$fail"
