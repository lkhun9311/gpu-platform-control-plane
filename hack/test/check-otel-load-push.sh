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

# settle, cut from the script as well, against a gateway whose counters follow a list, one line of "ended exported error" per read.
sed -n -e '/^trace_counters() /p' -e '/^spans_accounted() {$/,/^}$/p' -e '/^settle() {$/,/^}$/p' "$SCRIPT" >"$TMP/settle.sh"
# reads LIST prints how many reads settle took and the stamp it left; the last line of LIST repeats.
reads() {
  mkdir -p "$TMP/block"
  : >"$TMP/block/fault.tsv"
  echo 0 >"$TMP/reads"
  LIST="$1" T="$TMP" bash -c '
    SETTLE_S=180 GW_IP=x LOG=/dev/null
    sleep() { :; }
    nsnow() { echo 1; }
    probe() {
      local n line
      n=$(($(cat "$T/reads") + 1)); echo "$n" >"$T/reads"
      line=$(sed -n "${n}p" <<<"$LIST"); [ -n "$line" ] || line=$(tail -1 <<<"$LIST")
      set -- $line
      printf "gpuaas_gateway_trace_spans_total{stage=\"%s\"} %s\n" ended "$1" exported "$2" export_error "$3"
    }
    . "$T/settle.sh"
    settle "$T/block"'
  echo "$(cat "$TMP/reads") $(cut -d' ' -f1 "$TMP/block/fault.tsv")"
}
got=$(reads '100 100 0')
[ "$got" = "2 settled" ] && ok "a gateway that accounted for every span settles on the second read" || bad "accounted spans settled as '$got'"
got=$(reads $'100 60 0\n100 60 0\n100 60 0\n100 60 0\n100 60 0\n100 60 40')
[ "$got" = "7 settled" ] && ok "an export call in flight for 25 s is waited for" || bad "an export in flight settled as '$got'"
got=$(reads '100 60 0')
[ "$got" = "9 settled" ] && ok "dropped spans settle after 40 s without a change" || bad "dropped spans settled as '$got'"

# A collector counts as gone only when the list was read.
sed -n -e '/^pod_uids() /p' -e '/^collector_uids() /p' -e '/^collector_gone() /p' "$SCRIPT" >"$TMP/gone.sh"
gone() { # OUTPUT EXIT
  WHAT="$1" RC="$2" T="$TMP" bash -c 'LOG=/dev/null; k() { printf %s "$WHAT"; return "$RC"; }; . "$T/gone.sh"; collector_gone && echo gone || echo kept'
}
got="$(gone '' 0) $(gone uid-1 0) $(gone '' 1)"
[ "$got" = "gone kept kept" ] && ok "a failed Pod listing is not a collector that is gone" || bad "gone, running and unread gave '$got'"

# The verdict's comparison of each answer with its own ledger row, cut from the script.
sed -n '/^rows_by_id = /,/^    reasons.append("%d requests differ/p' "$SCRIPT" >"$TMP/compare.py"
differ() {
  python3 -I - "$TMP/compare.py" "$1" "$2" <<'PY'
import sys
row = lambda i, n: {"requestId": i, "tenant": "t", "model": "m", "inputTokens": n, "outputTokens": 1}
ans = lambda i, n: {"request_id": i, "tenant": "t", "model": "m", "prompt_tokens": n, "completion_tokens": 1}
env = {"load_rows": [row("a", int(sys.argv[2])), row("b", int(sys.argv[3]))], "answered": [ans("a", 10), ans("b", 20)],
       "checks": {"client_vs_ledger": {}}, "ledger_ok": True, "reasons": []}
exec(open(sys.argv[1]).read(), env)
print(env["checks"]["client_vs_ledger"]["requests_that_differ"], len(env["reasons"]))
PY
}
got="$(differ 10 20) $(differ 20 10)"
[ "$got" = "0 0 2 1" ] && ok "two rows with their tokens swapped are told although the totals agree" || bad "the comparison by request gave '$got'"

if [ "$fail" != 0 ]; then echo "check-otel-load-push: FAILED"; exit 1; fi
echo "check-otel-load-push: ok"
