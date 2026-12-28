#!/usr/bin/env bash
#
# The control API's rehearsal on kind: the gateway in front of the CPU stub, keys issued and revoked through the
# control API, and the control API and its Postgres killed while streamed load runs.
#
#   bash hack/control-api-kind.sh            writes hack/control-api-kind/runs/<UTC time>/
#
# What it measures, each written to result.json and each failing the script when false:
#   propagation   100 rounds of issue, accept, revoke, refuse; the revoke clock starts before the revoke request
#   kill          capacityrun streams 8 req/s for 90s; at 20s the control API Pod is force-deleted and scaled to 0, at
#                 35s Postgres is scaled to 0, and both stay down until the load ends; every request must complete
#   restart       both come back, the ledger is pulled, and the reconciliation against the gateway's own /usage matches,
#                 then the control API is restarted again and the totals must be identical
#   replay        the cursor is reset to 0 and the whole gateway ledger is read again: every row is a duplicate and the
#                 totals do not move
#
# The cluster is its own (control-api, host ports 30580 to 30582), created fresh and deleted at the end.
# A cluster of that name that already exists is refused, never deleted: it is someone else's.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$(dirname "$0")/lib/grpc-tls.sh" || exit 2
# Listings are read through kube-list, so a failed kubectl is never read as an empty namespace.
# shellcheck source=hack/lib/kube-list.sh
. "$(dirname "$0")/lib/kube-list.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1
if [ -f go.mod ]; then export GOTOOLCHAIN="go$(awk '/^go [0-9]/{print $2}' go.mod)"; fi

CLUSTER=control-api
# The CPUs this rehearsal's builds and cluster may use; the host is shared with other work.
CPUSET=${CPUSET:-16-31}
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
# The load tenant claims this namespace, and the gateway routes a tenant only to models in its own namespace.
SERVING_NS=load-ns
CNS=control-api
TAG=control-api-kind
GW_PORT=30580
API_PORT=30581
STUB_PORT=30582
MODEL=qwen2.5-3b-instruct
NAME=qwen-control
STUB_URI="stub://profile?tokens=128&ttft-ms=20&itl-ms=8&usage=request"
CONTRACT=experiments/a10g-capacity/kit/contract.json
REC=hack/control-api-kind/runs/$(date -u +%Y%m%dT%H%M%SZ)
USAGE_TOKEN=usage-report-token
ADMIN=root
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
CREATED=""
RUN_START=$(date +%s)
mkdir -p "$REC" || exit 1
LOG=$REC/log.txt
WORK=$(mktemp -d)
CR=$WORK/capacityrun

log()  { echo -e "$*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
run()  { echo "+ $*" | tee -a "$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
  rm -rf "$WORK"
  if [ -n "$CREATED" ]; then run ko_delete "$CLUSTER" "$KO_MARK"; fi
}
die() {
  log "FAILED at: $*"
  # CREATED is set before the create and stays set when the create lost a race.
  # The marker is written only by a create that succeeded, so without it the signal would go to someone else's cluster.
  if [ -n "$CREATED" ] && [ -f "$KO_MARK" ]; then
    # SIGQUIT makes the JVM print every thread's stack to its log, which says what a hung call was waiting on.
    k -n "$CNS" exec deploy/control-api -- kill -3 1 >/dev/null 2>&1 && sleep 2
    { k -n "$NS" logs deploy/gateway --tail=100; k -n "$CNS" logs deploy/control-api --tail=2000; k get pods -A -o wide; } \
      > "$REC/failure-cluster.txt" 2>&1
  fi
  teardown
  exit 1
}
API=http://127.0.0.1:$API_PORT
GW=http://127.0.0.1:$GW_PORT
# api METHOD PATH [BODY]: the control API as the admin; fails on any status of 400 or more.
api() {
  curl -sS --fail-with-body --max-time 30 -u "$ADMIN:$ADMIN_PW" -X "$1" -H 'Content-Type: application/json' \
    ${3:+-d "$3"} "$API$2"
}
psql_c() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -tAc "$1"; }

step "0. preflight"
for tool in docker kind kubectl jq curl go python3 openssl; do command -v "$tool" >/dev/null || die "missing $tool"; done
[ -z "$(git status --porcelain -- cmd internal api config services hack/control-api-kind.sh hack/control-api-kind/propagation.py)" ] \
  || die "uncommitted changes under cmd, internal, api, config, services or the rehearsal; the rehearsed code must be a commit"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "stub=$STUB_URI"
  echo "load=stage kind:8:90 (contract $(sha256sum "$CONTRACT" | cut -d' ' -f1)), control API killed at 20s, Postgres at 35s"
  echo "propagation=100 rounds, poll gap 2ms"
} > "$REC/settings.txt"
cat "$REC/settings.txt" | tee -a "$LOG"

step "1. build capacityrun and the control API jar"
run go build -o "$CR" ./cmd/capacityrun || die "build capacityrun"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "bootJar"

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
      - {containerPort: $API_PORT, hostPort: $API_PORT, listenAddress: "127.0.0.1", protocol: TCP}
      - {containerPort: $STUB_PORT, hostPort: $STUB_PORT, listenAddress: "127.0.0.1", protocol: TCP}
EOF
CREATED=1
run ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" || die "kind create"
# Everything the cluster runs shares the node container's CPUs, so confining it confines the whole rehearsal.
run docker update --cpuset-cpus "$CPUSET" "$CLUSTER-control-plane" || die "confine the kind node"

step "3. install Kueue v0.18.3 (the operator's caches need its CRDs)"
k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml >>"$LOG" 2>&1 || die "kueue apply"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue not Available"

step "4. build and load images (tag $TAG)"
# The builds are confined to CPUSET because the host is shared; BuildKit cannot confine a build, the legacy builder can.
. hack/lib/build-stages.sh || die "read hack/lib/build-stages.sh"
drop_old_build_stages >>"$LOG" 2>&1
build() { DOCKER_BUILDKIT=0 run docker build --cpuset-cpus "$CPUSET" --build-arg TARGETARCH=amd64 "$@"; }
build -t controller:$TAG -f Dockerfile . || die "operator image"
build -t gateway:$TAG -f Dockerfile.gateway . || die "gateway image"
build -t benchharness:$TAG -f Dockerfile.benchharness . || die "benchharness image"
build -t control-api:$TAG services/control-api || die "control API image"
for i in controller:$TAG gateway:$TAG benchharness:$TAG control-api:$TAG; do
  run kind load docker-image "$i" --name "$CLUSTER" || die "kind load $i"
done

step "5. CRDs and the operator"
kubectl kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
kubectl kustomize config/operator | k apply --server-side -f - >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
k -n "$NS" set image "$DEP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout"

step "6. the gateway with the usage ledger, and an api-keys Secret that starts empty"
kubectl kustomize config/gateway | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$NS" create secret generic gateway-api-keys >>"$LOG" 2>&1 || die "api keys"
k -n "$NS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || die "prices"
k -n "$NS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
k -n "$NS" set image deploy/gateway gateway=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
k -n "$NS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/args","value":["--admission-mode=off","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]},
  {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"usage","emptyDir":{}},{"name":"prices","configMap":{"name":"usage-prices"}},{"name":"usage-token","secret":{"secretName":"usage-token"}}]},
  {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"usage","mountPath":"/var/lib/usage"},{"name":"prices","mountPath":"/etc/usage","readOnly":true},{"name":"usage-token","mountPath":"/etc/usage-token","readOnly":true}]}
]' >>"$LOG" 2>&1 || die "gateway patch"
k -n "$NS" rollout status deploy/gateway --timeout=180s >>"$LOG" 2>&1 || die "gateway rollout"
# The metrics port is kept off the gateway's Service on purpose; this rehearsal-only Service is how the control API
# reaches /usage/records, behind the usage token.
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "gateway usage service"
apiVersion: v1
kind: Service
metadata: {name: gateway-usage, namespace: $NS}
spec:
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
---
apiVersion: v1
kind: Service
metadata: {name: gateway-evidence, namespace: $NS}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}]
EOF

step "7. the tenants' policies and the stub"
run k apply -f config/kueue/resourceflavor.yaml || die "resourceflavor"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# Each tenant claims its own namespace; two policies claiming one namespace make the operator refuse to serve it.
for t in load probe; do
  k create namespace "$t-ns" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
  cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "policy $t"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: $t-quota
spec:
  tenant: $t
  targetNamespace: $t-ns
  gpuClass: l40s
  limits:
    gpuCount: 4
  trainingQuota: true
  rateLimit:
    requestsPerMinute: 600000
    burst: 10000
EOF
done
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
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "stub service"
apiVersion: v1
kind: Service
metadata: {name: stub-evidence, namespace: $SERVING_NS}
spec:
  type: NodePort
  selector: {app.kubernetes.io/instance: $NAME}
  ports: [{name: http, port: 8090, targetPort: http, nodePort: $STUB_PORT}]
EOF

step "8. the control API and Postgres"
k create namespace "$CNS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
k -n "$CNS" create secret generic control-api-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token copy"
# The control API's gRPC port serves TLS only, and its Pod waits for this Secret.
{ grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "control-api.$CNS.svc"; } >>"$LOG" 2>&1 || die "gRPC certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 || die "gRPC TLS secret"
cat > "$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: $ADMIN, password: "{noop}$ADMIN_PW", role: ADMIN}
  usage:
    pull-interval: 2s
    sources:
      - {name: gateway, url: "http://gateway-usage.$NS.svc:8081", token-file: /etc/usage-token/token}
EOF
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 || die "config"
sed -e "s/GATEWAY_NS/$NS/g" -e "s/control-api:TAG/control-api:$TAG/" services/control-api/deploy/kind.yaml | k apply -f - >>"$LOG" 2>&1 || die "control API manifests"
k -n "$CNS" rollout status deploy/postgres --timeout=180s >>"$LOG" 2>&1 || die "postgres rollout"
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API rollout"
for _ in $(seq 1 60); do curl -sf "$API/actuator/health/readiness" >/dev/null && break; sleep 2; done

step "9. tenants and a key for the load, issued through the control API"
api POST /api/v1/tenants '{"id":"load","displayName":"Load"}' >>"$LOG" || die "tenant load"
api POST /api/v1/tenants '{"id":"probe","displayName":"Probe"}' >>"$LOG" || die "tenant probe"
LOAD_KEY=$(api POST /api/v1/tenants/load/keys '{"scopes":["inference"]}' | jq -r .secret) || die "issue load key"
[ -n "$LOAD_KEY" ] && [ "$LOAD_KEY" != null ] || die "no load key"
k -n "$NS" get secret gateway-api-keys -o json | jq '{annotations: .metadata.annotations, entries: (.data | keys)}' > "$REC/secret-after-issue.json"
log "Secret after issue: $(jq -c . "$REC/secret-after-issue.json")"
jq -e '.entries | all(startswith("sha256-"))' "$REC/secret-after-issue.json" >/dev/null || die "a plaintext entry is in the Secret"

chat() {
  curl -sS "$@" -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $LOAD_KEY" -H 'Content-Type: application/json' \
    -d "{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" "$GW/v1/chat/completions" 2>>"$LOG"
}
code=""
for _ in $(seq 1 40); do code=$(chat --max-time 10); [ "$code" = 200 ] && break; sleep 3; done
log "smoke with the issued key: $code"
[ "$code" = 200 ] || die "smoke"

step "10. revoke propagation, 100 rounds"
python3 hack/control-api-kind/propagation.py --api "$API" --gateway "$GW" --tenant probe --user "$ADMIN" \
  --password "$ADMIN_PW" --rounds 100 > "$REC/propagation.jsonl" 2>>"$LOG"
prop_rc=$?
tail -1 "$REC/propagation.jsonl" | tee -a "$LOG"
[ "$prop_rc" = 0 ] || die "propagation exited $prop_rc"

step "11. streamed load with the control API and then Postgres killed"

"$CR" stage --contract "$CONTRACT" --segments "kind:8:90" --seed 7190 --target "$GW" --api-key "$LOAD_KEY" \
  --out "$REC/stage" --request-id-prefix ctl >>"$LOG" 2>&1 &
STAGE_PID=$!
sleep 20
KILL_AT=$(date -u +%H:%M:%S.%N)
k -n "$CNS" scale deploy/control-api --replicas=0 >>"$LOG" 2>&1 || die "scale control API down"
k -n "$CNS" delete pod -l app=control-api --grace-period=0 --force >>"$LOG" 2>&1
sleep 15
PG_AT=$(date -u +%H:%M:%S.%N)
k -n "$CNS" scale deploy/postgres --replicas=0 >>"$LOG" 2>&1 || die "scale postgres down"
sleep 5
api_down=$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "$API/actuator/health" || true)
pods_down=$(kl_count k -n "$CNS" get pods --no-headers) || die "could not list the pods in $CNS to confirm the kill"
log "control API killed at $KILL_AT, Postgres at $PG_AT; health answered '$api_down', pods in $CNS: $pods_down"
[ "$pods_down" = 0 ] || die "the control namespace still has pods; the kill did not take"
wait "$STAGE_PID"
stage_rc=$?
log "stage exited $stage_rc"
# A load that died early leaves fewer rows than its trace scheduled, and every row it did write could still be a success.
[ "$stage_rc" = 0 ] || die "capacityrun exited $stage_rc"
scheduled=$(wc -l < "$REC/stage/trace.jsonl")
jq -s --argjson scheduled "$scheduled" '{scheduled: $scheduled, rows: length,
  ok: map(select(.httpStatus == 200 and .disposition == "completed" and .streamTerminated == true)) | length,
  failed: map(select(.httpStatus != 200 or .disposition != "completed" or .streamTerminated != true)) | length,
  statuses: (group_by(.httpStatus) | map({key: (.[0].httpStatus | tostring), value: length}) | from_entries),
  dispositions: (group_by(.disposition) | map({key: .[0].disposition, value: length}) | from_entries)}' \
  "$REC/stage/raw.jsonl" > "$REC/kill-load.json" || die "score the load"
log "load: $(jq -c . "$REC/kill-load.json")"

step "12. bring both back; the ledger is pulled and reconciled against the gateway"
k -n "$CNS" scale deploy/postgres --replicas=1 >>"$LOG" 2>&1
k -n "$CNS" rollout status deploy/postgres --timeout=180s >>"$LOG" 2>&1 || die "postgres back"
k -n "$CNS" scale deploy/control-api --replicas=1 >>"$LOG" 2>&1
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API back"
for _ in $(seq 1 60); do curl -sf "$API/actuator/health/readiness" >/dev/null && break; sleep 2; done
# The ledger is written by one goroutine after each response ends; this waits for the last of them.
sleep 5
TO=$(date -u -d "@$(( $(date +%s) + 60 ))" +%Y-%m-%dT%H:%M:%SZ)
# The window opens before the cluster existed, so it holds every row the gateway ever wrote.
FROM=$(date -u -d "@$(( RUN_START - 60 ))" +%Y-%m-%dT%H:%M:%SZ)
api POST /api/v1/usage/sources/gateway/pull > "$REC/pull-after-restart.json" || die "pull"
api GET "/api/v1/usage/reconciliation?source=gateway&from=$FROM&to=$TO" > "$REC/reconcile-after-restart.json" || die "reconcile"
log "reconciliation: $(jq -c '{matched, gatewayLostRecords, conflicts, tenants}' "$REC/reconcile-after-restart.json")"
api GET "/api/v1/tenants/load/usage?from=$FROM&to=$TO" > "$REC/load-usage-1.json" || die "load usage"

step "13. restart the control API once more; the totals must not move"
OLD_PODS=$(k -n "$CNS" get pods -l app=control-api -o name)
k -n "$CNS" rollout restart deploy/control-api >>"$LOG" 2>&1
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API restart"
# rollout status returns once the new Pod is ready, while the old one may still be in the NodePort's path, so the old
# Pod must be gone before the next call.
for p in $OLD_PODS; do k -n "$CNS" wait --for=delete "$p" --timeout=120s >>"$LOG" 2>&1; done
for _ in $(seq 1 60); do curl -sf "$API/actuator/health/readiness" >/dev/null && break; sleep 2; done
api GET "/api/v1/tenants/load/usage?from=$FROM&to=$TO" > "$REC/load-usage-2.json" || die "load usage after restart"

step "14. replay the whole gateway ledger: every row is a duplicate"
before=$(psql_c "SELECT COUNT(*) || ' ' || SUM(input_tokens) || ' ' || SUM(output_tokens) FROM usage_ledger") || die "count before"
psql_c "UPDATE ingest_cursors SET last_seq = 0 WHERE source = 'gateway'" >>"$LOG" 2>&1 || die "reset cursor"
api POST /api/v1/usage/sources/gateway/pull > "$REC/replay-pull.json" || die "replay pull"
after=$(psql_c "SELECT COUNT(*) || ' ' || SUM(input_tokens) || ' ' || SUM(output_tokens) FROM usage_ledger") || die "count after"
log "ledger rows/input/output before replay: $before, after: $after; replay pass: $(jq -c . "$REC/replay-pull.json")"
api GET "/api/v1/usage/reconciliation?source=gateway&from=$FROM&to=$TO" > "$REC/reconcile-after-replay.json" || die "reconcile after replay"

step "15. compare"
curl -sS --max-time 10 "http://127.0.0.1:$STUB_PORT/stats" > "$REC/stub-stats.json" || die "stub stats"
k -n "$CNS" logs deploy/control-api --tail=300 > "$REC/control-api.log" 2>&1
k -n "$NS" logs deploy/gateway --tail=300 > "$REC/gateway.log" 2>&1
jq -n \
  --slurpfile prop <(tail -1 "$REC/propagation.jsonl") \
  --slurpfile kill "$REC/kill-load.json" \
  --slurpfile rec1 "$REC/reconcile-after-restart.json" \
  --slurpfile rec2 "$REC/reconcile-after-replay.json" \
  --slurpfile u1 "$REC/load-usage-1.json" \
  --slurpfile u2 "$REC/load-usage-2.json" \
  --slurpfile replay "$REC/replay-pull.json" \
  --slurpfile stub "$REC/stub-stats.json" \
  --arg before "$before" --arg after "$after" '
  {
    propagation: $prop[0],
    killLoad: $kill[0],
    reconciledAfterRestart: $rec1[0].matched,
    reconciledAfterReplay: $rec2[0].matched,
    loadTotalsBeforeRestart: $u1[0].totals,
    loadTotalsAfterRestart: $u2[0].totals,
    replay: $replay[0],
    ledgerBeforeReplay: $before,
    ledgerAfterReplay: $after,
    stub: {requests: $stub[0].requestsServed, usageCompletionTokens: $stub[0].usageCompletionTokens}
  }
  | .restartTotalsEqual = (.loadTotalsBeforeRestart == .loadTotalsAfterRestart)
  | .replayDoubleCounted = (.replay.inserted)
  | .replayTotalsEqual = (.ledgerBeforeReplay == .ledgerAfterReplay)
  | .killFailedRequests = .killLoad.failed' | tee "$REC/result.json" | tee -a "$LOG"
jq -e '.killFailedRequests == 0 and .killLoad.rows == .killLoad.scheduled and .killLoad.rows > 0 and .reconciledAfterRestart and .reconciledAfterReplay
  and .restartTotalsEqual and .replayDoubleCounted == 0 and .replayTotalsEqual
  and .propagation.failedRounds == 0' "$REC/result.json" >/dev/null \
  || die "a criterion is false: $(jq -c '{killFailedRequests, reconciledAfterRestart, reconciledAfterReplay, restartTotalsEqual, replayDoubleCounted, replayTotalsEqual}' "$REC/result.json")"

log "record: $REC"
# Last, because a line logged after it would hide its status, and a cluster left behind can block the next run.
teardown || { log "FAILED at: teardown, cluster $CLUSTER could not be deleted; see $LOG"; exit 1; }
