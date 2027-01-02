#!/usr/bin/env bash
#
# Node maintenance on a kind cluster with three workers (docs/superpowers/specs/2027-01-02-node-maintenance-design.md).
#
#   bash hack/node-maintenance-kind.sh       writes hack/node-maintenance-kind/runs/<UTC time>/
#
# The GPUs are numbers written into the nodes' status, so nothing here says anything about a real GPU.
# The control API and its database run on the control plane node, so no maintenance here takes them out.
#
# Each line of checks.tsv is one check, and the script fails when one of them does not hold.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$(dirname "$0")/lib/grpc-tls.sh" || exit 2
# shellcheck source=hack/lib/build-stages.sh
. "$(dirname "$0")/lib/build-stages.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

CLUSTER=node-maintenance
CPUSET=${CPUSET:-16-31}
KCTX=kind-$CLUSTER
CNS=control-api
TAG=node-maintenance-kind
API_PORT=30581
API=http://127.0.0.1:$API_PORT
REC=hack/node-maintenance-kind/runs/$(date -u +%Y%m%dT%H%M%SZ)
ADMIN=root
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
TAINT=platform.lkhun9311.github.io/maintenance
FAULT=platform.lkhun9311.github.io/gpu-fault
W1=$CLUSTER-worker W2=$CLUSTER-worker2 W3=$CLUSTER-worker3
SETTLE=60
SLEEPER=sleeper:$TAG
CREATED=""
FAILED=0
mkdir -p "$REC" || exit 1
LOG=$REC/log.txt
WORK=$(mktemp -d)

log()  { echo -e "$*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
k()    { kubectl --context "$KCTX" "$@"; }
teardown() {
  rm -rf "$WORK"
  if [ -n "$CREATED" ]; then ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; fi
}
die() {
  log "FAILED at: $*"
  if [ -n "$CREATED" ] && [ -f "$KO_MARK" ]; then
    { k -n "$CNS" logs deploy/control-api --tail=300; k get nodes,pods -A -o wide; api GET /node-maintenances; } >"$REC/failure.txt" 2>&1
  fi
  teardown
  exit 1
}
# api METHOD PATH [BODY [KEY]]: prints the body, and fails on a status of 400 or more.
api() {
  curl -sS --fail-with-body --max-time 20 -u "$ADMIN:$ADMIN_PW" -X "$1" -H 'Content-Type: application/json' \
    ${4:+-H "Idempotency-Key: $4"} ${3:+-d "$3"} "$API/api/v1$2"
}
code() {
  curl -sS -o /dev/null -w '%{http_code}' --max-time 20 -u "$ADMIN:$ADMIN_PW" -X "$1" -H 'Content-Type: application/json' \
    ${4:+-H "Idempotency-Key: $4"} ${3:+-d "$3"} "$API/api/v1$2"
}
# check NAME COMMAND...: one line of checks.tsv.
check() {
  local name=$1; shift
  if "$@"; then printf 'PASS\t%s\n' "$name" | tee -a "$REC/checks.tsv"
  else printf 'FAIL\t%s\n' "$name" | tee -a "$REC/checks.tsv"; FAILED=1; fi
}
phase()   { api GET "/node-maintenances/$1" 2>/dev/null | jq -r .maintenance.phase; }
blocked() { api GET "/node-maintenances/$1" 2>/dev/null | jq -r .maintenance.blockedBy; }
taint()   { k get node "$1" -o json | jq -r --arg t "$TAINT" '[.spec.taints[]? | select(.key == $t) | .value] | first // ""'; }
is()      { [ "$1" = "$2" ] || { log "  got '$1', wanted '$2'"; false; }; }
has()     { [[ "$1" == *"$2"* ]] || { log "  got '$1', wanted '$2' in it"; false; }; }
# until_is SECONDS WANTED COMMAND...: waits until the command prints it; the last answer is logged when it does not.
until_is() {
  local end=$((SECONDS + $1)) want=$2 got; shift 2
  while got=$("$@" 2>/dev/null); [[ "$got" != *"$want"* ]]; do
    [ "$SECONDS" -lt "$end" ] || { log "  '$*' is '$got' and not '$want'"; return 1; }
    sleep 1
  done
}
want() { api POST /node-maintenances "{\"node\":\"$1\",\"reason\":\"$2\"}" "$3" | jq -r .id; }
gpus() {
  k patch node "$1" --subresource=status --type=merge \
    -p "{\"status\":{\"capacity\":{\"nvidia.com/gpu\":\"$2\"},\"allocatable\":{\"nvidia.com/gpu\":\"$2\"}}}" >>"$LOG" 2>&1
}
# on NODE: the names of the Pods of the test's Deployment there that are not being deleted.
on() { k -n work get pods -l app=web --field-selector "spec.nodeName=$1" -o json | jq -r '.items[] | select(.metadata.deletionTimestamp == null) | .metadata.name'; }
as_api() { k --as=system:serviceaccount:control-api:control-api "$@" 2>&1; }

step "0. preflight"
for tool in docker kind kubectl jq curl python3 openssl; do command -v "$tool" >/dev/null || die "missing $tool"; done
[ -z "$(git status --porcelain -- config services hack/node-maintenance-kind.sh)" ] || die "uncommitted changes; the rehearsed code must be a commit"
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then die "a kind cluster named $CLUSTER already exists"; fi
{ echo "commit=$(git rev-parse HEAD)"; echo "settle=${SETTLE}s interval=2s max-nodes-out=1"; } | tee "$REC/settings.txt" | tee -a "$LOG"

step "1. the image"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "bootJar"
# The legacy builder leaves every stage behind as an untagged image, so the ones of earlier days go first.
drop_old_build_stages >>"$LOG" 2>&1
DOCKER_BUILDKIT=0 docker build --cpuset-cpus "$CPUSET" --build-arg TARGETARCH=amd64 -t "control-api:$TAG" services/control-api >>"$LOG" 2>&1 || die "image"
# Built again as a local image of one platform, because kind imports every platform an image names and a pull leaves only one.
DOCKER_BUILDKIT=0 docker build -t "$SLEEPER" - >>"$LOG" 2>&1 <<<$'FROM busybox:1.37.0\nLABEL rehearsal=node-maintenance' || die "sleeper image"

step "2. the cluster"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: $CLUSTER
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $API_PORT, hostPort: $API_PORT, listenAddress: "127.0.0.1", protocol: TCP}
  - role: worker
  - role: worker
  - role: worker
EOF
CREATED=1
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --config "$WORK/kind.yaml" >>"$LOG" 2>&1 || die "kind create"
for n in $(kind get nodes --name "$CLUSTER"); do docker update --cpuset-cpus "$CPUSET" "$n" >>"$LOG" 2>&1 || die "confine $n"; done
for i in "control-api:$TAG" "$SLEEPER"; do kind load docker-image "$i" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $i"; done
for n in "$W1" "$W2" "$W3"; do gpus "$n" 4 || die "GPUs of $n"; done

step "3. what runs on the workers"
k create namespace work >>"$LOG" 2>&1
k apply -f - >>"$LOG" 2>&1 <<EOF || die "workload"
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: work}
spec:
  replicas: 6
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      terminationGracePeriodSeconds: 1
      topologySpreadConstraints:
        - {maxSkew: 1, topologyKey: kubernetes.io/hostname, whenUnsatisfiable: ScheduleAnyway, labelSelector: {matchLabels: {app: web}}}
      containers: [{name: c, image: "$SLEEPER", imagePullPolicy: Never, command: [sleep, "86400"]}]
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata: {name: web, namespace: work}
spec: {maxUnavailable: 1, selector: {matchLabels: {app: web}}}
---
apiVersion: v1
kind: Pod
metadata: {name: bare, namespace: work}
spec:
  nodeName: $W1
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "$SLEEPER", imagePullPolicy: Never, command: [sleep, "86400"]}]
EOF
k -n work rollout status deploy/web --timeout=180s >>"$LOG" 2>&1 || die "web"
k -n work wait --for=condition=Ready pod/bare --timeout=60s >>"$LOG" 2>&1 || die "bare"

step "4. the policy, then the rights, then the control API"
k create namespace "$CNS" >>"$LOG" 2>&1
k apply -k config/node-maintenance/policy >>"$LOG" 2>&1 || die "policy"
k apply -k config/node-maintenance/rights >>"$LOG" 2>&1 || die "rights"
# The control API does not run yet, so nothing uses the right before this loop has seen the policy refuse.
in_force() { as_api label node "$W3" "try=$RANDOM" --overwrite; }
until_is 60 "nothing of a node but its taints" in_force || die "the policy is not in force"
k label node "$W3" try- >>"$LOG" 2>&1
k -n "$CNS" create secret generic control-api-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic usage-token --from-literal=token=unused >>"$LOG" 2>&1 || die "usage token"
{ grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "control-api.$CNS.svc"; } >>"$LOG" 2>&1 || die "gRPC certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 || die "gRPC TLS secret"
cat >"$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: $ADMIN, password: "{noop}$ADMIN_PW", role: ADMIN}
  node-maintenance: {enabled: true, interval: 2s, settle: ${SETTLE}s}
EOF
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 || die "config"
# The key writer's Role is for a gateway's namespace, which this cluster does not have, so the Secret is not written either.
k create namespace no-gateway >>"$LOG" 2>&1
mkdir "$WORK/deploy"
sed -e "s/GATEWAY_NS/no-gateway/g" -e "s/control-api:TAG/control-api:$TAG/" \
  -e '/CONTROL_API_KEY_SNAPSHOT_ENABLED/s/"true"/"false"/' services/control-api/deploy/kind.yaml >"$WORK/deploy/deploy.yaml" || die "manifests"
# Placed before the first Pod exists, because the database's volume stays on the node where that one started.
cat >"$WORK/deploy/kustomization.yaml" <<EOF
resources: [deploy.yaml]
patches:
  - target: {kind: Deployment}
    patch: |
      - {op: add, path: /spec/template/spec/nodeSelector, value: {node-role.kubernetes.io/control-plane: ""}}
      - {op: add, path: /spec/template/spec/tolerations, value: [{key: node-role.kubernetes.io/control-plane, operator: Exists}]}
EOF
k apply -k "$WORK/deploy" >>"$LOG" 2>&1 || die "control API"
for d in postgres control-api; do k -n "$CNS" rollout status "deploy/$d" --timeout=300s >>"$LOG" 2>&1 || die "$d rollout"; done
until_is 60 '"UP"' curl -s "$API/readyz" || die "not ready"

step "5. two requests, one node at a time"
A=$(want "$W1" "driver update" key-a) || die "request $W1"
B=$(want "$W2" "driver update" key-b) || die "request $W2"
check "R1 the same key answers with the same maintenance" is "$(want "$W1" "driver update" key-a)" "$A"
check "R2 the same key with another reason is refused" is "$(code POST /node-maintenances "{\"node\":\"$W1\",\"reason\":\"x\"}" key-a)" 409
check "R3 a second request for the node is refused" is "$(code POST /node-maintenances "{\"node\":\"$W1\",\"reason\":\"x\"}" key-c)" 409
check "R8 the Pod without a controller blocks the drain by name" until_is 90 "work/bare has no controller" blocked "$A"
check "R5 the node has the maintenance's taint" is "$(taint "$W1")" "$A"
check "R4 the second node waits" is "$(phase "$B")/$(taint "$W2")" "REQUESTED/"
check "R7 the DaemonSet's Pod is still there" has "$(k -n kube-system get pods --field-selector "spec.nodeName=$W1" -o name)" kindnet
check "R6 the Deployment's Pods left" until_is 60 "none" bash -c "[ -z \"\$(kubectl --context $KCTX -n work get pods -l app=web --field-selector spec.nodeName=$W1 -o name)\" ] && echo none"

step "6. the service is killed in the drain"
k -n "$CNS" delete pod -l app=control-api --force --grace-period=0 >>"$LOG" 2>&1 || die "kill"
k -n work delete pod bare >>"$LOG" 2>&1 || die "remove bare"
k -n "$CNS" rollout status deploy/control-api --timeout=180s >>"$LOG" 2>&1 || die "restart"
check "R13 the drain goes on after the restart" until_is 60 IN_MAINTENANCE phase "$A"
k taint node "$W1" "$TAINT-" >>"$LOG" 2>&1
check "R10 the taint comes back" until_is 20 "$A" taint "$W1"
k -n work scale deploy/web --replicas=9 >>"$LOG" 2>&1
k -n work rollout status deploy/web --timeout=120s >>"$LOG" 2>&1 || die "scale web"
check "no new Pod lands on the node" is "$(on "$W1")" ""
check "a cancel is refused now" is "$(code POST "/node-maintenances/$A/cancel")" 409

step "7. the kubelet is down when the work is called done"
docker exec "$W1" systemctl stop kubelet >>"$LOG" 2>&1 || die "stop the kubelet"
DOWN=$SECONDS
api POST "/node-maintenances/$A/complete" >>"$LOG" || die "complete"
READY_AT_FIRST=$(k get node "$W1" -o json | jq -r '.status.conditions[] | select(.type == "Ready") | .status')
check "the dead node still reads as Ready at first" is "$READY_AT_FIRST" True
check "R11 it is found out within the settle time" until_is "$SETTLE" "not Ready" blocked "$A"
echo "not_ready_after_seconds=$((SECONDS - DOWN))" | tee -a "$REC/settings.txt" | tee -a "$LOG"
check "R11 the node is still out" is "$(phase "$A")/$(taint "$W1")" "VERIFYING/$A"
docker exec "$W1" systemctl start kubelet >>"$LOG" 2>&1 || die "start the kubelet"
k wait --for=condition=Ready "node/$W1" --timeout=120s >>"$LOG" 2>&1 || die "the kubelet does not come back"
gpus "$W1" 3
check "R11 a missing GPU is named" until_is 20 "3 of 4 GPUs" blocked "$A"
gpus "$W1" 4
k taint node "$W1" "$FAULT=true:NoSchedule" >>"$LOG" 2>&1
check "R11 the operator's fault taint is named" until_is 20 "$FAULT" blocked "$A"
k taint node "$W1" "$FAULT-" >>"$LOG" 2>&1
CLEAN=$SECONDS
check "R11 the node comes back" until_is $((SETTLE + 30)) RETURNED phase "$A"
TOOK=$((SECONDS - CLEAN))
echo "returned_after_seconds=$TOOK" | tee -a "$REC/settings.txt" | tee -a "$LOG"
check "R11 not before the settle time" test "$TOOK" -ge $((SETTLE - 2))
check "the taint is off" is "$(taint "$W1")" ""
check "R14 each step is recorded once" is "$(api GET "/node-maintenances/$A" | jq -r '[.steps[].phase] | join(" ")')" \
  "REQUESTED BLOCKING DRAINING IN_MAINTENANCE VERIFYING RETURNING RETURNED"

step "8. two replicas, a budget that holds, and a cancel"
k -n "$CNS" scale deploy/control-api --replicas=2 >>"$LOG" 2>&1
k -n "$CNS" rollout status deploy/control-api --timeout=180s >>"$LOG" 2>&1 || die "second replica"
C=$(want "$W3" "memory" key-d) || die "request $W3"
check "R4 the second node is next" until_is 60 IN_MAINTENANCE phase "$B"
api POST "/node-maintenances/$B/complete" >>"$LOG" || die "complete $B"
k -n work patch pdb web --type=merge -p '{"spec":{"maxUnavailable":0}}' >>"$LOG" 2>&1 || die "budget"
check "the second node comes back" until_is $((SETTLE + 30)) RETURNED phase "$B"
check "R14 two replicas record each step once" is "$(api GET "/node-maintenances/$B" | jq -r '[.steps[].phase] | join(" ")')" \
  "REQUESTED BLOCKING DRAINING IN_MAINTENANCE VERIFYING RETURNING RETURNED"
check "R9 the budget is named" until_is 60 "held by a disruption budget" blocked "$C"
check "R9 the held Pods still run" test -n "$(on "$W3")"
api POST "/node-maintenances/$C/cancel" >>"$LOG" || die "cancel"
check "the cancel ends it" until_is 20 CANCELLED phase "$C"
check "the cancelled node has no taint" is "$(taint "$W3")" ""
k -n work patch pdb web --type=merge -p '{"spec":{"maxUnavailable":1}}' >>"$LOG" 2>&1

step "9. a node that is made again"
D=$(want "$W3" "board" key-e) || die "request $W3 again"
until_is 90 IN_MAINTENANCE phase "$D" || die "$W3 is not in maintenance"
k delete node "$W3" >>"$LOG" 2>&1 || die "delete $W3"
docker exec "$W3" systemctl restart kubelet >>"$LOG" 2>&1
check "R12 the maintenance is closed" until_is 60 ABANDONED phase "$D"
until_is 60 "$W3" k get node "$W3" -o name || die "$W3 does not register"
sleep 6
check "R12 the new node is not touched" is "$(taint "$W3")" ""

step "10. what the cluster refuses the service's account"
check "R18 no cordon" has "$(as_api patch node "$W2" --type=merge -p '{"spec":{"unschedulable":true}}')" "nothing of a node but its taints"
check "R18 no label" has "$(as_api label node "$W2" x=y)" "nothing of a node but its taints"
check "R18 no other taint" has "$(as_api taint node "$W2" example.com/x=y:NoSchedule)" "no taint of a node but the one"
check "R18 no delete of a node" has "$(as_api delete node "$W2")" "forbidden"
check "R6 no delete of a Pod" has "$(as_api -n work delete pod -l app=web)" "forbidden"
check "the node is as it was" is "$(k get node "$W2" -o json | jq -c '[.spec.unschedulable, .spec.taints, .metadata.labels.x]')" "[null,null,null]"

api GET /node-maintenances >"$REC/maintenances.json"
for m in "$A" "$B" "$C" "$D"; do api GET "/node-maintenances/$m"; echo; done >"$REC/steps.jsonl"
k -n "$CNS" logs -l app=control-api --tail=-1 --prefix 2>/dev/null | grep -E 'maintenance' >"$REC/service.log"
teardown
# The record is committed, and the build prints where this tree is.
sed -i "s#$HOME#<home>#g" "$LOG"
log "\n$(grep -c ^PASS "$REC/checks.tsv") passed, $(grep -c ^FAIL "$REC/checks.tsv") failed; $REC"
exit "$FAILED"
