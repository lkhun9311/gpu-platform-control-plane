#!/usr/bin/env bash
# Checks that the kind ledger harnesses do not exit 0 when a run that passed could not remove its own cluster.
# The end of each script runs with its own teardown, log and die, and a stand-in ko_delete.
# Mutation that turns this red: put the bare `teardown` line back at the end of either script.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

for s in hack/control-api-kind.sh hack/usage-ledger-kind.sh; do
  # From the last call of teardown to the end, which is what runs after every criterion passed.
  at=$(grep -n '^teardown' "$REPO/$s" | grep -v '()' | tail -1 | cut -d: -f1)
  [ -n "$at" ] || { bad "$s has no final teardown, so nothing was checked"; continue; }
  {
    echo 'set -uo pipefail'
    echo "REC=$TMP LOG=$TMP/log.txt CREATED=1 CLUSTER=c KO_MARK=$TMP/mark PF_PID="
    # shellcheck disable=SC2016 # written literally; it expands when the end of the script runs
    echo 'WORK=$REC/work; ko_delete() { return "$DELETE_RC"; }'
    grep -E '^(log|run)\(\)' "$REPO/$s"
    sed -n '/^teardown() {$/,/^}$/p' "$REPO/$s"
    sed -n "$at,\$p" "$REPO/$s"
  } >"$TMP/end.sh"
  : >"$TMP/log.txt"
  DELETE_RC=0 bash "$TMP/end.sh" >"$TMP/out" 2>&1; rc=$?
  [ "$rc" = 0 ] && ok "$s exits 0 when its cluster is gone" || bad "$s exits $rc after a clean teardown: $(cat "$TMP/out")"
  DELETE_RC=1 bash "$TMP/end.sh" >"$TMP/out" 2>&1; rc=$?
  [ "$rc" = 1 ] && grep -q FAILED "$TMP/out" && ok "$s fails and says so when its cluster is left behind" ||
    bad "$s exits $rc when its cluster could not be deleted: $(cat "$TMP/out")"
done

if [ "$fail" != 0 ]; then echo "check-kind-teardown-status: FAILED"; exit 1; fi
