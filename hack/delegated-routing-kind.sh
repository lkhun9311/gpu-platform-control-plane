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

NAME=delegated-routing
# shellcheck source=hack/lib/delegated-kind.sh
. hack/lib/delegated-kind.sh || exit 2

begin
log "== images, built from this commit"
images

log "== cluster"
fetch "$GATEWAY_API_URL" "$GATEWAY_CRDS_SHA256" "$WORK/gateway-api.yaml"
fetch "$ISTIOCTL_URL" "$ISTIOCTL_SHA256" "$WORK/istioctl.tgz"
tar -xzf "$WORK/istioctl.tgz" -C "$WORK" istioctl || die "unpack istioctl"
cluster operator gateway stub

log "== platform CRDs, operator with its own role, Go gateway, two tenants; no InferencePool CRD"
platform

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
