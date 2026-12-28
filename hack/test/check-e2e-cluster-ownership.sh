#!/usr/bin/env bash
# Checks that `make test-e2e` deletes the kind cluster only when it created it, and matches the cluster's name whole.
# The real Makefile runs in an empty directory with stand-ins for kind and go, so no cluster is touched and no file of
# the repository is regenerated.
# Mutations that turn this red: call cleanup-test-e2e without the mark, or match the name as a substring again.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }
# harness-check runs this under make, whose flags would reach the make below.
unset MAKEFLAGS MFLAGS MAKELEVEL

mkdir -p "$TMP/bin" "$TMP/tree"
cp "$REPO/Makefile" "$TMP/tree/"
cat >"$TMP/bin/kind" <<'STUB'
#!/usr/bin/env bash
echo "$*" >>"$STATE/calls"
case "$1 $2" in
  "get clusters") [ -z "${LIST_FAILS:-}" ] || exit 1; cat "$STATE/clusters" ;;
  "create cluster") echo "$4" >>"$STATE/clusters" ;;
  "delete cluster") grep -vxF -- "$4" "$STATE/clusters" >"$STATE/left"; mv "$STATE/left" "$STATE/clusters" ;;
esac
STUB
printf '#!/usr/bin/env bash\nexit "${GO_RC:-0}"\n' >"$TMP/bin/go"
chmod +x "$TMP/bin/kind" "$TMP/bin/go"

# e2e [VAR=VALUE...]: one `make test-e2e`; -o skips the code generation, which is not what is checked.
e2e() {
  : >"$TMP/calls"
  env STATE="$TMP" PATH="$TMP/bin:$PATH" "$@" make -C "$TMP/tree" -o manifests -o generate -o fmt -o vet \
    test-e2e KIND=kind KIND_CLUSTER=e2e >"$TMP/out" 2>&1
}
called() { grep -q "^$1 cluster --name e2e\$" "$TMP/calls"; }

echo e2e >"$TMP/clusters"
e2e; rc=$?
[ "$rc" = 0 ] && ! called create && ! called delete && ok "a cluster that was already there is reused and left" ||
  bad "with the cluster already there: exit $rc, calls: $(paste -sd';' "$TMP/calls")"

: >"$TMP/clusters"
e2e; rc=$?
[ "$rc" = 0 ] && called create && called delete && ok "a cluster the run created is deleted" ||
  bad "with no cluster: exit $rc, calls: $(paste -sd';' "$TMP/calls"), $(tail -2 "$TMP/out")"

echo my-e2e-2 >"$TMP/clusters"
e2e; rc=$?
[ "$rc" = 0 ] && called create && [ "$(cat "$TMP/clusters")" = my-e2e-2 ] && ok "a longer name that contains it is another cluster" ||
  bad "with my-e2e-2 there: exit $rc, calls: $(paste -sd';' "$TMP/calls")"

# A failed run keeps its cluster for a look, and the next run finds a cluster it did not create.
: >"$TMP/clusters"
e2e GO_RC=1; rc=$?
[ "$rc" != 0 ] && called create && ! called delete && ok "a failed run keeps its cluster" || bad "a failed run: exit $rc, calls: $(paste -sd';' "$TMP/calls")"
e2e; rc=$?
[ "$rc" = 0 ] && ! called delete && ok "the next run does not take the cluster for its own" ||
  bad "the run after a failed one: exit $rc, calls: $(paste -sd';' "$TMP/calls")"

e2e LIST_FAILS=1; rc=$?
[ "$rc" != 0 ] && ! called create && ok "a list that cannot be read stops the run" ||
  bad "with an unreadable list: exit $rc, calls: $(paste -sd';' "$TMP/calls")"

if [ "$fail" != 0 ]; then echo "check-e2e-cluster-ownership: FAILED"; exit 1; fi
