#!/usr/bin/env bash
# Rehearses item (c) of the GPU case on a throwaway kind cluster, kind-gpucase, with CPU stub engines and an
# unmodified Open WebUI container: a streamed chat with the gateway diagnostics card, a revoked key refused, one tenant
# refused with 429 while the other streams, and an engine killed mid-stream.
#
#   hack/eks-serve/gpu-case/rehearse-owui-kind.sh          # build, run, check, delete the cluster and the container
#   KEEP=1 hack/eks-serve/gpu-case/rehearse-owui-kind.sh   # leave both up, for screenshots
#
# What it fakes: the engines are `benchharness stub-serve`, not vLLM, and the InferenceDeployments are routing records
# pointing at their Services, as the operator does not run here.
# So every number it prints is a stub's, and the record says "kind rehearsal, stub engines" wherever it shows one.
# What it exercises for real: the gateway built from this checkout with --diagnostics-requests, its key Secret, two
# tenants' rate limits, PrefixAffinity routing over two backends, and Open WebUI's own Filter and Action function APIs.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../../lib/kind-owned.sh" || exit 2

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
CLUSTER=gpucase
CONTEXT=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
NS=serving
TAG=gpucase
MODEL=qwen2.5-3b-instruct
GW_PORT=18080
METRICS_PORT=18081
OWUI_PORT=3000
OWUI_NAME=gpucase-owui
# Open WebUI v0.13.4, published 2026-11-17; the digest is recorded in the record, the tag is what is pulled.
OWUI_IMAGE=ghcr.io/open-webui/open-webui:v0.13.4
KEY_A=rehearsal-key-team-a
KEY_B=rehearsal-key-team-b
CPUSET="${CPUSET:-16-31}"

EXDIR="${EXDIR:-$REPO/hack/eks-serve/gpu-case/rehearsal-$(date -u +%Y%m%dT%H%M%SZ)}"
mkdir -p "$EXDIR" || exit 1
LOG="$EXDIR/rehearsal.log"
log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG"; }
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
PF_PIDS=()
OWUI_ID=
cleanup() {
  for p in "${PF_PIDS[@]}"; do kill "$p" 2>/dev/null; done
  if [[ "${KEEP:-0}" == 1 ]]; then log "KEEP=1: leaving $CLUSTER and $OWUI_NAME up"; return; fi
  # Only the container and volume this run started, by ID, so a same-named pair someone else runs is left alone.
  if [[ -n "$OWUI_ID" ]]; then
    docker rm -f "$OWUI_ID" >>"$LOG" 2>&1
    docker volume rm "$OWUI_NAME" >>"$LOG" 2>&1
  fi
  ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 && log "deleted $CLUSTER" || log "could not delete $CLUSTER"
}
die() {
  log "REHEARSAL FAILED at: $*"
  { k -n "$SYS" logs deploy/gateway --tail=80; k get pods -A -o wide; } >"$EXDIR/failure-cluster.txt" 2>&1
  docker logs --tail 80 "$OWUI_NAME" >"$EXDIR/failure-owui.txt" 2>&1
  exit 1
}
trap cleanup EXIT

cd "$REPO" || exit 1
log "images"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "stub image"
docker image inspect "$OWUI_IMAGE" >/dev/null 2>&1 || docker pull "$OWUI_IMAGE" >>"$LOG" 2>&1 || die "pull Open WebUI"
docker image inspect --format '{{json .RepoDigests}}' "$OWUI_IMAGE" >"$EXDIR/owui-image.txt" 2>&1
git rev-parse HEAD >"$EXDIR/commit.txt"
git status --porcelain -- cmd internal hack/eks-serve/gpu-case >"$EXDIR/uncommitted.txt"

log "cluster"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" >>"$LOG" 2>&1 || die "kind create"
# This machine is shared, and other sessions hold CPUs 0-15, so every container this script creates stays on 16-31.
docker update --cpuset-cpus "$CPUSET" "$CLUSTER-control-plane" >>"$LOG" 2>&1 || die "pin the kind node"
for img in gateway:$TAG benchharness:$TAG; do kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $img"; done
k kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" >>"$LOG" 2>&1 || die "namespace"

log "gateway, two tenants, two stub engines"
k create namespace "$SYS" >>"$LOG" 2>&1
k -n "$SYS" create secret generic gateway-api-keys --from-literal="$KEY_A=team-a" --from-literal="$KEY_B=team-b" >>"$LOG" 2>&1 || die "key secret"
k kustomize config/gateway-kind | k apply -f - >>"$LOG" 2>&1 || die "gateway"
# config/gateway carries a placeholder image, which nothing can pull, so the side-loaded build replaces it here.
k -n "$SYS" set image deploy/gateway "gateway=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
k -n "$SYS" patch deploy gateway --type json -p '[{"op":"add","path":"/spec/template/spec/containers/0/args","value":["--diagnostics-requests=1000"]}]' >>"$LOG" 2>&1 || die "gateway args"
sed -e "s/__NS__/$NS/g" -e "s/__MODEL__/$MODEL/g" -e "s/__TAG__/$TAG/g" "$HERE/kind-objects.yaml" | k apply -f - >>"$LOG" 2>&1 || die "tenants and engines"
k -n "$SYS" rollout status deploy/gateway --timeout=240s >>"$LOG" 2>&1 || die "gateway rollout"
for e in qwen-a qwen-b; do k -n "$NS" rollout status "deploy/stub-$e" --timeout=240s >>"$LOG" 2>&1 || die "stub $e rollout"; done
k -n "$SYS" get deploy gateway -o jsonpath='{.spec.template.spec.containers[0].image} {.spec.template.spec.containers[0].args}' >"$EXDIR/gateway-deployed.txt"
k -n "$SYS" port-forward svc/gateway "$GW_PORT:8080" >>"$LOG" 2>&1 & PF_PIDS+=($!)
k -n "$SYS" port-forward deploy/gateway "$METRICS_PORT:8081" >>"$LOG" 2>&1 & PF_PIDS+=($!)
for _ in $(seq 1 30); do curl -fs -o /dev/null "http://127.0.0.1:$METRICS_PORT/readyz" && break; sleep 1; done
curl -fsS -o /dev/null "http://127.0.0.1:$METRICS_PORT/readyz" || die "gateway not reachable on $METRICS_PORT"

log "Open WebUI, unmodified, against the gateway as both tenants"
# A container or volume already under this name is refused, not removed, because this run did not start it.
docker container inspect "$OWUI_NAME" >/dev/null 2>&1 && die "a container named $OWUI_NAME exists and this run did not start it"
docker volume inspect "$OWUI_NAME" >/dev/null 2>&1 && die "a volume named $OWUI_NAME exists and this run did not make it"
# Both connections are the gateway; they differ only in the tenant key, which is what screen 3 shows.
# Sign-in is off so that nobody types a password to take the screenshots; HOST keeps the unauthenticated UI on loopback.
OWUI_ID=$(docker run -d --name "$OWUI_NAME" --network host --cpuset-cpus "$CPUSET" -v "$OWUI_NAME:/app/backend/data" \
  -e HOST=127.0.0.1 -e PORT=$OWUI_PORT -e WEBUI_AUTH=False -e ENABLE_OLLAMA_API=False -e ENABLE_OPENAI_API=True \
  -e "OPENAI_API_BASE_URLS=http://127.0.0.1:$GW_PORT/v1;http://127.0.0.1:$GW_PORT/v1" -e "OPENAI_API_KEYS=$KEY_A;$KEY_B" \
  -e WEBUI_NAME="Inference platform demo" -e DEFAULT_LOCALE=en-US -e ANONYMIZED_TELEMETRY=False -e DO_NOT_TRACK=True \
  -e BYPASS_EMBEDDING_AND_RETRIEVAL=True -e ENABLE_TITLE_GENERATION=False -e ENABLE_FOLLOW_UP_GENERATION=False \
  -e ENABLE_TAGS_GENERATION=False -e ENABLE_AUTOCOMPLETE_GENERATION=False \
  "$OWUI_IMAGE" 2>>"$LOG") || die "start Open WebUI"
for _ in $(seq 1 180); do curl -fs -o /dev/null "http://127.0.0.1:$OWUI_PORT/health" && break; sleep 2; done
curl -fsS -o /dev/null "http://127.0.0.1:$OWUI_PORT/health" || die "Open WebUI never became healthy"

log "scenarios"
export CONTEXT SYS NS KEY_A KEY_B MODEL
python3 -I "$HERE/owui_rehearsal.py" --owui "http://127.0.0.1:$OWUI_PORT" --gateway "http://127.0.0.1:$GW_PORT" \
  --metrics "http://127.0.0.1:$METRICS_PORT" --functions "$HERE/owui" --out "$EXDIR" 2>&1 | tee -a "$LOG"
rc=${PIPESTATUS[0]}
k -n "$SYS" logs deploy/gateway >"$EXDIR/gateway.log" 2>&1
docker logs "$OWUI_NAME" >"$EXDIR/owui.log" 2>&1
[[ "$rc" == 0 ]] || die "scenario checks failed (exit $rc)"
log "every scenario check passed"
