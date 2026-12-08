#!/usr/bin/env bash
# shellcheck disable=SC2016 # the stub bodies are written literally; they expand when the stubs run
# Checks hack/lib/kind-owned.sh with kind, docker and kubectl stubbed, so no cluster is touched:
#   1. a name that already exists is refused, and nothing is created or removed;
#   2. a cluster list kind cannot read is refused;
#   3. a failed create leaves its half-made nodes and the other clusters up;
#   4. a run deletes the cluster it created, by container ID, and drops its kubeconfig entries;
#   5. without a marker, with another run's marker, a different name, or nodes swapped since create, nothing is removed.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

mkdir -p "$TMP/bin"
# Each node is a file $NODES/<id> holding its cluster name, which is what docker's kind label would say.
# FAIL_CREATE=1 starts a node and then fails, as a kubeadm init error does; FAIL_LIST=1 fails get clusters.
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "kind $*" >>"$CALLS"' \
  'name=; prev=; for a in "$@"; do [ "$prev" = --name ] && name=$a; prev=$a; done' \
  'case "$1 $2" in' \
  '  "get clusters") [ "${FAIL_LIST:-0}" = 1 ] && { echo "cannot reach docker" >&2; exit 1; }' \
  '    if [ -z "$(ls -A "$NODES")" ]; then echo "No kind clusters found." >&2; else cat "$NODES"/* | sort -u; fi ;;' \
  '  "create cluster") grep -qx -- "$name" "$NODES"/* 2>/dev/null && { echo "node(s) already exist for $name" >&2; exit 1; }' \
  '    echo "$name" >"$NODES/id-$name-$RANDOM"' \
  '    [ "${FAIL_CREATE:-0}" = 1 ] && exit 1' \
  '    exit 0 ;;' \
  '  "delete cluster") grep -lx -- "$name" "$NODES"/* 2>/dev/null | xargs -r rm -f ;;' \
  'esac' \
  'exit 0' >"$TMP/bin/kind"
printf '%s\n' '#!/usr/bin/env bash' \
  'echo "docker $*" >>"$CALLS"' \
  'case "$1" in' \
  '  ps) want=${!#}; want=${want#label=io.x-k8s.kind.cluster=}' \
  '    for f in "$NODES"/*; do [ -f "$f" ] && [ "$(cat "$f")" = "$want" ] && basename "$f"; done; exit 0 ;;' \
  '  rm) id=${!#}; [ -f "$NODES/$id" ] || exit 1; rm -f "$NODES/$id" ;;' \
  '  inspect) n=${!#}; [ -f "$NODES/$n" ] || exit 1; echo "$n" ;;' \
  'esac' \
  'exit 0' >"$TMP/bin/docker"
# kubectl names $CURRENT as the current context, as a kubeconfig kind create just wrote would.
printf '%s\n' '#!/usr/bin/env bash' 'echo "kubectl $*" >>"$CALLS"' \
  'case " $* " in *" current-context "*) [[ " $* " == *" unset "* ]] || echo "${CURRENT:-}" ;; esac' 'exit 0' >"$TMP/bin/kubectl"
chmod +x "$TMP"/bin/*
export PATH=$TMP/bin:$PATH CALLS=$TMP/calls NODES=$TMP/nodes
MARK=$TMP/owner

# reset leaves someone else's platform cluster, with two nodes, and nothing of this run's.
reset() {
  : >"$CALLS"; rm -rf "$NODES" "$MARK"; mkdir -p "$NODES"
  echo platform >"$NODES/theirs-1"; echo platform >"$NODES/theirs-2"
}
removes() { grep -c '^docker rm\|^kind delete' "$CALLS" || true; }
nodes_of() { grep -lx -- "$1" "$NODES"/* 2>/dev/null | wc -l; }
# shellcheck source=hack/lib/kind-owned.sh
. "$REPO/hack/lib/kind-owned.sh"

# 1. A name that exists is refused before create, and the existing cluster keeps its nodes.
reset; rc=0; ko_create platform "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 3 ] && ! grep -q '^kind create' "$CALLS" && [ ! -e "$MARK" ] && [ "$(nodes_of platform)" = 2 ]; then
  ok "an existing name is refused with 3 and not created"
else bad "an existing name: rc $rc: $(tr '\n' ';' <"$CALLS")"; fi
rc=0; ko_delete platform "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 0 ] && [ "$(removes)" = 0 ] && [ "$(nodes_of platform)" = 2 ]; then ok "a refused create leaves nothing to delete"
else bad "delete after a refused create: rc $rc, $(removes) removals"; fi

# 2. A list kind cannot read is not "no cluster".
reset; rc=0; FAIL_LIST=1 ko_create fresh "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 2 ] && ! grep -q '^kind create' "$CALLS"; then ok "an unreadable cluster list is refused with 2"
else bad "an unreadable list: rc $rc"; fi

# 3. A failed create writes no marker and removes no node, its own half-made one included.
reset; rc=0; FAIL_CREATE=1 ko_create half "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 1 ] && [ ! -e "$MARK" ] && grep -q '^kind create cluster --name half --retain' "$CALLS" \
  && [ "$(removes)" = 0 ] && [ "$(nodes_of half)" = 1 ]; then ok "a failed create keeps --retain, writes no marker and removes nothing"
else bad "a failed create: rc $rc, marker $([ -e "$MARK" ] && echo yes || echo no): $(tr '\n' ';' <"$CALLS")"; fi

# 4. Its own cluster is removed by ID, with its kubeconfig entries, and platform survives.
reset; ko_create mine "$MARK" --kubeconfig "$TMP/kc" 2>/dev/null || bad "create mine failed"
rc=0; CURRENT=kind-mine ko_delete mine "$MARK" "$TMP/kc" 2>/dev/null || rc=$?
if [ "$rc" = 0 ] && [ "$(nodes_of mine)" = 0 ] && [ "$(nodes_of platform)" = 2 ] && ! grep -q '^kind delete' "$CALLS" \
  && grep -q '^docker rm -f -v id-mine-' "$CALLS" && grep -q "^kubectl config --kubeconfig $TMP/kc delete-context kind-mine" "$CALLS" \
  && grep -q "^kubectl config --kubeconfig $TMP/kc unset current-context" "$CALLS" \
  && [ ! -e "$MARK" ]; then ok "its own cluster is removed by container ID, with its kubeconfig context, current one included"
else bad "own delete: rc $rc: $(grep '^docker rm\|^kind delete\|^kubectl' "$CALLS" | tr '\n' ';')"; fi
# 4c When kind cannot list clusters after the removal, the kubeconfig entries stay, since a same-named cluster may hold them.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
FAIL_LIST=1 ko_delete mine "$MARK" 2>/dev/null || true
if [ "$(nodes_of mine)" = 0 ] && ! grep -q '^kubectl config' "$CALLS"; then ok "an unreadable list after removal keeps the kubeconfig"
else bad "an unreadable list after removal: $(grep '^kubectl' "$CALLS" | tr '\n' ';')"; fi
# 4b Another context the caller selected since stays selected.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
CURRENT=kind-platform ko_delete mine "$MARK" 2>/dev/null || bad "delete mine failed"
if ! grep -q 'unset current-context' "$CALLS"; then ok "a current context of another cluster is kept"
else bad "the current context of another cluster was unset"; fi

# 5 No marker: nothing removed, even though a cluster of that name exists.
reset; rc=0; ko_delete platform "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 0 ] && [ "$(removes)" = 0 ] && [ "$(nodes_of platform)" = 2 ]; then ok "no marker, no removal"
else bad "no marker: rc $rc, $(removes) removals"; fi

# 6 A marker an earlier run left in a reused directory names another run.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
rc=0; KO_RUN_ID=someone-else ko_delete mine "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 1 ] && [ "$(removes)" = 0 ] && [ "$(nodes_of mine)" = 1 ]; then ok "another run's marker is refused"
else bad "another run's marker: rc $rc, $(removes) removals"; fi

# 7 The marker is for another name.
rc=0; ko_delete platform "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 1 ] && [ "$(removes)" = 0 ] && [ "$(nodes_of platform)" = 2 ]; then ok "a marker for another name is refused"
else bad "a marker for another name: rc $rc, $(removes) removals"; fi

# 8 The cluster was deleted and someone else made one of the same name: its nodes are not the recorded ones.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
rm -f "$NODES"/id-mine-*; echo mine >"$NODES/someone-elses"
rc=0; ko_delete mine "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 1 ] && [ "$(removes)" = 0 ] && [ -e "$NODES/someone-elses" ]; then ok "a same-name cluster made since is refused"
else bad "a replaced cluster: rc $rc, $(removes) removals"; fi

# 9 A node was added under the name since create: the set differs, so nothing is removed.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
echo mine >"$NODES/added-later"
rc=0; ko_delete mine "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 1 ] && [ "$(removes)" = 0 ] && [ "$(nodes_of mine)" = 2 ]; then ok "a node added since create is refused"
else bad "an added node: rc $rc, $(removes) removals"; fi

# 10 A caller under set -e creates a free name, rather than exiting on the check that finds it free.
# A separate bash, because a subshell tested with || runs with set -e switched off and would hide the exit.
reset; rc=0
bash -c 'set -e; . "$1"; ko_create fresh "$2" 2>/dev/null; echo created >"$3"' _ "$REPO/hack/lib/kind-owned.sh" "$MARK" "$TMP/after" || rc=$?
if [ "$rc" = 0 ] && [ -e "$TMP/after" ] && [ "$(nodes_of fresh)" = 1 ]; then ok "ko_create works under set -e"
else bad "ko_create under set -e: rc $rc, after $([ -e "$TMP/after" ] && echo reached || echo not reached)"; fi
rm -f "$TMP/after"

# 11 A node this run removed already leaves the rest to ko_delete.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
echo mine >"$NODES/id-mine-worker"; printf 'node=id-mine-worker\n' >>"$MARK"
rm -f "$NODES/id-mine-worker"
rc=0; ko_delete mine "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 0 ] && [ "$(nodes_of mine)" = 0 ] && [ "$(nodes_of platform)" = 2 ]; then ok "a node already removed leaves the rest to delete"
else bad "a partly removed cluster: rc $rc, $(nodes_of mine) nodes of mine left"; fi

# 12 ko_rm_node removes a recorded node and refuses one it did not record.
reset; ko_create mine "$MARK" 2>/dev/null || bad "create mine failed"
own=$(basename "$(grep -lx mine "$NODES"/*)")
rc=0; ko_rm_node mine "$MARK" theirs-1 2>/dev/null || rc=$?
rc2=0; ko_rm_node mine "$MARK" "$own" 2>/dev/null || rc2=$?
if [ "$rc" = 1 ] && [ -e "$NODES/theirs-1" ] && [ "$rc2" = 0 ] && [ ! -e "$NODES/$own" ]; then ok "ko_rm_node removes only a recorded node"
else bad "ko_rm_node: foreign rc $rc, own rc $rc2"; fi

# Another kind provider is refused before anything is listed or created, because ownership is recorded through docker.
reset; rc=0; KIND_EXPERIMENTAL_PROVIDER=podman ko_create mine "$MARK" 2>/dev/null || rc=$?
if [ "$rc" = 2 ] && [ "$(grep -c '^kind create' "$CALLS" || true)" = 0 ]; then ok "a non-docker provider is refused"
else bad "KIND_EXPERIMENTAL_PROVIDER=podman: rc $rc, calls: $(tr '\n' ';' <"$CALLS")"; fi

# A name is matched as written: dev.1 is free while only dev-1 exists, though a regex dot would match the dash.
reset; echo dev-1 >"$NODES/theirs-3"; rc=0; ko_listed dev.1 || rc=$?
if [ "$rc" = 1 ]; then ok "a dotted name is matched literally"; else bad "ko_listed dev.1 with only dev-1 listed returned $rc, want 1"; fi

if [ "$fail" != 0 ]; then echo "check-kind-owned: FAILED"; exit 1; fi
echo "check-kind-owned: all cases passed"
