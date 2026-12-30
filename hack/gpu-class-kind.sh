#!/usr/bin/env bash
# Shows quota and placement by GPU class on a kind cluster of its own, with simulated cards and no cloud (issue #1191).
#
#   bash hack/gpu-class-kind.sh
#
# Two workers each advertise two simulated nvidia.com/gpu; one is labelled class a10g and the other class l40s.
# Kueue is the release the cluster overlay pins, the flavors are config/kueue/resourceflavor.yaml, and the operator
# and its webhook are built from this tree.
#
# What it checks, in order:
#   unknown   a job naming a class no flavor defines is refused at create, and the refusal lists the known classes
#   placed    a job for a10g runs on the a10g worker, with the node selector Kueue wrote from the flavor
#   waits     with a10g full, a second a10g job is not admitted for HOLD seconds, while both l40s cards are free
#   separate  an l40s job for both cards runs while the a10g job still waits
#   released  the waiting a10g job runs on the a10g worker once the first is deleted
#   plain     in a namespace whose policy has one plain limit, a job naming l40s runs on a free a10g card, as before
#
#   OUT=dir        where the evidence goes; it must not exist yet
#   HOLD=seconds   how long the waiting job is watched (default 60)
#   KEEP=1         leaves the cluster up
#   CLUSTER=name   the kind cluster to create (default gpuclass); only a cluster this run created is deleted
#   MIN_AVAIL_GIB  refuses to start with less memory available (default 8)
#
# Exit 0 PASS, 1 FAIL, 2 a setup that failed, which is no result.
set -uo pipefail
CLUSTER=${CLUSTER:-gpuclass}
if [ "$CLUSTER" = platform ]; then
  echo "this run labels nodes and installs flavors, so it never uses the cluster named platform" >&2
  exit 2
fi
cd "$(dirname "$0")/.." || exit 2
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2

CONTEXT=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
TAG=gpuclass
# busybox rebuilt as a local image of one platform: kind imports every platform an image names, and a pull leaves only one.
WORK_BASE=busybox:1.36
WORK_IMG=gpuclass-job:busybox
CERT_MANAGER_VERSION=v1.21.1
CLASS_KEY=platform.lkhun9311.github.io/gpu-class
NS=classes
PLAIN_NS=plain
HOLD=${HOLD:-60}
WAIT_S=180
OUT=${OUT:-hack/gpu-class-kind-$(date -u +%Y%m%dT%H%M%SZ)}
[ ! -e "$OUT" ] || { echo "$OUT exists" >&2; exit 2; }
mkdir -p "$OUT" || exit 2
LOG=$OUT/log.txt
OWN_CLUSTER=0
FAILED=0

log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
# shellcheck disable=SC2317,SC2329 # invoked by the EXIT trap
cleanup() {
  [ "$OWN_CLUSTER" = 1 ] || return
  if [ "${KEEP:-0}" = 1 ]; then
    log "cleanup: KEEP=1, leaving $CLUSTER"
    return
  fi
  ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "cleanup: could not delete $CLUSTER"
}
trap cleanup EXIT
trap 'exit 2' INT TERM
die() {
  log "SETUP FAILED at: $*"
  if [ "$OWN_CLUSTER" = 1 ]; then
    { k get nodes --show-labels; k get pods -A -o wide; k get resourceflavors,clusterqueues,workloads -A -o yaml; } >"$OUT/failure.txt" 2>&1
  fi
  exit 2
}
retry() {
  for _ in $(seq 1 40); do "$@" && return 0; sleep 3; done
  return 1
}
# wait_for WHAT CMD...: polls CMD once a second for WAIT_S seconds.
wait_for() {
  local what=$1 deadline=$((SECONDS + WAIT_S))
  shift
  while ((SECONDS < deadline)); do
    "$@" && return 0
    sleep 1
  done
  log "  timed out waiting for $what"
  return 1
}
pass() { log "ok: $*"; }
fail() {
  log "FAIL: $*"
  FAILED=1
}

export PATH="$PWD/bin:$PATH"
for tool in docker kind kubectl kustomize jq; do command -v "$tool" >/dev/null || die "missing tool $tool"; done
avail_kib=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
((avail_kib >= ${MIN_AVAIL_GIB:-8} * 1024 * 1024)) || die "MemAvailable is $((avail_kib / 1024)) MiB, under ${MIN_AVAIL_GIB:-8} GiB"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_files=$(git status --porcelain -- api internal cmd config hack/gpu-class-kind.sh | wc -l)"
  echo "kueue=$(sed -n 's/^# Kueue \(v[0-9.]*\),.*/\1/p' config/kueue-controller/kustomization.yaml)"
  echo "cert_manager=$CERT_MANAGER_VERSION"
  echo "hold=$HOLD"
} >"$OUT/provenance.txt"
log "cluster $CLUSTER, evidence in $OUT"

log "== images"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"
printf 'FROM %s\nLABEL io.gpuclass.role=job\n' "$WORK_BASE" | docker build -q -t "$WORK_IMG" - >>"$LOG" 2>&1 || die "build $WORK_IMG"

log "== cluster"
ko_create "$CLUSTER" "$KO_MARK" --config hack/kind-config.yaml >>"$LOG" 2>&1 || die "kind create"
OWN_CLUSTER=1
for img in controller:$TAG gpu-simulator:$TAG "$WORK_IMG"; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load $img"
done

k apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" >>"$LOG" 2>&1 || die "cert-manager"
k -n cert-manager wait --for=condition=Available deploy --all --timeout=300s >>"$LOG" 2>&1 || die "cert-manager Available"
# The vendored release, so the Kueue that decides here is the one the cluster overlay deploys.
k apply --server-side -f config/kueue-controller/manifests.yaml >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
# Kueue's webhook validates a flavor, so the apply is retried until it answers.
# shellcheck disable=SC2317,SC2329 # called through retry
apply_flavors() { k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1; }
retry apply_flavors || die "resource flavors"
k get resourceflavors -o yaml >"$OUT/resourceflavors.yaml" 2>>"$LOG" || die "read the flavors"
kustomize build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
# shellcheck disable=SC2317,SC2329 # called through retry
apply_operator() { kustomize build config/operator-webhook | k apply --server-side -f - >>"$LOG" 2>&1; }
retry apply_operator || die "operator"
OPDEP=$(k -n "$SYS" get deploy -o name | grep controller-manager | head -1)
[ -n "$OPDEP" ] || die "no controller-manager deployment"
# The manifests pin a registry digest a kind node cannot pull, so the local build is set explicitly.
k -n "$SYS" set image "$OPDEP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image set"
k -n "$SYS" patch "$OPDEP" --type=json \
  -p '[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 ||
  die "operator pull policy"
k -n "$SYS" rollout status "$OPDEP" --timeout=240s >>"$LOG" 2>&1 || die "operator rollout"

log "== simulated cards of two classes"
kustomize build config/device-plugin | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
k -n "$SYS" set image ds/gpu-simulator "*=gpu-simulator:$TAG" >>"$LOG" 2>&1 || die "simulator image set"
k -n "$SYS" patch ds/gpu-simulator --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 ||
  die "simulator pull policy"
k -n "$SYS" set env ds/gpu-simulator FAKE_GPU_COUNT=2 >>"$LOG" 2>&1 || die "simulator count"
k -n "$SYS" rollout status ds/gpu-simulator --timeout=180s >>"$LOG" 2>&1 || die "simulator rollout"
# shellcheck disable=SC2317,SC2329 # called through wait_for
two_each() {
  [ "$(k get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{" "}{end}' 2>>"$LOG")" = "2 2 " ]
}
wait_for "two cards on each worker" two_each || die "workers do not each advertise two nvidia.com/gpu"
mapfile -t WORKERS < <(k get nodes -l '!node-role.kubernetes.io/control-plane' -o json | jq -r '.items[].metadata.name' | sort)
[ "${#WORKERS[@]}" = 2 ] || die "two workers"
A10G_NODE=${WORKERS[0]}
L40S_NODE=${WORKERS[1]}
k label node "$A10G_NODE" "$CLASS_KEY=a10g" --overwrite >>"$LOG" 2>&1 || die "label $A10G_NODE"
k label node "$L40S_NODE" "$CLASS_KEY=l40s" --overwrite >>"$LOG" 2>&1 || die "label $L40S_NODE"
echo "a10g_node=$A10G_NODE l40s_node=$L40S_NODE" >>"$OUT/provenance.txt"

log "== policies"
k create namespace "$NS" >>"$LOG" 2>&1 || die "namespace $NS"
k create namespace "$PLAIN_NS" >>"$LOG" 2>&1 || die "namespace $PLAIN_NS"
cat >"$OUT/policies.yaml" <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $NS}
spec:
  tenant: $NS
  targetNamespace: $NS
  trainingQuota: true
  limits:
    gpuCount: 4
    classes:
      - {class: a10g, gpuCount: 2}
      - {class: l40s, gpuCount: 2}
---
# Written the way a policy was written before class limits existed.
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $PLAIN_NS}
spec:
  tenant: $PLAIN_NS
  targetNamespace: $PLAIN_NS
  gpuClass: l40s
  trainingQuota: true
  limits:
    gpuCount: 1
EOF
k apply -f "$OUT/policies.yaml" >>"$LOG" 2>&1 || die "policies"
# shellcheck disable=SC2317,SC2329 # called through wait_for
admitting() {
  k get gpuquotapolicy "$1" -o json 2>>"$LOG" |
    jq -e '.status.phase == "Synced" and any(.status.conditions[]?; .type == "Admitting" and .status == "True")' >/dev/null
}
wait_for "policy $NS admitting" admitting "$NS" || die "policy $NS is not admitting"
wait_for "policy $PLAIN_NS admitting" admitting "$PLAIN_NS" || die "policy $PLAIN_NS is not admitting"
k get clusterqueues -o yaml >"$OUT/clusterqueues.yaml" 2>>"$LOG" || die "read the queues"

# job NS NAME CLASS GPUS: the manifest of one training job that sleeps.
job() {
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: MLTrainingJob
metadata: {name: $2, namespace: $1}
spec:
  queue: gpu-$1
  image: $WORK_IMG
  command: ["sleep", "3600"]
  gpuClass: $3
  gpuCount: $4
EOF
}
# pod_of NS NAME: "<phase> <node> <class in the node selector>" of the job's Pod, or nothing when it has none.
pod_of() {
  k -n "$1" get pods -l "job-name=$2" -o json 2>>"$LOG" |
    jq -r --arg key "$CLASS_KEY" '.items[0] // empty | "\(.status.phase) \(.spec.nodeName // "-") \(.spec.nodeSelector[$key] // "-")"'
}
# shellcheck disable=SC2317,SC2329 # called through wait_for
running() { [[ "$(pod_of "$1" "$2")" == Running\ * ]]; }
# admitted NS NAME: 0 when Kueue has reserved quota for the job's Workload.
admitted() {
  k -n "$1" get workloads -o json 2>>"$LOG" |
    jq -e --arg job "$2" 'any(.items[]; any(.metadata.ownerReferences[]?; .kind == "Job" and .name == $job)
      and any(.status.conditions[]?; .type == "QuotaReserved" and .status == "True"))' >/dev/null
}
# has_workload NS NAME: 0 when Kueue has made a Workload for the job, so "not admitted" is a decision and not a delay.
# shellcheck disable=SC2317,SC2329 # called through wait_for
has_workload() {
  k -n "$1" get workloads -o json 2>>"$LOG" |
    jq -e --arg job "$2" 'any(.items[]; any(.metadata.ownerReferences[]?; .kind == "Job" and .name == $job))' >/dev/null
}
# free_on NODE: the node's cards minus the cards its running or pending Pods ask for.
free_on() {
  local total used
  total=$(k get node "$1" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>>"$LOG") || return 1
  used=$(k get pods -A --field-selector "spec.nodeName=$1" -o json 2>>"$LOG" |
    jq '[.items[] | select(.status.phase == "Running" or .status.phase == "Pending") | .spec.containers[].resources.limits["nvidia.com/gpu"] // "0" | tonumber] | add // 0') || return 1
  echo $((total - used))
}

log "== unknown: a class no flavor defines"
job "$NS" unknown h100 1 >"$OUT/unknown.yaml"
if k apply -f "$OUT/unknown.yaml" >"$OUT/unknown.out" 2>&1; then
  fail "unknown: a job naming class h100 was stored"
elif grep -q 'spec.gpuClass' "$OUT/unknown.out" && grep -q '"a10g", "l40s", "t4"' "$OUT/unknown.out"; then
  pass "unknown: refused, and the refusal lists the known classes"
else
  fail "unknown: refused for another reason: $(tr '\n' ' ' <"$OUT/unknown.out")"
fi

log "== placed: a10g for both a10g cards"
job "$NS" a1 a10g 2 | k apply -f - >>"$LOG" 2>&1 || die "create a1"
if wait_for "a1 Running" running "$NS" a1 && [ "$(pod_of "$NS" a1)" = "Running $A10G_NODE a10g" ]; then
  pass "placed: a1 runs on $A10G_NODE with the selector $CLASS_KEY=a10g"
else
  fail "placed: a1 is '$(pod_of "$NS" a1)', want 'Running $A10G_NODE a10g'"
fi

log "== waits: a second a10g job while l40s is free, watched for ${HOLD}s"
job "$NS" a2 a10g 1 | k apply -f - >>"$LOG" 2>&1 || die "create a2"
wait_for "a Workload for a2" has_workload "$NS" a2 || die "Kueue made no Workload for a2, so its waiting would prove nothing"
free=$(free_on "$L40S_NODE") || die "count free cards on $L40S_NODE"
[ "$free" = 2 ] || die "$L40S_NODE has $free free cards, want 2: the wait would not be against free cards of the other class"
moved=0
for _ in $(seq 1 "$HOLD"); do
  if admitted "$NS" a2 || [ -n "$(pod_of "$NS" a2)" ]; then
    moved=1
    break
  fi
  sleep 1
done
k -n "$NS" get workloads -o yaml >"$OUT/workloads-while-waiting.yaml" 2>>"$LOG"
if [ "$moved" = 0 ]; then
  pass "waits: a2 was not admitted for ${HOLD}s with $free l40s cards free"
else
  fail "waits: a2 was admitted or got a Pod ('$(pod_of "$NS" a2)') although class a10g was full"
fi

log "== separate: l40s for both l40s cards"
job "$NS" l1 l40s 2 | k apply -f - >>"$LOG" 2>&1 || die "create l1"
if wait_for "l1 Running" running "$NS" l1 && [ "$(pod_of "$NS" l1)" = "Running $L40S_NODE l40s" ] && ! admitted "$NS" a2; then
  pass "separate: l1 runs on $L40S_NODE while a2 still waits"
else
  fail "separate: l1 is '$(pod_of "$NS" l1)' and a2 admitted=$(admitted "$NS" a2 && echo yes || echo no)"
fi

log "== released: a2 after a1 is gone"
k -n "$NS" delete mltrainingjob a1 --wait=true --timeout=120s >>"$LOG" 2>&1 || die "delete a1"
if wait_for "a2 Running" running "$NS" a2 && [ "$(pod_of "$NS" a2)" = "Running $A10G_NODE a10g" ]; then
  pass "released: a2 runs on $A10G_NODE"
else
  fail "released: a2 is '$(pod_of "$NS" a2)', want 'Running $A10G_NODE a10g'"
fi

log "== plain: a policy with one plain limit"
# Both l40s cards are taken by l1 and one a10g card is free, so a job that names l40s can only run by being placed
# without regard to its class, which is what a plain limit has always meant.
job "$PLAIN_NS" p1 l40s 1 | k apply -f - >>"$LOG" 2>&1 || die "create p1"
if wait_for "p1 Running" running "$PLAIN_NS" p1 && [ "$(pod_of "$PLAIN_NS" p1)" = "Running $A10G_NODE -" ]; then
  pass "plain: p1 names l40s and runs on the free a10g card, with no class selector"
else
  fail "plain: p1 is '$(pod_of "$PLAIN_NS" p1)', want 'Running $A10G_NODE -'"
fi

{ k get pods -A -o wide; k get workloads -A -o yaml; k get mltrainingjobs -A -o yaml; } >"$OUT/final-state.txt" 2>&1
if [ "$FAILED" = 0 ]; then
  log "PASS"
  exit 0
fi
log "FAIL"
exit 1
