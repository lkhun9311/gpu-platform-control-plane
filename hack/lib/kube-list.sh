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

# kl_count CMD...: prints how many non-empty lines CMD printed; returns 2, printing nothing, when CMD fails.
kl_count() {
  local out
  out=$("$@") || return 2
  printf '%s\n' "$out" | grep -c . || true
}
