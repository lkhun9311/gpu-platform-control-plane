#!/usr/bin/env bash
# Checks that a signal arriving while grpc-rehearse-kind.sh creates its objects still leaves them to teardown.
# The script's own own_create, on_signal and trap lines are run, with a kc that signals the shell mid-create.
# Nothing touches a cluster.
set -u
S=${1:-$(dirname "$0")/grpc-rehearse-kind.sh}
fns=$(awk '/^(own_create|on_signal)\(\) \{/{p=1} p{print} p&&/^}/{p=0}' "$S")
traps=$(grep -E '^trap .*(INT|TERM)' "$S")
# Each piece is checked for, so a renamed function fails here rather than leaving a probe that tests nothing.
grep -q '^own_create() {' <<<"$fns" || { echo "FAIL: own_create not found in $S"; exit 1; }
[ -n "$traps" ] || { echo "FAIL: no INT/TERM trap found in $S"; exit 1; }
out=$(bash -c '
LOG=/dev/null
OWNED=()
HOLD=0
HELD=""
die() { echo "teardown sees: ${OWNED[*]:-nothing}"; exit 1; }
kc() { kill -TERM $$; sleep 0.2; echo "clusterrolebinding.rbac.authorization.k8s.io/probe"; }
'"$fns"'
'"$traps"'
own_create /dev/null
echo "the signal was not handled"
' 2>&1)
if [ "$out" = "teardown sees: clusterrolebinding.rbac.authorization.k8s.io/probe" ]; then
  echo "ok: an object created as the signal arrived is left to teardown"
  exit 0
fi
echo "FAIL: $out"
exit 1
