#!/usr/bin/env bash
# The free rehearsal of the serving failover study: the same run.sh and score.py on kind, before any card is bought.
#
#   flock ~/workspace/temp/tmp-disk/kind.lock bash hack/serving-failover/rehearse-kind.sh [out-dir]
#
# It builds kind cluster `failover` (context kind-failover) from this tree: two nodes, each advertising one simulated
# nvidia.com/gpu from gpu-simulator, whose fake DCGM answers injection and readback over HTTP in place of dcgmi.
# The engine is the benchharness stub behind the real gateway and the real operator, so what this exercises is the
# control logic (detect, taint, evict or surge, reschedule, clear, return), the runner and the scorer.
# It runs the study twice: once stopped by a signal while an engine is frozen, and once whole.
# After each it compares the cluster with a snapshot taken before, so a change the runner did not put back fails it.
# The cluster starts as the EKS one does: a GitOps engine on one card, a quota of one GPU, and a node with no NodeHealth.
# It measures no GPU, no vLLM cold start and no DCGM: the scorer labels it REHEARSAL from the recorded mode, and no
# number from it is a result.
# It deletes the cluster at the end (KEEP=1 keeps it), and refuses to start when a cluster named failover exists.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
# The cluster is created and deleted through kind-owned.
# A cluster another run made under the same name, or took in the gap after the check below, is then never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2
CLUSTER=failover
CONTEXT=kind-$CLUSTER
TAG=failover
SYS=gpu-platform-control-plane-system
OUT=$(realpath -m -- "${1:-hack/serving-failover/rehearsals/$(date -u +%Y%m%dT%H%M%SZ)}")
[[ ! -e "$OUT" ]] || { echo "$OUT exists" >&2; exit 1; }
mkdir -p "$OUT" || exit 1
LOG=$OUT/rehearsal.log
CLIENT_IMAGE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
log() { printf '%s  %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG" >&2; }
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
cleanup() {
  [[ "${KEEP:-0}" == 1 ]] && { log "KEEP=1: leaving $CLUSTER"; return; }
  ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 && log "deleted $CLUSTER" || log "could not delete $CLUSTER"
}
trap cleanup EXIT
die() {
  log "REHEARSAL VOID: $*"
  echo "$*" >"$OUT/VOID"
  { k get pods -A -o wide; k get events -A --sort-by=.lastTimestamp | tail -80; } >"$OUT/failure-state.txt" 2>&1
  exit 1
}

for t in docker kind kubectl python3 go; do command -v "$t" >/dev/null || die "missing $t"; done
grep -qx "$CLUSTER" <<<"$(kind get clusters 2>>"$LOG")" && die "a cluster named $CLUSTER exists; this rehearsal deletes only its own"

log "images"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "stub image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
docker pull --platform linux/amd64 "$CLIENT_IMAGE" >>"$LOG" 2>&1 || die "pull the client image"
# Tagged as pulled, the image can keep its base's attestation, which containerd refuses to import into a node.
# A build with a layer of metadata of its own writes one plain image.
printf 'FROM %s\nLABEL purpose=failover-client\n' "$CLIENT_IMAGE" | docker build --provenance=false --sbom=false -q -t failover-client:$TAG - >>"$LOG" 2>&1 || die "build the client image"

log "cluster"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --config hack/serving-failover/kind-config.yaml >>"$LOG" 2>&1 || die "kind create"
# Single-platform archives: kind's import of a multi-platform index fails on a platform it was never given.
for img in controller:$TAG gpu-simulator:$TAG benchharness:$TAG gateway:$TAG failover-client:$TAG; do
  docker save --platform linux/amd64 -o "$OUT/image.tar" "$img" >>"$LOG" 2>&1 || die "save $img"
  kind load image-archive "$OUT/image.tar" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $img"
  rm -f "$OUT/image.tar"
done
k taint node "$CLUSTER-control-plane" node-role.kubernetes.io/control-plane:NoSchedule- >>"$LOG" 2>&1 || die "untaint the control-plane"

log "Kueue, CRDs and the operator"
k apply --server-side -f config/kueue-controller/manifests.yaml >>"$LOG" 2>&1 || die "kueue"
kubectl --context "$CONTEXT" -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
kubectl kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
# Kueue's Deployment reads Available before its webhook Service has an endpoint, and the webhook intercepts every
# Deployment, so the operator's apply is retried until the webhook answers (rehearsal 3 was voided by exactly this).
applied=0
for _ in $(seq 30); do
  if kubectl kustomize config/operator | k apply --server-side -f - >>"$LOG" 2>&1; then applied=1; break; fi
  sleep 4
done
[[ "$applied" == 1 ]] || die "operator"
OP=$(k -n "$SYS" get deploy -l control-plane=controller-manager -o name)
k -n "$SYS" set image "$OP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$SYS" patch "$OP" --type json -p '[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 || die "operator pull policy"

log "simulated devices with their fake DCGM"
kubectl kustomize config/device-plugin | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
k -n "$SYS" set image ds/gpu-simulator "*=gpu-simulator:$TAG" >>"$LOG" 2>&1 || die "simulator image"
k -n "$SYS" patch ds/gpu-simulator --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"},
  {"op":"add","path":"/spec/template/spec/containers/0/env/-","value":{"name":"FAKE_DCGM_ADDR","value":":9400"}},
  {"op":"add","path":"/spec/template/spec/containers/0/env/-","value":{"name":"NODE_NAME","valueFrom":{"fieldRef":{"fieldPath":"spec.nodeName"}}}}
]' >>"$LOG" 2>&1 || die "simulator fake DCGM"
kubectl --context "$CONTEXT" -n "$SYS" rollout status ds/gpu-simulator --timeout=180s >>"$LOG" 2>&1 || die "simulator rollout"
for n in $(k get nodes -o name); do
  for _ in $(seq 60); do [[ "$(k get "$n" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}')" == 1 ]] && break; sleep 2; done
  [[ "$(k get "$n" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}')" == 1 ]] || die "$n does not advertise one GPU"
done

log "gateway, tenant namespace and NodeHealths"
kubectl kustomize config/gateway-kind | k apply -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$SYS" set image deploy -l app.kubernetes.io/component=gateway "*=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
k -n "$SYS" create secret generic gateway-api-keys --from-literal=placeholder=nobody >>"$LOG" 2>&1 || die "key secret"
GW=$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')
kubectl --context "$CONTEXT" -n "$SYS" rollout status "deploy/$GW" --timeout=240s >>"$LOG" 2>&1 || die "gateway rollout"
k create namespace failover >>"$LOG" 2>&1 || die "namespace failover"
# The gateway answers a tenant only through its policy, so the rehearsal's tenant needs one.
# No training quota, so the serving Pods carry no Kueue queue and gpuCount alone limits them; the runner raises it to 2.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "policy for failover"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: failover-quota}
spec:
  tenant: failover
  targetNamespace: failover
  gpuClass: a10g
  limits: {gpuCount: 1}
  trainingQuota: false
  rateLimit: {requestsPerMinute: 600000, burst: 10000}
EOF
# One node only: the runner makes the other's, and must remove that one and leave this one.
n=$CLUSTER-control-plane
k apply -f - >>"$LOG" 2>&1 <<EOF || die "NodeHealth for $n"
apiVersion: platform.lkhun9311.github.io/v1
kind: NodeHealth
metadata: {name: nh-$n}
spec: {nodeName: $n}
EOF
# The engine a GitOps sync would have left on one of the cards.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "the GitOps engine"
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: gitops-engine, namespace: failover, labels: {argocd.argoproj.io/instance: gpu-platform-serving}}
spec:
  model: {name: gitops, storageUri: "stub://gitops"}
  image: benchharness:$TAG
  gpuCount: 1
  replicas: 1
  port: 8090
EOF
gitops_ready() {
  for _ in $(seq 60); do
    [[ "$(k -n failover get deploy gitops-engine -o jsonpath='{.status.readyReplicas}' 2>>"$LOG")" == 1 ]] && return 0
    sleep 3
  done
  return 1
}
gitops_ready || die "the GitOps engine is not Ready"

log "CPU preflight"
# The session runs the same checks before it buys a card, so the rehearsal runs them first, against the image it loaded.
TARGET=kind CONTEXT=$CONTEXT OPERATOR_IMAGE=controller:$TAG CLIENT_IMAGE=failover-client:$TAG DEADLINE=$(($(date +%s) + 1800)) \
  bash hack/serving-failover/preflight-cpu.sh "$OUT/preflight" || die "CPU preflight: $(head -1 "$OUT/preflight/FAILED" 2>/dev/null || echo 'no reason recorded')"

log "runner"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_files=$(git status --porcelain -- cmd internal api hack/serving-failover | wc -l)"
  echo "kind=$(kind version)"
} >"$OUT/provenance.txt"
# snapshot FILE: everything the runner may change, by identity and content; a Secret's keys are hashed.
snapshot() {
  k get nodes,namespaces,nodehealths,gpuquotapolicies,clusterroles,clusterrolebindings,inferencedeployments,deployments,services,configmaps,secrets -A -o json 2>>"$LOG" |
    python3 -I -c '
import hashlib, json, sys
rows = []
for i in json.load(sys.stdin)["items"]:
    m, spec = i["metadata"], i.get("spec") or {}
    if i["kind"] == "Node":
        spec = {"taints": spec.get("taints")}
    data = hashlib.sha256(json.dumps(i.get("data"), sort_keys=True).encode()).hexdigest()[:12]
    rows.append(json.dumps([i["kind"], m.get("namespace"), m["name"], m["uid"], spec, data], sort_keys=True))
print("\n".join(sorted(rows)))' >"$1" && [[ -s "$1" ]]
}
# restored NAME: the cluster is as it was before the first run, and no object carries a run's label.
restored() {
  kubectl --context "$CONTEXT" wait --for=delete namespace/failover-client --timeout=180s >>"$LOG" 2>&1 || die "$1: the client's namespace is still there"
  gitops_ready || die "$1: the GitOps engine did not come back"
  kubectl --context "$CONTEXT" -n "$SYS" rollout status "$OP" --timeout=240s >>"$LOG" 2>&1 || die "$1: the operator did not come back"
  snapshot "$OUT/after-$1.txt" || die "$1: snapshot"
  diff "$OUT/before.txt" "$OUT/after-$1.txt" >"$OUT/diff-$1.txt" || die "$1: the cluster is not as it was; see diff-$1.txt"
  [[ ! -e "$OUT/$1/CLEANUP-INCOMPLETE" ]] || die "$1: $(cat "$OUT/$1/CLEANUP-INCOMPLETE")"
  [[ -z "$(find "$OUT/$1/saved" -name 'change-*')" ]] || die "$1: the journal still holds changes"
  log "$1: the cluster is as it was before the run"
}
# An array and not a function, so the runner started in the background is the very process the signal is sent to.
RUN=(env TARGET=kind CONTEXT="$CONTEXT" DEADLINE=$(($(date +%s) + 8 * 3600)) STUB_IMAGE="benchharness:$TAG" CLIENT_IMAGE="failover-client:$TAG"
  WINDOW="${WINDOW:-360}")
snapshot "$OUT/before.txt" || die "snapshot"

log "a run stopped by a signal while its engine is frozen"
"${RUN[@]}" ARMS=K1 bash hack/serving-failover/run.sh "$OUT/interrupted" >>"$LOG" 2>&1 &
RUNNER=$!
for _ in $(seq 400); do
  grep -qs $'\t230\t79$' "$OUT/interrupted/saved/injections.tsv" && break
  kill -0 "$RUNNER" 2>/dev/null || break
  sleep 3
done
grep -qs $'\t230\t79$' "$OUT/interrupted/saved/injections.tsv" || die "the interrupted run never injected its fault"
sleep 5
kill -TERM "$RUNNER"
wait "$RUNNER"
rc=$?
[[ "$rc" == 143 ]] || die "the interrupted run exited $rc, not 143"
restored interrupted

log "the whole study"
"${RUN[@]}" bash hack/serving-failover/run.sh "$OUT/run"
rc=$?
restored run
log "runner exit $rc; verdict: $(head -1 "$OUT/run/verdict.txt" 2>/dev/null || echo none)"
# The runner accepts whatever the platform did; a rehearsal does not.
grep -qx '  checks: all held' "$OUT/run/verdict.txt" || die "something that should have held did not: $(grep '^  checks:' "$OUT/run/verdict.txt")"
exit "$rc"
