#!/usr/bin/env bash
# One request through the gateway on kind, exported to a collector and Jaeger, and saved as the trace JSON (issue #717).
#
# It creates its own kind cluster, deploys the operator, the gateway, a CPU stub engine, the collector and Jaeger from
# config/tracing-kind, turns tracing on in both binaries through the OTEL_* environment, sends one request carrying a
# traceparent whose trace id it chose, and saves that trace and one serving reconcile trace from Jaeger's API.
# The cluster is deleted at the end unless KEEP=1.
#
# A run that cannot find the trace fails; a missing trace is not written down as an empty one.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

CLUSTER=${CLUSTER:-tracing717}
CTX=kind-$CLUSTER
KEEP=${KEEP:-0}
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}
TAG=tracing
OP_IMG=controller:$TAG
GW_IMG=gateway:$TAG
STUB_IMG=benchharness:$TAG
OUT=${OUT:-hack/tracing-kind-$(date -u +%Y%m%dT%H%M%SZ)}
SYS=gpu-platform-control-plane-system
SERV=serving
MODEL=demo-llm
# The trace id this run puts on its request, so the trace is fetched by id rather than guessed from a search.
TRACE_ID=$(python3 -c 'import secrets; print(secrets.token_hex(16))')
PARENT_ID=$(python3 -c 'import secrets; print(secrets.token_hex(8))')
OTLP=http://otel-collector.tracing.svc:4317

for tool in kind kubectl docker python3; do
  command -v "$tool" >/dev/null || { echo "ABORT: $tool not found" >&2; exit 1; }
done
[ -x "$KUSTOMIZE" ] || { echo "ABORT: kustomize not found at $KUSTOMIZE; set KUSTOMIZE" >&2; exit 1; }
if kind get clusters | grep -qx "$CLUSTER"; then
  echo "ABORT: a kind cluster named $CLUSTER exists; this run creates its own and will not reuse one" >&2
  exit 1
fi

mkdir -p "$OUT"
LOG=$OUT/run.log
WORK=$(mktemp -d)
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
die() { log "ABORT: $*"; exit 1; }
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

setimage() {
  python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    if d["kind"] == "Deployment":
        c = d["spec"]["template"]["spec"]["containers"][0]
        c["image"] = sys.argv[1]
        c["imagePullPolicy"] = "IfNotPresent"
print(yaml.safe_dump_all(docs))' "$1"
}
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

{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_tracked_files=$(git status --porcelain --untracked-files=no -- cmd internal config hack/tracing-kind.sh | wc -l)"
  echo "trace_id=$TRACE_ID"
} >"$OUT/provenance.txt"

log "== images"
docker build -q -t "$OP_IMG" . >>"$LOG" 2>&1 || die "build $OP_IMG"
docker build -q -t "$GW_IMG" -f Dockerfile.gateway . >>"$LOG" 2>&1 || die "build $GW_IMG"
docker build -q -t "$STUB_IMG" -f Dockerfile.benchharness . >>"$LOG" 2>&1 || die "build $STUB_IMG"

log "== cluster $CLUSTER"
ko_create "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || die "kind create"
CREATED=1
# Only the images built here are side-loaded; the collector, Jaeger and busybox are pulled by the node, because kind
# refuses to import a multi-platform public image whose other platforms' layers the local Docker never fetched.
for img in "$OP_IMG" "$GW_IMG" "$STUB_IMG"; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load $img"
done

log "== collector and Jaeger"
"$KUSTOMIZE" build config/tracing-kind | k apply -f - >>"$LOG" 2>&1 || die "tracing stack"
k -n tracing create deployment probe --image=busybox:1.37.0 -- sleep 86400 >>"$LOG" 2>&1 || die "probe"
for d in otel-collector jaeger probe; do
  k -n tracing rollout status "deploy/$d" --timeout=300s >>"$LOG" 2>&1 || die "$d rollout"
done

log "== kueue, operator and gateway, tracing on"
"$KUSTOMIZE" build config/kueue-controller >"$WORK/kueue.yaml" || die "kustomize kueue"
for i in $(seq 30); do
  k apply --server-side -f "$WORK/kueue.yaml" >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "kueue apply"
  sleep 10
done
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
for i in $(seq 30); do
  k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "resourceflavor"
  sleep 10
done
"$KUSTOMIZE" build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
"$KUSTOMIZE" build config/operator | setimage "$OP_IMG" | k apply --server-side -f - >>"$LOG" 2>&1 || die "operator"
k -n "$SYS" create secret generic gateway-api-keys --from-literal=premium-key=premium-1 >>"$LOG" 2>&1 || die "api keys"
"$KUSTOMIZE" build config/gateway | setimage "$GW_IMG" | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
# The only switch: the standard OTLP variables, set on both Deployments; without them both binaries export nothing.
for d in gpu-platform-control-plane-controller-manager gateway; do
  k -n "$SYS" set env "deploy/$d" OTEL_EXPORTER_OTLP_ENDPOINT="$OTLP" OTEL_EXPORTER_OTLP_INSECURE=true >>"$LOG" 2>&1 ||
    die "tracing env on $d"
  k -n "$SYS" rollout status "deploy/$d" --timeout=300s >>"$LOG" 2>&1 || die "$d rollout"
done

log "== tenant and stub engine"
k create namespace "$SERV" >>"$LOG" 2>&1 || die "namespace $SERV"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "policy and backend"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: premium-1-quota}
spec:
  tenant: premium-1
  targetNamespace: $SERV
  gpuClass: l40s
  limits: {gpuCount: 4}
  trainingQuota: true
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $MODEL, namespace: $SERV}
spec:
  model:
    name: $MODEL
    storageUri: "stub://profile?tokens=4&ttft-ms=5&itl-ms=2"
  image: $STUB_IMG
  gpuCount: 0
  replicas: 1
  port: 8090
EOF
wait_for "the backend Deployment" 120 k -n "$SERV" get deploy "$MODEL" >/dev/null || die "the operator made no Deployment"
k -n "$SERV" rollout status "deploy/$MODEL" --timeout=300s >>"$LOG" 2>&1 || die "backend rollout"

log "== one request with trace $TRACE_ID"
send() {
  k -n tracing exec deploy/probe -- wget -q -O - -T 10 \
    --header 'Authorization: Bearer premium-key' --header 'Content-Type: application/json' \
    --header "traceparent: 00-$TRACE_ID-$PARENT_ID-01" \
    --post-data "{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" \
    "http://gateway.$SYS.svc:8080/v1/chat/completions" >"$OUT/response.txt" 2>>"$LOG"
}
# The gateway's informer may still be syncing the new InferenceDeployment, so a 404 before it is retried.
wait_for "a 200 through the gateway" 120 send || die "the gateway did not answer the request"

has_trace() {
  jaeger "/api/traces/$TRACE_ID" >"$OUT/gateway-trace.json" &&
    python3 -c '
import json, sys
spans = json.load(open(sys.argv[1]))["data"][0]["spans"]
sys.exit(0 if any(s["operationName"] == "gateway.upstream" for s in spans) else 1)' "$OUT/gateway-trace.json" 2>>"$LOG"
}
wait_for "the request trace in Jaeger" 90 has_trace || die "trace $TRACE_ID did not reach Jaeger"

has_reconcile() {
  jaeger "/api/traces?service=gpu-platform-operator&operation=reconcile.inferencedeployment&limit=50" >"$WORK/reconciles.json" &&
    python3 -c '
import json, sys
traces = json.load(open(sys.argv[1]))["data"]
for t in traces:
    if any(s["operationName"] == "k8s.create Deployment" for s in t["spans"]):
        json.dump({"data": [t]}, open(sys.argv[2], "w"), indent=1)
        sys.exit(0)
sys.exit(1)' "$WORK/reconciles.json" "$OUT/reconcile-trace.json" 2>>"$LOG"
}
wait_for "a serving reconcile trace with its Deployment create" 90 has_reconcile ||
  die "no reconcile.inferencedeployment trace with a Deployment create reached Jaeger"

# The tree as an operator reads it: each span under its parent, with its duration.
for f in gateway-trace reconcile-trace; do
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
log "PASS: $OUT/gateway-trace.json and $OUT/reconcile-trace.json"
