# shellcheck shell=bash
# Creates and deletes a kind cluster only when this run made it, so a script never removes a cluster someone else
# made under the same name (issue #702).
#
# ko_create refuses a name that is already taken, creates with --retain, and only then writes an ownership marker:
# the run ID, the name and the container ID of every node.
# ko_delete removes nodes only when the marker holds this run's ID and this name, and the nodes kind labels with that
# name are still exactly the recorded ones; it removes them by container ID, never by name.
# Every refusal says why on stderr.
#
# Like hack/lib/restart-kind-driver.sh it never calls `set`, never `cd`s and installs no traps: those belong to the caller.
# A caller sources it, calls ko_create in place of `kind create cluster`, and ko_delete in its cleanup.

# KO_RUN_ID tells this run's marker from an earlier run's left in a reused directory.
KO_RUN_ID=${KO_RUN_ID:-$(date -u +%Y%m%dT%H%M%SZ)-$$-$RANDOM}
# KO_MARK is where a caller with one cluster keeps its marker; the run ID in the path keeps runs apart.
KO_MARK=${KO_MARK:-${TMPDIR:-/tmp}/kind-owned-$KO_RUN_ID}
# KO_EKS_NODE_IMAGE is the node a rehearsal of an EKS cell passes to ko_create as --image.
# It has the minor of infra/aws/cluster's cluster_version, because a pass on kind's own default minor says nothing about
# the one the paid run uses; hack/test/check-eks-rehearsal-node.sh holds the two together.
# shellcheck disable=SC2034 # read by the scripts that source this file
KO_EKS_NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0

# ko_listed NAME: 0 when kind lists NAME, 1 when it lists clusters and not NAME, 2 when the list cannot be read.
ko_listed() {
  local listed
  listed=$(kind get clusters 2>&1) || {
    echo "kind-owned: could not list the kind clusters: ${listed:0:200}" >&2
    return 2
  }
  # kind prints this when there are none; it is an answer, not a cluster's name.
  listed=$(grep -v '^No kind clusters found\.$' <<<"$listed")
  # Fixed-string, so a dot in a name matches only a dot.
  grep -qxF -- "$1" <<<"$listed"
}

# ko_nodes NAME: the full container IDs of the nodes kind labels with NAME, sorted, one per line.
ko_nodes() {
  docker ps -a --no-trunc -q --filter "label=io.x-k8s.kind.cluster=$1" | sort
}

# ko_create NAME MARK [kind create args...]: 0 when this run created NAME and recorded it in MARK.
# It returns 3 when NAME already exists, 2 when the clusters cannot be listed, and 1 when create failed.
# A failed create leaves its nodes up, because kind's own cleanup deletes by name and a racing run may own that name.
ko_create() {
  local name=$1 mark=$2 rc=0
  shift 2
  # Nodes are recorded and removed through docker, so a cluster kind puts under another provider is refused: its
  # nodes would be looked up among docker's, where a same-named cluster could be someone else's.
  case ${KIND_EXPERIMENTAL_PROVIDER:-docker} in
    docker) ;;
    *) echo "kind-owned: refusing: KIND_EXPERIMENTAL_PROVIDER=$KIND_EXPERIMENTAL_PROVIDER, and ownership is recorded through docker" >&2
      return 2 ;;
  esac
  # Caught rather than tested, so a caller under set -e does not exit on the 1 that means the name is free.
  ko_listed "$name" || rc=$?
  case $rc in
    0) echo "kind-owned: refusing: a kind cluster named $name already exists and this run did not create it" >&2; return 3 ;;
    2) return 2 ;;
  esac
  rm -f -- "$mark"
  kind create cluster --name "$name" --retain "$@" || {
    echo "kind-owned: kind create $name failed; any node it left is not removed by name: $(ko_nodes "$name" | tr '\n' ' ')" >&2
    return 1
  }
  ko_record "$name" "$mark"
}

# ko_record NAME MARK: records the nodes now labelled NAME as this run's.
# Only a caller that saw NAME absent and then had NAME created by a command it ran itself may call it, as when the
# create happens inside a script this run executes rather than through ko_create.
ko_record() {
  local name=$1 mark=$2 ids
  local -a idlist
  if ! ids=$(ko_nodes "$name") || [ -z "$ids" ]; then
    echo "kind-owned: docker lists no node labelled $name, so there is nothing to record" >&2
    return 1
  fi
  mapfile -t idlist <<<"$ids"
  if ! { printf 'run=%s\nname=%s\n' "$KO_RUN_ID" "$name"; printf 'node=%s\n' "${idlist[@]}"; } >"$mark"; then
    echo "kind-owned: could not write the ownership marker $mark" >&2
    return 1
  fi
}

# ko_delete NAME MARK [KUBECONFIG]: removes the nodes this run created for NAME, by container ID.
# It returns 0 when there is nothing of this run's to remove, and 1 when it refused or the removal failed.
# Its kubeconfig entries go too, from KUBECONFIG when given, once kind no longer lists NAME.
ko_delete() {
  local name=$1 mark=$2 kcfg=${3:-} run mname want now id what
  [ -f "$mark" ] || {
    echo "kind-owned: not deleting $name: no ownership marker $mark, so this run did not create it" >&2
    return 0
  }
  run=$(sed -n 's/^run=//p' "$mark")
  mname=$(sed -n 's/^name=//p' "$mark")
  want=$(sed -n 's/^node=//p' "$mark" | sort)
  if [ "$run" != "$KO_RUN_ID" ] || [ "$mname" != "$name" ] || [ -z "$want" ]; then
    echo "kind-owned: refusing to delete $name: marker $mark holds run '$run' and name '$mname', this run is '$KO_RUN_ID'" >&2
    return 1
  fi
  now=$(ko_nodes "$name") || {
    echo "kind-owned: refusing to delete $name: docker could not list its nodes" >&2
    return 1
  }
  # A node this run created may already be gone, as when a caller removed its workers first.
  # A node it did not create, under this name, means the name is someone else's now.
  if [ -n "$(comm -23 <(printf '%s\n' "$now" | sed '/^$/d') <(printf '%s\n' "$want"))" ]; then
    echo "kind-owned: refusing to delete $name: its nodes are now [$(tr '\n' ' ' <<<"$now")], this run created [$(tr '\n' ' ' <<<"$want")]" >&2
    return 1
  fi
  for id in $now; do
    docker rm -f -v "$id" >&2 || {
      echo "kind-owned: could not remove node $id of $name" >&2
      return 1
    }
  done
  rm -f -- "$mark"
  # kind delete would also drop the kubeconfig entries; a same-name cluster made since keeps its entries.
  # Only a list that shows the name gone allows it; an unreadable list could be hiding a same-named cluster.
  local listed=0
  ko_listed "$name" || listed=$?
  [ "$listed" = 1 ] || return 0
  # kind create made this context current, and a current-context naming a deleted context breaks every kubectl call.
  # Another context the caller selected since is left selected.
  if [ "$(kubectl config ${kcfg:+--kubeconfig "$kcfg"} current-context 2>/dev/null)" = "kind-$name" ]; then
    kubectl config ${kcfg:+--kubeconfig "$kcfg"} unset current-context >/dev/null 2>&1 || true
  fi
  for what in context cluster user; do
    kubectl config ${kcfg:+--kubeconfig "$kcfg"} "delete-$what" "kind-$name" >/dev/null 2>&1 || true
  done
  return 0
}

# ko_rm_node NAME MARK CONTAINER: removes one node of NAME by its container ID, only when MARK records that ID.
# It is for a caller that takes nodes down one at a time before ko_delete removes the rest.
ko_rm_node() {
  local name=$1 mark=$2 container=$3 id
  if [ ! -f "$mark" ] || [ "$(sed -n 's/^run=//p' "$mark")" != "$KO_RUN_ID" ] || [ "$(sed -n 's/^name=//p' "$mark")" != "$name" ]; then
    echo "kind-owned: not removing $container: no marker of this run for $name in $mark" >&2
    return 1
  fi
  id=$(docker inspect -f '{{.Id}}' "$container") || return 1
  if ! grep -qx "node=$id" "$mark"; then
    echo "kind-owned: refusing to remove $container: its container $id is not one this run created for $name" >&2
    return 1
  fi
  docker rm -f -v "$id" >&2
}
