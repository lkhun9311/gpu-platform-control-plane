#!/usr/bin/env bash
# The control API's traces on kind, exported beside the gateway's to the collector and Jaeger in config/tracing-kind.
#
# It creates its own kind cluster with the gateway (usage ledger on, no inference backend), the control API and its
# Postgres, turns tracing on in both, and sends two requests from inside the cluster, each with a traceparent whose
# trace id it chose: one key issue and one usage reconciliation.
# The reconciliation reads the gateway's /usage/records and /usage, which is the only call between the two services;
# the gateway never calls the control API, so that is the only cross-service link there is to show.
# It saves both traces from Jaeger's API, their trees, and the image digests every Pod ran.
# The cluster is deleted at the end unless KEEP=1.
#
# A run that cannot find a span it expects fails; a missing span is not written down as an absent one.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$(dirname "$0")/lib/grpc-tls.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

CLUSTER=${CLUSTER:-cap-trace}
CTX=kind-$CLUSTER
KEEP=${KEEP:-0}
# The kind node holds every Pod here, so bounding it bounds the whole run on a shared host.
NODE_MEMORY=${NODE_MEMORY:-6g}
TAG=cap-trace
GW_IMG=gateway:$TAG
API_IMG=control-api:$TAG
OUT=${OUT:-hack/control-api-tracing-kind-$(date -u +%Y%m%dT%H%M%SZ)}
SYS=gpu-platform-control-plane-system
CNS=control-api
USAGE_TOKEN=usage-report-token
ADMIN=root
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
OTLP=http://otel-collector.tracing.svc:4317
hex() { python3 -c "import secrets; print(secrets.token_hex($1))"; }
KEY_TRACE=$(hex 16)
RECON_TRACE=$(hex 16)

for tool in kind kubectl docker python3 openssl; do
  command -v "$tool" >/dev/null || { echo "ABORT: $tool not found" >&2; exit 1; }
done
if kind get clusters | grep -qx "$CLUSTER"; then
  echo "ABORT: a kind cluster named $CLUSTER exists; this run creates its own and will not reuse one" >&2
  exit 1
fi
DIRTY=$(git status --porcelain --untracked-files=no -- cmd internal config services hack/control-api-tracing-kind.sh | wc -l)
[ "$DIRTY" = 0 ] || { echo "ABORT: $DIRTY uncommitted change(s); the traced code must be a commit" >&2; exit 1; }

mkdir -p "$OUT"
LOG=$OUT/run.log
WORK=$(mktemp -d)
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
die() {
  log "ABORT: $*"
  if [ "$CREATED" = 1 ]; then
    { k -n "$CNS" logs deploy/control-api --tail=300; k -n "$SYS" logs deploy/gateway --tail=100; k get pods -A -o wide;
      k -n tracing logs deploy/otel-collector --tail=100; } >"$OUT/failure-cluster.txt" 2>&1
    # What Jaeger held when the expected span was missing, so a miss can be told from an export that never happened.
    { jaeger /api/services; echo; jaeger "/api/traces?service=control-api&limit=20" | python3 -c '
import json, sys
for t in json.load(sys.stdin)["data"]:
    print(t["traceID"], sorted({s["operationName"] for s in t["spans"]}))'; } >"$OUT/failure-jaeger.txt" 2>&1
  fi
  exit 1
}
k() { kubectl --context "$CTX" "$@"; }
CREATED=0
cleanup() {
  rm -rf "$WORK"
  if [ "$CREATED" = 1 ] && [ "$KEEP" != 1 ]; then
    log "deleting kind cluster $CLUSTER"
    ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "kind delete failed; delete $CLUSTER by hand"
  fi
}
trap cleanup EXIT
wait_for() {
  local what=$1 timeout=$2; shift 2
  local end=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$end" ]; do
    "$@" && return 0
    sleep 3
  done
  log "timed out after ${timeout}s waiting for $what"
  return 1
}
jaeger() { k -n tracing exec deploy/probe -- wget -qO- "http://jaeger:16686$1" 2>>"$LOG"; }
# api METHOD PATH TRACE [BODY]: the control API as the admin from inside the cluster, with a traceparent when TRACE is set.
api() {
  local auth
  auth=$(printf '%s:%s' "$ADMIN" "$ADMIN_PW" | base64 -w0)
  local args=(-q -O - -T 30 --header "Authorization: Basic $auth" --header 'Content-Type: application/json')
  [ -n "$3" ] && args+=(--header "traceparent: 00-$3-$(hex 8)-01")
  [ "$1" = POST ] && args+=(--post-data "${4:-}")
  k -n tracing exec deploy/probe -- wget "${args[@]}" "http://control-api.$CNS.svc:8080$2" 2>>"$LOG"
}

{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_tracked_files=$DIRTY"
  echo "key_trace_id=$KEY_TRACE"
  echo "reconcile_trace_id=$RECON_TRACE"
  echo "environment=kind $(kind version | awk '{print $2}'), one node capped at $NODE_MEMORY, no GPU and no inference backend"
} >"$OUT/provenance.txt"

log "== images"
# Gradle prints file:// links under the checkout, so the checkout's own path is cut before the log is committed.
(cd services/control-api && ./gradlew bootJar --max-workers=2 --console=plain) 2>&1 | sed "s#file://$PWD/#./#g" >>"$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "bootJar"
docker build -q -t "$GW_IMG" -f Dockerfile.gateway . >>"$LOG" 2>&1 || die "build $GW_IMG"
docker build -q -t "$API_IMG" services/control-api >>"$LOG" 2>&1 || die "build $API_IMG"

log "== cluster $CLUSTER"
ko_create "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || die "kind create"
CREATED=1
docker update --memory "$NODE_MEMORY" --memory-swap "$NODE_MEMORY" "$CLUSTER-control-plane" >>"$LOG" 2>&1 || die "cap the node"
for img in "$GW_IMG" "$API_IMG"; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load $img"
done

log "== collector and Jaeger"
kubectl kustomize config/tracing-kind | k apply -f - >>"$LOG" 2>&1 || die "tracing stack"
k -n tracing create deployment probe --image=busybox:1.37.0 -- sleep 86400 >>"$LOG" 2>&1 || die "probe"
for d in otel-collector jaeger probe; do
  k -n tracing rollout status "deploy/$d" --timeout=300s >>"$LOG" 2>&1 || die "$d rollout"
done

log "== gateway with the usage ledger, tracing on"
# The gateway's cache watches the platform's kinds, so their CRDs must exist; the operator itself is not needed here.
kubectl kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$SYS" >>"$LOG" 2>&1 || die "namespace $SYS"
kubectl kustomize config/gateway | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$SYS" create secret generic gateway-api-keys >>"$LOG" 2>&1 || die "api keys"
k -n "$SYS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || die "prices"
k -n "$SYS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
k -n "$SYS" set image deploy/gateway gateway="$GW_IMG" >>"$LOG" 2>&1 || die "gateway image"
# The tracing variables are in the same patch as everything else, so one rollout makes the Pod the reads will reach.
k -n "$SYS" patch deploy/gateway --type=strategic -p "{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"gateway\",
  \"env\":[{\"name\":\"OTEL_EXPORTER_OTLP_ENDPOINT\",\"value\":\"$OTLP\"},{\"name\":\"OTEL_EXPORTER_OTLP_INSECURE\",\"value\":\"true\"}]}]}}}}" \
  >>"$LOG" 2>&1 || die "tracing env on the gateway"
k -n "$SYS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"Never"},
  {"op":"add","path":"/spec/template/spec/containers/0/args","value":["--admission-mode=off","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]},
  {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"usage","emptyDir":{}},{"name":"prices","configMap":{"name":"usage-prices"}},{"name":"usage-token","secret":{"secretName":"usage-token"}}]},
  {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"usage","mountPath":"/var/lib/usage"},{"name":"prices","mountPath":"/etc/usage","readOnly":true},{"name":"usage-token","mountPath":"/etc/usage-token","readOnly":true}]}
]' >>"$LOG" 2>&1 || die "gateway patch"
k -n "$SYS" rollout status deploy/gateway --timeout=300s >>"$LOG" 2>&1 || die "gateway rollout"
# The metrics port is kept off the gateway's Service on purpose; this run's own Service is how the control API reaches it.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "gateway usage service"
apiVersion: v1
kind: Service
metadata: {name: gateway-usage, namespace: $SYS}
spec:
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
EOF

log "== control API and Postgres, tracing on"
k create namespace "$CNS" >>"$LOG" 2>&1 || die "namespace $CNS"
k -n "$CNS" create secret generic control-api-db --from-literal=password="$(hex 12)" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token copy"
# The control API's gRPC port serves TLS only, and its Pod waits for this Secret.
{ grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "control-api.$CNS.svc"; } >>"$LOG" 2>&1 || die "gRPC certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 || die "gRPC TLS secret"
# The background pull runs once at start and then rarely, so the two traces below are the requests' and not the timer's.
cat >"$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: $ADMIN, password: "{noop}$ADMIN_PW", role: ADMIN}
  usage:
    pull-interval: 10m
    sources:
      - {name: gateway, url: "http://gateway-usage.$SYS.svc:8081", token-file: /etc/usage-token/token}
EOF
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 || die "config"
# The only switch: Spring Boot's own tracing properties, as environment variables.
# They go into the manifest before its first apply, because a set env afterwards rolls a second Pod, and a request in
# the hand-over can reach the first one, which has tracing off or is already shutting down; two runs failed that way.
sed -e "s/GATEWAY_NS/$SYS/g" -e "s/control-api:TAG/$API_IMG/" services/control-api/deploy/kind.yaml | python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    if d["kind"] == "Deployment" and d["metadata"]["name"] == "control-api":
        d["spec"]["template"]["spec"]["containers"][0]["env"] += [
            {"name": "MANAGEMENT_TRACING_ENABLED", "value": "true"},
            {"name": "MANAGEMENT_OTLP_TRACING_ENDPOINT", "value": sys.argv[1]}]
print(yaml.safe_dump_all(docs))' "$OTLP" | k apply -f - >>"$LOG" 2>&1 || die "control API manifests"
k -n "$CNS" rollout status deploy/postgres --timeout=300s >>"$LOG" 2>&1 || die "postgres rollout"
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API rollout"

log "== a tenant, then one key issue with trace $KEY_TRACE"
wait_for "the control API to answer" 120 api POST /api/v1/tenants "" '{"id":"trace","displayName":"Trace"}' >/dev/null ||
  die "tenant"
api POST /api/v1/tenants/trace/keys "$KEY_TRACE" '{"scopes":["inference"]}' >"$WORK/issue.json" || die "issue"
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); sys.exit(0 if d["published"] else 1)' "$WORK/issue.json" ||
  die "the issue answered published=false, so the Secret write did not happen in this request"

log "== one usage reconciliation with trace $RECON_TRACE"
api GET "/api/v1/usage/reconciliation?source=gateway" "$RECON_TRACE" >"$OUT/reconcile-response.json" || die "reconcile"

# fetch NAME TRACE CHECK: saves the trace once CHECK, a Python expression over spans and names, holds.
fetch() {
  jaeger "/api/traces/$2" >"$OUT/$1.json" && python3 -c '
import json, sys
t = json.load(open(sys.argv[1]))["data"][0]
spans = t["spans"]
svc = lambda s: t["processes"][s["processID"]]["serviceName"]
byid = {s["spanID"]: s for s in spans}
parent = lambda s: next((byid.get(r["spanID"]) for r in s.get("references", []) if r["refType"] == "CHILD_OF"), None)
sys.exit(0 if eval(sys.argv[2]) else 1)' "$OUT/$1.json" "$3" 2>>"$LOG"
}
KEY_CHECK='any(svc(s) == "control-api" and s["operationName"].startswith("http post") for s in spans)
  and any(s["operationName"] == "query" for s in spans)
  and any(s["operationName"] == "publish key snapshot" for s in spans)'
# Each gateway.usage span must sit under a control-api client span of the same read: the cross-service link.
RECON_CHECK='sorted(parent(s)["operationName"] for s in spans
    if svc(s) == "gpuaas-gateway" and s["operationName"] == "gateway.usage"
    and parent(s) is not None and svc(parent(s)) == "control-api") == ["GET /usage", "GET /usage/records"]'
KEY_CHECK=${KEY_CHECK//$'\n'/ }
RECON_CHECK=${RECON_CHECK//$'\n'/ }
wait_for "the key trace with its query and publish spans" 90 fetch key-trace "$KEY_TRACE" "$KEY_CHECK" ||
  die "trace $KEY_TRACE lacks the server, query or publish span"
wait_for "the reconciliation trace with both gateway reads under control-api spans" 90 \
  fetch reconcile-trace "$RECON_TRACE" "$RECON_CHECK" || die "trace $RECON_TRACE lacks the cross-service link"

# The tree as an operator reads it: each span under its parent, with its service and duration.
for f in key-trace reconcile-trace; do
  python3 - "$OUT/$f.json" <<'PY' | tee -a "$LOG" >"$OUT/$f.tree.txt"
import json, sys
t = json.load(open(sys.argv[1]))["data"][0]
spans = {s["spanID"]: s for s in t["spans"]}
kids = {}
roots = []
for s in t["spans"]:
    parent = next((r["spanID"] for r in s.get("references", []) if r["refType"] == "CHILD_OF" and r["spanID"] in spans), None)
    (kids.setdefault(parent, []) if parent else roots).append(s)
def show(s, depth):
    svc = t["processes"][s["processID"]]["serviceName"]
    print("%s%s  [%s]  %.3fms" % ("  " * depth, s["operationName"], svc, s["duration"] / 1000))
    for c in sorted(kids.get(s["spanID"], []), key=lambda c: c["startTime"]):
        show(c, depth + 1)
print("trace", t["traceID"])
for r in sorted(roots, key=lambda r: r["startTime"]):
    show(r, 0)
PY
done

# What each Pod ran, by the digest the node resolved, so the record names the exact images.
k get pods -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{range .status.containerStatuses[*]}{.image}{" "}{.imageID}{end}{"\n"}{end}' \
  >"$OUT/images.txt" 2>>"$LOG" || die "image digests"
for img in "$GW_IMG" "$API_IMG"; do
  echo "local $img $(docker image inspect --format '{{.Id}}' "$img")" >>"$OUT/images.txt"
done
log "PASS: $OUT/key-trace.json and $OUT/reconcile-trace.json"
