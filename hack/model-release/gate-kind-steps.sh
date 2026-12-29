# shellcheck shell=bash
# The release gate on kind: sourced by grpc-rehearse-kind.sh in place of its own checks when STEPS=gate.
#
#   STEPS=gate bash hack/model-release/grpc-rehearse-kind.sh      writes .../grpc-runs/<run>-gate/
#
# The cluster, the API, the gateway, the tenant's key and a deployment that serves r1 are the rehearsal's own.
# From there one process, ReleaseGate, makes each release: it is started with an empty environment, so it has the
# API's address, a token, a CA and the tenant's key, and neither a kubeconfig nor a home directory to find one in.
# Kubectl sets the owner label before the gate starts and reads the cluster for comparison afterwards.
#
# What it checks, each written to result.json and each failing the script when false:
#   gate-pass      a candidate that every replica serves ends with exit 0, a READY message that names it, and no rollback
#   gate-fail      a candidate whose image cannot be pulled ends with exit 10, after a rollback that names the
#                  candidate's own generation and a READY message whose replicas serve what they served before
#   really-failed  the cluster itself, read while the gate waited, shows a Pod of the candidate that cannot pull its image
#   no-kubectl     no field of the object was written by kubectl after the first gate started
GATE_MAIN=io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseGateKt
R3="stub://profile/r3?tokens=8&ttft-ms=5&itl-ms=2"
# A tag nothing was ever built under, so the kubelet can neither find it on the node nor pull it.
BAD_IMAGE=benchharness:absent-$RUN

# gate LEG BUDGET ID URI [IMAGE]: one release through the gate; its lines go to gate-LEG.jsonl and its exit code is returned.
gate() {
  local leg=$1 budget=$2 id=$3 uri=$4 image=${5:-}
  echo "+ env -i RELEASE_GATE_RUN=$RUN-$leg RELEASE_GATE_CANDIDATE_SECONDS=$budget ${image:+RELEASE_GATE_IMAGE=$image }<java> $GATE_MAIN <api> $RNS $NAME $id $uri" \
    | tee -a "$LOG" >> "$REC/commands.txt"
  env -i RELEASE_CLI_TOKEN="$(token "$WRITER")" RELEASE_CLI_TENANT_KEY="$RELEASE_CLI_TENANT_KEY" \
    RELEASE_CLI_CA_FILE="$WORK/ca.crt" RELEASE_CLI_SERVER_NAME="$SERVER_NAME" RELEASE_GATE_RUN="$RUN-$leg" \
    RELEASE_GATE_BASELINE_SECONDS=120 RELEASE_GATE_CANDIDATE_SECONDS="$budget" RELEASE_GATE_RESTORE_SECONDS=180 \
    ${image:+RELEASE_GATE_IMAGE="$image"} \
    "$CLI_JAVA" -cp "$CLI_CP" "$GATE_MAIN" "127.0.0.1:$GRPC_PORT" "$RNS" "$NAME" "$id" "$uri" > "$REC/gate-$leg.jsonl" 2>>"$LOG"
}
# gate_has LEG FILTER [JQ ARGS...]: true when the leg's lines, read as one array, satisfy FILTER.
gate_has() {
  local leg=$1 filter=$2
  shift 2
  jq -e -s "$@" "$filter" "$REC/gate-$leg.jsonl" >/dev/null
}
# ready_serving STREAM URI: a READY message of that stream in which every replica says URI and has an image ID.
ready_serving() {
  # shellcheck disable=SC2016
  printf '%s' 'any(.[]; .stream == $s and .message.state == "ROLLOUT_STATE_READY"
    and (.message.served.replicas | length) == $n
    and all(.message.served.replicas[]; .matches and .storageUri == $u and .imageId != ""))'
}

step "G0. the owner label, set before the gate starts"
run k -n "$RNS" label inferencedeployment "$NAME" "$OWNER_LABEL=control-api" || die "label the object"
[ "$(generation)" = "$G1" ] || die "the owner label moved the generation"
# Field times have whole seconds, so the gate starts in a later second than the last kubectl write.
sleep 2
GATE_START=$(date -u +%Y-%m-%dT%H:%M:%SZ)
: > "$REC/commands.txt"

step "G1. a candidate every replica serves"
gate pass 300 r2 "$R2"
PASS_EXIT=$?
echo "exit $PASS_EXIT" >> "$REC/commands.txt"
[ "$PASS_EXIT" = 0 ] || die "the gate gave $PASS_EXIT for a good candidate: $(tail -1 "$REC/gate-pass.jsonl")"
gate_has pass '.[-1].gate.exit == 0' || die "the gate's last line does not say exit 0"
gate_has pass "$(ready_serving)" --arg s candidate --arg u "$R2" --argjson n "$REPLICAS" \
  || die "exit 0 without a READY message in which both replicas name r2"
gate_has pass 'any(.[]; has("rollback")) | not' || die "a rollback was sent for a candidate that passed"
GP=$(jq -r 'select(has("create")) | .create.generation' "$REC/gate-pass.jsonl")
[ "$GP" -gt "$G1" ] || die "the release's generation $GP is not above $G1"
[ "$(generation)" = "$GP" ] || die "the object is at generation $(generation), not at the release's $GP"
rendered "$RNS" "$NAME" "$R2" || die "the Deployment does not run r2"
record gate_pass_exit "$PASS_EXIT"
record gate_pass_ready_at_generation "$GP"
record gate_pass_messages "$(jq -s '[.[] | select(.stream == "candidate")] | length' "$REC/gate-pass.jsonl")"

step "G2. a candidate whose image cannot be pulled"
gate fail 90 r3 "$R3" "$BAD_IMAGE" &
GATE_PID=$!
# The cluster is read while the gate waits, so the failure the gate reports is also seen without the gate.
seen=""
for _ in $(seq 1 80); do
  kill -0 "$GATE_PID" 2>/dev/null || break
  if k -n "$RNS" get pods -o json 2>>"$LOG" | jq -e --arg i "$BAD_IMAGE" '[.items[] | select(.spec.containers[0].image == $i)
      | {pod: .metadata.name, image: .spec.containers[0].image, waiting: .status.containerStatuses[0].state.waiting.reason}
      | select(.waiting == "ErrImagePull" or .waiting == "ImagePullBackOff")] | select(length > 0)' \
      > "$WORK/candidate-pods.json" 2>>"$LOG"; then
    cp "$WORK/candidate-pods.json" "$REC/gate-fail-candidate-pods.json"
    seen=1
    break
  fi
  sleep 1
done
wait "$GATE_PID"
FAIL_EXIT=$?
echo "exit $FAIL_EXIT" >> "$REC/commands.txt"
[ -n "$seen" ] || die "no Pod of the candidate was seen failing to pull its image, so the failure is the gate's word alone"
record candidate_pod_could_not_pull_its_image true
[ "$FAIL_EXIT" = 10 ] || die "the gate gave $FAIL_EXIT for a bad candidate, not 10: $(tail -1 "$REC/gate-fail.jsonl")"
gate_has fail '.[-1].gate.exit == 10' || die "the gate's last line does not say exit 10"
gate_has fail 'any(.[]; .stream == "candidate" and .message.state == "ROLLOUT_STATE_READY") | not' \
  || die "the bad candidate was READY at some point"
gate_has fail 'any(.[]; .step == "verdict" and .verdict == "FAIL")' || die "the verdict is not FAIL"
GF=$(jq -r 'select(has("create")) | .create.generation' "$REC/gate-fail.jsonl")
GR=$(jq -r 'select(has("rollback")) | .rollback.generation' "$REC/gate-fail.jsonl")
[ "$GF" -gt "$GP" ] || die "the bad release's generation $GF is not above $GP"
[ "$GR" -gt "$GF" ] || die "the rollback's generation $GR is not above $GF"
gate_has fail 'any(.[]; .step == "rollback" and .generation == $g)' --argjson g "$GF" \
  || die "the rollback did not name the candidate's generation $GF"
gate_has fail "$(ready_serving)"' and any(.[]; .stream == "restore" and .message.state == "ROLLOUT_STATE_READY" and .message.targetGeneration == $g)' \
  --arg s restore --arg u "$R2" --argjson n "$REPLICAS" --arg g "$GR" \
  || die "exit 10 without a READY message of generation $GR in which both replicas name r2"
[ "$(generation)" = "$GR" ] || die "the object is at generation $(generation), not at the rollback's $GR"
rendered "$RNS" "$NAME" "$R2" || die "the Deployment does not run r2 after the restore"
[ "$(k -n "$RNS" get deploy "$NAME" -o jsonpath='{.spec.template.spec.containers[0].image}')" = "$STUB_IMAGE" ] \
  || die "the Deployment does not run the image it ran before the bad candidate"
record gate_fail_exit "$FAIL_EXIT"
record gate_fail_restored_at_generation "$GR"
record gate_fail_messages "$(jq -s '[.[] | select(.stream == "candidate" or .stream == "restore")] | length' "$REC/gate-fail.jsonl")"

step "G3. nothing was written with kubectl after the gate started"
infd "$RNS" "$NAME" | jq '[.metadata.managedFields[] | {manager, operation, time, subresource}]' > "$REC/gate-managed-fields.json" \
  || die "read the object's field managers"
jq -e --arg t "$GATE_START" 'length > 0 and all(.[] | select(.manager | startswith("kubectl")); .time < $t)
  and any(.[]; (.manager | startswith("kubectl") | not) and .subresource == null and .time >= $t)' \
  "$REC/gate-managed-fields.json" >/dev/null \
  || die "a kubectl write is dated after the gate started at $GATE_START, or no other writer is: $(jq -c . "$REC/gate-managed-fields.json")"
record no_kubectl_write_after_the_gate_started true
