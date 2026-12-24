#!/usr/bin/env bash
# Checks that what grpc-rehearse-kind.sh creates is left to teardown when a signal or a killed kubectl cuts the create.
# The script's own own_create, on_signal, teardown and trap lines are run, with a kc stub in place of kubectl.
# Nothing touches a cluster.
set -u
S=${1:-$(dirname "$0")/grpc-rehearse-kind.sh}
fns=$(awk '/^CLEANUP_TIMEOUT=/{print} /^(own_create|on_signal|teardown)\(\) \{/{p=1} p{print} p&&/^}/{p=0}' "$S")
traps=$(grep -E '^trap .*(INT|TERM)' "$S")
# Each piece is checked for, so a renamed function fails here rather than leaving a probe that tests nothing.
for f in own_create teardown; do
  grep -q "^$f() {" <<<"$fns" || { echo "FAIL: $f not found in $S"; exit 1; }
done
[ -n "$traps" ] || { echo "FAIL: no INT/TERM trap found in $S"; exit 1; }
fail=0
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The stand-ins every case shares: the script's globals, a manifest that carries the run's label, and a log that drops.
common='
LOG=/dev/null
OWNED=()
HOLD=0
HELD=""
PF=""
OWN_CLUSTER=0
CLEANUP_FAILED=0
CREATE_TRIED=0
RUN=20261217000000-1
RUN_LABEL=grpc-rehearse.lkhun9311.github.io/run
OWNED_KINDS=namespaces,clusterroles.rbac.authorization.k8s.io,clusterrolebindings.rbac.authorization.k8s.io
log() { :; }
scrub() { cat; }
run() { "$@"; }
'
printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata: {name: probe, labels: {grpc-rehearse.lkhun9311.github.io/run: "20261217000000-1"}}\n' \
  > "$work/manifest.yaml"

# 1. A signal that arrives as the create returns: the name it printed must reach teardown.
out=$(WORK=$(mktemp -d -p "$work") bash -c "$common"'
die() { echo "teardown sees: ${OWNED[*]:-nothing}"; exit 1; }
kc() { kill -TERM $$; sleep 0.2; echo "clusterrolebinding.rbac.authorization.k8s.io/probe"; }
'"$fns"'
'"$traps"'
own_create '"$work/manifest.yaml"'
echo "the signal was not handled"
' 2>&1)
if [ "$out" = "teardown sees: clusterrolebinding.rbac.authorization.k8s.io/probe" ]; then
  echo "ok: an object created as the signal arrived is left to teardown"
else
  echo "FAIL: signal case: $out"
  fail=1
fi

# 2. A kubectl killed after the apiserver committed the create prints no name; teardown must still delete by label.
calls=$work/calls
out=$(WORK=$(mktemp -d -p "$work") bash -c "$common"'
die() { teardown; exit 1; }
kc() { echo "$*" >> '"$calls"'; [ "$1" = create ] && return 1; return 0; }
'"$fns"'
own_create '"$work/manifest.yaml"' || die "create"
' 2>&1)
if grep -q -- "delete .*-l grpc-rehearse.lkhun9311.github.io/run=20261217000000-1" "$calls" 2>/dev/null; then
  echo "ok: a create that returned no name is deleted by the run's label"
else
  echo "FAIL: nameless create case: teardown made no delete by label; kubectl calls: $(tr '\n' ';' < "$calls" 2>/dev/null)"
  fail=1
fi
# An apiserver that accepts the connection and then stops answering must not hold teardown before the cluster delete.
if grep -- "delete " "$calls" 2>/dev/null | grep -qv -- "--request-timeout=[0-9]"; then
  echo "FAIL: nameless create case: a teardown delete has no request timeout; kubectl calls: $(tr '\n' ';' < "$calls" 2>/dev/null)"
  fail=1
else
  echo "ok: every teardown delete carries a request timeout"
fi

# 3. A manifest with an object that does not carry the label is refused before anything is created.
rm -f "$calls"
printf 'apiVersion: v1\nkind: Namespace\nmetadata: {name: unlabelled}\n' > "$work/unlabelled.yaml"
WORK=$(mktemp -d -p "$work") bash -c "$common"'
kc() { echo "$*" >> '"$calls"'; return 0; }
'"$fns"'
own_create '"$work/unlabelled.yaml"'
' >/dev/null 2>&1
rc=$?
if [ "$rc" != 0 ] && ! grep -q '^create' "$calls" 2>/dev/null; then
  echo "ok: an object without the run's label is refused before the create"
else
  echo "FAIL: unlabelled case: own_create returned $rc; kubectl calls: $(tr '\n' ';' < "$calls" 2>/dev/null)"
  fail=1
fi
# 4. A kind create cut before it returned, or one that lost its name to another run, leaves nodes under the name with no
# ownership marker.
# Teardown must remove none of them: a name kind listed as free can still be taken by someone else before the create.
lib=$(dirname "$S")/../lib/kind-owned.sh
cluster=$(grep -E '^KIND_CLUSTER=' "$S")
dock=$work/docker
# The child prints the failed-cleanup count only once teardown has returned, so a child that died early fails here.
# It runs under the rehearsal's own set -uo pipefail, so an unset name in teardown stops it here as it would there.
out=$(WORK=$(mktemp -d -p "$work") bash -uo pipefail -c "$common"'
. '"$lib"'
'"$cluster"'
KO_MARK='"$work"'/no-marker
KCFG=""
OWN_CLUSTER=1
kc() { return 0; }
kubectl() { return 0; }
kind() { [ "$1" = get ] && echo "$KIND_CLUSTER"; return 0; }
docker() { echo "$*" >> '"$dock"'; [ "$1" = ps ] && echo node-of-another-run; return 0; }
'"$fns"'
teardown
echo "cleanup_failed=$CLEANUP_FAILED"
' 2>/dev/null)
# shellcheck disable=SC2016 # the script's own call, matched as written
if ! grep -qF 'ko_delete "$KIND_CLUSTER"' <<<"$fns"; then
  # Without the delete call the probe below passes by removing nothing at all.
  echo "FAIL: unowned nodes case: teardown does not delete the cluster through ko_delete, so this probe tests nothing"
  fail=1
elif grep -q '^rm ' "$dock" 2>/dev/null; then
  echo "FAIL: unowned nodes case: teardown removed a node it has no marker for: $(grep '^rm ' "$dock" | tr '\n' ';')"
  fail=1
elif ! grep -q '^ps ' "$dock" 2>/dev/null || [ "$out" != cleanup_failed=1 ]; then
  # Teardown must have looked for the nodes and counted the ones it left as a failed cleanup step.
  echo "FAIL: unowned nodes case: teardown did not report the nodes it left (${out:-no output}; docker calls: $(tr '\n' ';' < "$dock" 2>/dev/null))"
  fail=1
else
  echo "ok: nodes under the cluster's name with no ownership marker are left up and counted as a failed cleanup step"
fi
exit $fail
