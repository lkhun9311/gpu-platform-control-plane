#!/usr/bin/env bash
# Rehearses the GPU study on a throwaway kind cluster with simulated GPUs, a CPU trainer and made-up GPU readings.
# It shows that the apparatus works, and nothing it prints is a result.
#
# Usage: OUT=<new directory> TRAIN_CPU_IMAGE=<local image with python and torch> hack/sched-policy/gpu/rehearse-kind.sh
#   SCHED_SHAPE=2x4    four simulated GPUs on each worker instead of one
#   SCHED_ARMS="..."   only these arms, once each; every registered cell otherwise
#   SCHED_WORK_S=80    the seconds a borrower trains
#   KEEP=1             leaves the cluster up
set -euo pipefail
cd "$(dirname "$0")/../../.."
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh
: "${OUT:?set OUT to a new directory for the evidence}" "${TRAIN_CPU_IMAGE:?name a local CPU image with torch}"
[ ! -e "$OUT" ] || { echo "rehearse-kind.sh: $OUT exists" >&2; exit 2; }
CLUSTER=${CLUSTER:-sched-gpu}
SCHED_SHAPE=${SCHED_SHAPE:-2x1}
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0}
SIM=gpu-simulator:sched-gpu
HUB=sched-hub-python:rehearsal
mkdir -p "$OUT"
LOG=$OUT/setup.log
MARK=$OUT/kind-owner
k() { kubectl --context "kind-$CLUSTER" "$@"; }
die() { echo "rehearse-kind.sh: $*" >&2; tail -n 15 "$LOG" >&2; exit 1; }
finish() {
  local rc=$?
  [ "${KEEP:-}" = 1 ] || ko_delete "$CLUSTER" "$MARK" >>"$LOG" 2>&1 || echo "rehearse-kind.sh: the cluster $CLUSTER could not be deleted, see $LOG" >&2
  exit "$rc"
}
docker image inspect "$TRAIN_CPU_IMAGE" >>"$LOG" 2>&1 || die "there is no local image $TRAIN_CPU_IMAGE"
# Given a label and with it a manifest of its own, because kind cannot load an official image that brings its attestation along.
printf 'FROM python:3.12-slim\nLABEL purpose=sched-hub-rehearsal\n' | docker build -q --provenance=false -t "$HUB" - >>"$LOG" 2>&1 || die "the hub's image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=$SIM >>"$LOG" 2>&1 || die "simulator image"
trap finish EXIT
ko_create "$CLUSTER" "$MARK" --image "$NODE_IMAGE" --config hack/sched-policy/gpu/kind.yaml --wait 120s >>"$LOG" 2>&1 || die "kind create"
kind load docker-image "$SIM" "$HUB" "$TRAIN_CPU_IMAGE" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load"
k create namespace gpu-sim >>"$LOG" 2>&1
sed -e 's/namespace: system/namespace: gpu-sim/' -e "s#image: gpu-simulator:latest#image: $SIM\n        imagePullPolicy: Never#" \
  -e "s/value: \"1\"/value: \"${SCHED_SHAPE#*x}\"/" config/device-plugin/daemonset.yaml | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
# With the configuration the EKS cluster gets and not the release's own, which counts CPU and memory against a queue and admits none of these jobs.
# Applied until it takes, as Argo CD does there, because the flavor in it is refused until its definition and webhook answer.
for i in $(seq 30); do
  kustomize build config/kueue-controller 2>>"$LOG" | k apply --server-side -f - >>"$LOG" 2>&1 && break
  [ "$i" -lt 30 ] || die "kueue"
  sleep 5
done
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
k -n gpu-sim rollout status ds/gpu-simulator --timeout=120s >>"$LOG" 2>&1 || die "device plugin rollout"
# The webhook answers a little after the rollout does.
for _ in $(seq 30); do
  k create --dry-run=server -f - >/dev/null 2>>"$LOG" <<<'{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ResourceFlavor","metadata":{"name":"probe"}}' && break
  sleep 2
done
export CONTEXT=kind-$CLUSTER SCHED_SHAPE SCHED_REHEARSAL=1 SCHED_IMAGE=$TRAIN_CPU_IMAGE SCHED_HUB_IMAGE=$HUB SCHED_MODEL=cpu
export SCHED_WORK_S=${SCHED_WORK_S:-80} DEADLINE=$(($(date +%s) + 6 * 3600)) SCHED_ARMS=${SCHED_ARMS:-}
OUT=$OUT/study hack/sched-policy/gpu/run.sh prepare || die "prepare"
rc=0
OUT=$OUT/study hack/sched-policy/gpu/run.sh run || rc=$?
echo "rehearse-kind.sh: exit $rc, evidence in $OUT/study"
exit "$rc"
