#!/usr/bin/env bash
# Checks hack/eks-integration/lib.sh's run_phases and finish_run with stand-in phases, touching no cluster.
#   1. A phase past its budget is stopped with everything it started, so no command it ran outlives it and the runner
#      moves on near the budget rather than when that command would have ended.
#   2. A phase with a zero budget, which only records why it is not run, is recorded as done, not as stopped.
#   3. A sealed archive verifies against its own SHA256SUMS and carries no home path.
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
OUT=$TMP/home/someone/run
mkdir -p "$OUT"
LOG=$OUT/run.log
exec 3>/dev/null
DEADLINE=$(($(date +%s) + 3600))
TEARDOWN_RESERVE=0
NS_H=none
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

echo "a line naming $OUT" >>"$LOG"
if finish_run; then ok "the archive sealed"; else bad "the archive did not seal"; fi
(cd "$OUT" && sha256sum --quiet -c SHA256SUMS) >/dev/null 2>&1 && ok "the sealed archive verifies against SHA256SUMS" ||
  bad "the sealed archive fails its own SHA256SUMS: $(cd "$OUT" && sha256sum --quiet -c SHA256SUMS 2>&1 | head -2 | tr '\n' ';')"
grep -rq '/home/someone' "$OUT" && bad "the sealed archive names a home path: $(grep -rh '/home/someone' "$OUT" | head -1)" ||
  ok "the sealed archive names no home path"
exit "$fail"
