#!/usr/bin/env bash
# Rehearses, on a kind cluster of its own, the paid session of
# docs/superpowers/specs/2026-12-26-billing-real-engine-registration.md, through the code that session runs.
#
#   bash hack/billing-e2e-kind/rehearse-eks-path.sh
#   OUT=<new dir> REPS=10 bash hack/billing-e2e-kind/rehearse-eks-path.sh
#
# A rehearsal on another path has passed twice while the paid run failed on what only EKS had, so this one takes the EKS
# branch of every script:
#   - the images are built and pushed by images.sh TARGET=eks, to a local registry in place of ECR, and nodes pull them;
#   - integration_run is taken from hack/eks-gitops-session.sh itself, with the registered budgets, and runs
#     hack/eks-integration/run.sh and then INTEGRATION_AFTER exactly as the session does;
#   - Kueue (its pinned digest), the CRDs, the admission policies, the operator and config/serving are the ones EKS gets, so
#     the engine is a copy of the Deployment the operator renders for the GitOps engine;
#   - the engine and the operator run by digest, and the engine keeps its device request, node selection, taint and memory:
#     one node has the GPU node's labels and taint and one made-up nvidia.com/gpu, which only one engine at a time can hold.
# What differs: the stub answers in place of vLLM, because there is no GPU, and the operator is config/operator without the
# admission webhook and the cert-manager EKS gives it, which no cell of the plan calls.
# The GPU node cannot reach docker.io, so the GitOps engine stays without its 19.5 GB image and still holds the device, as
# the study's engine does on EKS until the session scales it to zero.
#
# What it cannot show: how vLLM closes a cut stream (the stub always drops the connection), the engine's own log, load
# times, and the VPC CNI.
# So a pass says that the plan runs and that every cell can be a result; it is not a result.
#
# It refuses to start under MIN_AVAIL_GIB (default 10) of MemAvailable, and beside another kind cluster unless
# ALLOW_OTHER_KIND=1.
# Expected: 45 to 60 minutes, of which the builds take about 10 on a cold cache, and about 7 GiB of memory.
# The cluster (billing-eks) and the registry container are made by this run and removed at its end unless KEEP=1.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2
# shellcheck source=hack/eks-integration/release-study.sh
. hack/eks-integration/release-study.sh || exit 2
CLUSTER_NAME=billing-eks
CTX=kind-$CLUSTER_NAME
KEEP=${KEEP:-0}
REPS=${REPS:-3}
KILLS=${KILLS:-2}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-10}
ALLOW_OTHER_KIND=${ALLOW_OTHER_KIND:-0}
CPUSET=${CPUSET:-16-31}
REG_PORT=${REG_PORT:-5077}
# The registry image hack/argo-revert-drill.sh pins.
REG_IMAGE=registry:3@sha256:66d78699d82f4e3d727920a71d4eea2fca96629a9179a92e3e5374c93283fdf5
# The Kubernetes minor version of the lab's EKS cluster.
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0}
SYS_NS=gpu-platform-control-plane-system
OUT=${OUT:-results/billing-eks-path-kind/$(date -u +%Y%m%dT%H%M%SZ)}
abort() { echo "ABORT: $*" >&2; exit 2; }

for t in kind kubectl docker jq python3 go openssl curl; do command -v "$t" >/dev/null || abort "missing $t"; done
[[ $REPS =~ ^[1-9][0-9]*$ && $KILLS =~ ^[1-9][0-9]*$ && $MIN_AVAIL_GIB =~ ^[0-9]+$ && $REG_PORT =~ ^[0-9]+$ ]] ||
  abort "REPS, KILLS, MIN_AVAIL_GIB and REG_PORT must be whole numbers"
if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then abort "$OUT is not empty"; fi
dirty=$(git status --porcelain -- cmd internal api config services Dockerfile Dockerfile.gateway Dockerfile.benchharness hack) ||
  abort "could not read the tree's state"
[ -z "$dirty" ] || abort "uncommitted changes under the rehearsed paths; the rehearsed code must be a commit:
$dirty"
mem_kb=$(awk '/^MemAvailable:/{print $2}' /proc/meminfo)
[ "${mem_kb:-0}" -ge $((MIN_AVAIL_GIB * 1024 * 1024)) ] || abort "MemAvailable is $((mem_kb / 1024 / 1024)) GiB, below MIN_AVAIL_GIB=$MIN_AVAIL_GIB"
listed=$(kind get clusters 2>&1) || abort "could not list the kind clusters: ${listed:0:200}"
listed=$(grep -v '^No kind clusters found\.$' <<<"$listed")
if [ -n "$listed" ] && [ "$ALLOW_OTHER_KIND" != 1 ]; then
  abort "other kind clusters exist ($(tr '\n' ' ' <<<"$listed")); ALLOW_OTHER_KIND=1 runs beside them"
fi

# The session's own code, so what is rehearsed is what runs; a function that was renamed stops the rehearsal here.
session_function() {
  awk -v s="$1() {" '$0 == s { on = 1 } on { print } on && $0 == "}" { exit }' hack/eks-gitops-session.sh
}
functions=$(session_function integration_run)
grep -q 'hack/eks-integration/run.sh' <<<"$functions" && grep -q 'INTEGRATION_AFTER' <<<"$functions" ||
  abort "could not take integration_run from hack/eks-gitops-session.sh"
eval "$functions"

mkdir -p "$OUT" || exit 1
OUT=$(realpath "$OUT")
LOG=$OUT/rehearse.log
WORK=$(mktemp -d) || exit 1
CREATED=""
REG_ID=""
failures=0
log() { printf '%s  [rehearse] %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG"; }
ok() { log "ok   $*"; }
bad() { log "BAD  $*"; failures=$((failures + 1)); }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$CTX" "$@"; }
cleanup() {
  if [ "$KEEP" = 1 ]; then
    log "KEEP=1: cluster $CLUSTER_NAME and registry ${REG_ID:0:12} are left running"
  else
    [ -z "$CREATED" ] || ko_delete "$CLUSTER_NAME" "$KO_MARK" >>"$LOG" 2>&1 || log "delete the cluster $CLUSTER_NAME by hand"
    [ -z "$REG_ID" ] || docker rm -f "$REG_ID" >>"$LOG" 2>&1 || log "remove the registry container $REG_ID by hand"
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
die() { log "FAILED at: $*"; k get pods -A -o wide >"$OUT/failure-pods.txt" 2>&1; exit 1; }

log "== cluster and registry"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
nodes:
- {role: control-plane, image: "$NODE_IMAGE"}
- {role: worker, image: "$NODE_IMAGE"}
- {role: worker, image: "$NODE_IMAGE"}
EOF
run ko_create "$CLUSTER_NAME" "$KO_MARK" --config "$WORK/kind.yaml" --wait 180s || die "kind create"
CREATED=1
REG_ID=$(docker run -d --restart=no --network kind -p "127.0.0.1:$REG_PORT:5000" "$REG_IMAGE" 2>>"$LOG") || die "start the registry"
REG_NAME=$(docker inspect -f '{{slice .Name 1}}' "$REG_ID") || die "read the registry's name"
GPU_NODE=$CLUSTER_NAME-worker2
for n in "$CLUSTER_NAME-control-plane" "$CLUSTER_NAME-worker" "$GPU_NODE"; do
  run docker update --cpuset-cpus "$CPUSET" "$n" || die "confine $n"
  run docker exec "$n" mkdir -p "/etc/containerd/certs.d/localhost:$REG_PORT" || die "the registry's directory on $n"
  printf '[host."http://%s:5000"]\n' "$REG_NAME" |
    run docker exec -i "$n" cp /dev/stdin "/etc/containerd/certs.d/localhost:$REG_PORT/hosts.toml" || die "point $n at the registry"
done
# The GitOps engine's image is on docker.io, and this node must not spend 19.5 GB on an engine that cannot start.
run docker exec "$GPU_NODE" mkdir -p /etc/containerd/certs.d/docker.io || die "close docker.io on $GPU_NODE"
printf 'server = "http://127.0.0.1:1"\n[host."http://127.0.0.1:1"]\n  capabilities = ["pull", "resolve"]\n' |
  run docker exec -i "$GPU_NODE" cp /dev/stdin /etc/containerd/certs.d/docker.io/hosts.toml || die "close docker.io on $GPU_NODE"
run k label node "$GPU_NODE" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite ||
  die "label the GPU node"
run k taint node "$GPU_NODE" nvidia.com/gpu=present:NoSchedule || die "taint the GPU node"
run k patch node "$GPU_NODE" --subresource=status --type=json \
  -p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]' || die "give the GPU node a made-up device"

log "== images, by the EKS branch of images.sh"
INTEGRATION_DIR=$OUT/integration
mkdir -p "$INTEGRATION_DIR"
PREFIX=localhost:$REG_PORT/gpu-platform-e2e
for _ in $(seq 30); do curl -sf -o /dev/null "http://127.0.0.1:$REG_PORT/v2/" && break; sleep 1; done
TARGET=eks IMAGE_PREFIX=$PREFIX bash hack/eks-integration/images.sh "$INTEGRATION_DIR/images.env" >"$INTEGRATION_DIR/images.log" 2>&1 ||
  die "images ($(tail -1 "$INTEGRATION_DIR/images.log"))"
# by_digest IMAGE: the reference by the digest the registry serves for IMAGE, which is what a node resolves.
by_digest() {
  local repo=${1%:*} tag=${1##*:} d
  d=$(curl -sfI -H 'Accept: application/vnd.oci.image.index.v1+json' -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
    -H 'Accept: application/vnd.docker.distribution.manifest.list.v2+json' \
    -H 'Accept: application/vnd.docker.distribution.manifest.v2+json' \
    "http://127.0.0.1:$REG_PORT/v2/${repo#*/}/manifests/$tag" | tr -d '\r' |
    awk -F': ' 'tolower($1) == "docker-content-digest" { print $2 }')
  [[ $d =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
  echo "$repo@$d"
}
OPERATOR=$PREFIX/operator:$(git rev-parse --short=12 HEAD)
. hack/lib/build-stages.sh || die "read hack/lib/build-stages.sh"
drop_old_build_stages >>"$LOG" 2>&1
run env DOCKER_BUILDKIT=0 docker build -t "$OPERATOR" -f Dockerfile . || die "operator image"
run docker push "$OPERATOR" || die "push the operator image"
OPERATOR=$(by_digest "$OPERATOR") || die "read the operator's digest"
STUB=$(sed -n 's/^STUB_IMAGE=//p' "$INTEGRATION_DIR/images.env")
STUB=$(by_digest "$STUB") || die "read the stub's digest"

log "== what Argo CD deploys on EKS: Kueue, the CRDs, the policies, the operator and the serving bundle"
for m in kueue-controller crd policy operator serving; do
  kubectl kustomize "config/$m" >"$WORK/$m.yaml" 2>>"$LOG" || die "kustomize config/$m"
done
# apply FILE: applied until it takes, because a webhook or a CRD of the step before may not serve yet.
apply() {
  for _ in $(seq 30); do
    k apply --server-side -f "$1" >>"$LOG" 2>&1 && return 0
    sleep 10
  done
  return 1
}
apply "$WORK/kueue-controller.yaml" || die "Kueue"
run k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s || die "Kueue rollout"
# config/kueue-controller carries the gpu flavor with the GPU group's label and taint, as on EKS.
# The bare config/kueue/resourceflavor.yaml is for the other kind harnesses: applied over this one it empties the spec, which
# Kueue's definition refuses every time, so no retry gets past it.
k get resourceflavor gpu -o jsonpath='{.spec.nodeLabels}' 2>>"$LOG" | grep -q train || die "the gpu flavor is not the one EKS gets"
apply "$WORK/crd.yaml" || die "CRDs"
apply "$WORK/policy.yaml" || die "admission policies"
run k create namespace "$SYS_NS" || die "namespace $SYS_NS"
apply "$WORK/operator.yaml" || die "operator"
DEP=$(k -n "$SYS_NS" get deploy -o name | grep controller-manager | head -1)
[ -n "$DEP" ] || die "no operator Deployment"
run k -n "$SYS_NS" set image "$DEP" "manager=$OPERATOR" || die "operator image"
run k -n "$SYS_NS" rollout status "$DEP" --timeout=300s || die "operator rollout"
apply "$WORK/serving.yaml" || die "the serving bundle"
engine_node=""
for _ in $(seq 60); do
  engine_node=$(k -n serve-a get pods -o jsonpath='{.items[0].spec.nodeName}' 2>>"$LOG") && [ -n "$engine_node" ] && break
  sleep 5
done
[ "$engine_node" = "$GPU_NODE" ] || die "the GitOps engine did not take the GPU node's device (on '${engine_node:-none}')"
ok "the GitOps engine holds the one device, as the study's engine does when the phases start"

log "== the session's integration_run"
export RELEASE_BUDGET_S=300
why=$(release_study "$CTX" holdcap-study "$INTEGRATION_DIR/study-release") || die "release_study: $why"
# shellcheck disable=SC2034 # integration_run, taken from the session above, reads these.
{
# The registered session's numbers; shorter ones would rehearse other deadlines.
CLUSTER=$CTX
INTEGRATION_BUDGET=9900
INTEGRATION_AFTER_BUDGET=7200
INTEGRATION_PHASES=trace-bill
GPU_DEADLINE=$(($(date +%s) + INTEGRATION_BUDGET + 600))
export ENGINE_EXTRA_ARGS="--enable-log-requests --enable-log-outputs"
export ENGINE_STUB_IMAGE=$STUB
# An answer ends after 32 tokens unless min_tokens holds it open, so the same engine serves the short and the long loads.
export ENGINE_STUB_URI="stub://profile?tokens=2000&ttft-ms=5&itl-ms=10&eos-after=32&usage=request"
SET=$OUT/billing-real-engine
INTEGRATION_AFTER="BASE='$SET' REPS=$REPS KILLS=$KILLS ENGINE_STUB=1 bash hack/billing-e2e-kind/real-engine.sh"
}
integration_run

log "== what the rehearsal has to show"
k get pods -A -o json | jq -r '.items[] | .metadata as $m | .spec.nodeName as $n | .status.containerStatuses[]? |
  [$m.namespace, $m.name, $n, .image, .imageID] | @tsv' >"$OUT/images.tsv"
k -n eksint-engine get pods -o json >"$WORK/engine.json"
jq -e --arg img "$STUB" --arg node "$GPU_NODE" '.items | length == 1 and (.[0].spec |
  .nodeName == $node and .containers[0].image == $img and .containers[0].resources.limits["nvidia.com/gpu"] == "1")' \
  "$WORK/engine.json" >/dev/null && ok "the engine ran by digest on the GPU node and held its device" ||
  bad "the engine was not on the GPU node by digest with its device"
grep -qx 'set=PASS' "$SET/set.txt" 2>/dev/null && ok "every planned run finished, every cell passed and the two scorers agree" ||
  bad "the set did not pass: $(tr '\n' ' ' <"$SET/set.txt" 2>/dev/null || echo 'no set.txt')"
log "record: $OUT"
if [ "$failures" = 0 ]; then
  log "REHEARSAL PASS: the plan runs on this path; none of this is a result"
  exit 0
fi
log "REHEARSAL FAIL: $failures check(s) failed; nothing is bought on this commit"
exit 1
