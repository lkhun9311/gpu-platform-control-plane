#!/usr/bin/env bash
# Runs one InferenceDeployment with spec.backend KServe on kind, on the CPU benchharness stub, and records what happened.
#
# KServe v0.21.0 is installed in Standard (raw Deployment) mode with no Knative, and its ingress settings left as shipped.
# The run checks four things, and each lands in summary.json as observed facts:
#   ready    the InferenceDeployment reaches Ready at its own generation, with the KServe address in status.url
#   private  KServe made no Ingress or HTTPRoute for the predictor, though its shipped configuration creates one
#   stream   three streamed chat completions through the gateway answer 200, name the model and end with [DONE]
#   cleanup  deleting the InferenceDeployment removes the InferenceService, the predictor Deployment, its Service and Pods, and the gateway's Service
#
# It costs nothing: no GPU, no cloud.
# What it does not show is in docs/18_KSERVE_BACKEND.md.
#
#   OUT=dir      where logs and objects go
#   KEEP=1       leaves the cluster up
#   CLUSTER=name the kind cluster to create; it must not exist yet, and only a cluster this run created is deleted
#   KIND_CPUSET  CPUs to hold the kind node to, such as 16-31, on a machine whose other CPUs are reserved
#
# Exit 0 is all three checks passing, 1 a check that failed, 2 a setup failure.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2

KSERVE_VERSION=v0.21.0
# The sha256 of the release asset this run installs, so a re-published asset is refused rather than tested.
KSERVE_SHA256=d155b626a8d42f353bd637f9e5ae306a954ea6a9ddea70dbe36a16269250c6ca
CERT_MANAGER_VERSION=v1.17.0
KUEUE_VERSION=v0.18.3
CLUSTER=${CLUSTER:-kserve-backend-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
SERVING_NS=serving
NAME=stub
TAG=kserve-backend
# Apart from serving-release.sh's 31090, so the two can run side by side.
GW_PORT=${GW_PORT:-31110}
URL="http://127.0.0.1:$GW_PORT/v1/chat/completions"
WAIT_S=${WAIT_S:-240}
SRC=hack/kserve-backend-kind
OUT=${OUT:-${RUNNER_TEMP:-/tmp}/kserve-backend-kind-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
mkdir -p "$OUT"
WORK=$(mktemp -d) || exit 2
KUBECONFIG=$OUT/kubeconfig
export KUBECONFIG
OWN_CLUSTER=0

log() { echo -e "$*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
  rm -rf "$WORK"
  if [ "$OWN_CLUSTER" = 1 ] && [ "${KEEP:-0}" != 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
}
die() {
  log "SETUP FAILED at: $*"
  jq -n --arg step "$*" '{verdict: "setup-failed", step: $step}' >"$OUT/summary.json"
  tail -20 "$LOG" >&2
  exit 2
}
trap teardown EXIT

export PATH="$PWD/bin:$PATH"
for tool in docker kind kubectl kustomize jq curl python3 sha256sum; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
kind get clusters 2>>"$LOG" | grep -qx -- "$CLUSTER" && die "kind cluster $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create"
log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), kserve $KSERVE_VERSION, cluster $CLUSTER"

log "== build"
run make docker-build IMG=controller:$TAG || die "operator image"
run make docker-build-gateway GATEWAY_IMG=gateway:$TAG || die "gateway image"
run make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG || die "stub image"

log "== cluster"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
EOF
run ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG" || die "kind create"
OWN_CLUSTER=1
# A shared machine can reserve CPUs for other work, so the node can be held to a set of them.
if [ -n "${KIND_CPUSET:-}" ]; then
  run docker update --cpuset-cpus "$KIND_CPUSET" "$CLUSTER-control-plane" || die "pin the node to CPUs $KIND_CPUSET"
fi
for img in controller:$TAG gateway:$TAG benchharness:$TAG; do
  run kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
done

log "== kserve $KSERVE_VERSION, standard mode, no knative, ingress settings as shipped"
run curl -fsSL -o "$WORK/kserve.yaml" "https://github.com/kserve/kserve/releases/download/$KSERVE_VERSION/kserve.yaml" || die "download kserve.yaml"
echo "$KSERVE_SHA256  $WORK/kserve.yaml" | sha256sum -c - >>"$LOG" 2>&1 || die "kserve.yaml is not the asset this run pins"
run k apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" || die "cert-manager"
run k -n cert-manager wait --for=condition=Available deploy --all --timeout=300s || die "cert-manager Available"
# The release file carries no Namespace object for its own namespace.
k create namespace kserve --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# cert-manager's webhook answers a little after its Deployment is Available, so the apply is retried rather than waited on a guessed signal.
applied=0
for i in $(seq 1 12); do
  run k apply --server-side -f "$WORK/kserve.yaml" && { applied=1; break; }
  log "  apply kserve.yaml failed (attempt $i), retrying"
  sleep 10
done
[ "$applied" = 1 ] || die "apply kserve.yaml"
run k -n kserve wait --for=condition=Available deploy/kserve-controller-manager --timeout=600s || die "kserve Available"
# Standard is made the default mode too; ingress creation stays on as shipped, so the private check tests the renderer's cluster-local label and not this script.
k -n kserve get configmap inferenceservice-config -o json \
  | jq '.data.deploy |= (fromjson | .defaultDeploymentMode = "Standard" | tojson)
        | (.data.ingress | fromjson | .disableIngressCreation) as $off | if $off then error("shipped config already disables ingress") else . end
        | del(.metadata.resourceVersion, .metadata.managedFields)' >"$WORK/isvc-config.json" || die "read inferenceservice-config"
run k replace -f "$WORK/isvc-config.json" || die "configure kserve"
run k -n kserve rollout restart deploy/kserve-controller-manager || die "restart kserve"
run k -n kserve rollout status deploy/kserve-controller-manager --timeout=300s || die "kserve rollout"

log "== kueue, CRDs, operator with --enable-kserve-backend, gateway"
run k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" || die "kueue"
run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
apply_kustomization() {
  local dir=$1 i
  for i in $(seq 1 12); do
    kustomize build "$dir" | k apply --server-side -f - >>"$LOG" 2>&1 && return 0
    log "  apply $dir failed (attempt $i), retrying"
    sleep 5
  done
  return 1
}
apply_kustomization config/crd || die "CRDs"
k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
apply_kustomization config/operator || die "operator"
OPDEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
run k -n "$NS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
run k -n "$NS" patch "$OPDEP" --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--enable-kserve-backend"}]' || die "operator flag"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"
apply_kustomization config/gateway || die "gateway"
k -n "$NS" create secret generic gateway-api-keys --from-literal=key-a=tenant-a >>"$LOG" 2>&1 || die "api keys"
run k -n "$NS" set image deploy/gateway "gateway=gateway:$TAG" || die "gateway image set"
run k -n "$NS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"

log "== tenant"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "tenant policy and gateway Service"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: tenant-a-quota
spec:
  tenant: tenant-a
  targetNamespace: $SERVING_NS
  gpuClass: l40s
  limits:
    gpuCount: 4
  rateLimit:
    requestsPerMinute: 600
    burst: 50
---
apiVersion: v1
kind: Service
metadata:
  name: gateway-kserve-backend
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}
EOF

log "== the KServe-backed InferenceDeployment"
cp "$SRC/stub.yaml" "$OUT/spec.yaml"
run k apply -f "$SRC/stub.yaml" || die "create the InferenceDeployment"
gen=$(k -n "$SERVING_NS" get inferencedeployment "$NAME" -o jsonpath='{.metadata.generation}')
ready=fail
deadline=$(( $(date +%s) + WAIT_S ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  facts=$(k -n "$SERVING_NS" get inferencedeployment "$NAME" -o json 2>>"$LOG" | jq -c --argjson gen "$gen" \
    '{generation: .metadata.generation, observedGeneration: .status.observedGeneration, phase: .status.phase,
      readyReplicas: .status.readyReplicas, url: .status.url,
      available: (.status.conditions // [] | map(select(.type == "Available")) | first)}
     | .ready = (.observedGeneration == $gen and .phase == "Ready" and .readyReplicas == 1 and (.url // "") != "")') || facts='{}'
  if [ "$(jq -r '.ready // false' <<<"$facts")" = true ]; then ready=pass; break; fi
  sleep 3
done
echo "$facts" >"$OUT/ready.json"
log "  ready $ready: $facts"
for obj in "inferencedeployment/$NAME" "inferenceservice/$NAME" "deployment/$NAME-predictor" "service/$NAME" "service/$NAME-predictor"; do
  k -n "$SERVING_NS" get "$obj" -o yaml >"$OUT/$(tr / - <<<"$obj").yaml" 2>>"$LOG"
done
k -n "$SERVING_NS" get inferencedeployment,inferenceservice,deployment,service,pods -o wide >"$OUT/objects-ready.txt" 2>>"$LOG"
# The gateway reaches the Pods through the same-name Service, so its endpoints are what routing rests on.
k -n "$SERVING_NS" get endpointslices -l "kubernetes.io/service-name=$NAME" -o json \
  | jq -c '[.items[].endpoints[]? | {ready: .conditions.ready, pod: .targetRef.name}]' >"$OUT/endpoints.json" 2>>"$LOG"
log "  same-name Service endpoints: $(cat "$OUT/endpoints.json")"
# KServe's shipped configuration creates an Ingress for every InferenceService that is not cluster-local; an empty list is the renderer's label at work.
private=fail
if ingresses=$(k -n "$SERVING_NS" get ingress -o name 2>>"$LOG"); then
  [ -z "$ingresses" ] && private=pass
fi
visibility=$(k -n "$SERVING_NS" get inferenceservice "$NAME" -o jsonpath='{.metadata.labels.networking\.kserve\.io/visibility}' 2>>"$LOG")
log "  private $private: ingresses '${ingresses:-}', visibility label '$visibility'"

log "== streamed requests through the gateway"
stream=fail
model=$(jq -r '.spec.model.name' < <(k create --dry-run=client -o json -f "$SRC/stub.yaml"))
timeout --kill-after=5 120 python3 -I hack/serving-release/smoke.py --url "$URL" --key key-a --model "$model" \
  --ttft-bound-ms 1000 --requests 3 --budget-s 90 --raw "$OUT/smoke-raw.txt" >"$OUT/smoke.json" 2>>"$LOG" && stream=pass
log "  stream $stream: $(tail -1 "$OUT/smoke.json" | jq -c '[.requests[] | {status, ttft_ms, chunks, done, causes}]' 2>/dev/null)"

log "== delete, and every child goes with it"
cleanup=fail
run k -n "$SERVING_NS" delete inferencedeployment "$NAME" --wait=true --timeout=60s
deadline=$(( $(date +%s) + 120 ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  # An empty list counts only when the read itself succeeded, because a failed get also prints nothing.
  if listed=$(k -n "$SERVING_NS" get inferenceservice,deployment,service,pods -o name 2>>"$LOG"); then
    left=$(printf '%s' "$listed" | sort | tr '\n' ' ')
    [ -z "$left" ] && { cleanup=pass; break; }
  else
    left="(the list failed; see $LOG)"
  fi
  sleep 3
done
log "  cleanup $cleanup; left in $SERVING_NS: '${left:-}'"
k -n "$SERVING_NS" get inferencedeployment,inferenceservice,deployment,service,pods -o wide >"$OUT/objects-after-delete.txt" 2>&1

jq -n --arg ready "$ready" --arg private "$private" --arg stream "$stream" --arg cleanup "$cleanup" --arg kserve "$KSERVE_VERSION" \
  --argjson facts "$(cat "$OUT/ready.json" 2>/dev/null || echo null)" \
  '{kserve: $kserve, ready: $ready, private: $private, stream: $stream, cleanup: $cleanup, readyFacts: $facts,
    verdict: (if $ready == "pass" and $private == "pass" and $stream == "pass" and $cleanup == "pass" then "pass" else "fail" end)}' >"$OUT/summary.json"
log "summary: $(jq -c . "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
