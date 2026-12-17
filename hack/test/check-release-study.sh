#!/usr/bin/env bash
# Checks hack/eks-integration/release-study.sh's release_study against a stand-in kubectl, touching no cluster.
#   1. A study that left no namespace is released at once, and nothing is deleted.
#   2. A study that left its collector has the collector's /study archived before the namespace is deleted, and is
#      released only once the namespace reads as gone.
#   3. A namespace that does not go, or that cannot be read, is not released, and a silent API or an exhausted budget
#      ends the release rather than holding the session.
#   4. The session runs the integration phases only after the release succeeded.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d "${TMPDIR:-/tmp}/release-study-XXXXXX") || exit 1
trap '[ -n "${KEEP_TMP:-}" ] || rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

# The stand-in reads the namespace's state from $TMP/ns: absent, present, stuck (never goes) or forbidden.
mkdir -p "$TMP/bin"
cat >"$TMP/bin/kubectl" <<'SH'
#!/usr/bin/env bash
state=$(cat "$STUB/ns")
echo "$*" >>"$STUB/calls"
case "$*" in
  *"get namespace"*)
    case "$state" in
      hang) exec sleep 120 ;;
      absent) echo 'Error from server (NotFound): namespaces "holdcap-study" not found' >&2; exit 1 ;;
      forbidden) echo 'Error from server (Forbidden): namespaces "holdcap-study" is forbidden' >&2; exit 1 ;;
      *) echo namespace/holdcap-study ;;
    esac ;;
  *"get pods --field-selector"*) echo pod/collector ;;
  *"exec collector"*) [ -n "${ARCHIVE_SLEEP:-}" ] && sleep "$ARCHIVE_SLEEP"; printf 'rows' ;;
  *"delete namespace"*) [ "$state" = present ] && echo absent >"$STUB/ns"; echo 'namespace "holdcap-study" deleted' ;;
  *) echo "stand-in output for: $*" ;;
esac
SH
chmod +x "$TMP/bin/kubectl"
export STUB=$TMP PATH="$TMP/bin:$PATH" RELEASE_POLL_S=0
# shellcheck source=hack/eks-integration/release-study.sh
. "$REPO/hack/eks-integration/release-study.sh" || exit 2

case_run() {
  echo "$1" >"$TMP/ns"
  : >"$TMP/calls"
  rm -rf "$TMP/out"
  why=$(release_study ctx holdcap-study "$TMP/out")
  rc=$?
}

case_run absent
[ "$rc" = 0 ] && ok "a study with no namespace is released: $why" || bad "a study with no namespace was refused: $why"
grep -q delete "$TMP/calls" && bad "a missing namespace was deleted anyway" || ok "nothing is deleted when nothing was left"

case_run present
[ "$rc" = 0 ] && ok "a left-behind collector is released: $why" || bad "a left-behind collector was not released: $why"
[ -s "$TMP/out/collector-study.tar.gz" ] && ok "the collector's /study is archived" || bad "the collector's /study is not archived"
[ -s "$TMP/out/describe-pods.txt" ] && ok "the study's Pods are described" || bad "the study's Pods are not described"
a=$(grep -n 'exec collector' "$TMP/calls" | head -1 | cut -d: -f1)
d=$(grep -n 'delete namespace' "$TMP/calls" | head -1 | cut -d: -f1)
if [ -n "$a" ] && [ -n "$d" ] && ((a < d)); then ok "the archive is taken before the delete"
else bad "the archive (call ${a:-none}) is not taken before the delete (call ${d:-none})"; fi
grep -q 'get namespace' <(sed -n "$((${d:-0} + 1)),\$p" "$TMP/calls") && ok "the namespace is read as gone after the delete" ||
  bad "the release did not read the namespace after deleting it"

case_run stuck
[ "$rc" != 0 ] && ok "a namespace that does not go is not released: $why" || bad "a namespace that never went was released"

case_run forbidden
[ "$rc" != 0 ] && ok "a namespace that cannot be read is not released: $why" || bad "an unreadable namespace was released"
grep -q delete "$TMP/calls" && bad "an unreadable namespace was deleted" || ok "an unreadable namespace is left alone"

# An API server that stops answering must not hold the paid card: each call and the whole release are bounded.
SECONDS=0
RELEASE_CALL_S=2 case_run hang
took=$SECONDS
[ "$rc" != 0 ] && ((took < 30)) && ok "a release against a silent API gives up in ${took}s: $why" ||
  bad "a release against a silent API returned $rc after ${took}s: $why"
echo present >"$TMP/ns"
RELEASE_BUDGET_S=0 case_run present
[ "$rc" != 0 ] && ok "a release past its overall budget is not released: $why" || bad "a release past its budget was released"
# An archive that starts inside the budget is cut at the budget, and no delete starts after it.
SECONDS=0
ARCHIVE_SLEEP=30 RELEASE_BUDGET_S=3 case_run present
took=$SECONDS
[ "$rc" != 0 ] && ((took < 15)) && ok "a slow archive is cut at the budget in ${took}s: $why" ||
  bad "a slow archive returned $rc after ${took}s with a 3 s budget: $why"
grep -q 'delete namespace' "$TMP/calls" && bad "a delete started after the budget ran out" || ok "no delete starts after the budget"

# timeout reads 0 as no limit, so a budget already spent must still cap an operation at a second, not lift the cap.
echo absent >"$TMP/ns"
release_study ctx holdcap-study "$TMP/out" >/dev/null
end=$(($(date +%s) - 5))
[ "$(release_cap 600)" = 1 ] && ok "a spent budget caps an operation at 1 s" || bad "a spent budget caps an operation at '$(release_cap 600)'"

# The session's wiring: the phases run inside the branch where the release succeeded, and nowhere else.
S=$REPO/hack/eks-gitops-session.sh
calls=$(grep -cE '^[[:space:]]*integration_run$' "$S")
guarded=$(grep -A2 'if why="$(release_study "$CLUSTER" holdcap-study' "$S" | grep -cE '^[[:space:]]*integration_run$')
if [ "$calls" = 1 ] && [ "$guarded" = 1 ]; then ok "the session runs the phases only after the study is released"
else bad "the session runs integration_run $calls time(s), $guarded of them after a successful release"; fi
exit "$fail"
