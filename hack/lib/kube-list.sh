# shellcheck shell=bash
# Reads a kubectl listing so that a failed kubectl never reads as an empty one.
#
# `[ -z "$(kubectl get ... -o name)" ]` and `kubectl get ... | wc -l` both report "nothing left" when kubectl itself
# fails, because the failure prints nothing to stdout; a check built on them passes on an unreachable API server.
# Like hack/lib/kind-owned.sh it never calls `set`, never `cd`s and installs no traps.

# kl_empty CMD...: 0 when CMD succeeds and prints nothing, 1 when it prints something, 2 when it fails.
kl_empty() {
  local out
  out=$("$@") || return 2
  [ -z "$out" ]
}

# kl_wait_empty SECONDS CMD...: runs CMD every 2 s until it lists nothing.
# 0 when it did; 1 when the deadline passed with something still listed; 2 when no run of CMD succeeded at all, so
# nothing was verified.
kl_wait_empty() {
  local deadline=$((SECONDS + $1)) listed=0 rc
  shift
  while ((SECONDS < deadline)); do
    rc=0
    kl_empty "$@" || rc=$?
    [ "$rc" = 0 ] && return 0
    [ "$rc" = 1 ] && listed=1
    sleep "${KL_POLL:-2}"
  done
  ((listed)) && return 1
  return 2
}

# kl_count CMD...: prints how many non-empty lines CMD printed; returns 2, printing nothing, when CMD fails.
kl_count() {
  local out
  out=$("$@") || return 2
  printf '%s\n' "$out" | grep -c . || true
}
