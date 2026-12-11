#!/usr/bin/env bash
# Checks the file push of hack/otel-load-kind.sh without a cluster: push_to_pod and lines_in_pod run against a fake `k`
# that records each exec and runs its command on local paths.
# On EKS on 2026-12-11 an `exec -i` stdin push exited 0 and delivered nothing, once to the load client and once to the
# probe, so every push must refuse a file that did not arrive whole.
# Mutations that turn this red: drop the sha256 comparison from push_to_pod, drop the count from lines_in_pod, or push
# the trace ids or the fetcher with `exec -i` again.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
SCRIPT="$REPO/hack/otel-load-kind.sh"
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# The two functions are cut from the script itself, so the test runs the code the run runs, not a copy of it.
fns="$TMP/fns.sh"
sed -n -e '/^push_to_pod() {$/,/^}$/p' -e '/^lines_in_pod() {$/,/^}$/p' "$SCRIPT" >"$fns"
grep -q '^push_to_pod() {$' "$fns" && grep -q '^lines_in_pod() {$' "$fns" ||
  { echo "FAIL: push_to_pod or lines_in_pod not found in $SCRIPT"; exit 1; }

# The fake k drops `-n NS exec TARGET --`, records the target and the command, and runs the command here.
# FAKE_MODE=corrupt changes one character of the second piece; FAKE_MODE=drop writes no piece at all, as the stdin push
# delivered nothing.
cat >"$TMP/fake.sh" <<'SH'
k() {
  local pod
  [ "$1" = -n ] && shift 2
  [ "$1" = exec ] || { echo "fake k: not an exec: $*" >&2; return 1; }
  pod="$2"
  shift 2
  if [ "$1" = -i ]; then echo "STDIN $pod" >>"$CALLS"; shift; fi
  [ "$1" = -- ] || { echo "fake k: no -- in exec" >&2; return 1; }
  shift
  echo "$pod $*" | cut -c1-120 >>"$CALLS"
  if [ "${3:-}" = 'printf %s "$1" >>"$2.b64"' ]; then
    PIECE=$((PIECE + 1))
    echo "$PIECE" >"$PIECES"
    case "${FAKE_MODE:-}" in
      drop) return 0 ;;
      corrupt) if [ "$PIECE" = 2 ]; then
          local c="$5"
          set -- "$1" "$2" "$3" "$4" "$(printf %s "$c" | tr 'A-Za-z' 'B-ZAb-za')" "$6"
        fi ;;
    esac
  fi
  "$@"
}
die() { echo "DIE: $*"; exit 1; }
SH

ids="$TMP/ids"
for _ in $(seq 300); do od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; echo; done >"$ids"

# run MODE POD SRC DST WANT_LINES: pushes and counts in a subshell, and prints the output.
run() {
  CALLS="$TMP/calls.$1" PIECES="$TMP/pieces.$1" PIECE=0 FAKE_MODE="$1" bash -c '
    set -uo pipefail
    . "$0"; . "$1"
    push_to_pod "$2" "$3" "$4"
    lines_in_pod "$2" "$4" "$5"
    echo PUSHED' "$TMP/fake.sh" "$fns" "${@:2}" 2>&1
}

out=$(run whole deploy/probe "$ids" "$TMP/pod-whole/jq/ids" 300); rc=$?
if [ "$rc" = 0 ] && cmp -s "$ids" "$TMP/pod-whole/jq/ids" && grep -q PUSHED <<<"$out"; then
  ok "300 trace ids arrive whole in $(cat "$TMP/pieces.whole") pieces"
else
  bad "a clean push was refused or changed the file (rc $rc): $out"
fi
[ "$(cat "$TMP/pieces.whole")" -ge 2 ] && ok "the list is long enough to need more than one piece" ||
  bad "the list went in one piece, so the corrupted second piece below would test nothing"
grep -q '^deploy/probe ' "$TMP/calls.whole" && ! grep -qv '^deploy/probe ' "$TMP/calls.whole" &&
  ok "every exec went to the named target" || bad "an exec went elsewhere: $(grep -v '^deploy/probe ' "$TMP/calls.whole")"

out=$(run corrupt deploy/probe "$ids" "$TMP/pod-corrupt/jq/ids" 300); rc=$?
if [ "$rc" != 0 ] && grep -q "DIE: .*has sha256" <<<"$out" && ! grep -q PUSHED <<<"$out"; then
  ok "one corrupted piece is refused by the checksum: ${out##*DIE: }"
else
  bad "a corrupted piece was not refused (rc $rc): $out"
fi

out=$(run drop deploy/probe "$ids" "$TMP/pod-drop/jq/ids" 300); rc=$?
if [ "$rc" != 0 ] && grep -q "DIE: .*has sha256" <<<"$out"; then
  ok "a push that delivers nothing is refused, as the stdin push on EKS should have been"
else
  bad "an empty delivery was not refused (rc $rc): $out"
fi

# An empty source passes its own checksum, so only the line count stops it.
: >"$TMP/empty"
out=$(run whole2 deploy/probe "$TMP/empty" "$TMP/pod-empty/jq/ids" 300); rc=$?
if [ "$rc" != 0 ] && grep -q "DIE: .*holds .*0.* lines" <<<"$out"; then
  ok "an empty list is refused by the line count: ${out##*DIE: }"
else
  bad "an empty list with a matching checksum was not refused (rc $rc): $out"
fi

# No push in the script uses exec stdin any more.
left=$(grep -n 'exec -i' "$SCRIPT" | grep -v '^[0-9]*:[[:space:]]*#')
[ -z "$left" ] && ok "no exec -i push left in hack/otel-load-kind.sh" || bad "stdin pushes remain: $left"
for f in /jq/ids /jq/fetch.sh /work/plan.tsv /work/run.sh; do
  grep -qE "^push_to_pod [^ ]+ \"[^\"]+\" $f\$" "$SCRIPT" && ok "$f goes through push_to_pod" || bad "$f is not pushed by push_to_pod"
done
grep -qE '^lines_in_pod deploy/probe /jq/ids "\$N"$' "$SCRIPT" && ok "the trace id list is counted in the probe Pod" ||
  bad "the trace id list is not counted in the probe Pod"

if [ "$fail" != 0 ]; then echo "check-otel-load-push: FAILED"; exit 1; fi
echo "check-otel-load-push: ok"
