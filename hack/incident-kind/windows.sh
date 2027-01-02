# shellcheck shell=bash disable=SC2154
# The incident rehearsal's own part; hack/billing-e2e-kind.sh sources it once its stack serves, so k, cx, chat, cell_open,
# rate, die and the cleanup are that script's.
WINDOW=${WINDOW:-240}
ID=$OUT/incident
mkdir -p "$ID"
FORWARDS=()
trap 'for f in ${FORWARDS[@]+"${FORWARDS[@]}"}; do kill "$f" 2>/dev/null; done; cleanup' EXIT

# heredoc FILE START: the body of the first heredoc after START in the alert rehearsal, so the receiver and the chart's
# values are the ones already shown to deliver, and not a copy.
heredoc() {
  awk -v start="$2" '!on && index($0, start) {on=1; next} on && $0 == "EOF" {exit} on {print}' "$1"
}
setns() {
  python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    d["metadata"]["namespace"] = sys.argv[1]
print(yaml.safe_dump_all(docs))' "$1"
}
mark() { printf '%s\t%s\t%s\n' "$(now)" "$1" "$2" | tee -a "$ID/events.tsv"; }

step "i1. logs, traces, and the receiver"
LOG_WRITER=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
LOG_READER=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
k apply -f config/incident-logs/namespace.yaml >>"$LOG" 2>&1 || die "namespace incident-logs"
k -n incident-logs create secret generic log-store-tokens --from-literal=writer="$LOG_WRITER" --from-literal=reader="$LOG_READER" \
  >>"$LOG" 2>&1 || die "the log store's tokens"
build -t platformctl:$TAG -f Dockerfile.platformctl . || die "platformctl image"
run kind load docker-image "platformctl:$TAG" --name "$CLUSTER" || die "kind load platformctl"
"$KUSTOMIZE" build config/incident-logs | sed "s/image: platformctl:latest/image: platformctl:$TAG/" | k apply -f - >>"$LOG" 2>&1 || die "incident-logs"
"$KUSTOMIZE" build config/tracing-kind | k apply -f - >>"$LOG" 2>&1 || die "tracing"
heredoc hack/gateway-alert-delivery.sh '|| die "sink"' >"$ID/sink.yaml"
heredoc hack/gateway-alert-delivery.sh '"$OUT/kps-values.yaml" <<' >"$ID/kps-values.yaml"
[ -s "$ID/sink.yaml" ] && [ -s "$ID/kps-values.yaml" ] || die "read the receiver and the chart's values"
k create namespace monitoring >>"$LOG" 2>&1 || die "namespace monitoring"
k apply -f "$ID/sink.yaml" >>"$LOG" 2>&1 || die "sink"
"$HELM" --kube-context "$KCTX" install kps "$CHART" -n monitoring -f "$ID/kps-values.yaml" --wait --timeout 15m >>"$LOG" 2>&1 || die "helm"
setns "$NS" <config/prometheus/gateway_podmonitor.yaml | k apply -f - >>"$LOG" 2>&1 || die "podmonitor"
setns "$NS" <config/prometheus/log_check_podmonitor.yaml | k apply -f - >>"$LOG" 2>&1 || die "log check podmonitor"
k label namespace monitoring metrics=enabled >>"$LOG" 2>&1 || die "let Prometheus read the log check"
setns "$NS" <config/prometheus/gateway_rules.yaml | k apply -f - >>"$LOG" 2>&1 || die "rules"
# The store starts only where NetworkPolicy is enforced, so its own reason is kept when it does not.
k -n incident-logs rollout status statefulset/log-store --timeout=300s >>"$LOG" 2>&1 || {
  k -n incident-logs logs log-store-0 -c require-network-policy >>"$LOG" 2>&1
  die "log store"
}
k -n incident-logs logs log-store-0 -c require-network-policy | tee -a "$LOG" >"$ID/network-policy.txt"
k -n incident-logs rollout status daemonset/log-collector --timeout=300s >>"$LOG" 2>&1 || die "log collector"
k -n incident-logs rollout status deploy/log-check --timeout=300s >>"$LOG" 2>&1 || die "log check"
k -n tracing rollout status deploy/jaeger --timeout=300s >>"$LOG" 2>&1 || die "jaeger"

step "i2. JSON lines from every service, and billing's web service"
k -n "$NS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--request-log"},
  {"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--zap-devel=false"}]' >>"$LOG" 2>&1 || die "gateway flags"
k -n "$NS" set env deploy/gateway OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector.tracing.svc:4317 OTEL_EXPORTER_OTLP_INSECURE=true >>"$LOG" 2>&1 || die "gateway tracing"
k -n "$NS" rollout status deploy/gateway --timeout=180s >>"$LOG" 2>&1 || die "gateway rollout"
k -n "$CNS" set env deploy/control-api LOGGING_STRUCTURED_FORMAT_CONSOLE=logstash >>"$LOG" 2>&1 || die "control API format"
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API rollout"
BILLING_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
k -n "$BNS" create secret generic billing-web --from-literal=password="{noop}$BILLING_PW" >>"$LOG" 2>&1 || die "billing's account"
# The CronJob's own container without its run switches, so the web service reads the database the Job writes.
k -n "$BNS" get cronjob billing-rate -o json | jq '.spec.jobTemplate.spec.template as $t | {apiVersion: "apps/v1", kind: "Deployment",
  metadata: {name: "billing-web", namespace: .metadata.namespace}, spec: {selector: {matchLabels: {app: "billing-web"}},
  template: {metadata: {labels: {app: "billing-web"}}, spec: ($t.spec | del(.restartPolicy, .activeDeadlineSeconds)
    | .containers[0].env |= (map(select(.name | IN("BILLING_RUN_ENABLED", "SPRING_MAIN_WEB_APPLICATION_TYPE") | not)) + [
      {name: "LOGGING_STRUCTURED_FORMAT_CONSOLE", value: "logstash"}, {name: "BILLING_USERS_0_NAME", value: "incident"},
      {name: "BILLING_USERS_0_ROLE", value: "ADMIN"},
      {name: "BILLING_USERS_0_PASSWORD", valueFrom: {secretKeyRef: {name: "billing-web", key: "password"}}}]))}}}' |
  k apply -f - >>"$LOG" 2>&1 || die "billing web"
k -n "$BNS" rollout status deploy/billing-web --timeout=300s >>"$LOG" 2>&1 || die "billing web rollout"
for _ in $(seq 40); do chat && break; sleep 3; done

# hold: every window lasts as long as the control, so the control is not quiet only for being short.
hold() { while [ "$(date +%s)" -lt $((FROM_S + WINDOW)) ]; do sleep 2; done; }
# window_billing TENANT NAME: what billing's own tables hold of the tenant's window that is open now.
window_billing() {
  bpsql "SELECT coalesce(json_agg(row_to_json(x)), '[]') FROM (SELECT l.entry_id, i.final, l.input_usd + l.output_usd > 0 AS paid
    FROM invoice_lines l JOIN invoices i USING (tenant_id, window_from, window_to) WHERE tenant_id = '$1'
    AND window_from = TIMESTAMPTZ '$FROM') x" >"$ID/$2-billing.json" 2>>"$LOG" || die "read billing for $2"
}
# settle NAME: closes the window, rates it and keeps the verdict billing's own tables give for its first request.
settle() {
  hold
  cell_close
  wait_caught 180
  rate "inc-$RUN_ID-$1"
  window_billing "$TENANT" "$1"
  mark "$1" window-closed
  # The next window opens only after this one's alerts have left the rules' windows.
  sleep 330
}
gateway_pod() { k -n "$NS" get pods -l "$GW_SEL" -o jsonpath='{.items[0].metadata.name}'; }
# By the label of the deployment, because a Pod is named after that and not after the model it serves.
engine_pod() { k -n "$SERVING_NS" get pods -l "app.kubernetes.io/instance=$LONG_DEPLOY" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG"; }
streams() {
  cell_open "$1" 4 4 "$LONG_MODEL" "$LONG_MAX_TOKENS" 0
  mark "$1" window-open
  load &
  LOADER=$!
}

step "i3. control"
streams control
wait "$LOADER"
settle control

step "i4. the engine is killed during streams"
streams engine
[ "$(wait_in_flight 120)" -ge 4 ] || die "the streams were not in flight"
ens=$SERVING_NS
epod=$(engine_pod) && [ -n "$epod" ] || die "find the engine's Pod"
mark engine fault
k -n "$ens" delete pod "$epod" --grace-period=0 --force >>"$LOG" 2>&1 || die "kill the engine"
wait "$LOADER"
settle engine

step "i5. usage ingestion is unavailable"
cut_usage_service || die "cut the usage path"
mark ingest fault
streams ingest
wait "$LOADER"
hold
restore_usage_service || die "restore the usage path"
mark ingest restored
settle ingest

step "i6. the gateway is killed during streams"
streams gateway
[ "$(wait_in_flight 120)" -ge 4 ] || die "the streams were not in flight"
gpod=$(gateway_pod)
cid=$(docker exec "$CLUSTER-control-plane" crictl ps -q --label "io.kubernetes.pod.name=$gpod" | head -1)
pid=$(docker exec "$CLUSTER-control-plane" crictl inspect -o go-template --template '{{.info.pid}}' "$cid" 2>>"$LOG")
[[ $pid =~ ^[0-9]+$ ]] || die "find the gateway's process"
mark gateway fault
docker exec "$CLUSTER-control-plane" kill -9 "$pid" >>"$LOG" 2>&1 || die "kill the gateway"
wait "$LOADER"
settle gateway

step "i6b. the killed gateway's request IDs, used by others"
# Two of the ids whose streams the kill cut: one for lines and a call that prove nothing, one for another tenant.
FORGED=$RID_PREFIX-gateway-1
SHARED=$RID_PREFIX-gateway-2
# An engine Pod of a tenant, named like the gateway, whose two containers print a line in the gateway's own format.
# Its out of memory line must be stored as a fact, which shows that the Pod's lines were read at all.
SAYS="{\"level\":\"info\",\"msg\":\"request finished\",\"request_id\":\"$FORGED\",\"entry_id\":\"PLANTED-ENTRY\",\"tenant\":\"\",\"status\":401,\"forwarded\":false}
{\"msg\":\"PLANTED-PROMPT\",\"request_id\":\"$FORGED\"}
CUDA out of memory PLANTED-ANSWER"
jq -n --arg says "$SAYS" --arg ns "$SERVING_NS" '
  def box($name): {name: $name, image: "busybox:1.37.0", env: [{name: "SAYS", value: $says}], command: ["sh", "-c", "echo \"$SAYS\"; sleep 3600"]};
  {apiVersion: "v1", kind: "Pod", metadata: {name: "gateway-planted-engine", namespace: $ns}, spec: {containers: [box("server"), box("gateway")]}}' |
  k apply -f - >>"$LOG" 2>&1 || die "the engine that prints the gateway's format"
k -n "$SERVING_NS" wait --for=condition=Ready pod/gateway-planted-engine --timeout=120s >>"$LOG" 2>&1 || die "that engine did not start"
# call KEY ID: one short request with that key and that id; prints the status line's code.
call() {
  cx wget -S -O /dev/null -T 30 --header "Authorization: Bearer $1" --header 'Content-Type: application/json' --header "X-Request-Id: $2" \
    --post-data "{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" "$GW" 2>&1 |
    sed -n 's|.*HTTP/1\.[01] \([0-9]*\).*|\1|p' | head -1
}
got=$(call no-such-key "$FORGED")
[ "$got" = 401 ] || die "the call without a valid key was answered '$got', want 401"
OTHER=other
api POST /api/v1/tenants "{\"id\":\"$OTHER\",\"displayName\":\"Second tenant\"}" >>"$LOG" || die "tenant $OTHER"
OTHER_KEY=$(api POST "/api/v1/tenants/$OTHER/keys" '{"scopes":["inference"]}' | jq -r .secret) || die "issue the second key"
k get gpuquotapolicy "$TENANT-quota" -o json | jq --arg t "$OTHER" '{apiVersion, kind, metadata: {name: ($t + "-quota")}, spec: (.spec | .tenant = $t)}' |
  k apply -f - >>"$LOG" 2>&1 || die "the second tenant's policy"
# The key reaches the gateway with the control API's next snapshot, and these tries must not use the shared id.
for _ in $(seq 40); do got=$(call "$OTHER_KEY" "$RID_PREFIX-warmup"); [ "$got" = 200 ] && break; sleep 3; done
[ "$got" = 200 ] || die "the second tenant was not served"
cell_open shared 1 1 "$MODEL" 0 0
cx mkdir -p /work/shared || die "make the cell's folder"
got=$(call "$OTHER_KEY" "$SHARED")
[ "$got" = 200 ] || die "the second tenant's call was answered '$got'"
cell_close
wait_caught 180
TENANT=$OTHER rate "inc-$RUN_ID-shared"
window_billing "$OTHER" shared

step "i6c. who can reach the log store"
STORE=http://log-store.incident-logs.svc:9428
# access NAME WANT WGET-ARGS...: whether the client Pod got an answer below 400.
access() {
  local name=$1 want=$2 got=shut
  shift 2
  cx wget -q -O /dev/null -T 5 "$@" >>"$LOG" 2>&1 && got=open
  printf '%s\t%s\t%s\n' "$name" "$want" "$got" | tee -a "$ID/access.tsv"
}
READ="$STORE/select/logsql/query?query=*&limit=1"
WRITE=$STORE/insert/opentelemetry/v1/logs
access "a namespace without the label, any path" shut "$STORE/health"
access "a namespace without the label, with the reader's token" shut --header "Authorization: Bearer $LOG_READER" "$READ"
k label namespace "$CLIENT_NS" incident-logs=reader >>"$LOG" 2>&1 || die "label the client's namespace"
for _ in $(seq 30); do cx wget -q -O /dev/null -T 2 "$STORE/health" 2>>"$LOG" && break; sleep 1; done
access "a labelled namespace, health" open "$STORE/health"
access "a labelled namespace, read with the reader's token" open --header "Authorization: Bearer $LOG_READER" "$READ"
access "a labelled namespace, read with no token" shut "$READ"
access "a labelled namespace, write with the reader's token" shut --header "Authorization: Bearer $LOG_READER" --post-data x "$WRITE"
access "a labelled namespace, read with the collector's token" shut --header "Authorization: Bearer $LOG_WRITER" "$READ"
k label namespace "$CLIENT_NS" incident-logs- >>"$LOG" 2>&1 || die "take the label off"

step "i7. the Pods that handled the requests are deleted"
epod=$(engine_pod) && [ -n "$epod" ] || die "find the engine's Pod"
gpod=$(gateway_pod) && [ -n "$gpod" ] || die "find the gateway's Pod"
k -n "$NS" delete pod "$gpod" --wait=true >>"$LOG" 2>&1 || die "delete the gateway Pod"
k -n "$ens" delete pod "$epod" --wait=true >>"$LOG" 2>&1 || die "delete the engine Pod"
for p in "$NS/$gpod" "$ens/$epod"; do
  k -n "${p%/*}" get pod "${p#*/}" >>"$LOG" 2>&1 && die "$p is still there"
done
mark all pods-deleted

step "i8. ask"
forward() {
  k -n "$1" port-forward "$2" "$3" >>"$LOG" 2>&1 &
  FORWARDS+=($!)
}
forward incident-logs svc/log-store 19428:9428
forward tracing svc/jaeger 26686:16686
forward "$CNS" svc/control-api 28080:8080
forward "$BNS" deploy/billing-web 28081:8080
(umask 077 && printf '%s:%s' "$ADMIN" "$ADMIN_PW" >"$WORK/control-api.cred" && printf 'incident:%s' "$BILLING_PW" >"$WORK/billing.cred" && printf '%s' "$LOG_READER" >"$WORK/logs.cred")
sleep 5
go build -o "$WORK/platformctl" ./cmd/platformctl || die "build platformctl"
# ask NAME ARGS...: the command's answer as text and as JSON.
ask() {
  local name=$1 f
  shift
  for f in text json; do
    "$WORK/platformctl" incident "$@" -gateway-namespace "$NS" -logs-url http://127.0.0.1:19428 -logs-credentials "$WORK/logs.cred" \
      -traces-url http://127.0.0.1:26686 -control-api-url http://127.0.0.1:28080 -control-api-credentials "$WORK/control-api.cred" \
      -billing-url http://127.0.0.1:28081 -billing-credentials "$WORK/billing.cred" -format $f >"$ID/$name.$f" 2>>"$LOG" || die "ask about $name"
  done
}
for w in control engine ingest gateway; do ask "$w" -request-id "$RID_PREFIX-$w-0"; done
ask forged -request-id "$FORGED"
ask shared -request-id "$SHARED"
ask shared-first -request-id "$SHARED" -tenant "$TENANT"
ask shared-second -request-id "$SHARED" -tenant "$OTHER"
curl -sS -H "Authorization: Bearer $LOG_READER" http://127.0.0.1:19428/select/logsql/query --data-urlencode 'query=*' >"$ID/stored-lines.jsonl" 2>>"$LOG" ||
  die "read the store"
# The key is compared here and never written to the record.
for secret in "$LOAD_KEY" "$OTHER_KEY" "$LOG_READER" "$LOG_WRITER"; do
  if grep -qF "$secret" "$ID/stored-lines.jsonl"; then die "a key or a token is in the log store"; fi
done
k -n monitoring logs deploy/alert-sink >"$ID/sink.jsonl" 2>>"$LOG" || die "read the receiver"
python3 hack/incident-kind/score.py "$ID" | tee "$ID/score.txt"
