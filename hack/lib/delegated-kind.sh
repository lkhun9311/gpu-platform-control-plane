# shellcheck shell=bash
# What hack/delegated-routing-kind.sh and hack/delegated-traffic-kind.sh share: a kind cluster of their own with the operator under its own role, the Go gateway, two tenants in the bundle config/tenant/bundle.yaml.tmpl renders, and a client Pod.
#
# The caller has already changed to the repository's root, sourced hack/lib/kind-owned.sh and hack/gie-epp/versions.env, and set NAME, which names the cluster.
# shellcheck disable=SC2034 # the callers read what is set here

CLUSTER=${CLUSTER:-$NAME-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
A=serve-a
B=serve-b
EDGE=edge
TAG=delegated
TOGGLES=${TOGGLES:-3}
OUT=${OUT:-${TMPDIR:-/tmp}/$NAME-kind-$(date -u +%Y%m%dT%H%M%SZ)-$$}
[ -z "$(ls -A "$OUT" 2>/dev/null)" ] || { echo "$OUT is not empty" >&2; exit 2; }
mkdir -p "$OUT/results"
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/log.txt
WORK=$(mktemp -d "${TMPDIR:-/tmp}/delegated-kind.XXXXXX") || exit 2
export KUBECONFIG=$WORK/kubeconfig
OWN_CLUSTER=0
PICKER_PODS=app.kubernetes.io/name=endpoint-picker
CHAT_PODS=app.kubernetes.io/instance=chat

log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" --request-timeout=60s "$@"; }
# shellcheck disable=SC2317,SC2329 # invoked by the EXIT trap
teardown() {
  if [ "${KEEP:-0}" = 1 ]; then
    log "KEEP=1: leaving $CLUSTER; its kubeconfig is under the work directory"
    return
  fi
  if [ "$OWN_CLUSTER" = 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
  rm -rf -- "${WORK:?}"
}
die() {
  log "SETUP FAILED at: $*"
  if [ "$OWN_CLUSTER" = 1 ]; then
    { k get pods -A -o wide; k get inferencedeployment -A -o yaml; k -n "$SYS" logs deploy/gpu-platform-control-plane-controller-manager --tail=80; k -n "$A" logs deploy/chat-epp --tail=80; } >"$OUT/failure.txt" 2>&1
  fi
  jq -n --arg step "$*" '{verdict: "setup-failed", step: $step}' >"$OUT/summary.json"
  exit 2
}
trap teardown EXIT
# check NAME pass|fail FACTS-JSON
check() {
  jq -cn --arg name "$1" --arg result "$2" --argjson facts "$3" '{name: $name, result: $result, facts: $facts}' >>"$OUT/checks.jsonl" || die "record $1"
  log "  $1: $2 $3"
}
fetch() {
  run curl -fsSL --retry 3 -o "$3" "$1" || die "download $1"
  echo "$2  $3" | sha256sum -c - >>"$LOG" 2>&1 || die "$1 is not the asset versions.env pins"
}

# begin records what is run and refuses to start without the tools and the memory.
begin() {
  for tool in docker kind kubectl jq curl python3 go; do command -v "$tool" >/dev/null || die "missing tool $tool"; done
  avail=$(awk '/MemAvailable/{print int($2/1048576)}' /proc/meminfo)
  [ "$avail" -ge "${MEM_GB:-12}" ] || die "only $avail GiB available"
  log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), cluster $CLUSTER, $avail GiB available"
  log "$(kind version), $(kubectl version --client 2>/dev/null | head -1)"
  git rev-parse HEAD >"$OUT/commit.txt"
}

BASE="gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5"
# image NAME PACKAGE BINARY ENTRYPOINT-JSON [TREE] puts the binary where the manifests' command looks for it.
# TREE is another checkout, which has no repository to stamp a version from; the commit is in commit.txt and base-commit.txt.
image() {
  mkdir -p "$WORK/bin/$1"
  (cd "${5:-.}" && CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -o "$WORK/bin/$1/$3" "$2") >>"$LOG" 2>&1 || die "build $1"
  printf 'FROM %s\nCOPY %s /%s\nUSER 65532:65532\nENTRYPOINT %s\n' "$BASE" "$3" "$3" "$4" >"$WORK/bin/$1/Dockerfile"
  run docker build -t "$1:$TAG" "$WORK/bin/$1" || die "image $1"
}
images() {
  image operator ./cmd manager '["/manager"]'
  image gateway ./cmd/gateway gateway '["/gateway"]'
  # The controller passes --model and --model-path; everything else a stub needs is in its entrypoint.
  image stub ./cmd/benchharness benchharness '["/benchharness","stub-serve","--addr=:8090","--metrics","--tokens=8","--stub-request-log=engine"]'
}

# cluster IMAGE... creates the cluster and loads the images.
cluster() {
  local img
  run ko_create "$CLUSTER" "$KO_MARK" --image "$KIND_NODE_IMAGE" --kubeconfig "$KUBECONFIG" || die "kind create"
  OWN_CLUSTER=1
  # After the create, so check-kind-scripts-spare-clusters.sh reaches the create without a network.
  fetch "$GIE_CRD_URL" "$GIE_CRD_SHA256" "$WORK/gie.yaml"
  [ -z "${KIND_CPUSET:-}" ] || run docker update --cpuset-cpus "$KIND_CPUSET" "$CLUSTER-control-plane" || die "pin the node"
  for img in "$@"; do run kind load docker-image "$img:$TAG" --name "$CLUSTER" || die "load $img"; done
}

OP=deploy/gpu-platform-control-plane-controller-manager
# platform installs the operator, the Go gateway and the two tenants, without the InferencePool CRD.
platform() {
  local d t ready i counted
  for d in crd operator gateway; do kubectl kustomize "config/$d" >"$WORK/$d.yaml" || die "render $d"; done
  run k apply --server-side -f config/kueue-crds -f "$WORK/crd.yaml" || die "CRDs"
  k create namespace "$SYS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
  run k label namespace "$SYS" platform.lkhun9311.github.io/role=platform || die "label $SYS"
  run k apply --server-side -f "$WORK/operator.yaml" || die "operator"
  run k -n "$SYS" set image "$OP" "*=operator:$TAG" || die "operator image"
  run k -n "$SYS" rollout status "$OP" --timeout=180s || die "operator rollout"
  for t in "$A" "$B"; do
    # Server-side, because the namespace's default ServiceAccount is created by Kubernetes too and a client-side create loses that race.
    hack/tenant/render.sh "$t" "$t" --stdout | k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "tenant $t"
    cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "policy $t"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $t}
spec: {tenant: $t, targetNamespace: $t, gpuClass: a10g, limits: {gpuCount: 1}, rateLimit: {requestsPerMinute: 600000, burst: 10000}}
YAML
  done
  k create secret generic gateway-api-keys -n "$SYS" --from-literal=key-a="$A" --from-literal=key-b="$B" >>"$LOG" 2>&1 || die "keys"
  run k apply --server-side -f "$WORK/gateway.yaml" || die "gateway"
  run k -n "$SYS" set image deploy/gateway "gateway=gateway:$TAG" || die "gateway image"
  run k -n "$SYS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"

  # A quota refuses every object it counts until it has been counted once.
  # One made before the quota controller has discovered the CRDs is not counted again for minutes, so it is made again until it is.
  counted='(.status.hard // {} | length) > 0 and ((.status.hard | keys) - (.status.used // {} | keys) == [])'
  for t in "$A" "$B"; do
    ready=false
    for i in $(seq 1 150); do
      [ "$(k -n "$t" get resourcequota tenant-baseline -o json 2>>"$LOG" | jq "$counted")" = true ] && { ready=true; break; }
      if [ $((i % 20)) = 0 ]; then
        run k -n "$t" delete resourcequota tenant-baseline
        hack/tenant/render.sh "$t" "$t" --stdout | k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "tenant $t again"
      fi
      sleep 2
    done
    [ "$ready" = true ] || die "the quota of $t was never counted"
  done
}

# infd NAMESPACE NAME REPLICAS SELECTION
infd() {
  cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "InferenceDeployment $1/$2"
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $2, namespace: $1}
spec: {model: {name: $2, storageUri: "stub://profile?tokens=8"}, image: "stub:$TAG", gpuCount: 0, replicas: $3, port: 8090, endpointSelection: $4}
YAML
}
cond() {
  k -n "$1" get inferencedeployment "$2" -o json | jq -c '{generation: .metadata.generation, phase: .status.phase}
    + ((.status.conditions // [] | map(select(.type == "DelegatedRoutingReady")) | first // {}) | {status, reason, observedGeneration})'
}
# wait_cond NS NAME SECONDS JQ-TEST prints the condition and returns 0 once the test holds.
wait_cond() {
  local end=$(($(date +%s) + $3)) c='{}'
  while [ "$(date +%s)" -lt "$end" ]; do
    c=$(cond "$1" "$2") && [ "$(jq "$4" <<<"$c")" = true ] && { echo "$c"; return 0; }
    sleep 1
  done
  echo "${c:-null}"
  return 1
}
restarts() {
  k -n "$SYS" get pods -l control-plane=controller-manager -o json |
    jq -c '[.items[] | {pod: .metadata.name, restarts: ([.status.containerStatuses[]?.restartCount] | add)}]'
}
# children NS NAME prints how many of the five exist; a read that failed prints -1, so it is never taken for none.
children() {
  local got
  got=$(k -n "$1" get "inferencepool/$2" "deploy/$2-epp" "service/$2-epp" "rolebinding/$2-epp" "serviceaccount/$2-epp" --ignore-not-found -o name 2>>"$LOG") || { echo -1; return; }
  grep -c . <<<"$got"
}

mode() { run k -n "$A" patch inferencedeployment chat --type=merge -p "{\"spec\":{\"endpointSelection\":\"$1\"}}" || die "set $1"; }
# wait_off SECONDS prints how many of the five are left.
wait_off() {
  local end=$(($(date +%s) + $1)) n=5
  while [ "$(date +%s)" -lt "$end" ]; do
    n=$(children "$A" chat)
    [ "$n" = 0 ] && break
    sleep 1
  done
  echo "$n"
}
engine_uids() { k -n "$A" get pods -l "$CHAT_PODS" -o json | jq -c '[.items[].metadata.uid] | sort'; }
READY='.status == "True" and .observedGeneration == .generation'

# fetch_istio downloads the pinned Gateway API CRDs and istioctl.
fetch_istio() {
  fetch "$GATEWAY_API_URL" "$GATEWAY_CRDS_SHA256" "$WORK/gateway-api.yaml"
  fetch "$ISTIOCTL_URL" "$ISTIOCTL_SHA256" "$WORK/istioctl.tgz"
  tar -xzf "$WORK/istioctl.tgz" -C "$WORK" istioctl || die "unpack istioctl"
}
# edge installs Istio as a Gateway API gateway in a platform namespace, with a client Pod beside it.
# It is the way to a pool that does not pass the Go gateway.
edge() {
  run "$WORK/istioctl" --context "$KCTX" install -y --set profile=minimal \
    --set values.pilot.env.SUPPORT_GATEWAY_API_INFERENCE_EXTENSION=true --set values.pilot.env.ENABLE_GATEWAY_API_INFERENCE_EXTENSION=true \
    --set values.pilot.image="$ISTIO_PILOT_IMAGE" --set values.global.proxy.image="$ISTIO_PROXY_IMAGE" \
    --set values.pilot.resources.requests.cpu=100m --set values.pilot.resources.requests.memory=256Mi || die "istio"
  cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "edge"
apiVersion: v1
kind: Namespace
metadata: {name: $EDGE, labels: {platform.lkhun9311.github.io/role: platform}}
---
# The component label is what the tenant bundle's policies let through to engines and pickers.
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: edge, namespace: $EDGE, annotations: {networking.istio.io/service-type: ClusterIP}}
spec:
  gatewayClassName: istio
  infrastructure: {labels: {app.kubernetes.io/component: gateway}}
  listeners: [{name: http, port: 8000, protocol: HTTP, allowedRoutes: {namespaces: {from: All}}}]
---
# The picker serves TLS with a certificate it signs itself, so the client has to be told to speak TLS and not to verify.
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata: {name: chat-epp, namespace: $A}
spec: {host: chat-epp.$A.svc.cluster.local, trafficPolicy: {tls: {mode: SIMPLE, insecureSkipVerify: true}}}
---
# Istio replaces X-Request-Id otherwise, and the join from request to engine needs it.
apiVersion: networking.istio.io/v1alpha3
kind: EnvoyFilter
metadata: {name: keep-request-id, namespace: $EDGE}
spec:
  configPatches:
    - applyTo: NETWORK_FILTER
      match: {context: GATEWAY, listener: {filterChain: {filter: {name: envoy.filters.network.http_connection_manager}}}}
      patch:
        operation: MERGE
        value:
          typed_config:
            "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
            preserve_external_request_id: true
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $EDGE, labels: {app.kubernetes.io/component: gateway}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "$CURL_IMAGE", command: ["sleep", "86400"]}]
YAML
  run k -n "$EDGE" wait --for=condition=Programmed gateway/edge --timeout=180s || die "edge Programmed"
  run k -n "$EDGE" rollout status deploy/edge-istio --timeout=180s || die "edge rollout"
  run k -n "$EDGE" wait --for=condition=Ready pod/client --timeout=180s || die "client"
}
