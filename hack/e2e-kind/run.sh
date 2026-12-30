#!/usr/bin/env bash
#
# One run of the whole path: the Spring control API issues a key, a stream goes through the Go gateway to the CPU stub
# engine behind an operator-managed InferenceDeployment, the gateway's usage ledger is pulled into the control API's
# Postgres ledger, the key is revoked, and the engine Pod is killed under a live stream.
#
#   bash hack/e2e-kind/run.sh                         a fresh kind cluster e2e-<UTC time>, deleted at the end
#   E2E_CONTEXT=ctx E2E_CONFIRM_CONTEXT=ctx E2E_IMAGE_PREFIX=registry/path bash hack/e2e-kind/run.sh
#                                                     an existing, dedicated cluster; images are pushed to the prefix
#
# Writes hack/e2e-kind/runs/<UTC time>/ and scores it with score.py; the exit code is the scorer's.
# run.sh only records: each step writes 0 to steps.tsv when it reaches its end and 1 when a checked command fails it,
# and score.py decides, so a step that did not run is a FAIL there and never a silent pass.
#
# On an existing cluster the run installs Kueue, the CRDs and the operator cluster-wide and uses the namespaces below,
# so it is meant for a cluster made for it; it refuses a context whose namespaces already exist and deletes only the
# namespaces it created.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
# The cluster is created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. hack/lib/grpc-tls.sh || exit 2
if [ -f go.mod ]; then export GOTOOLCHAIN="go$(awk '/^go [0-9]/{print $2}' go.mod)"; fi

TS=$(date -u +%Y%m%dT%H%M%SZ)
CPUSET=${CPUSET:-16-31}
CONTEXT=${E2E_CONTEXT:-}
IMAGE_PREFIX=${E2E_IMAGE_PREFIX:-}
if [ -n "$CONTEXT" ]; then TARGET=context; CLUSTER=""; KCTX=$CONTEXT; else TARGET=kind; CLUSTER=${E2E_CLUSTER:-e2e-$(echo "$TS" | tr 'A-Z' 'a-z')}; KCTX=kind-$CLUSTER; fi
NS=gpu-platform-control-plane-system
CNS=control-api
TENANT=e2e
TENANT_NS=e2e-ns
PROBE_TENANT=probe
TAG=e2e-$TS
FAST_MODEL=qwen2.5-3b-instruct
SLOW_MODEL=stub-slow
FAST_URI="stub://profile?tokens=64&ttft-ms=20&itl-ms=10&usage=request"
SLOW_URI="stub://profile?tokens=600&ttft-ms=20&itl-ms=20&usage=request"
SERVE_COUNT=${E2E_SERVE_COUNT:-60}
SERVE_CONCURRENCY=4
REVOKE_PROBES=20
PROPAGATION_ROUNDS=${E2E_PROPAGATION_ROUNDS:-100}
KILL_AFTER_EVENTS=20
# What the gateway must call a stream whose engine died under it: started, then ended before the engine finished it.
KILL_OUTCOME=cut_short
PORT_BASE=${E2E_PORT_BASE:-30780}
GW_PORT=$PORT_BASE
API_PORT=$((PORT_BASE + 1))
ADMIN=root
REC=hack/e2e-kind/runs/$TS
WORK=${E2E_WORK:-${TMPDIR:-/tmp}/gpuaas-e2e}/$TS
mkdir -p "$REC" "$WORK" || exit 1
chmod 700 "$WORK"
LOG=$REC/log.txt
STEPS=$REC/steps.tsv
: > "$STEPS"
CREATED=""
CREATED_NS=()
CREATED_GW=()
PF_PIDS=()
CURRENT=""
RUN_START=$(date +%s)

log()  { echo -e "$*" | tee -a "$LOG"; }
step() { CURRENT=$1; echo -e "\n===== $1 ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
done_step() { printf '%s\t0\n' "$CURRENT" >> "$STEPS"; }
run()  { echo "+ $*" >> "$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
  for p in "${PF_PIDS[@]}"; do kill "$p" 2>/dev/null; done
  if [ -n "$CREATED" ]; then
    if run ko_delete "$CLUSTER" "$KO_MARK"; then
      log "removed what this run created of kind cluster $CLUSTER"
    else
      log "did not delete kind cluster $CLUSTER: kind-owned refused or failed, see $LOG"
    fi
    CREATED=""
  fi
  if [ "$TARGET" = context ]; then
    for n in "${CREATED_NS[@]}"; do k delete namespace "$n" --wait=false >>"$LOG" 2>&1; done
    # What this run created beside the gateway, so a second run on the same cluster starts from the same state.
    for r in "${CREATED_GW[@]}"; do k -n "$NS" delete "$r" --ignore-not-found >>"$LOG" 2>&1; done
  fi
  CREATED_GW=()
  rm -rf "$WORK"
  CREATED_NS=()
}
finish() {
  python3 -I hack/e2e-kind/score.py "$REC" 2>&1 | tee -a "$LOG"
  return "${PIPESTATUS[0]}"
}
die() {
  log "FAILED at $CURRENT: $*"
  printf '%s\t1\n' "$CURRENT" >> "$STEPS"
  if [ -n "$CREATED" ] || [ "$TARGET" = context ]; then
    { k -n "$NS" logs deploy/gateway --tail=200; k -n "$CNS" logs deploy/control-api --tail=300; k get pods -A -o wide; } \
      > "$REC/failure-cluster.txt" 2>&1
  fi
  finish
  exit 1
}
trap teardown EXIT
trap 'die "interrupted"' INT TERM

# forward NS TARGET REMOTE_PORT: a kubectl port-forward on a free local port, whose URL is left in FWD_URL.
# It must be called directly, not inside $( ): a subshell would record the process in its own copy of PF_PIDS, and
# teardown would never stop it.
forward() {
  local ns=$1 target=$2 rport=$3 lport
  FWD_URL=""
  lport=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
  k -n "$ns" port-forward "$target" "$lport:$rport" >>"$WORK/port-forward.log" 2>&1 &
  PF_PIDS+=($!)
  for _ in $(seq 1 50); do
    if python3 -c "import socket,sys; socket.create_connection(('127.0.0.1',$lport),1)" 2>/dev/null; then
      FWD_URL="http://127.0.0.1:$lport"; return 0
    fi
    sleep 0.2
  done
  return 1
}
api() {
  curl -sS --fail-with-body --max-time 30 -u "$ADMIN:$(cat "$WORK/admin-pw")" -X "$1" -H 'Content-Type: application/json' \
    ${3:+-d "$3"} "$API$2"
}
psql_c() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -tAc "$1"; }
image() { if [ -n "$IMAGE_PREFIX" ]; then echo "$IMAGE_PREFIX/$1:$TAG"; else echo "$1:$TAG"; fi; }

step preflight
for tool in docker kubectl jq curl python3 go openssl; do command -v "$tool" >/dev/null || die "missing $tool"; done
[ "$TARGET" = context ] || command -v kind >/dev/null || die "missing kind"
mem_kb=$(awk '/MemAvailable/{print $2}' /proc/meminfo)
log "MemAvailable ${mem_kb} kB"
MIN_AVAIL_GIB=${E2E_MIN_AVAIL_GIB:-8}
# Checked as a decimal first: a malformed value fails the arithmetic, which would skip the gate rather than fail it.
[[ $MIN_AVAIL_GIB =~ ^[0-9]+$ ]] || die "E2E_MIN_AVAIL_GIB must be a whole number of GiB, got '$MIN_AVAIL_GIB'"
[ "$TARGET" = context ] || [ "$mem_kb" -ge $((10#$MIN_AVAIL_GIB * 1024 * 1024)) ] || die "MemAvailable is below ${MIN_AVAIL_GIB}G"
# The whole tree, not a list of directories: go.mod, the Dockerfiles, .dockerignore and propagation.py are build or
# run inputs too, and run.json names only HEAD.
[ -z "$(git status --porcelain -- . ':!hack/e2e-kind/runs')" ] \
  || die "the working tree has uncommitted changes; the run must be of a commit"
if [ "$TARGET" = context ]; then
  [ "${E2E_CONFIRM_CONTEXT:-}" = "$CONTEXT" ] || die "set E2E_CONFIRM_CONTEXT=$CONTEXT to run on that cluster"
  [ -n "$IMAGE_PREFIX" ] || die "an existing cluster needs E2E_IMAGE_PREFIX, a registry it can pull from"
  for n in "$CNS" "$TENANT_NS" "$PROBE_TENANT-ns"; do
    k get namespace "$n" >/dev/null 2>&1 && die "namespace $n already exists on $CONTEXT; this run uses a cluster of its own"
  done
  k -n "$NS" get secret gateway-api-keys >/dev/null 2>&1 && die "the gateway key Secret already exists on $CONTEXT; another run's or a real one"
elif [ "${E2E_PORT_CHECK:-1}" = 1 ]; then
  # E2E_PORT_CHECK=0 is for the ownership check, whose stubbed kind never binds a port.
  for p in "$GW_PORT" "$API_PORT"; do
    # SO_REUSEADDR as Docker's own listener sets it, so the previous run's TIME_WAIT connections do not read as a listener.
    python3 -c "import socket; s=socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('127.0.0.1',$p)); s.listen()" 2>/dev/null \
      || die "host port $p is in use"
  done
fi
head -c 18 /dev/urandom | base64 | tr -d '/+=\n' > "$WORK/admin-pw"
head -c 18 /dev/urandom | base64 | tr -d '/+=\n' > "$WORK/usage-token"
jq -n --arg target "$TARGET" --arg cluster "${CLUSTER:-$CONTEXT}" --arg commit "$(git rev-parse HEAD)" \
  --arg tenant "$TENANT" --arg fast "$FAST_MODEL" --arg slow "$SLOW_MODEL" --arg fastUri "$FAST_URI" \
  --arg slowUri "$SLOW_URI" --arg killOutcome "$KILL_OUTCOME" --argjson serveCount "$SERVE_COUNT" \
  --argjson serveConcurrency "$SERVE_CONCURRENCY" --argjson revokeProbes "$REVOKE_PROBES" \
  --argjson propagationRounds "$PROPAGATION_ROUNDS" --argjson killAfterEvents "$KILL_AFTER_EVENTS" \
  '{target: $target, cluster: $cluster, commit: $commit, tenant: $tenant, fastModel: $fast, slowModel: $slow,
    fastStub: $fastUri, slowStub: $slowUri, serveCount: $serveCount, serveConcurrency: $serveConcurrency,
    revokeProbes: $revokeProbes, propagationRounds: $propagationRounds, killAfterEvents: $killAfterEvents,
    killOutcome: $killOutcome}' > "$REC/run.partial.json" || die "settings"
done_step

step build
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "bootJar"
# BuildKit cannot confine a build to CPUSET; the legacy builder can, and the host is shared.
. hack/lib/build-stages.sh || die "read hack/lib/build-stages.sh"
drop_old_build_stages >>"$LOG" 2>&1
build() { DOCKER_BUILDKIT=0 run docker build --cpuset-cpus "$CPUSET" --build-arg TARGETARCH=amd64 "$@"; }
build -t "$(image controller)" -f Dockerfile . || die "operator image"
build -t "$(image gateway)" -f Dockerfile.gateway . || die "gateway image"
build -t "$(image benchharness)" -f Dockerfile.benchharness . || die "benchharness image"
build -t "$(image control-api)" services/control-api || die "control API image"
done_step

step cluster
if [ "$TARGET" = kind ]; then
  cat > "$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: $CLUSTER
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
      - {containerPort: $API_PORT, hostPort: $API_PORT, listenAddress: "127.0.0.1", protocol: TCP}
EOF
  # ko_create refuses a name that is taken or cannot be listed, and records the nodes only once it made them.
  # CREATED is set only after it succeeds, so a refused name is neither deleted nor read for failure diagnostics.
  # A create that fails part way writes no marker, and its nodes are left for a person, as kind-owned says.
  run ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" || die "kind create"
  CREATED=1
  log "created kind cluster $CLUSTER"
  run docker update --cpuset-cpus "$CPUSET" "$CLUSTER-control-plane" || die "confine the kind node"
  for i in controller gateway benchharness control-api; do
    run kind load docker-image "$(image $i)" --name "$CLUSTER" || die "kind load $i"
  done
else
  for i in controller gateway benchharness control-api; do run docker push "$(image $i)" || die "push $i"; done
fi
k get nodes -o wide > "$REC/nodes.txt" 2>&1 || die "nodes"
done_step

step install
k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
# Kueue's Deployment reports Available before its webhook answers, and that webhook mutates every Deployment applied
# after it, so the first apply below is retried until the webhook takes calls.
for i in $(seq 1 30); do
  kubectl kustomize config/crd | k apply --server-side --force-conflicts --dry-run=server -f - >/dev/null 2>&1 \
    && k create deployment webhook-probe --image=busybox --dry-run=server -o name >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "the Kueue webhook never answered"
  sleep 5
done
# This commit's definitions must win over another branch's that Argo CD or an earlier run left under its own field
# manager, because the operator built from it is written for them.
# The probe above is forced too, or such a conflict would be read as a webhook that never answered.
kubectl kustomize config/crd | k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# --force-conflicts because a previous run on the same cluster left the image fields owned by kubectl set image.
kubectl kustomize config/operator | k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
k -n "$NS" set image "$DEP" manager="$(image controller)" >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout"
kubectl kustomize config/gateway | k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$NS" create secret generic gateway-api-keys >>"$LOG" 2>&1 || die "api keys Secret"
CREATED_GW+=(secret/gateway-api-keys)
k -n "$NS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || die "prices"
CREATED_GW+=(configmap/usage-prices)
k -n "$NS" create secret generic usage-token --from-file=token="$WORK/usage-token" >>"$LOG" 2>&1 || die "usage token"
CREATED_GW+=(secret/usage-token)
k -n "$NS" set image deploy/gateway gateway="$(image gateway)" >>"$LOG" 2>&1 || die "gateway image"
k -n "$NS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/args","value":["--admission-mode=off","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]},
  {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"usage","emptyDir":{}},{"name":"prices","configMap":{"name":"usage-prices"}},{"name":"usage-token","secret":{"secretName":"usage-token"}}]},
  {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"usage","mountPath":"/var/lib/usage"},{"name":"prices","mountPath":"/etc/usage","readOnly":true},{"name":"usage-token","mountPath":"/etc/usage-token","readOnly":true}]}
]' >>"$LOG" 2>&1 || die "gateway patch"
k -n "$NS" rollout status deploy/gateway --timeout=180s >>"$LOG" 2>&1 || die "gateway rollout"
# The metrics port stays off the gateway's own Service; this Service is how the control API reaches /usage/records.
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "gateway services"
apiVersion: v1
kind: Service
metadata: {name: gateway-usage, namespace: $NS}
spec:
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
---
apiVersion: v1
kind: Service
metadata: {name: gateway-e2e, namespace: $NS}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}]
EOF
CREATED_GW+=(service/gateway-usage service/gateway-e2e)
run k apply -f config/kueue/resourceflavor.yaml || die "resourceflavor"
for t in "$TENANT" "$PROBE_TENANT"; do
  k create namespace "$t-ns" >>"$LOG" 2>&1 || die "namespace $t-ns"
  CREATED_NS+=("$t-ns")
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
for pair in "e2e-fast|$FAST_MODEL|$FAST_URI" "e2e-slow|$SLOW_MODEL|$SLOW_URI"; do
  IFS='|' read -r name model uri <<< "$pair"
  cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "InferenceDeployment $name"
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: $name
  namespace: $TENANT_NS
spec:
  model:
    name: $model
    storageUri: "$uri"
  image: $(image benchharness)
  gpuCount: 0
  replicas: 1
  port: 8090
  admission:
    mode: "Off"
EOF
done
for name in e2e-fast e2e-slow; do
  for _ in $(seq 1 40); do k -n "$TENANT_NS" get deploy "$name" >/dev/null 2>&1 && break; sleep 3; done
  k -n "$TENANT_NS" rollout status "deploy/$name" --timeout=180s >>"$LOG" 2>&1 || die "$name rollout"
done
k create namespace "$CNS" >>"$LOG" 2>&1 || die "namespace $CNS"
CREATED_NS+=("$CNS")
head -c 18 /dev/urandom | base64 | tr -d '/+=\n' > "$WORK/db-pw"
k -n "$CNS" create secret generic control-api-db --from-file=password="$WORK/db-pw" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic usage-token --from-file=token="$WORK/usage-token" >>"$LOG" 2>&1 || die "usage token copy"
# The control API's gRPC port serves TLS only, and its Pod waits for this Secret.
{ grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "control-api.$CNS.svc"; } >>"$LOG" 2>&1 || die "gRPC certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 || die "gRPC TLS secret"
# Pulls are made by this script at known points, so a scheduled pull cannot race the replay in the replay step.
cat > "$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: $ADMIN, password: "{noop}$(cat "$WORK/admin-pw")", role: ADMIN}
  usage:
    pull-interval: 1h
    sources:
      - {name: gateway, url: "http://gateway-usage.$NS.svc:8081", token-file: /etc/usage-token/token}
EOF
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 || die "config"
pull_policy=Never
[ -n "$IMAGE_PREFIX" ] && pull_policy=IfNotPresent
sed -e "s/GATEWAY_NS/$NS/g" -e "s|image: control-api:TAG|image: $(image control-api)|" \
  -e "s/imagePullPolicy: Never/imagePullPolicy: $pull_policy/" -e "s/nodePort: 30581/nodePort: $API_PORT/" \
  services/control-api/deploy/kind.yaml > "$WORK/control-api.yaml" || die "control API manifest"
grep -q "nodePort: $API_PORT" "$WORK/control-api.yaml" || die "the control API manifest no longer has the NodePort this run rewrites"
k apply -f "$WORK/control-api.yaml" >>"$LOG" 2>&1 || die "control API manifests"
k -n "$CNS" rollout status deploy/postgres --timeout=180s >>"$LOG" 2>&1 || die "postgres rollout"
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API rollout"
if [ "$TARGET" = kind ]; then
  GW=http://127.0.0.1:$GW_PORT
  API=http://127.0.0.1:$API_PORT
else
  forward "$NS" svc/gateway-e2e 8080 || die "gateway port-forward"
  GW=$FWD_URL
  forward "$CNS" svc/control-api 8080 || die "control API port-forward"
  API=$FWD_URL
fi
for _ in $(seq 1 60); do curl -sf "$API/actuator/health/readiness" >/dev/null && break; sleep 2; done
curl -sf "$API/actuator/health/readiness" >/dev/null || die "control API not ready"
done_step

step tenant-and-key
api POST /api/v1/tenants "{\"id\":\"$TENANT\",\"displayName\":\"E2E\"}" > "$REC/tenant.json" || die "tenant $TENANT"
api POST /api/v1/tenants "{\"id\":\"$PROBE_TENANT\",\"displayName\":\"Probe\"}" >> "$LOG" || die "tenant $PROBE_TENANT"
api POST "/api/v1/tenants/$TENANT/keys" '{"scopes":["inference"]}' > "$WORK/issue.json" || die "issue key"
jq -r .secret "$WORK/issue.json" > "$WORK/key"
KEY_ID=$(jq -r .key.id "$WORK/issue.json")
[ -s "$WORK/key" ] && [ "$(cat "$WORK/key")" != null ] && [ -n "$KEY_ID" ] && [ "$KEY_ID" != null ] || die "no key in the issue answer"
# The evidence carries no key material: not the key, not its display prefix, and not its hash, only an 8-hex label of
# the hash, which is enough to match the same key across the Secret and Postgres and too short to stand for it.
jq 'del(.secret, .key.keyPrefix)' "$WORK/issue.json" > "$REC/key-issued.json"
KEY_SHA=$(tr -d '\n' < "$WORK/key" | sha256sum | cut -d' ' -f1)
k -n "$NS" get secret gateway-api-keys -o json > "$WORK/secret.json" || die "read Secret"
# A hashed entry keeps its 8-hex label; any other entry name could be a plaintext key, so it is kept only as a count.
jq '{annotations: .metadata.annotations, entries: ([.data | keys[] ] | to_entries
  | map(if (.value | test("^sha256-[0-9a-f]{64}$")) then .value[0:15] else "unhashed-\(.key)" end))}' \
  "$WORK/secret.json" > "$REC/secret-after-issue.json" || die "Secret entries"
done_step

step serve
python3 -I hack/e2e-kind/client.py accept --gateway "$GW" --key-file "$WORK/key" --model no-such-model \
  --prefix "e2e-$TS-accept-main" --out "$REC/accept-main.json" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "the gateway never accepted the issued key"
python3 -I hack/e2e-kind/client.py serve --gateway "$GW" --key-file "$WORK/key" --model "$FAST_MODEL" \
  --count "$SERVE_COUNT" --concurrency "$SERVE_CONCURRENCY" --prefix "e2e-$TS-serve" --out "$REC/serve.jsonl" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "serve"
done_step

step pull-and-reconcile
# The ledger is written by one goroutine after each response ends; this waits for the last of them.
sleep 3
api POST /api/v1/usage/sources/gateway/pull > "$REC/pull-after-serve.json" || die "pull"
done_step

step revoke-main-key
python3 -I hack/e2e-kind/client.py revoke --api "$API" --gateway "$GW" --user "$ADMIN" --password-file "$WORK/admin-pw" \
  --tenant "$TENANT" --key-id "$KEY_ID" --key-file "$WORK/key" --model no-such-model --probes "$REVOKE_PROBES" \
  --prefix "e2e-$TS-revoke" --out "$REC/revoke.json" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "revoke"
# One real stream with the revoked key, so the refusal is shown on the serving path and not only on the probe.
code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 -H "Authorization: Bearer $(cat "$WORK/key")" \
  -H 'Content-Type: application/json' -H "X-Request-Id: e2e-$TS-revoked-stream" \
  -d "{\"model\":\"$FAST_MODEL\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" "$GW/v1/chat/completions")
jq --arg code "$code" --arg rid "e2e-$TS-revoked-stream" '.polls += [{requestId: $rid, phase: "stream", status: ($code | tonumber)}]
  | .revokedStreamStatus = ($code | tonumber)' "$REC/revoke.json" > "$WORK/revoke.json" && mv "$WORK/revoke.json" "$REC/revoke.json"
log "stream with the revoked key: $code"
[ "$code" = 401 ] || die "a stream with the revoked key answered $code"
done_step

step propagation
python3 -I hack/control-api-kind/propagation.py --api "$API" --gateway "$GW" --tenant "$PROBE_TENANT" --user "$ADMIN" \
  --password "$(cat "$WORK/admin-pw")" --rounds "$PROPAGATION_ROUNDS" > "$REC/propagation.jsonl" 2>>"$LOG"
prop_rc=$?
tail -1 "$REC/propagation.jsonl" | tee -a "$LOG"
[ "$prop_rc" = 0 ] || die "propagation exited $prop_rc"
done_step

step engine-kill
api POST "/api/v1/tenants/$TENANT/keys" '{"scopes":["inference"]}' > "$WORK/issue2.json" || die "issue second key"
jq -r .secret "$WORK/issue2.json" > "$WORK/key2"
jq 'del(.secret, .key.keyPrefix)' "$WORK/issue2.json" > "$REC/key2-issued.json"
python3 -I hack/e2e-kind/client.py accept --gateway "$GW" --key-file "$WORK/key2" --model no-such-model \
  --prefix "e2e-$TS-accept-kill" --out "$REC/accept-kill.json" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "the gateway never accepted the second key"
k -n "$TENANT_NS" get pods -l app.kubernetes.io/instance=e2e-slow -o json | jq '[.items[].metadata.name]' > "$WORK/pods-before.json" || die "pods before"
# The stub drain and engine-less preStop would let this stream finish, but this scenario needs an engine to die mid-stream.
python3 -I hack/e2e-kind/client.py kill --gateway "$GW" --key-file "$WORK/key2" --model "$SLOW_MODEL" \
  --request-id "e2e-$TS-kill" --after-events "$KILL_AFTER_EVENTS" \
  --kill-cmd "kubectl --context $KCTX -n $TENANT_NS delete pod -l app.kubernetes.io/instance=e2e-slow --wait=false --grace-period=0 --force" \
  --out "$REC/kill.json" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "kill"
done_step

step recovery
for _ in $(seq 1 60); do
  n=$(k -n "$TENANT_NS" get pods -l app.kubernetes.io/instance=e2e-slow -o json | jq --slurpfile b "$WORK/pods-before.json" \
    '[.items[] | select(.metadata.deletionTimestamp == null) | select((.metadata.name as $n | $b[0] | index($n)) == null)
      | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length')
  [ "$n" -ge 1 ] && break
  sleep 2
done
k -n "$TENANT_NS" get pods -l app.kubernetes.io/instance=e2e-slow -o json \
  | jq --slurpfile b "$WORK/pods-before.json" '{before: $b[0], after: [.items[] | select(.metadata.deletionTimestamp == null) | .metadata.name]}' \
  > "$REC/kill-pods.json" || die "pods after"
python3 -I hack/e2e-kind/client.py serve --gateway "$GW" --key-file "$WORK/key2" --model "$SLOW_MODEL" --count 1 \
  --concurrency 1 --prefix "e2e-$TS-recovery" --out "$REC/recovery.jsonl" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "recovery request"
done_step

step final-pull
sleep 3
api POST /api/v1/usage/sources/gateway/pull > "$REC/pull-final.json" || die "final pull"
FROM=$(date -u -d "@$(( RUN_START - 60 ))" +%Y-%m-%dT%H:%M:%SZ)
TO=$(date -u -d "@$(( $(date +%s) + 60 ))" +%Y-%m-%dT%H:%M:%SZ)
api GET "/api/v1/usage/reconciliation?source=gateway&from=$FROM&to=$TO" > "$REC/reconcile.json" || die "reconcile"
log "reconciliation: $(jq -c '{matched, gatewayLostRecords, conflicts}' "$REC/reconcile.json")"
done_step

step replay
psql_c "UPDATE ingest_cursors SET last_seq = 0 WHERE source = 'gateway'" >>"$LOG" 2>&1 || die "reset cursor"
api POST /api/v1/usage/sources/gateway/pull > "$REC/replay.json" || die "replay pull"
log "replay: $(jq -c . "$REC/replay.json")"
done_step

step collect
forward "$NS" svc/gateway-usage 8081 || die "usage port-forward"
USAGE=$FWD_URL
python3 -I hack/e2e-kind/client.py export --usage "$USAGE" --token-file "$WORK/usage-token" \
  --out "$REC/gateway-records.json" 2>>"$LOG" | tee -a "$LOG"
[ "${PIPESTATUS[0]}" = 0 ] || die "gateway export"
psql_c "SELECT coalesce(json_agg(t ORDER BY t.seq), '[]') FROM (SELECT entry_id, source, seq, request_id, tenant_id, model,
  status, outcome, cut_short, accuracy, input_tokens, output_tokens, content_events, cost_usd FROM usage_ledger) t" \
  > "$REC/pg-ledger.json" || die "Postgres ledger"
psql_c "SELECT coalesce(json_agg(t), '[]') FROM (SELECT left(key_hash, 8) AS key_hash_label, tenant_id, status FROM api_keys) t" > "$REC/pg-api-keys.json" || die "api_keys"
forward "$TENANT_NS" deploy/e2e-fast 8090 || die "stub port-forward"
STUB=$FWD_URL
curl -sS --fail --max-time 10 "$STUB/stats" > "$REC/stub-stats.json" || die "stub stats"
k -n "$CNS" exec deploy/postgres -- pg_dump -U control_api control_api > "$WORK/pg.dump" || die "pg_dump"
k -n "$NS" get secret gateway-api-keys -o json > "$WORK/secret-end.json" || die "Secret at the end"
# The key is searched as written and as base64, since a Secret stores its values base64-encoded.
python3 -I - "$WORK/key" "$WORK/secret.json" "$WORK/secret-end.json" "$WORK/pg.dump" > "$REC/plaintext-scan.json" <<'EOF' || die "plaintext scan"
import base64, json, sys
key = open(sys.argv[1]).read().strip().encode()
forms = [key, base64.b64encode(key)]
def scan(paths):
    data = b"".join(open(p, "rb").read() for p in paths)
    return {"bytes": len(data), "hits": sum(data.count(f) for f in forms)}
print(json.dumps({"secretDump": scan(sys.argv[2:4]), "postgresDump": scan(sys.argv[4:5])}))
EOF
k -n "$NS" logs deploy/gateway --tail=400 > "$REC/gateway.log" 2>&1
k -n "$CNS" logs deploy/control-api --tail=400 > "$REC/control-api.log" 2>&1
k get pods -A -o wide > "$REC/pods-end.txt" 2>&1
jq --arg label "${KEY_SHA:0:8}" '. + {mainKeyHashLabel: $label}' "$REC/run.partial.json" > "$REC/run.json" && rm "$REC/run.partial.json" || die "run.json"
done_step

step evidence-scan
# The record is about to be committed, so it is scanned with the repository's own gitleaks rules, and searched for the
# two keys and their full hashes, which this run alone knows.
bash hack/e2e-kind/scan-evidence.sh "$REC" > "$WORK/gitleaks.txt" 2>&1
gl_rc=$?
cat "$WORK/gitleaks.txt" >> "$LOG"
python3 -I - "$REC" "$gl_rc" "$WORK/key" "$WORK/key2" > "$WORK/evidence-scan.json" <<'PY' || die "evidence search"
import hashlib, json, os, sys
rec, rc = sys.argv[1], int(sys.argv[2])
needles = []
for path in sys.argv[3:]:
    key = open(path).read().strip()
    needles += [key.encode(), hashlib.sha256(key.encode()).hexdigest().encode()]
files = hits = 0
for root, _, names in os.walk(rec):
    for n in names:
        data = open(os.path.join(root, n), "rb").read()
        files += 1
        hits += sum(data.count(x) for x in needles)
print(json.dumps({"gitleaksExit": rc, "scannedFiles": files, "keyOrHashHits": hits}))
PY
mv "$WORK/evidence-scan.json" "$REC/evidence-scan.json"
log "evidence scan: $(cat "$REC/evidence-scan.json")"
[ "$gl_rc" = 0 ] || die "gitleaks reported the record"
done_step

finish
rc=$?
log "record: $REC (score exit $rc)"
exit "$rc"
