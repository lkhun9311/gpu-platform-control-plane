#!/usr/bin/env bash
#
# One model release and one rollback on kind, driven only through the control API's ModelReleaseService.
#
#   bash hack/model-release/grpc-rehearse-kind.sh      writes hack/model-release/grpc-runs/<UTC time>/
#
# It runs on the long-lived kind-platform cluster, named by context on every call, and creates no cluster.
# That cluster refuses every new Pod in a namespace labelled gpu-quota-enforced, because the vgpupod webhook it still
# registers has no server behind it; every namespace a GPUQuotaPolicy targets carries that label.
# So the release itself is made in a temporary namespace no policy targets, by the admin account, which is the one
# caller allowed outside a tenant namespace.
# The tenant-scoped rule is exercised against the cluster's real GPUQuotaPolicies without creating a Pod: a viewer of
# the tenant that owns the serving namespace streams a deployment there, and a tenant-admin of another tenant is
# refused there and in the temporary namespace.
#
# Kubectl is used to set up, to read the controller's status for comparison, and to clean up; every release, rollback
# and status the run reports comes from the gRPC API.
#
# What it checks, each written to result.json and each failing the script when false:
#   cross-tenant   tenant-a's admin is PERMISSION_DENIED on create in the release namespace and on stream in serving
#   tenant-read    premium's viewer streams serving/stub-llm and gets READY, equal to the controller's condition
#   release        create r2 answers a generation above the one before, and its stream ends READY at that generation
#   rollback       rollback answers r1 at a newer generation, and its stream ends READY there
#   matches        each stream's last message equals the controller's status and Available condition read after it
#   consistent     every streamed message's state is the one its phase maps to, at the condition's own generation
#   rendered       after each, the Deployment's Pod template carries that release's storage URI and the rollout is done
#   one-deep       a second rollback is FAILED_PRECONDITION
set -uo pipefail
# Listings are read through kube-list, so a failed kubectl is never read as an empty namespace.
# shellcheck source=hack/lib/kube-list.sh
. "$(dirname "$0")/../lib/kube-list.sh" || exit 2
cd "$(dirname "$0")/../.." || exit 1

KCTX=kind-platform
KIND_CLUSTER=platform
# The release namespace and the API's namespace are this run's own and are refused if they already exist.
RNS=grpc-release-rh
CNS=grpc-release-api
ROLE=grpc-release-rh-control-api
NAME=chat-rh
MODEL=grpc-release-rh
# The stub image and port the cluster's own stub-llm runs, already on every node.
STUB_IMAGE=benchharness:fr002b
STUB_PORT=8090
R1="stub://profile/r1?tokens=8&ttft-ms=5&itl-ms=2"
R2="stub://profile/r2?tokens=8&ttft-ms=5&itl-ms=2"
GRPC_PORT=${GRPC_PORT:-39091}
TAG=control-api:grpc-release-rh-$(git rev-parse --short=12 HEAD)
REC=hack/model-release/grpc-runs/$(date -u +%Y%m%dT%H%M%SZ)
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
TENANT_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
CREATED=""
PF=""
mkdir -p "$REC" || exit 1
LOG=$REC/log.txt
WORK=$(mktemp -d)

log()  { echo -e "$*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
run()  { echo "+ $*" | tee -a "$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
  [ -n "$PF" ] && kill "$PF" 2>/dev/null
  if [ -n "$CREATED" ]; then
    run k delete namespace "$RNS" "$CNS" --ignore-not-found --wait=false
    run k delete clusterrolebinding "$ROLE" --ignore-not-found
    run k delete clusterrole "$ROLE" --ignore-not-found
  fi
  rm -rf "$WORK"
}
die() {
  log "FAILED at: $*"
  if [ -n "$CREATED" ]; then
    { k -n "$CNS" logs deploy/control-api --tail=300; k -n "$RNS" get inferencedeployment,deploy,rs,pods; \
      k -n "$RNS" get events --sort-by=.lastTimestamp | tail -30; } > "$REC/failure-cluster.txt" 2>&1
  fi
  teardown
  exit 1
}
trap 'die "interrupted"' INT TERM

# cli USER PASSWORD ARGS...: one ModelReleaseService call; prints its JSON lines.
# Gradle turns every non-zero exit into 1, so a refusal is told from a broken client by the JSON it printed.
cli() {
  local user=$1 pw=$2
  shift 2
  (cd services/control-api && RELEASE_CLI_PASSWORD=$pw ./gradlew -q releaseCli --args="127.0.0.1:$GRPC_PORT $user $*") \
    2>>"$LOG"
}
# expect_refused CODE FILE: the call's one line is a refusal with CODE.
expect_refused() {
  [ "$(jq -r '.error // empty' "$2" 2>/dev/null)" = "$1" ] || die "expected $1, got: $(cat "$2")"
}
# infd NS NAME: the controller's view of the object.
infd() { k -n "$1" get inferencedeployment "$2" -o json; }
# matches STREAM NS NAME: the stream's last message equals the controller's status read after it ended.
matches() {
  infd "$2" "$3" > "$WORK/obj.json" || return 1
  python3 -I - "$1" "$WORK/obj.json" <<'EOF'
import json, sys
last = json.loads(open(sys.argv[1]).read().splitlines()[-1])
obj = json.load(open(sys.argv[2]))
st = obj["status"]
cond = next(c for c in st["conditions"] if c["type"] == "Available")
want = {
    "generation": str(obj["metadata"]["generation"]),
    "observedGeneration": str(st["observedGeneration"]),
    "phase": st["phase"],
    "readyReplicas": st.get("readyReplicas", 0),
    "available": {"type": "Available", "status": cond["status"], "reason": cond["reason"],
                  "message": cond["message"], "observedGeneration": str(cond.get("observedGeneration", 0))},
}
got = {k: last[k] for k in want}
if got != want:
    print("stream:", json.dumps(got, sort_keys=True))
    print("object:", json.dumps(want, sort_keys=True))
    sys.exit(1)
EOF
}
# consistent STREAM: every message's state follows from its own phase and generations, as the controller wrote them.
# The intermediate messages cannot be compared with a later kubectl read, so each is checked against itself.
consistent() {
  python3 -I - "$1" <<'PY'
import json, sys
phase_state = {"Ready": "ROLLOUT_STATE_READY", "Degraded": "ROLLOUT_STATE_FAILED",
               "Pending": "ROLLOUT_STATE_PENDING", "Progressing": "ROLLOUT_STATE_PROGRESSING"}
for n, line in enumerate(open(sys.argv[1]).read().splitlines(), 1):
    m = json.loads(line)
    target, observed = int(m["targetGeneration"]), int(m["observedGeneration"])
    want = "ROLLOUT_STATE_NOT_OBSERVED" if observed < target else phase_state.get(m["phase"], "ROLLOUT_STATE_NOT_OBSERVED")
    ok = m["state"] == want
    if observed >= target:
        cond = m.get("available") or {}
        ok = ok and int(cond.get("observedGeneration", -1)) == observed
        ok = ok and (cond.get("status") == "True") == (m["phase"] == "Ready")
    if not ok:
        print(f"message {n} is inconsistent: {line}")
        sys.exit(1)
PY
}
# states STREAM: the sequence of states streamed, as a JSON list.
states() { jq -s -c '[.[].state | sub("ROLLOUT_STATE_"; "")]' "$1"; }
# rendered NS NAME URI: the Deployment's Pod template runs URI and its rollout has finished.
rendered() {
  local dep
  dep=$(k -n "$1" get deploy "$2" -o json) || return 1
  printf '%s' "$dep" | jq -e --arg u "$3" '
    (.spec.template.spec.containers[0].args | index($u)) != null
    and .status.observedGeneration == .metadata.generation
    and .status.updatedReplicas == .spec.replicas and .status.readyReplicas == .spec.replicas
    and (.status.replicas // 0) == .spec.replicas' >/dev/null
}
RESULTS=()
record() { RESULTS+=("\"$1\": $2"); log "  $1: $2"; }

step "0. preflight"
for tool in docker kind kubectl jq python3 git; do command -v "$tool" >/dev/null || die "missing $tool"; done
[ -z "$(git status --porcelain -- services/control-api hack/model-release/grpc-rehearse-kind.sh)" ] \
  || die "uncommitted changes under services/control-api or this script; the rehearsed code must be a commit"
k get --raw /readyz >/dev/null 2>&1 || die "context $KCTX does not answer"
k get crd inferencedeployments.platform.lkhun9311.github.io >/dev/null || die "no InferenceDeployment CRD on $KCTX"
k -n gpu-platform-control-plane-system get deploy gpu-platform-control-plane-controller-manager \
  -o jsonpath='{.status.availableReplicas}' | grep -qx 1 || die "the operator is not available on $KCTX"
for ns in "$RNS" "$CNS"; do
  kl_empty k get namespace "$ns" --ignore-not-found -o name
  case $? in 0) ;; 1) die "namespace $ns already exists; it is not this run's to use or delete" ;; *) die "listing $ns" ;; esac
done
# The tenant rule the API applies is the gateway's: the oldest policy per tenant.
k get gpuquotapolicies -o json | jq -r '.items[] | "\(.spec.tenant) \(.spec.targetNamespace)"' | sort > "$WORK/policies"
if ss -ltn | awk '{print $4}' | grep -qE "[:.]$GRPC_PORT\$"; then die "port $GRPC_PORT is already in use; set GRPC_PORT"; fi
grep -qx 'premium serving' "$WORK/policies" || die "no premium policy targeting serving on $KCTX"
grep -qx 'tenant-a tenant-a' "$WORK/policies" || die "no tenant-a policy targeting tenant-a on $KCTX"
k -n serving get inferencedeployment stub-llm >/dev/null || die "serving/stub-llm, the tenant-read target, is absent"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "context=$KCTX"
  echo "operator=$(k -n gpu-platform-control-plane-system get deploy gpu-platform-control-plane-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}')"
  echo "release_namespace=$RNS"
  echo "r1=$R1"
  echo "r2=$R2"
} > "$REC/settings.txt"
cat "$REC/settings.txt" | tee -a "$LOG"

step "1. build and load the control API image"
# Build output stays out of the record, because Gradle prints absolute paths of the machine that ran it.
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >"$WORK/build.log" 2>&1 || die "bootJar"
docker build -t "$TAG" services/control-api >"$WORK/docker.log" 2>&1 || die "docker build"
log "built $TAG"
# Postgres is pulled by the nodes: kind load of the local multi-platform postgres:16-alpine fails on a platform whose
# content was never downloaded ("content digest ... not found").
run kind load docker-image --name "$KIND_CLUSTER" "$TAG" || die "kind load"

step "2. deploy the control API with its RBAC"
CREATED=1
cat > "$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: root, password: "{noop}$ADMIN_PW", role: ADMIN}
    - {name: a-admin, password: "{noop}$TENANT_PW", role: TENANT_ADMIN, tenant: tenant-a}
    - {name: p-viewer, password: "{noop}$TENANT_PW", role: VIEWER, tenant: premium}
  grpc:
    rollout-poll-interval: 200ms
EOF
k apply -f - >>"$LOG" 2>&1 <<EOF || die "apply namespaces and RBAC"
apiVersion: v1
kind: Namespace
metadata: {name: $CNS}
---
apiVersion: v1
kind: Namespace
metadata: {name: $RNS}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: control-api, namespace: $CNS}
---
# What the release RPCs need and nothing more: read and write InferenceDeployments, and list the policies that say
# which namespace a tenant owns.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: $ROLE}
rules:
  - apiGroups: [platform.lkhun9311.github.io]
    resources: [inferencedeployments]
    verbs: [get, update]
  - apiGroups: [platform.lkhun9311.github.io]
    resources: [gpuquotapolicies]
    verbs: [list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: $ROLE}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: $ROLE}
subjects:
  - {kind: ServiceAccount, name: control-api, namespace: $CNS}
EOF
# The secrets are created without echoing the command, so no password reaches the record.
head -c 12 /dev/urandom | base64 | tr -d '/+=\n' > "$WORK/db-password"
k -n "$CNS" create secret generic control-api-db --from-file=password="$WORK/db-password" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 \
  || die "config secret"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "apply control API"
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres, namespace: $CNS}
spec:
  replicas: 1
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      containers:
        - name: postgres
          image: postgres:16-alpine
          imagePullPolicy: IfNotPresent
          env:
            - {name: POSTGRES_DB, value: control_api}
            - {name: POSTGRES_USER, value: control_api}
            - name: POSTGRES_PASSWORD
              valueFrom: {secretKeyRef: {name: control-api-db, key: password}}
          readinessProbe:
            exec: {command: [pg_isready, -U, control_api, -d, control_api]}
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata: {name: postgres, namespace: $CNS}
spec:
  selector: {app: postgres}
  ports: [{port: 5432, targetPort: 5432}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: control-api, namespace: $CNS}
spec:
  replicas: 1
  selector: {matchLabels: {app: control-api}}
  template:
    metadata: {labels: {app: control-api}}
    spec:
      serviceAccountName: control-api
      containers:
        - name: control-api
          image: $TAG
          imagePullPolicy: Never
          env:
            - {name: CONTROL_API_DB_URL, value: "jdbc:postgresql://postgres:5432/control_api"}
            - {name: CONTROL_API_DB_USER, value: control_api}
            - name: CONTROL_API_DB_PASSWORD
              valueFrom: {secretKeyRef: {name: control-api-db, key: password}}
            - {name: CONTROL_API_KEY_SNAPSHOT_ENABLED, value: "false"}
            - {name: SPRING_CONFIG_ADDITIONAL_LOCATION, value: "file:/etc/control-api/"}
          ports:
            - {name: http, containerPort: 8080}
            - {name: grpc, containerPort: 9090}
          readinessProbe:
            httpGet: {path: /actuator/health/readiness, port: http}
            periodSeconds: 2
          volumeMounts:
            - {name: config, mountPath: /etc/control-api, readOnly: true}
      volumes:
        - name: config
          secret: {secretName: control-api-config}
---
apiVersion: v1
kind: Service
metadata: {name: control-api, namespace: $CNS}
spec:
  selector: {app: control-api}
  ports: [{name: grpc, port: 9090, targetPort: grpc}]
EOF
run k -n "$CNS" rollout status deploy/postgres --timeout=180s || die "postgres not ready"
run k -n "$CNS" rollout status deploy/control-api --timeout=300s || die "control API not ready"

step "3. the deployment to release, serving r1 (set up with kubectl, not through the API)"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "apply the InferenceDeployment"
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $NAME, namespace: $RNS}
spec:
  model: {name: $MODEL, storageUri: "$R1"}
  image: $STUB_IMAGE
  port: $STUB_PORT
  gpuCount: 0
  replicas: 1
EOF
ready_at_gen=""
for _ in $(seq 1 90); do
  obj=$(infd "$RNS" "$NAME" 2>/dev/null) || { sleep 2; continue; }
  if printf '%s' "$obj" | jq -e '.status.phase == "Ready" and .status.observedGeneration == .metadata.generation' >/dev/null; then
    ready_at_gen=1
    break
  fi
  sleep 2
done
[ -n "$ready_at_gen" ] || die "$NAME never became Ready serving r1"
rendered "$RNS" "$NAME" "$R1" || die "the Deployment does not run r1"
G1=$(infd "$RNS" "$NAME" | jq -r .metadata.generation)
log "r1 Ready at generation $G1"

# kubectl is started directly, not through k, so $! is the kubectl process and teardown stops it.
# Started through the shell function, $! was a subshell, and the orphaned forwarder held the port into the next run.
kubectl --context "$KCTX" -n "$CNS" port-forward svc/control-api "$GRPC_PORT:9090" >>"$LOG" 2>&1 &
PF=$!
# The probe passes only on a status message: a refusal or an UNAVAILABLE line is valid JSON too, and once read as an
# answer from a stale forwarder.
probed=""
for _ in $(seq 1 30); do
  cli p-viewer "$TENANT_PW" stream serving stub-llm 0 > "$WORK/probe.jsonl"
  if jq -e -s 'length > 0 and all(.[]; has("state"))' "$WORK/probe.jsonl" >/dev/null 2>&1; then probed=1; break; fi
  sleep 2
done
[ -n "$probed" ] || die "the gRPC port does not answer through the port-forward: $(tail -1 "$WORK/probe.jsonl")"

step "4. cross-tenant: tenant-a's admin outside tenant-a"
cli a-admin "$TENANT_PW" create "$RNS" "$NAME" evil "stub://profile/evil" > "$REC/cross-tenant-create.json"
expect_refused PERMISSION_DENIED "$REC/cross-tenant-create.json"
cli a-admin "$TENANT_PW" stream serving stub-llm 0 > "$REC/cross-tenant-stream.json"
expect_refused PERMISSION_DENIED "$REC/cross-tenant-stream.json"
[ "$(infd "$RNS" "$NAME" | jq -r .metadata.generation)" = "$G1" ] || die "a refused create changed the object"
record cross_tenant_refused true

step "5. tenant-read: premium's viewer in serving"
cli p-viewer "$TENANT_PW" stream serving stub-llm 0 > "$REC/tenant-read-stream.jsonl"
[ "$(tail -1 "$REC/tenant-read-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] || die "tenant read did not end READY"
matches "$REC/tenant-read-stream.jsonl" serving stub-llm || die "tenant read disagrees with the controller"
consistent "$REC/tenant-read-stream.jsonl" || die "tenant read has an inconsistent message"
record tenant_read_matches_controller true

step "6. release r2 through the API and follow it"
# One process writes and then follows, so the stream starts within milliseconds of the write.
cli root "$ADMIN_PW" create-follow "$RNS" "$NAME" r2 "$R2" > "$WORK/release.out"
head -1 "$WORK/release.out" > "$REC/release.json"
tail -n +2 "$WORK/release.out" > "$REC/release-stream.jsonl"
jq -e '.error' "$REC/release.json" >/dev/null 2>&1 && die "release refused: $(cat "$REC/release.json")"
G2=$(jq -r .generation "$REC/release.json")
[ "$G2" -gt "$G1" ] || die "release generation $G2 is not above $G1"
[ "$(jq -r .current.releaseId "$REC/release.json")" = r2 ] || die "release did not answer r2"
[ "$(jq -r .previous.storageUri "$REC/release.json")" = "$R1" ] || die "release did not keep r1"
[ "$(tail -1 "$REC/release-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] \
  || die "release stream did not end READY: $(tail -1 "$REC/release-stream.jsonl")"
[ "$(tail -1 "$REC/release-stream.jsonl" | jq -r .observedGeneration)" = "$G2" ] || die "release stream ended off its generation"
matches "$REC/release-stream.jsonl" "$RNS" "$NAME" || die "release stream disagrees with the controller"
consistent "$REC/release-stream.jsonl" || die "release stream has an inconsistent message"
record release_states "$(states "$REC/release-stream.jsonl")"
rendered "$RNS" "$NAME" "$R2" || die "the Deployment does not run r2"
infd "$RNS" "$NAME" | jq '{generation: .metadata.generation, status: .status}' > "$REC/after-release-object.json"
record release_ready_at_generation "$G2"

step "7. roll back through the API and follow it"
cli root "$ADMIN_PW" rollback-follow "$RNS" "$NAME" > "$WORK/rollback.out"
head -1 "$WORK/rollback.out" > "$REC/rollback.json"
tail -n +2 "$WORK/rollback.out" > "$REC/rollback-stream.jsonl"
jq -e '.error' "$REC/rollback.json" >/dev/null 2>&1 && die "rollback refused: $(cat "$REC/rollback.json")"
G3=$(jq -r .generation "$REC/rollback.json")
[ "$G3" -gt "$G2" ] || die "rollback generation $G3 is not above $G2"
[ "$(jq -r .current.storageUri "$REC/rollback.json")" = "$R1" ] || die "rollback did not return to r1"
[ "$(tail -1 "$REC/rollback-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] \
  || die "rollback stream did not end READY: $(tail -1 "$REC/rollback-stream.jsonl")"
matches "$REC/rollback-stream.jsonl" "$RNS" "$NAME" || die "rollback stream disagrees with the controller"
consistent "$REC/rollback-stream.jsonl" || die "rollback stream has an inconsistent message"
record rollback_states "$(states "$REC/rollback-stream.jsonl")"
rendered "$RNS" "$NAME" "$R1" || die "the Deployment does not run r1 after the rollback"
infd "$RNS" "$NAME" | jq '{generation: .metadata.generation, status: .status}' > "$REC/after-rollback-object.json"
record rollback_ready_at_generation "$G3"

step "8. the history is one deep"
cli root "$ADMIN_PW" rollback "$RNS" "$NAME" > "$REC/second-rollback.json"
expect_refused FAILED_PRECONDITION "$REC/second-rollback.json"
record second_rollback_refused true

step "9. verdict and cleanup"
{ printf '{\n  "commit": "%s",\n' "$(git rev-parse HEAD)"; (IFS=,; printf '  %s\n' "${RESULTS[*]}" | sed 's/,"/,\n  "/g'); echo '}'; } \
  > "$REC/result.json"
jq . "$REC/result.json" >/dev/null || die "result.json is not JSON"
cat "$REC/result.json" | tee -a "$LOG"
teardown
log "PASS: $REC"
