# shellcheck shell=bash
# The gateway HA runner's health gate, kept apart from rehearse-kind.sh so a test can source it with fake k and cx.
#
# The caller defines k (kubectl on the study's context), cx (exec in the client Pod), log, die and host_ms, and sets
# OUT, WORK, NS, SNS, REPLICAS, GW_URL, DIRECT_URL, GATE_RATE, GATE_STEP, GATE_TRIES and GATE_SETTLE_S.
# Nothing here calls set, cd or trap; those belong to the caller.

# pods_json TARGET prints the Pods the target serves from: the gateway arm's, or the direct stub's.
pods_json() {
  if [ "$1" = direct ]; then
    k -n "$SNS" get pods -l app.kubernetes.io/instance=stub -o json 2>>"$LOG"
  else
    k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o json 2>>"$LOG"
  fi
}

# POD_SUMMARY_JQ turns pods_json into {pods: {name: {uid, container, restarts, ready, waiting, terminating, last_reason,
# last_exit}}}.
# last_reason is why the container last ended, such as OOMKilled, which is how a restart under load is told apart.
POD_SUMMARY_JQ='{pods: ([.items[] | {key: .metadata.name, value: {
    uid: .metadata.uid,
    container: ([.status.containerStatuses[]?.containerID // empty] | first // null),
    restarts: ([.status.containerStatuses[]?.restartCount] | add // 0),
    ready: ([.status.containerStatuses[]?.ready] | (length > 0 and all)),
    waiting: ([.status.containerStatuses[]?.state.waiting.reason // empty] | first // null),
    terminating: (.metadata.deletionTimestamp != null),
    last_reason: ([.status.containerStatuses[]?.lastState.terminated.reason // empty] | first // null),
    last_exit: ([.status.containerStatuses[]?.lastState.terminated.exitCode // empty] | first // null)}}]
  | from_entries)}'
pod_summary() { jq -c "$POD_SUMMARY_JQ"; }
# PODS_OK_JQ reads pod_summary's output with $want, the Pods the arm should have, and is true only when all are healthy.
PODS_OK_JQ='(.pods | length) == $want and ([.pods[] | .ready and .waiting == null and (.terminating | not)] | all)'

# endpoints_ready TARGET prints how many ready endpoints the target's Service has.
endpoints_ready() {
  local ns=$NS svc=gwha-gateway
  if [ "$1" = direct ]; then ns=$SNS; svc=stub; fi
  k -n "$ns" get endpointslices -l "kubernetes.io/service-name=$svc" \
    -o jsonpath='{range .items[*].endpoints[?(@.conditions.ready==true)]}x{end}' 2>>"$LOG" | wc -c | tr -d ' '
}

# health_gate NAME TARGET records in runs/NAME.gate.json whether the arm was healthy before the run, and returns 0 if so.
# Healthy is the expected number of Pods, every one Ready and none waiting or terminating, the same number of ready
# endpoints before and after a probe, the same Pods and restart counts before and after it, and a probe on a fresh
# connection per request that completed every request.
# A run started on an arm still failing from the run before measures that failure; on 2026-12-12 two as-is pod-kill
# runs began while a gateway restarted under the preceding ramp had not recovered, and every baseline request failed.
health_gate() {
  local name=$1 target=$2 want url key attempts="" i pods pods2 ok=false perr pn ep1 ep2 pods_ok stable
  local probe=$WORK/gate-$1.jsonl
  if [ "$target" = direct ]; then want=2; url=$DIRECT_URL; key=""; else want=$REPLICAS; url=$GW_URL; key=key-load; fi
  for i in $(seq 1 "$GATE_TRIES"); do
    pods=$(pods_json "$target" | pod_summary)
    # An unreadable Pod list is recorded as no Pods, which fails the gate rather than passing it.
    [ -n "$pods" ] || pods='{"pods":{}}'
    pods_ok=$(jq --argjson want "$want" "$PODS_OK_JQ" <<<"$pods")
    ep1=$(endpoints_ready "$target")
    pn=0; perr=-1; ep2=-1; stable=false
    if [ "$pods_ok" = true ] && [ "$ep1" = "$want" ]; then
      rm -f "$probe"
      if cx "${LOADGEN:-/tmp/loadgen}" -url "$url" ${key:+-key "$key"} -model stub -rates "$GATE_RATE" -step "$GATE_STEP" \
        -timeout 10s -fresh-conns -out /tmp/runs/gate.jsonl >>"$LOG" 2>&1 &&
        k -n "$NS" cp gwha-client:/tmp/runs/gate.jsonl "$probe" >>"$LOG" 2>&1; then
        pn=$(jq -s 'length' "$probe" 2>>"$LOG") || pn=0
        perr=$(jq -s '[.[] | select(.outcome != "completed")] | length' "$probe" 2>>"$LOG") || perr=-1
      fi
      ep2=$(endpoints_ready "$target")
      pods2=$(pods_json "$target" | pod_summary)
      # A Pod that restarted or was replaced during the probe is not a settled arm, even if the probe passed.
      stable=$(jq -n --argjson a "$pods" --argjson b "${pods2:-"{\"pods\":{}}"}" \
        '($a.pods | map_values({uid, restarts})) == ($b.pods | map_values({uid, restarts}))')
    fi
    attempts="$attempts$(jq -nc --argjson at "$(host_ms)" --argjson p "$pods_ok" --argjson n "$pn" --argjson e "$perr" \
      --arg ep1 "$ep1" --arg ep2 "$ep2" --argjson s "$stable" \
      '{host_ms: $at, pods_ok: $p, endpoints_before: $ep1, endpoints_after: $ep2, pods_stable: $s, probe_n: $n,
        probe_errors: $e}'),"
    if [ "$pods_ok" = true ] && [ "$ep1" = "$want" ] && [ "$ep2" = "$want" ] && [ "$stable" = true ] &&
      [ "$perr" = 0 ] && [ "$pn" -gt 0 ]; then
      ok=true
      break
    fi
    sleep "$GATE_SETTLE_S"
  done
  jq -n --argjson ok "$ok" --argjson attempts "[${attempts%,}]" --argjson p "$pods" \
    '{ok: $ok, attempts: $attempts, pods: $p.pods}' >"$OUT/runs/$name.gate.json" || die "gate record $name"
  [ "$ok" = true ]
}

# previous_logs NAME PHASE saves each gateway container's previous log, which exists only after a restart.
# A container that never restarted has none, and kubectl's refusal is kept as the file's content so its absence is seen.
previous_logs() {
  local name=$1 phase=$2 p
  for p in $(k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o name 2>>"$LOG"); do
    k -n "$NS" logs --previous "$p" >"$OUT/runs/$name.${p#pod/}.previous-$phase.log" 2>&1 || true
  done
}

# gated NAME TARGET FN [ARGS...] runs FN only after the arm passes its health gate, and records the Pods after it.
# A failed gate skips the run rather than stopping the study, and the scorer refuses the run with the gate's reason.
gated() {
  local name=$1 target=$2
  shift 2
  if ! health_gate "$name" "$target"; then
    log "  $name: skipped, the arm failed its health gate (runs/$name.gate.json)"
    return 0
  fi
  local rc=0
  "$@" || rc=$?
  pods_json "$target" | pod_summary >"$OUT/runs/$name.pods-after.json" || die "pod record $name"
  # The drill's own status is returned, not the Pod record's, so a drill that failed to run is not counted as run.
  return "$rc"
}

# RUN_LABEL_KEY marks every cluster-scoped object one run creates with that run's own id.
# The study label is shared by every run of the study, so deleting by it would remove another run's objects, or ones
# an operator made by hand, on a cluster this run does not own.
RUN_LABEL_KEY=gwha.lkhun9311.github.io/run

# pod_state POD UID prints present while the Pod with that uid exists, gone once it does not, and unknown when the
# API could not say.
# A failed read is not a disappearance: a kill counted as done on an API error would date a fault that never happened.
pod_state() {
  local out rc
  out=$(k -n "$NS" get "$1" -o jsonpath='{.metadata.uid}' 2>&1)
  rc=$?
  if [ "$rc" = 0 ]; then
    if [ "$out" = "$2" ]; then echo present; else echo gone; fi
  elif grep -q NotFound <<<"$out"; then
    echo gone
  else
    echo "pod_state $1: $out" >>"$LOG"
    echo unknown
  fi
}

# claim_cluster_scoped FILE RUN_ID returns 0 when every cluster-scoped object in FILE is absent or already this run's.
# Applying over an object another run or an operator made would adopt it, and the teardown would then delete it.
claim_cluster_scoped() {
  local f=$1 id=$2 list o owner rc
  list=$(k create --dry-run=client -o json -f "$f" 2>>"$LOG" |
    jq -r '(.items // [.])[] | select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding" or .kind == "GPUQuotaPolicy")
      | "\(.kind)/\(.metadata.name)"') || { echo "could not list the cluster-scoped objects in $f"; return 1; }
  for o in $list; do
    owner=$(k get "$o" -o "jsonpath={.metadata.labels.gwha\.lkhun9311\.github\.io/run}" 2>&1)
    rc=$?
    if [ "$rc" = 0 ]; then
      [ "$owner" = "$id" ] || { echo "$o already exists and this run did not create it"; return 1; }
    elif ! grep -q NotFound <<<"$owner"; then
      echo "could not read $o: $owner"
      return 1
    fi
  done
}
