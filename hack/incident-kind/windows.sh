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
"$KUSTOMIZE" build config/incident-logs | k apply -f - >>"$LOG" 2>&1 || die "incident-logs"
"$KUSTOMIZE" build config/tracing-kind | k apply -f - >>"$LOG" 2>&1 || die "tracing"
heredoc hack/gateway-alert-delivery.sh '|| die "sink"' >"$ID/sink.yaml"
heredoc hack/gateway-alert-delivery.sh '"$OUT/kps-values.yaml" <<' >"$ID/kps-values.yaml"
[ -s "$ID/sink.yaml" ] && [ -s "$ID/kps-values.yaml" ] || die "read the receiver and the chart's values"
k create namespace monitoring >>"$LOG" 2>&1 || die "namespace monitoring"
k apply -f "$ID/sink.yaml" >>"$LOG" 2>&1 || die "sink"
"$HELM" --kube-context "$KCTX" install kps "$CHART" -n monitoring -f "$ID/kps-values.yaml" --wait --timeout 15m >>"$LOG" 2>&1 || die "helm"
setns "$NS" <config/prometheus/gateway_podmonitor.yaml | k apply -f - >>"$LOG" 2>&1 || die "podmonitor"
setns "$NS" <config/prometheus/gateway_rules.yaml | k apply -f - >>"$LOG" 2>&1 || die "rules"
k -n incident-logs rollout status statefulset/log-store --timeout=300s >>"$LOG" 2>&1 || die "log store"
k -n incident-logs rollout status daemonset/log-collector --timeout=300s >>"$LOG" 2>&1 || die "log collector"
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
# settle NAME: closes the window, rates it and keeps the verdict billing's own tables give for its first request.
settle() {
  hold
  cell_close
  wait_caught 180
  rate "inc-$RUN_ID-$1"
  bpsql "SELECT coalesce(json_agg(row_to_json(x)), '[]') FROM (SELECT l.entry_id, i.final, l.input_usd + l.output_usd > 0 AS paid
    FROM invoice_lines l JOIN invoices i USING (tenant_id, window_from, window_to) WHERE tenant_id = '$TENANT'
    AND window_from = TIMESTAMPTZ '$FROM') x" >"$ID/$1-billing.json" 2>>"$LOG" || die "read billing for $1"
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
(umask 077 && printf '%s:%s' "$ADMIN" "$ADMIN_PW" >"$WORK/control-api.cred" && printf 'incident:%s' "$BILLING_PW" >"$WORK/billing.cred")
sleep 5
go build -o "$WORK/platformctl" ./cmd/platformctl || die "build platformctl"
for w in control engine ingest gateway; do
  for f in text json; do
    "$WORK/platformctl" incident -request-id "$RID_PREFIX-$w-0" -logs-url http://127.0.0.1:19428 -traces-url http://127.0.0.1:26686 \
      -control-api-url http://127.0.0.1:28080 -control-api-credentials "$WORK/control-api.cred" \
      -billing-url http://127.0.0.1:28081 -billing-credentials "$WORK/billing.cred" -format $f >"$ID/$w.$f" 2>>"$LOG" || die "ask about $w"
  done
done
curl -sS http://127.0.0.1:19428/select/logsql/query --data-urlencode 'query=*' >"$ID/stored-lines.jsonl" 2>>"$LOG" || die "read the store"
# The key is compared here and never written to the record.
if grep -qF "$LOAD_KEY" "$ID/stored-lines.jsonl"; then die "the tenant's key is in the log store"; fi
k -n monitoring logs deploy/alert-sink >"$ID/sink.jsonl" 2>>"$LOG" || die "read the receiver"
python3 hack/incident-kind/score.py "$ID" | tee "$ID/score.txt"
