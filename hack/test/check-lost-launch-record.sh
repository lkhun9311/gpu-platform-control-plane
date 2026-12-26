#!/usr/bin/env bash
# Checks what each single-instance runner's cleanup records for a launch whose answer was lost, with aws a shell function.
#
#   bash hack/test/check-lost-launch-record.sh
#
# A signal during run-instances leaves a client token and no instance id.
# The cleanup asks EC2 by that token and terminates what it finds, and three runners then wrote
# "no instance was launched by this session" over the record of it.
# Each runner's own cleanup function is cut out of the runner and run here.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

# lost RUNNER STATE: runs the runner's cleanup after a lost launch whose instance ends in STATE, and prints its status.
lost() {
  local f="$1"
  # Not named state, since the library's own functions hold a local of that name and the stub below would read theirs.
  LOST_STATE="$2"
  OUT="$W/$(basename "$f" .sh)-$LOST_STATE"
  mkdir -p "$OUT"
  : >"$OUT/calls"
  local calls="$OUT/calls" err="$OUT/stderr"
  [[ -z "${LOST_GONE:-}" ]] || err="$W/gone-stderr"
  (
    aws() {
      echo "$*" >>"$calls"
      case "$*" in
        *"describe-instances"*"client-token"*) echo "i-0stub" ;;
        *"terminate-instances"*) return 0 ;;
        *"describe-instances"*"State.Name"*) echo "$LOST_STATE" ;;
        *"describe-instances"*) printf '%s\tx\n' "$LOST_STATE" ;;
        *) return 0 ;;
      esac
    }
    sleep() { :; }
    say() { echo "== $*" >>"$OUT/session.log"; }
    spot_say() { say "$@"; }
    . hack/lib/spot-run.sh
    REGION=ap-northeast-2 IID="" TERMINATION="" cleanup_ran=0
    # The output directory is taken away after the session log exists, which is what a removed run directory looks like to cleanup.
    if [[ -n "${LOST_GONE:-}" ]]; then
      calls="$W/gone-calls"; : >"$calls"
      say() { :; }
      OUT="$W/gone/missing"
    fi
    LAUNCH_UNCERTAIN="stub-token-2a" LAUNCH_UNCERTAIN_SUBNET="subnet-01234567"
    eval "$(awk '/^end_instance\(\) \{/,/^}/' "$f")"
    eval "$(awk '/^cleanup\(\) \{/,/^}/' "$f")"
    cleanup
  ) 2>>"$err"
}

runners=$(grep -lE '^\s+spot_settle_lost_launch ' hack/*.sh oss/*/*/*.sh | sort | tr '\n' ' ')
# Eight runners share the helper, and a list that came back shorter would make every check below pass on fewer.
[[ "$(wc -w <<<"$runners")" -ge 8 ]] && ok "the runners that settle a lost launch with the shared helper were found: $runners" || bad "fewer than eight runners were found: $runners"
for f in $runners; do
  grep -qE '^cleanup\(\) \{' "$f" || { bad "$f reconciles a lost launch outside a cleanup function, which this check cannot run"; continue; }
  lost "$f" terminated; rc=$?
  record=$(cat "$OUT/termination.txt" 2>/dev/null)
  if [[ $rc == 0 && "$(grep -c terminate-instances "$OUT/calls")" == 1 && "$record" == *"the launch under token stub-token-2a lost its answer; every instance under that token was terminated and confirmed"* && "$record" != *"no instance was launched"* ]]; then
    ok "$f records the reconciled launch and does not say nothing was launched"
  else
    bad "$f after a reconciled lost launch: exit $rc, record [$record]"
  fi
  lost "$f" running; rc=$?
  record=$(cat "$OUT/termination.txt" 2>/dev/null)
  if [[ $rc != 0 && "$record" == *"TERMINATION UNCONFIRMED for the launch under token stub-token-2a"* && "$record" != *"no instance was launched"* && "$record" != *"terminated and confirmed"* ]]; then
    ok "$f stops and records an unconfirmed termination when the instance stays up"
  else
    bad "$f with the instance still running: exit $rc, record [$record]"
  fi
done
# A record that cannot be opened must not stand between the cleanup and the instance.
f=hack/mps-capability-session.sh
LOST_GONE=1 lost "$f" terminated; rc=$?
if [[ $rc == 0 && "$(grep -c terminate-instances "$W/gone-calls")" == 1 ]] && grep -q "could not be written" "$W/gone-stderr"; then
  ok "a lost launch is reconciled and terminated when its record cannot be written, and the cleanup says so"
else
  bad "with no directory for the record: exit $rc, $(grep -c terminate-instances "$W/gone-calls") terminate call(s), stderr [$(tail -n 2 "$W/gone-stderr")]"
fi

# These six reconcile in their own words and are not converted here: five have recorded transcripts and one buys several instances.
# The list is exact, so a new runner with a private copy of the block fails this check and so does one that is converted and left here.
later="hack/attention-microbench.sh hack/m5b-price-of-protection.sh hack/m5b-scheduler-microtest.sh hack/m5c-gpu-session.sh hack/queuelab-gpu-session.sh hack/slurm-ec2-session.sh "
own=$(grep -lE '^\s+(for .*; do )?spot_reconcile_token "\$REGION" "\$(LAUNCH_UNCERTAIN|\{u%% \*\})"' hack/*.sh oss/*/*/*.sh | sort | tr '\n' ' ')
[[ "$own" == "$later" ]] && ok "no runner outside the six named ones reconciles a lost launch with its own copy of the block" || bad "the runners with a private copy are [$own], not [$later]"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
