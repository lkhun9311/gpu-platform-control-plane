#!/usr/bin/env bash
# Sends product requests through the Go gateway to delegated deployments on kind, and joins three separate accounts of each: the gateway's response headers, the picker's log and the engines' logs (issue #970).
#
# The cluster is hack/lib/delegated-kind.sh's: the operator and the gateway under their own roles, two tenants in the default-deny bundle, CPU stub engines.
# First hack/forcedpicker stands in for llm-d's picker, so which engine must serve is known beforehand; then llm-d's own picker runs.
# Each check lands in summary.json as pass or fail beside the facts it was decided on:
#   base           the gateway of BASE_REF, with the same forced picker: some requests reach an engine that was not chosen, or the checks below could not fail
#   forced         every response comes from the one Pod the picker was told to name, for each of the two Pods in turn
#   foreign        a picker naming another tenant's engine: every request refused, and no engine logs one
#   down           no picker: every request refused with a code naming it and no engine logs one, while the engines answer a direct probe and a deployment without the mode serves
#   back           the picker returns: seconds to the first answer
#   replaced       another Service under the picker's name, and then a slice made by hand: every request refused and none seen by the picker behind them, which does see requests once the recorded UID is changed to its Service's
#   llm-d          llm-d's picker: every request served by the Pod its own log names for that question
#   toggle         the mode goes off and on TOGGLES times under load, and no request fails
#   upgrade        llm-d's picker is replaced under load, and no request fails or goes around it
#   engines        the engines are replaced under load, once with the mode on and once with it off; counted beside each other, and judged only on nothing going around the picker
#
# It costs nothing: no GPU, no cloud.
# Stub engines say nothing about latency, cache locality or GPUs.
#
#   OUT=dir      where logs and objects go; it must be empty or absent
#   BASE_REF     a commit whose gateway does not ask pickers; empty skips the base check, and the verdict is then "partial"
#   KEEP=1       leaves the cluster up
#   MEM_GB=12    refuses to start with less memory available
#   KIND_CPUSET  CPUs to hold the kind node to
#
# Exit 0 is every check passing, 1 a check that failed or was skipped, 2 a setup failure.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2
# shellcheck source=hack/gie-epp/versions.env
. hack/gie-epp/versions.env

NAME=delegated-traffic
# shellcheck source=hack/lib/delegated-kind.sh
. hack/lib/delegated-kind.sh || exit 2

begin
log "== images, built from this commit"
images
image forcedpicker ./hack/forcedpicker forcedpicker '["/forcedpicker"]'
extra=(forcedpicker)
if [ -n "${BASE_REF:-}" ]; then
  mkdir -p "$WORK/base"
  git archive "$BASE_REF" | tar -x -C "$WORK/base" || die "read $BASE_REF"
  git rev-parse "$BASE_REF" >"$OUT/base-commit.txt"
  image basegateway ./cmd/gateway gateway '["/gateway"]' "$WORK/base"
  extra+=(basegateway)
fi

log "== cluster, platform, InferencePool CRD, the forced picker"
cluster operator gateway stub "${extra[@]}"
platform
run k apply --server-side -f "$WORK/gie.yaml" || die "InferencePool CRD"
run k wait --for=condition=Established crd/inferencepools.inference.networking.k8s.io --timeout=60s || die "InferencePool CRD Established"
# picker_image IMAGE has the operator render that picker everywhere; an empty one is the operator's own default.
OPERATOR_ARGS=$(k -n "$SYS" get "$OP" -o json | jq -c '.spec.template.spec.containers[0].args')
picker_image() {
  local args
  # At 3 llm-d's picker logs which engine it chose, which is the account the gateway cannot write for it.
  args=$(jq -c '. + ["--endpoint-picker-verbosity=3"]' <<<"$OPERATOR_ARGS")
  [ -z "$1" ] || args=$(jq -c --arg a "--endpoint-picker-image=$1" '. + [$a]' <<<"$args")
  run k -n "$SYS" patch "$OP" --type=json -p "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/args\",\"value\":$args}]" || die "picker image $1"
  run k -n "$SYS" rollout status "$OP" --timeout=180s || die "operator rollout for picker image $1"
}
picker_image "forcedpicker:$TAG"
infd "$A" chat 2 Delegated
infd "$A" other 1 Service
infd "$B" chat 1 Delegated
# in_force NS waits until the gateway may send requests to the picker.
in_force() {
  local end=$(($(date +%s) + 300))
  wait_cond "$1" chat 300 "$READY" >/dev/null || return 1
  until [ "$(k -n "$1" get inferencedeployment chat -o jsonpath='{.status.endpointSelection}')" = Delegated ]; do
    [ "$(date +%s)" -lt "$end" ] || return 1
    sleep 1
  done
}
in_force "$A" || die "the picker of $A never took over"
in_force "$B" || die "the picker of $B never took over"
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "client"
apiVersion: v1
kind: Namespace
metadata: {name: $EDGE, labels: {platform.lkhun9311.github.io/role: platform}}
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $EDGE, labels: {app.kubernetes.io/component: gateway}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "$CURL_IMAGE", command: ["sleep", "86400"]}]
YAML
run k -n "$EDGE" wait --for=condition=Ready pod/client --timeout=180s || die "client"

# load.sh PREFIX WORKERS COUNT MODEL sends COUNT requests per worker, or runs until /tmp/PREFIX.stop exists when COUNT is 0.
# A streamed answer counts only when it is 200 and carries [DONE], so a cut stream is a failure.
cat >"$WORK/load.sh" <<'SH'
prefix=$1 workers=$2 count=$3 model=$4 url=$5
for w in $(seq 1 "$workers"); do
  (
    i=0
    hf="/tmp/$prefix.$w.headers"
    while [ ! -f "/tmp/$prefix.stop" ] && { [ "$count" = 0 ] || [ "$i" -lt "$count" ]; }; do
      i=$((i + 1))
      id="$prefix-$w-$i"
      out=$(curl -sN --max-time 20 -D "$hf" -w 'CODE%{http_code}' -H "X-Request-Id: $id" -H 'Authorization: Bearer key-a' -H 'Content-Type: application/json' \
        -d "{\"model\":\"$model\",\"stream\":true,\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"hello $w $i\"}]}" "$url")
      done=false
      case "$out" in *'data: [DONE]'*) done=true ;; esac
      error=$(printf '%s' "$out" | sed -n 's/.*"error":{"code":"\([a-z_]*\)".*/\1/p')
      headers=$(tr -d '\r' <"$hf" | awk -F': ' 'BEGIN { n["x-endpoint-selection"]="selection"; n["x-endpoint-picked"]="picked"; n["x-endpoint-served"]="served"; n["x-endpoint-pick-id"]="pickId" }
        { k = tolower($1); if (k in n) { printf "%s\"%s\":\"%s\"", s, n[k], $2; s = "," } }')
      echo "{\"t\":$(date +%s),\"id\":\"$id\",\"code\":\"${out##*CODE}\",\"done\":$done,\"error\":\"$error\",\"headers\":{$headers}}"
    done
  ) &
done
wait
SH
k -n "$EDGE" exec -i client -- sh -c 'cat >/tmp/load.sh' <"$WORK/load.sh" 2>>"$LOG" || die "copy the load script"
load() { kubectl --context "$KCTX" -n "$EDGE" exec client -- sh /tmp/load.sh "$1" "$2" "$3" "${4:-chat}" "http://gateway.$SYS.svc:8080/v1/chat/completions"; }
start_load() {
  load "$1" 4 0 >"$OUT/results/$1.jsonl" 2>>"$LOG" &
  LOAD_PID=$!
  sleep 5
}
stop_load() {
  sleep 5
  run k -n "$EDGE" exec client -- touch "/tmp/$1.stop" || die "stop the $1 load"
  wait "$LOAD_PID"
}
# tally NAME: what came back, by status and error code, and by who the gateway says chose.
tally() {
  jq -cs '{sent: length, ok: (map(select(.code == "200" and .done)) | length),
    chosenBy: (map(select(.code == "200" and .done)) | group_by(.headers.selection) | map({(.[0].headers.selection // "nothing said"): length}) | add),
    pickedIsServed: (map(select(.code == "200" and .headers.selection == "Delegated")) | all(.headers.picked == .headers.served)),
    bad: (map(select((.code == "200" and .done) | not)) | group_by([.code, .error]) | map({code: .[0].code, error: .[0].error, n: length}))}' "$OUT/results/$1.jsonl"
}
# engine_rows PREFIX: every engine's own lines for these requests, with whose log they are in.
engine_rows() {
  local ns pod ip inst
  for ns in "$A" "$B"; do
    k -n "$ns" get pods -l app.kubernetes.io/name=inferencedeployment -o json >"$WORK/pods.json" || die "list the engines of $ns"
    jq -r '.items[] | [.metadata.name, .status.podIP, .metadata.labels["app.kubernetes.io/instance"]] | @tsv' "$WORK/pods.json" >"$WORK/pods.tsv"
    while IFS=$'\t' read -r pod ip inst; do
      k -n "$ns" logs "$pod" </dev/null >"$WORK/engine.log" 2>>"$LOG" || die "read the log of $ns/$pod"
      grep "\"$1-" "$WORK/engine.log" | jq -c --arg ns "$ns" --arg inst "$inst" --arg pod "$pod" --arg ep "$ip:8090" '. + {namespace: $ns, deployment: $inst, pod: $pod, endpoint: $ep}'
    done <"$WORK/pods.tsv"
  done >"$OUT/results/$1-engines.jsonl"
}
# picker_rows PREFIX: what the picker of tenant A logged as its choices.
picker_rows() {
  k -n "$A" logs deploy/chat-epp >"$WORK/picker.log" 2>>"$LOG" || die "read the picker's log"
  grep 'Request handled' "$WORK/picker.log" | jq -c '{"x-request-id": .["x-request-id"], endpoint}' >"$OUT/results/$1-picker.jsonl"
}
# joined PREFIX [POD] scores finished requests on all three accounts.
joined() {
  engine_rows "$1"
  picker_rows "$1"
  python3 -I hack/delegated-traffic-score.py "$OUT/results/$1.jsonl" "$OUT/results/$1-picker.jsonl" "$OUT/results/$1-engines.jsonl" "$A" chat "${@:2}" 2>>"$LOG" || echo '{"sent": 0, "wrong": -1}'
}
# force ENDPOINT tells the forced picker what to name.
force() { run k -n "$A" annotate --overwrite inferencepool chat "forced-picker.lkhun9311.github.io/endpoint=$1" || die "force $1"; }
wait_served() { # PREFIX SECONDS: prints how long the first full answer took
  local t0 n=0
  t0=$(date +%s)
  until n=$((n + 1)) && load "$1$n" 1 1 2>>"$LOG" | grep -q '"code":"200","done":true'; do
    [ $(($(date +%s) - t0)) -lt "$2" ] || { echo -1; return 1; }
    sleep 1
  done
  echo $(($(date +%s) - t0))
}
gateway_image() {
  run k -n "$SYS" set image deploy/gateway "gateway=$1:$TAG" || die "gateway image $1"
  run k -n "$SYS" rollout status deploy/gateway --timeout=180s || die "gateway rollout $1"
}

k -n "$A" get pods -l "$CHAT_PODS" -o json | jq -r '.items[] | [.metadata.name, .status.podIP] | @tsv' | sort >"$WORK/chat.tsv"
mapfile -t names < <(cut -f1 "$WORK/chat.tsv")
mapfile -t ips < <(cut -f2 "$WORK/chat.tsv")
[ "${#names[@]}" = 2 ] || die "expected two engines, found ${#names[@]}"

if [ -n "${BASE_REF:-}" ]; then
  log "== the gateway of the base, with the same forced picker"
  gateway_image basegateway
  force "${ips[0]}:8090"
  wait_served basewarm 60 >/dev/null || die "the base gateway never answered"
  load base 4 25 >"$OUT/results/base.jsonl" 2>>"$LOG"
  engine_rows base
  facts=$(jq -cs --arg forced "${names[0]}" --slurpfile sent "$OUT/results/base.jsonl" '{sent: ($sent | length), forced: $forced, servedBy: (group_by(.pod) | map({(.[0].pod): length}) | add), elsewhere: (map(select(.pod != $forced)) | length)}' "$OUT/results/base-engines.jsonl")
  r=fail
  [ "$(jq '.sent == 100 and .elsewhere > 0' <<<"$facts")" = true ] && r=pass
  check base "$r" "$facts"
  gateway_image gateway
fi

log "== every response comes from the Pod the picker was told to name"
r=pass
facts='[]'
for i in 0 1; do
  force "${ips[$i]}:8090"
  wait_served "forcedwarm$i" 60 >/dev/null || die "the forced picker's engine never answered"
  load "forced$i" 4 50 >"$OUT/results/forced$i.jsonl" 2>>"$LOG"
  f=$(joined "forced$i" "${names[$i]}")
  [ "$(jq '.sent == 200 and .wrong == 0' <<<"$f")" = true ] || r=fail
  facts=$(jq -c --argjson f "$f" '. + [$f]' <<<"$facts")
done
check forced "$r" "$facts"

log "== a picker that names another tenant's engine"
force "$(k -n "$B" get pods -l "$CHAT_PODS" -o jsonpath='{.items[0].status.podIP}'):8090"
load foreign 4 5 >"$OUT/results/foreign.jsonl" 2>>"$LOG"
engine_rows foreign
t=$(tally foreign)
seen=$(grep -c . "$OUT/results/foreign-engines.jsonl")
r=fail
[ "$(jq '.sent == 20 and .ok == 0 and (.bad | length) == 1 and .bad[0].code == "503" and .bad[0].error == "endpoint_pick_invalid"' <<<"$t")" = true ] && [ "$seen" = 0 ] && r=pass
check foreign "$r" "$(jq -cn --argjson t "$t" --argjson seen "$seen" '{requests: $t, loggedByAnyEngine: $seen}')"

log "== no picker"
force "${ips[0]}:8090"
# The operator would put the picker back at once, so it is stopped first.
run k -n "$SYS" scale "$OP" --replicas=0 || die "stop the operator"
run k -n "$SYS" wait --for=delete pod -l control-plane=controller-manager --timeout=120s || die "operator gone"
run k -n "$A" delete deploy chat-epp --cascade=foreground --timeout=180s || die "delete the picker"
load down 4 5 >"$OUT/results/down.jsonl" 2>>"$LOG"
load downother 1 5 other >"$OUT/results/downother.jsonl" 2>>"$LOG"
# The engines are up and reachable meanwhile, so the refusals are the gateway's doing and not an outage.
probe=$(k -n "$EDGE" exec client -- curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://chat.$A.svc:8090/health" 2>>"$LOG")
engine_rows down
t=$(tally down)
seen=$(grep -c '"down-' "$OUT/results/down-engines.jsonl")
r=fail
[ "$(jq '.sent == 20 and .ok == 0 and (.bad | length) == 1 and .bad[0].code == "503" and .bad[0].error == "endpoint_picker_unavailable"' <<<"$t")" = true ] &&
  [ "$seen" = 0 ] && [ "$probe" = 200 ] && [ "$(tally downother | jq '.ok == 5')" = true ] && r=pass
check down "$r" "$(jq -cn --argjson t "$t" --argjson o "$(tally downother)" --argjson seen "$seen" --arg probe "$probe" '{requests: $t, loggedByAnyEngine: $seen, enginesAnswerDirectly: $probe, deploymentWithoutTheMode: $o}')"
run k -n "$SYS" scale "$OP" --replicas=1 || die "start the operator"
s=$(wait_served back 180)
r=fail
[ "$s" -ge 0 ] && r=pass
check back "$r" "$(jq -cn --argjson s "$s" '{seconds: $s}')"

log "== another Service under the picker's name"
run k -n "$SYS" scale "$OP" --replicas=0 || die "stop the operator again"
run k -n "$SYS" wait --for=delete pod -l control-plane=controller-manager --timeout=120s || die "operator gone again"
ours=$(k -n "$A" get service chat-epp -o jsonpath='{.metadata.uid}')
recorded=$(k -n "$A" get inferencedeployment chat -o jsonpath='{.status.endpointPickerServiceUID}')
ownslice=$(k -n "$A" get endpointslices -l kubernetes.io/service-name=chat-epp -o json | jq -c '[.items[].metadata.ownerReferences[]? | select(.controller) | .uid] | unique')
run k -n "$A" delete service chat-epp || die "delete the picker's Service"
# It copies every label, so nothing but whose it is tells it from the operator's; the forced picker behind it would answer with a real engine.
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "the impostor"
apiVersion: v1
kind: Pod
metadata: {name: impostor, namespace: $A, labels: {app.kubernetes.io/name: endpoint-picker, impostor: "true"}}
spec:
  serviceAccountName: chat-epp
  terminationGracePeriodSeconds: 1
  containers:
    - name: epp
      image: forcedpicker:$TAG
      args: ["--pool-name=chat", "--pool-namespace=$A", "--pool-group=inference.networking.k8s.io", "--grpc-health-port=9003"]
---
apiVersion: v1
kind: Service
metadata: {name: chat-epp, namespace: $A, labels: {app.kubernetes.io/managed-by: gpu-platform-control-plane, app.kubernetes.io/name: endpoint-picker}}
spec: {selector: {impostor: "true"}, ports: [{name: grpc-ext-proc, port: 9002, targetPort: 9002}]}
YAML
run k -n "$A" wait --for=condition=Ready pod/impostor --timeout=120s || die "impostor Ready"
theirs=$(k -n "$A" get service chat-epp -o jsonpath='{.metadata.uid}')
theirip=$(k -n "$A" get pod impostor -o jsonpath='{.status.podIP}')
end=$(($(date +%s) + 60))
until [ "$(k -n "$A" get endpointslices -l kubernetes.io/service-name=chat-epp -o json | jq --arg ip "$theirip" --arg uid "$theirs" 'any(.items[]; any(.metadata.ownerReferences[]?; .controller and .uid == $uid) and any(.endpoints[]?; .conditions.ready and (.addresses | index($ip))))')" = true ]; do
  [ "$(date +%s)" -lt "$end" ] || die "the impostor's Service never got an endpoint"
  sleep 1
done
asked() { k -n "$A" logs impostor | grep -c 'Request handled'; }
load replaced 4 5 >"$OUT/results/replaced.jsonl" 2>>"$LOG"
refused=$(asked)
# The same requests with the replacement's UID recorded, which shows that it would have read them and that the UID is what stopped it.
run k -n "$A" patch inferencedeployment chat --subresource=status --type=merge -p "{\"status\":{\"endpointPickerServiceUID\":\"$theirs\"}}" || die "record the replacement"
sleep 2
load replacedcontrol 1 5 >"$OUT/results/replacedcontrol.jsonl" 2>>"$LOG"
control=$(asked)
run k -n "$A" patch inferencedeployment chat --subresource=status --type=merge -p "{\"status\":{\"endpointPickerServiceUID\":\"$recorded\"}}" || die "record the operator's Service again"
run k -n "$A" delete service chat-epp || die "delete the replacement"
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "the slice made by hand"
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: chat-epp-by-hand, namespace: $A, labels: {kubernetes.io/service-name: chat-epp, app.kubernetes.io/managed-by: gpu-platform-control-plane, endpointslice.kubernetes.io/managed-by: by-hand}}
addressType: IPv4
endpoints: [{addresses: ["$theirip"], conditions: {ready: true}, targetRef: {kind: Pod, name: impostor, namespace: $A}}]
ports: [{name: grpc-ext-proc, port: 9002, protocol: TCP}]
YAML
sleep 2
load handmade 4 5 >"$OUT/results/handmade.jsonl" 2>>"$LOG"
byhand=$(($(asked) - control))
run k -n "$A" delete endpointslice chat-epp-by-hand || die "delete the slice made by hand"
run k -n "$A" delete pod impostor || die "delete the impostor"
run k -n "$SYS" scale "$OP" --replicas=1 || die "start the operator again"
s=$(wait_served remade 180)
again=$(k -n "$A" get inferencedeployment chat -o jsonpath='{.status.endpointPickerServiceUID}')
all_refused='.sent == 20 and .ok == 0 and (.bad | length) == 1 and .bad[0].code == "503" and .bad[0].error == "endpoint_picker_unavailable"'
r=fail
[ -n "$ours" ] && [ "$recorded" = "$ours" ] && [ "$ownslice" = "[\"$ours\"]" ] && [ "$theirs" != "$ours" ] &&
  [ "$(tally replaced | jq "$all_refused")" = true ] && [ "$refused" = 0 ] &&
  [ "$(tally replacedcontrol | jq '.ok == 5')" = true ] && [ "$control" -ge 5 ] &&
  [ "$(tally handmade | jq "$all_refused")" = true ] && [ "$byhand" = 0 ] &&
  [ "$s" -ge 0 ] && [ -n "$again" ] && [ "$again" != "$ours" ] && r=pass
check replaced "$r" "$(jq -cn --argjson a "$(tally replaced)" --argjson an "$refused" --argjson c "$(tally replacedcontrol)" --argjson cn "$control" --argjson h "$(tally handmade)" --argjson hn "$byhand" --argjson s "$s" \
  '{replacement: {requests: $a, askedOfIt: $an}, withItsUIDRecorded: {requests: $c, askedOfIt: $cn}, sliceMadeByHand: {requests: $h, askedOfIt: $hn}, secondsUntilTheOperatorsOwnServesAgain: $s}')"

log "== llm-d's own picker"
picker_image ""
end=$(($(date +%s) + 300))
until [ "$(k -n "$A" get pods -l "$PICKER_PODS" -o json | jq --arg d "$EPP_IMAGE_DIGEST" '[.items[] | {image: .spec.containers[0].image, ready: (.status.containerStatuses[0].ready // false)}] | length == 1 and (.[0].image | endswith($d)) and .[0].ready')" = true ]; do
  [ "$(date +%s)" -lt "$end" ] || die "llm-d's picker never replaced the forced one"
  sleep 2
done
wait_served llmdwarm 60 >/dev/null || die "llm-d's picker never placed a request"
before=$(k -n "$A" logs deploy/chat-epp | grep -c .)
load llmd 4 50 >"$OUT/results/llmd.jsonl" 2>>"$LOG"
lines=$(($(k -n "$A" logs deploy/chat-epp | grep -c .) - before))
f=$(joined llmd)
r=fail
[ "$(jq '.sent == 200 and .wrong == 0' <<<"$f")" = true ] && r=pass
check llm-d "$r" "$(jq -c --argjson lines "$lines" '. + {pickerLogLinesPerRequest: ($lines / .sent * 10 | round / 10)}' <<<"$f")"

# all_ok NAME: no failed request, enough of them to have covered the change, and the picked Pod serving whenever a picker chose.
all_ok() { [ "$(tally "$1" | jq '.ok == .sent and .sent >= 100 and .pickedIsServed')" = true ]; }

log "== off and on $TOGGLES times under load"
engines=$(engine_uids)
start_load toggle
r=pass
for _ in $(seq 1 "$TOGGLES"); do
  mode Service
  [ "$(wait_off 60)" = 0 ] || r=fail
  sleep 3
  mode Delegated
  in_force "$A" || r=fail
  sleep 3
done
stop_load toggle
t=$(tally toggle)
same=false
[ "$(engine_uids)" = "$engines" ] && same=true
{ all_ok toggle && [ "$same" = true ] && [ "$(jq '.chosenBy.Delegated > 0 and .chosenBy["nothing said"] > 0' <<<"$t")" = true ]; } || r=fail
check toggle "$r" "$(jq -cn --argjson t "$t" --argjson n "$TOGGLES" --argjson same "$same" '{requests: $t, cycles: $n, sameEnginePods: $same}')"

log "== llm-d's picker is replaced under load"
old=$(k -n "$A" get pods -l "$PICKER_PODS" -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)][0].metadata.uid')
start_load upgrade
# The same bits under another reference: what changes is the Pod template, as on an operator upgrade.
picker_image "$EPP_IMAGE_REPO:$EPP_IMAGE_TAG@$EPP_IMAGE_DIGEST"
r=fail
end=$(($(date +%s) + 300))
while [ "$(date +%s)" -lt "$end" ]; do
  pods=$(k -n "$A" get pods -l "$PICKER_PODS" -o json | jq -c '[.items[].metadata.uid]') || pods='[]'
  [ "$(jq --arg old "$old" 'length == 1 and .[0] != $old' <<<"$pods")" = true ] && { r=pass; break; }
  sleep 2
done
stop_load upgrade
t=$(tally upgrade)
{ all_ok upgrade && [ "$(jq '.chosenBy == {Delegated: .sent}' <<<"$t")" = true ]; } || r=fail
check upgrade "$r" "$(jq -cn --argjson t "$t" '{requests: $t}')"

k get pods -A -o json | jq -r '.items[] | . as $p | .status.containerStatuses[]? | [$p.metadata.namespace, $p.metadata.name, .image, .imageID, .restartCount] | @tsv' >"$OUT/images.tsv"

log "== the engines are replaced under load, with the mode on and then off"
# roll NAME TOKENS changes the engines' arguments, waits for the rollout and reports the load over it.
roll() {
  start_load "$1"
  run k -n "$A" patch inferencedeployment chat --type=merge -p "{\"spec\":{\"model\":{\"storageUri\":\"stub://profile?tokens=$2\"}}}" || die "change the engines"
  sleep 3
  run k -n "$A" rollout status deploy/chat --timeout=180s || die "engine rollout"
  sleep 3
  stop_load "$1"
}
roll engineson 9
mode Service
[ "$(wait_off 60)" = 0 ] || die "the mode did not turn off"
roll enginesoff 10
on=$(tally engineson)
off=$(tally enginesoff)
r=fail
[ "$(jq '.sent >= 100 and .pickedIsServed and .chosenBy == {Delegated: .ok}' <<<"$on")" = true ] && r=pass
check engines "$r" "$(jq -cn --argjson on "$on" --argjson off "$off" '{withPicker: $on, throughService: $off}')"

k -n "$SYS" logs deploy/gateway >"$OUT/gateway.log" 2>&1
k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
jq -s --arg commit "$(cat "$OUT/commit.txt")" --arg cluster "$CLUSTER" --arg base "$(cat "$OUT/base-commit.txt" 2>/dev/null)" \
  '{commit: $commit, base: $base, cluster: $cluster, checks: ., verdict: (if any(.result != "pass") then "fail" elif length == 10 then "pass" else "partial" end)}' "$OUT/checks.jsonl" >"$OUT/summary.json"
log "verdict $(jq -r .verdict "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
