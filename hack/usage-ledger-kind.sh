#!/usr/bin/env bash
#
# The usage ledger's rehearsal on kind (issue #718): load through the gateway in front of the CPU stub, then compare
# the ledger's totals with what the stub says it served.
#
#   bash hack/usage-ledger-kind.sh            writes hack/usage-ledger-kind/<UTC time>/
#
# Three populations, all through the gateway:
#   stage        capacityrun's open-loop stage at 8 req/s for 60s; the client sets include_usage itself
#   unasked      40 streaming curl requests with no stream_options, so the gateway must ask the stub for usage
#   cut          20 streaming curl requests the client abandons at 0.4s, inside a 128-token stream that takes about 1s
#
# The stub counts the content chunks it wrote and the usage chunks it sent (/stats); the gateway's /usage reports the
# ledger.
# Input and output tokens must equal what the stub's usage chunks reported, because only engine usage is a token count.
# The stub writes one token per content event, so the ledger's output tokens plus the content events of its estimated
# records must equal the content the stub sent, less only what a cut request never let reach the gateway's client
# writer; that gap is reported apart.
# The script fails when any equality is false.
#
# The cluster is its own (usage-ledger, host ports 30480 and 30482), created fresh and deleted at the end.
# A cluster of that name that already exists is refused, never deleted: it is someone else's.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1
if [ -f go.mod ]; then export GOTOOLCHAIN="go$(awk '/^go [0-9]/{print $2}' go.mod)"; fi

CLUSTER=usage-ledger
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
SERVING_NS=serving
TAG=usage-ledger
GW_PORT=30480
METRICS_PORT=30481
STUB_PORT=30482
MODEL=qwen2.5-3b-instruct
NAME=qwen-usage
TENANT=usage
KEY=usage-key
STUB_URI="stub://profile?tokens=128&ttft-ms=20&itl-ms=8&usage=request"
CONTRACT=experiments/a10g-capacity/kit/contract.json
REC=hack/usage-ledger-kind/$(date -u +%Y%m%dT%H%M%SZ)
USAGE_TOKEN=usage-report-token
# CREATED is set once this script created the cluster, and only then does teardown delete it.
CREATED=""
mkdir -p "$REC" || exit 1
LOG=$REC/log.txt
WORK=$(mktemp -d)
CR=$WORK/capacityrun
PF_PID=""

log()  { echo -e "$*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* =====" | tee -a "$LOG"; }
run()  { echo "+ $*" | tee -a "$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
  [ -n "$PF_PID" ] && kill "$PF_PID" 2>/dev/null
  rm -rf "$WORK"
  if [ -n "$CREATED" ]; then run ko_delete "$CLUSTER" "$KO_MARK"; fi
}
die() {
  log "FAILED at: $*"
  if [ -n "$CREATED" ]; then
    { k -n "$NS" logs deploy/gateway --tail=100; k get pods -A -o wide; } > "$REC/failure-cluster.txt" 2>&1
  fi
  teardown
  exit 1
}

step "0. preflight"
for tool in docker kind kubectl jq curl go; do command -v "$tool" >/dev/null || die "missing $tool"; done
[ -z "$(git status --porcelain -- cmd internal api config)" ] || die "uncommitted changes under cmd, internal, api or config; the rehearsed gateway must be a commit"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "stub=$STUB_URI"
  echo "gateway=--admission-mode=off --usage-ledger-path=/var/lib/usage/usage.db --usage-prices-path=/etc/usage/usage-prices.json --usage-bearer-token-file=/etc/usage-token/token"
  echo "load=stage kind:8:60 (contract $(sha256sum "$CONTRACT" | cut -d' ' -f1)), 40 unasked, 20 cut at 0.4s"
} > "$REC/settings.txt"
cat "$REC/settings.txt" | tee -a "$LOG"

step "1. build capacityrun"
run go build -o "$CR" ./cmd/capacityrun || die "build capacityrun"

step "2. create the kind cluster"
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then die "a kind cluster named $CLUSTER already exists; delete it yourself if it is yours"; fi
cat > "$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: $CLUSTER
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
      - {containerPort: $STUB_PORT, hostPort: $STUB_PORT, listenAddress: "127.0.0.1", protocol: TCP}
EOF
CREATED=1
run ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" || die "kind create"

step "3. install Kueue v0.18.3 (the operator's caches need its CRDs)"
k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml >>"$LOG" 2>&1 || die "kueue apply"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue not Available"

step "4. build and load images (tag $TAG)"
run make docker-build IMG=controller:$TAG || die "operator image"
run make docker-build-gateway GATEWAY_IMG=gateway:$TAG || die "gateway image"
run make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG || die "benchharness image"
for i in controller gateway benchharness; do run kind load docker-image "$i:$TAG" --name "$CLUSTER" || die "kind load $i"; done

step "5. CRDs and the operator"
kubectl kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
kubectl kustomize config/operator | k apply --server-side -f - >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
k -n "$NS" set image "$DEP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout"

step "6. the gateway with the usage ledger on a writable volume and the shipped price table"
kubectl kustomize config/gateway | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$NS" create secret generic gateway-api-keys --from-literal="$KEY=$TENANT" >>"$LOG" 2>&1 || die "api keys"
k -n "$NS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || die "prices"
k -n "$NS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
k -n "$NS" set image deploy/gateway gateway=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
k -n "$NS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/args","value":["--admission-mode=off","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]},
  {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"usage","emptyDir":{}},{"name":"prices","configMap":{"name":"usage-prices"}},{"name":"usage-token","secret":{"secretName":"usage-token"}}]},
  {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"usage","mountPath":"/var/lib/usage"},{"name":"prices","mountPath":"/etc/usage","readOnly":true},{"name":"usage-token","mountPath":"/etc/usage-token","readOnly":true}]}
]' >>"$LOG" 2>&1 || die "gateway patch"
k -n "$NS" rollout status deploy/gateway --timeout=180s >>"$LOG" 2>&1 || die "gateway rollout"

step "7. the tenant's policy and the stub"
run k apply -f config/kueue/resourceflavor.yaml || die "resourceflavor"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "policy"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: $TENANT-quota
spec:
  tenant: $TENANT
  targetNamespace: $SERVING_NS
  gpuClass: l40s
  limits:
    gpuCount: 4
  trainingQuota: true
  rateLimit:
    requestsPerMinute: 600000
    burst: 10000
EOF
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "stub InferenceDeployment"
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: $NAME
  namespace: $SERVING_NS
spec:
  model:
    name: $MODEL
    storageUri: "$STUB_URI"
  image: benchharness:$TAG
  gpuCount: 0
  replicas: 1
  port: 8090
  admission:
    mode: "Off"
EOF
for _ in $(seq 1 40); do k -n "$SERVING_NS" get deploy "$NAME" >/dev/null 2>&1 && break; sleep 3; done
k -n "$SERVING_NS" rollout status "deploy/$NAME" --timeout=180s >>"$LOG" 2>&1 || die "stub rollout"
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "evidence services"
apiVersion: v1
kind: Service
metadata: {name: gateway-evidence, namespace: $NS}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}]
---
apiVersion: v1
kind: Service
metadata: {name: stub-evidence, namespace: $SERVING_NS}
spec:
  type: NodePort
  selector: {app.kubernetes.io/instance: $NAME}
  ports: [{name: http, port: 8090, targetPort: http, nodePort: $STUB_PORT}]
EOF
k -n "$NS" port-forward deploy/gateway "$METRICS_PORT:8081" >>"$LOG" 2>&1 &
PF_PID=$!

GW=http://127.0.0.1:$GW_PORT
chat() {
  curl -sS "$@" -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d "{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" "$GW/v1/chat/completions" 2>>"$LOG"
}

step "8. smoke through the gateway (it is in the ledger and in the stub's stats alike)"
code=""
for _ in $(seq 1 40); do code=$(chat --max-time 10); [ "$code" = 200 ] && break; sleep 3; done
log "smoke: $code"
[ "$code" = 200 ] || die "smoke"

step "9. load"
"$CR" stage --contract "$CONTRACT" --segments "kind:8:60" --seed 7180 --target "$GW" --api-key "$KEY" \
  --out "$REC/stage" --request-id-prefix usage 2>&1 | tee -a "$LOG" || die "stage"
for _ in $(seq 1 40); do chat --max-time 10; done > "$WORK/unasked.txt"
for _ in $(seq 1 20); do chat --max-time 0.4; done > "$WORK/cut.txt"
log "unasked codes: $(sort "$WORK/unasked.txt" | uniq -c | tr '\n' ' ')"
log "cut codes (000 is curl giving up at 0.4s): $(sort "$WORK/cut.txt" | uniq -c | tr '\n' ' ')"
# The ledger is written by one goroutine after each response ends; this waits for the last of them.
sleep 5

step "10. compare"
curl -sS --fail --max-time 10 -H "Authorization: Bearer $USAGE_TOKEN" "http://127.0.0.1:$METRICS_PORT/usage" > "$REC/usage.json" || die "read /usage"
curl -sS --max-time 10 "http://127.0.0.1:$STUB_PORT/stats" > "$REC/stub-stats.json" || die "read stub stats"
curl -sS --max-time 10 "http://127.0.0.1:$METRICS_PORT/metrics" | grep '^gpuaas_gateway_usage_' > "$REC/usage-metrics.txt"
k -n "$NS" logs deploy/gateway --tail=300 > "$REC/gateway.log" 2>&1
jq -n --slurpfile u "$REC/usage.json" --slurpfile s "$REC/stub-stats.json" '
  ($u[0].hours | map(select(.tenant == "'"$TENANT"'"))) as $h |
  {
    ledger: {
      requests: ($h | map(.requests) | add), completed: ($h | map(.completed) | add), cutShort: ($h | map(.cutShort) | add),
      incomplete: ($h | map(.incomplete) | add), refused: ($h | map(.refused) | add), failed: ($h | map(.failed) | add),
      engineFinal: ($h | map(.engineFinal) | add), enginePartial: ($h | map(.enginePartial) | add),
      estimated: ($h | map(.estimated) | add), unknown: ($h | map(.unknown) | add),
      inputTokens: ($h | map(.inputTokens) | add), outputTokens: ($h | map(.outputTokens) | add),
      contentEvents: ($h | map(.contentEvents) | add),
      lostRecords: $u[0].lostRecords, costUSD: ($u[0].tenants | map(select(.tenant == "'"$TENANT"'")) | .[0].costUSD)
    },
    stub: {requests: $s[0].requestsServed, contentTokensSent: $s[0].contentTokensSent,
      usagePromptTokens: $s[0].usagePromptTokens, usageCompletionTokens: $s[0].usageCompletionTokens}
  } | .input_equal = (.ledger.inputTokens == .stub.usagePromptTokens)
    | .output_equal = (.ledger.outputTokens == .stub.usageCompletionTokens)
    | .requests_equal = (.ledger.requests == .stub.requests)
    | .content_gap = (.stub.contentTokensSent - .ledger.outputTokens - .ledger.contentEvents)' \
  | tee "$REC/result.json" | tee -a "$LOG"
# jq -e exits non-zero on false, so a mismatch fails the rehearsal instead of being printed beside a zero exit.
jq -e '.input_equal and .output_equal and .requests_equal' "$REC/result.json" >/dev/null \
  || die "the ledger does not match what the stub served: $(jq -c '{input_equal, output_equal, requests_equal}' "$REC/result.json")"

log "record: $REC"
# Last, because a line logged after it would hide its status, and a cluster left behind can block the next run.
teardown || { log "FAILED at: teardown, cluster $CLUSTER could not be deleted; see $LOG"; exit 1; }
