#!/usr/bin/env bash
# shellcheck disable=SC2016 # the stub bodies are written literally; they expand when the stubs run
# Checks that hack/serving-release.sh never deletes a kind cluster it did not create, with kind, make, docker,
# kubectl, kustomize and curl stubbed, so no cluster is needed:
#   1. an explicit CLUSTER that already exists is refused as a setup failure, and nothing is deleted;
#   2. a bad MODE, a build failure and a TERM before create make no delete call, while a same-name cluster exists;
#   3. a failure or a TERM after its own create deletes that cluster once, and only that one;
#   4. KEEP=1 leaves even its own cluster up;
#   5. the default name is per run, not the shared serving-release.
# The script runs from a copy of hack/ whose bin/ holds the stubs, because the script puts $PWD/bin first on PATH.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

R=$TMP/repo
mkdir -p "$R/hack" "$R/bin"
cp "$REPO/hack/serving-release.sh" "$R/hack/"
cp -r "$REPO/hack/serving-release" "$R/hack/"

# The kind stub logs every call and keeps the cluster list in a file.
# create refuses a name already listed, as kind does; SLOW_LOAD=1 holds the first image load, FAIL_LOAD=1 fails it.
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "kind $*" >>"$CALLS"' \
  'name=; prev=; for a in "$@"; do [ "$prev" = --name ] && name=$a; prev=$a; done' \
  'case "$1 $2" in' \
  '  "get clusters") cat "$CLUSTERS" ;;' \
  '  "create cluster") grep -qx -- "$name" "$CLUSTERS" && { echo "node(s) already exist for $name" >&2; exit 1; }; echo "$name" >>"$CLUSTERS" ;;' \
  '  "delete cluster") grep -vx -- "$name" "$CLUSTERS" >"$CLUSTERS.new" || true; mv "$CLUSTERS.new" "$CLUSTERS" ;;' \
  '  "load docker-image") if [ "${SLOW_LOAD:-0}" = 1 ]; then touch "$MARK"; sleep 3; fi; [ "${FAIL_LOAD:-0}" = 1 ] && exit 1 ;;' \
  'esac' \
  'exit 0' >"$R/bin/kind"
# The make stub fails the image build when FAIL_BUILD=1 and holds it when SLOW_BUILD=1.
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "make $*" >>"$CALLS"' \
  'case "$*" in *docker-build*)' \
  '  if [ "${SLOW_BUILD:-0}" = 1 ]; then touch "$MARK"; sleep 3; fi' \
  '  [ "${FAIL_BUILD:-0}" = 1 ] && exit 1 ;;' \
  'esac' \
  'exit 0' >"$R/bin/make"
# The kubectl stub refuses every call, so a run that gets past create stops at its first cluster step as a setup failure.
printf '%s\n' '#!/usr/bin/env bash' 'echo "kubectl $*" >>"$CALLS"' 'exit 1' >"$R/bin/kubectl"
for t in docker kustomize curl; do
  printf '%s\n' '#!/usr/bin/env bash' "echo \"$t \$*\" >>\"\$CALLS\"" 'exit 0' >"$R/bin/$t"
done
chmod +x "$R"/bin/*
# The stubs are first on PATH from the start too, because the script resolves kind before it prepends bin/.
export PATH=$R/bin:$PATH CALLS=$TMP/calls CLUSTERS=$TMP/clusters MARK=$TMP/mark

# reset lists the clusters that exist before a run: a shared serving-release and someone else's platform.
reset() { : >"$CALLS"; rm -f "$MARK"; printf '%s\n' serving-release platform pre-existing >"$CLUSTERS"; }
deletes() { grep -c '^kind delete' "$CALLS" || true; }
created() { sed -n 's/^kind create cluster .*--name \([^ ]*\).*/\1/p' "$CALLS"; }
# run starts the copied script with the given environment and records its exit status in rc.
run() { rc=0; env OUT="$TMP/out" WAIT_S=1 "$@" bash "$R/hack/serving-release.sh" >/dev/null 2>&1 || rc=$?; }
# run_term starts the script, sends it TERM once a stub has written the marker, and records its exit status in rc.
run_term() {
  local pid i
  env OUT="$TMP/out" WAIT_S=1 "$@" bash "$R/hack/serving-release.sh" >/dev/null 2>&1 &
  pid=$!
  for i in $(seq 1 100); do [ -e "$MARK" ] && break; sleep 0.1; done
  [ -e "$MARK" ] || bad "the stub never wrote its marker, so the TERM case did not run"
  kill -TERM "$pid"
  rc=0; wait "$pid" || rc=$?
}

# 1. An explicit CLUSTER that exists: setup failure, no create, no delete.
reset; run CLUSTER=pre-existing
if [ "$rc" = 2 ] && [ "$(deletes)" = 0 ] && ! grep -q '^kind create' "$CALLS"; then
  ok "an existing CLUSTER is refused with exit 2 and nothing is deleted"
else
  bad "an existing CLUSTER: exit $rc, $(deletes) delete calls: $(grep '^kind' "$CALLS" | tr '\n' ';')"
fi

# 2. A bad MODE, with both the default and an explicit existing name.
for name in "" pre-existing; do
  reset; run MODE=bogus ${name:+CLUSTER=$name}
  if [ "$rc" = 2 ] && [ "$(deletes)" = 0 ]; then ok "a bad MODE (CLUSTER='$name') exits 2 and deletes nothing"
  else bad "a bad MODE (CLUSTER='$name'): exit $rc, $(deletes) delete calls"; fi
done

# 3. A build failure, while serving-release exists.
reset; run FAIL_BUILD=1
if [ "$rc" = 2 ] && [ "$(deletes)" = 0 ]; then ok "a build failure exits 2 and deletes nothing"
else bad "a build failure: exit $rc, $(deletes) delete calls: $(grep '^kind delete' "$CALLS" | tr '\n' ';')"; fi

# 4. A TERM during the build, before any create.
reset; run_term SLOW_BUILD=1
if [ "$rc" = 143 ] && [ "$(deletes)" = 0 ]; then ok "a TERM before create exits 143 and deletes nothing"
else bad "a TERM before create: exit $rc, $(deletes) delete calls: $(grep '^kind delete' "$CALLS" | tr '\n' ';')"; fi

# 5. A failure after its own create deletes exactly the cluster it created, by default name and by explicit name.
reset; run FAIL_LOAD=1
name=$(created)
if [ "$rc" = 2 ] && [ -n "$name" ] && [ "$name" != serving-release ] && [ "$(deletes)" = 1 ] \
  && grep -qx "kind delete cluster --name $name" "$CALLS" && grep -qx serving-release "$CLUSTERS"; then
  ok "a failure after create deletes only its own per-run cluster $name"
else
  bad "a failure after create (default name): exit $rc, created '$name': $(grep '^kind \(create\|delete\)' "$CALLS" | tr '\n' ';')"
fi
first=$name
reset; run FAIL_LOAD=1
if [ -n "$(created)" ] && [ "$(created)" != "$first" ]; then ok "two runs pick different default names"
else bad "two runs picked the same default name '$first'"; fi
reset; run FAIL_LOAD=1 CLUSTER=fresh-one
if [ "$rc" = 2 ] && [ "$(deletes)" = 1 ] && grep -qx "kind delete cluster --name fresh-one" "$CALLS"; then
  ok "a failure after create deletes the explicit fresh-one it created"
else bad "a failure after create (explicit name): exit $rc, $(deletes) delete calls"; fi

# 6. KEEP=1 leaves its own cluster up after a failure.
reset; run FAIL_LOAD=1 KEEP=1 CLUSTER=fresh-two
if [ "$rc" = 2 ] && [ "$(deletes)" = 0 ] && grep -qx fresh-two "$CLUSTERS"; then ok "KEEP=1 keeps its own cluster after a failure"
else bad "KEEP=1: exit $rc, $(deletes) delete calls"; fi

# 7. A TERM after its own create deletes that cluster once.
reset; run_term SLOW_LOAD=1 CLUSTER=fresh-three
if [ "$rc" = 143 ] && [ "$(deletes)" = 1 ] && grep -qx "kind delete cluster --name fresh-three" "$CALLS"; then
  ok "a TERM after create deletes only its own cluster"
else bad "a TERM after create: exit $rc, $(deletes) delete calls: $(grep '^kind delete' "$CALLS" | tr '\n' ';')"; fi

# The other clusters must survive every case above.
for c in platform pre-existing; do
  grep -qx "$c" "$CLUSTERS" || bad "$c was deleted"
done

if [ "$fail" != 0 ]; then echo "check-serving-release-cluster: FAILED"; exit 1; fi
echo "check-serving-release-cluster: all cases passed"
