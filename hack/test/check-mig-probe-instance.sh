#!/usr/bin/env bash
#
# Runs hack/mig-probe/on-instance.sh against a stub nvidia-smi, without a card, an instance or money.
#
#   bash hack/test/check-mig-probe-instance.sh
#
# Each scenario is a way the card can answer, and the check is that the probe reaches the registered verdict for it:
# enabled at once, refused outright, pending until a reset, pending until a reboot, pending past the reboot, a driver
# that never answers, a profile name the card does not list, a CUDA check that fails, and a deadline already passed.
# Also the ways the evidence can fall short of a verdict: a mode that cannot be read after the enable or after the
# reboot, a pending enable the reboot drops (enabled on the fresh driver, or pending there again), and a driver call
# that hangs instead of failing, and ignores the TERM a timeout sends.
# A mode field that holds error text is not a reading either, so it cannot become a refusal, nor can a value with a space
# inside it; a warning on stderr beside a good row does not spoil the row; and a finish read with one unknown field
# still disables a field that says Enabled.
# The stub keeps the MIG mode in a file so a "reboot" is a second run of the script against the same state.
# Every check is `condition && ok || bad`, and ok only echoes, so bad runs exactly when the condition fails.
# shellcheck disable=SC2015
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
PROBE="$PWD/hack/mig-probe/on-instance.sh"

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin"
# The hung driver call is a copy of sleep inside this run's own directory, so only this run's hung calls are found and
# killed at the end, never another rehearsal's or anything else on the host.
# The copy keeps the name sleep because a multi-call coreutils (uutils here) picks its program from that name.
# Under any other name it exits at once, and every hang case below would pass without hanging.
mkdir -p "$work/hung"
HUNG="$work/hung/sleep"
cp "$(command -v sleep)" "$HUNG"
timeout 1 "$HUNG" 5
if [ $? -ne 124 ]; then
  echo "FAIL: the hung-call stub $HUNG does not sleep, so no hang case could be tested"
  exit 1
fi
# The stub card: MODE holds "current,pending"; SCENARIO picks how it answers the enable, the reset and the reboot.
cat >"$work/bin/nvidia-smi" <<'EOF'
#!/bin/bash
S="$STUBDIR"; echo "nvidia-smi $*" >>"$S/calls.log"
mode() { cat "$S/mode"; }
case "$*" in
  -L)
    [ "$SCENARIO" = nodriver ] && { echo "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver."; exit 9; }
    # The real sleep, by its path, because the stub sleep on PATH returns at once.
    # TERM is ignored, as a call stuck in the driver would, so only a KILL ends it.
    [ "$SCENARIO" = hang ] && { trap '' TERM; exec "$HUNG" 299; }
    echo "GPU 0: NVIDIA RTX PRO 6000 Blackwell Server Edition (UUID: GPU-11111111-2222-3333-4444-555555555555)"
    if [ -s "$S/gis" ]; then
      echo "  MIG 2g.48gb     Device  0: (UUID: MIG-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee)"
      [ "$(cat "$S/gis")" = 2 ] && echo "  MIG 2g.48gb     Device  1: (UUID: MIG-ffffffff-bbbb-cccc-dddd-eeeeeeeeeeee)"
    fi
    exit 0 ;;
  "-i 0 --query-gpu=mig.mode.current,mig.mode.pending --format=csv,noheader")
    [ "$SCENARIO" = modehang ] && { trap '' TERM; exec "$HUNG" 299; }
    [ "$SCENARIO" = fielderror ] && [ -s "$S/enabled-once" ] && { echo "[Unknown Error], [Unknown Error]"; exit 0; }
    [ "$SCENARIO" = spacedvalue ] && [ -s "$S/enabled-once" ] && { echo "Dis abled, Disabled"; exit 0; }
    [ "$SCENARIO" = warn ] && echo "Warning: persistence mode is disabled on device 00000000:00:1E.0" >&2
    # The second mode read is the one at the finish, ahead of the disable.
    if [ "$SCENARIO" = partialfinish ]; then
      q=$(( $(cat "$S/queries" 2>/dev/null || echo 0) + 1 )); echo "$q" >"$S/queries"
      [ "$q" = 2 ] && { echo "Enabled, [Unknown Error]"; exit 0; }
    fi
    if [ "$SCENARIO" = unreadable ] || { [ "$SCENARIO" = unreadable-after-reboot ] && [ -e "$S/rebooted" ]; }; then
      echo "Unable to determine the device handle for GPU 00000000:00:1E.0: Unknown Error"; exit 15
    fi
    tr ',' '\n' <"$S/mode" | paste -sd, | sed 's/,/, /'; exit 0 ;;
  "-i 0 --query-gpu=mig.mode.current,mig.mode.pending --format=csv")
    [ "$SCENARIO" = modehang ] && { trap '' TERM; exec "$HUNG" 299; }
    echo "mig.mode.current, mig.mode.pending"; mode | sed 's/,/, /'; exit 0 ;;
  "-i 0 -mig 1")
    echo 1 >"$S/enabled-once"
    case "$SCENARIO" in
      spacedvalue) echo "Unable to enable MIG Mode for GPU 00000000:00:1E.0: Unknown Error"; exit 3 ;;
      fielderror) echo "Unable to enable MIG Mode for GPU 00000000:00:1E.0: Unknown Error"; exit 3 ;;
      refused) echo "Unable to enable MIG Mode for GPU 00000000:00:1E.0: Not Supported"; echo "Treating as warning and moving on."; echo "All done."; echo "[N/A],[N/A]" >"$S/mode"; exit 3 ;;
      pending-lost) if [ -e "$S/rebooted" ]; then echo "Enabled MIG Mode for GPU 00000000:00:1E.0"; echo "All done."; echo "Enabled,Enabled" >"$S/mode"; exit 0; fi
        echo "Enabled MIG Mode for GPU 00000000:00:1E.0"; echo "Warning: MIG mode is in pending enable state for GPU 00000000:00:1E.0:In use by another client"; echo "All done."; echo "Disabled,Enabled" >"$S/mode"; exit 0 ;;
      pending-reset|pending-reboot|pending-forever|pending-lost-again|unreadable-after-reboot) echo "Enabled MIG Mode for GPU 00000000:00:1E.0"; echo "Warning: MIG mode is in pending enable state for GPU 00000000:00:1E.0:In use by another client"; echo "All done."; echo "Disabled,Enabled" >"$S/mode"; exit 0 ;;
      *) echo "Enabled MIG Mode for GPU 00000000:00:1E.0"; echo "All done."; echo "Enabled,Enabled" >"$S/mode"; exit 0 ;;
    esac ;;
  "-i 0 -r")
    if [ "$SCENARIO" = pending-reset ]; then echo "GPU 00000000:00:1E.0 was successfully reset."; echo "Enabled,Enabled" >"$S/mode"; exit 0; fi
    echo "The following GPUs could not be reset:"; echo "  GPU 00000000:00:1E.0: In use by another client"; exit 255 ;;
  "mig -lgip")
    if [ "$SCENARIO" = otherprofile ]; then echo "|   0  MIG 1g.24gb       14     4/4 |"; else echo "|   0  MIG 2g.48gb        5     2/2 |"; fi
    exit 0 ;;
  "mig -cgi 2g.48gb,2g.48gb -C")
    [ "$SCENARIO" = otherprofile ] && { echo "Unable to create a GPU instance on GPU 0 using profile 2g.48gb: Not Found"; exit 2; }
    echo 2 >"$S/gis"; echo "Successfully created GPU instance ID 1 on GPU 0 using profile MIG 2g.48gb (ID 5)"; exit 0 ;;
  "mig -cgi 1g.24gb -C") echo 1 >"$S/gis"; echo "Successfully created GPU instance ID 1 on GPU 0 using profile MIG 1g.24gb (ID 14)"; exit 0 ;;
  "-i 0 -mig 0") echo "Disabled MIG Mode for GPU 00000000:00:1E.0"; echo "Disabled,Disabled" >"$S/mode"; exit 0 ;;
  "mig -dci"|"mig -dgi") : >"$S/gis"; exit 0 ;;
  *) echo "stub nvidia-smi: $*"; exit 0 ;;
esac
EOF
# A reboot in the stub is what the real one does to the card: a pending mode becomes current, unless the scenario says not.
cat >"$work/bin/systemctl" <<'EOF'
#!/bin/bash
echo "systemctl $*" >>"$STUBDIR/calls.log"
if [ "$1" = reboot ]; then
  touch "$STUBDIR/rebooted"
  case "$SCENARIO" in
    pending-forever) ;;
    # A driver reload that drops the pending enable instead of applying it.
    pending-lost|pending-lost-again) echo "Disabled,Disabled" >"$STUBDIR/mode" ;;
    *) sed -i 's/^Disabled,Enabled$/Enabled,Enabled/' "$STUBDIR/mode" ;;
  esac
fi
exit 0
EOF
cat >"$work/bin/shutdown" <<'EOF'
#!/bin/bash
echo "shutdown $*" >>"$STUBDIR/calls.log"
EOF
cat >"$work/bin/python3" <<'EOF'
#!/bin/bash
echo "python3 $* CUDA_VISIBLE_DEVICES=$CUDA_VISIBLE_DEVICES" >>"$STUBDIR/calls.log"
[ "$SCENARIO" = cudafail ] && { echo "cuCtxCreate returned 2"; exit 1; }
echo "ok devices=1 name=stub total_mem=1 roundtrip=67108864"
EOF
cat >"$work/bin/aws" <<'EOF'
#!/bin/bash
echo "aws $*" >>"$STUBDIR/calls.log"
EOF
printf '#!/bin/sh\nexit 0\n' >"$work/bin/sleep"
chmod +x "$work/bin/"*

n=0
# run SCENARIO [BOOTS]: a fresh state, then the probe once per boot, as the unit would run it.
run() {
  n=$((n + 1))
  export SCENARIO="$1" STUBDIR="$work/c$n"
  mkdir -p "$STUBDIR/state"
  echo "Disabled,Disabled" >"$STUBDIR/mode"
  : >"$STUBDIR/gis"
  printf 'BUCKET=b\nPREFIX=p\nDEADLINE_SECONDS=%s\n' "${DEADLINE:-1800}" >"$STUBDIR/state/env"
  local _
  for _ in $(seq 1 "${2:-1}"); do
    # The stub sleep returns at once, so the readiness budget is cut to seconds or a dead driver would spin for ten minutes.
    PATH="$work/bin:$PATH" HUNG="$HUNG" MIGPROBE_STATE="$STUBDIR/state" MIGPROBE_CONSOLE="$STUBDIR/console" MIGPROBE_READY_SECONDS=3 \
      MIGPROBE_QUERY_SECONDS=2 MIGPROBE_KILL_SECONDS=2 timeout -k 5 60 bash "$PROBE" >/dev/null 2>&1
  done
  V=$(sed -n 's/^verdict=//p' "$STUBDIR/state/evidence/verdict.txt" 2>/dev/null)
  D=$(sed -n 's/^detail=//p' "$STUBDIR/state/evidence/verdict.txt" 2>/dev/null)
}
calls() { grep -c -- "$1" "$STUBDIR/calls.log"; }

run enabled
[ "$V" = MIG_OK ] && [[ "$D" == *"2 MIG device(s) with 2g.48gb; cuda=pass"* ]] && ok "enabled at once: MIG_OK with two 2g.48gb devices" || bad "enabled at once gave $V: $D"
[ "$(calls 'python3 .*CUDA_VISIBLE_DEVICES=MIG-')" = 2 ] && ok "the CUDA check ran once on each MIG device" || bad "the CUDA check ran $(calls 'python3 ') time(s)"
grep -q 'nvidia-smi -i 0 -mig 0' "$STUBDIR/calls.log" && [ "$(cat "$STUBDIR/mode")" = Disabled,Disabled ] && ok "MIG is disabled at the end" || bad "MIG was left $(cat "$STUBDIR/mode")"
grep -q 'shutdown -h +30' "$STUBDIR/calls.log" && grep -q 'shutdown -h now' "$STUBDIR/calls.log" && ok "the backstop is armed and the instance halts at the end" || bad "shutdowns: $(grep shutdown "$STUBDIR/calls.log" | paste -sd';')"
grep -qx 'MIGPROBE|DONE' "$STUBDIR/console" && grep -q '^MIGPROBE|verdict|MIG_OK|' "$STUBDIR/console" && ok "the verdict and DONE reach the console" || bad "the console: $(paste -sd';' "$STUBDIR/console")"
grep -q "aws s3 cp --only-show-errors $STUBDIR/state/evidence.tgz s3://b/p/evidence.tgz" "$STUBDIR/calls.log" &&
  [ "$(grep -n 's3://b/p/DONE' "$STUBDIR/calls.log" | cut -d: -f1)" -gt "$(grep -n 's3://b/p/evidence.tgz' "$STUBDIR/calls.log" | tail -1 | cut -d: -f1)" ] &&
  ok "the marker is uploaded after the evidence" || bad "the uploads were: $(grep '^aws' "$STUBDIR/calls.log" | paste -sd';')"
for s in b1-query b1-summary b1-enable b1-lgip b1-cgi b1-list b1-cuda-1 b1-cuda-2 b1-disable-mig; do
  grep -q "^$s	" "$STUBDIR/state/evidence/steps.tsv" || bad "step $s has no exit code recorded"
done
ok "every registered step recorded its exit code"

grep -qx 'Enabled, Enabled' "$STUBDIR/state/evidence/b1-mode-after-enable.txt" && grep -q '^b1-mode-after-enable	0	' "$STUBDIR/state/evidence/steps.tsv" &&
  [ "$(calls 'mig.mode.current,mig.mode.pending --format=csv$')" = 0 ] &&
  ok "the mode read that decides is the one kept as evidence, and there is no second read" || bad "mode-after-enable: $(cat "$STUBDIR/state/evidence/b1-mode-after-enable.txt" 2>/dev/null); $(calls 'mig.mode.current,mig.mode.pending --format=csv$') extra read(s)"

run refused
[ "$V" = MIG_REFUSED ] && [[ "$D" == *"exited 3"*"Unable to enable MIG Mode for GPU 00000000:00:1E.0: Not Supported"* ]] &&
  ok "refused outright: MIG_REFUSED with the driver's exact text" || bad "refused gave $V: $D"
! grep -q 'mig -cgi' "$STUBDIR/calls.log" && ok "and no instance is attempted" || bad "a refused card was asked for instances"

run pending-reset
[ "$V" = MIG_OK ] && grep -q '^b1-reset	0' "$STUBDIR/state/evidence/steps.tsv" && ! grep -q 'systemctl reboot' "$STUBDIR/calls.log" &&
  ok "pending until a reset: the reset enables it with no reboot" || bad "pending-reset gave $V: $D"
grep -q 'systemctl stop nvidia-persistenced' "$STUBDIR/calls.log" && ok "the persistence daemon is stopped before the reset" || bad "the reset ran with the persistence daemon"

run pending-reboot 2
[ "$V" = MIG_OK ] && [[ "$D" == "MIG enabled on boot 2"* ]] && [ "$(calls 'systemctl reboot')" = 1 ] &&
  ok "pending until a reboot: one reboot, then MIG_OK on boot 2" || bad "pending-reboot gave $V: $D ($(calls 'systemctl reboot') reboot(s))"
[ "$(grep -c 'shutdown -h +' "$STUBDIR/calls.log")" = 2 ] && ok "the backstop is re-armed on the second boot" || bad "backstops: $(grep 'shutdown -h +' "$STUBDIR/calls.log" | paste -sd';')"
[ "$(calls 'nvidia-smi -i 0 -mig 1')" = 1 ] && ok "the second boot does not enable again" || bad "the enable ran $(calls 'nvidia-smi -i 0 -mig 1') times"

run pending-forever 3
[ "$V" = MIG_REFUSED ] && [[ "$D" == *"after a reset and a reboot"*"pending enable state"* ]] && [ "$(calls 'systemctl reboot')" = 1 ] &&
  ok "pending past the reboot: MIG_REFUSED after exactly one reboot" || bad "pending-forever gave $V: $D ($(calls 'systemctl reboot') reboot(s))"

run nodriver
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"did not answer nvidia-smi -L"* ]] && ok "a driver that never answers: INCONCLUSIVE" || bad "nodriver gave $V: $D"

run otherprofile
[ "$V" = MIG_OK ] && [[ "$D" == *"with 1g.24gb"* ]] && grep -q '^b1-cgi	2' "$STUBDIR/state/evidence/steps.tsv" &&
  ok "an unlisted 2g.48gb falls back to the card's first listed profile, and the failure is kept" || bad "otherprofile gave $V: $D"

run cudafail
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"CUDA check failed"* ]] && ok "a failing CUDA check: INCONCLUSIVE, not MIG_OK" || bad "cudafail gave $V: $D"

run unreadable
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"could not be read"* ]] && ok "a mode unreadable after the enable: INCONCLUSIVE, not MIG_REFUSED" || bad "unreadable gave $V: $D"

run unreadable-after-reboot 2
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"could not be read after the reboot"* ]] && [ "$(calls 'systemctl reboot')" = 1 ] &&
  ok "a mode unreadable after the reboot: INCONCLUSIVE, not MIG_REFUSED" || bad "unreadable-after-reboot gave $V: $D"

run pending-lost 2
[ "$V" = MIG_OK ] && [[ "$D" == "MIG enabled on boot 2"* ]] && [ "$(calls 'nvidia-smi -i 0 -mig 1')" = 2 ] && [ "$(calls 'systemctl reboot')" = 1 ] &&
  grep -q '^b2-re-enable	0' "$STUBDIR/state/evidence/steps.tsv" &&
  ok "a pending enable the reboot dropped: enabled again on the fresh driver, MIG_OK on boot 2, one reboot" || bad "pending-lost gave $V: $D"

run pending-lost-again 3
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"was pending again"* ]] && [ "$(calls 'systemctl reboot')" = 1 ] && [ "$(calls 'nvidia-smi -i 0 -mig 1')" = 2 ] &&
  ok "pending dropped by the reboot and pending again on the fresh driver: INCONCLUSIVE after one reboot" || bad "pending-lost-again gave $V: $D ($(calls 'systemctl reboot') reboot(s))"

run spacedvalue
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"could not be read"* ]] && ok "a value with a space inside it is not squeezed into a known mode" || bad "spacedvalue gave $V: $D"

run warn
[ "$V" = MIG_OK ] && grep -q '^Warning' "$STUBDIR/state/evidence/b1-mode-after-enable.err" && grep -qx 'Enabled, Enabled' "$STUBDIR/state/evidence/b1-mode-after-enable.txt" &&
  ok "a warning on stderr beside a good row: MIG_OK, the warning kept apart" || bad "warn gave $V: $D"

run partialfinish
[ "$V" = MIG_OK ] && grep -q 'nvidia-smi -i 0 -mig 0' "$STUBDIR/calls.log" &&
  ok "a finish read of 'Enabled, [Unknown Error]' still disables MIG" || bad "partialfinish gave $V and $(grep -c -- '-mig 0' "$STUBDIR/calls.log") disable(s)"

run fielderror
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"could not be read"* ]] && ok "a mode field that holds error text: INCONCLUSIVE, not MIG_REFUSED" || bad "fielderror gave $V: $D"

t0=$(date +%s)
run hang
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"did not answer nvidia-smi -L within 3 s"* ]] && grep -q '^b1-diag-dmesg	' "$STUBDIR/state/evidence/steps.tsv" &&
  (( $(date +%s) - t0 < 30 )) && ok "a driver call that hangs: cut at the budget, diagnostics kept, INCONCLUSIVE" || bad "hang gave $V: $D in $(( $(date +%s) - t0 ))s"

t0=$(date +%s)
run modehang
[ "$V" = INCONCLUSIVE ] && [[ "$D" == *"could not be read"* ]] && (( $(date +%s) - t0 < 30 )) &&
  ok "a mode query that hangs: cut, and INCONCLUSIVE" || bad "modehang gave $V: $D in $(( $(date +%s) - t0 ))s"

DEADLINE=30 run enabled
[ "$V" = "" ] && grep -q '^MIGPROBE|verdict|INCONCLUSIVE|' "$STUBDIR/console" && ! grep -q -- '-mig 1' "$STUBDIR/calls.log" &&
  ok "a deadline already passed: INCONCLUSIVE on the console and nothing probed" || bad "a passed deadline: $(paste -sd';' "$STUBDIR/console")"

# A stub that ignored TERM and outlived a KILL that never came would still be running; none of this run's may be left.
# The path is compared literally, not as a pattern, because a mktemp path may hold regex metacharacters such as '.'.
leftover=$(ps -eo pid=,args= | awk -v p="$HUNG" '{pid = $1; sub(/^ *[0-9]+ /, ""); if (index($0, p " ") == 1) print pid}')
if [ -n "$leftover" ]; then
  bad "a stub driver call outlived the probe: pids $(echo $leftover)"
  kill -KILL $leftover
else ok "no stub driver call of this run outlived the probe"; fi

if [[ $fails -ne 0 ]]; then
  echo "check-mig-probe-instance: $fails failure(s)"
  exit 1
fi
echo "check-mig-probe-instance: all checks passed"
