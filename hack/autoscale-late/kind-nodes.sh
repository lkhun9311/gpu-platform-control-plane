#!/usr/bin/env bash
# Takes a GPU node of the rehearsal's own kind cluster away and brings it back, where eks-nodes.sh ends and launches an instance.
#
# Usage: CONTEXT=... KIND_MARK=... NODE_STATE=... kind-nodes.sh check | kept | down NODE | up
# KIND_MARK is the marker kind-owned wrote for the cluster, and a container it does not name is never touched.
set -euo pipefail
: "${CONTEXT:?}" "${KIND_MARK:?}" "${NODE_STATE:?}"
die() { echo "kind-nodes.sh: $*" >&2; exit 1; }
case ${1:-} in
check) [ -s "$KIND_MARK" ] || die "$KIND_MARK records no cluster" ;;
kept)
  while read -r id; do
    [ "$(docker inspect -f '{{.State.Running}}' "$id")" = true ] || die "the node $id is not running"
  done < <(sed -n 's/^node=//p' "$KIND_MARK")
  ;;
down)
  id=$(docker inspect -f '{{.Id}}' "${2:?a node}") || die "there is no container $2"
  grep -qx "node=$id" "$KIND_MARK" || die "$2 is not a node this rehearsal created"
  docker stop "$2" >/dev/null
  # Deleted as the cloud controller does once an instance is gone, so the node that comes back is a new one to the cluster.
  kubectl --context "$CONTEXT" --request-timeout=30s delete node "$2" >/dev/null || die "the node $2 was not removed"
  echo "$2" >"$NODE_STATE"
  ;;
up)
  [ -s "$NODE_STATE" ] || die "no node was taken away"
  docker start "$(cat "$NODE_STATE")" >/dev/null
  rm -f "$NODE_STATE"
  ;;
*) die "usage: kind-nodes.sh check | kept | down NODE | up" ;;
esac
