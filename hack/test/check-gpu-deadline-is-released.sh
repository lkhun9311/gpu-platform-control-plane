#!/usr/bin/env bash
# Checks that a GPU deadline registered just before a later step fails is removed by the teardown and named in the
# session's file until then, for each of the three purchase paths of hack/eks-gitops-session.sh.
#
#   bash hack/test/check-gpu-deadline-is-released.sh
#
# aws is a shell function that keeps the schedules it was asked to create in a file, so nothing reaches the cloud.
# The lines under test are the session's own: the arming block of gpu_up, train_run and prefix_run, from its ttl_arm
# to its "GPU deadline armed" line, and the whole of gpu_down and train_down.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
SESSION="$PWD/hack/eks-gitops-session.sh"
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

# scenario PATH FAILURE: prints what the session's own lines leave behind, one fact per line.
# FAILURE is lease (the lease write fails), record (the name cannot be written) or none.
scenario() {
  local path="$1" failure="$2" ex="$W/$1-$2"
  mkdir -p "$ex"
  EXDIR="$ex" SESSION="$SESSION" FLOW="$path" FAILURE="$failure" bash -c '
set -uo pipefail
STUDY="" NODEGROUP=gpu_single TRAIN_GROUP=gpu_single CLUSTER=stub REGION=ap-northeast-2 SERVE_CARDS=1
WAIT_GPU_NODE=0 WAIT_GPU_GONE=5 SESSION_CALL=30 SESSION_SCALE_DOWN_EXTRA=0 LEASE_KEY=stub gpu_min=30
TTL_ROLE_ARN=arn:aws:iam::111122223333:role/stub
GPU_TTL_FILE="$EXDIR/gpu-ttl-schedule.txt" GPU_INSTANCES_FILE="$EXDIR/gpu-instances.txt" SCALED_UP="" GPU_ARMED="" GPU_DEADLINE=""
DDP_COLLECTORS=() AR_COLLECTORS=()
[[ "$FAILURE" != record ]] || GPU_TTL_FILE="$EXDIR/no-such-directory/gpu-ttl-schedule.txt"
: >"$EXDIR/schedules"; : >"$EXDIR/calls"; : >"$EXDIR/said"
log() { :; }
ok() { printf "ok %s\n" "$*" >>"$EXDIR/said"; }
bad() { printf "bad %s\n" "$*" >>"$EXDIR/said"; }
kc() { return 1; }
ready_names() { :; }
record_instance_time() { :; }
phase_kill_all() { :; }
# gpu_down reads the group once before it finds nothing left, and a wait between reads has no place in a test.
sleep() { :; }
phase_mono() { date +%s; }
paid_phase() { shift 2; "$@"; }
lease_set_gpu() { [[ "$FAILURE" != lease ]] || { echo "lease: could not write" >&2; return 1; }; }
aws() {
  echo "aws $*" >>"$EXDIR/calls"
  case "$*" in
    "eks describe-nodegroup"*desiredSize*) echo 0 ;;
    "scheduler list-schedules"*) paste -sd" " "$EXDIR/schedules" ;;
    "scheduler create-schedule"*) shift 3; echo "$1" >>"$EXDIR/schedules" ;;
    "scheduler get-schedule"*) grep -qx -- "$4" "$EXDIR/schedules" ;;
    "scheduler delete-schedule"*) sed -i "/^$4\$/d" "$EXDIR/schedules" ;;
  esac
}
. hack/lib/session-teardown.sh
. hack/lib/gpu-ttl.sh
block="$(awk -v f="$FLOW" '"'"'$0 ~ "^" f "\\(\\) \\{" {inside=1} inside && /^  if ! ttl_arm / {take=1} take {print} take && /^  ok "GPU deadline armed/ {exit} inside && /^}/ {exit}'"'"' "$SESSION")"
[[ "$block" == *"ttl_arm"*"GPU deadline armed"* ]] || { echo "block=missing"; exit 0; }
eval "arm() { $block
}"
eval "$(awk "/^gpu_down\\(\\) \\{/,/^}/" "$SESSION")"
eval "$(awk "/^train_down\\(\\) \\{/,/^}/" "$SESSION")"
arm 2>>"$EXDIR/err"; echo "arm=$?"
echo "armed_mark=${GPU_ARMED:-none}"
echo "held_after_arm=$(paste -sd" " "$EXDIR/schedules")"
echo "file_after_arm=$(cat "$GPU_TTL_FILE" 2>/dev/null || echo absent)"
# What the watchdog would conclude if it ran now, before any teardown: the schedule is this session'"'"'s own or it is a leftover.
billing_left="schedule=$(paste -sd" " "$EXDIR/schedules"); "
residue_own_gpu_ttl "$GPU_TTL_FILE"
echo "census_after_arm=own:[${own_gpu_ttl}] left:[${billing_left}]"
if [[ "$FLOW" == gpu_up ]]; then gpu_down 2>>"$EXDIR/err"; else train_down 2>>"$EXDIR/err"; fi
echo "held_after_teardown=$(paste -sd" " "$EXDIR/schedules")"
echo "file_after_teardown=$(cat "$GPU_TTL_FILE" 2>/dev/null || echo absent)"
echo "armed_mark_after_teardown=${GPU_ARMED:-none}"
echo "deletes=$(grep -c "scheduler delete-schedule" "$EXDIR/calls")"
echo "scale_ups=$(grep -c "update-nodegroup-config" "$EXDIR/calls")"
'
}
fact() { sed -n "s/^$1=//p" <<<"$out"; }

for path in gpu_up train_run prefix_run; do
  out="$(scenario "$path" lease)"
  name="$(fact held_after_arm)"
  if [[ "$(fact block)" == missing ]]; then
    bad "$path: its arming block was not found, so nothing below was checked"
    continue
  fi
  # The premise: the failure really happens after a schedule exists, or the rest would pass on a path that armed nothing.
  if [[ "$(fact arm)" == 1 && "$name" == gpu-ttl-stub-gpu_single-* ]] && grep -q 'bad could not add the GPU deadline to the session lease' "$W/$path-lease/said"; then
    ok "$path: the lease write fails after the schedule $name exists"
  else
    bad "$path: the scenario did not fail at the lease write with a schedule registered: $out"
  fi
  if [[ "$(fact armed_mark)" == 1 && "$(fact file_after_arm)" == "$name" && "$(fact census_after_arm)" == "own:[$name] left:[]" ]]; then
    ok "$path: the schedule is marked and named in the session's file at once, so a census reads it as the session's own"
  else
    bad "$path: after the failed lease write: mark $(fact armed_mark), file $(fact file_after_arm), census $(fact census_after_arm)"
  fi
  if [[ -z "$(fact held_after_teardown)" && "$(fact deletes)" == 1 && "$(fact file_after_teardown)" == absent && "$(fact armed_mark_after_teardown)" == none && "$(fact scale_ups)" == 0 ]]; then
    ok "$path: the teardown deletes the schedule once, removes the file and buys nothing"
  else
    bad "$path: after the teardown: held [$(fact held_after_teardown)], deletes $(fact deletes), file $(fact file_after_teardown), scale-ups $(fact scale_ups)"
  fi

  out="$(scenario "$path" record)"
  if [[ "$(fact arm)" == 1 && -n "$(fact held_after_arm)" && -z "$(fact held_after_teardown)" && "$(fact deletes)" == 1 ]]; then
    ok "$path: a name that cannot be written still ends with the schedule deleted"
  else
    bad "$path: with an unwritable name file: $out"
  fi

  out="$(scenario "$path" none)"
  name="$(fact held_after_arm)"
  if [[ "$(fact arm)" == 0 && -n "$name" && "$(fact file_after_arm)" == "$name" && "$(fact armed_mark)" == 1 ]] && grep -q "ok GPU deadline armed for 30 min: $name" "$W/$path-none/said"; then
    ok "$path: with nothing failing the deadline is armed, named and reported as before"
  else
    bad "$path: the path with no failure: $out"
  fi
done

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
