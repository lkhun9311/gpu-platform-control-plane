#!/usr/bin/env bash
# Runs the scheduling policy study on a throwaway kind cluster (issue 1011).
# Registration: docs/superpowers/specs/2026-12-24-scheduling-policies-design.md
#
# Usage: OUT=ex/sched-policy-<time> hack/sched-policy/run.sh [POLICY ...]     (default: every policy, then the strict controls)
# Each policy gets a restarted Kueue with fair sharing on or off, its own queues, and every segment of the arrivals.
# KEEP=1 leaves the cluster up, and SEGMENTS="name ..." replays only those.
# KUEUE_IMAGE=<local image> replaces the release's controller image, for defect.sh alone: the study's results are the release's.
set -euo pipefail
cd "$(dirname "$0")/../.."
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh
: "${OUT:?set OUT to a new directory for the evidence}"
[ ! -e "$OUT" ] || { echo "run.sh: $OUT exists" >&2; exit 2; }
CLUSTER=${CLUSTER:-sched-policy}
CONTEXT=kind-$CLUSTER
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0}
SIM=gpu-simulator:sched-policy
WORK=sched-policy-work:1
mkdir -p "$OUT"
LOG=$OUT/setup.log
MARK=$OUT/kind-owner
k() { kubectl --context "$CONTEXT" "$@"; }
die() { echo "run.sh: $*" >&2; tail -n 15 "$LOG" >&2; exit 1; }
finish() {
  local rc=$?
  [ "${KEEP:-}" = 1 ] || ko_delete "$CLUSTER" "$MARK" >>"$LOG" 2>&1 || echo "run.sh: the cluster $CLUSTER could not be deleted, see $LOG" >&2
  exit "$rc"
}
if [ $# = 0 ]; then set -- quota fair topology both quota-strict topology-strict; fi

{
  echo "commit=$(git rev-parse HEAD) dirty=$(git status --porcelain | wc -l)"
  echo "node_image=$NODE_IMAGE"
  echo "kueue=$(grep -om1 'registry.k8s.io/kueue/kueue:[^ ]*' config/kueue-controller/manifests.yaml)"
  [ -z "${KUEUE_IMAGE:-}" ] || echo "kueue_replaced_by=$KUEUE_IMAGE $(docker image inspect -f '{{.Id}}' "$KUEUE_IMAGE")"
  echo "policies=$*"
} >"$OUT/provenance.txt"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=$SIM >>"$LOG" 2>&1 || die "simulator image"
printf 'FROM alpine:3\n' | docker build -q -t "$WORK" - >>"$LOG" 2>&1 || die "work image"
trap finish EXIT
ko_create "$CLUSTER" "$MARK" --image "$NODE_IMAGE" --config hack/sched-policy/kind.yaml --wait 120s >>"$LOG" 2>&1 || die "kind create"
kind load docker-image "$SIM" "$WORK" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load"

k create namespace gpu-sim >>"$LOG" 2>&1
sed -e 's/namespace: system/namespace: gpu-sim/' -e "s#image: gpu-simulator:latest#image: $SIM\n        imagePullPolicy: Never#" \
  -e 's/value: "1"/value: "4"/' config/device-plugin/daemonset.yaml | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
k apply --server-side -f config/kueue-controller/manifests.yaml >>"$LOG" 2>&1 || die "kueue"
if [ -n "${KUEUE_IMAGE:-}" ]; then
  kind load docker-image "$KUEUE_IMAGE" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load the replaced kueue"
  # IfNotPresent, or the kubelet would ask a registry for an image that only this machine has.
  k -n kueue-system patch deploy kueue-controller-manager --type=strategic -p \
    "{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"manager\",\"image\":\"$KUEUE_IMAGE\",\"imagePullPolicy\":\"IfNotPresent\"}]}}}}" >>"$LOG" 2>&1 || die "replace kueue"
fi
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
for t in x y; do k create namespace "tenant-$t" >>"$LOG" 2>&1 || die "namespace"; done
gpus=
for _ in $(seq 60); do
  gpus=$(k get nodes -l card-type -o jsonpath='{range .items[*]}{.metadata.labels.rack}={.status.allocatable.nvidia\.com/gpu} {end}')
  [ "$gpus" = "a-r1=4 a-r2=4 b-r1=4 b-r2=4 " ] && break
  sleep 2
done
[ "$gpus" = "a-r1=4 a-r2=4 b-r1=4 b-r2=4 " ] || die "the workers advertise '$gpus'"
echo "cards=$gpus" >>"$OUT/provenance.txt"

base=$(k -n kueue-system get configmap kueue-manager-config -o jsonpath='{.data.controller_manager_config\.yaml}')
for policy in "$@"; do
  config=$base
  # The section's presence is the switch in this configuration version, and the strategies are its documented default.
  case $policy in fair | both) config+=$'\nfairSharing:\n  preemptionStrategies: [LessThanOrEqualToFinalShare, LessThanInitialShare]' ;; esac
  mkdir -p "$OUT/config"
  printf '%s\n' "$config" >"$OUT/config/$policy.yaml"
  k -n kueue-system create configmap kueue-manager-config --from-file=controller_manager_config.yaml="$OUT/config/$policy.yaml" --dry-run=client -o yaml |
    k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "configure kueue for $policy"
  k -n kueue-system rollout restart deploy/kueue-controller-manager >>"$LOG" 2>&1
  k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue restart for $policy"
  # The webhook answers a little after the rollout does, and the first create of a policy would meet a refused connection.
  for _ in $(seq 30); do
    k create --dry-run=server -f - >/dev/null 2>>"$LOG" <<<'{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ResourceFlavor","metadata":{"name":"probe"}}' && break
    sleep 2
  done
  # shellcheck disable=SC2086  # the segment names are separate words on purpose
  python3 hack/sched-policy/replay.py "$CONTEXT" "$policy" "$OUT/$policy" "$WORK" ${SEGMENTS:-}
  k -n kueue-system logs deploy/kueue-controller-manager >"$OUT/$policy/kueue.log" 2>>"$LOG" || true
done
