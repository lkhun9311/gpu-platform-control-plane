#!/usr/bin/env bash
# Holds config/policy/tenant-pool-ownership.yaml against the real Gateway API and InferencePool CRDs on kind, and shows what it keeps out by taking it away (issue #971).
#
# The cluster is hack/lib/delegated-kind.sh's: two tenants, each with a delegated deployment called chat, the first also with a plain one called other, and Istio as a Gateway API gateway in front of the pools.
# Every write here is an administrator's, because RBAC already refuses a tenant's.
# Each check lands in summary.json as pass or fail beside the facts it was decided on:
#   policy         the API server finds nothing in the policies that the kinds' schemas do not have
#   refused        a pool wider than its deployment, a route to the other tenant's pool and the grant for one are refused, each with the policy's own message
#   own            the operator's pools of both tenants are admitted, and go off and on again
#   letgo          with a pool from before the policies that breaks them among what it owns, a deployment is deleted in the foreground, in the background and orphaning, and so is such a pool itself; nothing is left in deletion, with the operator stopped
#   isolated       every request through tenant A's pool is served by tenant A's chat, and through tenant B's by tenant B's
#   without        the same three objects with the policies removed: the wide pool reaches the neighbour's engines, and the route reaches the other tenant's; without this the checks above would prove nothing
#
# It costs nothing: no GPU, no cloud.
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

NAME=pool-ownership
# shellcheck source=hack/lib/delegated-kind.sh
. hack/lib/delegated-kind.sh || exit 2

begin
log "== images, built from this commit"
images
log "== cluster, platform, CRDs, policies"
fetch_istio
cluster operator gateway stub
platform
run k apply --server-side -f "$WORK/gateway-api.yaml" -f "$WORK/gie.yaml" || die "Gateway API and InferencePool CRDs"
run k wait --for=condition=Established crd --all --timeout=120s || die "CRDs Established"
kubectl kustomize config/policy >"$WORK/policy.yaml" || die "render config/policy"
run k apply -f "$WORK/policy.yaml" || die "policies"
POLICIES=(tenant-pool-ownership tenant-pool-ownership-routes tenant-pool-ownership-grants)

end=$(($(date +%s) + 60))
until types=$(k get validatingadmissionpolicy "${POLICIES[@]}" -o json | jq -c '[.items[] | {name: .metadata.name, checked: (.status.typeChecking != null and .status.observedGeneration == .metadata.generation), warnings: (.status.typeChecking.expressionWarnings // [])}]') &&
  [ "$(jq 'length == 3 and all(.checked)' <<<"$types")" = true ]; do
  [ "$(date +%s)" -lt "$end" ] || break
  sleep 1
done
r=fail
[ "$(jq 'length == 3 and all(.checked and .warnings == [])' <<<"$types")" = true ] && r=pass
check policy "$r" "$types"

# wide is a pool made by hand over every engine of tenant A's namespace; with no picker of its own it lets the gateway choose, which is what FailOpen means.
wide() {
  cat <<YAML
apiVersion: inference.networking.k8s.io/v1
kind: InferencePool
metadata: {name: wide, namespace: $A}
spec:
  selector: {matchLabels: {app.kubernetes.io/name: inferencedeployment}}
  targetPorts: [{number: 8090}]
  endpointPickerRef: {name: nobody, port: {number: 9002}, failureMode: FailOpen}
YAML
}
# cross is a route in tenant B's namespace to tenant A's pool.
cross() {
  cat <<YAML
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: cross, namespace: $B}
spec:
  hostnames: [cross.test]
  parentRefs: [{name: edge, namespace: $EDGE}]
  rules: [{backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: chat, namespace: $A}]}]
YAML
}
grant() {
  cat <<YAML
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata: {name: cross, namespace: $A}
spec:
  from: [{group: gateway.networking.k8s.io, kind: HTTPRoute, namespace: $B}]
  to: [{group: inference.networking.k8s.io, kind: InferencePool}]
YAML
}
# enforced waits until a policy refuses all three, under a name nothing has yet, or the pool from before would pass for a refusal; the API server starts enforcing a policy a moment after it is stored.
enforced() {
  local end o said
  end=$(($(date +%s) + 60))
  for o in wide cross grant; do
    until said=$("$o" | sed 's/{name: [a-z]*, namespace:/{name: probe, namespace:/' | k create --dry-run=server -f - 2>&1)
      echo "$said" >>"$LOG"
      [[ $said == *"ValidatingAdmissionPolicy 'tenant-pool-ownership"* ]]; do
      [ "$(date +%s)" -lt "$end" ] || die "the policies were not enforced within a minute"
      sleep 1
    done
  done
}
log "== an administrator's three attempts"
enforced
r=pass
facts='{}'
for o in wide cross grant; do
  out=$("$o" | k create -f - 2>&1) && r=fail
  echo "$out" >"$OUT/results/refused-$o.txt"
  # The message names the policy, so a refusal by anything else does not pass for it.
  case "$out" in *"ValidatingAdmissionPolicy 'tenant-pool-ownership"*) said=true ;; *) said=false r=fail ;; esac
  facts=$(jq -c --arg o "$o" --argjson said "$said" --arg m "$(tail -1 <<<"$out" | sed 's/.*denied request: //')" '. + {($o): {byThePolicy: $said, message: $m}}' <<<"$facts")
done
check refused "$r" "$facts"

log "== the operator's own"
infd "$A" chat 2 Delegated
infd "$A" other 1 Service
infd "$B" chat 1 Delegated
r=pass
wait_cond "$A" chat 300 "$READY" >/dev/null || r=fail
wait_cond "$B" chat 300 "$READY" >/dev/null || r=fail
wait_cond "$A" other 120 '.phase == "Ready"' >/dev/null || r=fail
mode Service
off=$(wait_off 60)
[ "$off" = 0 ] || r=fail
mode Delegated
wait_cond "$A" chat 180 "$READY" >/dev/null || r=fail
[ "$r" = pass ] || die "the operator's pools were not admitted"

log "== through each tenant's pool"
edge
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "each tenant's own route"
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: chat, namespace: $A}
spec:
  hostnames: [a.test]
  parentRefs: [{name: edge, namespace: $EDGE}]
  rules: [{backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: chat}]}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: chat, namespace: $B}
spec:
  hostnames: [b.test]
  parentRefs: [{name: edge, namespace: $EDGE}]
  rules: [{backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: chat}]}]
---
apiVersion: networking.istio.io/v1
kind: DestinationRule
metadata: {name: chat-epp, namespace: $B}
spec: {host: chat-epp.$B.svc.cluster.local, trafficPolicy: {tls: {mode: SIMPLE, insecureSkipVerify: true}}}
YAML
# send HOST PREFIX COUNT sends plain requests through the edge and prints how many were answered 200.
send() {
  k -n "$EDGE" exec client -- sh -c "ok=0; for i in \$(seq 1 $3); do c=\$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 -H 'Host: $1' -H \"X-Request-Id: $2-\$i\" -H 'Content-Type: application/json' -d '{\"model\":\"chat\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":4}' http://edge-istio.$EDGE.svc:8000/v1/chat/completions); [ \"\$c\" = 200 ] && ok=\$((ok+1)); done; echo \$ok" 2>>"$LOG"
}
# answering HOST SECONDS waits until the edge answers for the host.
answering() {
  local end=$(($(date +%s) + $2)) n=0
  until n=$((n + 1)) && [ "$(send "$1" "warm-$1-$n" 1)" = 1 ]; do
    [ "$(date +%s)" -lt "$end" ] || return 1
    sleep 2
  done
}
# served PREFIX counts the requests each deployment's engines logged, as namespace/deployment.
served() {
  local ns pod inst
  for ns in "$A" "$B"; do
    k -n "$ns" get pods -l app.kubernetes.io/name=inferencedeployment -o json | jq -r '.items[] | [.metadata.name, .metadata.labels["app.kubernetes.io/instance"]] | @tsv' >"$WORK/pods.tsv" || die "list the engines of $ns"
    while IFS=$'\t' read -r pod inst; do
      k -n "$ns" logs "$pod" </dev/null >"$WORK/engine.log" 2>>"$LOG" || die "read the log of $ns/$pod"
      jq -cn --arg k "$ns/$inst" --argjson n "$(grep -c "\"$1-" "$WORK/engine.log")" '{($k): $n}'
    done <"$WORK/pods.tsv"
  done | jq -cs 'reduce (.[] | to_entries[]) as $e ({}; .[$e.key] = (.[$e.key] // 0) + $e.value)'
}
answering a.test 120 || die "tenant A's pool never answered"
answering b.test 120 || die "tenant B's pool never answered"
oka=$(send a.test own-a 100)
okb=$(send b.test own-b 100)
sa=$(served own-a)
sb=$(served own-b)
r=fail
[ "$oka" = 100 ] && [ "$okb" = 100 ] && [ "$(jq --arg a "$A/chat" 'with_entries(select(.value > 0)) == {($a): 100}' <<<"$sa")" = true ] &&
  [ "$(jq --arg b "$B/chat" 'with_entries(select(.value > 0)) == {($b): 100}' <<<"$sb")" = true ] && r=pass
check isolated "$r" "$(jq -cn --argjson a "$sa" --argjson b "$sb" --argjson oka "$oka" --argjson okb "$okb" '{throughA: {ok: $oka, servedBy: $a}, throughB: {ok: $okb, servedBy: $b}}')"

log "== the same three without the policies"
run k delete validatingadmissionpolicybinding "${POLICIES[@]}" || die "remove the bindings"
end=$(($(date +%s) + 60))
until wide | k create --dry-run=server -f - >>"$LOG" 2>&1; do
  [ "$(date +%s)" -lt "$end" ] || die "the policy was still enforced a minute after its binding went"
  sleep 1
done
{ wide; echo ---; cross; echo ---; grant; echo ---; cat <<YAML
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: wide, namespace: $A}
spec:
  hostnames: [wide.test]
  parentRefs: [{name: edge, namespace: $EDGE}]
  rules: [{backendRefs: [{group: inference.networking.k8s.io, kind: InferencePool, name: wide}]}]
YAML
} | k apply -f - >>"$LOG" 2>&1 || die "the three objects without the policies"
# Pools that break the rules, owned the way the operator's are, so the deletes below have the garbage collector write objects the policies refuse.
# owner NAMESPACE DEPLOYMENT is a reference to it that blocks its deletion in the foreground.
owner() {
  k -n "$1" get inferencedeployment "$2" -o json | jq -c '{apiVersion, kind, name: .metadata.name, uid: .metadata.uid, blockOwnerDeletion: true}'
}
# bad NAME NAMESPACE OWNERS copies the wide pool.
bad() {
  wide | k create --dry-run=client -o json -f - | jq --arg name "$1" --arg ns "$2" --argjson owners "$3" '.metadata = {name: $name, namespace: $ns, ownerReferences: $owners}' | k apply -f - >>"$LOG" 2>&1 || die "the pool $1"
}
chat=$(owner "$A" chat) other=$(owner "$A" other) chatb=$(owner "$B" chat)
bad wide "$A" "[$chat,$other]"
bad foreground "$A" "[$other]"
bad background "$B" "[$chatb]"
answering wide.test 60
okw=$(send wide.test nopolicy-wide 60)
answering cross.test 60
okc=$(send cross.test nopolicy-cross 20)
sw=$(served nopolicy-wide)
sc=$(served nopolicy-cross)
k -n "$B" get httproute cross -o json | jq -c '.status.parents' >"$OUT/results/cross-status.json"
r=fail
[ "$(jq --arg o "$A/other" '.[$o] > 0' <<<"$sw")" = true ] && [ "$(jq --arg a "$A/chat" '.[$a] > 0' <<<"$sc")" = true ] && r=pass
check without "$r" "$(jq -cn --argjson w "$sw" --argjson c "$sc" --argjson okw "$okw" --argjson okc "$okc" '{throughTheWidePool: {ok: $okw, servedBy: $w}, throughTenantBsRoute: {ok: $okc, servedBy: $c}}')"

check own pass "$(jq -cn --argjson off "$off" '{leftWhenTheModeWentOff: $off, readyAgain: true}')"

log "== back on, and every kind of delete"
run k -n "$B" delete httproute cross || die "delete the crossing route"
run k -n "$A" delete referencegrant cross || die "delete the grant"
run k -n "$A" delete httproute wide || die "delete the wide pool's route"
run k apply -f "$WORK/policy.yaml" || die "policies again"
enforced
# gone NAMESPACE KIND NAME waits until the object is no more, which one stuck in deletion never is.
gone() {
  run k -n "$1" wait --for=delete "$2/$3" --timeout=60s
}
# owners NAME lists who still owns a pool of tenant A.
owners() {
  k -n "$A" get inferencepool "$1" -o json | jq -c '[.metadata.ownerReferences // [] | .[].name]'
}
# The operator is stopped, because it makes a deployment's children again while the garbage collector deletes them in the foreground, and that alone keeps the deployment in deletion.
k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
run k -n "$SYS" scale "$OP" --replicas=0 || die "stop the operator"
end=$(($(date +%s) + 60))
until [ "$(k -n "$SYS" get "$OP" -o jsonpath='{.status.replicas}')" = "" ]; do
  [ "$(date +%s)" -lt "$end" ] || die "the operator did not stop"
  sleep 1
done
r=pass
# Its pool with one more owner stays and loses the reference; the other goes with it.
run k -n "$A" delete inferencedeployment other --cascade=foreground --timeout=60s || r=fail
gone "$A" inferencepool foreground || r=fail
afterForeground=$(owners wide)
[ "$afterForeground" = '["chat"]' ] || r=fail
run k -n "$B" delete inferencedeployment chat --cascade=background --timeout=60s || r=fail
gone "$B" inferencepool background || r=fail
gone "$B" inferencepool chat || r=fail
run k -n "$A" delete inferencedeployment chat --cascade=orphan --timeout=60s || r=fail
afterOrphan=$(owners wide) ownAfterOrphan=$(owners chat)
[ "$afterOrphan$ownAfterOrphan" = '[][]' ] || r=fail
# The API server puts the finalizer on in the delete itself, and the garbage collector takes it off in an update.
run k -n "$A" delete inferencepool wide --cascade=foreground --timeout=60s || r=fail
run k -n "$A" delete inferencepool chat --cascade=orphan --timeout=60s || r=fail
left=$(for ns in "$A" "$B"; do k -n "$ns" get inferencedeployments,inferencepools -o json; done | jq -cs '[.[].items[] | .kind + "/" + .metadata.name]')
[ "$left" = '[]' ] || r=fail
check letgo "$r" "$(jq -cn --argjson f "${afterForeground:-null}" --argjson o "${afterOrphan:-null}" --argjson c "${ownAfterOrphan:-null}" --argjson left "${left:-null}" \
  '{ownersOfTheWidePool: {afterForeground: $f, afterOrphan: $o}, ownersOfTheOperatorsPoolAfterOrphan: $c, left: $left}')"

jq -s --arg commit "$(cat "$OUT/commit.txt")" --arg cluster "$CLUSTER" \
  '{commit: $commit, cluster: $cluster, checks: ., verdict: (if length == 6 and all(.result == "pass") then "pass" else "fail" end)}' "$OUT/checks.jsonl" >"$OUT/summary.json"
log "verdict $(jq -r .verdict "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
