#!/usr/bin/env bash
#
# Checks how hack/eks-gitops-runbook.sh serve-rehearse reads the tenant's GPU quota, with kubectl replaced by a stub and without a cluster.
#
#   bash hack/test/check-serve-rehearse.sh
#
# The quota controller counts a Pod some time after it was created, and one reading ended a paid session on a count that was only late.
# The later checks of serve-rehearse fail here, because the stub answers none of them, so each case reads only the lines of the Pod and its quota.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin"
# The quota's answers come from a file, one line a reading, and the last line is repeated.
cat >"$work/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "config get-contexts -o name") echo stub-ctx ;;
  *"get resourcequota gpuquota-serve-a-quota"*)
    echo read >>"$STUB_DIR/reads"
    n=$(wc -l <"$STUB_DIR/reads")
    total=$(wc -l <"$STUB_DIR/answers")
    sed -n "$((n < total ? n : total))p" "$STUB_DIR/answers" | tr -d '\n'
    ;;
  *"get pod -l"*)
    uid=u1
    [[ ! -s "$STUB_DIR/replaced" || ! -s "$STUB_DIR/reads" ]] || uid=$(cat "$STUB_DIR/replaced")
    echo '{"items":[{"metadata":{"name":"engine","uid":"'"$uid"'"},"status":{"phase":"Pending"}}]}'
    ;;
  *"get pod engine"*) cat "$STUB_DIR/pod" 2>/dev/null || echo "u1|Pending|0/2 nodes match Pod's node affinity/selector" ;;
  *) exit 97 ;;
esac
EOF
for tool in helm terraform aws; do printf '#!/bin/sh\necho stub\n' >"$work/bin/$tool"; done
printf '#!/bin/sh\nexit 0\n' >"$work/bin/sleep"
chmod +x "$work/bin/"*

# run_case NAME WAIT ANSWER...: the quota answers each ANSWER in turn.
run_case() {
  local dir="$work/$1" wait="$2"
  shift 2
  mkdir -p "$dir"
  # REPLACED is the uid the engine has once the quota was read, and POD what its own record says then.
  printf '%s' "${REPLACED:-}" >"$dir/replaced"
  [[ -z "${POD:-}" ]] || printf '%s' "$POD" >"$dir/pod"
  printf '%s\n' "$@" >"$dir/answers"
  : >"$dir/reads"
  PATH="$work/bin:$PATH" CONTEXT=stub-ctx EXDIR="$dir" WAIT_SERVE_SYNC=1 WAIT_SERVE_CHARGED="$wait" STUB_DIR="$dir" \
    timeout 60 hack/eks-gitops-runbook.sh serve-rehearse >"$dir/out.txt" 2>&1
}

says() { grep -qF "$2" "$work/$1/out.txt"; }
CHARGED="ok   charged against gpuquota-serve-a-quota"
NOT_CHARGED="FAIL gpuquota-serve-a-quota does not show the engine charged within"

run_case late 30 0 "" 0 1
if says late "$CHARGED" && ! says late "$NOT_CHARGED"; then ok "a count that comes late is waited for"; else bad "a late count was not waited for: $(tail -5 "$work/late/out.txt")"; fi
if [[ "$(wc -l <"$work/late/reads")" == 4 ]]; then ok "the waiting ends at the first reading of 1"; else bad "the quota was read $(wc -l <"$work/late/reads") times, want 4"; fi

run_case never 2 0
if says never "$NOT_CHARGED 2s (used=0)" && ! says never "$CHARGED"; then ok "a Pod the quota never counts is refused when the wait ends"; else bad "an uncounted Pod was not refused: $(tail -5 "$work/never/out.txt")"; fi

run_case unreadable 2 ""
if says unreadable "$NOT_CHARGED 2s (used=unreadable)"; then ok "a quota that cannot be read is refused and named as that"; else bad "an unreadable quota was not refused: $(tail -5 "$work/unreadable/out.txt")"; fi

run_case more 2 2
if says more "$NOT_CHARGED 2s (used=2)"; then ok "a quota charged with more than the one engine is refused"; else bad "a count of 2 was not refused: $(tail -5 "$work/more/out.txt")"; fi

PENDING="ok   Pending for node affinity"
if says late "$PENDING"; then ok "the scheduling of the engine that was charged is read"; else bad "the Pod was not read: $(tail -5 "$work/late/out.txt")"; fi

REPLACED=u2 run_case replaced 30 0 1
if says replaced "FAIL the engine Pod engine (uid u1) is not the one engine Pod any more" && ! says replaced "$CHARGED" && ! says replaced "$PENDING"; then ok "a count that may be a replacement's is refused"; else bad "a replaced engine was not refused: $(tail -5 "$work/replaced/out.txt")"; fi

POD="u2|Pending|node affinity" run_case renamed 2 1
if says renamed "FAIL expected Pending for node affinity" && ! says renamed "$PENDING"; then ok "the state of another Pod of the same name is not taken"; else bad "another Pod's state was taken: $(tail -5 "$work/renamed/out.txt")"; fi

POD="u1|Running|" run_case started 2 1
if says started "FAIL expected Pending for node affinity, got phase=Running"; then ok "an engine that was scheduled during the wait is refused"; else bad "a scheduled engine was not refused: $(tail -5 "$work/started/out.txt")"; fi

((fails == 0)) || { echo "$fails check(s) failed"; exit 1; }
