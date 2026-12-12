#!/usr/bin/env bash
# Runs the model release pipeline end to end on CPU stub engines in a throwaway kind cluster: a canary beside the
# stable InferenceDeployment, a RoundRobin split through the gateway, the gate on the gateway's own records, then
# promote or roll back, each with a guard load that the stable backend must answer without a failure.
#
# The design, the gate rule and what this does not claim: docs/superpowers/specs/2026-12-11-model-release-pipeline-design.md.
# The cluster setup and the ownership rules are hack/serving-release.sh's, copied.
#
#   MODE=rehearse (default)   promotes r2 over the committed stable (r1), then rolls back r3 (TTFT 2.5 s) over r2;
#                             green only when the verdicts are promote then rollback and every check below holds.
#   MODE=release CANDIDATE=ref  one candidate reference against the committed stable; green only on a promotion.
#   OUT=dir                   the run directory; KEEP=1 leaves the cluster up.
#   CLUSTER=name              the kind cluster to create; it must not exist yet, and the default is new per run.
#   REQUESTS, CONCURRENCY     the window's traffic (default 240 at 4); RoundRobin gives each arm half.
#   SYNC=apply (default)      every serving change is a kubectl apply or delete, the stand-in for an Argo CD sync.
#   SYNC=argocd               every serving change is a git commit that Argo CD syncs: a local git server and registry
#                             on the kind network, Argo CD at the chart version infra/aws/argo-bootstrap pins, and the
#                             repository's own gateway Application with only its repoURL changed.
#                             The pin commit is ci.yml's (kustomize edit set image of both digests, one commit); the
#                             canary is a commit; a promotion is a commit of the stable and then one removing the canary;
#                             a roll-back is git revert of the canary commit.
#                             It needs helm and about 2 GiB more than SYNC=apply.
#
# Exit 0 is a pass, 1 a release or a check that failed, 2 a setup failure.
# Only a cluster this run created is ever deleted.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

MODE=${MODE:-rehearse}
# A per-run name, so a run never lands on, or tears down, a cluster someone else made under a shared name.
CLUSTER=${CLUSTER:-model-release-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
SERVING_NS=serving
BASE=stub-chat
TENANT=tenant-a
KEY=key-a
TAG=model-release
STUB_IMG=benchharness:$TAG
# Apart from serving-release.sh's 31090 and gateway-replica-limit.sh's 31080, so the runs can coexist.
GW_PORT=31096
METRICS_PORT=31097
GW=http://127.0.0.1:$GW_PORT
URL=$GW/v1/chat/completions
METRICS_URL=http://127.0.0.1:$METRICS_PORT/metrics
WAIT_S=${WAIT_S:-180}
REQUESTS=${REQUESTS:-240}
CONCURRENCY=${CONCURRENCY:-4}
# The guard runs for the whole action and stops when it ends; this only bounds a stuck action.
GUARD_MAX_S=${GUARD_MAX_S:-600}
SRC=hack/model-release
REL=(python3 -I "$SRC/release.py")
SYNC=${SYNC:-apply}
# CELL=1 (with SYNC=argocd): instead of the scenarios, runs hack/model-release/eks-cohost-cell.sh on the stub, as its rehearsal.
CELL=${CELL:-0}
# SYNC=argocd: images and the git server, each pinned by digest as the revert drill pins them.
REG_IMAGE=registry:3@sha256:66d78699d82f4e3d727920a71d4eea2fca96629a9179a92e3e5374c93283fdf5
# The git server runs the Argo CD image, because it ships git-daemon.
GIT_IMAGE=quay.io/argoproj/argocd:v2.13.0@sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909
ARGO_CHART_REPO=https://argoproj.github.io/argo-helm
ARGO_VARS=infra/aws/argo-bootstrap/variables.tf
REG_PORT=${REG_PORT:-5056}
GW_APP=gpu-platform-gateway
SERVING_APP=model-release-serving
SYNC_TIMEOUT_S=${SYNC_TIMEOUT_S:-300}
STABLE_MANIFEST=config/model-release/serving/stable.yaml
OUT=${OUT:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/model-release-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
# Everything private to the run, the ownership mark included, lives here, so a run without it must not go on.
# It is made absolute, because kind records the mount by its absolute path and a relative TMPDIR would hide it.
WORK=$(mktemp -d) && WORK=$(realpath "$WORK") && [ -d "$WORK" ] \
  || { echo "model-release: cannot make a private directory" >&2; exit 2; }
mkdir -p "$OUT"

log()  { echo -e "$*" | tee -a "$LOG"; }
run()  { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k()    { kubectl --context "$KCTX" "$@"; }
# OWN_CLUSTER turns 1 only once kind create has succeeded for a name that did not exist before this run and the
# control-plane container's ID is recorded in NODE_ID.
# CREATING marks the window in which create ran but its result is not known, as when a signal lands during it.
OWN_CLUSTER=0
CREATING=0
NODE_ID=
# The node mounts this run's own empty directory, so one docker inspect can tell this run's container from a
# same-named one that replaced it, even the moment create returns.
OWNER_DIR=$WORK/owner
mkdir -p "$OWNER_DIR"
# node_id prints the control-plane container's ID only when that container mounts OWNER_DIR.
node_id() {
  local id srcs
  read -r id srcs < <(docker inspect -f '{{.Id}}{{range .Mounts}} {{.Source}}{{end}}' "$CLUSTER-control-plane" 2>>"$LOG") || return 1
  [ -n "$id" ] && [[ " $srcs " == *" $OWNER_DIR "* ]] || return 1
  echo "$id"
}
# The run keeps its own kubeconfig, so it never writes to or prunes entries in the caller's.
# The file is new to this run, so the teardown that removes it can never remove an earlier run's.
KUBECONFIG=$(mktemp "$OUT/kubeconfig.XXXXXX") || { echo "cannot make a kubeconfig in $OUT" >&2; exit 2; }
export KUBECONFIG
# teardown is the one cleanup path, run by the EXIT trap after a normal end, a die and a signal alike.
teardown() {
  # A guard still running would keep sending to a cluster that is about to go.
  [ -n "${GUARD_PID:-}" ] && kill "$GUARD_PID" 2>/dev/null
  # The registry and git containers carry this run's own label, so only they are removed.
  if [ "${KEEP:-0}" != 1 ] && [ -n "${RUN_LABEL:-}" ]; then
    docker ps -aq --filter "label=$RUN_LABEL" 2>>"$LOG" | xargs -r docker rm -f -v >>"$LOG" 2>&1
  fi
  rm -rf "$WORK"
  [ "${KEEP:-0}" = 1 ] || rm -f "$KUBECONFIG"
  if [ "$OWN_CLUSTER" = 1 ]; then
    if [ "${KEEP:-0}" = 1 ]; then
      echo "teardown: KEEP=1, cluster $CLUSTER left up; its kubeconfig is $KUBECONFIG" >>"$LOG"
    else
      # kind delete looks the nodes up by name again, so this removes the one container this run created, by its ID.
      # The cluster has that single node, and a container of the same name made since is left alone.
      docker rm -f -v "$NODE_ID" >>"$LOG" 2>&1 || echo "teardown: could not remove node $NODE_ID of $CLUSTER" | tee -a "$LOG" >&2
    fi
    OWN_CLUSTER=0
  elif [ "$CREATING" = 1 ] && NODE_ID=$(node_id); then
    # Create was interrupted after this run's marked node started, so that node is this run's to remove.
    if [ "${KEEP:-0}" = 1 ]; then
      echo "teardown: KEEP=1, half-made node $NODE_ID of $CLUSTER left up" >>"$LOG"
    else
      docker rm -f -v "$NODE_ID" >>"$LOG" 2>&1 || echo "teardown: could not remove node $NODE_ID of $CLUSTER" | tee -a "$LOG" >&2
    fi
  elif [ "$CREATING" = 1 ]; then
    # Whether create finished is unknown, so the name alone is not enough to delete it.
    echo "teardown: kind create for $CLUSTER was interrupted; its node is this run's only if it mounts $OWNER_DIR (docker inspect $CLUSTER-control-plane)" | tee -a "$LOG" >&2
  fi
}
# A setup failure exits 2, apart from a release's 1, so a broken cluster is never read as a rolled-back candidate.
die() {
  log "SETUP FAILED at: $*"
  jq -n --arg mode "$MODE" --arg step "$*" '{mode: $mode, result: "setup-failed", step: $step}' >"$OUT/summary.json"
  tail -20 "$LOG" >&2
  exit 2
}
trap teardown EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# A setting the script cannot honour is refused before anything is built, rather than failing halfway.
for setting in WAIT_S REQUESTS CONCURRENCY GUARD_MAX_S; do
  [[ ${!setting} =~ ^[1-9][0-9]*$ ]] || die "$setting must be a positive whole number, got '${!setting}'"
done
case "$SYNC" in
  apply) ;;
  argocd)
    ARGO_CHART=$(awk '/variable "argocd_chart_version"/ { f = 1 } f && /default[[:space:]]*=/ { gsub(/.*=[[:space:]]*"|".*/, ""); print; exit }' "$ARGO_VARS" 2>/dev/null)
    [[ $ARGO_CHART =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "could not read argocd_chart_version's default from $ARGO_VARS (got '$ARGO_CHART')"
    [[ $SYNC_TIMEOUT_S =~ ^[1-9][0-9]*$ ]] || die "SYNC_TIMEOUT_S must be a positive whole number"
    # Per invocation, not per cluster, so a run refused on a kept cluster of the same name removes only its own.
    RUN_LABEL=model-release-run=$CLUSTER-$$-$(date +%s%N) ;;
  *) die "SYNC=$SYNC is neither apply nor argocd" ;;
esac
# Ownership is checked with docker inspect and docker rm, so kind must put its nodes on docker too.
[ "${KIND_EXPERIMENTAL_PROVIDER:-docker}" = docker ] || die "KIND_EXPERIMENTAL_PROVIDER=$KIND_EXPERIMENTAL_PROVIDER; this script supports docker only"

# The committed stable manifest names the reference it was rendered from, so the release starts from what Argo
# would have synced.
COMMITTED_REF=$(sed -n 's|^ *"model-release.platform.lkhun9311.github.io/ref": "\(.*\)"$|\1|p' "$STABLE_MANIFEST")
[ -n "$COMMITTED_REF" ] && [ -f "$COMMITTED_REF" ] || die "$STABLE_MANIFEST names no reference file"
case "$MODE" in
  rehearse) SCENARIOS=("promote|$COMMITTED_REF|config/model-release/models/stub-chat/r2.json|promote"
                       "rollback|config/model-release/models/stub-chat/r2.json|config/model-release/models/stub-chat/r3.json|rollback") ;;
  release)
    [ -n "${CANDIDATE:-}" ] && [ -f "$CANDIDATE" ] || die "MODE=release needs CANDIDATE set to a model reference, got '${CANDIDATE:-}'"
    # The run writes under OUT, so a candidate there could be overwritten mid-run; every step reads a private copy.
    case "$(realpath "$CANDIDATE")" in "$(realpath "$OUT")"/*) echo "model-release: CANDIDATE must not be inside OUT ($OUT)" >&2; exit 2 ;; esac
    SCENARIOS=("release|$COMMITTED_REF|$CANDIDATE|promote") ;;
  *) die "MODE=$MODE is neither rehearse nor release" ;;
esac
# Every reference is copied once, here, and only the copy is read from now on: verified, rendered, recorded.
# The build takes minutes, so a file in the working tree could change between the check and the use; the copy
# cannot, and the record names the repository path it came from and the copy's sha256.
# The files a reference lists are copied with it, under $OUT/refs/artifacts, and the copy is what is verified again
# at each decision.
# A reference that does not match its files is refused before a cluster exists, so nothing unverified is served.
mkdir -p "$OUT/refs/artifacts"
ARTIFACTS="$OUT/refs/artifacts"
FROZEN=()
for s in "${SCENARIOS[@]}"; do
  IFS='|' read -r name sref cref expect <<<"$s"
  cp "$sref" "$OUT/refs/$name-stable.json" && cp "$cref" "$OUT/refs/$name-candidate.json" || die "snapshot $sref $cref"
  run "${REL[@]}" snapshot-artifacts --to "$ARTIFACTS" "$OUT/refs/$name-stable.json" "$OUT/refs/$name-candidate.json" \
    || die "snapshot-artifacts $sref $cref (snapshots in $OUT/refs)"
  FROZEN+=("$name|$OUT/refs/$name-stable.json|$OUT/refs/$name-candidate.json|$expect|$sref|$cref")
done
SCENARIOS=("${FROZEN[@]}")
cp "$COMMITTED_REF" "$OUT/refs/committed.json" || die "snapshot $COMMITTED_REF"
# The stable manifest is frozen with its references, so the first sync and the promotion patch read the same file.
mkdir -p "$WORK/serving" && cp config/model-release/serving/* "$WORK/serving/" || die "snapshot config/model-release/serving"

export PATH="$PWD/bin:$PATH"
command -v kustomize >/dev/null || make kustomize >>"$LOG" 2>&1 || die "make kustomize"
tools=(docker kind kubectl kustomize jq curl python3)
[ "$SYNC" = argocd ] && tools+=(helm git)
for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
# cluster_exists answers 0 when the name is taken, 1 when it is free, and 2 when kind cannot list its clusters.
cluster_exists() {
  local list
  list=$(kind get clusters 2>>"$LOG") || return 2
  grep -qx -- "$CLUSTER" <<<"$list"
}
cluster_exists; case $? in
  0) die "kind cluster $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create" ;;
  2) die "kind get clusters" ;;
esac
log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), mode $MODE, sync $SYNC"

log "== build"
run make docker-build IMG=controller:$TAG || die "operator image"
run make docker-build-gateway GATEWAY_IMG=gateway:$TAG || die "gateway image"
run make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMG" || die "stub image"

log "== cluster $CLUSTER"
# Checked again after the build, which takes minutes; kind create refuses a taken name as well.
cluster_exists; case $? in
  0) die "kind cluster $CLUSTER appeared during the build; this run will not touch it" ;;
  2) die "kind get clusters" ;;
esac
# SYNC=argocd pulls the operator and gateway from a registry container by digest, as Argo CD would from ECR.
# containerd reads per-registry hosts files from this directory, which is how the node reaches it by container name.
REG_PATCH=
[ "$SYNC" = argocd ] && REG_PATCH='containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"'
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
$REG_PATCH
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
      - {containerPort: $METRICS_PORT, hostPort: $METRICS_PORT, listenAddress: "127.0.0.1", protocol: TCP}
    extraMounts:
      - {hostPath: $OWNER_DIR, containerPath: /model-release-owner, readOnly: true}
EOF
# --retain stops kind from deleting by name when create fails: if another run took the name while this one
# provisioned, the nodes kind would delete are that run's.
# CREATING stays 1 until ownership is settled, so a failure or a signal at any point in between reaches the
# teardown branch that removes a node carrying this run's mount, and only such a node.
CREATING=1
run kind create cluster --name "$CLUSTER" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG" --retain \
  || die "kind create; a node without this run's mount is not touched"
NODE_ID=$(node_id) || NODE_ID=
[ -n "$NODE_ID" ] || die "find a node of $CLUSTER that mounts $OWNER_DIR; whatever holds the name is left up"
OWN_CLUSTER=1
CREATING=0
# Under SYNC=argocd the operator and gateway are pulled from the registry by the pinned digest, as from ECR.
# A side-loaded copy would be found first and report the digest of its one platform manifest, not the pinned index.
LOAD_IMAGES=(controller:$TAG gateway:$TAG "$STUB_IMG")
[ "$SYNC" = argocd ] && LOAD_IMAGES=("$STUB_IMG")
for img in "${LOAD_IMAGES[@]}"; do
  run kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
done

log "== kueue, CRDs, operator, gateway"
# The operator's controllers watch Kueue kinds and do not start their caches without these CRDs.
run k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml || die "kueue"
run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
# Kueue's webhook can refuse the first applies for a moment after its Deployment is Available
# (hack/serving-release.sh says how that was found), so applies are retried for a minute.
apply_kustomization() {
  local dir=$1 i
  for i in $(seq 1 12); do
    kustomize build "$dir" | k apply --server-side -f - >>"$LOG" 2>&1 && return 0
    log "  apply $dir failed (attempt $i), retrying"
    sleep 5
  done
  return 1
}
# ---- SYNC=argocd: the platform and the serving state come from git through Argo CD ----
CLONE=$WORK/clone
SRV=$WORK/srv
g() { git -C "$CLONE" "$@"; }
now() { date +%s.%N; }

# push_digest TAG SOURCE REPO: pushes SOURCE as REPO:TAG and prints the digest the registry itself serves, which is
# the digest the node resolves when it pulls, as an ECR push gives CI one.
push_digest() {
  local tag=$1 src=$2 repo=$3 d
  run docker tag "$src" "$repo:$tag" || return 1
  run docker push "$repo:$tag" || return 1
  d=$(curl -sfI -H "Accept: application/vnd.oci.image.index.v1+json" \
    -H "Accept: application/vnd.docker.distribution.manifest.list.v2+json" \
    -H "Accept: application/vnd.oci.image.manifest.v1+json" \
    -H "Accept: application/vnd.docker.distribution.manifest.v2+json" \
    "http://127.0.0.1:$REG_PORT/v2/${repo#*/}/manifests/$tag" | tr -d '\r' |
    awk -F': ' 'tolower($1) == "docker-content-digest" { print $2 }')
  [[ $d =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
  echo "$d"
}

# gitops_push MSG: commits what is staged, pushes, asks both Applications to refresh, and prints the new SHA.
# The refresh is asked for so each step waits on the sync and not on Argo CD's three-minute poll; the revert drill
# measured both and the poll changed only the waiting.
gitops_push() {
  local msg=$1 app
  g diff --cached --quiet && { log "  commit '$msg' would change nothing" >&2; return 1; }
  run g commit -q -m "$msg" || return 1
  run g push -q origin main || return 1
  for app in "$GW_APP" "$SERVING_APP"; do
    k -n argocd get application "$app" >/dev/null 2>&1 \
      && run k -n argocd annotate application "$app" argocd.argoproj.io/refresh=normal --overwrite
  done
  g rev-parse HEAD
}

# app_synced APP SHA STEP OUT: waits until APP's sync revision and its last operation are SHA, Synced and Healthy.
# It appends one row to OUT: step, app, sha, parent, subject, seconds to see the revision, seconds to sync it.
app_synced() {
  local app=$1 sha=$2 step=$3 out=$4 t0 deadline seen= synced= el facts rev sync health phase oprev
  t0=$(now)
  deadline=$(( $(date +%s) + SYNC_TIMEOUT_S ))
  while :; do
    el=$(awk -v a="$(now)" -v b="$t0" 'BEGIN { printf "%.3f", a - b }')
    facts=$(k -n argocd get application "$app" -o json 2>>"$LOG") || facts='{}'
    IFS=$'\t' read -r rev sync health phase oprev < <(jq -r '[.status.sync.revision // "-", .status.sync.status // "-",
      .status.health.status // "-", .status.operationState.phase // "-",
      .status.operationState.syncResult.revision // "-"] | @tsv' <<<"$facts")
    [ -z "$seen" ] && [ "$rev" = "$sha" ] && seen=$el
    if [ "$rev" = "$sha" ] && [ "$sync" = Synced ] && [ "$phase" = Succeeded ] && [ "$oprev" = "$sha" ] \
        && [ "$health" = Healthy ]; then
      synced=$el
      break
    fi
    [ "$(date +%s)" -ge "$deadline" ] && break
    sleep 1
  done
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$step" "$app" "$sha" "$(g rev-parse "$sha^" 2>/dev/null || echo -)" \
    "$(g log -1 --format=%s "$sha" 2>/dev/null)" "${seen:--}" "${synced:-timeout}" "$sync" "$health" >>"$out"
  k -n argocd get application "$app" -o json >"$(dirname "$out")/application-$app-$step.json" 2>>"$LOG"
  [ -n "$synced" ] || { log "  $app did not sync $sha within ${SYNC_TIMEOUT_S}s: revision $rev, $sync, $health, operation $phase"; return 1; }
  log "  $app synced ${sha:0:12} ($step): seen ${seen}s, synced ${synced}s"
}

# running_digests NAMESPACE SELECTOR: the image digests every non-terminating Pod runs, deduplicated.
running_digests() {
  k -n "$1" get pods -l "$2" -o json 2>>"$LOG" | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)
    | .status.containerStatuses[0].imageID // "-" | sub("^.*@"; "")] | unique | join(",")'
}

# gitops_platform: the registry, the git server and Argo CD, then ci.yml's pin commit, the operator from that commit,
# and the gateway through the repository's own Application.
gitops_platform() {
  local node=$CLUSTER-control-plane cdig gdig ip served pin_sha
  run docker run -d --restart=no --name "$CLUSTER-registry" --label "$RUN_LABEL" --network kind \
    -p "127.0.0.1:$REG_PORT:5000" "$REG_IMAGE" || die "start the registry container"
  run docker exec "$node" mkdir -p "/etc/containerd/certs.d/localhost:$REG_PORT" || die "registry hosts directory"
  printf '[host."http://%s:5000"]\n' "$CLUSTER-registry" \
    | run docker exec -i "$node" cp /dev/stdin "/etc/containerd/certs.d/localhost:$REG_PORT/hosts.toml" \
    || die "point the node at the registry"
  for _ in $(seq 1 30); do curl -sf -o /dev/null "http://127.0.0.1:$REG_PORT/v2/" && break; sleep 1; done
  cdig=$(push_digest "$TAG" "controller:$TAG" "localhost:$REG_PORT/controller") || die "push the operator image"
  gdig=$(push_digest "$TAG" "gateway:$TAG" "localhost:$REG_PORT/gateway") || die "push the gateway image"
  printf 'image\tdigest\ncontroller\t%s\ngateway\t%s\n' "$cdig" "$gdig" >"$OUT/images.tsv"

  # The repository Argo CD reads is this commit's config/ directory, so every Application path resolves as in GitHub.
  mkdir -p "$SRV" "$OUT/gitops"
  run git init -q --bare -b main "$SRV/release.git" || die "git init"
  run git clone -q "$SRV/release.git" "$CLONE" || die "git clone"
  run g config user.name model-release-rehearsal && run g config user.email model-release@localhost || die "git identity"
  cp -r config "$CLONE/config" || die "copy config"
  # The serving state starts from the frozen copy, so the first sync and the scenarios read the same files.
  rm -rf "$CLONE/config/model-release/serving" && cp -r "$WORK/serving" "$CLONE/config/model-release/serving" \
    || die "seed the serving state"
  # The gate reads every request's diagnostics entry, which the gateway keeps only when asked; this patch is the one
  # change to config/gateway the rehearsal makes, and it is committed, so self-heal keeps it rather than undoing it.
  cat >>"$CLONE/config/gateway/kustomization.yaml" <<'YAML'
patches:
- target: {kind: Deployment, name: gateway}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args
      value: ["--diagnostics-requests=20000"]
YAML
  run g add -A && run g commit -q -m "chore: seed the platform config from $(git rev-parse --short=12 HEAD)" \
    && run g push -q origin main || die "seed commit"
  # The server runs as this user, so the bind-mounted repository passes git's ownership check.
  run docker run -d --restart=no --name "$CLUSTER-git" --label "$RUN_LABEL" --network kind --user "$(id -u):$(id -g)" \
    -e HOME=/tmp -v "$SRV:/srv/git:ro" --entrypoint git "$GIT_IMAGE" \
    daemon --export-all --reuseaddr --base-path=/srv/git --listen=0.0.0.0 --port=9418 /srv/git || die "start the git server"
  ip=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$CLUSTER-git" 2>>"$LOG")
  [[ $ip =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "read the git server's address (got '$ip')"
  # By address, because the Pods' DNS does not resolve docker's container names.
  REPO_URL=git://$ip/release.git
  served=0
  for _ in $(seq 1 10); do
    run docker exec "$node" timeout 5 bash -c "exec 3<>/dev/tcp/$ip/9418" && { served=1; break; }
    sleep 1
  done
  [ "$served" = 1 ] || die "the node cannot reach the git server at $ip:9418"
  run helm --kubeconfig "$KUBECONFIG" --kube-context "$KCTX" install argo-cd argo-cd --repo "$ARGO_CHART_REPO" \
    --version "$ARGO_CHART" -n argocd --create-namespace --wait --timeout 10m || die "install Argo CD $ARGO_CHART"

  # ci.yml's pin step, the same two edits in one commit, so the operator and the gateway cannot come from two builds.
  (cd "$CLONE/config/manager" && kustomize edit set image "controller=localhost:$REG_PORT/controller@$cdig") >>"$LOG" 2>&1 \
    && (cd "$CLONE/config/gateway" && kustomize edit set image "gateway=localhost:$REG_PORT/gateway@$gdig") >>"$LOG" 2>&1 \
    && run g add config/manager/kustomization.yaml config/gateway/kustomization.yaml || die "pin both digests"
  pin_sha=$(gitops_push "chore: pin operator and gateway images to digest ${gdig:7:12}") || die "push the pin commit"
  PIN_SHA=$pin_sha
  printf 'step\tapp\tsha\tparent\tsubject\tseen_s\tsynced_s\tsync\thealth\n' >"$OUT/gitops/steps.tsv"
  # The operator's Application deploys the webhook variant, which needs cert-manager; the rehearsal applies the
  # non-webhook kustomization from the pinned commit instead, so it runs the pinned digest without Argo CD.
  local i
  for i in $(seq 1 12); do
    kustomize build "$CLONE/config/operator" | k apply --server-side -f - >>"$LOG" 2>&1 && break
    [ "$i" = 12 ] && die "apply the operator from the pin commit"
    sleep 5
  done
  OPDEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
  run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"
  [ "$(running_digests "$NS" control-plane=controller-manager)" = "$cdig" ] \
    || die "the operator runs $(running_digests "$NS" control-plane=controller-manager), the pin is $cdig"
  k -n "$NS" create secret generic gateway-api-keys --from-literal=$KEY=$TENANT >>"$LOG" 2>&1 || die "api keys"
  # The repository's own gateway Application, with only its source moved to the local server.
  sed "s|repoURL: https://github.com/lkhun9311/gpu-platform-control-plane.git|repoURL: $REPO_URL|" \
    config/argocd/gateway.yaml >"$OUT/gitops/gateway-application.yaml" || die "write the gateway Application"
  diff config/argocd/gateway.yaml "$OUT/gitops/gateway-application.yaml" >"$OUT/gitops/gateway-application.diff"
  [ "$(grep -c '^[<>]' "$OUT/gitops/gateway-application.diff")" = 2 ] || die "the gateway Application differs in more than repoURL"
  run k apply -f "$OUT/gitops/gateway-application.yaml" || die "create the gateway Application"
  app_synced "$GW_APP" "$pin_sha" pin "$OUT/gitops/steps.tsv" || die "the gateway Application did not sync the pin"
  run k -n "$NS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"
  [ "$(running_digests "$NS" app.kubernetes.io/component=gateway)" = "$gdig" ] \
    || die "the gateway runs $(running_digests "$NS" app.kubernetes.io/component=gateway), the pin is $gdig"
  log "  pin ${pin_sha:0:12}: operator ${cdig:0:19} and gateway ${gdig:0:19} running"
}

# serving_application: the Application for config/model-release/serving, created once the tenant exists.
# It is the rehearsal's own and is not added to config/argocd, whose app-of-apps deploys to the EKS cluster.
serving_application() {
  cat >"$OUT/gitops/serving-application.yaml" <<EOF2
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: $SERVING_APP
  namespace: argocd
spec:
  project: default
  source:
    repoURL: $REPO_URL
    targetRevision: main
    path: config/model-release/serving
  destination:
    server: https://kubernetes.default.svc
    namespace: $SERVING_NS
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
EOF2
  run k apply -f "$OUT/gitops/serving-application.yaml"
}

apply_kustomization config/crd || die "CRDs"
k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
if [ "$SYNC" = argocd ]; then
  gitops_platform
  if [ "$CELL" = 1 ]; then
    # The EKS cell expects the session's root Application with automated sync; this stand-in has the same name and
    # policy and deploys one ConfigMap, so the cell's turning it off and back on is exercised without the EKS tree.
    mkdir -p "$CLONE/config/model-release/rehearsal-root" && cat >"$CLONE/config/model-release/rehearsal-root/root.yaml" <<'YAML'
apiVersion: v1
kind: ConfigMap
metadata:
  name: rehearsal-root
  namespace: argocd
YAML
    run g add config/model-release/rehearsal-root && ROOT_SHA=$(gitops_push "chore: add the rehearsal root") || die "rehearsal root commit"
    sed -e "s|repoURL: https://github.com/lkhun9311/gpu-platform-control-plane.git|repoURL: $REPO_URL|" \
        -e "s|path: config/argocd$|path: config/model-release/rehearsal-root|" config/argocd/root.yaml \
      | k apply -f - >>"$LOG" 2>&1 || die "create the stand-in root"
    app_synced gpu-platform-root "$ROOT_SHA" root "$OUT/gitops/steps.tsv" || die "the stand-in root did not sync"
    log "== the EKS cell, REHEARSAL=1, against this cluster"
    CONTROLLER_REF="localhost:$REG_PORT/controller@$(awk '$1 == "controller" { print $2 }' "$OUT/images.tsv")" \
      GATEWAY_REF="localhost:$REG_PORT/gateway@$(awk '$1 == "gateway" { print $2 }' "$OUT/images.tsv")" \
      STUB_IMG="$STUB_IMG" REFS_DIR=config/model-release/models/stub-chat REHEARSAL=1 KCTX="$KCTX" \
      KUBECONFIG="$KUBECONFIG" OUT="$OUT/cell" WAIT_S=180 CONCURRENCY=4 \
      hack/model-release/eks-cohost-cell.sh
    CELL_STATUS=$?
    log "== cell exit $CELL_STATUS: $(jq -c '{verdict, findings: (.findings // {} | map_values(length)), step}' "$OUT/cell/summary.json" 2>/dev/null)"
    exit "$CELL_STATUS"
  fi
else
apply_kustomization config/operator || die "operator"
OPDEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
# Both kustomizations pin an ECR digest a kind node cannot pull, so the local builds are set explicitly.
run k -n "$NS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"
apply_kustomization config/gateway || die "gateway"
k -n "$NS" create secret generic gateway-api-keys --from-literal=$KEY=$TENANT >>"$LOG" 2>&1 || die "api keys"
# The gate reads each request's diagnostics entry, which the gateway keeps only when asked to.
k -n "$NS" get deploy gateway -o json \
  | jq --arg img "gateway:$TAG" '.spec.template.spec.containers[0].image = $img
      | .spec.template.spec.containers[0].args = ((.spec.template.spec.containers[0].args // []) + ["--diagnostics-requests=20000"])' \
  | k replace -f - >>"$LOG" 2>&1 || die "gateway image and diagnostics flag"
run k -n "$NS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"
fi

log "== tenant"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# The rate limit is generous on purpose: a 429 inside the window would be refused as unattributed, not judged.
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "tenant policy and gateway Services"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: tenant-a-quota
spec:
  tenant: $TENANT
  targetNamespace: $SERVING_NS
  gpuClass: l40s
  limits:
    gpuCount: 4
  rateLimit:
    requestsPerMinute: 12000
    burst: 600
---
apiVersion: v1
kind: Service
metadata:
  name: gateway-model-release
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}
---
# The gateway's metrics port stays off its own Service on purpose (config/gateway/service.yaml); this one exists
# only inside the throwaway cluster, so the gate can scrape the counters from the host.
apiVersion: v1
kind: Service
metadata:
  name: gateway-model-release-metrics
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: metrics, port: 8081, targetPort: metrics, nodePort: $METRICS_PORT}
EOF

# await_ready waits until the controller has observed this generation of InferenceDeployment name, rendered the
# spec's model into its Deployment, and every replica of that rendering is Ready; it writes the last poll's facts.
# The reference says what the Pods must run: release.py expect-args computes the arguments for a stub or an engine.
await_ready() {
  local name=$1 gen=$2 ref=$3 out=$4 deadline infd dep facts want
  want=$("${REL[@]}" expect-args --ref "$ref" 2>>"$LOG") || { echo '{"readError": true, "ready": false}' >"$out"; return 1; }
  deadline=$(( $(date +%s) + WAIT_S ))
  while :; do
    infd=$(k -n "$SERVING_NS" get inferencedeployment "$name" -o json 2>>"$LOG") || infd=
    dep=$(k -n "$SERVING_NS" get deploy "$name" -o json 2>>"$LOG") || dep=
    facts=$(jq -cn --argjson i "${infd:-null}" --argjson d "${dep:-null}" --argjson gen "$gen" --argjson want "$want" '
      {name: $i.metadata.name, wantGeneration: $gen,
       readError: ($i == null or $d == null),
       observedGeneration: ($i.status.observedGeneration // 0),
       phase: $i.status.phase,
       renderedArgs: $d.spec.template.spec.containers[0].args,
       renderedNew: ($d.spec.template.spec.containers[0].args == $want),
       replicasConverged: ($d != null
         and ($d.status.observedGeneration // 0) == $d.metadata.generation
         and ($d.spec.replicas // 0) > 0
         and ($d.status.replicas // 0) == $d.spec.replicas
         and ($d.status.updatedReplicas // 0) == $d.spec.replicas
         and ($d.status.readyReplicas // 0) == $d.spec.replicas)}
      | .ready = ((.readError | not) and .observedGeneration >= $gen and .phase == "Ready"
                  and .renderedNew and .replicasConverged)' 2>>"$LOG") \
      || facts='{"readError": true, "ready": false}'
    if [ "$(jq -r .ready <<<"$facts")" = true ]; then
      jq '. + {result: "ready"}' <<<"$facts" >"$out"
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      jq --argjson waited "$WAIT_S" '. + {result: "timeout", waitedSeconds: $waited}' <<<"$facts" >"$out"
      return 1
    fi
    sleep 3
  done
}

# apply_infd applies one rendered InferenceDeployment and prints the generation the API server gave it.
apply_infd() {
  k apply -o jsonpath='{.metadata.generation}' -f "$1" 2>>"$LOG"
}

# await_gone waits until the InferenceDeployment and the Pods it rendered no longer exist.
await_gone() {
  local name=$1 deadline
  deadline=$(( $(date +%s) + WAIT_S ))
  while k -n "$SERVING_NS" get inferencedeployment "$name" >/dev/null 2>&1 \
     || [ -n "$(k -n "$SERVING_NS" get deploy "$name" -o name 2>/dev/null)" ]; do
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 2
  done
}

# identity is what "the stable object was not written" compares: the generation and the spec, never the status.
identity() {
  k -n "$SERVING_NS" get inferencedeployment "$BASE" -o json 2>>"$LOG" | jq -c '{generation: .metadata.generation, spec}'
}

log "== stable from $STABLE_MANIFEST"
# Applying the kustomization directory stands in for the Argo CD sync of it.
kustomize build "$WORK/serving" >"$WORK/stable.yaml" || die "kustomize build of the frozen config/model-release/serving"
grep -q "image: $STUB_IMG\$" "$WORK/stable.yaml" || die "$STABLE_MANIFEST does not run $STUB_IMG, the image this run loads"
mkdir -p "$OUT/initial"
cp "$WORK/stable.yaml" "$OUT/initial/stable.yaml"
if [ "$SYNC" = argocd ]; then
  serving_application || die "create the serving Application"
  app_synced "$SERVING_APP" "$(g rev-parse HEAD)" stable "$OUT/gitops/steps.tsv" || die "the serving Application did not sync the stable"
  gen=$(k -n "$SERVING_NS" get inferencedeployment "$BASE" -o jsonpath='{.metadata.generation}' 2>>"$LOG")     || die "read the synced stable's generation"
else
  gen=$(apply_infd "$WORK/stable.yaml") || die "apply the committed stable"
fi
await_ready "$BASE" "$gen" "$OUT/refs/committed.json" "$OUT/initial/wait.json" || die "the committed stable never became Ready"
run "${REL[@]}" settle --url "$URL" --key "$KEY" --model "$BASE" --run-id initial \
  --backends "$SERVING_NS/$BASE" --max-s 60 || die "the gateway never routed to the stable backend"

STABLE_BACKEND=$SERVING_NS/$BASE
CANARY_BACKEND=$SERVING_NS/$BASE-canary
GUARD_PID=

# start_guard keeps traffic on the model while an action runs; stop_guard ends it and checks it.
start_guard() {
  local dir=$1
  rm -f "$dir/guard.stop"
  # The scrapes around the guard are what can say no request fell back to another backend under its header.
  run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/guard-metrics-before.json"
  "${REL[@]}" guard --url "$URL" --key "$KEY" --model "$BASE" --run-id "$(basename "$dir")" --concurrency 2 \
    --stop-file "$dir/guard.stop" --max-s "$GUARD_MAX_S" --rows "$dir/guard-rows.jsonl" >>"$LOG" 2>&1 &
  GUARD_PID=$!
}
# stop_guard fails when the guard exited non-zero, which it does when its deadline ran out before the stop file,
# or when the stable backend did not answer a request sent by the action's start and one sent after its end.
stop_guard() {
  local dir=$1 started=$2 ended=$3 status
  # The guard keeps sending for a few seconds after the action, so requests that resolved the route just before the
  # change are also in its rows, and some are sent after the action's end.
  sleep 5
  touch "$dir/guard.stop"
  wait "$GUARD_PID"
  status=$?
  GUARD_PID=
  GUARD_EXIT=$status
  run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/guard-metrics-after.json"
  "${REL[@]}" guard-check --rows "$dir/guard-rows.jsonl" --stable-backend "$STABLE_BACKEND" \
    --action-start "$started" --action-end "$ended" --metrics-before "$dir/guard-metrics-before.json" \
    --metrics-after "$dir/guard-metrics-after.json" --tenant "$TENANT" --model "$BASE" >"$dir/guard.json" 2>>"$LOG" \
    || return 1
  [ "$status" = 0 ] || { log "  the guard exited $status, so it stopped sending before the action ended"; return 1; }
}

# workload_json saves a Deployment and its Pods, which rollout-check compares across a promotion.
workload_json() {
  local name=$1 prefix=$2 dep sel
  dep=$(k -n "$SERVING_NS" get deploy "$name" -o json 2>>"$LOG") || dep=null
  echo "$dep" >"$prefix-deployment.json"
  sel=$(jq -r '.spec.selector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<<"$dep" 2>>"$LOG")
  if [ -n "$sel" ]; then
    k -n "$SERVING_NS" get pods -l "$sel" -o json >"$prefix-pods.json" 2>>"$LOG" || echo '{"items": []}' >"$prefix-pods.json"
  else
    echo '{"items": []}' >"$prefix-pods.json"
  fi
}

# await_pods_gone waits until no Pod named in a workload_json Pod list exists.
# The action ends only once the replaced Pods are gone, so the guard covers their drain and their shutdown too.
# Without it the guard stopped while the old Pod was still terminating, and a cut at its exit would go unseen.
await_pods_gone() {
  local list=$1 deadline name left
  deadline=$(( $(date +%s) + WAIT_S ))
  while :; do
    left=
    for name in $(jq -r '.items[].metadata.name' "$list" 2>>"$LOG"); do
      k -n "$SERVING_NS" get pod "$name" >/dev/null 2>&1 && left="$left $name"
    done
    [ -z "$left" ] && return 0
    [ "$(date +%s)" -ge "$deadline" ] && { log "  Pods still present after ${WAIT_S}s:$left"; return 1; }
    sleep 2
  done
}

# diagnose saves what explains a failed request after the fact: the gateway's log and the serving namespace's events.
# The rehearsal on ae6cffcf kept neither, so the error behind its two 502s could not be read back.
diagnose() {
  local dir=$1
  k -n "$NS" logs deploy/gateway --since=15m >"$dir/gateway.log" 2>>"$LOG" || true
  k -n "$SERVING_NS" get events -o json >"$dir/events.json" 2>>"$LOG" || true
}

# The serving changes of a scenario, each one a kubectl call under SYNC=apply and a git commit under SYNC=argocd.
# deploy_canary and promote_stable print the InferenceDeployment's generation once it is applied, so their own logging
# goes to stderr and the log file.

# deploy_canary DIR: adds DIR/canary.yaml to the serving state.
deploy_canary() {
  local dir=$1 sha
  if [ "$SYNC" != argocd ]; then apply_infd "$dir/canary.yaml"; return; fi
  cp "$dir/canary.yaml" "$CLONE/config/model-release/serving/canary.yaml" || return 1
  (cd "$CLONE/config/model-release/serving" && kustomize edit add resource canary.yaml) >>"$LOG" 2>&1 || return 1
  run g add config/model-release/serving || return 1
  sha=$(gitops_push "feat: serve $(revision_of "$dir/canary.yaml") as the canary") || return 1
  app_synced "$SERVING_APP" "$sha" "$(basename "$dir")-canary" "$OUT/gitops/steps.tsv" >&2 || return 1
  k -n "$SERVING_NS" get inferencedeployment "$BASE-canary" -o jsonpath='{.metadata.generation}' 2>>"$LOG"
}

# promote_stable DIR: makes DIR/gitops/stable.yaml the stable, leaving the canary in place so it serves through the roll.
promote_stable() {
  local dir=$1 sha
  if [ "$SYNC" != argocd ]; then apply_infd "$dir/gitops/stable.yaml"; return; fi
  cp "$dir/gitops/stable.yaml" "$CLONE/config/model-release/serving/stable.yaml" || return 1
  run g add config/model-release/serving/stable.yaml || return 1
  sha=$(gitops_push "feat: promote $(revision_of "$dir/gitops/stable.yaml") to stable") || return 1
  app_synced "$SERVING_APP" "$sha" "$(basename "$dir")-promote" "$OUT/gitops/steps.tsv" >&2 || return 1
  k -n "$SERVING_NS" get inferencedeployment "$BASE" -o jsonpath='{.metadata.generation}' 2>>"$LOG"
}

# remove_canary DIR WHY: takes the canary out of the serving state.
# After a promotion that is a commit removing it, made only once the stable serves the candidate.
# After a roll-back it is git revert of the commit that added it, so the history says which release was undone.
remove_canary() {
  local dir=$1 why=$2 sha
  if [ "$SYNC" != argocd ]; then
    run k -n "$SERVING_NS" delete inferencedeployment "$BASE-canary" --ignore-not-found --wait=true
    return
  fi
  if [ "$why" = promote ]; then
    (cd "$CLONE/config/model-release/serving" && kustomize edit remove resource canary.yaml) >>"$LOG" 2>&1 || return 1
    run g rm -q config/model-release/serving/canary.yaml || return 1
    run g add config/model-release/serving/kustomization.yaml || return 1
    sha=$(gitops_push "chore: remove the canary now that stable serves its revision") || return 1
  else
    # deploy_canary runs in a command substitution, so nothing it sets survives; the commit to revert is read from
    # the repository instead, and only the canary commit at its head qualifies.
    case "$(g log -1 --format=%s)" in
      "feat: serve "*" as the canary") ;;
      *) log "  the head is not a canary commit to revert: $(g log -1 --format=%s)"; return 1 ;;
    esac
    run g revert --no-edit HEAD || return 1
    run g push -q origin main || return 1
    run k -n argocd annotate application "$SERVING_APP" argocd.argoproj.io/refresh=normal --overwrite
    sha=$(g rev-parse HEAD)
  fi
  app_synced "$SERVING_APP" "$sha" "$(basename "$dir")-remove-canary" "$OUT/gitops/steps.tsv" || return 1
  # A synced prune has only started the deletion; a canary committed again before the old object is gone would be
  # applied to the terminating one and never become Ready, as the first Argo CD rehearsal's roll-back showed.
  await_gone "$BASE-canary"
}

# revision_of FILE: the model-release revision annotation of a rendered InferenceDeployment.
revision_of() {
  sed -n 's|^ *"model-release.platform.lkhun9311.github.io/revision": "\(.*\)"$|\1|p' "$1" | head -1
}

# release_one runs one candidate against the stable now in the cluster; it writes the scenario's release record
# and sets SCENARIO_RESULT to pass or fail.
# It runs in this shell, not a subshell, so the teardown trap still knows the guard it may have started.
# expected_action is the action a scenario's expected verdict calls for.
expected_action() {
  if [ "$1" = promote ]; then echo promote; else echo remove-canary; fi
}

release_one() {
  local name=$1 sref=$2 cref=$3 expect=$4 ssrc=$5 csrc=$6 dir verdict gen ok=true before after_id action reason
  local started ended decision baseline_ok=true
  dir=$OUT/$name
  SCENARIO_RESULT=fail
  rm -rf "$dir"
  mkdir -p "$dir/gitops"
  echo '{}' >"$dir/canary-wait.json"
  log "== release $name: $(jq -r '.name + "@" + .revision' "$cref") over $(jq -r '.name + "@" + .revision' "$sref"), expect $expect"
  before=$(identity) || before=
  echo "$before" >"$dir/stable-before.json"
  # The scenario's stable reference must be what serves now, or a failed earlier transition would leave this one
  # judging a canary against a stable its record does not name.
  k -n "$SERVING_NS" get inferencedeployment "$BASE" -o json >"$dir/stable-live.json" 2>>"$LOG" \
    || echo null >"$dir/stable-live.json"
  # The Deployment and its Pods are read too, so a spec that names the reference while old Pods still serve is refused.
  workload_json "$BASE" "$dir/baseline"
  "${REL[@]}" baseline-check --ref "$sref" --live "$dir/stable-live.json" --deployment "$dir/baseline-deployment.json" \
    --pods "$dir/baseline-pods.json" >"$dir/baseline.json" 2>>"$LOG" || baseline_ok=false
  [ -s "$dir/baseline.json" ] || echo null >"$dir/baseline.json"

  GUARD_EXIT=
  echo null >"$dir/rollout.json"
  "${REL[@]}" render --ref "$cref" --ref-source "$csrc" --role canary --base "$BASE" --namespace "$SERVING_NS" \
    --image "$STUB_IMG" --out "$dir/canary.yaml" 2>>"$LOG" || { log "  render canary failed"; return; }
  if [ "$baseline_ok" != true ]; then
    # Nothing is deployed against a baseline that is not the expected one; the record names what does serve.
    log "  the live stable is not a converged $(jq -r '.name + "@" + .revision' "$sref"): $(jq -c '{reason, live, convergence}' "$dir/baseline.json" 2>/dev/null)"
    ok=false
    jq -n --slurpfile b "$dir/baseline.json" '{schema: "model-release-record/v1", verdict: "refused",
      reasons: [{code: ($b[0].reason // "baseline-differs"),
                 detail: "the live stable is not the scenario'"'"'s stable reference, serving and converged"}],
      baseline: $b[0]}' >"$dir/record.json"
  elif ! gen=$(deploy_canary "$dir") || ! await_ready "$BASE-canary" "$gen" "$cref" "$dir/canary-wait.json"; then
    # A canary that never served was not judged, so the record says refused and the canary is removed.
    log "  canary never became Ready"
    jq -n --slurpfile w "$dir/canary-wait.json" '{schema: "model-release-record/v1", verdict: "refused",
      reasons: [{code: "canary-not-ready", detail: "the canary did not become Ready at its generation"}], wait: $w[0]}' \
      >"$dir/record.json"
  elif ! run "${REL[@]}" settle --url "$URL" --key "$KEY" --model "$BASE" --run-id "$name-settle" \
      --backends "$STABLE_BACKEND,$CANARY_BACKEND" --max-s 60; then
    log "  the gateway never routed to both arms"
    jq -n '{schema: "model-release-record/v1", verdict: "refused",
      reasons: [{code: "split-not-seen", detail: "settle did not see both backends answer within 60 s"}]}' >"$dir/record.json"
  else
    # The scrapes bracket the window, and a failed scrape leaves its file absent, which the gate refuses.
    run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/metrics-before.json"
    # A failed load or decide still falls through to the canary's removal, so no unjudged canary keeps serving.
    if ! run "${REL[@]}" load --url "$URL" --diag-base "$GW" --key "$KEY" --model "$BASE" --run-id "$name" \
        --requests "$REQUESTS" --concurrency "$CONCURRENCY" --rows "$dir/rows.jsonl" --window "$dir/window.json"; then
      log "  load failed"
      ok=false
      jq -n '{schema: "model-release-record/v1", verdict: "refused",
        reasons: [{code: "load-failed", detail: "the load step failed, so there is no window to judge"}]}' >"$dir/record.json"
    else
      run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/metrics-after.json"
      if ! run "${REL[@]}" decide --rows "$dir/rows.jsonl" --window "$dir/window.json" \
          --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" --stable-ref "$sref" --canary-ref "$cref" \
          --stable-ref-source "$ssrc" --canary-ref-source "$csrc" --artifacts-root "$ARTIFACTS" --stable-backend "$STABLE_BACKEND" --canary-backend "$CANARY_BACKEND" --tenant "$TENANT" --out "$dir/record.json"; then
        log "  decide failed"
        ok=false
        jq -n '{schema: "model-release-record/v1", verdict: "refused",
          reasons: [{code: "decide-failed", detail: "decide wrote no record"}]}' >"$dir/record.json"
      else
        # The record must recompute from the files it names before anything acts on it; recheck.txt says how it did.
        "${REL[@]}" recheck --record "$dir/record.json" --rows "$dir/rows.jsonl" --window "$dir/window.json" \
          --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" >"$dir/recheck.txt" 2>&1 || ok=false
        # The action is release.py's, which promotes only a promote record that rechecks; the verdict alone never does.
        # A failed action still removes the canary below, but it is a failed scenario, not a quiet remove-canary.
        if ! decision=$("${REL[@]}" action --record "$dir/record.json" --rows "$dir/rows.jsonl" --window "$dir/window.json" \
            --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" 2>>"$LOG"); then
          log "  action failed"
          ok=false
          decision=
        fi
      fi
    fi
  fi
  verdict=$(jq -r .verdict "$dir/record.json")
  action=$(jq -r '.action // empty' <<<"${decision:-null}" 2>/dev/null)
  reason=$(jq -r '.reason // empty' <<<"${decision:-null}" 2>/dev/null)
  # Anything but an explicit promote, a missing or unreadable decision included, removes the canary.
  if [ "$action" != promote ]; then
    action=remove-canary
    reason=${reason:-"no promote decision (verdict $verdict)"}
  fi
  log "  verdict $verdict: $(jq -c '[.reasons[]?.code]' "$dir/record.json"), arms $(jq -c '.arms // {} | map_values({rows, errors, ttftP99Ms})' "$dir/record.json")"

  log "  action $action: $reason"

  start_guard "$dir"
  # The guard sends before the action starts, so its rows can show the stable backend answering at the start.
  sleep 3
  started=$(date +%s.%N)
  workload_json "$BASE-canary" "$dir/canary-before"
  if [ "$action" = promote ]; then
    # The promotion is the stable manifest rendered from the candidate; in kind it is applied as Argo would sync it.
    "${REL[@]}" render --ref "$cref" --ref-source "$csrc" --role stable --base "$BASE" --namespace "$SERVING_NS" \
      --image "$STUB_IMG" --out "$dir/gitops/stable.yaml" 2>>"$LOG" || ok=false
    diff -u --label "a/$STABLE_MANIFEST" --label "b/$STABLE_MANIFEST" "$WORK/serving/stable.yaml" "$dir/gitops/stable.yaml" \
      >"$dir/promotion.patch"
    workload_json "$BASE" "$dir/stable-before"
    if gen=$(promote_stable "$dir") \
        && await_ready "$BASE" "$gen" "$cref" "$dir/stable-wait.json"; then
      # A promotion that changed no Pod template rolled nothing, and the guard over it would test no rolling update.
      workload_json "$BASE" "$dir/stable-after"
      "${REL[@]}" rollout-check --dep-before "$dir/stable-before-deployment.json" \
        --dep-after "$dir/stable-after-deployment.json" --pods-before "$dir/stable-before-pods.json" \
        --pods-after "$dir/stable-after-pods.json" --ref "$cref" \
        >"$dir/rollout.json" 2>>"$LOG" || { log "  the stable Deployment did not roll to new Ready Pods with a drain"; ok=false; }
      await_pods_gone "$dir/stable-before-pods.json" || ok=false
      # The canary goes only once the stable serves the new version, so neither arm is ever missing.
      remove_canary "$dir" promote || ok=false
      await_gone "$BASE-canary" || ok=false
      await_pods_gone "$dir/canary-before-pods.json" || ok=false
    else
      log "  the promoted stable did not become Ready; the canary is left serving beside it"
      ok=false
    fi
  else
    remove_canary "$dir" rollback || ok=false
    await_gone "$BASE-canary" || ok=false
    await_pods_gone "$dir/canary-before-pods.json" || ok=false
  fi
  ended=$(date +%s.%N)
  stop_guard "$dir" "$started" "$ended" || ok=false
  diagnose "$dir"
  after_id=$(identity) || after_id=
  echo "$after_id" >"$dir/stable-after.json"

  local untouched=null
  if [ "$action" = remove-canary ]; then
    if [ -n "$before" ] && [ "$before" = "$after_id" ]; then untouched=true; else untouched=false; ok=false; fi
  fi
  [ "$verdict" = "$expect" ] || ok=false
  # The action that ran must be the one the expected verdict calls for, not only the verdict.
  [ "$action" = "$(expected_action "$expect")" ] || { log "  action $action, expected $(expected_action "$expect")"; ok=false; }
  [ "$(k -n "$SERVING_NS" get inferencedeployment "$BASE-canary" -o name 2>/dev/null)" = "" ] || ok=false
  [ -s "$dir/guard.json" ] || echo null >"$dir/guard.json"
  jq --arg action "$action" --arg reason "$reason" --argjson untouched "$untouched" --arg expect "$expect" \
     --argjson ok "$ok" --slurpfile guard "$dir/guard.json" --slurpfile rollout "$dir/rollout.json" \
     --arg recheck "$(tail -1 "$dir/recheck.txt" 2>/dev/null)" --arg guardExit "${GUARD_EXIT:-}" \
     --arg ssrc "$ssrc" --arg csrc "$csrc" --slurpfile baseline "$dir/baseline.json" \
     '. + {driver: {action: $action, actionReason: $reason, expected: $expect, stableUntouched: $untouched,
                    baseline: ($baseline[0] // null),
                    guard: ($guard[0] // null), guardExit: $guardExit, rollout: ($rollout[0] // null),
                    recheck: $recheck, refSources: {stable: $ssrc, candidate: $csrc}, passed: $ok}}' \
     "$dir/record.json" >"$dir/release-record.json" \
    || { log "  could not write the release record"; return; }
  log "  action $action, guard $(jq -c '{rows, stableRows, stableFailures, failures}' "$dir/guard.json" 2>/dev/null), stable untouched $untouched, passed $ok"
  [ "$ok" = true ] && SCENARIO_RESULT=pass
}

results=()
overall=0
for s in "${SCENARIOS[@]}"; do
  IFS='|' read -r name sref cref expect ssrc csrc <<<"$s"
  release_one "$name" "$sref" "$cref" "$expect" "$ssrc" "$csrc"
  r=$SCENARIO_RESULT
  results+=("$(jq -cn --arg n "$name" --arg r "$r" --slurpfile rec "$OUT/$name/release-record.json" \
    '{scenario: $n, result: $r, verdict: ($rec[0].verdict // null), driver: ($rec[0].driver // null)}' 2>/dev/null \
    || jq -cn --arg n "$name" '{scenario: $n, result: "fail", verdict: null}')")
  [ "$r" = pass ] || overall=1
done
# Under SYNC=argocd the history itself is checked: every commit was synced, and the commits are the release's steps in
# order, so a scenario that changed the cluster some other way would show as a missing or extra commit.
GITOPS=null
if [ "$SYNC" = argocd ]; then
  g log --reverse --format='%H%x09%P%x09%s' >"$OUT/gitops/git-log.tsv" 2>>"$LOG"
  g bundle create "$OUT/gitops/release-repo.bundle" main >>"$LOG" 2>&1
  GITOPS=$("${REL[@]}" gitops-check --log "$OUT/gitops/git-log.tsv" --steps "$OUT/gitops/steps.tsv" --mode "$MODE" 2>>"$LOG")
  # The check exits 1 on a failed history and still prints it, so only an empty or unparsable answer is replaced.
  jq -e . >/dev/null 2>&1 <<<"$GITOPS" || GITOPS='{"passed": false, "error": "the history check did not run"}'
  log "== gitops $(jq -c '{orderAsExpected, linear, everyStepSynced, revertsUndoTheCanaryCommit, passed}' <<<"$GITOPS")"
  [ "$(jq -r .passed <<<"$GITOPS")" = true ] || overall=1
fi
printf '%s\n' "${results[@]}" | jq -s --arg mode "$MODE" --arg sync "$SYNC" --argjson gitops "$GITOPS" --arg commit "$(git rev-parse HEAD)" --argjson overall "$overall" \
  '{mode: $mode, sync: $sync, gitops: $gitops, commit: $commit, result: (if $overall == 0 then "pass" else "fail" end), scenarios: .}' >"$OUT/summary.json" \
  || die "write summary.json"
log "== summary\n$(jq -c . "$OUT/summary.json")"
exit "$overall"
