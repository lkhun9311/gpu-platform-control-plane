#!/usr/bin/env bash
# shellcheck disable=SC2016 # the stub bodies are written literally; they expand when the stubs run
# Checks that hack/model-release/rehearse-kind.sh never deletes a kind cluster it did not create, with kind, make, docker,
# kubectl, kustomize and curl stubbed, so no cluster is needed:
#   1. an explicit CLUSTER that already exists is refused as a setup failure, and nothing is deleted;
#   2. a bad MODE, a build failure and a TERM before create make no delete call, while a same-name cluster exists;
#   3. a failure or a TERM after its own create deletes that cluster once, and only that one;
#   4. KEEP=1 leaves even its own cluster up;
#   5. the default name is per run, not the shared model-release.
# The script runs from a copy of hack/ whose bin/ holds the stubs, because the script puts $PWD/bin first on PATH.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

R=$TMP/repo
mkdir -p "$R/hack/model-release" "$R/bin" "$R/config"
cp "$REPO"/hack/model-release/*.sh "$REPO"/hack/model-release/*.py "$R/hack/model-release/"
# The script verifies the committed references before anything else, so it needs them and their files.
cp -r "$REPO/config/model-release" "$R/config/"

# The kind stub logs every call, keeps the cluster list in a file and each node's container ID in $NODES/<name>.
# create refuses a name already listed, as kind does; SLOW_LOAD=1 holds the first image load, FAIL_LOAD=1 fails it.
# RACE=1 has another run take the name while create provisions, so create fails, and without --retain it then
# deletes that other run's nodes by name, as kind v0.33.0's create does on a provisioning error.
# REPLACE_ON_LOAD=1 swaps the node for another container of the same name after create, and REPLACE_ON_CREATE=1
# does so the moment create returns.
# Each node file holds the container ID and the host path of its mount, which create takes from the config's
# hostPath; create writes its kubeconfig entry to --kubeconfig, or else to $KUBECONFIG, as kind does.
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "kind $*" >>"$CALLS"' \
  'name=; prev=; for a in "$@"; do [ "$prev" = --name ] && name=$a; prev=$a; done' \
  'drop() { grep -vx -- "$name" "$CLUSTERS" >"$CLUSTERS.new" || true; mv "$CLUSTERS.new" "$CLUSTERS"; rm -f "$NODES/$name"; }' \
  'case "$1 $2" in' \
  '  "get clusters") cat "$CLUSTERS" ;;' \
  '  "create cluster") grep -qx -- "$name" "$CLUSTERS" && { echo "node(s) already exist for $name" >&2; exit 1; }' \
  '    if [ "${RACE:-0}" = 1 ]; then echo "$name" >>"$CLUSTERS"; echo other-run >"$NODES/$name"; case " $* " in *" --retain "*) ;; *) drop ;; esac; exit 1; fi' \
  '    cfg=; prev=; for a in "$@"; do [ "$prev" = --config ] && cfg=$a; prev=$a; done' \
  '    kc=$KUBECONFIG; prev=; for a in "$@"; do [ "$prev" = --kubeconfig ] && kc=$a; prev=$a; done' \
  '    mount=$(sed -n "s/.*hostPath: *\([^,}]*\).*/\1/p" "$cfg" | head -1)' \
  '    echo "$name" >>"$CLUSTERS"; echo "own-$RANDOM $mount" >"$NODES/$name"; echo "context kind-$name" >>"$kc"' \
  '    [ "${REPLACE_ON_CREATE:-0}" = 1 ] && echo "replaced /elsewhere" >"$NODES/$name"' \
  '    [ "${FAIL_AFTER_NODE:-0}" = 1 ] && { echo "kubeadm init failed" >&2; exit 1; }' \
  '    if [ "${SLOW_CREATE:-0}" = 1 ]; then touch "$MARK"; sleep 3; fi' \
  '    ;;' \
  '  "delete cluster") drop ;;' \
  '  "load docker-image") if [ "${SLOW_LOAD:-0}" = 1 ]; then touch "$MARK"; sleep 3; fi' \
  '    [ "${REPLACE_ON_LOAD:-0}" = 1 ] && echo "replaced /elsewhere" >"$NODES/$name"' \
  '    [ "${FAIL_LOAD:-0}" = 1 ] && exit 1 ;;' \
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
# The docker stub answers a node's container ID from $NODES, as docker inspect would, and rm removes the node that
# holds the given ID, and with it that cluster.
printf '%s\n' '#!/usr/bin/env bash' 'echo "docker $*" >>"$CALLS"' \
  'if [ "$1" = inspect ]; then n=${!#}; f="$NODES/${n%-control-plane}"; [ -f "$f" ] || exit 1; cat "$f"; fi' \
  'if [ "$1" = rm ]; then id=${!#}; for f in "$NODES"/*; do' \
  '  [ "$(cut -d" " -f1 "$f")" = "$id" ] || continue; c=$(basename "$f"); rm -f "$f"' \
  '  grep -vx -- "$c" "$CLUSTERS" >"$CLUSTERS.new" || true; mv "$CLUSTERS.new" "$CLUSTERS"; exit 0; done; exit 1; fi' \
  'exit 0' >"$R/bin/docker"
for t in kustomize curl; do
  printf '%s\n' '#!/usr/bin/env bash' "echo \"$t \$*\" >>\"\$CALLS\"" 'exit 0' >"$R/bin/$t"
done
chmod +x "$R"/bin/*
# The stubs are first on PATH from the start too, because the script resolves kind before it prepends bin/.
# KUBECONFIG is the caller's shared file, which a run must neither write to nor prune.
export PATH=$R/bin:$PATH CALLS=$TMP/calls CLUSTERS=$TMP/clusters MARK=$TMP/mark NODES=$TMP/nodes KUBECONFIG=$TMP/shared-kubeconfig

# reset lists the clusters that exist before a run: a shared model-release and someone else's platform.
reset() {
  : >"$CALLS"; rm -f "$MARK"; rm -rf "$NODES"; mkdir -p "$NODES"
  printf '%s\n' model-release platform pre-existing >"$CLUSTERS"
  for c in model-release platform pre-existing; do echo "theirs-$c /theirs" >"$NODES/$c"; done
  echo "context kind-platform" >"$KUBECONFIG"
}
# deletes counts every call that can remove a cluster: kind delete by name, or docker rm of a node.
deletes() { grep -c '^kind delete\|^docker rm' "$CALLS" || true; }
gone() { ! grep -qx -- "$1" "$CLUSTERS"; }
created() { sed -n 's/^kind create cluster .*--name \([^ ]*\).*/\1/p' "$CALLS"; }
# run starts the copied script with the given environment and records its exit status in rc.
run() { rc=0; env OUT="$TMP/out" WAIT_S=1 "$@" bash "$R/hack/model-release/rehearse-kind.sh" >/dev/null 2>&1 || rc=$?; }
# run_term starts the script, sends it TERM once a stub has written the marker, and records its exit status in rc.
run_term() {
  local pid i
  env OUT="$TMP/out" WAIT_S=1 "$@" bash "$R/hack/model-release/rehearse-kind.sh" >/dev/null 2>&1 &
  pid=$!
  for i in $(seq 1 100); do [ -e "$MARK" ] && break; sleep 0.1; done
  [ -e "$MARK" ] || bad "the stub never wrote its marker, so the TERM case did not run"
  kill -TERM "$pid" 2>/dev/null || bad "the script had already exited before the TERM"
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

# 3. A build failure, while model-release exists.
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
if [ "$rc" = 2 ] && [ -n "$name" ] && [ "$name" != model-release ] && [ "$(deletes)" = 1 ] \
  && gone "$name" && grep -qx model-release "$CLUSTERS"; then
  ok "a failure after create deletes only its own per-run cluster $name"
else
  bad "a failure after create (default name): exit $rc, created '$name': $(grep '^kind \(create\|delete\)' "$CALLS" | tr '\n' ';')"
fi
first=$name
reset; run FAIL_LOAD=1
if [ -n "$(created)" ] && [ "$(created)" != "$first" ]; then ok "two runs pick different default names"
else bad "two runs picked the same default name '$first'"; fi
reset; run FAIL_LOAD=1 CLUSTER=fresh-one
if [ "$rc" = 2 ] && [ "$(deletes)" = 1 ] && gone fresh-one; then
  ok "a failure after create deletes the explicit fresh-one it created"
else bad "a failure after create (explicit name): exit $rc, $(deletes) delete calls"; fi

# 6. KEEP=1 leaves its own cluster up after a failure.
reset; run FAIL_LOAD=1 KEEP=1 CLUSTER=fresh-two
if [ "$rc" = 2 ] && [ "$(deletes)" = 0 ] && grep -qx fresh-two "$CLUSTERS"; then ok "KEEP=1 keeps its own cluster after a failure"
else bad "KEEP=1: exit $rc, $(deletes) delete calls"; fi

# 7. A TERM after its own create deletes that cluster once.
reset; run_term SLOW_LOAD=1 CLUSTER=fresh-three
if [ "$rc" = 143 ] && [ "$(deletes)" = 1 ] && gone fresh-three; then
  ok "a TERM after create deletes only its own cluster"
else bad "a TERM after create: exit $rc, $(deletes) delete calls: $(grep '^kind delete' "$CALLS" | tr '\n' ';')"; fi

# 8. Another run takes the name while create provisions: its cluster survives the failed create.
reset; run RACE=1 CLUSTER=racy
if [ "$rc" = 2 ] && grep -qx racy "$CLUSTERS" && [ "$(deletes)" = 0 ]; then ok "a create that loses a name race leaves the other run's cluster"
else bad "a create that lost a name race: exit $rc, racy listed: $(grep -cx racy "$CLUSTERS"), $(deletes) delete calls"; fi

# 9. The node was swapped for another container of the same name: teardown does not delete it by name.
reset; run FAIL_LOAD=1 REPLACE_ON_LOAD=1 CLUSTER=swapped
if [ "$rc" = 2 ] && ! grep -q '^kind delete' "$CALLS" && grep -qx swapped "$CLUSTERS" \
  && [ "$(cat "$NODES/swapped" 2>/dev/null)" = "replaced /elsewhere" ]; then ok "a node replaced under the same name is not deleted"
else bad "a replaced node: exit $rc, $(deletes) delete calls"; fi

# 10. A teardown deletes by the recorded container ID, never by name, so a node swapped in after the check is spared.
reset; run FAIL_LOAD=1 CLUSTER=by-id
if [ "$rc" = 2 ] && ! grep -q '^kind delete' "$CALLS" && grep -q '^docker rm .*own-' "$CALLS" && gone by-id; then
  ok "teardown removes its own node by container ID"
else bad "teardown by ID: exit $rc: $(grep '^kind delete\|^docker rm' "$CALLS" | tr '\n' ';')"; fi

# 12. A node swapped in the moment create returns is not adopted, so it is not deleted.
reset; run FAIL_LOAD=1 REPLACE_ON_CREATE=1 CLUSTER=swapped-early
if [ "$rc" = 2 ] && [ "$(deletes)" = 0 ] && grep -qx swapped-early "$CLUSTERS"; then ok "a node swapped right after create is not adopted"
else bad "a node swapped right after create: exit $rc, $(deletes) delete calls"; fi

# 13. A run keeps its kubeconfig entries out of the caller's file, so it never writes or prunes entries there.
reset; run FAIL_LOAD=1 CLUSTER=own-kubeconfig
if [ "$rc" = 2 ] && [ "$(cat "$KUBECONFIG")" = "context kind-platform" ] && ! grep -q '^kubectl config delete' "$CALLS"; then
  ok "the shared kubeconfig is left as it was"
else bad "the shared kubeconfig: exit $rc, now: $(tr '\n' ';' <"$KUBECONFIG"), $(grep -c '^kubectl config delete' "$CALLS") deletes"; fi

# 14. A create that fails after its node started, as when kubeadm init fails, still removes that node by its mark.
reset; run FAIL_AFTER_NODE=1 CLUSTER=half-made
if [ "$rc" = 2 ] && grep -q '^kind create cluster --name half-made' "$CALLS" && gone half-made \
  && [ "$(grep -c '^docker rm .*own-' "$CALLS")" = 1 ] && ! grep -q '^kind delete' "$CALLS"; then
  ok "a half-made node of this run is removed by its ID"
else bad "a half-made node: exit $rc, still listed: $(grep -cx half-made "$CLUSTERS")"; fi

# 16. A TERM while create runs, after its node started, removes that node by its mark.
reset; run_term SLOW_CREATE=1 CLUSTER=term-in-create
if [ "$rc" = 143 ] && gone term-in-create && [ "$(grep -c '^docker rm .*own-' "$CALLS")" = 1 ]; then
  ok "a TERM during create removes the node this run made"
else bad "a TERM during create: exit $rc, still listed: $(grep -cx term-in-create "$CLUSTERS")"; fi

# 15. A refused run leaves the kubeconfig an earlier KEEP=1 run wrote into the same OUT.
reset; mkdir -p "$TMP/out"; echo "context kind-pre-existing" >"$TMP/out/kubeconfig"
run CLUSTER=pre-existing
if [ "$rc" = 2 ] && [ "$(cat "$TMP/out/kubeconfig" 2>/dev/null)" = "context kind-pre-existing" ]; then
  ok "a refused run keeps an earlier run's kubeconfig"
else bad "a refused run removed or changed $TMP/out/kubeconfig"; fi

# 11. Settings the script cannot honour are setup failures before anything is built or created.
for setting in KIND_EXPERIMENTAL_PROVIDER=podman REQUESTS=oops CONCURRENCY=1e3 WAIT_S=-1; do
  reset; run "$setting" CLUSTER=fresh-four
  if [ "$rc" = 2 ] && ! grep -q '^kind create\|^make docker-build' "$CALLS"; then ok "$setting is refused before any build"
  else bad "$setting: exit $rc: $(grep '^kind create\|^make' "$CALLS" | tr '\n' ';')"; fi
done

# 17. A run that cannot make its private directory stops before kind, so it never adopts a shared mark.
reset; mkdir -p "$TMP/ro"; chmod 500 "$TMP/ro"; run TMPDIR="$TMP/ro" CLUSTER=no-tmp; chmod 700 "$TMP/ro"
if [ "$rc" = 2 ] && ! grep -q '^kind create\|^docker rm' "$CALLS"; then ok "a failed mktemp stops the run before kind"
else bad "a failed mktemp: exit $rc: $(grep '^kind create\|^docker rm' "$CALLS" | tr '\n' ';')"; fi

# The other clusters must survive every case above.
for c in platform pre-existing; do
  grep -qx "$c" "$CLUSTERS" || bad "$c was deleted"
done

if [ "$fail" != 0 ]; then echo "check-model-release-cluster: FAILED"; exit 1; fi
echo "check-model-release-cluster: all cases passed"
