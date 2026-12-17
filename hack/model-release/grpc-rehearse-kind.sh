#!/usr/bin/env bash
#
# One model release and one rollback on kind, driven only through the control API's ModelReleaseService.
#
#   bash hack/model-release/grpc-rehearse-kind.sh                   a cluster of its own; writes .../grpc-runs/<UTC>-tenant/
#   TARGET=platform bash hack/model-release/grpc-rehearse-kind.sh   kind-platform; writes hack/model-release/grpc-runs/<UTC>/
#
# The default is a cluster of the run's own, because the code under review then runs against its own controller, and
# the API's ClusterRoleBinding, which may update every InferenceDeployment, exists only on a cluster nothing else uses.
# TARGET=platform is an opt-in diagnostic against the shared cluster's long-lived operator.
#
# TARGET=platform runs on the long-lived kind-platform cluster, named by context on every call, and creates no cluster.
# That cluster refuses every new Pod in a namespace labelled gpu-quota-enforced, because the vgpupod webhook it still
# registers has no server behind it; every namespace a GPUQuotaPolicy targets carries that label.
# So there the release is made in a temporary namespace no policy targets, by the admin account, and the tenant rule is
# exercised against the cluster's real GPUQuotaPolicies without creating a Pod.
#
# TARGET=throwaway creates its own cluster with the operator, its webhooks and the stub engine built from this tree,
# checks that the webhooks answer, and then makes the release and the rollback as the tenant's own admin, in the
# namespace the tenant's GPUQuotaPolicy targets; the tenant's viewer and another tenant's admin are refused there.
# The cluster is deleted at the end, through hack/lib/kind-owned.sh, so only a cluster this run created is removed.
#
# Kubectl is used to set up, to read the controller's status for comparison, and to clean up; every release, rollback
# and status the run reports comes from the gRPC API.
#
# What it checks, each written to result.json and each failing the script when false:
#   refused        the writes the tenant rule forbids are PERMISSION_DENIED, and the object is not changed
#   tenant-read    a tenant's viewer streams a deployment in its namespace and gets READY, equal to the controller's status
#   release        create r2 answers a generation above the one before, and its stream ends READY at that generation
#   rollback       rollback answers r1 at a newer generation, and its stream ends READY there
#   matches        each stream's last message equals the controller's status and Available condition read after it
#   consistent     every streamed message's state is the one its phase maps to, at the condition's own generation
#   rendered       after each, the Deployment's Pod template carries that release's storage URI and the rollout is done
#   one-deep       a second rollback is FAILED_PRECONDITION
#   webhooks       (throwaway) the operator's webhook configuration is registered and admits a Pod in a guarded namespace
set -uo pipefail
# Listings are read through kube-list, so a failed kubectl is never read as an empty namespace.
# shellcheck source=hack/lib/kube-list.sh
. "$(dirname "$0")/../lib/kube-list.sh" || exit 2
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/../.." || exit 1
if [ -f go.mod ]; then export GOTOOLCHAIN="go$(awk '/^go [0-9]/{print $2}' go.mod)"; fi

TARGET=${TARGET:-throwaway}
# A suffix of this run, so every cluster-scoped object it creates has a name no other run uses.
RUN=$(date -u +%Y%m%d%H%M%S)-$RANDOM
# Every object own_create makes carries this label, so teardown finds one whose create returned no name.
RUN_LABEL=grpc-rehearse.lkhun9311.github.io/run
CNS=grpc-release-api-$RUN
ROLE=grpc-release-api-$RUN
NAME=chat-rh
MODEL=grpc-release-rh
STUB_PORT=8090
R1="stub://profile/r1?tokens=8&ttft-ms=5&itl-ms=2"
R2="stub://profile/r2?tokens=8&ttft-ms=5&itl-ms=2"
GRPC_PORT=${GRPC_PORT:-39091}
TAG=grpc-release-rh-$(git rev-parse --short=12 HEAD)
CERT_MANAGER_VERSION=v1.17.0
KUEUE_VERSION=v0.18.3
OPNS=gpu-platform-control-plane-system
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
TENANT_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
case $TARGET in
  platform)
    KCTX=kind-platform
    KCFG=""
    KIND_CLUSTER=platform
    STUB_IMAGE=benchharness:fr002b
    RNS=grpc-release-rh-$RUN
    REC=hack/model-release/grpc-runs/$(date -u +%Y%m%dT%H%M%SZ)
    ;;
  throwaway)
    KIND_CLUSTER=grpc-release
    KCTX=kind-$KIND_CLUSTER
    STUB_IMAGE=benchharness:$TAG
    RNS=relrh-serving
    REC=hack/model-release/grpc-runs/$(date -u +%Y%m%dT%H%M%SZ)-tenant
    ;;
  *) echo "TARGET is platform or throwaway, not $TARGET" >&2; exit 2 ;;
esac
OWN_CLUSTER=0
OWNED=()
# The kinds own_create is given, which teardown also deletes by the run's label.
CREATE_TRIED=0
OWNED_KINDS=namespaces,clusterroles.rbac.authorization.k8s.io,clusterrolebindings.rbac.authorization.k8s.io
# Every cleanup step that fails is counted, and a count above zero fails the run even after every check passed,
# because a role binding left behind on kind-platform outlives the run that granted it.
CLEANUP_FAILED=0
PF=""
mkdir -p "$REC" || exit 1
LOG=$REC/log.txt
WORK=$(mktemp -d)
[ "$TARGET" = throwaway ] && KCFG=$WORK/kubeconfig

# scrub keeps this machine's temporary paths out of the record, which kind and the kubeconfig flag would print.
scrub() { sed -e "s#$WORK#<work>#g" -e "s#$KO_MARK#<marker>#g"; }
log()  { echo -e "$*" | scrub | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
run()  { echo "+ $*" | scrub | tee -a "$LOG"; "$@" 2>&1 | scrub >>"$LOG"; return "${PIPESTATUS[0]}"; }
kc()   { kubectl ${KCFG:+--kubeconfig "$KCFG"} --context "$KCTX" "$@"; }
k()    { kc "$@"; }
# own_create FILE: creates the objects in FILE, never updates one, and remembers each one it created.
# Teardown deletes only what is remembered here, so an object of the same name made by someone else is neither
# changed nor removed: create refuses it, and it is never recorded.
# A signal that arrives while the create runs is held until its output is recorded.
# Bash runs the trap as soon as the create returns, which is before the names are read, so teardown would otherwise
# miss a ClusterRoleBinding that was just made.
# A kubectl killed after the apiserver committed a create prints no name at all, so every object must also carry the
# run's label, and a file with an object that does not is refused before anything is created.
own_create() {
  local out rc o
  if [ "$(grep -c '^kind:' "$1")" != "$(grep -c "$RUN_LABEL: \"$RUN\"" "$1")" ]; then
    log "own_create: an object in $1 does not carry $RUN_LABEL"
    return 1
  fi
  CREATE_TRIED=1
  HOLD=1
  out=$(kc create -f "$1" -o name 2>>"$LOG")
  rc=$?
  while read -r o; do
    [ -n "$o" ] && OWNED+=("$o")
  done <<<"$out"
  HOLD=0
  [ -z "$HELD" ] || die "interrupted ($HELD)"
  return $rc
}
HOLD=0
HELD=""
on_signal() {
  if [ "$HOLD" = 1 ]; then HELD=$1; else die "interrupted ($1)"; fi
}
teardown() {
  # kubectl was started directly, so $PF is the forwarder itself and not a subshell around it.
  [ -n "$PF" ] && kill "$PF" 2>/dev/null
  local i
  for ((i = ${#OWNED[@]} - 1; i >= 0; i--)); do
    if ! run kc delete "${OWNED[$i]}" --ignore-not-found --wait=false; then
      log "teardown: could not delete ${OWNED[$i]}"
      CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
    fi
  done
  # What was created but never named is found by the run's label; every kind own_create makes is listed here.
  if [ "$CREATE_TRIED" = 1 ] && ! run kc delete "$OWNED_KINDS" -l "$RUN_LABEL=$RUN" --ignore-not-found --wait=false; then
    log "teardown: could not delete what carries $RUN_LABEL=$RUN"
    CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
  fi
  if [ "$OWN_CLUSTER" = 1 ]; then
    if ! ko_delete "$KIND_CLUSTER" "$KO_MARK" "$KCFG" 2>&1 | scrub >>"$LOG"; then
      log "teardown: could not delete cluster $KIND_CLUSTER"
      CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
    fi
  fi
  rm -rf "$WORK"
}
die() {
  log "FAILED at: $*"
  { k -n "$CNS" logs deploy/control-api --tail=300; k -n "$RNS" get inferencedeployment,deploy,rs,pods; \
    k -n "$RNS" get events --sort-by=.lastTimestamp | tail -30; } > "$REC/failure-cluster.txt" 2>&1
  teardown
  [ "$CLEANUP_FAILED" = 0 ] || log "teardown: $CLEANUP_FAILED cleanup step(s) failed; remove what is left by hand"
  exit 1
}
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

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
    "uid": obj["metadata"]["uid"],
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
# ready_at_generation NS NAME: waits up to three minutes for Ready at the object's own generation.
ready_at_generation() {
  local obj
  for _ in $(seq 1 90); do
    obj=$(infd "$1" "$2" 2>/dev/null) || { sleep 2; continue; }
    printf '%s' "$obj" | jq -e '.status.phase == "Ready" and .status.observedGeneration == .metadata.generation' \
      >/dev/null && return 0
    sleep 2
  done
  return 1
}
# apply_retry FILE_OR_DASH: an apply retried for a minute, because a webhook answers a little after its Deployment is
# Available, and the first apply after it was refused with "connection refused".
apply_retry() {
  local i
  for i in $(seq 1 12); do
    k apply --server-side -f "$1" >>"$LOG" 2>&1 && return 0
    log "  apply $1 failed (attempt $i), retrying"
    sleep 5
  done
  return 1
}
RESULTS=()
record() { RESULTS+=("\"$1\": $2"); log "  $1: $2"; }

step "0. preflight ($TARGET)"
for tool in docker kind kubectl jq python3 git ss; do command -v "$tool" >/dev/null || die "missing $tool"; done
if [ "$TARGET" = throwaway ]; then
  # The Makefile's pinned kustomize, installed into bin/ when absent.
  [ -x bin/kustomize ] || make kustomize >>"$WORK/build.log" 2>&1 || die "make kustomize"
fi
KUSTOMIZE=$PWD/bin/kustomize
[ -z "$(git status --porcelain -- services/control-api hack/model-release/grpc-rehearse-kind.sh cmd internal api config)" ] \
  || die "uncommitted changes under services/control-api, cmd, internal, api, config or this script; the rehearsed code must be a commit"
if ss -ltn | awk '{print $4}' | grep -qE "[:.]$GRPC_PORT\$"; then die "port $GRPC_PORT is already in use; set GRPC_PORT"; fi
{
  echo "target=$TARGET"
  echo "commit=$(git rev-parse HEAD)"
  echo "go_and_config_diff_from_origin_dev=$(git diff --name-only origin/dev -- cmd internal api config | wc -l) files"
  echo "release_namespace=$RNS"
  echo "r1=$R1"
  echo "r2=$R2"
} > "$REC/settings.txt"

if [ "$TARGET" = platform ]; then
  k get --raw /readyz >/dev/null 2>&1 || die "context $KCTX does not answer"
  k get crd inferencedeployments.platform.lkhun9311.github.io >/dev/null || die "no InferenceDeployment CRD on $KCTX"
  k -n "$OPNS" get deploy gpu-platform-control-plane-controller-manager \
    -o jsonpath='{.status.availableReplicas}' | grep -qx 1 || die "the operator is not available on $KCTX"
  # The tenant rule the API applies is the gateway's: the oldest policy per tenant.
  k get gpuquotapolicies -o json | jq -r '.items[] | "\(.spec.tenant) \(.spec.targetNamespace)"' | sort > "$WORK/policies"
  grep -qx 'premium serving' "$WORK/policies" || die "no premium policy targeting serving on $KCTX"
  grep -qx 'tenant-a tenant-a' "$WORK/policies" || die "no tenant-a policy targeting tenant-a on $KCTX"
  k -n serving get inferencedeployment stub-llm >/dev/null || die "serving/stub-llm, the tenant-read target, is absent"
  echo "operator=$(k -n "$OPNS" get deploy gpu-platform-control-plane-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}')" \
    >> "$REC/settings.txt"
else
  # One rehearsal cluster at a time beside the long-lived ones: any other kind cluster means another run is active.
  clusters=$(kind get clusters 2>>"$LOG") || die "kind get clusters"
  others=$(printf '%s\n' "$clusters" | grep -vxE 'platform|train-session' | grep . || true)
  [ -z "$others" ] || die "another kind cluster exists ($others); wait for it to finish"
  echo "operator=controller:$TAG built from this commit" >> "$REC/settings.txt"
fi
cat "$REC/settings.txt" | tee -a "$LOG"

step "1. build the images"
# Build output stays out of the record, because Gradle prints absolute paths of the machine that ran it.
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >"$WORK/build.log" 2>&1 || die "bootJar"
docker build -t "control-api:$TAG" services/control-api >"$WORK/docker.log" 2>&1 || die "docker build control-api"
if [ "$TARGET" = throwaway ]; then
  make docker-build IMG="controller:$TAG" >>"$WORK/docker.log" 2>&1 || die "operator image"
  make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMAGE" >>"$WORK/docker.log" 2>&1 || die "stub image"
fi
log "built the images tagged $TAG"

if [ "$TARGET" = throwaway ]; then
  step "1b. the cluster, cert-manager, Kueue, the CRDs and the operator with its webhooks"
  # Set before the create, so a signal between the create and this line cannot leave the cluster unowned.
  # Teardown still deletes only a cluster whose ownership marker this run wrote.
  OWN_CLUSTER=1
  run ko_create "$KIND_CLUSTER" "$KO_MARK" --kubeconfig "$KCFG" || die "kind create"
  for img in "control-api:$TAG" "controller:$TAG" "$STUB_IMAGE"; do
    run kind load docker-image "$img" --name "$KIND_CLUSTER" || die "kind load $img"
  done
  run k apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" \
    || die "cert-manager"
  run k -n cert-manager wait --for=condition=Available deploy --all --timeout=300s || die "cert-manager Available"
  # The operator's controllers watch Kueue kinds and do not start their caches without these CRDs.
  run k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" \
    || die "kueue"
  run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
  "$KUSTOMIZE" build config/crd > "$WORK/crd.yaml" || die "build CRDs"
  apply_retry "$WORK/crd.yaml" || die "CRDs"
  k create namespace "$OPNS" >>"$LOG" 2>&1 || die "operator namespace"
  "$KUSTOMIZE" build config/operator-webhook > "$WORK/operator.yaml" || die "build operator"
  apply_retry "$WORK/operator.yaml" || die "operator"
  OPDEP=$(k -n "$OPNS" get deploy -o name | grep controller-manager | head -1)
  [ -n "$OPDEP" ] || die "no operator Deployment"
  # The kustomization pins a registry digest a kind node cannot pull, so the local build is set explicitly.
  run k -n "$OPNS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
  run k -n "$OPNS" rollout status "$OPDEP" --timeout=300s || die "operator rollout"

  step "1c. two tenants, each with its own namespace"
  cat > "$WORK/tenants.yaml" <<EOF
apiVersion: v1
kind: Namespace
metadata: {name: $RNS, labels: {platform.lkhun9311.github.io/tenant: relrh}}
---
apiVersion: v1
kind: Namespace
metadata: {name: other-serving, labels: {platform.lkhun9311.github.io/tenant: other}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: relrh-quota}
spec: {tenant: relrh, targetNamespace: $RNS, gpuClass: l40s, limits: {gpuCount: 4}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: other-quota}
spec: {tenant: other, targetNamespace: other-serving, gpuClass: l40s, limits: {gpuCount: 4}}
EOF
  apply_retry "$WORK/tenants.yaml" || die "tenants"
  # The policy controller labels each namespace it guards, which is what puts the Pod webhook in front of it.
  labelled=""
  for _ in $(seq 1 60); do
    [ "$(k get namespace "$RNS" -o jsonpath='{.metadata.labels.platform\.lkhun9311\.github\.io/gpu-quota-enforced}')" = true ] \
      && { labelled=1; break; }
    sleep 2
  done
  [ -n "$labelled" ] || die "$RNS was never labelled gpu-quota-enforced"
  k get validatingwebhookconfigurations -o json \
    | jq -r '.items[].webhooks[].name' > "$REC/webhooks.txt" || die "list webhooks"
  grep -qx 'vgpupod.kb.io' "$REC/webhooks.txt" || die "the Pod webhook is not registered"
  # A server-side dry run goes through admission, so it reaches the Pod webhook the namespace label selects.
  # On kind-platform this same call answers "connection refused"; here the webhook must answer and admit it.
  admitted=""
  for _ in $(seq 1 30); do
    if k -n "$RNS" run webhook-probe --image="$STUB_IMAGE" --restart=Never --dry-run=server -o name >>"$LOG" 2>&1; then
      admitted=1
      break
    fi
    sleep 4
  done
  [ -n "$admitted" ] || die "the Pod webhook did not admit a dry-run Pod in $RNS"
  record webhooks_answer true
fi

step "2. deploy the control API with its RBAC"
if [ "$TARGET" = platform ]; then
  USERS="    - {name: root, password: \"{noop}$ADMIN_PW\", role: ADMIN}
    - {name: a-admin, password: \"{noop}$TENANT_PW\", role: TENANT_ADMIN, tenant: tenant-a}
    - {name: p-viewer, password: \"{noop}$TENANT_PW\", role: VIEWER, tenant: premium}"
else
  USERS="    - {name: root, password: \"{noop}$ADMIN_PW\", role: ADMIN}
    - {name: t-admin, password: \"{noop}$TENANT_PW\", role: TENANT_ADMIN, tenant: relrh}
    - {name: t-viewer, password: \"{noop}$TENANT_PW\", role: VIEWER, tenant: relrh}
    - {name: o-admin, password: \"{noop}$TENANT_PW\", role: TENANT_ADMIN, tenant: other}"
fi
cat > "$WORK/application.yaml" <<EOF
control-api:
  users:
$USERS
  grpc:
    rollout-poll-interval: 200ms
EOF
cat > "$WORK/cluster-scoped.yaml" <<EOF
apiVersion: v1
kind: Namespace
metadata: {name: $CNS, labels: {$RUN_LABEL: "$RUN"}}
---
# What the release RPCs need and nothing more: read and write InferenceDeployments, list the policies that say which
# namespace a tenant is routed to, and read the namespace's tenant label that says who owns it.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: $ROLE, labels: {$RUN_LABEL: "$RUN"}}
rules:
  - apiGroups: [platform.lkhun9311.github.io]
    resources: [inferencedeployments]
    verbs: [get, update]
  - apiGroups: [platform.lkhun9311.github.io]
    resources: [gpuquotapolicies]
    verbs: [list]
  - apiGroups: [""]
    resources: [namespaces]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: $ROLE, labels: {$RUN_LABEL: "$RUN"}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: $ROLE}
subjects:
  - {kind: ServiceAccount, name: control-api, namespace: $CNS}
EOF
if [ "$TARGET" = platform ]; then
  printf -- '---\napiVersion: v1\nkind: Namespace\nmetadata: {name: %s, labels: {%s: "%s"}}\n' "$RNS" "$RUN_LABEL" "$RUN" \
    >> "$WORK/cluster-scoped.yaml"
fi
own_create "$WORK/cluster-scoped.yaml" || die "create the namespaces and RBAC; an object of the same name already exists"
k -n "$CNS" create serviceaccount control-api >>"$LOG" 2>&1 || die "service account"
# The secrets are created without echoing the command, so no password reaches the record.
head -c 12 /dev/urandom | base64 | tr -d '/+=\n' > "$WORK/db-password"
k -n "$CNS" create secret generic control-api-db --from-file=password="$WORK/db-password" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 \
  || die "config secret"
cat > "$WORK/control-api.yaml" <<EOF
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
          image: control-api:$TAG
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
if [ "$TARGET" = platform ]; then
  # Postgres is pulled by the nodes: kind load of the local multi-platform postgres:16-alpine fails on a platform
  # whose content was never downloaded ("content digest ... not found").
  run kind load docker-image --name "$KIND_CLUSTER" "control-api:$TAG" || die "kind load"
fi
k apply -f "$WORK/control-api.yaml" >>"$LOG" 2>&1 || die "apply control API"
run k -n "$CNS" rollout status deploy/postgres --timeout=300s || die "postgres not ready"
run k -n "$CNS" rollout status deploy/control-api --timeout=300s || die "control API not ready"

step "3. the deployment to release, serving r1 (set up with kubectl, not through the API)"
cat > "$WORK/infd.yaml" <<EOF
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
k apply -f "$WORK/infd.yaml" >>"$LOG" 2>&1 || die "apply the InferenceDeployment"
ready_at_generation "$RNS" "$NAME" || die "$NAME never became Ready serving r1"
rendered "$RNS" "$NAME" "$R1" || die "the Deployment does not run r1"
G1=$(infd "$RNS" "$NAME" | jq -r .metadata.generation)
log "r1 Ready at generation $G1"

# kubectl is started directly, not through k, so $! is the kubectl process and teardown stops it.
# Started through a shell function, $! was a subshell, and the orphaned forwarder held the port into the next run.
kubectl ${KCFG:+--kubeconfig "$KCFG"} --context "$KCTX" -n "$CNS" port-forward svc/control-api "$GRPC_PORT:9090" \
  >>"$LOG" 2>&1 &
PF=$!
if [ "$TARGET" = platform ]; then
  READER=p-viewer READ_NS=serving READ_NAME=stub-llm WRITER=root WRITER_PW=$ADMIN_PW
else
  READER=t-viewer READ_NS=$RNS READ_NAME=$NAME WRITER=t-admin WRITER_PW=$TENANT_PW
fi
# The probe passes only on a status message: a refusal or an UNAVAILABLE line is valid JSON too, and once read as an
# answer from a stale forwarder.
probed=""
for _ in $(seq 1 30); do
  cli "$READER" "$TENANT_PW" stream "$READ_NS" "$READ_NAME" 0 > "$WORK/probe.jsonl"
  if jq -e -s 'length > 0 and all(.[]; has("state"))' "$WORK/probe.jsonl" >/dev/null 2>&1; then probed=1; break; fi
  sleep 2
done
[ -n "$probed" ] || die "the gRPC port does not answer through the port-forward: $(tail -1 "$WORK/probe.jsonl")"

step "4. writes the tenant rule refuses"
if [ "$TARGET" = platform ]; then
  cli a-admin "$TENANT_PW" create "$RNS" "$NAME" evil "stub://profile/evil" > "$REC/refused-other-tenant-create.json"
  expect_refused PERMISSION_DENIED "$REC/refused-other-tenant-create.json"
  cli a-admin "$TENANT_PW" stream serving stub-llm 0 > "$REC/refused-other-tenant-stream.json"
  expect_refused PERMISSION_DENIED "$REC/refused-other-tenant-stream.json"
else
  cli t-viewer "$TENANT_PW" create "$RNS" "$NAME" evil "stub://profile/evil" > "$REC/refused-viewer-create.json"
  expect_refused PERMISSION_DENIED "$REC/refused-viewer-create.json"
  cli t-viewer "$TENANT_PW" rollback "$RNS" "$NAME" > "$REC/refused-viewer-rollback.json"
  expect_refused PERMISSION_DENIED "$REC/refused-viewer-rollback.json"
  cli o-admin "$TENANT_PW" create "$RNS" "$NAME" evil "stub://profile/evil" > "$REC/refused-other-tenant-create.json"
  expect_refused PERMISSION_DENIED "$REC/refused-other-tenant-create.json"
fi
[ "$(infd "$RNS" "$NAME" | jq -r .metadata.generation)" = "$G1" ] || die "a refused write changed the object"
record refused_writes_left_the_object_unchanged true

step "5. tenant-read: $READER in $READ_NS"
cli "$READER" "$TENANT_PW" stream "$READ_NS" "$READ_NAME" 0 > "$REC/tenant-read-stream.jsonl"
[ "$(tail -1 "$REC/tenant-read-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] || die "tenant read did not end READY"
matches "$REC/tenant-read-stream.jsonl" "$READ_NS" "$READ_NAME" || die "tenant read disagrees with the controller"
consistent "$REC/tenant-read-stream.jsonl" || die "tenant read has an inconsistent message"
record tenant_read_matches_controller true

step "6. release r2 through the API as $WRITER and follow it"
# One process writes and then follows, so the stream starts within milliseconds of the write.
cli "$WRITER" "$WRITER_PW" create-follow "$RNS" "$NAME" r2 "$R2" > "$WORK/release.out"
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
rendered "$RNS" "$NAME" "$R2" || die "the Deployment does not run r2"
infd "$RNS" "$NAME" | jq '{generation: .metadata.generation, status: .status}' > "$REC/after-release-object.json"
record release_states "$(states "$REC/release-stream.jsonl")"
record release_ready_at_generation "$G2"

step "7. roll back through the API as $WRITER and follow it"
# The rollback names the release it reverts, as a pipeline would, so a release made since by anyone is not reverted.
cli "$WRITER" "$WRITER_PW" rollback-follow "$RNS" "$NAME" "$(jq -r .uid "$REC/release.json")" "$G2" > "$WORK/rollback.out"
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
rendered "$RNS" "$NAME" "$R1" || die "the Deployment does not run r1 after the rollback"
infd "$RNS" "$NAME" | jq '{generation: .metadata.generation, status: .status}' > "$REC/after-rollback-object.json"
record rollback_states "$(states "$REC/rollback-stream.jsonl")"
record rollback_ready_at_generation "$G3"

step "8. the history is one deep"
cli "$WRITER" "$WRITER_PW" rollback "$RNS" "$NAME" > "$REC/second-rollback.json"
expect_refused FAILED_PRECONDITION "$REC/second-rollback.json"
record second_rollback_refused true

step "9. verdict and cleanup"
# jq assembles the verdict, so the file is JSON by construction and each value keeps its own type.
(IFS=,; printf '{"target": "%s", "commit": "%s", %s}' "$TARGET" "$(git rev-parse HEAD)" "${RESULTS[*]}") \
  | jq . > "$REC/result.json" || die "result.json is not JSON"
cat "$REC/result.json" | tee -a "$LOG"
teardown
if [ "$CLEANUP_FAILED" != 0 ]; then
  log "FAILED at: cleanup, $CLEANUP_FAILED step(s) failed although every check passed"
  exit 1
fi
if [ "$TARGET" = throwaway ]; then
  # Only an explicit "not listed" counts, so a kind that cannot list its clusters does not read as a deletion.
  listed=0
  ko_listed "$KIND_CLUSTER" 2>>"$LOG" || listed=$?
  if [ "$listed" != 1 ]; then
    log "FAILED at: cluster $KIND_CLUSTER is still listed after teardown, or kind could not list (code $listed)"
    exit 1
  fi
  log "cluster $KIND_CLUSTER deleted"
fi
log "PASS: $REC"
