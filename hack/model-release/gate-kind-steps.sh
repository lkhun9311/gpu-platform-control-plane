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
#   audit          the API's own log has the three writes as applied, each under its operation ID and its expected generation
#   no-kubectl     no field manager of kubectl on the object is dated after the first gate started, and the API's is
GATE_MAIN=io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseGateKt
R3="stub://profile/r3?tokens=8&ttft-ms=5&itl-ms=2"
# A tag nothing was ever built under, so the kubelet can neither find it on the node nor pull it.
BAD_IMAGE=benchharness:absent-$RUN

# gate_command LEG BUDGET ID URI [IMAGE]: sets GATE to the command of one release through the gate, and records it.
# The command is run by its caller and not from here, so that started in the background its process ID is the
# client's own and a signal reaches the client and not a shell around it.
gate_command() {
  local leg=$1 budget=$2 id=$3 uri=$4 image=${5:-}
  echo "+ env -i RELEASE_GATE_RUN=$RUN-$leg RELEASE_GATE_CANDIDATE_SECONDS=$budget ${image:+RELEASE_GATE_IMAGE=$image }<java> $GATE_MAIN <api> $RNS $NAME $id $uri" \
    | tee -a "$LOG" >> "$REC/commands.txt"
  GATE=(env -i "RELEASE_CLI_TOKEN=$(token "$WRITER")" "RELEASE_CLI_TENANT_KEY=$RELEASE_CLI_TENANT_KEY"
    "RELEASE_CLI_CA_FILE=$WORK/ca.crt" "RELEASE_CLI_SERVER_NAME=$SERVER_NAME" "RELEASE_GATE_RUN=$RUN-$leg"
    RELEASE_GATE_BASELINE_SECONDS=120 "RELEASE_GATE_CANDIDATE_SECONDS=$budget" RELEASE_GATE_RESTORE_SECONDS=180)
  [ -z "$image" ] || GATE+=("RELEASE_GATE_IMAGE=$image")
  GATE+=("$CLI_JAVA" -cp "$CLI_CP" "$GATE_MAIN" "127.0.0.1:$GRPC_PORT" "$RNS" "$NAME" "$id" "$uri")
}
# answered LEG WRITE: the generation the leg's create or rollback answered; a refusal that was sent again has none.
answered() {
  jq -r -s --arg w "$2" '[.[] | select(has($w)) | .[$w].generation | select(. != null)] | if length == 1 then .[0] else "none" end' \
    "$REC/gate-$1.jsonl"
}
# gate_has LEG FILTER [JQ ARGS...]: true when the leg's lines, read as one array, satisfy FILTER.
gate_has() {
  local leg=$1 filter=$2
  shift 2
  jq -e -s "$@" "$filter" "$REC/gate-$leg.jsonl" >/dev/null
}
# ready_serving LEG STREAM URI GENERATION: one READY message of that stream, for this object at GENERATION, in which
# each of the replicas is another Pod, says URI and has an image ID.
ready_serving() {
  gate_has "$1" 'any(.[]; .stream == $s and .message.state == "ROLLOUT_STATE_READY"
    and .message.uid == $uid and .message.targetGeneration == $g and .message.observedGeneration == $g
    and (.message.served.replicas | map(.podUid) | unique | length) == $n
    and all(.message.served.replicas[]; .matches and .storageUri == $u and (.imageId // "") != "" and (.podUid // "") != ""))' \
    --arg s "$2" --arg u "$3" --arg g "$4" --arg uid "$OBJECT_UID" --argjson n "$REPLICAS"
}

step "G0. the owner label, set before the gate starts"
run k -n "$RNS" label inferencedeployment "$NAME" "$OWNER_LABEL=control-api" || die "label the object"
[ "$(generation)" = "$G1" ] || die "the owner label moved the generation"
# Field times have whole seconds, so the gate starts in a later second than the last kubectl write.
sleep 2
GATE_START=$(date -u +%Y-%m-%dT%H:%M:%SZ)
OBJECT_UID=$(infd "$RNS" "$NAME" | jq -r .metadata.uid)
[ -n "$OBJECT_UID" ] && [ "$OBJECT_UID" != null ] || die "read the object's UID"
: > "$REC/commands.txt"

step "G1. a candidate every replica serves"
gate_command pass 300 r2 "$R2"
# Started in the background and waited for, as the leg below is, so a signal to this script is handled while the gate
# runs and teardown signals the gate.
"${GATE[@]}" > "$REC/gate-pass.jsonl" 2>>"$LOG" &
PFS=("$!")
wait "${PFS[0]}"
PASS_EXIT=$?
PFS=()
echo "exit $PASS_EXIT" >> "$REC/commands.txt"
[ "$PASS_EXIT" = 0 ] || die "the gate gave $PASS_EXIT for a good candidate: $(tail -1 "$REC/gate-pass.jsonl")"
gate_has pass '.[-1].gate.exit == 0' || die "the gate's last line does not say exit 0"
GP=$(answered pass create)
[ "$GP" != none ] && [ "$GP" -gt "$G1" ] || die "the release's generation $GP is not above $G1"
ready_serving pass candidate "$R2" "$GP" || die "exit 0 without a READY message of generation $GP in which both replicas name r2"
gate_has pass 'any(.[]; has("rollback") or .step == "rollback") | not' || die "a rollback was sent for a candidate that passed"
[ "$(generation)" = "$GP" ] || die "the object is at generation $(generation), not at the release's $GP"
rendered "$RNS" "$NAME" "$R2" || die "the Deployment does not run r2"
record gate_pass_exit "$PASS_EXIT"
record gate_pass_ready_at_generation "$GP"
record gate_pass_messages "$(jq -s '[.[] | select(.stream == "candidate")] | length' "$REC/gate-pass.jsonl")"

step "G2. a candidate whose image cannot be pulled"
gate_command fail 90 r3 "$R3" "$BAD_IMAGE"
"${GATE[@]}" > "$REC/gate-fail.jsonl" 2>>"$LOG" &
GATE_PID=$!
# Teardown stops what this array names, so a run that is interrupted here signals the gate, which then ends itself.
PFS=("$GATE_PID")
# The cluster is read while the gate waits, so the failure the gate reports is also seen without the gate.
seen=""
for _ in $(seq 1 80); do
  kill -0 "$GATE_PID" 2>/dev/null || break
  if k --request-timeout=10s -n "$RNS" get pods -o json 2>>"$LOG" | jq -e --arg i "$BAD_IMAGE" '[.items[] | select(.spec.containers[0].image == $i)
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
PFS=()
echo "exit $FAIL_EXIT" >> "$REC/commands.txt"
[ -n "$seen" ] || die "no Pod of the candidate was seen failing to pull its image, so the failure is the gate's word alone"
record candidate_pod_could_not_pull_its_image true
[ "$FAIL_EXIT" = 10 ] || die "the gate gave $FAIL_EXIT for a bad candidate, not 10: $(tail -1 "$REC/gate-fail.jsonl")"
gate_has fail '.[-1].gate.exit == 10' || die "the gate's last line does not say exit 10"
gate_has fail 'any(.[]; .stream == "candidate" and .message.state == "ROLLOUT_STATE_READY") | not' \
  || die "the bad candidate was READY at some point"
gate_has fail 'any(.[]; .step == "verdict" and .verdict == "FAIL")' || die "the verdict is not FAIL"
GF=$(answered fail create)
GR=$(answered fail rollback)
[ "$GF" != none ] && [ "$GF" -gt "$GP" ] || die "the bad release's generation $GF is not above $GP"
[ "$GR" != none ] && [ "$GR" -gt "$GF" ] || die "the rollback's generation $GR is not above $GF"
ready_serving fail restore "$R2" "$GR" || die "exit 10 without a READY message of generation $GR in which both replicas name r2"
# The failure must be one the gate read from the candidate's own stream, and not one it could have reported unasked.
gate_has fail 'any(.[]; .stream == "candidate" and .message.uid == $uid and .message.targetGeneration == $g
    and (.message.state | IN("ROLLOUT_STATE_PROGRESSING", "ROLLOUT_STATE_PENDING", "ROLLOUT_STATE_FAILED", "ROLLOUT_STATE_NOT_OBSERVED", "ROLLOUT_STATE_SERVED_MISMATCH")))' \
  --arg g "$GF" --arg uid "$OBJECT_UID" || die "the gate reported a failure without a message of generation $GF that shows one"
# What each replica said before the candidate and after the restore, the image ID included, which a tag does not fix.
gate_has fail '
  def said(s): [.[] | select(.stream == s and .message.state == "ROLLOUT_STATE_READY")] | last
    | [.message.served.replicas[] | [.storageUri, .modelRevision, .image, .imageId]] | unique;
  said("baseline") == said("restore") and (said("baseline") | length) > 0' \
  || die "the replicas do not say after the restore what they said at the baseline"
record restored_replicas_say_what_the_baseline_said true
[ "$(generation)" = "$GR" ] || die "the object is at generation $(generation), not at the rollback's $GR"
rendered "$RNS" "$NAME" "$R2" || die "the Deployment does not run r2 after the restore"
[ "$(k -n "$RNS" get deploy "$NAME" -o jsonpath='{.spec.template.spec.containers[0].image}')" = "$STUB_IMAGE" ] \
  || die "the Deployment does not run the image it ran before the bad candidate"
record gate_fail_exit "$FAIL_EXIT"
record gate_fail_restored_at_generation "$GR"
record gate_fail_messages "$(jq -s '[.[] | select(.stream == "candidate" or .stream == "restore")] | length' "$REC/gate-fail.jsonl")"

step "G3. the API's own record of the three writes"
# The gate's lines are its own word for what it sent, and this is the server's.
sql "SELECT json_build_object('actor', regexp_replace(actor, '^.*:', ''), 'kind', detail->>'kind', 'effect', detail->>'effect',
       'code', detail->>'code', 'operationId', detail->>'operationId', 'expectedGeneration', (detail->>'expectedGeneration')::bigint)
     FROM audit_log WHERE action = 'release.outcome' ORDER BY id" > "$REC/gate-audit.jsonl" || die "read the audit log"
jq -e -s --arg w "$WRITER" --arg run "$RUN" --argjson g1 "$G1" --argjson gp "$GP" --argjson gf "$GF" '
  [.[] | select(.effect == "APPLIED") | [.actor, .kind, .operationId, .expectedGeneration]] == [
    [$w, "CREATE", $run + "-pass-create", $g1],
    [$w, "CREATE", $run + "-fail-create", $gp],
    [$w, "ROLLBACK", $run + "-fail-rollback", $gf]]' "$REC/gate-audit.jsonl" >/dev/null \
  || die "the audit log does not have the three writes as sent: $(jq -c . "$REC/gate-audit.jsonl" | tr '\n' ' ')"
record audit_has_the_three_guarded_writes true

step "G4. no field manager of kubectl is dated after the gate started"
# This reads who owns fields now and not every write there was; that the gate cannot use kubectl rests on its empty environment.
# kubectl leaves the field managers out unless it is asked for them.
k --request-timeout=20s -n "$RNS" get inferencedeployment "$NAME" -o json --show-managed-fields | jq '[.metadata.managedFields[] | {manager, operation, time, subresource}]' > "$REC/gate-managed-fields.json" \
  || die "read the object's field managers"
jq -e --arg t "$GATE_START" 'length > 0 and all(.[] | select(.manager | startswith("kubectl")); .time < $t)
  and any(.[]; (.manager | startswith("kubectl") | not) and .subresource == null and .time >= $t)' \
  "$REC/gate-managed-fields.json" >/dev/null \
  || die "a kubectl write is dated after the gate started at $GATE_START, or no other writer is: $(jq -c . "$REC/gate-managed-fields.json")"
record no_kubectl_field_manager_dated_after_the_gate_started true
