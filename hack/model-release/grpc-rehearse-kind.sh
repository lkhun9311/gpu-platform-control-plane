#!/usr/bin/env bash
#
# One model release and one rollback on kind, driven only through the control API's ModelReleaseService.
#
#   bash hack/model-release/grpc-rehearse-kind.sh      a cluster of its own; writes .../grpc-runs/<UTC>-tenant/
#
# The run uses a cluster of its own, because the code under review then runs against its own controller, and the API's
# ClusterRoleBinding, which may update every InferenceDeployment, exists only on a cluster nothing else uses.
# An earlier TARGET=platform mode ran on the shared kind-platform cluster; it was removed, because that cluster's
# namespaces carry no tenant label, which the API now requires, and that cluster is not changed for a rehearsal.
#
# It creates its own cluster with the operator, its webhooks and the stub engine built from this tree,
# checks that the webhooks answer, and then makes the release and the rollback as the tenant's own admin, in the
# namespace the tenant's GPUQuotaPolicy targets; the tenant's viewer and another tenant's admin are refused there.
# Each caller is a ServiceAccount that calls with a token the cluster's apiserver signed for the API's audience, so the
# apiserver stands in for the issuer a CI platform would be; no password exists in the run.
# The cluster is deleted at the end, through hack/lib/kind-owned.sh, so only a cluster this run created is removed.
#
# Kubectl is used to set up, to read the controller's status for comparison, and to clean up; every release, rollback
# and status the run reports comes from the gRPC API.
#
# What it checks, each written to result.json and each failing the script when false:
#   unowned        the tenant admin's release is FAILED_PRECONDITION until the object carries the release owner label,
#                  while a read of it answers; setting the label moves no generation
#   transport      the port answers a client that trusts the run's CA and expects the Service's name; another CA, another
#                  name and plaintext are refused, and a rotated certificate is served without a restart
#   identity       a call with no token, an unsigned, altered or expired one, or one for another audience is
#                  UNAUTHENTICATED; a valid token of an account bound to no caller is PERMISSION_DENIED
#   refused        the writes the tenant rule forbids are PERMISSION_DENIED, and the object is not changed
#   tenant-read    a tenant's viewer streams a deployment in its namespace and gets READY, equal to the controller's status
#   release        create r2 answers a generation above the one before, and its stream ends READY at that generation
#   rollback       rollback answers r1 at a newer generation, and its stream ends READY there
#   matches        each stream's last message equals the controller's status and Available condition read after it
#   consistent     every streamed message's state is the one its phase maps to, at the condition's own generation
#   rendered       after each, the Deployment's Pod template carries that release's storage URI and the rollout is done
#   served         READY comes only with every replica's own answer, asked through the gateway with the tenant's key: both
#                  replicas name the release's address, a stream without the key is UNVERIFIED, and an old engine that is
#                  Ready behind the Service keeps a Ready rollout out of READY and is named until it is gone;
#                  an engine that names the release's address and a revision the release lacks keeps it UNVERIFIED likewise
#   one-deep       a second rollback is FAILED_PRECONDITION
#   stale          a release that expects a generation the object has left is ABORTED, and the object is not changed
#   crash-retry    a release retried under its operation ID after the API was killed with SIGKILL returns the first
#                  answer and writes nothing; so does one whose process was killed as soon as the write was seen
#   id-reuse       the same operation ID with another storage URI is INVALID_ARGUMENT
#   two-replicas   one operation sent six times at once to two API Pods writes once and gives six equal answers
#   audit          every call above left one completed record, refusals and replays included
#   lost-outcome   the API is killed after the write and before its outcome is recorded, so its caller gets no answer;
#                  a retry answers, and the reconciler records the dead call as APPLIED from the object
#   forbidden      an update refused with 403 is INTERNAL to its caller and NOT_APPLIED in the log at once
#   not-applied    an update the apiserver answered with a 500 is recorded as NOT_APPLIED, by the release record
#   undecidable    the same, followed by an edit outside the API, is recorded as UNDECIDABLE and not guessed
#   webhooks       (throwaway) the operator's webhook configuration is registered and admits a Pod in a guarded namespace
set -uo pipefail
# Listings are read through kube-list, so a failed kubectl is never read as an empty namespace.
# shellcheck source=hack/lib/kube-list.sh
. "$(dirname "$0")/../lib/kube-list.sh" || exit 2
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$(dirname "$0")/../lib/grpc-tls.sh" || exit 2
# shellcheck source=hack/lib/kube-token-issuer.sh
. "$(dirname "$0")/../lib/kube-token-issuer.sh" || exit 2
cd "$(dirname "$0")/../.." || exit 1
if [ -f go.mod ]; then export GOTOOLCHAIN="go$(awk '/^go [0-9]/{print $2}' go.mod)"; fi

if [ "${TARGET:-throwaway}" != throwaway ]; then
  echo "TARGET=$TARGET is no longer supported; the rehearsal runs only on a cluster of its own" >&2
  exit 2
fi
TARGET=throwaway
# STEPS=gate runs the release gate's two releases, hack/model-release/gate-kind-steps.sh, in place of the checks below.
STEPS=${STEPS:-all}
case "$STEPS" in all | gate) ;; *) echo "STEPS=$STEPS is not all or gate" >&2; exit 2 ;; esac
# A suffix of this run, so every cluster-scoped object it creates has a name no other run uses.
RUN=$(date -u +%Y%m%d%H%M%S)-$RANDOM
# Every object own_create makes carries this label, so teardown finds one whose create returned no name.
RUN_LABEL=grpc-rehearse.lkhun9311.github.io/run
CNS=grpc-release-api-$RUN
ROLE=grpc-release-api-$RUN
NAME=chat-rh
OWNER_LABEL=platform.lkhun9311.github.io/release-owner
MODEL=grpc-release-rh
STUB_PORT=8090
# Two, so that "every replica" is more than one.
REPLICAS=2
# An engine of an older release that somebody left behind the Service.
STALE_POD=chat-rh-stale
# An engine nothing can prove to serve the release.
UNVERIFIABLE_POD=chat-rh-unverifiable
R1="stub://profile/r1?tokens=8&ttft-ms=5&itl-ms=2"
R2="stub://profile/r2?tokens=8&ttft-ms=5&itl-ms=2"
GRPC_PORT=${GRPC_PORT:-39091}
TAG=grpc-release-rh-$(git rev-parse --short=12 HEAD)
CERT_MANAGER_VERSION=v1.17.0
KUEUE_VERSION=v0.18.3
OPNS=gpu-platform-control-plane-system
AUDIENCE=control-api
# The run's ID in the name makes a clash with another run unlikely; teardown still removes only the nodes ko_create recorded.
KIND_CLUSTER=${REHEARSE_CLUSTER:-grpc-release-$RUN}
KCTX=kind-$KIND_CLUSTER
STUB_IMAGE=benchharness:$TAG
RNS=relrh-serving
# The run's own suffix is in the name, so two runs started in one second do not write over each other's evidence.
REC=hack/model-release/grpc-runs/$RUN-tenant
[ "$STEPS" = all ] || REC=hack/model-release/grpc-runs/$RUN-$STEPS
OWN_CLUSTER=0
OWNED=()
CREATE_TRIED=0
# The kinds own_create is given, which teardown also deletes by the run's label.
OWNED_KINDS=namespaces,clusterroles.rbac.authorization.k8s.io,clusterrolebindings.rbac.authorization.k8s.io
# Every cleanup step that fails is counted, and a count above zero fails the run even after every check passed,
# because a role binding left behind would outlive the run that granted it if the cluster deletion failed.
CLEANUP_FAILED=0
PF=""
mkdir -p "$REC" || exit 1
LOG=$REC/log.txt
# The script runs without set -e, so a failed mktemp would leave WORK empty and every path below would start at /.
# The run stops here instead, before the kubeconfig and the generated credentials are written anywhere.
WORK=$(mktemp -d) && [ -n "$WORK" ] && [ -d "$WORK" ] \
  || { echo "FAILED at: setup, could not create a private work directory" | tee -a "$LOG" >&2; exit 1; }
KCFG=$WORK/kubeconfig

# scrub keeps this machine's temporary paths out of the record, which kind and the kubeconfig flag would print.
# It drops service addresses too, which the apiserver prints when a webhook is not up yet.
scrub() { sed -E -e "s#$WORK#<work>#g" -e "s#$KO_MARK#<marker>#g" -e 's#\b10(\.[0-9]{1,3}){3}\b#<cluster-ip>#g'; }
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
PFS=()
on_signal() {
  if [ "$HOLD" = 1 ]; then HELD=$1; else die "interrupted ($1)"; fi
}
# An apiserver that accepts a connection and then stops answering would hold an unbounded kubectl forever.
# The failure record and the deletes are bounded, so teardown always reaches the cluster delete.
CLEANUP_TIMEOUT=20s
teardown() {
  # kubectl was started directly, so $PF is the forwarder itself and not a subshell around it.
  [ -n "$PF" ] && kill "$PF" 2>/dev/null
  # The step with two replicas forwards to each Pod on its own, and an interrupt there would leave both running.
  [ -z "${PFS[*]:-}" ] || kill "${PFS[@]}" 2>/dev/null
  local i
  for ((i = ${#OWNED[@]} - 1; i >= 0; i--)); do
    if ! run kc --request-timeout="$CLEANUP_TIMEOUT" delete "${OWNED[$i]}" --ignore-not-found --wait=false; then
      log "teardown: could not delete ${OWNED[$i]}"
      CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
    fi
  done
  # What was created but never named is found by the run's label; every kind own_create makes is listed here.
  if [ "$CREATE_TRIED" = 1 ] && ! run kc --request-timeout="$CLEANUP_TIMEOUT" delete "$OWNED_KINDS" -l "$RUN_LABEL=$RUN" --ignore-not-found --wait=false; then
    log "teardown: could not delete what carries $RUN_LABEL=$RUN"
    CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
  fi
  if [ "$OWN_CLUSTER" = 1 ]; then
    # Only nodes in the marker ko_create wrote are removed, so nodes under the name with no marker are left up.
    # Seeing the name free before the create does not make them this run's: another run can take it in between.
    if [ ! -f "$KO_MARK" ] && [ -n "$(ko_nodes "$KIND_CLUSTER")" ]; then
      log "teardown: nodes labelled $KIND_CLUSTER have no ownership marker of this run, so they are left up; remove them by hand if this run made them"
      CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
    fi
    if ! ko_delete "$KIND_CLUSTER" "$KO_MARK" "$KCFG" 2>&1 | scrub >>"$LOG"; then
      log "teardown: could not delete cluster $KIND_CLUSTER"
      CLEANUP_FAILED=$((CLEANUP_FAILED + 1))
    fi
  fi
  rm -rf "$WORK"
}
die() {
  log "FAILED at: $*"
  { k --request-timeout="$CLEANUP_TIMEOUT" -n "$CNS" logs deploy/control-api --tail=300
    k --request-timeout="$CLEANUP_TIMEOUT" -n "$OPNS" logs deploy/gateway --tail=100
    k --request-timeout="$CLEANUP_TIMEOUT" -n "$RNS" get inferencedeployment,deploy,rs,pods
    k --request-timeout="$CLEANUP_TIMEOUT" -n "$RNS" get events --sort-by=.lastTimestamp | tail -30; } > "$REC/failure-cluster.txt" 2>&1
  teardown
  [ "$CLEANUP_FAILED" = 0 ] || log "teardown: $CLEANUP_FAILED cleanup step(s) failed; remove what is left by hand"
  exit 1
}
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

# The client dials the port-forward and must be answered by the Service's name, from the run's own CA.
SERVER_NAME=control-api.$CNS.svc
export RELEASE_CLI_CA_FILE=$WORK/ca.crt RELEASE_CLI_SERVER_NAME=$SERVER_NAME
# token USER: the caller's signed token, which own_tokens made; its file name is the ServiceAccount's.
token() { cat "$WORK/token-$1"; }
# own_tokens USER...: a token for each caller, good for longer than the run.
own_tokens() {
  local user
  for user in "$@"; do
    (umask 077 && k -n "$CNS" create token "$user" --audience="$AUDIENCE" --duration=2h > "$WORK/token-$user" 2>>"$LOG") \
      || return 1
  done
}
# cli USER ARGS...: one ModelReleaseService call; prints its JSON lines.
# Gradle turns every non-zero exit into 1, so a refusal is told from a broken client by the JSON it printed.
cli() {
  local user=$1
  shift
  call_with "$(token "$user")" "$@"
}
# call_with TOKEN ARGS...: the same call with a token of any kind, a bad one included.
call_with() {
  local t=$1
  shift
  (cd services/control-api && RELEASE_CLI_TOKEN=$t ./gradlew -q releaseCli --args="127.0.0.1:$GRPC_PORT $*") 2>>"$LOG"
}
# cli_at PORT USER ARGS...: the same call without Gradle, so several can run at once.
cli_at() {
  local port=$1 user=$2
  shift 2
  RELEASE_CLI_TOKEN=$(token "$user") "$CLI_JAVA" -cp "$CLI_CP" \
    io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseCliKt "127.0.0.1:$port" "$@" 2>>"$LOG"
}
# forward: the port-forward to the control API, replacing the one before it, which stays bound to a Pod that is gone.
forward() {
  [ -z "$PF" ] || { kill "$PF" 2>/dev/null; wait "$PF" 2>/dev/null; }
  # kubectl is started directly, not through k, so $! is the kubectl process and teardown stops it.
  # Started through a shell function, $! was a subshell, and the orphaned forwarder held the port into the next run.
  kubectl ${KCFG:+--kubeconfig "$KCFG"} --context "$KCTX" -n "$CNS" port-forward svc/control-api "$GRPC_PORT:9090" \
    >>"$LOG" 2>&1 &
  PF=$!
}
# served_serial: the serial number of the certificate the port presents, which is what a rotation changes.
served_serial() {
  # A forwarder that accepts the connection and relays nothing would otherwise hold the run and its cluster for ever.
  timeout 10 openssl s_client -connect "127.0.0.1:$GRPC_PORT" -servername "$SERVER_NAME" </dev/null 2>/dev/null \
    | openssl x509 -noout -serial 2>>"$LOG"
}
# answers: waits until the gRPC port streams a status.
# It passes only on a status message: a refusal or an UNAVAILABLE line is valid JSON too, and once read as an answer
# from a stale forwarder.
answers() {
  for _ in $(seq 1 30); do
    cli "$READER" stream "$READ_NS" "$READ_NAME" 0 > "$WORK/probe.jsonl"
    jq -e -s 'length > 0 and all(.[]; has("state"))' "$WORK/probe.jsonl" >/dev/null 2>&1 && return 0
    sleep 2
  done
  return 1
}
# restarts: how often the kubelet restarted the control API's container.
restarts() { k -n "$CNS" get pods -l app=control-api -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}'; }
# api_pid: the JVM's process ID on the node, looked up before a crash so the kill itself takes no lookup.
api_pid() {
  local cid
  cid=$(docker exec "$KIND_CLUSTER-control-plane" crictl ps -q --state Running --name '^control-api$') || return 1
  docker exec "$KIND_CLUSTER-control-plane" crictl inspect --output go-template --template '{{.info.pid}}' "$cid"
}
# crash PID: kills the JVM with SIGKILL on the node, so no shutdown hook and no finally block runs, as an OOM kill does.
crash() { docker exec "$KIND_CLUSTER-control-plane" kill -9 "$1" >>"$LOG" 2>&1; }
# back_after BEFORE: waits until the kubelet has started the container again and the new process answers.
back_after() {
  for _ in $(seq 1 60); do
    [ "$(restarts)" -gt "$1" ] && break
    sleep 1
  done
  [ "$(restarts)" -gt "$1" ] || return 1
  k -n "$CNS" wait --for=condition=Ready pod -l app=control-api --timeout=180s >>"$LOG" 2>&1 || return 1
  forward
  answers
}
# generation: the released object's generation now.
generation() { infd "$RNS" "$NAME" | jq -r .metadata.generation; }
# sql QUERY: one query on the control API's database, unaligned and without headers.
sql() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -v ON_ERROR_STOP=1 -qAtc "$1" 2>>"$LOG"; }
# settled ID: waits for the completed record of the call whose release was named ID, and prints it.
settled() {
  local row
  for _ in $(seq 1 50); do
    row=$(sql "SELECT detail FROM audit_log WHERE action = 'release.outcome' AND detail->>'settledBy' = 'reconciler'
               AND detail->'to'->>'releaseId' = '$1'") || return 1
    [ -n "$row" ] && { printf '%s\n' "$row"; return 0; }
    sleep 3
  done
  return 1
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
    # A Ready phase is not enough: the replicas' own answers decide which of three states it is.
    served = m.get("served") or {"replicas": [], "reason": ""}
    all_match = bool(served["replicas"]) and all(r["matches"] for r in served["replicas"])
    if want == "ROLLOUT_STATE_READY" and not all_match:
        ok = m["state"] in ("ROLLOUT_STATE_SERVED_MISMATCH", "ROLLOUT_STATE_UNVERIFIED") and served["reason"] != ""
    elif want == "ROLLOUT_STATE_READY":
        # Replicas that all match can still be fewer than the controller counts, which is UNVERIFIED.
        ok = m["state"] in ("ROLLOUT_STATE_READY", "ROLLOUT_STATE_UNVERIFIED")
    else:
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
# served_by STREAM URI: the stream's last message holds one matching answer for each replica, and each names URI itself.
served_by() {
  tail -1 "$1" | jq -e --arg u "$2" --argjson n "$REPLICAS" '
    .served.reason == "" and (.served.replicas | length) == $n
    and all(.served.replicas[]; .matches and .storageUri == $u and .imageId != "")' >/dev/null
}
# behind_service POD URI [ARG...]: puts a Ready stub that serves URI behind the Service, beside the controller's own replicas.
behind_service() {
  local pod=$1 uri=$2
  shift 2
  k -n "$RNS" get service "$NAME" -o json | jq --arg pod "$pod" --arg image "$STUB_IMAGE" --arg model "$MODEL" --arg uri "$uri" \
    --argjson port "$STUB_PORT" '{apiVersion: "v1", kind: "Pod", metadata: {name: $pod, labels: .spec.selector}, spec: {
      terminationGracePeriodSeconds: 1, containers: [{name: "server", image: $image, imagePullPolicy: "IfNotPresent",
      args: (["--model", $model, "--model-path", $uri] + $ARGS.positional), ports: [{name: "http", containerPort: $port}],
      readinessProbe: {httpGet: {path: "/health", port: "http"}, periodSeconds: 1}}]}}' --args -- "$@" > "$WORK/$pod.json" \
    || die "write the Pod $pod"
  k -n "$RNS" create -f "$WORK/$pod.json" >>"$LOG" 2>&1 || die "create the Pod $pod"
  run k -n "$RNS" wait --for=condition=Ready "pod/$pod" --timeout=60s || die "the Pod $pod is not Ready"
  for _ in $(seq 1 30); do
    k -n "$RNS" get endpointslices -l "kubernetes.io/service-name=$NAME" -o json \
      | jq -e --arg p "$pod" 'any(.items[].endpoints[]?; .targetRef.name == $p and .conditions.ready)' >/dev/null && return 0
    sleep 1
  done
  die "the Pod $pod never got behind the Service"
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
    k apply --server-side -f "$1" 2>&1 | scrub >>"$LOG"
    [ "${PIPESTATUS[0]}" = 0 ] && return 0
    log "  apply $1 failed (attempt $i), retrying"
    sleep 5
  done
  return 1
}
RESULTS=()
record() { RESULTS+=("\"$1\": $2"); log "  $1: $2"; }

step "0. preflight"
for tool in docker kind kubectl jq python3 git ss curl openssl; do command -v "$tool" >/dev/null || die "missing $tool"; done
# The Makefile's pinned kustomize, installed into bin/ when absent.
[ -x bin/kustomize ] || make kustomize >>"$WORK/build.log" 2>&1 || die "make kustomize"
KUSTOMIZE=$PWD/bin/kustomize
[ -z "$(git status --porcelain -- services/control-api hack/model-release/grpc-rehearse-kind.sh hack/model-release/gate-kind-steps.sh cmd internal api config)" ] \
  || die "uncommitted changes under services/control-api, cmd, internal, api, config or this script; the rehearsed code must be a commit"
# The step with two replicas forwards the next port too, and a port found taken there would waste the whole run.
listening=$(ss -ltn | awk '{print $4}')
for port in "$GRPC_PORT" "$((GRPC_PORT + 1))"; do
  if grep -qE "[:.]$port\$" <<<"$listening"; then die "port $port is already in use; set GRPC_PORT"; fi
done
{
  echo "target=$TARGET"
  echo "steps=$STEPS"
  echo "commit=$(git rev-parse HEAD)"
  # A shallow clone has no origin/dev, and a failed comparison must not read as no difference.
  if changed=$(git diff --name-only origin/dev -- cmd internal api config 2>/dev/null); then
    echo "go_and_config_diff_from_origin_dev=$(grep -c . <<<"$changed") files"
  else
    echo "go_and_config_diff_from_origin_dev=not known, this clone has no origin/dev"
  fi
  echo "release_namespace=$RNS"
  echo "r1=$R1"
  echo "r2=$R2"
} > "$REC/settings.txt"

# Other runs may have clusters of their own beside this one, so what is asked for is room and not an empty machine.
avail=$(awk '/^MemAvailable:/{print int($2 / 1048576)}' /proc/meminfo)
[ "$avail" -ge "${MIN_FREE_GIB:-12}" ] || die "only $avail GiB of memory is available; this run wants ${MIN_FREE_GIB:-12}"
echo "operator=controller:$TAG built from this commit" >> "$REC/settings.txt"
cat "$REC/settings.txt" | tee -a "$LOG"

step "1. build the images"
# Build output stays out of the record, because Gradle prints absolute paths of the machine that ran it.
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >"$WORK/build.log" 2>&1 || die "bootJar"
# The client is also started by java directly, because two Gradle runs in one project wait for each other, and a call
# sent twice at once must not.
cat > "$WORK/cli.gradle" <<'EOF_GRADLE'
allprojects {
  tasks.register('cliCommand') {
    dependsOn 'testClasses'
    doLast {
      def cli = project.tasks.named('releaseCli').get()
      println cli.javaLauncher.get().executablePath
      println cli.classpath.asPath
    }
  }
}
EOF_GRADLE
(cd services/control-api && ./gradlew -q --init-script "$WORK/cli.gradle" cliCommand) >"$WORK/cli.txt" 2>>"$WORK/build.log" \
  || die "the client's class path"
CLI_JAVA=$(sed -n 1p "$WORK/cli.txt")
CLI_CP=$(sed -n 2p "$WORK/cli.txt")
[ -x "$CLI_JAVA" ] && [ -n "$CLI_CP" ] || die "the client's class path is empty"
make docker-build-gateway GATEWAY_IMG="gateway:$TAG" >>"$WORK/build.log" 2>&1 || die "gateway image"
docker build -t "control-api:$TAG" services/control-api >"$WORK/docker.log" 2>&1 || die "docker build control-api"
make docker-build IMG="controller:$TAG" >>"$WORK/docker.log" 2>&1 || die "operator image"
make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMAGE" >>"$WORK/docker.log" 2>&1 || die "stub image"
log "built the images tagged $TAG"

step "1b. the cluster, cert-manager, Kueue, the CRDs and the operator with its webhooks"
# Ownership is taken only for a name kind lists as free, so teardown never records a cluster that was there before.
listed=0
ko_listed "$KIND_CLUSTER" 2>>"$LOG" || listed=$?
[ "$listed" = 1 ] || die "cluster $KIND_CLUSTER already exists or kind could not list (code $listed)"
# Set before the create, so a signal between the create and this line cannot leave the cluster unowned.
OWN_CLUSTER=1
run ko_create "$KIND_CLUSTER" "$KO_MARK" --kubeconfig "$KCFG" || die "kind create"
for img in "control-api:$TAG" "controller:$TAG" "gateway:$TAG" "$STUB_IMAGE"; do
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
spec: {tenant: relrh, targetNamespace: $RNS, gpuClass: l40s, limits: {gpuCount: 4}, rateLimit: {requestsPerMinute: 6000, burst: 100}}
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

step "1d. the gateway, and the tenant's key"
# Made here and kept in the private work directory; the cluster gets its hash, which is all the gateway needs.
(umask 077 && printf 'gpk_%s' "$(head -c 24 /dev/urandom | base64 | tr -d '/+=\n')" > "$WORK/tenant-key") || die "the tenant's key"
printf relrh > "$WORK/tenant-name"
k -n "$OPNS" create secret generic gateway-api-keys \
  --from-file="sha256-$(sha256sum < "$WORK/tenant-key" | cut -d' ' -f1)=$WORK/tenant-name" >>"$LOG" 2>&1 || die "the key's hash"
"$KUSTOMIZE" build config/gateway > "$WORK/gateway.yaml" || die "build gateway"
apply_retry "$WORK/gateway.yaml" || die "gateway"
run k -n "$OPNS" set image deploy/gateway "gateway=gateway:$TAG" || die "gateway image set"
run k -n "$OPNS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"
# Every stream below sends it, and the one that must not unsets it.
RELEASE_CLI_TENANT_KEY=$(cat "$WORK/tenant-key")
export RELEASE_CLI_TENANT_KEY

step "2. deploy the control API with its RBAC"
# This cluster's apiserver is the issuer, and each caller is one of its ServiceAccounts.
ISSUER=$(kube_token_issuer "$WORK" k 2>>"$LOG") || die "read the cluster's token issuer"
cat > "$WORK/application.yaml" <<EOF
control-api:
  tokens:
    issuers:
      - issuer: "$ISSUER"
        kind: WORKLOAD
        audience: $AUDIENCE
        jwk-set-file: /etc/control-api/jwks.json
        callers:
          - {subject: "system:serviceaccount:$CNS:t-admin", role: TENANT_ADMIN, tenant: relrh}
          - {subject: "system:serviceaccount:$CNS:t-viewer", role: VIEWER, tenant: relrh}
          - {subject: "system:serviceaccount:$CNS:o-admin", role: TENANT_ADMIN, tenant: other}
  grpc:
    rollout-poll-interval: 200ms
    release-gateway-url: http://gateway.$OPNS.svc:8080
    served-check-interval: 500ms
    releases-enabled: true
    # The shortest age the service accepts beside its 10 s calls, so the run does not wait for the default 2 minutes.
    release-settle-after: 70s
    release-reconcile-interval: 5s
    tls:
      certificate-file: /etc/control-api-tls/tls.crt
      private-key-file: /etc/control-api-tls/tls.key
      # Short, so the rotation step waits for the kubelet to update the mount and for little else.
      reload-interval: 2s
EOF
cat > "$WORK/cluster-scoped.yaml" <<EOF
apiVersion: v1
kind: Namespace
metadata: {name: $CNS, labels: {$RUN_LABEL: "$RUN"}}
---
# What the release RPCs need and nothing more: read and write InferenceDeployments, list the policies that say which
# namespace a tenant is routed to, and read the namespace's tenant label that says who owns it.
# The right to read a Pod is not here: it is granted in the tenant's namespace alone, as config/tenant/bundle.yaml.tmpl does.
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
own_create "$WORK/cluster-scoped.yaml" || die "create the namespaces and RBAC; an object of the same name already exists"
k -n "$CNS" create serviceaccount control-api >>"$LOG" 2>&1 || die "service account"
# The callers, and one account that is bound to none; none of them has any right in the cluster.
for user in t-admin t-viewer o-admin unbound; do
  k -n "$CNS" create serviceaccount "$user" >>"$LOG" 2>&1 || die "service account $user"
done
own_tokens t-admin t-viewer o-admin unbound || die "the callers' tokens"
# The secrets are created without echoing the command, so no password reaches the record.
head -c 12 /dev/urandom | base64 | tr -d '/+=\n' > "$WORK/db-password"
k -n "$CNS" create secret generic control-api-db --from-file=password="$WORK/db-password" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" \
  --from-file=jwks.json="$WORK/jwks.json" >>"$LOG" 2>&1 || die "config secret"
{ grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "$SERVER_NAME"; } >>"$LOG" 2>&1 || die "gRPC certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 \
  || die "gRPC TLS secret"
# The bundle's own Role, and its binding for the ServiceAccount of this run.
"$PWD/hack/tenant/render.sh" relrh "$RNS" --stdout > "$WORK/bundle.yaml" || die "render the tenant bundle"
awk 'BEGIN{RS="---\n"; ORS="---\n"} /name: control-api-served-revision/' "$WORK/bundle.yaml" \
  | sed "s/^    namespace: control-api\$/    namespace: $CNS/" > "$WORK/pod-reader.yaml"
[ "$(grep -c '^kind: Role' "$WORK/pod-reader.yaml")" = 2 ] && grep -q "namespace: $CNS" "$WORK/pod-reader.yaml" \
  || die "the tenant bundle no longer holds the control API's right to read Pods"
k apply -f "$WORK/pod-reader.yaml" >>"$LOG" 2>&1 || die "the control API's right to read Pods in $RNS"
API_SA=system:serviceaccount:$CNS:control-api
[ "$(k auth can-i get pods --as="$API_SA" -n "$RNS" 2>>"$LOG")" = yes ] || die "the control API may not read Pods in $RNS"
[ "$(k auth can-i get pods --as="$API_SA" -n other-serving 2>>"$LOG")" = no ] || die "the control API may read Pods in a namespace that did not grant it"
record pods_readable_in_the_tenants_namespace_only true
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
            - {name: grpc-tls, mountPath: /etc/control-api-tls, readOnly: true}
      volumes:
        - name: grpc-tls
          secret: {secretName: control-api-grpc-tls}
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
k apply -f "$WORK/control-api.yaml" >>"$LOG" 2>&1 || die "apply control API"
run k -n "$CNS" rollout status deploy/postgres --timeout=300s || die "postgres not ready"
run k -n "$CNS" rollout status deploy/control-api --timeout=300s || die "control API not ready"

# What actually runs, by content: the tag names a commit, and the image ID is what the kubelet started.
k get pods -A -o json | jq --arg api "$CNS" --arg op "$OPNS" '[.items[] | select(.metadata.namespace == $api or .metadata.namespace == $op)
  | .status.containerStatuses[]? | {name, image, imageID}] | unique' > "$REC/images.json" || die "read the running images"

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
  replicas: $REPLICAS
EOF
k apply -f "$WORK/infd.yaml" >>"$LOG" 2>&1 || die "apply the InferenceDeployment"
ready_at_generation "$RNS" "$NAME" || die "$NAME never became Ready serving r1"
rendered "$RNS" "$NAME" "$R1" || die "the Deployment does not run r1"
G1=$(infd "$RNS" "$NAME" | jq -r .metadata.generation)
log "r1 Ready at generation $G1"

forward
READER=t-viewer READ_NS=$RNS READ_NAME=$NAME WRITER=t-admin
answers || die "the gRPC port does not answer through the port-forward: $(tail -1 "$WORK/probe.jsonl")"

if [ "$STEPS" = gate ]; then
  # shellcheck source=hack/model-release/gate-kind-steps.sh
  . hack/model-release/gate-kind-steps.sh
else
step "3b. the transport"
# Each refusal is asked of the port that has just answered the same call, so it is the transport's and not an outage.
mkdir "$WORK/other" && grpc_tls_ca "$WORK/other" >>"$LOG" 2>&1 || die "a second CA"
# A refused connection can end the port-forward with it, so each case starts from a forward that answers.
RELEASE_CLI_CA_FILE=$WORK/other/ca.crt cli "$READER" stream "$READ_NS" "$READ_NAME" 0 > "$REC/refused-other-ca.json"
expect_refused UNAVAILABLE "$REC/refused-other-ca.json"
forward && answers || die "the port does not answer after the refused CA"
RELEASE_CLI_SERVER_NAME=billing.$CNS.svc cli "$READER" stream "$READ_NS" "$READ_NAME" 0 > "$REC/refused-other-name.json"
expect_refused UNAVAILABLE "$REC/refused-other-name.json"
forward && answers || die "the port does not answer after the refused name"
record other_ca_and_other_name_refused true
# A bare HTTP/2 request is answered with a status over TLS, and must not be over plaintext.
# Never through a proxy, because the Service's name is not a local one to a proxy setting.
over() { curl -s --noproxy '*' -o /dev/null -w '%{http_code}' --max-time 10 "$@" || true; }
tls_status=$(over --http2 --cacert "$WORK/ca.crt" --resolve "$SERVER_NAME:$GRPC_PORT:127.0.0.1" "https://$SERVER_NAME:$GRPC_PORT/")
plain_status=$(over --http2-prior-knowledge "http://127.0.0.1:$GRPC_PORT/")
[ "$tls_status" != 000 ] || die "the port gives no HTTP status over TLS, so the plaintext check would prove nothing"
[ "$plain_status" = 000 ] || die "the port answered a plaintext request with $plain_status"
record plaintext_refused true
forward && answers || die "the port does not answer after the plaintext request"
SERIAL=$(served_serial)
[ -n "$SERIAL" ] || die "read the served certificate"
BEFORE=$(restarts)
grpc_tls_cert "$WORK" "$SERVER_NAME" >>"$LOG" 2>&1 || die "a second certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" --dry-run=client -o yaml \
  2>>"$LOG" | k apply --server-side --force-conflicts -f - >>"$LOG" 2>&1 || die "replace the certificate"
rotated=""
for _ in $(seq 1 90); do
  now=$(served_serial)
  [ -n "$now" ] || forward
  [ -n "$now" ] && [ "$now" != "$SERIAL" ] && { rotated=1; break; }
  sleep 2
done
[ -n "$rotated" ] || die "the rotated certificate was never served"
[ "$now" = "$(openssl x509 -noout -serial -in "$WORK/tls.crt")" ] || die "the port serves a certificate that is not the rotated one"
# The probe that saw the new certificate can have ended the port-forward, as every bare connection above can.
forward && answers || die "the client does not accept the rotated certificate"
[ "$(restarts)" = "$BEFORE" ] || die "the API restarted during the rotation"
record rotated_certificate_served_without_restart true

step "3c. the caller's identity"
READ=(stream "$READ_NS" "$READ_NAME" 0)
# refused_token CODE NAME TOKEN: the token is refused with CODE on a read its bound owner is allowed.
refused_token() {
  call_with "$3" "${READ[@]}" > "$REC/refused-token-$2.json"
  expect_refused "$1" "$REC/refused-token-$2.json"
}
# The shortest life the apiserver grants; it is good now, and the last step calls with it once it has expired.
(umask 077 && k -n "$CNS" create token t-viewer --audience="$AUDIENCE" --duration=10m > "$WORK/token-short" 2>>"$LOG") \
  || die "the short token"
SHORT_MADE=$(date +%s)
call_with "$(cat "$WORK/token-short")" "${READ[@]}" > "$REC/short-token-while-good.jsonl"
[ "$(tail -1 "$REC/short-token-while-good.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] || die "the short token is not accepted while it is good"
GOOD=$(token t-viewer)
b64url() { base64 -w0 | tr '+/' '-_' | tr -d '='; }
refused_token UNAUTHENTICATED unsigned "$(printf '{"alg":"none","typ":"JWT"}' | b64url).$(cut -d. -f2 <<<"$GOOD")."
# The viewer's token with the admin's claims in it: every part is genuine, and they were not signed together.
refused_token UNAUTHENTICATED altered "$(cut -d. -f1 <<<"$GOOD").$(token t-admin | cut -d. -f2).$(cut -d. -f3 <<<"$GOOD")"
OTHER_AUDIENCE=$(k -n "$CNS" create token t-viewer --duration=10m 2>>"$LOG") || die "a token for the apiserver"
refused_token UNAUTHENTICATED other-audience "$OTHER_AUDIENCE"
refused_token PERMISSION_DENIED unbound "$(token unbound)"
cli "$READER" "${READ[@]}" > "$WORK/good.jsonl"
[ "$(tail -1 "$WORK/good.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] || die "the good token is not accepted after the bad ones"
record bad_tokens_refused true

step "4. writes the tenant rule refuses"
cli t-viewer create "$RNS" "$NAME" evil "stub://profile/evil" > "$REC/refused-viewer-create.json"
expect_refused PERMISSION_DENIED "$REC/refused-viewer-create.json"
cli t-viewer rollback "$RNS" "$NAME" > "$REC/refused-viewer-rollback.json"
expect_refused PERMISSION_DENIED "$REC/refused-viewer-rollback.json"
cli o-admin create "$RNS" "$NAME" evil "stub://profile/evil" > "$REC/refused-other-tenant-create.json"
expect_refused PERMISSION_DENIED "$REC/refused-other-tenant-create.json"
[ "$(infd "$RNS" "$NAME" | jq -r .metadata.generation)" = "$G1" ] || die "a refused write changed the object"
record refused_writes_left_the_object_unchanged true
# Read and write are asked of the same unlabelled object, so the refusal is the label's and not the caller's.
cli "$WRITER" create "$RNS" "$NAME" r2 "$R2" > "$REC/refused-unowned-create.json"
expect_refused FAILED_PRECONDITION "$REC/refused-unowned-create.json"
[[ "$(jq -r .description "$REC/refused-unowned-create.json")" == *"$OWNER_LABEL=control-api"* ]] \
  || die "the refusal does not name the label: $(cat "$REC/refused-unowned-create.json")"
cli "$READER" stream "$READ_NS" "$READ_NAME" 0 > "$REC/unowned-read-stream.jsonl"
[ "$(tail -1 "$REC/unowned-read-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] || die "an unowned object could not be read"
[ "$(generation)" = "$G1" ] || die "a refused release changed the unowned object"
record unowned_object_read_and_not_written true
run k -n "$RNS" label inferencedeployment "$NAME" "$OWNER_LABEL=control-api" || die "label the object"
[ "$(generation)" = "$G1" ] || die "the owner label moved the generation"
record owner_label_moved_no_generation true

step "5. tenant-read: $READER in $READ_NS"
cli "$READER" stream "$READ_NS" "$READ_NAME" 0 > "$REC/tenant-read-stream.jsonl"
[ "$(tail -1 "$REC/tenant-read-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] || die "tenant read did not end READY"
matches "$REC/tenant-read-stream.jsonl" "$READ_NS" "$READ_NAME" || die "tenant read disagrees with the controller"
consistent "$REC/tenant-read-stream.jsonl" || die "tenant read has an inconsistent message"
served_by "$REC/tenant-read-stream.jsonl" "$R1" || die "tenant read was READY without both replicas naming r1"
record tenant_read_matches_controller true
# The same read without the tenant's key cannot be checked, and must say so instead of READY.
RELEASE_CLI_TENANT_KEY='' cli "$READER" stream "$READ_NS" "$READ_NAME" 0 > "$REC/no-key-stream.jsonl"
[ "$(states "$REC/no-key-stream.jsonl")" = '["UNVERIFIED"]' ] || die "a stream without the key gave $(states "$REC/no-key-stream.jsonl")"
record no_key_is_unverified true

step "6. release r2 through the API as $WRITER and follow it"
# One process writes and then follows, so the stream starts within milliseconds of the write.
cli "$WRITER" create-follow "$RNS" "$NAME" r2 "$R2" > "$WORK/release.out"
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
served_by "$REC/release-stream.jsonl" "$R2" || die "the release was READY without both replicas naming r2"
record release_served_by_every_replica true

step "7. roll back through the API as $WRITER and follow it"
# The rollback names the release it reverts, as a pipeline would, so a release made since by anyone is not reverted.
cli "$WRITER" rollback-follow "$RNS" "$NAME" "$(jq -r .uid "$REC/release.json")" "$G2" > "$WORK/rollback.out"
head -1 "$WORK/rollback.out" > "$REC/rollback.json"
tail -n +2 "$WORK/rollback.out" > "$REC/rollback-stream.jsonl"
jq -e '.error' "$REC/rollback.json" >/dev/null 2>&1 && die "rollback refused: $(cat "$REC/rollback.json")"
G3=$(jq -r .generation "$REC/rollback.json")
[ "$G3" -gt "$G2" ] || die "rollback generation $G3 is not above $G2"
[ "$(jq -r .current.storageUri "$REC/rollback.json")" = "$R1" ] || die "rollback did not return to r1"
[ "$(tail -1 "$REC/rollback-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] \
  || die "rollback stream did not end READY: $(tail -1 "$REC/rollback-stream.jsonl")"
# The other checks compare the stream with the controller's status, which a later generation serving the same URI also
# satisfies, so only this one ties the READY the run records to the generation the rollback answered.
[ "$(tail -1 "$REC/rollback-stream.jsonl" | jq -r .observedGeneration)" = "$G3" ] || die "rollback stream ended off its generation"
matches "$REC/rollback-stream.jsonl" "$RNS" "$NAME" || die "rollback stream disagrees with the controller"
consistent "$REC/rollback-stream.jsonl" || die "rollback stream has an inconsistent message"
rendered "$RNS" "$NAME" "$R1" || die "the Deployment does not run r1 after the rollback"
infd "$RNS" "$NAME" | jq '{generation: .metadata.generation, status: .status}' > "$REC/after-rollback-object.json"
record rollback_states "$(states "$REC/rollback-stream.jsonl")"
record rollback_ready_at_generation "$G3"
served_by "$REC/rollback-stream.jsonl" "$R1" || die "the rollback was READY without both replicas naming r1"
record rollback_served_by_every_replica true

step "7b. an engine of the release before is still Ready behind the Service"
# The Pod carries the Service's labels and no template hash, so no ReplicaSet adopts it and the controller goes on
# calling the deployment Ready, while a share of the tenant's requests is answered by r2.
behind_service "$STALE_POD" "$R2"
[ "$(infd "$RNS" "$NAME" | jq -r '.status.phase + " " + (.status.observedGeneration | tostring)')" = "Ready $G3" ] \
  || die "the controller no longer calls the deployment Ready, so the check below would prove nothing"
cli_at "$GRPC_PORT" "$READER" stream "$RNS" "$NAME" "$G3" > "$REC/stale-replica-stream.jsonl" &
CALL=$!
named=""
for _ in $(seq 1 60); do
  jq -e -s --arg p "$STALE_POD" 'any(.[]; .state == "ROLLOUT_STATE_SERVED_MISMATCH" and (.served.reason | contains($p)))' \
    "$REC/stale-replica-stream.jsonl" >/dev/null 2>&1 && { named=1; break; }
  sleep 1
done
[ -n "$named" ] || die "the stale replica was not named: $(tail -1 "$REC/stale-replica-stream.jsonl")"
# A stream that had already ended READY would leave nothing for the deletion to change.
kill -0 "$CALL" 2>/dev/null || die "the stream ended while the stale replica was serving"
jq -e -s 'any(.[]; .state == "ROLLOUT_STATE_READY") | not' "$REC/stale-replica-stream.jsonl" >/dev/null \
  || die "READY was sent while a replica served r2"
record stale_replica_kept_out_of_ready_and_named true
run k -n "$RNS" delete pod "$STALE_POD" --wait=true --timeout=60s || die "delete the stale Pod"
wait "$CALL"
[ "$(tail -1 "$REC/stale-replica-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] \
  || die "the stream did not reach READY once the stale replica was gone: $(tail -1 "$REC/stale-replica-stream.jsonl")"
served_by "$REC/stale-replica-stream.jsonl" "$R1" || die "READY without both replicas naming r1"
consistent "$REC/stale-replica-stream.jsonl" || die "the stale replica's stream has an inconsistent message"
record stale_replica_states "$(states "$REC/stale-replica-stream.jsonl")"

step "7c. a replica that cannot be verified"
# It serves r1 and also names a revision, which the release does not have, so nothing refutes it and nothing proves it.
behind_service "$UNVERIFIABLE_POD" "$R1" --revision 0123456789012345678901234567890123456789
[ "$(infd "$RNS" "$NAME" | jq -r '.status.phase + " " + (.status.observedGeneration | tostring)')" = "Ready $G3" ] \
  || die "the controller no longer calls the deployment Ready, so the check below would prove nothing"
cli_at "$GRPC_PORT" "$READER" stream "$RNS" "$NAME" "$G3" > "$REC/unverifiable-replica-stream.jsonl" &
CALL=$!
named=""
for _ in $(seq 1 60); do
  jq -e -s --arg p "$UNVERIFIABLE_POD" 'any(.[]; .state == "ROLLOUT_STATE_UNVERIFIED"
    and (.served.reason | contains($p + ": it names revision")))' "$REC/unverifiable-replica-stream.jsonl" >/dev/null 2>&1 && { named=1; break; }
  sleep 1
done
[ -n "$named" ] || die "the unverifiable replica was not named: $(tail -1 "$REC/unverifiable-replica-stream.jsonl")"
kill -0 "$CALL" 2>/dev/null || die "the stream ended while a replica could not be verified"
jq -e -s 'any(.[]; .state == "ROLLOUT_STATE_READY" or .state == "ROLLOUT_STATE_SERVED_MISMATCH") | not' \
  "$REC/unverifiable-replica-stream.jsonl" >/dev/null || die "an unverifiable replica was taken for a match or a mismatch"
run k -n "$RNS" delete pod "$UNVERIFIABLE_POD" --wait=true --timeout=60s || die "delete the unverifiable Pod"
wait "$CALL"
[ "$(tail -1 "$REC/unverifiable-replica-stream.jsonl" | jq -r .state)" = ROLLOUT_STATE_READY ] \
  || die "the stream did not reach READY once the unverifiable replica was gone: $(tail -1 "$REC/unverifiable-replica-stream.jsonl")"
served_by "$REC/unverifiable-replica-stream.jsonl" "$R1" || die "READY without both replicas naming r1"
consistent "$REC/unverifiable-replica-stream.jsonl" || die "the unverifiable replica's stream has an inconsistent message"
record unverifiable_replica_states "$(states "$REC/unverifiable-replica-stream.jsonl")"

step "8. the history is one deep"
cli "$WRITER" rollback "$RNS" "$NAME" > "$REC/second-rollback.json"
expect_refused FAILED_PRECONDITION "$REC/second-rollback.json"
record second_rollback_refused true

step "9. a release decided on a generation the object has left"
OBJ_UID=$(jq -r .uid "$REC/rollback.json")
cli "$WRITER" create "$RNS" "$NAME" stale "$R2" "$OBJ_UID" "$G1" > "$REC/stale-create.json"
expect_refused ABORTED "$REC/stale-create.json"
[ "$(generation)" = "$G3" ] || die "a stale release changed the object"
record stale_release_aborted true

step "10. a retry after the API was killed"
cli "$WRITER" create "$RNS" "$NAME" r2 "$R2" "$OBJ_UID" "$G3" op-1 > "$REC/op1-first.json"
G4=$(jq -r .generation "$REC/op1-first.json")
[ "$G4" = "$((G3 + 1))" ] || die "op-1 did not write generation $((G3 + 1)): $(cat "$REC/op1-first.json")"
[ "$(jq -r .operationId "$REC/op1-first.json")" = op-1 ] || die "the server did not echo op-1"
BEFORE=$(restarts)
PID=$(api_pid) || die "find the API's process"
crash "$PID" || die "kill the API"
back_after "$BEFORE" || die "the API did not come back"
log "  the container was restarted: $BEFORE -> $(restarts)"
cli "$WRITER" create "$RNS" "$NAME" r2 "$R2" "$OBJ_UID" "$G3" op-1 > "$REC/op1-retry.json"
cmp "$REC/op1-first.json" "$REC/op1-retry.json" || die "the retry did not return the first answer: $(cat "$REC/op1-retry.json")"
[ "$(generation)" = "$G4" ] || die "the retry wrote again"
record retry_after_crash_wrote_once true
cli "$WRITER" create "$RNS" "$NAME" r2 "$R1" "$OBJ_UID" "$G3" op-1 > "$REC/op1-other-request.json"
expect_refused INVALID_ARGUMENT "$REC/op1-other-request.json"
record reused_id_refused true

step "11. the API is killed as soon as the write is seen"
ready_at_generation "$RNS" "$NAME" || die "r2 never became Ready"
BEFORE=$(restarts)
PID=$(api_pid) || die "find the API's process"
cli_at "$GRPC_PORT" "$WRITER" create "$RNS" "$NAME" r1-again "$R1" "$OBJ_UID" "$G4" op-2 > "$REC/op2-first.json" &
CALL=$!
SEEN=""
for _ in $(seq 1 200); do
  [ "$(generation)" -gt "$G4" ] && { SEEN=1; break; }
done
# Without this, a call that never arrived would leave the retry to make the first write and pass every check below.
[ -n "$SEEN" ] || die "op-2 was never written: $(cat "$REC/op2-first.json")"
crash "$PID" || die "kill the API"
wait "$CALL"
back_after "$BEFORE" || die "the API did not come back"
# The kill races the answer, so which of the two happened is recorded and not assumed.
if [ -n "$(jq -r '.generation // empty' "$REC/op2-first.json")" ]; then ANSWERED=true; else ANSWERED=false; fi
record killed_call_had_been_answered "$ANSWERED"
cli "$WRITER" create "$RNS" "$NAME" r1-again "$R1" "$OBJ_UID" "$G4" op-2 > "$REC/op2-retry.json"
[ "$(jq -r .generation "$REC/op2-retry.json")" = "$((G4 + 1))" ] || die "the retry of op-2 answered $(cat "$REC/op2-retry.json")"
[ "$(jq -r .current.storageUri "$REC/op2-retry.json")" = "$R1" ] || die "the retry of op-2 did not answer its release"
[ "$(generation)" = "$((G4 + 1))" ] || die "op-2 was written twice"
record retry_of_a_killed_call_wrote_once true

step "12. one operation sent to two replicas at once"
ready_at_generation "$RNS" "$NAME" || die "r1 never became Ready again"
run k -n "$CNS" scale deploy/control-api --replicas=2 || die "scale to two"
run k -n "$CNS" rollout status deploy/control-api --timeout=180s || die "two replicas"
G5=$(generation)
kill "$PF" 2>/dev/null
wait "$PF" 2>/dev/null
PF=""
PFS=()
PORT=$GRPC_PORT
for pod in $(k -n "$CNS" get pods -l app=control-api -o name); do
  kubectl ${KCFG:+--kubeconfig "$KCFG"} --context "$KCTX" -n "$CNS" port-forward "$pod" "$PORT:9090" >>"$LOG" 2>&1 &
  PFS+=($!)
  PORT=$((PORT + 1))
done
[ "${#PFS[@]}" = 2 ] || { kill "${PFS[@]}"; die "expected two API Pods, got ${#PFS[@]}"; }
# Both must answer before the race starts, because a forward that is not up yet refuses its calls as UNAVAILABLE.
for p in 0 1; do
  up=""
  for _ in $(seq 1 30); do
    cli_at "$((GRPC_PORT + p))" "$READER" stream "$RNS" "$NAME" 0 > "$WORK/up.jsonl"
    jq -e -s 'length > 0 and all(.[]; has("state"))' "$WORK/up.jsonl" >/dev/null 2>&1 && { up=1; break; }
    sleep 1
  done
  [ -n "$up" ] || { kill "${PFS[@]}"; die "the API Pod behind port $((GRPC_PORT + p)) does not answer"; }
done
CALLS=()
for n in 1 2 3; do
  for p in 0 1; do
    cli_at "$((GRPC_PORT + p))" "$WRITER" create "$RNS" "$NAME" r2 "$R2" "$OBJ_UID" "$G5" op-3 \
      > "$WORK/op3-$p-$n.json" &
    CALLS+=($!)
  done
done
wait "${CALLS[@]}"
kill "${PFS[@]}" 2>/dev/null
PFS=()
cat "$WORK"/op3-*.json > "$REC/op3-answers.jsonl"
[ "$(wc -l < "$REC/op3-answers.jsonl")" = 6 ] || die "op-3 got $(wc -l < "$REC/op3-answers.jsonl") answers, not 6"
[ "$(sort -u "$REC/op3-answers.jsonl" | wc -l)" = 1 ] || die "op-3 was answered differently: $(sort -u "$REC/op3-answers.jsonl")"
[ "$(jq -r .generation "$WORK/op3-0-1.json")" = "$((G5 + 1))" ] || die "op-3 answered $(cat "$WORK/op3-0-1.json")"
[ "$(generation)" = "$((G5 + 1))" ] || die "op-3 was written more than once"
record two_replicas_wrote_once true

step "13. every call so far has one completed record"
# Counted from the rows and compared with what the steps above were answered.
[ "$(sql "SELECT detail->>'effect', count(*) FROM audit_log WHERE action = 'release.outcome'
          AND detail->>'operationId' = 'op-3' GROUP BY 1 ORDER BY 1" | tr '\n' ' ')" = "APPLIED|1 REPLAYED|5 " ] \
  || die "op-3 was not recorded as one write and five replays"
[ "$(sql "SELECT regexp_replace(actor, '^.*#system:serviceaccount:$CNS:', ''), detail->>'code' FROM audit_log WHERE action = 'release.outcome'
          AND detail->>'code' = 'PERMISSION_DENIED' ORDER BY id" | tr '\n' ' ')" \
  = "t-viewer|PERMISSION_DENIED t-viewer|PERMISSION_DENIED o-admin|PERMISSION_DENIED " ] || die "the refused writes were not recorded"
# The kill in step 11 can fall before op-2's outcome, and then the reconciler has to complete it first.
closed=""
for _ in $(seq 1 50); do
  [ "$(sql "SELECT count(*) FROM (SELECT detail->>'attempt' FROM audit_log WHERE action LIKE 'release.%'
            GROUP BY 1 HAVING count(*) FILTER (WHERE action = 'release.outcome') <> 1) AS open")" = 0 ] && { closed=1; break; }
  sleep 3
done
[ -n "$closed" ] || die "a call has no completed record"
record every_call_recorded_once true

step "14. the API is killed between the write and its outcome"
run k -n "$CNS" scale deploy/control-api --replicas=1 || die "scale to one"
gone=""
for _ in $(seq 1 60); do
  [ "$(k -n "$CNS" get pods -l app=control-api -o name | wc -l)" = 1 ] && { gone=1; break; }
  sleep 1
done
[ -n "$gone" ] || die "the second API Pod did not go away"
forward
answers || die "the API does not answer after the scale down"
ready_at_generation "$RNS" "$NAME" || die "r2 never became Ready"
G6=$(generation)
# The outcome waits in the database, so the process is killed with the write done and the outcome not recorded.
sql "CREATE FUNCTION hold_outcome() RETURNS trigger LANGUAGE plpgsql AS \$\$ BEGIN PERFORM pg_sleep(8); RETURN NEW; END \$\$;
     CREATE TRIGGER hold_outcome BEFORE INSERT ON audit_log FOR EACH ROW WHEN (NEW.action = 'release.outcome')
     EXECUTE FUNCTION hold_outcome()" || die "hold the outcome"
BEFORE=$(restarts)
PID=$(api_pid) || die "find the API's process"
cli_at "$GRPC_PORT" "$WRITER" create "$RNS" "$NAME" lost "$R1" "$OBJ_UID" "$G6" op-4 > "$REC/op4-first.json" &
CALL=$!
SEEN=""
for _ in $(seq 1 200); do
  [ "$(generation)" -gt "$G6" ] && { SEEN=1; break; }
done
[ -n "$SEEN" ] || die "op-4 was never written: $(cat "$REC/op4-first.json")"
# The API answers a second after the write whether or not its record is there, so the answer is held on its way: the
# forwarder is stopped at once, and what it still carries is lost with the process behind it.
kill -STOP "$PF" || die "hold the answer"
crash "$PID"
CRASHED=$?
kill -CONT "$PF"
[ "$CRASHED" = 0 ] || die "kill the API"
wait "$CALL"
sql "DROP TRIGGER hold_outcome ON audit_log; DROP FUNCTION hold_outcome()" || die "release the outcome"
expect_refused UNAVAILABLE "$REC/op4-first.json"
[ "$(sql "SELECT string_agg(action, ' ' ORDER BY id) FROM audit_log WHERE detail->>'operationId' = 'op-4'")" = release.intent ] \
  || die "the killed call left more than its intent"
record killed_call_left_only_its_intent true
back_after "$BEFORE" || die "the API did not come back"
cli "$WRITER" create "$RNS" "$NAME" lost "$R1" "$OBJ_UID" "$G6" op-4 > "$REC/op4-retry.json"
[ "$(jq -r .generation "$REC/op4-retry.json")" = "$((G6 + 1))" ] || die "the retry of op-4 answered $(cat "$REC/op4-retry.json")"
[ "$(generation)" = "$((G6 + 1))" ] || die "op-4 was written twice"
record retry_after_a_lost_answer_wrote_once true

step "15. updates that did not land, and one that cannot be told"
ready_at_generation "$RNS" "$NAME" || die "r1 never became Ready"
sed -e "s/name: $NAME,/name: chat-edited,/" "$WORK/infd.yaml" > "$WORK/infd-edited.yaml"
k apply -f "$WORK/infd-edited.yaml" >>"$LOG" 2>&1 || die "apply the second InferenceDeployment"
run k -n "$RNS" label inferencedeployment chat-edited "$OWNER_LABEL=control-api" || die "label the second object"
ready_at_generation "$RNS" chat-edited || die "chat-edited never became Ready"
# Without its update right the API is refused with a 403, which is a fault to its caller and a definite answer to the log.
run k patch clusterrole "$ROLE" --type=json -p '[{"op":"replace","path":"/rules/0/verbs","value":["get"]}]' || die "take the right"
cli "$WRITER" create "$RNS" "$NAME" forbidden "$R2" > "$REC/forbidden.json"
run k patch clusterrole "$ROLE" --type=json -p '[{"op":"replace","path":"/rules/0/verbs","value":["get","update"]}]' || die "give it back"
expect_refused INTERNAL "$REC/forbidden.json"
[ "$(sql "SELECT detail->>'effect', detail->>'settledBy' FROM audit_log WHERE action = 'release.outcome'
          AND detail->'to'->>'releaseId' = 'forbidden'")" = "NOT_APPLIED|call" ] || die "the forbidden update was not recorded as refused"
record forbidden_update_recorded_at_once true
# A webhook nobody answers makes the apiserver fail the update with a 500, after which the API cannot know whether it
# was written.
cat > "$WORK/no-answer.yaml" <<EOF
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata: {name: no-answer}
webhooks:
  - name: no-answer.grpc-rehearse.lkhun9311.github.io
    clientConfig: {service: {name: no-answer, namespace: $RNS, path: /, port: 443}}
    rules: [{apiGroups: [platform.lkhun9311.github.io], apiVersions: [v1], operations: [UPDATE], resources: [inferencedeployments]}]
    failurePolicy: Fail
    sideEffects: None
    admissionReviewVersions: [v1]
    timeoutSeconds: 2
EOF
run k apply -f "$WORK/no-answer.yaml" || die "register the webhook nobody answers"
# The apiserver learns of a webhook a little after it is stored, so an update must fail before the calls are made.
failing=""
for _ in $(seq 1 30); do
  k -n "$RNS" label --overwrite inferencedeployment "$NAME" probe=x --dry-run=server >>"$LOG" 2>&1 || { failing=1; break; }
  sleep 1
done
[ -n "$failing" ] || die "the webhook nobody answers was never called"
cli "$WRITER" create "$RNS" "$NAME" refused "$R2" > "$REC/unsettled-refused.json"
cli "$WRITER" create "$RNS" chat-edited edited "$R2" > "$REC/unsettled-edited.json"
run k delete validatingwebhookconfiguration no-answer || die "remove the webhook"
expect_refused UNAVAILABLE "$REC/unsettled-refused.json"
expect_refused UNAVAILABLE "$REC/unsettled-edited.json"
edited=""
for _ in $(seq 1 30); do
  k -n "$RNS" patch inferencedeployment chat-edited --type=merge -p '{"spec":{"port":8091}}' >>"$LOG" 2>&1 && { edited=1; break; }
  sleep 1
done
[ -n "$edited" ] || die "edit the second object"

step "16. the reconciler completes the three open calls from the objects"
settled lost > "$REC/settled-lost.json" || die "the killed call was never settled"
settled refused > "$REC/settled-refused.json" || die "the refused update was never settled"
settled edited > "$REC/settled-edited.json" || die "the edited object's call was never settled"
[ "$(jq -r '[.effect, .seenAtGeneration, .code] | @csv' "$REC/settled-lost.json")" = "\"APPLIED\",$((G6 + 1))," ] \
  || die "the killed call was settled as $(cat "$REC/settled-lost.json")"
record killed_call_settled_as "$(jq .effect "$REC/settled-lost.json")"
[ "$(jq -r '.effect + " " + .code' "$REC/settled-refused.json")" = "NOT_APPLIED UNAVAILABLE" ] \
  || die "the refused update was settled as $(cat "$REC/settled-refused.json")"
record refused_update_settled_as "$(jq .effect "$REC/settled-refused.json")"
[ "$(jq -r .effect "$REC/settled-edited.json")" = UNDECIDABLE ] || die "the edited object's call was settled as $(cat "$REC/settled-edited.json")"
record edited_object_settled_as "$(jq .effect "$REC/settled-edited.json")"
[ "$(sql "SELECT count(*) FROM (SELECT detail->>'attempt' FROM audit_log WHERE action LIKE 'release.%'
          GROUP BY 1 HAVING count(*) FILTER (WHERE action = 'release.outcome') <> 1) AS open")" = 0 ] \
  || die "a call has no completed record, or more than one"
record every_call_completed_once true
sql "SELECT json_build_object('id', id, 'actor', actor, 'action', action, 'tenant', tenant_id, 'target', target_id, 'detail', detail)
     FROM audit_log WHERE action LIKE 'release.%' ORDER BY id" > "$REC/audit.jsonl" || die "read the audit log"

step "17. a token that has expired"
# Ten minutes of life, the 30 s the API allows the two clocks to differ, and a margin.
left=$((SHORT_MADE + 600 + 30 + 10 - $(date +%s)))
[ "$left" -le 0 ] || { log "  waiting $left s for the short token to expire"; sleep "$left"; }
refused_token UNAUTHENTICATED expired "$(cat "$WORK/token-short")"
cli "$READER" "${READ[@]}" > "$WORK/good.jsonl"
jq -e -s 'length > 0 and all(.[]; has("state"))' "$WORK/good.jsonl" >/dev/null || die "the good token is not accepted beside the expired one"
record expired_token_refused true

fi

step "18. verdict and cleanup"
# jq assembles the verdict, so the file is JSON by construction and each value keeps its own type.
(IFS=,; printf '{"target": "%s", "commit": "%s", %s}' "$TARGET" "$(git rev-parse HEAD)" "${RESULTS[*]}") \
  | jq . > "$REC/result.json" || die "result.json is not JSON"
cat "$REC/result.json" | tee -a "$LOG"
teardown
if [ "$CLEANUP_FAILED" != 0 ]; then
  log "FAILED at: cleanup, $CLEANUP_FAILED step(s) failed although every check passed"
  exit 1
fi
# Only an explicit "not listed" counts, so a kind that cannot list its clusters does not read as a deletion.
listed=0
ko_listed "$KIND_CLUSTER" 2>>"$LOG" || listed=$?
if [ "$listed" != 1 ]; then
  log "FAILED at: cluster $KIND_CLUSTER is still listed after teardown, or kind could not list (code $listed)"
  exit 1
fi
log "cluster $KIND_CLUSTER deleted"
log "PASS: $REC"
