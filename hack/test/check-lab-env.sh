#!/usr/bin/env bash
# Checks hack/lib/lab-env.sh, which every paid runner now asks for the lab account instead of carrying it.
# A runner that silently got an empty account would compare the caller with nothing, so each refusal is checked here.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# load ENV... -- NAMES...: runs lab_env_load NAMES in a clean shell with ENV, and prints its output, the values and the status.
load() {
  local envs=()
  while [[ "$1" != -- ]]; do envs+=("$1"); shift; done
  shift
  env -i PATH="$PATH" HOME="$work/home" "${envs[@]}" bash -c \
    '. hack/lib/lab-env.sh; lab_env_load "$@"; rc=$?; echo "rc=$rc A=${LAB_ACCOUNT:-} B=${STATE_BUCKET:-} TF=${TF_VAR_allowed_account_ids:-} X=${UNRELATED:-}"' _ "$@" 2>&1
}

out="$(load -- LAB_ACCOUNT)"
[[ "$out" == *"LAB_ACCOUNT is not set"*"~/.config/gpuaas/lab.env"*"rc=1"* && "$out" != *"$work"* ]] &&
  ok "nothing set refuses and names the variable and the default file from ~" || bad "nothing set: $out"

out="$(load LAB_ACCOUNT=111122223333 -- LAB_ACCOUNT STATE_BUCKET)"
[[ "$out" == *"STATE_BUCKET is not set"*"rc=1"* && "$out" != *"LAB_ACCOUNT is not set"* ]] &&
  ok "only the missing variable is named" || bad "one of two missing: $out"

out="$(load LAB_ACCOUNT=111122223333 -- LAB_ACCOUNT)"
[[ "$out" == *"rc=0 A=111122223333"*'TF=["111122223333"]'* ]] &&
  ok "the environment is enough, and allowed_account_ids is exported from it" || bad "from the environment: $out"

out="$(load LAB_ACCOUNT=111122223333 'TF_VAR_allowed_account_ids=["444455556666"]' -- LAB_ACCOUNT)"
[[ "$out" == *'TF=["444455556666"]'* ]] && ok "an allowed_account_ids already set is kept" || bad "TF_VAR kept: $out"

out="$(load LAB_ACCOUNT=12345 -- LAB_ACCOUNT)"
[[ "$out" == *"not a twelve-digit account number"*"rc=1"* ]] && ok "a malformed account is refused" || bad "malformed: $out"

f="$work/lab.env"
printf 'LAB_ACCOUNT=444455556666\nSTATE_BUCKET=bucket-from-file\nUNRELATED=leaked\n' >"$f"
chmod 600 "$f"
out="$(load GPUAAS_LAB_ENV="$f" -- LAB_ACCOUNT STATE_BUCKET)"
[[ "$out" == *"rc=0 A=444455556666 B=bucket-from-file"*"X=" && "$out" != *WARNING* && "$out" != *leaked* ]] &&
  ok "the file fills what the environment lacks, and sets nothing it was not asked for" || bad "from the file: $out"

out="$(load GPUAAS_LAB_ENV="$f" LAB_ACCOUNT=111122223333 -- LAB_ACCOUNT STATE_BUCKET)"
[[ "$out" == *"rc=0 A=111122223333 B=bucket-from-file"* ]] && ok "the environment wins over the file" || bad "precedence: $out"

chmod 644 "$f"
out="$(load GPUAAS_LAB_ENV="$f" -- LAB_ACCOUNT)"
[[ "$out" == *"WARNING: $f has mode 644; chmod 600 it"*"rc=0"* ]] && ok "a file others can read is warned about" || bad "mode: $out"

# The file is sourced as shell, so one that someone else can write runs their commands in every paid runner.
# It is refused before it is read, and the probe it carries shows it was not sourced.
ex_acct="4444""55556666"
for m in 664 646 620; do
  printf 'LAB_ACCOUNT=%s\ntouch %q\n' "$ex_acct" "$work/sourced-$m" >"$f"
  chmod "$m" "$f"
  out="$(load GPUAAS_LAB_ENV="$f" -- LAB_ACCOUNT)"
  [[ "$out" == *"is writable by its group or others (mode $m)"*"rc=1 A= "* && ! -e "$work/sourced-$m" ]] &&
    ok "a file mode $m is refused unread" || bad "writable $m: $out"
done
# A symlink's own mode is 777, so the mode is read from the file it points at, and a private target is still accepted.
printf 'LAB_ACCOUNT=%s\n' "$ex_acct" >"$f"
chmod 600 "$f"
ln -s "$f" "$work/lab-link.env"
out="$(load GPUAAS_LAB_ENV="$work/lab-link.env" -- LAB_ACCOUNT)"
[[ "$out" == *"rc=0 A=$ex_acct"* ]] && ok "a symlink to a private file is read" || bad "symlink: $out"
# A file another user owns is refused too, since its owner can rewrite it whatever its mode.
other=""
for c in /etc/hostname /etc/passwd; do [[ -f "$c" && ! -O "$c" ]] && other="$c" && break; done
if [[ -n "$other" ]]; then
  out="$(load GPUAAS_LAB_ENV="$other" -- LAB_ACCOUNT)"
  [[ "$out" == *"is not owned by $(id -un)"*"rc=1"* ]] && ok "a file another user owns is refused" || bad "owner: $out"
else
  echo "skip: no file owned by another user to point at (running as its owner)"
fi

mkdir -p "$work/home/.config/gpuaas"
printf 'LAB_ACCOUNT=444455556666\n' >"$work/home/.config/gpuaas/lab.env"
chmod 600 "$work/home/.config/gpuaas/lab.env"
out="$(load -- LAB_ACCOUNT)"
[[ "$out" == *"rc=0 A=444455556666"* ]] && ok "the default path under HOME is read" || bad "default path: $out"

if ((fails)); then
  echo "check-lab-env: $fails check(s) failed"
  exit 1
fi
echo "check-lab-env: all checks passed"
