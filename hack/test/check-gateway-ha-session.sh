#!/usr/bin/env bash
#
# Checks two pieces of hack/eks-gitops-session.sh's GATEWAY_HA=yes run without a cluster.
# gateway_ha_clear must delete only what carries the run id the runner recorded, and nothing when no id was recorded,
# because the namespaces it once deleted by name could belong to someone else.
# The jq that reports refusals and inconclusive counts must print both counts, because a pipe binds looser than a comma.
#
#   bash hack/test/check-gateway-ha-session.sh
#
# The functions are cut out of the session script by name and run against a fake kc that records its calls.
# The last two cases run mutated copies and check this test notices.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# fn_body FILE NAME prints the definition of shell function NAME from FILE.
fn_body() { awk -v n="$2" '$0 ~ "^"n"\\(\\) \\{" {p=1} p {print} p && /^}/ {exit}' "$1"; }

# clear_calls SESSION_SCRIPT ID_FILE_CONTENT prints each kc call gateway_ha_clear made, or NONE.
clear_calls() {
  local src=$1 idfile=$work/run-id.txt
  rm -f "$idfile" "$work/calls"
  [ "$2" = MISSING ] || printf '%s\n' "$2" >"$idfile"
  (
    kc() { echo "$*" >>"$work/calls"; }
    e2e_wait() { return 0; }
    log() { :; }
    eval "$(fn_body "$src" gateway_ha_clear)"
    gateway_ha_clear "$idfile" >/dev/null 2>&1
  )
  if [ -s "$work/calls" ]; then cat "$work/calls"; else echo NONE; fi
}

# status_of SESSION_SCRIPT prints what the session's jq makes of a score with 2 refusals and 3 inconclusive.
status_of() {
  local prog
  prog=$(grep -oE "jq -r '\[[^']*\] \| @tsv'" "$1" | head -1 | sed -E "s/^jq -r '//; s/'$//")
  [ -n "$prog" ] || { echo NOPROG; return; }
  jq -r "$prog" <<<'{"refusals": ["a", "b"], "inconclusive": ["c", "d", "e"]}' 2>&1
}

check() {
  local src=$1 calls
  calls=$(clear_calls "$src" "20261212T151500Z-4242")
  if grep -q 'delete namespace -l gwha.lkhun9311.github.io/run=20261212T151500Z-4242' <<<"$calls" &&
    grep -q 'delete gpuquotapolicies,clusterrole,clusterrolebinding -l gwha.lkhun9311.github.io/run=20261212T151500Z-4242' <<<"$calls" &&
    ! grep -qE 'delete namespace gateway-ha|study=' <<<"$calls"; then
    echo clear-ok
  else
    echo "clear-bad: $calls"
  fi
  [ "$(clear_calls "$src" MISSING)" = NONE ] && echo missing-ok || echo "missing-bad"
  [ "$(clear_calls "$src" 'gateway-ha-2026-12-12')" = NONE ] && echo malformed-ok || echo "malformed-bad"
  [ "$(status_of "$src")" = "$(printf '2\t3')" ] && echo jq-ok || echo "jq-bad: $(status_of "$src")"
}

out=$(check hack/eks-gitops-session.sh)
for want in clear-ok missing-ok malformed-ok jq-ok; do
  grep -qx "$want" <<<"$out" && ok "$want" || bad "$want: $(grep -v -- '-ok$' <<<"$out" | head -3)"
done

# The first session version deleted both namespaces by name; this copy puts that back and must be caught.
mut=$work/by-name.sh
sed -E 's#^  kc delete namespace -l "\$sel" --ignore-not-found --wait=false \|\| true$#  kc delete namespace gateway-ha gateway-ha-serving --ignore-not-found --wait=false || true#' \
  hack/eks-gitops-session.sh >"$mut"
if cmp -s "$mut" hack/eks-gitops-session.sh; then
  bad "the by-name mutation did not apply"
elif grep -qx clear-ok <<<"$(check "$mut")"; then
  bad "deleting the namespaces by name was not noticed"
else
  ok "deleting the namespaces by name is noticed"
fi

# The jq as first written, without the parentheses.
mut=$work/jq.sh
sed -E "s#\[\(\.refusals \| length\), \(\.inconclusive \| length\)\]#[.refusals | length, .inconclusive | length]#" \
  hack/eks-gitops-session.sh >"$mut"
if cmp -s "$mut" hack/eks-gitops-session.sh; then
  bad "the jq mutation did not apply"
elif grep -qx jq-ok <<<"$(check "$mut")"; then
  bad "the unparenthesised jq was not noticed"
else
  ok "the unparenthesised jq is noticed"
fi

if ((fails)); then
  echo "check-gateway-ha-session: $fails failure(s)"
  exit 1
fi
echo "all checks passed"
