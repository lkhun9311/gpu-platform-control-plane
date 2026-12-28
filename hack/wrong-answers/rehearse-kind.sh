#!/usr/bin/env bash
# Rehearses the wrong-answers study on a kind cluster of its own, with stub engines whose answers name their model (issue 1128).
#
# Usage: OUT=<new directory> hack/wrong-answers/rehearse-kind.sh
#   CLUSTER               the cluster to create and delete (default wrong-answers)
#   KEEP=1                leaves the cluster
#   WRONG_REHEARSAL_REPS  repetitions (default 1)
#
# It shows that the control API, the gateway and the tenant's key work together, that every fault happens and that every cell is decided.
# It runs no GPU and no vLLM; the rollout is a surge, as on EKS, because that is what the operator renders for a generic container.
# So none of its times is a result, and the scorer says so on its last line but one.
set -euo pipefail
cd "$(dirname "$0")/../.."
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh
: "${OUT:?set OUT to a new directory for the evidence}"
[ ! -e "$OUT" ] || { echo "rehearse-kind.sh: $OUT exists" >&2; exit 2; }
CLUSTER=${CLUSTER:-wrong-answers}
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0}
CERT_MANAGER_VERSION=v1.17.0
SYS=gpu-platform-control-plane-system
TAG=wrong-answers
CLIENT=wrong-client-python:rehearsal
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/setup.log
MARK=$OUT/kind-owner
CTX=kind-$CLUSTER
k() { kubectl --context "$CTX" --request-timeout=60s "$@"; }
die() { echo "rehearse-kind.sh: $*" >&2; tail -n 15 "$LOG" >&2; exit 1; }
finish() {
  local rc=$?
  if [ "$rc" != 0 ]; then k get pods -A -o wide >"$OUT/pods-at-the-end.txt" 2>&1 || true; fi
  [ "${KEEP:-}" = 1 ] || ko_delete "$CLUSTER" "$MARK" >>"$LOG" 2>&1 || echo "rehearse-kind.sh: the cluster $CLUSTER could not be deleted, see $LOG" >&2
  # The keys and tokens are of this cluster only, and they end with it.
  rm -rf "$OUT/study.secrets"
  exit "$rc"
}
# until_taken WHAT COMMAND...: tried for two and a half minutes, as Argo CD does on EKS, because a webhook answers a little after its Deployment is Available.
until_taken() {
  local what=$1 i
  shift
  for i in $(seq 30); do
    "$@" >>"$LOG" 2>&1 && return 0
    [ "$i" = 30 ] || sleep 5
  done
  die "$what"
}
# Given a label and with it a manifest of its own, because kind cannot load an official image that brings its attestation along.
printf 'FROM python:3.12-slim\nLABEL purpose=wrong-client-rehearsal\n' | docker build -q --provenance=false -t "$CLIENT" - >>"$LOG" 2>&1 || die "the client's image"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "the control API"
docker build --provenance=false -t "control-api:$TAG" services/control-api >>"$LOG" 2>&1 || die "the control API's image"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "stub image"
trap finish EXIT
ko_create "$CLUSTER" "$MARK" --image "$NODE_IMAGE" --wait 180s >>"$LOG" 2>&1 || die "kind create"
kind load docker-image "control-api:$TAG" "controller:$TAG" "gateway:$TAG" "benchharness:$TAG" "$CLIENT" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load"
until_taken "cert-manager" k apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml"
k -n cert-manager wait --for=condition=Available deploy --all --timeout=50s >>"$LOG" 2>&1 || until_taken "cert-manager Available" k -n cert-manager wait --for=condition=Available deploy --all --timeout=20s
apply_built() { kustomize build "$1" 2>>"$LOG" | k apply --server-side -f -; }
until_taken "kueue" apply_built config/kueue-controller
until_taken "kueue Available" k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=20s
until_taken "CRDs" apply_built config/crd
k create namespace "$SYS" >>"$LOG" 2>&1 || true
until_taken "operator" apply_built config/operator-webhook
dep=$(k -n "$SYS" get deploy -l control-plane=controller-manager -o name)
[ -n "$dep" ] || die "no operator Deployment"
k -n "$SYS" set image "$dep" "manager=controller:$TAG" >>"$LOG" 2>&1 || die "operator image"
until_taken "operator rollout" k -n "$SYS" rollout status "$dep" --timeout=20s
k -n "$SYS" create secret generic gateway-api-keys --from-literal=seed-key=serve-a >>"$LOG" 2>&1 || die "api keys"
until_taken "gateway" apply_built config/gateway
k -n "$SYS" set image deploy/gateway "gateway=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
until_taken "gateway rollout" k -n "$SYS" rollout status deploy/gateway --timeout=20s
# The rule that only the release API writes a release's fields, as on EKS, with the binding that names the API.
until_taken "release policy" k apply -f config/policy/release-owned-fields.yaml
until_taken "serve-a" k apply -f config/serving/namespace.yaml
until_taken "serve-a's quota" k apply -f config/serving/gpuquotapolicy.yaml
until_taken "serve-a's boundary" k apply -k config/tenants/serve-a
# The stub asks for no GPU, so the two places that the GPU quota gives on EKS are counted in Pods here.
# Without it the old ReplicaSet would make another replica, which it cannot on EKS.
until_taken "two places" k -n serve-a create quota two-cards --hard=pods=2

export TARGET=kind CONTEXT=$CTX WRONG_REHEARSAL=1 WRONG_REHEARSAL_REPS=${WRONG_REHEARSAL_REPS:-1} WRONG_STUB_IMAGE=benchharness:$TAG WRONG_CLIENT_IMAGE=$CLIENT
export CONTROL_API_IMAGE=control-api:$TAG DEADLINE=$(($(date +%s) + 6 * 3600))
OUT=$OUT/study hack/wrong-answers/run.sh prepare || die "prepare"
rc=0
OUT=$OUT/study hack/wrong-answers/run.sh run || rc=$?
echo "rehearse-kind.sh: exit $rc, evidence in $OUT/study"
exit "$rc"
