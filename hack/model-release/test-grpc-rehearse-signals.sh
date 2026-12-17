#!/usr/bin/env bash
# Checks that what grpc-rehearse-kind.sh creates is left to teardown when a signal or a killed kubectl cuts the create.
# The script's own own_create, on_signal, teardown and trap lines are run, with a kc stub in place of kubectl.
# Nothing touches a cluster.
set -u
S=${1:-$(dirname "$0")/grpc-rehearse-kind.sh}
fns=$(awk '/^(own_create|on_signal|teardown)\(\) \{/{p=1} p{print} p&&/^}/{p=0}' "$S")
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
# 4. A kind create cut before it returned leaves its retained nodes with no ownership marker; teardown must still remove
# them, which it may only because the cluster's name carries the run's ID and so cannot be another run's.
lib=$(dirname "$S")/../lib/kind-owned.sh
cluster=$(grep -E '^KIND_CLUSTER=' "$S")
if ! grep -q '\$RUN' <<<"$cluster"; then
  echo "FAIL: interrupted create case: the cluster name does not carry the run's ID: ${cluster:-no KIND_CLUSTER line}"
  fail=1
else
  dock=$work/docker
  WORK=$(mktemp -d -p "$work") bash -c "$common"'
. '"$lib"'
'"$cluster"'
KO_MARK='"$work"'/no-marker
KCFG=""
OWN_CLUSTER=1
kc() { return 0; }
kubectl() { return 0; }
kind() { [ "$1" = get ] && echo "$KIND_CLUSTER"; return 0; }
docker() { echo "$*" >> '"$dock"'; [ "$1" = ps ] && echo node-of-this-run; return 0; }
'"$fns"'
teardown
' >/dev/null 2>&1
  if grep -q '^rm -f -v node-of-this-run' "$dock" 2>/dev/null; then
    echo "ok: a cluster whose create was cut before the marker was written is still deleted"
  else
    echo "FAIL: interrupted create case: teardown removed no node; docker calls: $(tr '\n' ';' < "$dock" 2>/dev/null)"
    fail=1
  fi
fi
exit $fail
