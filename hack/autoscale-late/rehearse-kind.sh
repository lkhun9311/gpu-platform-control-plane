#!/usr/bin/env bash
# Rehearses the late-autoscaling study on a throwaway kind cluster with stub engines and simulated GPUs.
# It shows that the apparatus works, and nothing it prints is a result.
#
# Usage: OUT=<new directory> hack/autoscale-late/rehearse-kind.sh
#   LATE_REHEARSAL_REPS=3   every repetition instead of one
#   KEEP=1                  leaves the cluster up
#
# What runs as on EKS: the operator's autoscaler and drain, the gateway, Kueue with the repository's configuration, the taints, the client,
# the starts, the plan made from them, the order of the cells, the watchers and the scorer.
# What is replaced: the engine, by a stub that is Ready 15 s after its start and serves about 8 requests a second; the GPUs; and the node group,
# by a node that is stopped and started again.
# The stub is Ready before three liveness probes can fail, because the platform gives an engine that is not vLLM no startup probe.
# The stub's log has no engine phases and its image is on every node, so those parts of a start are tested only against real logs.
set -euo pipefail
cd "$(dirname "$0")/../.."
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh
: "${OUT:?set OUT to a new directory for the evidence}"
[ ! -e "$OUT" ] || { echo "rehearse-kind.sh: $OUT exists" >&2; exit 2; }
CLUSTER=${CLUSTER:-late-scaling}
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0}
SYS=gpu-platform-control-plane-system
TAG=late-scaling
CLIENT=late-client-python:rehearsal
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/setup.log
MARK=$OUT/kind-owner
CTX=kind-$CLUSTER
k() { kubectl --context "$CTX" "$@"; }
die() { echo "rehearse-kind.sh: $*" >&2; tail -n 15 "$LOG" >&2; exit 1; }
finish() {
  local rc=$?
  if [ "$rc" != 0 ]; then k get pods -A -o wide >"$OUT/pods-at-the-end.txt" 2>&1 || true; fi
  [ "${KEEP:-}" = 1 ] || ko_delete "$CLUSTER" "$MARK" >>"$LOG" 2>&1 || echo "rehearse-kind.sh: the cluster $CLUSTER could not be deleted, see $LOG" >&2
  exit "$rc"
}
# Given a label and with it a manifest of its own, because kind cannot load an official image that brings its attestation along.
printf 'FROM python:3.12-slim\nLABEL purpose=late-client-rehearsal\n' | docker build -q --provenance=false -t "$CLIENT" - >>"$LOG" 2>&1 || die "the client's image"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "stub image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"
trap finish EXIT
ko_create "$CLUSTER" "$MARK" --image "$NODE_IMAGE" --config hack/autoscale-late/kind.yaml --wait 180s >>"$LOG" 2>&1 || die "kind create"
kind load docker-image controller:$TAG gateway:$TAG benchharness:$TAG gpu-simulator:$TAG "$CLIENT" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load"
k create namespace gpu-sim >>"$LOG" 2>&1
sed -e 's/namespace: system/namespace: gpu-sim/' -e "s#image: gpu-simulator:latest#image: gpu-simulator:$TAG\n        imagePullPolicy: Never#" \
  config/device-plugin/daemonset.yaml | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
# The simulator would advertise a GPU on every node, and only the two of the node group have one on EKS.
k -n gpu-sim patch ds gpu-simulator --type merge -p '{"spec":{"template":{"spec":{"nodeSelector":{"platform.lkhun9311.github.io/train":"true"}}}}}' >>"$LOG" 2>&1 || die "device plugin's nodes"
# Applied until it takes, as Argo CD does on EKS, because the flavor in it is refused until its definition and webhook answer.
for i in $(seq 30); do
  kustomize build config/kueue-controller 2>>"$LOG" | k apply --server-side -f - >>"$LOG" 2>&1 && break
  [ "$i" -lt 30 ] || die "kueue"
  sleep 5
done
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
kubectl kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
kubectl kustomize config/operator | k apply --server-side -f - >>"$LOG" 2>&1 || die "operator"
dep=$(k -n $SYS get deploy -l control-plane=controller-manager -o name)
k -n $SYS set image "$dep" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
kubectl kustomize config/gateway | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
k -n $SYS create secret generic gateway-api-keys --from-literal=seed-key=serve-a >>"$LOG" 2>&1 || die "api keys"
k -n $SYS set image deploy/gateway gateway=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
for d in "$dep" deploy/gateway; do k -n $SYS rollout status "$d" --timeout=240s >>"$LOG" 2>&1 || die "$d rollout"; done
k create namespace serve-a >>"$LOG" 2>&1 || die "serve-a"
k apply -f config/serving/gpuquotapolicy.yaml >>"$LOG" 2>&1 || die "serve-a's quota"
k -n gpu-sim rollout status ds/gpu-simulator --timeout=120s >>"$LOG" 2>&1 || die "device plugin rollout"

# The stand-in keeps the engine's name, namespace, served name, scaling and GPU; only what a CPU can run differs.
# 32 at once for 128 tokens of 30 ms is 8.3 requests a second, about what the A10G served while overloaded.
python3 - $TAG >"$OUT/engine.yaml" <<'PY' || die "the stand-in engine"
import sys, yaml
d = yaml.safe_load(open("hack/autoscale-late/engine.yaml"))
s = d["spec"]
s["model"]["storageUri"] = "stub://profile?tokens=128&length=request&ttft-ms=20&itl-ms=30&max-running=32&ready-after-ms=15000&finish-reasons=on&metrics=on&usage=request"
s["image"] = f"benchharness:{sys.argv[1]}"
# The operator passes a generic server no port flag, and the stub listens on its own default.
s["port"] = 8090
s.pop("engine")
s.pop("gpuClass")
print(yaml.safe_dump(d))
PY
export CONTEXT=$CTX LATE_REHEARSAL=1 LATE_REHEARSAL_REPS=${LATE_REHEARSAL_REPS:-1} LATE_ENGINE=$OUT/engine.yaml LATE_CLIENT_IMAGE=$CLIENT LATE_ENGINE_WAIT_S=600
export LATE_NODES=hack/autoscale-late/kind-nodes.sh KIND_MARK=$MARK NODE_STATE=$OUT/node-away DEADLINE=$(($(date +%s) + 8 * 3600))
OUT=$OUT/study hack/autoscale-late/run.sh prepare || die "prepare"
rc=0
OUT=$OUT/study hack/autoscale-late/run.sh run || rc=$?
echo "rehearse-kind.sh: exit $rc, evidence in $OUT/study"
exit "$rc"
