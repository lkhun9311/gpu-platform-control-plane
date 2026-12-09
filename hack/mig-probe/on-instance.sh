#!/bin/bash
#
# The MIG probe's instance side: runs as root from migprobe.service on every boot until it reaches a verdict.
#
# hack/mig-probe/probe.sh renders this file into the user-data; it is a file of its own so that shellcheck reads it
# and hack/test/check-mig-probe-instance.sh can run it against a stub nvidia-smi on a laptop.
# hack/mig-probe/README.md is the registration: the steps, the three verdicts and what decides between them.
#
# It is resumable because enabling MIG may need a reboot, and a cloud-init user-data script runs only once.
# Every step writes its output and exit code before the next starts, so a probe cut short has said how far it got.
set -u

STATE="${MIGPROBE_STATE:-/var/lib/migprobe}"
CONSOLE="${MIGPROBE_CONSOLE:-/dev/console}"
EV="$STATE/evidence"
mkdir -p "$EV"
# The user-data writes BUCKET, PREFIX and DEADLINE_SECONDS here; a rehearsal writes its own.
# shellcheck source=/dev/null
. "$STATE/env"
BOOT=$(( $(cat "$STATE/boots" 2>/dev/null || echo 0) + 1 ))
echo "$BOOT" >"$STATE/boots"

# The console is the second way out: the laptop reads it with get-console-output when no upload arrived.
# Only lines with this prefix are kept by the laptop, so the rest of the console never reaches a file.
con() { printf 'MIGPROBE|%s\n' "$*" >>"$CONSOLE" 2>/dev/null || true; printf '%s\n' "$*" >>"$EV/probe.log"; }

# Uploads are best effort; the console summary carries the verdict when they fail.
upload() {
  command -v aws >/dev/null 2>&1 || return 0
  tar -czf "$STATE/evidence.tgz" -C "$STATE" evidence 2>>"$EV/probe.log" &&
    timeout 60 aws s3 cp --only-show-errors "$STATE/evidence.tgz" "s3://$BUCKET/$PREFIX/evidence.tgz" 2>>"$EV/probe.log"
}

# The backstop counts from the first boot, stored once, so a reboot cannot extend it.
[ -s "$STATE/deadline" ] || echo $(( $(date +%s) + DEADLINE_SECONDS )) >"$STATE/deadline"
DEADLINE=$(cat "$STATE/deadline")
left=$(( DEADLINE - $(date +%s) ))
if [ "$left" -le 60 ]; then
  con "verdict|INCONCLUSIVE|the instance's own deadline passed before boot $BOOT could probe"
  upload
  shutdown -h now
  exit 0
fi
# A scheduled shutdown outlives this script but not a reboot, so every boot arms it again with what is left.
# The instance launches with shutdown behaviour terminate, so this halt ends the billing.
shutdown -h "+$(( (left + 59) / 60 ))" >>"$EV/probe.log" 2>&1
con "boot|$BOOT|backstop in ${left}s"

# step NAME CMD...: runs CMD under a timeout, keeps its output in NAME.txt and its exit code in steps.tsv.
# The name carries the boot so a second boot's re-check does not overwrite the first boot's answer.
step() {
  local name="b$BOOT-$1" rc
  shift
  timeout -k "$KILL_S" 180 "$@" >"$EV/$name.txt" 2>&1
  rc=$?
  printf '%s\t%s\t%s\n' "$name" "$rc" "$*" >>"$EV/steps.tsv"
  con "step|$name|rc=$rc"
  return "$rc"
}

# Seconds: a hung driver call must not outlive the budget that leads to the diagnostics.
READY_S="${MIGPROBE_READY_SECONDS:-600}"
QUERY_S="${MIGPROBE_QUERY_SECONDS:-30}"
# Seconds after the TERM at a timeout before KILL: a driver call stuck in the kernel can ignore TERM.
KILL_S="${MIGPROBE_KILL_SECONDS:-10}"

# trim VALUE prints VALUE without the whitespace at its ends; whitespace inside it is part of the value.
trim() {
  local v="$1"
  v="${v#"${v%%[![:space:]]*}"}"
  printf '%s' "${v%"${v##*[![:space:]]}"}"
}

# read_mode NAME [teardown] prints "current,pending" for GPU 0 and fails when the mode cannot be read.
# Its one bounded query is also the evidence, kept as NAME.txt (stdout) and NAME.err (stderr) with its exit code in
# steps.tsv, so what decided is what was kept.
# Only stdout is parsed, so a warning the driver writes beside a good row does not spoil the row.
# A failed read must stay distinct from a read that says Disabled, because only the second is the card's answer.
# The answer is one row of two fields, each trimmed at its ends only, so text cannot be squeezed into a known value.
# Only the values nvidia-smi gives for a MIG mode are a reading; any other text, an error in a field included, is not.
# [N/A] is kept as a reading because it is what a card without MIG reports beside its refusal of -mig 1.
# With teardown, an unknown field prints as "unknown" instead of failing the read.
# The disable steps then still run on a field that says Enabled, since a verdict is not decided by that read.
read_mode() {
  local name="b$BOOT-$1" rc row f fields=() rows
  timeout -k "$KILL_S" "$QUERY_S" nvidia-smi -i 0 --query-gpu=mig.mode.current,mig.mode.pending --format=csv,noheader \
    >"$EV/$name.txt" 2>"$EV/$name.err"
  rc=$?
  printf '%s\t%s\t%s\n' "$name" "$rc" "nvidia-smi -i 0 --query-gpu=mig.mode.current,mig.mode.pending --format=csv,noheader" >>"$EV/steps.tsv"
  con "step|$name|rc=$rc"
  [ "$rc" = 0 ] || return 1
  rows=$(grep -c '[^[:space:]]' "$EV/$name.txt")
  [ "$rows" = 1 ] || return 1
  row=$(grep '[^[:space:]]' "$EV/$name.txt")
  [[ "$row" =~ ^[^,]*,[^,]*$ ]] || return 1
  for f in "${row%%,*}" "${row#*,}"; do
    f=$(trim "$f")
    case "$f" in
      Enabled|Disabled|'[N/A]') fields+=("$f") ;;
      *) [ "${2:-}" = teardown ] || return 1; fields+=(unknown) ;;
    esac
  done
  printf '%s,%s\n' "${fields[0]}" "${fields[1]}"
}

# finish VERDICT DETAIL: writes the verdict, disables MIG whatever happened, uploads, and halts.
finish() {
  printf 'verdict=%s\ndetail=%s\n' "$1" "$2" >"$EV/verdict.txt"
  con "verdict|$1|$2"
  # MIG is left off so the card is as the AMI found it; the instance is about to end anyway, so failures only report.
  local m
  m=$(read_mode mode-at-finish teardown) || m=unreadable
  if [ "${m%%,*}" = Enabled ] || [ "${m#*,}" = Enabled ]; then
    step disable-ci nvidia-smi mig -dci
    step disable-gi nvidia-smi mig -dgi
    step disable-mig nvidia-smi -i 0 -mig 0
    read_mode mode-after-disable >/dev/null
  fi
  echo finished >"$STATE/done"
  # The marker goes up only after the evidence, so the laptop never reads a marker ahead of what it marks.
  upload && timeout 60 aws s3 cp --only-show-errors "$STATE/done" "s3://$BUCKET/$PREFIX/DONE" 2>>"$EV/probe.log" &&
    con "uploaded|evidence.tgz"
  con "DONE"
  shutdown -h now
  exit 0
}

[ ! -e "$STATE/done" ] || { con "already done"; shutdown -h now; exit 0; }

# The NVIDIA AMI resolves and loads its kernel module at boot, so the driver may answer minutes after cloud-init starts.
# The budget is elapsed time, and each call is cut at what is left of it, so a call that hangs still reaches the diagnostics.
ready=0
ready_by=$(( $(date +%s) + READY_S ))
while :; do
  remaining=$(( ready_by - $(date +%s) ))
  [ "$remaining" -gt 0 ] || break
  if timeout -k "$KILL_S" "$(( remaining < 30 ? remaining : 30 ))" nvidia-smi -L >/dev/null 2>&1; then ready=1; break; fi
  remaining=$(( ready_by - $(date +%s) ))
  [ "$remaining" -gt 0 ] || break
  sleep "$(( remaining < 10 ? remaining : 10 ))"
done
if [ "$ready" != 1 ]; then
  step diag-lsmod sh -c 'lsmod | grep -i nvidia'
  step diag-units systemctl list-units --all --no-pager '*nvidia*'
  step diag-dmesg sh -c 'dmesg | grep -iE "nvidia|nvrm" | tail -50'
  finish INCONCLUSIVE "the driver did not answer nvidia-smi -L within $READY_S s of boot $BOOT"
fi

step query nvidia-smi -q
step summary nvidia-smi -i 0 --query-gpu=name,driver_version,vbios_version,mig.mode.current,mig.mode.pending,display_mode,display_active,pci.bus_id --format=csv
step units sh -c 'systemctl list-units --all --no-pager --type=service | grep -iE "nvidia|dcgm|fabric"'

# try_reset: frees the card and resets it so a pending mode can become current; it prints the mode it then reads.
try_reset() {
  step stop-persistenced systemctl stop nvidia-persistenced
  step reset nvidia-smi -i 0 -r
  read_mode mode-after-reset
}

if [ "$(cat "$STATE/stage" 2>/dev/null)" != after-reboot ]; then
  step enable nvidia-smi -i 0 -mig 1
  enable_rc=$?
  enable_text=$(tr '\n' ' ' <"$EV/b$BOOT-enable.txt" | cut -c1-400)
  mode_rc=0
  mode=$(read_mode mode-after-enable) || mode_rc=$?
  # A refusal is a mode the driver reported; a mode it could not report says nothing about the card.
  [ "$mode_rc" = 0 ] ||
    finish INCONCLUSIVE "nvidia-smi -i 0 -mig 1 exited $enable_rc and the mode could not be read afterwards: $enable_text"
  case "$mode" in
    Enabled,*) ;;
    *,Enabled)
      # Pending means the driver accepted the request and the card needs a reset; a process holding the GPU blocks that.
      after=$(try_reset) || after=unreadable
      if [ "${after%%,*}" != Enabled ]; then
        # One reboot only: a mode still pending after it is the answer, not a reason to loop.
        echo after-reboot >"$STATE/stage"
        con "reboot|mode was $after after the reset"
        upload
        systemctl reboot
        exit 0
      fi
      ;;
    *)
      finish MIG_REFUSED "nvidia-smi -i 0 -mig 1 exited $enable_rc and the mode reads '$mode': $enable_text"
      ;;
  esac
else
  first_enable=$(tr '\n' ' ' <"$EV/b1-enable.txt" 2>/dev/null | cut -c1-300)
  mode=$(read_mode mode-after-reboot) ||
    finish INCONCLUSIVE "MIG was pending after the enable on boot 1, and the mode could not be read after the reboot: $first_enable"
  case "$mode" in
    Enabled,*) ;;
    *,Enabled)
      finish MIG_REFUSED "MIG was pending after the enable and still reads '$mode' after a reset and a reboot: $first_enable"
      ;;
    *)
      # A reboot reloads the driver, and a pending enable may be dropped with it instead of applied.
      # Disabled here is then the fresh driver's starting state, not the card's answer, so the enable is asked once more.
      # There is no second reboot, so nothing on this path can show a refusal, and anything short of Enabled is
      # INCONCLUSIVE.
      step re-enable nvidia-smi -i 0 -mig 1
      reenable_rc=$?
      reenable_text=$(tr '\n' ' ' <"$EV/b$BOOT-re-enable.txt" | cut -c1-300)
      again=$(read_mode mode-after-re-enable) || again=unreadable
      case "$again" in
        Enabled,*) ;;
        *,Enabled)
          again=$(try_reset) || again=unreadable
          [ "${again%%,*}" = Enabled ] ||
            finish INCONCLUSIVE "the pending enable of boot 1 was gone after the reboot ('$mode'); on the fresh driver -mig 1 exited $reenable_rc and was pending again, and a reset left '$again': $reenable_text"
          ;;
        *)
          finish INCONCLUSIVE "the pending enable of boot 1 was gone after the reboot ('$mode'); on the fresh driver -mig 1 exited $reenable_rc and the mode reads '$again'; boot 1 accepted what boot 2 did not, so neither is the answer: $reenable_text"
          ;;
      esac
      ;;
  esac
fi

step lgip nvidia-smi mig -lgip
profile=2g.48gb
if ! step cgi nvidia-smi mig -cgi 2g.48gb,2g.48gb -C; then
  # The registered profile is a guess from the card's memory; the listed profiles are the card's own answer.
  profile=$(grep -oE 'MIG [0-9]+g\.[0-9]+gb' "$EV/b$BOOT-lgip.txt" | head -1 | cut -d' ' -f2)
  if [ -z "$profile" ] || ! step cgi-fallback nvidia-smi mig -cgi "$profile" -C; then
    finish INCONCLUSIVE "MIG mode is enabled but no GPU instance could be created (2g.48gb x2, then '${profile:-none listed}')"
  fi
fi
step lgi nvidia-smi mig -lgi
step lci nvidia-smi mig -lci
step list nvidia-smi -L
mapfile -t migs < <(grep -oE 'MIG-[0-9a-f-]{36}' "$EV/b$BOOT-list.txt")
[ "${#migs[@]}" -gt 0 ] || finish INCONCLUSIVE "instances were created with $profile but nvidia-smi -L lists no MIG device"

# The driver API is part of the driver itself, so this needs neither the CUDA toolkit nor a download.
cuda="skipped: no python3 on the AMI"
if command -v python3 >/dev/null 2>&1; then
  cat >"$STATE/cudacheck.py" <<'PY'
import ctypes, sys
cu = ctypes.CDLL("libcuda.so.1")
def ok(r, what):
    if r != 0:
        print(f"{what} returned {r}"); sys.exit(1)
ok(cu.cuInit(0), "cuInit")
n = ctypes.c_int(); ok(cu.cuDeviceGetCount(ctypes.byref(n)), "cuDeviceGetCount")
dev = ctypes.c_int(); ok(cu.cuDeviceGet(ctypes.byref(dev), 0), "cuDeviceGet")
name = ctypes.create_string_buffer(256); ok(cu.cuDeviceGetName(name, 256, dev), "cuDeviceGetName")
mem = ctypes.c_size_t(); ok(cu.cuDeviceTotalMem_v2(ctypes.byref(mem), dev), "cuDeviceTotalMem")
ctx = ctypes.c_void_p(); ok(cu.cuCtxCreate_v2(ctypes.byref(ctx), 0, dev), "cuCtxCreate")
size = 64 << 20
ptr = ctypes.c_uint64(); ok(cu.cuMemAlloc_v2(ctypes.byref(ptr), ctypes.c_size_t(size)), "cuMemAlloc")
ok(cu.cuMemsetD8_v2(ptr, ctypes.c_ubyte(0x5A), ctypes.c_size_t(size)), "cuMemsetD8")
host = (ctypes.c_ubyte * size)(); ok(cu.cuMemcpyDtoH_v2(host, ptr, ctypes.c_size_t(size)), "cuMemcpyDtoH")
if host[0] != 0x5A or host[size - 1] != 0x5A:
    print("the copy back did not hold the written byte"); sys.exit(1)
cu.cuMemFree_v2(ptr); cu.cuCtxDestroy_v2(ctx)
print(f"ok devices={n.value} name={name.value.decode()} total_mem={mem.value} roundtrip={size}")
PY
  cuda=pass
  i=0
  for m in "${migs[@]}"; do
    i=$((i + 1))
    step "cuda-$i" env CUDA_VISIBLE_DEVICES="$m" python3 "$STATE/cudacheck.py" || cuda=fail
  done
fi
con "cuda|$cuda"
[ "$cuda" != fail ] || finish INCONCLUSIVE "MIG enabled and ${#migs[@]} MIG device(s) listed with $profile, but the CUDA check failed on one"
finish MIG_OK "MIG enabled on boot $BOOT; ${#migs[@]} MIG device(s) with $profile; cuda=$cuda"
