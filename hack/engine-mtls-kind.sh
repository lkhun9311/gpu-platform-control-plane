#!/usr/bin/env bash
# Shows on kind that an engine with engineTransport MTLS answers the gateway and nobody else, and that renewing both certificates cuts no running stream (issue #992).
#
# The cluster is hack/lib/delegated-kind.sh's: the operator and the gateway under their own roles and two tenants in the default-deny bundle.
# cert-manager, at the version config/argocd/cert-manager.yaml pins, issues every certificate from config/engine-mtls.
# The engine is the CPU stub behind the platform's proxy (cmd/engineproxy).
# The intruder is a Pod in a platform namespace with the gateway's label, so allow-gateway-to-engines lets it through and only the certificate can stop it.
# Each check lands in summary.json as pass or fail beside the facts it was decided on:
#   ready      the deployment is Ready, reports engineTransport MTLS and has the condition True
#   direct     the intruder is refused without a certificate, with another tenant's engine's certificate and in plain HTTP, on the Service and on the Pod's address, and the engine logs none of it
#   open       the check before it can fail: the same intruder is served by a deployment without mutual TLS, and the judgement of direct does not call that a refusal
#   readers    a Pod with the operator's label reads the metrics on the proxy's port, and a completion sent there is not passed on
#   gateway    the request the intruder sent, byte for byte, is served through the gateway
#   unarmed    the check before it can fail: a gateway without its certificate answers 503 engine_tls_not_configured and the engine logs nothing
#   renewal    both certificates are renewed while a response streams: the stream ends whole, the same gateway Pod and proxy then shake hands with the two new certificates, and requests after that are served
#   stale      the check before it can fail: the pair served before the renewal, and a pair with only one new certificate, are not the new pair
#   cut        the check before it can fail: the same stream judged after its engine was killed is not whole
#   off        the setting is turned off: the status goes to HTTP, the Certificate goes and the gateway still serves
#
# It costs nothing: no GPU, no cloud.
# A stub engine says nothing about vLLM's or Triton's own behaviour behind the proxy, or about what the proxy costs in latency.
# The proxy logs a pair of certificates when a handshake uses a new one, and not which request rode on it.
# So renewal shows a handshake with the new pair and served requests after it, and does not tie one request to one handshake.
#
#   OUT=dir      where logs and objects go; it must be empty or absent
#   KEEP=1       leaves the cluster up
#   MEM_GB=12    refuses to start with less memory available
#
# The images are built from the working tree, so a run with uncommitted changes is not a run of its commit and never has the verdict pass.
#
# Exit 0 is every check passing, 1 a check that failed, 2 a setup failure.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2
# shellcheck source=hack/gie-epp/versions.env
. hack/gie-epp/versions.env

NAME=engine-mtls
# shellcheck source=hack/lib/delegated-kind.sh
. hack/lib/delegated-kind.sh || exit 2
CERT_MANAGER_URL=https://github.com/cert-manager/cert-manager/releases/download/v1.21.1/cert-manager.yaml
CERT_MANAGER_SHA256=5f6a499b8c1857d57f560f536e0dcc830914b45c420899fe7ad0692c8624e408
CERT=chat-engine-tls
# 600 tokens 400 ms apart stream for four minutes, because the kubelet can take more than one to project a renewed Secret.
LONG=600

begin
# Counted before anything is built.
# The run's own output is left out when OUT lies inside the repository, because it is not what the images are built from.
# A git that cannot answer stops the run, because an empty answer would read as a clean tree.
case $OUT/ in
  "$PWD"/*) changed=$(git status --porcelain -- . ":(exclude)${OUT#"$PWD"/}") || die "git status" ;;
  *) changed=$(git status --porcelain) || die "git status" ;;
esac
DIRTY=$(grep -c . <<<"$changed" || true)
log "== images, built from this commit"
images
image tlsstub ./cmd/benchharness benchharness '["/benchharness","stub-serve","--addr=:8090","--metrics","--tokens-from-request","--itl-ms=400","--stub-request-log=engine"]'
image engine-proxy ./cmd/engineproxy engine-proxy '["/engine-proxy"]'
image probe ./hack/engine-mtls/probe probe '["/probe"]'
log "== cluster, platform, cert-manager, the CA"
cluster operator gateway stub tlsstub engine-proxy probe
platform
fetch "$CERT_MANAGER_URL" "$CERT_MANAGER_SHA256" "$WORK/cert-manager.yaml"
run k apply --server-side -f "$WORK/cert-manager.yaml" || die "cert-manager"
run k -n cert-manager wait --for=condition=Available deploy --all --timeout=300s || die "cert-manager Available"
kubectl kustomize config/engine-mtls >"$WORK/engine-mtls.yaml" || die "render config/engine-mtls"
# cert-manager's webhook answers a little after its Deployment is Available, so the apply is retried rather than waited on a guessed signal.
applied=false
for _ in $(seq 1 30); do run k apply -f "$WORK/engine-mtls.yaml" && { applied=true; break; }; sleep 2; done
[ "$applied" = true ] || die "the CA"
run k wait --for=condition=Ready clusterissuer/gpuaas-engine-ca --timeout=120s || die "the CA's issuer"
run k -n "$SYS" patch "$OP" --type=json -p "[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--engine-mtls-issuer=gpuaas-engine-ca\"},
  {\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--engine-proxy-image=engine-proxy:$TAG\"}]" || die "the operator's flags"
run k -n "$SYS" rollout status "$OP" --timeout=180s || die "operator rollout"
# gateway_from OVERLAY replaces the gateway with that overlay's.
gateway_from() {
  kubectl kustomize "$1" >"$WORK/gateway-now.yaml" || die "render $1"
  run k apply --server-side --force-conflicts -f "$WORK/gateway-now.yaml" || die "$1"
  run k -n "$SYS" set image deploy/gateway "gateway=gateway:$TAG" || die "gateway image"
  run k -n "$SYS" rollout status deploy/gateway --timeout=180s || die "gateway rollout from $1"
}
gateway_from config/gateway-engine-mtls

# engine NAMESPACE NAME TRANSPORT
engine() {
  cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "InferenceDeployment $1/$2"
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $2, namespace: $1}
spec: {model: {name: $2, storageUri: "none"}, image: "tlsstub:$TAG", gpuCount: 0, replicas: 1, port: 8090, engineTransport: $3}
YAML
}
engine "$A" chat MTLS
engine "$B" chat MTLS
engine "$A" plain HTTP
# transport NAMESPACE NAME prints the deployment's phase, the transport in force and its condition.
transport() {
  k -n "$1" get inferencedeployment "$2" -o json 2>>"$LOG" | jq -c '{phase: .status.phase, engineTransport: .status.engineTransport,
    condition: (.status.conditions // [] | map(select(.type == "EngineTransportInForce")) | first | if . then {status, reason, message} else null end)}'
}
# settled NAMESPACE NAME WANT waits until the deployment is Ready with that transport in force, and prints it.
settled() {
  local end=$(($(date +%s) + 240)) t=null
  while [ "$(date +%s)" -lt "$end" ]; do
    t=$(transport "$1" "$2")
    [ "$(jq --arg w "$3" '.phase == "Ready" and .engineTransport == $w and ($w == "HTTP" or .condition.status == "True")' <<<"${t:-null}")" = true ] && { echo "$t"; return 0; }
    sleep 1
  done
  echo "${t:-null}"
  return 1
}
r=pass
facts='{}'
for t in "$A" "$B"; do s=$(settled "$t" chat MTLS) || r=fail; facts=$(jq -c --arg t "$t" --argjson s "$s" '. + {($t): $s}' <<<"$facts"); done
s=$(settled "$A" plain HTTP) || r=fail
check ready "$r" "$(jq -c --argjson s "$s" '. + {plain: $s}' <<<"$facts")"
[ "$r" = pass ] || die "the engines never became ready"

log "== the callers"
# engine_secret NAMESPACE is the Secret of its engine's certificate, whose name carries the deployment's UID.
engine_secret() { k -n "$1" get certificate "$CERT" -o jsonpath='{.spec.secretName}'; }
k -n "$B" get secret "$(engine_secret "$B")" -o json | jq '{apiVersion, kind, type, data, metadata: {name: "other-engine"}}' >"$WORK/other.json" || die "read the other engine's certificate"
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "namespace $EDGE"
apiVersion: v1
kind: Namespace
metadata: {name: $EDGE, labels: {platform.lkhun9311.github.io/role: platform}}
YAML
run k -n "$EDGE" apply -f "$WORK/other.json" || die "the other engine's certificate"
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "client"
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $EDGE, labels: {app.kubernetes.io/component: gateway}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "$CURL_IMAGE", command: ["sleep", "86400"]}]
YAML
run k -n "$EDGE" wait --for=condition=Ready pod/client --timeout=180s || die "client"
# probe LABEL ID ARGS... runs the probe once as a Pod with that label and the other tenant's certificate at /cert, and prints its line.
probe() {
  local label=$1 id=$2 args
  shift 2
  args=$(jq -cn --arg id "$id" '["--id=" + $id] + $ARGS.positional' --args -- "$@")
  cat <<YAML | k apply -f - >>"$LOG" 2>&1 || { echo null; return 1; }
apiVersion: v1
kind: Pod
metadata: {name: $id, namespace: $EDGE, labels: {$label}}
spec:
  restartPolicy: Never
  containers: [{name: p, image: "probe:$TAG", args: $args, volumeMounts: [{name: cert, mountPath: /cert}]}]
  volumes: [{name: cert, secret: {secretName: other-engine}}]
YAML
  run k -n "$EDGE" wait "pod/$id" --for=jsonpath='{.status.phase}'=Succeeded --timeout=60s || { echo null; return 1; }
  k -n "$EDGE" logs "$id"
}
AS_GATEWAY='app.kubernetes.io/component: gateway'
AS_OPERATOR='control-plane: controller-manager'
# seen NAMESPACE NAME ID is how many requests of that ID the engine logged; -1 is a log that could not be read.
seen() {
  local got
  got=$(k -n "$1" logs -l "app.kubernetes.io/instance=$2" -c server --tail=-1 2>>"$LOG") || { echo -1; return; }
  grep -c -- "\"$3" <<<"$got"
}
engine_ip() { k -n "$1" get pods -l "app.kubernetes.io/instance=$2" -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)][0].status.podIP'; }

log "== around the gateway"
r=pass
rows='[]'
ip=$(engine_ip "$A" chat)
# The caller verifies whom it reached, by name on the Pod's address too, because no certificate carries an address.
# One CA issues every engine's certificate, so the other tenant's Secret holds the one that verifies this engine.
engine_is=(--ca=/cert/ca.crt "--server-name=chat.$A.svc")
# REFUSED_NONE is the judgement of a call without a certificate; open applies it to a call that was served.
REFUSED_NONE='.status == 0 and (.error | contains("certificate required")) and .names == ["chat.'$A'.svc"]'
n=0
for at in "chat.$A.svc" "$ip"; do
  for how in none other plain; do
    n=$((n + 1))
    case $how in
      none) o=$(probe "$AS_GATEWAY" "direct-$n" "--url=https://$at:8090/v1/chat/completions" "${engine_is[@]}") ;;
      other) o=$(probe "$AS_GATEWAY" "direct-$n" "--url=https://$at:8090/v1/chat/completions" "${engine_is[@]}" --cert=/cert) ;;
      plain) o=$(probe "$AS_GATEWAY" "direct-$n" "--url=http://$at:8090/v1/chat/completions") ;;
    esac || r=fail
    # A timeout is no refusal by the engine: a policy that dropped the packets would look the same.
    case $how in
      plain) want='.status == 400 and (.body | contains("HTTP request to an HTTPS server"))' ;;
      none) want=$REFUSED_NONE ;;
      other) want='.status == 0 and (.error | contains("bad certificate")) and .names == ["chat.'$A'.svc"]' ;;
    esac
    [ "$(jq "$want" <<<"${o:-null}")" = true ] || r=fail
    rows=$(jq -c --arg at "$at" --arg how "$how" --arg ip "$ip" --argjson o "${o:-null}" '. + [{to: (if $at == $ip then "the Pod" else $at end), certificate: $how, outcome: $o}]' <<<"$rows")
  done
done
logged=$(seen "$A" chat direct-)
[ "$logged" = 0 ] || r=fail
check direct "$r" "$(jq -c --argjson l "$logged" '{asked: ., engineLogged: $l}' <<<"$rows")"

r=pass
o=$(probe "$AS_GATEWAY" open-1 "--url=http://plain.$A.svc:8090/v1/chat/completions") || r=fail
[ "$(jq .status <<<"${o:-null}")" = 200 ] && [ "$(seen "$A" plain open-1)" = 1 ] || r=fail
# The judgement that passed direct has to refuse a call that was served.
[ "$(jq "$REFUSED_NONE" <<<"${o:-null}")" = false ] || r=fail
check open "$r" "${o:-null}"

r=pass
m=$(probe "$AS_OPERATOR" readers-1 "--url=http://$ip:18081/metrics" --get) || r=fail
[ "$(jq '.status == 200 and (.body | contains("vllm:"))' <<<"${m:-null}")" = true ] || r=fail
o=$(probe "$AS_OPERATOR" readers-2 "--url=http://$ip:18081/v1/chat/completions") || r=fail
[ "$(jq .status <<<"${o:-null}")" = 404 ] && [ "$(seen "$A" chat readers-2)" = 0 ] || r=fail
check readers "$r" "$(jq -cn --argjson m "${m:-null}" --argjson o "${o:-null}" '{metrics: $m.status, completion: $o}')"

log "== through the gateway"
# ask ID TOKENS [MODEL] [CONTENT] sends one streaming request through the gateway and prints what came back, with when it began and ended.
# The body has the probe's own fields in the probe's order, so with CONTENT probe and two tokens it is the intruder's request byte for byte.
# done is true only when [DONE] was sent once and is the last line, and errorEvents counts error objects anywhere in the answer.
ask() {
  # shellcheck disable=SC2016 # it expands in the Pod
  k -n "$EDGE" --request-timeout=0 exec client -- sh -c 'b=$(date +%s); out=$(curl -sN --max-time 400 -w "CODE%{http_code}" -H "X-Request-Id: $1" -H "Authorization: Bearer key-a" -H "Content-Type: application/json" \
    -d "{\"model\":\"$4\",\"stream\":true,\"max_tokens\":$2,\"messages\":[{\"role\":\"user\",\"content\":\"$5\"}]}" "$3"); rc=$?
    last=$(printf "%s" "${out%CODE*}" | tr -d "\r" | grep -v "^[[:space:]]*\$" | tail -n 1)
    dones=$(printf "%s" "${out%CODE*}" | tr -d "\r" | grep -c "^data: \[DONE\]\$")
    done=false; [ "$last" = "data: [DONE]" ] && [ "$dones" = 1 ] && done=true
    echo "{\"began\":$b,\"ended\":$(date +%s),\"curl\":$rc,\"status\":${out##*CODE},\"done\":$done,\"tokens\":$(printf "%s" "$out" | grep -c "\"content\":\"[^\"]"),\"errorEvents\":$(printf "%s" "$out" | grep -c "\"error\"[[:space:]]*:[[:space:]]*{"),\"error\":\"$(printf "%s" "$out" | sed -n "s/.*\"error\":{\"code\":\"\([a-z_]*\)\".*/\1/p")\"}"' \
    _ "$1" "$2" "http://gateway.$SYS.svc:8080/v1/chat/completions" "${3:-chat}" "${4:-hello}" 2>>"$LOG"
}
whole() { [ "$(jq --argjson n "$2" '.status == 200 and .curl == 0 and .done and .tokens == $n and .errorEvents == 0' <<<"${1:-null}")" = true ]; }
r=pass
# The probe's own request: its content and its two tokens.
o=$(ask gateway-1 2 chat probe)
whole "$o" 2 && [ "$(seen "$A" chat gateway-1)" = 1 ] || r=fail
check gateway "$r" "${o:-null}"

gateway_from config/gateway
r=pass
o=$(ask unarmed-1 4)
[ "$(jq '.status == 503 and .error == "engine_tls_not_configured"' <<<"${o:-null}")" = true ] && [ "$(seen "$A" chat unarmed-1)" = 0 ] || r=fail
check unarmed "$r" "${o:-null}"
gateway_from config/gateway-engine-mtls

log "== renewal while a response streams"
# renew NAMESPACE CERTIFICATE asks cert-manager for a new one now, as cmctl renew does.
renew() {
  k -n "$1" get certificate "$2" -o json | jq --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '.status.conditions = ([.status.conditions[] | select(.type != "Issuing")]
    + [{type: "Issuing", status: "True", reason: "ManuallyTriggered", message: "asked for by the rehearsal", lastTransitionTime: $now, observedGeneration: .metadata.generation}])' |
    k replace --subresource=status -f - >>"$LOG" 2>&1 || die "renew $2"
}
serial() { k -n "$1" get secret "$2" -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -noout -serial | sed 's/^serial=//' | tr 'A-F' 'a-f' | sed 's/^0*//'; }
# served prints the last pair of certificates the engine's proxy says it served with.
served() { k -n "$A" logs -l "$CHAT_PODS" -c engine-proxy --tail=-1 2>>"$LOG" | sed -n "s/.*serving the gateway's certificate \([0-9a-f]*\) with the engine's \([0-9a-f]*\).*/\1 \2/p" | tail -1; }
# gateway_pod prints the gateway's Pods that are not going away, each with its restart count.
# A gateway that restarted would hold the new certificate without having reloaded it, so the renewal is judged on the same Pod.
gateway_pod() { k -n "$SYS" get pods -l app.kubernetes.io/component=gateway -o json | jq -c '[.items[] | select(.metadata.deletionTimestamp == null) | {name: .metadata.name, restarts: ([.status.containerStatuses[]?.restartCount] | add)}]'; }
# engine_pods prints the UIDs of the engine's Pods that are not going away.
# A Pod that replaced the engine would start with the new certificate and no restart, so the renewal is judged on the same Pod.
engine_pods() { k -n "$A" get pods -l "$CHAT_PODS" -o json | jq -c '[.items[] | select(.metadata.deletionTimestamp == null) | .metadata.uid] | sort'; }
# new_pair PAIR says whether the proxy's last served pair is the two renewed certificates.
new_pair() { [ -n "$1" ] && [ "$1" = "$after" ]; }
command -v openssl >/dev/null || die "missing tool openssl"
run k -n "$SYS" get certificate gateway-engine-client || die "the gateway's Certificate"
ENGINE_SECRET=$(engine_secret "$A")
[ -n "$ENGINE_SECRET" ] || die "the engine's Secret"
before="$(serial "$SYS" gateway-engine-client-tls) $(serial "$A" "$ENGINE_SECRET")"
ask warm-1 2 >/dev/null
first=$(served)
gatewayBefore=$(gateway_pod)
enginesBefore=$(engine_pods)
ask renewal-long "$LONG" >"$OUT/results/long.json" &
LONG_PID=$!
for _ in $(seq 1 30); do [ "$(seen "$A" chat renewal-long)" = 1 ] && break; sleep 1; done
[ "$(seen "$A" chat renewal-long)" = 1 ] || die "the long stream never reached the engine"
renewed=false
renew "$SYS" gateway-engine-client
renew "$A" "$CERT"
for _ in $(seq 1 60); do
  after="$(serial "$SYS" gateway-engine-client-tls) $(serial "$A" "$ENGINE_SECRET")"
  if [ "${after% *}" != "${before% *}" ] && [ "${after#* }" != "${before#* }" ]; then renewed=true; break; fi
  sleep 1
done
[ "$renewed" = true ] || die "cert-manager did not renew both certificates"
renewedAt=$(date +%s)
# The kubelet projects the new files into both Pods when it next looks, which is what takes the time here.
later=null
seenPair=
for i in $(seq 1 60); do
  later=$(ask "renewal-later-$i" 2)
  seenPair=$(served)
  whole "$later" 2 || break
  new_pair "$seenPair" && break
  sleep 3
done
laterAt=$(date +%s)
running=false
kill -0 "$LONG_PID" 2>/dev/null && running=true
# Requests after the handshake with the new pair are served too, and the pair does not go back.
followed=0
for i in 1 2 3; do
  f=$(ask "renewal-after-$i" 2)
  whole "$f" 2 && new_pair "$(served)" && followed=$((followed + 1))
done
wait "$LONG_PID"
long=$(cat "$OUT/results/long.json")
restarts=$(k -n "$A" get pods -l "$CHAT_PODS" -o json | jq -c '[.items[].status | (.containerStatuses + .initContainerStatuses)[].restartCount] | add')
r=pass
whole "$long" "$LONG" || r=fail
whole "$later" 2 || r=fail
gatewayAfter=$(gateway_pod)
enginesAfter=$(engine_pods)
[ "$(jq -n --argjson b "${enginesBefore:-null}" --argjson a "${enginesAfter:-null}" '($b | length) == 1 and $b == $a')" = true ] || r=fail
[ "$first" = "$before" ] && new_pair "$seenPair" || r=fail
# A stream that had ended before the new certificates were in use would show nothing.
[ "$running" = true ] && [ "$restarts" = 0 ] && [ "$followed" = 3 ] || r=fail
# The client's own clock, on the same host: the stream began before the renewal and ended after the new pair was served.
[ "$(jq --argjson r "$renewedAt" --argjson l "$laterAt" '.began <= $r and .ended >= $l' <<<"${long:-null}")" = true ] || r=fail
[ "$(jq -n --argjson b "${gatewayBefore:-null}" --argjson a "${gatewayAfter:-null}" '($b | length) == 1 and $b == $a and $b[0].restarts == 0')" = true ] || r=fail
check renewal "$r" "$(jq -cn --argjson long "${long:-null}" --argjson later "${later:-null}" --arg b "$before" --arg f "$first" --arg a "$after" --arg s "$seenPair" --argjson running "$running" --argjson restarts "${restarts:-null}" --argjson at "$laterAt" --argjson ra "$renewedAt" --argjson fo "$followed" \
  --argjson gb "${gatewayBefore:-null}" --argjson ga "${gatewayAfter:-null}" --argjson eb "${enginesBefore:-null}" --argjson ea "${enginesAfter:-null}" \
  '{stream: $long, later: $later, renewedAt: $ra, laterAt: $at, servedAfterwards: $fo, streamStillRunning: $running, restarts: $restarts, gateway: {before: $gb, after: $ga}, enginePods: {before: $eb, after: $ea}, certificates: {issuedBefore: $b, servedBefore: $f, issuedAfter: $a, servedAfter: $s}}')"

r=pass
# The judgement that accepted the later request's pair has to refuse the pair served before the renewal.
[ -n "$first" ] || r=fail
new_pair "$first" && r=fail
# One new certificate beside one old one is not the new pair either.
halfGateway="${after% *} ${before#* }"
halfEngine="${before% *} ${after#* }"
new_pair "$halfGateway" && r=fail
new_pair "$halfEngine" && r=fail
check stale "$r" "$(jq -cn --arg f "$first" --arg g "$halfGateway" --arg e "$halfEngine" --arg a "$after" '{judged: [$f, $g, $e], newPair: $a}')"

ask cut-long "$LONG" >"$OUT/results/cut.json" &
CUT_PID=$!
for _ in $(seq 1 30); do [ "$(seen "$A" chat cut-long)" = 1 ] && break; sleep 1; done
run k -n "$A" delete pod -l "$CHAT_PODS" --grace-period=0 --force || die "kill the engine"
wait "$CUT_PID"
cut=$(cat "$OUT/results/cut.json")
r=pass
# The judge that passed the stream above has to refuse this one.
whole "$cut" "$LONG" && r=fail
[ "$(jq '.status == 200 and .tokens > 0' <<<"${cut:-null}")" = true ] || r=fail
check cut "$r" "${cut:-null}"

log "== turned off"
settled "$A" chat MTLS >/dev/null || die "the engine did not come back"
engine "$A" chat HTTP
r=pass
s=$(settled "$A" chat HTTP) || r=fail
# A lookup that failed prints nothing either, so only one that answered may say the Certificate is gone.
left=$(k -n "$A" get certificate "$CERT" --ignore-not-found -o name 2>>"$LOG") || { left="lookup failed"; r=fail; }
# At once and for a while, because an engine of the earlier transport can still be behind the Service only in the first moments.
for i in $(seq 1 20); do
  o=$(ask "off-$i" 4)
  whole "$o" 4 || { r=fail; break; }
done
[ -z "$left" ] || r=fail
check off "$r" "$(jq -cn --argjson s "$s" --argjson o "${o:-null}" --argjson n "$i" --arg left "$left" '{deployment: $s, asked: $n, lastRequest: $o, certificateLeft: $left}')"

k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
k -n "$SYS" logs deploy/gateway >"$OUT/gateway.log" 2>&1
jq -s --arg commit "$(cat "$OUT/commit.txt")" --arg cluster "$CLUSTER" --argjson dirty "$DIRTY" \
  '{commit: $commit, dirtyFiles: $dirty, cluster: $cluster, checks: ., verdict: (if $dirty == 0 and length == 10 and all(.result == "pass") then "pass" else "fail" end)}' "$OUT/checks.jsonl" >"$OUT/summary.json"
log "verdict $(jq -r .verdict "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
