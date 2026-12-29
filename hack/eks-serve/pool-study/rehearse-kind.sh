#!/usr/bin/env bash
# Rehearses the pooled-against-dedicated runner on a throwaway kind cluster against four stub engines, two live at a time.
#
#   flock ~/workspace/temp/tmp-disk/kind.lock hack/eks-serve/pool-study/rehearse-kind.sh   # build, run six cells, score, delete
#   hack/eks-serve/pool-study/rehearse-kind.sh set-arm ARM    # used by run.sh during a rehearsal; not for operators
#   hack/eks-serve/pool-study/rehearse-kind.sh write-status   # likewise
#
# What it exercises: the four InferenceDeployments the operator renders, the tenants' policies recreated per arm, the
# gateway resolving each tenant's backends in its policy's namespace under LeastQueue, fresh engines and gateway per
# cell, warm-ups, the collector replaying the three frozen two-tenant traces in full, export, hashing, the per-cell row
# checks and the scorer.
# What it fakes, and so does not exercise: vLLM and its arguments, which the runner checks only on EKS; the operator,
# which renders the engines and is then stopped, so this script scales the stub Deployments and writes EngineInForce.
# A rehearsal's latencies are the stub's, so its verdict is never a result.
set -euo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../../lib/kind-owned.sh" || exit 2

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
CLUSTER="${KIND_CLUSTER:-poolstudy}"
CONTEXT=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
TAG="$CLUSTER"
KUEUE_VERSION=v0.18.3
# The stub answers each request's own max_tokens after 80 ms and 20 ms a token, the hold-cap rehearsal's figures, and
# runs at most 64 at once as --max-num-seqs does, so the idle gauges the runner reads exist.
STUB_ARGS="--port=8000 --metrics --tokens-from-request --ttft-ms=80 --itl-ms=20 --stub-max-running=64 --no-enable-prefix-caching --max-num-batched-tokens=512"
ENGINES="pool-premium/qwen-premium pool-contender/qwen-contender pool-shared/qwen-a pool-shared/qwen-b"
declare -A ARM_ENGINES=([Dedicated2]="pool-premium/qwen-premium pool-contender/qwen-contender" [Pooled2]="pool-shared/qwen-a pool-shared/qwen-b")

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
dep_of() { k -n "${1%%/*}" get deploy -l "app.kubernetes.io/instance=${1##*/}" -o jsonpath='{.items[0].metadata.name}'; }

# set_arm ARM does what the operator would for the runner's replica changes: the other arm's stubs to zero, waited out,
# and the arm's to one, or their Pods replaced when already at one.
set_arm() {
  local arm=$1 e dep
  for e in $ENGINES; do
    [[ " ${ARM_ENGINES[$arm]} " == *" $e "* ]] && continue
    dep="$(dep_of "$e")" || return 1
    k -n "${e%%/*}" scale deploy "$dep" --replicas=0 || return 1
    k -n "${e%%/*}" wait --for=delete pod -l "app.kubernetes.io/instance=${e##*/}" --timeout=180s || return 1
  done
  for e in ${ARM_ENGINES[$arm]}; do
    dep="$(dep_of "$e")" || return 1
    if [[ "$(k -n "${e%%/*}" get deploy "$dep" -o jsonpath='{.spec.replicas}')" == 1 ]]; then
      k -n "${e%%/*}" delete pod -l "app.kubernetes.io/instance=${e##*/}" --wait=false || return 1
    else
      k -n "${e%%/*}" scale deploy "$dep" --replicas=1 || return 1
    fi
  done
}

# write_status writes what the stopped operator would: EngineInForce True for each engine's current generation.
write_status() {
  local e gen now
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  for e in $ENGINES; do
    gen="$(k -n "${e%%/*}" get inferencedeployment "${e##*/}" -o jsonpath='{.metadata.generation}')"
    k -n "${e%%/*}" patch inferencedeployment "${e##*/}" --subresource=status --type merge -p "{\"status\":{
      \"conditions\":[{\"type\":\"EngineInForce\",\"status\":\"True\",\"reason\":\"RenderedEngineInForce\",
        \"message\":\"written by the rehearsal for the stub engine\",\"observedGeneration\":$gen,\"lastTransitionTime\":\"$now\"}]}}"
  done
}

case "${1:-}" in
  set-arm) set_arm "$2"; exit ;;
  write-status) write_status; exit ;;
esac

EXDIR="${EXDIR:-${TMPDIR:-/tmp}/pool-study-rehearsal-$(date -u +%Y%m%dT%H%M%SZ)}"
mkdir -p "$EXDIR"
LOG="$EXDIR/rehearsal.log"
log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG"; }
die() {
  log "REHEARSAL FAILED at: $*"
  exit 1
}
cleanup() {
  [[ "${KEEP:-0}" == 1 ]] && { log "KEEP=1: leaving $CLUSTER"; return; }
  if ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; then log "deleted $CLUSTER"; else log "could not delete $CLUSTER"; fi
}
trap cleanup EXIT

export PATH="$REPO/bin:$PATH"
command -v kustomize >/dev/null || (cd "$REPO" && make kustomize >>"$LOG" 2>&1) || die "kustomize"
cd "$REPO"
log "images"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "stub image"

log "cluster"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --config hack/kind-config.yaml >>"$LOG" 2>&1 || die "kind create"
if [[ -n "${CPUSET:-}" ]]; then
  for node in $(kind get nodes --name "$CLUSTER"); do
    docker update --cpuset-cpus "$CPUSET" "$node" >>"$LOG" 2>&1 || die "pin $node to CPUs $CPUSET"
  done
fi
for img in controller:$TAG gateway:$TAG gpu-simulator:$TAG benchharness:$TAG; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $img"
done
k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
kustomize build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
for _ in $(seq 1 20); do kustomize build config/operator | k apply --server-side -f - >>"$LOG" 2>&1 && break; sleep 3; done
OP="$(k -n "$SYS" get deploy -o name | grep controller-manager | head -1)"
[[ -n "$OP" ]] || die "no operator Deployment"
k -n "$SYS" set image "$OP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$SYS" rollout status "$OP" --timeout=240s >>"$LOG" 2>&1 || die "operator rollout"
kustomize build config/device-plugin | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
k -n "$SYS" set image ds/gpu-simulator "*=gpu-simulator:$TAG" >>"$LOG" 2>&1 || die "simulator image"
k -n "$SYS" patch ds/gpu-simulator --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 || die "simulator pull policy"
k -n "$SYS" set env ds/gpu-simulator FAKE_GPU_COUNT=1 >>"$LOG" 2>&1 || die "simulator count"
k -n "$SYS" rollout status ds/gpu-simulator --timeout=180s >>"$LOG" 2>&1 || die "simulator rollout"

log "gateway"
kustomize build config/gateway-kind | k apply -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$SYS" set image deploy -l app.kubernetes.io/component=gateway "*=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
k -n "$SYS" create secret generic gateway-api-keys --from-literal=placeholder=nobody >>"$LOG" 2>&1 || die "key secret"
GW_DEP="$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')"
k -n "$SYS" rollout status "deploy/$GW_DEP" --timeout=240s >>"$LOG" 2>&1 || die "gateway rollout"

log "study objects, rendered by the operator and then pointed at the stub"
for _ in $(seq 1 20); do k apply -f "$HERE/study.yaml" >>"$LOG" 2>&1 && break; sleep 3; done
for e in $ENGINES; do
  for _ in $(seq 1 60); do [[ -n "$(k -n "${e%%/*}" get deploy -l "app.kubernetes.io/instance=${e##*/}" -o name 2>>"$LOG")" ]] && break; sleep 2; done
  [[ -n "$(dep_of "$e")" ]] || die "the operator rendered no Deployment for $e"
done
k -n "$SYS" scale "$OP" --replicas=0 >>"$LOG" 2>&1 || die "stop the operator"
k -n "$SYS" wait --for=delete pod -l control-plane=controller-manager --timeout=120s >>"$LOG" 2>&1 || true
patch="$(python3 -c '
import json, sys
print(json.dumps([
    {"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": "benchharness:" + sys.argv[1]},
    {"op": "replace", "path": "/spec/template/spec/containers/0/imagePullPolicy", "value": "IfNotPresent"},
    {"op": "replace", "path": "/spec/template/spec/containers/0/command", "value": ["/benchharness", "stub-serve"]},
    {"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": sys.argv[2].split()},
]))' "$TAG" "$STUB_ARGS")"
for e in $ENGINES; do
  dep="$(dep_of "$e")"
  k -n "${e%%/*}" get deploy "$dep" -o yaml >"$EXDIR/engine-${e##*/}-as-rendered.yaml"
  k -n "${e%%/*}" patch deploy "$dep" --type json -p "$patch" >>"$LOG" 2>&1 || die "point $e at the stub"
done
# The rendered affinity asks for a g5 node marked for GPU work; the workers are made one only after the stubs replaced
# the rendered template, so no rendered Pod starts pulling the vLLM image.
for w in $(k get nodes -o name | grep worker); do
  k label "$w" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite >>"$LOG" 2>&1 || die "label $w"
done
write_status >>"$LOG" 2>&1 || die "status"

log "runner"
export CONTEXT EXDIR STUDY_REHEARSAL=1 STUDY_DEADLINE=$(($(date +%s) + 4 * 3600)) WAIT_ENGINE=300 FIRST_START=600
if ! "$HERE/run.sh"; then
  die "runner stopped: $(cat "$EXDIR/pool-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
fi
log "runner finished"
verdict="$(head -1 "$EXDIR/pool-study/verdict.txt" 2>/dev/null || true)"
[[ "$verdict" == verdict:* ]] || die "the scorer produced no verdict"
log "$verdict (stub engines: a rehearsal, not a result)"
