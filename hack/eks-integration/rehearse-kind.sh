#!/usr/bin/env bash
# Rehearses the integration phases on a kind cluster of their own, with the CPU stub in place of vLLM.
#
#   bash hack/eks-integration/rehearse-kind.sh                writes results/eks-integration-kind/<UTC>/ and deletes
#                                                             its cluster
#   KEEP=1 PHASES="trace-bill" bash hack/eks-integration/rehearse-kind.sh
#
# It runs run.sh with TARGET=kind on the same manifests, images and judges the EKS session uses, so what fails here
# would have failed on the paid cluster; what it cannot show is listed in each phase's verdict:
#   trace-bill  T2 (the engine's llm_request span and its queue, prefill and decode timings) is not run, because the
#               stub emits no spans; the breakdown has only the gateway's stages.
#               The token counts are the stub's, so billing's equality is checked against counts no tokenizer produced.
#   ha          the drills run against the stub at the same 20/s, so the engine's own latency under a gateway restart
#               is not in them.
#   gitops      the drill is not run here either, for the reason run.sh records.
#   canary      not run, for the reason run.sh records.
# The cluster is its own (eksint-kind, no host ports), created through hack/lib/kind-owned.sh and deleted by the exit
# trap unless KEEP=1; it refuses to start while another kind cluster exists unless ALLOW_OTHER_KIND=1, and under
# MIN_AVAIL_GIB (default 8) of MemAvailable, because two clusters at once have run this host out of memory before.
# Expected: 25 to 40 minutes, of which the image builds take about half on a cold cache; about 5 GiB of memory at peak
# (Kueue, the operator, the tracing backend, the gateways, the stub, two Postgres and two JVMs), and about 3 GiB more
# while Gradle builds.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
# shellcheck source=hack/eks-integration/lib.sh
. "$(dirname "$0")/lib.sh" || exit 2
cd "$(dirname "$0")/../.." || exit 1
CLUSTER=eksint-kind
KCTX=kind-$CLUSTER
KEEP=${KEEP:-0}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-8}
ALLOW_OTHER_KIND=${ALLOW_OTHER_KIND:-0}
NS=gpu-platform-control-plane-system
OUT=${OUT:-results/eks-integration-kind/$(date -u +%Y%m%dT%H%M%SZ)}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/eksint-kind-XXXXXX") || exit 1
LOG=$WORK/rehearse.log
CREATED=""
log() { printf '%s  [rehearse] %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG"; }
k() { kubectl --context "$KCTX" "$@"; }
cleanup() {
  if [ -n "$CREATED" ]; then
    if [ "$KEEP" = 1 ]; then
      log "KEEP=1: cluster $CLUSTER is left running; delete it with kind delete cluster --name $CLUSTER"
    else
      log "deleting kind cluster $CLUSTER"
      ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "kind delete failed; delete $CLUSTER by hand"
    fi
  fi
  if [ -d "$OUT" ]; then
    add_redacted_file_to_archive "$LOG" "$OUT" rehearse.log 2>/dev/null ||
      printf 'could not add the redacted rehearsal log to %s\n' "$OUT" >&2
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
die() { log "FAILED at: $*"; exit 1; }

for t in kind kubectl docker jq python3 go; do command -v "$t" >/dev/null || die "missing $t"; done
listed=$(kind get clusters 2>&1) || die "could not list kind clusters: $listed"
if [ -n "$(grep -v '^No kind clusters' <<<"$listed")" ] && [ "$ALLOW_OTHER_KIND" != 1 ]; then
  die "another kind cluster exists ($(tr '\n' ' ' <<<"$listed")); one rehearsal at a time, or ALLOW_OTHER_KIND=1"
fi
mem_kb=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
[ "${mem_kb:-0}" -ge $((MIN_AVAIL_GIB * 1024 * 1024)) ] || die "MemAvailable $((mem_kb / 1024)) MiB, under $MIN_AVAIL_GIB GiB"

log "kind cluster $CLUSTER"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" >>"$LOG" 2>&1 || die "kind create"
CREATED=1

log "images from $(git rev-parse --short HEAD)"
TARGET=kind KIND_CLUSTER=$CLUSTER bash hack/eks-integration/images.sh "$WORK/images.env" >>"$LOG" 2>&1 || die "images (see $LOG)"
TAG=eksint-$(git rev-parse HEAD | cut -c1-12)
. hack/lib/build-stages.sh || die "read hack/lib/build-stages.sh"
drop_old_build_stages >>"$LOG" 2>&1
DOCKER_BUILDKIT=0 docker build -t "controller:$TAG" -f Dockerfile . >>"$LOG" 2>&1 || die "operator image"
kind load docker-image "controller:$TAG" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load operator"

log "Kueue, the CRDs and the operator, as the session cluster has them"
for m in kueue-controller crd operator; do
  kubectl kustomize "config/$m" >"$WORK/$m.yaml" 2>>"$LOG" || die "kustomize config/$m"
done
for i in $(seq 30); do
  k apply --server-side -f "$WORK/kueue-controller.yaml" >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "kueue apply"
  sleep 10
done
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
for i in $(seq 30); do
  k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "resourceflavor"
  sleep 10
done
k apply --server-side -f "$WORK/crd.yaml" >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" >>"$LOG" 2>&1 || die "namespace $NS"
k apply --server-side -f "$WORK/operator.yaml" >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
[ -n "$DEP" ] || die "no operator Deployment"
k -n "$NS" set image "$DEP" "manager=controller:$TAG" >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=300s >>"$LOG" 2>&1 || die "operator rollout"

log "run.sh TARGET=kind into $OUT"
TARGET=kind CONTEXT=$KCTX CONFIRM_CONTEXT=$KCTX IMAGES_ENV=$WORK/images.env \
  DEADLINE=$(($(date +%s) + ${REHEARSAL_BUDGET_S:-7200})) TEARDOWN_RESERVE=120 KEEP=$KEEP \
  bash hack/eks-integration/run.sh "$OUT"
rc=$?
log "run.sh exited $rc; phases:"
cat "$OUT/phases.tsv" 2>/dev/null | tee -a "$LOG"
exit "$rc"
