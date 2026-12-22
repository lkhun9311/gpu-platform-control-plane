#!/usr/bin/env bash
# Runs InferenceDeployments with endpointSelection Delegated on kind: the operator under its own RBAC, llm-d's real endpoint picker, Istio as the pool's gateway and CPU stub engines (issue #969).
#
# Two tenants, each in the namespace config/tenant/bundle.yaml.tmpl renders, both with a delegated deployment called chat; the first also has a plain one called other.
# Each check lands in summary.json as pass or fail beside the facts it was decided on:
#   crd-missing      before the InferencePool CRD exists: the condition says so, both deployments serve, the operator does not restart
#   crd-installed    the condition turns True without an operator restart
#   picked           every request to the pool carries one destination, the address of the engine that served it, and that engine is tenant A's chat
#   network          a tenant's own Pod cannot reach the picker; a gateway Pod can
#   toggle           the mode goes off and on TOGGLES times while requests run through the Go gateway, and none fails
#   repair           a pool deleted by hand comes back
#   upgrade          the picker is replaced while requests run through the pool, and none fails
#   off              turning the mode off removes the five objects; requests sent to the pool afterwards are counted, not judged
#   delete           deleting the deployment removes the five objects, and the other tenant keeps its own
#
# It costs nothing: no GPU, no cloud.
# Stub engines say nothing about latency, cache locality or GPUs.
# The Go gateway does not use the picker yet (#970), so toggle is the product path, and picked and upgrade are the pool's own path through Istio.
#
#   OUT=dir      where logs and objects go; it must be empty or absent
#   KEEP=1       leaves the cluster up
#   MEM_GB=12    refuses to start with less memory available
#   KIND_CPUSET  CPUs to hold the kind node to
#
# Exit 0 is every check passing, 1 a check that failed, 2 a setup failure.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2
# shellcheck source=hack/gie-epp/versions.env
. hack/gie-epp/versions.env

CLUSTER=${CLUSTER:-delegated-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
A=serve-a
B=serve-b
EDGE=edge
TAG=delegated
TOGGLES=${TOGGLES:-3}
OUT=${OUT:-${TMPDIR:-/tmp}/delegated-routing-kind-$(date -u +%Y%m%dT%H%M%SZ)}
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

for tool in docker kind kubectl jq curl python3 go; do command -v "$tool" >/dev/null || die "missing tool $tool"; done
avail=$(awk '/MemAvailable/{print int($2/1048576)}' /proc/meminfo)
[ "$avail" -ge "${MEM_GB:-12}" ] || die "only $avail GiB available"
log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), cluster $CLUSTER, $avail GiB available"
log "$(kind version), $(kubectl version --client 2>/dev/null | head -1)"
git rev-parse HEAD >"$OUT/commit.txt"

log "== images, built from this commit"
BASE="gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5"
# image NAME PACKAGE BINARY ENTRYPOINT-JSON puts the binary where the manifests' command looks for it.
image() {
  mkdir -p "$WORK/bin/$1"
  CGO_ENABLED=0 GOOS=linux go build -o "$WORK/bin/$1/$3" "$2" >>"$LOG" 2>&1 || die "build $1"
  printf 'FROM %s\nCOPY %s /%s\nUSER 65532:65532\nENTRYPOINT %s\n' "$BASE" "$3" "$3" "$4" >"$WORK/bin/$1/Dockerfile"
  run docker build -t "$1:$TAG" "$WORK/bin/$1" || die "image $1"
}
image operator ./cmd manager '["/manager"]'
image gateway ./cmd/gateway gateway '["/gateway"]'
# The controller passes --model and --model-path; everything else a stub needs is in its entrypoint.
image stub ./cmd/benchharness benchharness '["/benchharness","stub-serve","--addr=:8090","--metrics","--tokens=8","--stub-request-log=engine"]'

log "== cluster"
fetch "$GATEWAY_API_URL" "$GATEWAY_CRDS_SHA256" "$WORK/gateway-api.yaml"
fetch "$GIE_CRD_URL" "$GIE_CRD_SHA256" "$WORK/gie.yaml"
fetch "$ISTIOCTL_URL" "$ISTIOCTL_SHA256" "$WORK/istioctl.tgz"
tar -xzf "$WORK/istioctl.tgz" -C "$WORK" istioctl || die "unpack istioctl"
run ko_create "$CLUSTER" "$KO_MARK" --image "$KIND_NODE_IMAGE" --kubeconfig "$KUBECONFIG" || die "kind create"
OWN_CLUSTER=1
[ -z "${KIND_CPUSET:-}" ] || run docker update --cpuset-cpus "$KIND_CPUSET" "$CLUSTER-control-plane" || die "pin the node"
for img in operator gateway stub; do run kind load docker-image "$img:$TAG" --name "$CLUSTER" || die "load $img"; done

log "== platform CRDs, operator with its own role, Go gateway, two tenants; no InferencePool CRD"
for d in crd operator gateway; do kubectl kustomize "config/$d" >"$WORK/$d.yaml" || die "render $d"; done
run k apply --server-side -f config/kueue-crds -f "$WORK/crd.yaml" || die "CRDs"
k create namespace "$SYS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
run k label namespace "$SYS" platform.lkhun9311.github.io/role=platform || die "label $SYS"
run k apply --server-side -f "$WORK/operator.yaml" || die "operator"
OP=deploy/gpu-platform-control-plane-controller-manager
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
infd "$A" chat 2 Delegated
infd "$A" other 1 Service
infd "$B" chat 1 Delegated
r=pass
c=$(wait_cond "$A" chat 120 '.reason == "InferencePoolCRDMissing" and .status == "False" and .phase == "Ready"') || r=fail
o=$(wait_cond "$A" other 120 '.phase == "Ready" and .reason == null') || r=fail
before=$(restarts)
[ "$(jq '[.[].restarts] | add' <<<"$before")" = 0 ] || r=fail
check crd-missing "$r" "$(jq -cn --argjson chat "$c" --argjson other "$o" --argjson operator "$before" '{chat: $chat, other: $other, operator: $operator}')"

log "== InferencePool CRD, picker"
run k apply --server-side -f "$WORK/gateway-api.yaml" -f "$WORK/gie.yaml" || die "Gateway API and InferencePool CRDs"
t0=$(date +%s)
r=pass
c=$(wait_cond "$A" chat 300 '.status == "True" and .reason == "PickerReady" and .observedGeneration == .generation') || r=fail
wait_cond "$B" chat 300 '.status == "True"' >/dev/null || r=fail
[ "$(restarts)" = "$before" ] || r=fail
check crd-installed "$r" "$(jq -cn --argjson chat "$c" --argjson s $(($(date +%s) - t0)) --argjson operator "$(restarts)" '{chat: $chat, seconds: $s, operator: $operator}')"
k -n "$A" get inferencepool,deploy,service,rolebinding,serviceaccount -o yaml >"$OUT/rendered.yaml" 2>>"$LOG"
[ "$r" = pass ] || die "the picker never became ready"

log "== Istio as the pool's gateway"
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
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: chat, namespace: $A}
spec:
  parentRefs: [{name: edge, namespace: $EDGE}]
  rules: [{backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: chat}]}]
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
---
# What a tenant's own training Pod would be: in the namespace, without a platform label.
apiVersion: v1
kind: Pod
metadata: {name: trainer, namespace: $A}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "$CURL_IMAGE", command: ["sleep", "86400"]}]
YAML
run k -n "$EDGE" wait --for=condition=Programmed gateway/edge --timeout=180s || die "edge Programmed"
run k -n "$EDGE" rollout status deploy/edge-istio --timeout=180s || die "edge rollout"
run k -n "$EDGE" wait --for=condition=Ready pod/client --timeout=180s || die "client"
run k -n "$A" wait --for=condition=Ready pod/trainer --timeout=180s || die "trainer"

POOL_URL=http://edge-istio.$EDGE.svc:8000/v1/chat/completions
PRODUCT_URL=http://gateway.$SYS.svc:8080/v1/chat/completions
# load.sh URL PREFIX WORKERS COUNT sends COUNT requests per worker, or runs until /tmp/PREFIX.stop exists when COUNT is 0.
# A streamed answer counts only when it is 200 and carries [DONE], so a cut stream is a failure.
cat >"$WORK/load.sh" <<'SH'
url=$1 prefix=$2 workers=$3 count=$4
for w in $(seq 1 "$workers"); do
  (
    i=0
    while [ ! -f "/tmp/$prefix.stop" ] && { [ "$count" = 0 ] || [ "$i" -lt "$count" ]; }; do
      i=$((i + 1))
      id="$prefix-$w-$i"
      out=$(curl -sN --max-time 20 -w 'CODE%{http_code}' -H "X-Request-Id: $id" -H 'Authorization: Bearer key-a' -H 'Content-Type: application/json' \
        -d "{\"model\":\"chat\",\"stream\":true,\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"hello $w $i\"}]}" "$url")
      done=false
      case "$out" in *'data: [DONE]'*) done=true ;; esac
      echo "{\"t\":$(date +%s),\"id\":\"$id\",\"code\":\"${out##*CODE}\",\"done\":$done}"
    done
  ) &
done
wait
SH
k -n "$EDGE" exec -i client -- sh -c 'cat >/tmp/load.sh' <"$WORK/load.sh" 2>>"$LOG" || die "copy the load script"
load() { kubectl --context "$KCTX" -n "$EDGE" exec client -- sh /tmp/load.sh "$@"; }
start_load() {
  load "$2" "$1" 4 0 >"$OUT/results/$1.jsonl" 2>>"$LOG" &
  LOAD_PID=$!
  sleep 5
}
stop_load() {
  sleep 5
  run k -n "$EDGE" exec client -- touch "/tmp/$1.stop" || die "stop the $1 load"
  wait "$LOAD_PID"
}
tally() {
  jq -cs '{sent: length, ok: (map(select(.code == "200" and .done)) | length),
    bad: (map(select((.code == "200" and .done) | not)) | group_by(.code) | map({code: .[0].code, n: length, first: (map(.t) | min), last: (map(.t) | max)}))}' "$OUT/results/$1.jsonl"
}
# all_ok NAME MINIMUM: a run too short to have covered the change proves nothing, so it fails.
all_ok() { [ "$(tally "$1" | jq --argjson min "$2" '.ok == .sent and .sent >= $min')" = true ]; }

log "== every request reaches the engine the picker chose"
end=$(($(date +%s) + 120))
n=0
until n=$((n + 1)) && load "$POOL_URL" "warm$n" 1 1 2>>"$LOG" | grep -q '"code":"200","done":true'; do
  [ "$(date +%s)" -lt "$end" ] || die "the pool never answered"
  sleep 2
done
load "$POOL_URL" picked 4 50 >"$OUT/results/picked.jsonl" 2>>"$LOG"
for ns in "$A" "$B"; do
  k -n "$ns" get pods -l app.kubernetes.io/name=inferencedeployment -o json >"$WORK/pods.json" || die "list the engines of $ns"
  jq -r '.items[] | [.metadata.name, .status.podIP, .metadata.labels["app.kubernetes.io/instance"]] | @tsv' "$WORK/pods.json" >"$WORK/pods.tsv"
  while IFS=$'\t' read -r pod ip inst; do
    k -n "$ns" logs "$pod" </dev/null >"$WORK/engine.log" 2>>"$LOG" || die "read the log of $ns/$pod"
    grep '"picked-' "$WORK/engine.log" | jq -c --arg ns "$ns" --arg inst "$inst" --arg ep "$ip:8090" '. + {namespace: $ns, deployment: $inst, endpoint: $ep}'
  done <"$WORK/pods.tsv"
done >"$OUT/results/picked-engines.jsonl"
facts=$(python3 -I hack/delegated-routing-score.py "$OUT/results/picked.jsonl" "$OUT/results/picked-engines.jsonl" "$A" chat 2>>"$LOG") || facts='{"sent": 0, "wrong": -1}'
r=fail
[ "$(jq '.sent == 200 and .wrong == 0' <<<"$facts")" = true ] && r=pass
check picked "$r" "$facts"

log "== who may reach the picker"
# The picker's gRPC server answers a plain HTTP/2 GET with a status, so a status is proof of reaching it and curl's exit 7 or 28 is a refused or dropped connection.
# Anything else, a failed exec or lookup among them, decides neither and fails the check.
reach() {
  k -n "$1" exec "$2" -- curl -sk -o /dev/null -w '{"status":"%{http_code}","curlExit":%{exitcode}}' --http2 --max-time 5 "https://chat-epp.$A.svc:9002/" 2>>"$LOG"
}
trainer=$(reach "$A" trainer)
gatewaypod=$(reach "$EDGE" client)
r=fail
if [ "$(jq '.status == "000" and (.curlExit == 7 or .curlExit == 28)' <<<"${trainer:-null}")" = true ] &&
  [ "$(jq '.status != "000" and .curlExit == 0' <<<"${gatewaypod:-null}")" = true ]; then r=pass; fi
check network "$r" "$(jq -cn --argjson t "${trainer:-null}" --argjson g "${gatewaypod:-null}" '{trainer: $t, gateway: $g}')"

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

log "== off and on $TOGGLES times under product traffic"
engines=$(engine_uids)
start_load toggle "$PRODUCT_URL"
r=pass
for _ in $(seq 1 "$TOGGLES"); do
  mode Service
  [ "$(wait_off 60)" = 0 ] || r=fail
  sleep 3
  mode Delegated
  wait_cond "$A" chat 180 "$READY" >/dev/null || r=fail
  sleep 3
done
stop_load toggle
same=false
[ "$(engine_uids)" = "$engines" ] && same=true
{ all_ok toggle 100 && [ "$same" = true ]; } || r=fail
check toggle "$r" "$(jq -cn --argjson t "$(tally toggle)" --argjson n "$TOGGLES" --argjson same "$same" '{requests: $t, cycles: $n, sameEnginePods: $same}')"

log "== a pool deleted by hand comes back"
run k -n "$A" delete inferencepool chat || die "delete the pool"
t0=$(date +%s)
r=fail
while [ $(($(date +%s) - t0)) -lt 90 ]; do
  k -n "$A" get inferencepool chat >/dev/null 2>&1 && { r=pass; break; }
  sleep 1
done
check repair "$r" "$(jq -cn --argjson s $(($(date +%s) - t0)) '{seconds: $s}')"

log "== the picker is replaced under pool traffic"
end=$(($(date +%s) + 120))
n=0
until n=$((n + 1)) && load "$POOL_URL" "rewarm$n" 1 5 2>>"$LOG" | jq -se 'length == 5 and all(.code == "200")' >/dev/null; do
  [ "$(date +%s)" -lt "$end" ] || die "the pool did not answer after the repair"
  sleep 2
done
old=$(k -n "$A" get pods -l "$PICKER_PODS" -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)][0].metadata.uid')
start_load upgrade "$POOL_URL"
# The same bits under another reference: what changes is the Pod template, as on an operator upgrade.
run k -n "$SYS" patch "$OP" --type=json \
  -p "[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--endpoint-picker-image=$EPP_IMAGE_REPO:$EPP_IMAGE_TAG@$EPP_IMAGE_DIGEST\"}]" || die "operator flag"
run k -n "$SYS" rollout status "$OP" --timeout=180s || die "operator rollout after the flag"
r=fail
end=$(($(date +%s) + 300))
while [ "$(date +%s)" -lt "$end" ]; do
  pods=$(k -n "$A" get pods -l "$PICKER_PODS" -o json | jq -c '[.items[].metadata.uid]') || pods='[]'
  [ "$(jq --arg old "$old" 'length == 1 and .[0] != $old' <<<"$pods")" = true ] && { r=pass; break; }
  sleep 2
done
stop_load upgrade
all_ok upgrade 100 || r=fail
check upgrade "$r" "$(jq -cn --argjson t "$(tally upgrade)" '{requests: $t}')"

k get pods -A -o json | jq -r '.items[] | . as $p | .status.containerStatuses[]? | [$p.metadata.namespace, $p.metadata.name, .image, .imageID, .restartCount] | @tsv' >"$OUT/images.tsv"
k -n "$A" logs deploy/chat-epp >"$OUT/picker.log" 2>&1

log "== off under pool traffic"
start_load off "$POOL_URL"
mode Service
left=$(wait_off 60)
stop_load off
r=pass
[ "$left" = 0 ] || r=fail
c=$(cond "$A" chat)
[ "$(jq '.reason == null and .phase == "Ready"' <<<"$c")" = true ] || r=fail
check off "$r" "$(jq -cn --argjson left "$left" --argjson c "$c" --argjson t "$(tally off)" '{left: $left, deployment: $c, poolRequestsNotJudged: $t}')"

log "== delete"
mode Delegated
wait_cond "$A" chat 180 "$READY" >/dev/null || log "  the picker was not ready before the delete"
had=$(children "$A" chat)
run k -n "$A" delete inferencedeployment chat --wait=true --timeout=60s || die "delete chat"
left=$(wait_off 60)
theirs=$(children "$B" chat)
r=fail
[ "$had" = 5 ] && [ "$left" = 0 ] && [ "$theirs" = 5 ] && r=pass
check delete "$r" "$(jq -cn --argjson had "$had" --argjson left "$left" --argjson b "$theirs" '{before: $had, left: $left, otherTenants: $b}')"

k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
jq -s --arg commit "$(cat "$OUT/commit.txt")" --arg cluster "$CLUSTER" \
  '{commit: $commit, cluster: $cluster, checks: ., verdict: (if length == 9 and all(.result == "pass") then "pass" else "fail" end)}' "$OUT/checks.jsonl" >"$OUT/summary.json"
log "verdict $(jq -r .verdict "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
