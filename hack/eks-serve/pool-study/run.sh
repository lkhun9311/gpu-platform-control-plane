#!/usr/bin/env bash
# Runs the pooled-against-dedicated study's six cells on two GPU nodes: one card per tenant against both tenants on both
# cards, the GPU-hours-saved study's three frozen traces, real vLLM behind the platform gateway.
#
# The registration is docs/superpowers/specs/2026-12-12-pooled-vs-dedicated-registration.md; score_pool.py reads what
# this writes.
# It is called by hack/eks-serve/gpu-case/run.sh in its `pool` phase (STUDY=gpucase GPUCASE_PHASES=pool), inside the
# armed session once both GPU nodes are qualified, and by rehearse-kind.sh against stub engines.
# It buys nothing and destroys nothing.
#
# Environment:
#   CONTEXT          kube context (required; never guessed)
#   EXDIR            the session's evidence directory (required); the study writes under $EXDIR/pool-study
#   STUDY_DEADLINE   epoch seconds by which the session must begin its teardown (required)
#   GW_NS            default gpu-platform-control-plane-system
#   WAIT_ENGINE      seconds two fresh engines may take inside a cell (default 900)
#   FIRST_START      seconds for the first start of two engines, before any cell (default 1500)
#   TEARDOWN_RESERVE seconds kept free before STUDY_DEADLINE (default 2400)
#   STUDY_REHEARSAL  set to 1 only by rehearse-kind.sh, which then moves the stub engines and the policies itself
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
# `run.sh preflight` runs only the checks that need no cluster, so the session can run them before it buys the cards.
[[ "${1:-}" == preflight ]] ||
  : "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}" "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
GW_NS="${GW_NS:-gpu-platform-control-plane-system}"
WAIT_ENGINE="${WAIT_ENGINE:-900}"
FIRST_START="${FIRST_START:-1500}"
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-2400}"
STUDY_REHEARSAL="${STUDY_REHEARSAL:-}"
STUDY_ID=pooled-vs-dedicated-2026-12-12
DIAG="$REPO/hack/eks-serve/holdcap-study/diagnostic"
COLLECTOR_NS=pool-study-collector
# The CPU request is the one the session's P4 gate checks before it buys the GPUs, from the same file.
# shellcheck source=hack/eks-serve/prefix-route-study/collector.env
. "$REPO/hack/eks-serve/prefix-route-study/collector.env"
# shellcheck source=hack/eks-serve/harness-bin.sh
. "$REPO/hack/eks-serve/harness-bin.sh"
COLLECTOR_IMAGE="busybox@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"
SEEDS=(851 852 853)
ARMS="Dedicated2 Pooled2"
# The registration's order, sha256("<seed>/<arm>") ascending; the computed one is compared with it before anything runs.
REGISTERED_ORDER="851:Dedicated2 851:Pooled2 852:Pooled2 852:Dedicated2 853:Dedicated2 853:Pooled2"

order() {
  local seed=$1 arm
  for arm in $ARMS; do printf '%s %s\n' "$(printf '%s/%s' "$seed" "$arm" | sha256sum | cut -d' ' -f1)" "$arm"; done |
    sort | cut -d' ' -f2
}

# pool_preflight: the frozen traces match their digests and the computed arm order is the registered one, or the reason.
pool_preflight() {
  local computed="" seed arm
  (cd "$DIAG" && sha256sum -c --quiet SHA256SUMS) >/dev/null 2>&1 || {
    echo "the diagnostic traces do not match their SHA256SUMS"
    return 1
  }
  for seed in "${SEEDS[@]}"; do for arm in $(order "$seed"); do computed+="$seed:$arm "; done; done
  [[ "${computed% }" == "$REGISTERED_ORDER" ]] || {
    echo "the computed order '$computed' is not the registered '$REGISTERED_ORDER'"
    return 1
  }
  echo "the traces match their SHA256SUMS and the arm order is the registered one"
}
if [[ "${1:-}" == preflight ]]; then
  pool_preflight
  exit
fi
# Which engines each arm runs, and which namespace each tenant's policy names under it.
declare -A ARM_ENGINES=([Dedicated2]="pool-premium/qwen-premium pool-contender/qwen-contender" [Pooled2]="pool-shared/qwen-a pool-shared/qwen-b")
declare -A ARM_PREMIUM_NS=([Dedicated2]=pool-premium [Pooled2]=pool-shared)
declare -A ARM_CONTENDER_NS=([Dedicated2]=pool-contender [Pooled2]=pool-shared)
ALL_ENGINES="pool-premium/qwen-premium pool-contender/qwen-contender pool-shared/qwen-a pool-shared/qwen-b"
# A cell: two fresh engines (ready 158 to 174 s after the cell began in the GPU-hours-saved session, one engine each),
# about 420 s of replay, the idle waits and the export; that session's cells took 638 to 654 s against 1,200.
CELL_BUDGET=1200
CELL_AFTER_FRESH=800
# A stop's cancel of the replay probes and signals it for at most CANCEL_S, each call bounded by `within`.
# The longest stop is a failed cell's whose replay ignores its signal and whose live rows cannot be copied out:
# the cancel (CANCEL_S, one 31 s probe round past it, a 60 s copy), the cell's two 60 s copies, six 30 s reads of the
# failure state and the stop's 60 s copy, about 540 s inside the 600 s teardown reserve the session passes.
# A cancel that deletes the collector skips the copies after it, since nothing is left to copy.
# The earlier 30 attempts of two calls of up to 30 s each could spend half an hour on a stalled API.
CANCEL_S=90
OUT="$EXDIR/pool-study"
mkdir -p "$OUT"
if [[ -n "$(ls -A "$OUT" 2>/dev/null)" ]]; then
  echo "refusing $OUT: it already holds an earlier attempt's files, and every attempt is kept" >&2
  exit 1
fi
mkdir -p "$OUT/cells"
printf '%s\n' "$STUDY_ID" >"$OUT/study-id.txt"

# CALL_END is the wall-clock second no cluster call may run past, and K_CAP the longest one call may take.
# kubectl's --request-timeout bounds one request, not a stalled exec, cp or watch stream, so k kills the call itself.
# Work outside a cell ends by the teardown reserve, a cell's work by the cell's end, and a stop's by STUDY_DEADLINE.
CALL_END=$((STUDY_DEADLINE - TEARDOWN_RESERVE))
K_CAP=300
export CALL_END K_CAP
k() {
  local b=$((CALL_END - $(date +%s)))
  ((b > K_CAP)) && b=$K_CAP
  if ((b <= 0)); then
    echo "k: no time left before $CALL_END for: $*" >&2
    return 124
  fi
  # The one timeout that owns kubectl: in the caller's process group, and killed 3 s after a TERM it ignores.
  # --request-timeout, measured with kubectl v1.36.3 on kind at 5 s: it does not cut an exec, busy or silent, or a
  # port-forward, and wait --for=condition and --for=delete keep their own --timeout, but logs -f is cut at it.
  # So nothing follows logs through k, and check-bounded-calls.sh refuses a call that would.
  timeout --foreground -k 3 "$b" kubectl --context "$CONTEXT" --request-timeout=30s "$@"
}
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" "$*" | tee -a "$OUT/run.log"; }
# stop_sampler ends the cell's background sampler, if one runs, after its current sample, and waits for it.
# A sampler left running on a TERM or an unexpected error would keep calling kubectl after teardown and append samples
# while the stopped run is scored.
stop_sampler() {
  [[ -n "${SAMPLER:-}" ]] || return 0
  touch "$D/.stop-sampling"
  wait "$SAMPLER" || true
  rm -f "$D/.stop-sampling"
  SAMPLER=""
}
# within SECS ARGS... runs k ARGS with its cap lowered to SECS, so k's own timeout ends the kubectl after SECS.
# A second timeout around k would kill only the shell, and leave the kubectl running and holding its output open.
within() {
  local secs=$1
  shift
  ((secs < K_CAP)) || secs=$K_CAP
  K_CAP=$secs k "$@"
}
# save_live_rows copies the cell's live rows out of the collector as live-raw.partial.jsonl, when a replay was started.
# The replay appends each request's row there as it ends and writes raw.jsonl only when it finishes, so a replay cut short
# leaves its completed requests only in the live file, and the collector is deleted after the study.
# The partial name keeps every reader of raw.jsonl from counting these rows as a cell's.
# A copy that fails leaves an earlier one in place rather than an empty file.
save_live_rows() {
  [[ -n "${REPLAY_NAME:-}" ]] || return 0
  if within 60 -n "$COLLECTOR_NS" cp "collector:/study/live-raw-$REPLAY_NAME.jsonl" "$D/.live-raw.copy" >>"$OUT/run.log" 2>&1 &&
    [[ -s "$D/.live-raw.copy" ]]; then
    # A copy that is not renamed is not saved, so it fails like one that never arrived.
    mv "$D/.live-raw.copy" "$D/live-raw.partial.jsonl" && return 0
    rm -f "$D/.live-raw.copy"
    log "could not rename the copy of live-raw-$REPLAY_NAME.jsonl"
    return 1
  else
    rm -f "$D/.live-raw.copy"
    log "could not copy live-raw-$REPLAY_NAME.jsonl out of the collector"
    return 1
  fi
}
# cancel_replay ends the cell's replay in the collector, if one was started, and waits until none runs there.
# The replay runs under nohup, so a runner that stops without this leaves it sending the cell's requests, with the
# premium tenant's key, into whatever phase runs next.
# The pattern's bracket keeps pgrep from matching the shell that runs it.
# It returns 0 once the replay is confirmed stopped, and 2 when it outlived every signal, with the collector kept.
# Deleting the collector would end such a replay, but would also take every row it wrote after the copy below, so the
# collector stays for the GPU case, whose export confirms the replay stopped before its final copy or marks it PARTIAL.
cancel_replay() {
  [[ "${REPLAY_STARTED:-0}" == 1 ]] || return 0
  local probe="command -v pgrep >/dev/null || exit 2; pgrep -f '[b]enchharness replay' >/dev/null && echo running || echo stopped"
  local deadline=$((SECONDS + CANCEL_S)) sig
  while ((SECONDS < deadline)); do
    # Only an explicit "stopped" counts, so a collector without pgrep or an exec that fails is never read as no replay.
    if [[ "$(within 15 -n "$COLLECTOR_NS" exec collector -- sh -c "$probe" 2>>"$OUT/run.log")" == stopped ]]; then
      REPLAY_STARTED=0
      return 0
    fi
    # TERM first lets the replay end its rows cleanly; KILL in the second half ends one that ignores TERM.
    sig=TERM
    ((deadline - SECONDS < CANCEL_S / 2)) && sig=KILL
    within 15 -n "$COLLECTOR_NS" exec collector -- pkill "-$sig" -f '[b]enchharness replay' >>"$OUT/run.log" 2>&1 || true
    sleep 1
  done
  save_live_rows || log "the live rows could not be copied out; they stay in the kept collector"
  [[ -e "$D/cell.json" ]] && python3 -c 'import json,sys
d = json.load(open(sys.argv[1]))
if not str(d.get("outcome", "")).startswith("failed"):
    d["outcome"] = "failed: the replay outlived its signals, so the collector was kept with it"
json.dump(d, open(sys.argv[1], "w"), indent=1, sort_keys=True)' "$D/cell.json"
  # Marked so the stop after a fail_cell says so too, rather than spending another CANCEL_S on the same replay.
  REPLAY_STARTED=0
  REPLAY_KEPT=1
  return 2
}
stop() {
  CALL_END=$STUDY_DEADLINE
  log "STOP: $*"
  stop_sampler
  local why="$*" rc=0
  cancel_replay || rc=$?
  [[ "${REPLAY_KEPT:-}" == 1 ]] && rc=2
  case "$rc" in
    2) why+="; the replay outlived its signals, so the collector was kept with the replay in it for the GPU case's export" ;;
  esac
  save_live_rows || true
  printf '%s\n' "$why" >"$OUT/STOPPED"
  # Scored even so, because the scorer names every cell that is missing and the rows already written stay evidence.
  python3 "$HERE/score_pool.py" "$OUT" >"$OUT/verdict.txt" 2>"$OUT/score.err" || true
  exit 1
}
on_exit() {
  local rc=$? cmd=$BASH_COMMAND
  ((rc == 0)) || [[ -e "$OUT/STOPPED" ]] && return
  trap - EXIT
  stop "unhandled exit $rc after: $cmd"
}
trap on_exit EXIT
trap 'exit 143' TERM
trap 'exit 129' HUP
in_collector() { k -n "$COLLECTOR_NS" exec collector -- "$@"; }


# pods_json NS/NAME lists one engine's Pods; live_one prints the one live Pod as "name uid ip restarts ready node".
pods_json() { k -n "${1%%/*}" get pod -l "app.kubernetes.io/instance=${1##*/}" -o json; }
gateway_pods_json() { k -n "$GW_NS" get pod -l app.kubernetes.io/component=gateway -o json; }
live_one() {
  python3 -c '
import json, sys
items = [p for p in json.load(sys.stdin)["items"]
         if not p["metadata"].get("deletionTimestamp") and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")]
if len(items) != 1:
    sys.exit(1)
p = items[0]
cs = (p.get("status", {}).get("containerStatuses") or [{}])[0]
ready = any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions") or [])
print(p["metadata"]["name"], p["metadata"]["uid"], p.get("status", {}).get("podIP", "-"), cs.get("restartCount", 0),
      "ready" if ready else "notready", p.get("spec", {}).get("nodeName", "-"))
'
}
# live_count NS/NAME prints how many Pods of the engine are not yet gone, so a scale-down can be waited out.
live_count() {
  pods_json "$1" | python3 -c 'import json,sys; print(sum(1 for p in json.load(sys.stdin)["items"] if p.get("status",{}).get("phase") not in ("Succeeded","Failed")))'
}
# metrics_of HOST:PORT reads an engine's /metrics through the collector, within 12 s and before CALL_END.
metrics_of() { within 12 -n "$COLLECTOR_NS" exec collector -- wget -qO- -T 10 "http://$1/metrics"; }
# engine_idle IP LIMIT succeeds once the engine reports nothing running or waiting for ten reads in a row.
engine_idle() {
  local ip=$1 limit=$2 quiet=0 t0=$SECONDS
  while ((SECONDS - t0 < limit)); do
    if metrics_of "$ip:8000" | python3 -c '
import sys
total, seen = 0.0, set()
for line in sys.stdin:
    for s in ("vllm:num_requests_running", "vllm:num_requests_waiting"):
        if line.startswith(s + "{") or line.startswith(s + " "):
            seen.add(s)
            total += float(line.split()[-1])
sys.exit(0 if len(seen) == 2 and total == 0 else 1)
'; then
      quiet=$((quiet + 1))
      ((quiet >= 10)) && return 0
    else
      quiet=0
    fi
    sleep 1
  done
  return 1
}
# fallbacks FILE prints the gateway's backend fallback counter summed over its series.
# The counter has no series until a first fallback, so an absent one is zero; a file with no gateway series at all is
# refused, because then the read reached something other than the gateway and every comparison would pass.
fallbacks() {
  python3 -c '
import sys
lines = open(sys.argv[1]).read().splitlines()
if not any(l.startswith("gpuaas_gateway_") for l in lines):
    sys.exit("no gpuaas_gateway_ series in " + sys.argv[1])
print(sum(float(l.split()[-1]) for l in lines if l.startswith("gpuaas_gateway_backend_fallbacks_total")))' "$1"
}

# identity writes what must not change across cells: Argo revisions, the gateway's and operator's images and the
# gateway's arguments; the gateway Pod is replaced every cell by design, so its UID is not part of it.
identity() {
  {
    k -n argocd get applications.argoproj.io -o json 2>>"$OUT/run.log" || echo '{"items":[]}'
    printf '\n---\n'
    k -n "$GW_NS" get pod -o json
  } | python3 -c '
import json, sys
apps, pods = (json.loads(x) for x in sys.stdin.read().split("\n---\n"))
out = {"argo": {a["metadata"]["name"]: (a.get("status", {}).get("sync") or {}).get("revision") for a in apps["items"]},
       "images": {}, "gatewayArgs": []}
for p in pods["items"]:
    if p["metadata"].get("deletionTimestamp"):
        continue
    labels = p["metadata"].get("labels", {})
    if labels.get("app.kubernetes.io/component") == "gateway":
        out["images"]["gateway"] = sorted(c.get("imageID", "") for c in p.get("status", {}).get("containerStatuses") or [])
        out["gatewayArgs"] = [c.get("command", []) + c.get("args", []) for c in p["spec"]["containers"]]
    elif labels.get("control-plane") == "controller-manager":
        out["images"]["operator"] = sorted(c.get("imageID", "") for c in p.get("status", {}).get("containerStatuses") or [])
json.dump(out, sys.stdout, sort_keys=True, indent=1)
'
}

# policies ARM writes the two tenants' policies for ARM, replacing the last cell's.
# targetNamespace is immutable, so a topology change is a delete and a create; the gateway reads the policy per request.
# Each limit is two cards, so under Pooled2 the two ResourceQuotas in one namespace each admit both engines.
policies() {
  local arm=$1 p
  # The rehearsal stops the operator, which would otherwise drop each policy's finalizer once its quota is gone.
  if [[ -n "$STUDY_REHEARSAL" ]]; then
    for p in pool-premium-1 pool-standard-noisy; do
      k patch gpuquotapolicy "$p" --type merge -p '{"metadata":{"finalizers":null}}' >>"$OUT/run.log" 2>&1 || true
    done
  fi
  k delete gpuquotapolicy pool-premium-1 pool-standard-noisy --ignore-not-found --wait=true --timeout=120s >>"$OUT/run.log" 2>&1 || return 1
  cat <<EOF | k apply -f - >>"$OUT/run.log" 2>&1
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: pool-premium-1
  annotations: {platform.lkhun9311.github.io/tier: premium}
spec: {tenant: premium-1, targetNamespace: ${ARM_PREMIUM_NS[$arm]}, gpuClass: a10g, limits: {gpuCount: 2}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: pool-standard-noisy
spec: {tenant: standard-noisy, targetNamespace: ${ARM_CONTENDER_NS[$arm]}, gpuClass: a10g, limits: {gpuCount: 2}}
EOF
}

# policies_ok ARM succeeds when each tenant resolves to exactly one policy, in its arm's namespace, with the
# registered tier: the gateway would route a second policy's tenant by whichever the API server listed first.
policies_ok() {
  [[ "$(k get gpuquotapolicy -o json | python3 -c '
import json, sys
t = {}
for p in json.load(sys.stdin)["items"]:
    tier = (p["metadata"].get("annotations") or {}).get("platform.lkhun9311.github.io/tier", "")
    t.setdefault(p["spec"]["tenant"], []).append((p["spec"]["targetNamespace"], tier))
print(t.get("premium-1") == [(sys.argv[1], "premium")] and t.get("standard-noisy") == [(sys.argv[2], "")])' \
    "${ARM_PREMIUM_NS[$1]}" "${ARM_CONTENDER_NS[$1]}")" == True ]]
}

# topology_ok ARM UID1 NODE1 UID2 NODE2 succeeds when the arm's two engines still run the one live Pod each the cell
# started with, on the same nodes, no other Pod runs in the study namespaces, and each tenant resolves to one policy
# in the arm's namespaces; otherwise it prints what differs.
# The registration requires these after the replay as before it, because any of them can change while the replay runs.
topology_ok() {
  local arm=$1 e line uid node ns extra i=0
  local want=("$2 $3" "$4 $5")
  for e in ${ARM_ENGINES[$arm]}; do
    line="$(pods_json "$e" | live_one)" || { echo "$e does not have exactly one live Pod"; return 1; }
    read -r _ uid _ _ _ node <<<"$line"
    [[ "$uid $node" == "${want[$i]}" ]] || { echo "$e runs Pod $uid on $node, not the cell's ${want[$i]}"; return 1; }
    i=$((i + 1))
  done
  # Every live Pod of the study namespaces is listed, so an engine the study never registered is seen too.
  for ns in pool-premium pool-contender pool-shared; do
    extra="$(k -n "$ns" get pod -o json | python3 -c '
import json, sys
arm = sys.argv[1].split()
for p in json.load(sys.stdin)["items"]:
    if p.get("status", {}).get("phase") in ("Succeeded", "Failed"):
        continue
    inst = (p["metadata"].get("labels") or {}).get("app.kubernetes.io/instance", "")
    if sys.argv[2] + "/" + inst not in arm:
        print(p["metadata"]["name"] + " (" + (inst or "no instance label") + ")")' "${ARM_ENGINES[$arm]}" "$ns")" ||
      { echo "could not list the Pods of $ns"; return 1; }
    [[ -z "$extra" ]] || { echo "$ns runs Pods that are not this arm's engines: ${extra//$'\n'/, }"; return 1; }
  done
  policies_ok "$arm" || { echo "the tenants do not resolve to one policy each in the arm's namespaces"; return 1; }
}

# engine_restarts ARM prints the container restart count of each of the arm's engines, in ARM_ENGINES order.
# The samples show no restart only up to the replay's last return, so the runner compares these counts at the two
# boundaries around the replay to cover the time after the last sample too.
engine_restarts() {
  local e line restarts out=""
  for e in ${ARM_ENGINES[$1]}; do
    line="$(pods_json "$e" | live_one)" || return 1
    read -r _ _ _ restarts _ _ <<<"$line"
    out+="${out:+ }$restarts"
  done
  echo "$out"
}

# gateway_state prints the gateway's live Pod UID and its container restart count.
# A container restart keeps the Pod and its IP but resets the fallback counter the cell compares, and the samples show
# it only up to the replay's last return, so the runner compares this at both boundaries around the replay.
gateway_state() {
  local line uid restarts
  line="$(gateway_pods_json | live_one)" || return 1
  read -r _ uid _ restarts _ _ <<<"$line"
  echo "$uid $restarts"
}

# set_arm ARM scales the other arm's engines to zero, waits until their Pods are gone so the two cards are free, writes
# the arm's policies, and asks for fresh engines: an engine already at one replica has its Pod deleted, the others
# are scaled to one.
set_arm() {
  local arm=$1 e n deadline
  # The rehearsal's stub engines are Deployments the stopped operator no longer scales, so the rehearsal moves them.
  if [[ -n "$STUDY_REHEARSAL" ]]; then
    "$HERE/rehearse-kind.sh" set-arm "$arm" >>"$OUT/run.log" 2>&1 || return 1
    policies "$arm"
    return
  fi
  for e in $ALL_ENGINES; do
    [[ " ${ARM_ENGINES[$arm]} " == *" $e "* ]] && continue
    k -n "${e%%/*}" patch inferencedeployment "${e##*/}" --type merge -p '{"spec":{"replicas":0}}' >>"$OUT/run.log" 2>&1 || return 1
  done
  deadline=$((SECONDS + 300))
  for e in $ALL_ENGINES; do
    [[ " ${ARM_ENGINES[$arm]} " == *" $e "* ]] && continue
    # Only a read that succeeded and found none frees the cards: a failed read says nothing, so it is retried.
    while :; do
      if n="$(live_count "$e")" && [[ "$n" =~ ^[0-9]+$ ]] && ((n == 0)); then
        break
      fi
      ((SECONDS < deadline)) || return 1
      sleep 5
    done
  done
  policies "$arm" || return 1
  for e in ${ARM_ENGINES[$arm]}; do
    if [[ "$(k -n "${e%%/*}" get inferencedeployment "${e##*/}" -o jsonpath='{.spec.replicas}')" == 1 ]]; then
      k -n "${e%%/*}" delete pod -l "app.kubernetes.io/instance=${e##*/}" --wait=false >>"$OUT/run.log" 2>&1 || return 1
    else
      k -n "${e%%/*}" patch inferencedeployment "${e##*/}" --type merge -p '{"spec":{"replicas":1}}' >>"$OUT/run.log" 2>&1 || return 1
    fi
  done
}

# wait_fresh ARM BUDGET waits for the arm's two engines to be in force, each with one ready Pod whose UID no earlier cell
# had, on two different nodes, and for a fresh gateway Pod; it prints "uid1 ip1 node1 uid2 ip2 node2 gw_uid gw_ip".
wait_fresh() {
  local arm=$1 budget=$2 deadline e st g c og line uid ip node rd out ok
  deadline=$((SECONDS + budget))
  while ((SECONDS < deadline)); do
    sleep 10
    [[ -n "$STUDY_REHEARSAL" ]] && "$HERE/rehearse-kind.sh" write-status >>"$OUT/run.log" 2>&1
    out="" ok=1
    for e in ${ARM_ENGINES[$arm]}; do
      st="$(k -n "${e%%/*}" get inferencedeployment "${e##*/}" \
        -o jsonpath='{.metadata.generation} {.status.conditions[?(@.type=="EngineInForce")].status} {.status.conditions[?(@.type=="EngineInForce")].observedGeneration}' 2>>"$OUT/run.log")" || { ok=""; break; }
      read -r g c og <<<"$st"
      [[ "$c" == True && "$og" == "$g" ]] || { ok=""; break; }
      line="$(pods_json "$e" | live_one)" || { ok=""; break; }
      read -r _ uid ip _ rd node <<<"$line"
      [[ "$rd" == ready && " $SEEN_UIDS " != *" $uid "* ]] || { ok=""; break; }
      out+="$uid $ip $node "
    done
    [[ -n "$ok" ]] || continue
    line="$(gateway_pods_json | live_one)" || continue
    read -r _ uid ip _ rd _ <<<"$line"
    [[ "$rd" == ready && " $SEEN_UIDS " != *" $uid "* ]] || continue
    echo "$out$uid $ip"
    return 0
  done
  return 1
}

# SAMPLE_READ_S bounds each of a tick's reads, and the three run at once, so a tick plus its 5 s sleep stays well under
# the scorer's 15 s gap.
# Read one after another, three slow API calls of 4 s each would have made a 17 s gap and voided a paid cell.
SAMPLE_READ_S=4
# sample_tick records each engine's and the gateway's live Pod every 5 s, so score_pool.py can show the Pods that
# answered were the ones the cell started with, with no gap over 15 s across the replay.
sample_tick() {
  local t w="$D/.tick" e1 e2 gw
  t="$(date +%s%N)"
  rm -rf "$w"
  mkdir -p "$w"
  # Each read lowers K_CAP for its own k, so k's one timeout ends the kubectl and the pipe to live_one with it.
  (K_CAP=$SAMPLE_READ_S; pods_json "$E1" | live_one) >"$w/e1" 2>/dev/null &
  (K_CAP=$SAMPLE_READ_S; pods_json "$E2" | live_one) >"$w/e2" 2>/dev/null &
  (K_CAP=$SAMPLE_READ_S; gateway_pods_json | live_one) >"$w/gw" 2>/dev/null &
  wait
  # A read that failed or was cut off leaves an empty file, which is written as unread.
  e1="$(cat "$w/e1")"; [[ -n "$e1" ]] || e1="- - - - - -"
  e2="$(cat "$w/e2")"; [[ -n "$e2" ]] || e2="- - - - - -"
  gw="$(cat "$w/gw")"; [[ -n "$gw" ]] || gw="- - - - - -"
  python3 -c 'import json,sys; t,a,b,g=sys.argv[1:5]; a,b,g=a.split(),b.split(),g.split()
print(json.dumps({"t": int(t), "engine1UID": a[1], "engine1Restarts": a[3], "engine2UID": b[1], "engine2Restarts": b[3],
                  "gatewayUID": g[1], "gatewayRestarts": g[3]}))' "$t" "$e1" "$e2" "$gw" >>"$D/samples.jsonl"
}
fail_cell() {
  local why=$1 e
  CALL_END=$STUDY_DEADLINE
  python3 -c 'import json,sys; json.dump({"cell": sys.argv[1], "outcome": "failed: " + sys.argv[2]}, open(sys.argv[3], "w"), indent=1)' \
    "$name" "$why" "$D/cell.json" || true
  if [[ "${REPLAY_STARTED:-0}" == 1 ]]; then
    stop_sampler
    cancel_replay || log "cell $name: the replay could not be confirmed stopped before its rows were copied"
    for f in "raw-$name.jsonl:raw.jsonl" "replay-$name.log:replay.log"; do
      within 60 -n "$COLLECTOR_NS" cp "collector:/study/${f%%:*}" "$D/${f##*:}" >>"$OUT/run.log" 2>&1 || true
    done
  fi
  {
    k get events -A --sort-by=.lastTimestamp
    k get nodes -o wide -L node.kubernetes.io/instance-type -L topology.kubernetes.io/zone
    for e in $ALL_ENGINES; do echo "=== $e"; pods_json "$e" | python3 -c 'import json,sys; [print(p["metadata"]["name"], p.get("status",{}).get("phase"), p.get("spec",{}).get("nodeName")) for p in json.load(sys.stdin)["items"]]'; done
  } >"$D/failure-state.txt" 2>&1 || true
  stop "cell $name: $why"
}

# ---------------------------------------------------------------------------------------------------------------
log "study $STUDY_ID on $CONTEXT; tooling at $(git -C "$REPO" rev-parse HEAD), dirty files $(git -C "$REPO" status --porcelain | wc -l)"
git -C "$REPO" rev-parse HEAD >"$OUT/tooling-commit.txt"
why="$(pool_preflight)" || stop "$why"

# The product must carry the routing field, or no answer would name its backend and the scorer could check nothing.
k get crd inferencedeployments.platform.lkhun9311.github.io -o json | python3 -c '
import json, sys
spec = json.load(sys.stdin)["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]["properties"]
sys.exit(0 if "routing" in spec else 1)' || stop "the cluster's InferenceDeployment CRD has no spec.routing"

# The session built the harness before buying the cards; only a run without that build, a rehearsal, makes one here.
why="$(harness_take "$REPO" "$OUT/benchharness" "$CALL_END")" || stop "the harness: $why"
log "the harness: $why"
sha256sum "$OUT/benchharness" | cut -d' ' -f1 >"$OUT/benchharness.sha256"
for chars in 200 40000; do
  "$OUT/benchharness" print-prompt --chars "$chars" >"$OUT/.prompt-$chars.txt" || stop "print-prompt $chars"
done
python3 - "$OUT" <<'PY'
import json, sys
out = sys.argv[1]
for name, chars, tokens in (("premium", 200, 64), ("contender", 40000, 16)):
    prompt = open(f"{out}/.prompt-{chars}.txt").read().rstrip("\n")
    json.dump({"model": "Qwen/Qwen2.5-3B-Instruct", "stream": True, "max_tokens": tokens, "min_tokens": tokens,
               "messages": [{"role": "user", "content": prompt}]}, open(f"{out}/warmup-{name}.json", "w"))
PY

log "study objects"
if [[ -z "$STUDY_REHEARSAL" ]]; then
  k apply -f "$HERE/study.yaml" >>"$OUT/run.log" 2>&1 || stop "apply study.yaml"
fi
k get inferencedeployment -A -o yaml >"$OUT/engines-applied.yaml" || stop "read the engines"
PREMIUM_KEY="study-p-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
CONTENDER_KEY="study-s-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
printf 'premium-1=%s\nstandard-noisy=%s\n' "$PREMIUM_KEY" "$CONTENDER_KEY" >"$EXDIR/pool-study-keys.txt"
k -n "$GW_NS" patch secret gateway-api-keys --type merge \
  -p "{\"stringData\":{\"$PREMIUM_KEY\":\"premium-1\",\"$CONTENDER_KEY\":\"standard-noisy\"}}" >>"$OUT/run.log" 2>&1 ||
  stop "add the study keys to gateway-api-keys"

log "collector"
k create namespace "$COLLECTOR_NS" --dry-run=client -o yaml | k apply -f - >>"$OUT/run.log" 2>&1
cat <<EOF | k apply -f - >>"$OUT/run.log" 2>&1 || stop "collector Pod"
apiVersion: v1
kind: Pod
metadata:
  name: collector
  namespace: $COLLECTOR_NS
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: collector
      image: $COLLECTOR_IMAGE
      command: ["sleep", "86400"]
      resources:
        requests: {cpu: "${COLLECTOR_CPU_M}m", memory: 1Gi}
        limits: {cpu: "1", memory: 1Gi}
EOF
if ! K_CAP=330 k -n "$COLLECTOR_NS" wait --for=condition=Ready pod/collector --timeout=300s >>"$OUT/run.log" 2>&1; then
  k -n "$COLLECTOR_NS" describe pod collector >"$OUT/collector-describe.txt" 2>&1 || true
  k get events -A --sort-by=.lastTimestamp >"$OUT/events.txt" 2>&1 || true
  stop "collector not Ready"
fi
in_collector mkdir -p /study
k -n "$COLLECTOR_NS" cp "$OUT/benchharness" collector:/study/benchharness >>"$OUT/run.log" 2>&1 || stop "copy harness"
for f in "$DIAG"/trace-off-{1,2,3}.jsonl "$OUT"/warmup-{premium,contender}.json; do
  k -n "$COLLECTOR_NS" cp "$f" "collector:/study/$(basename "$f")" >>"$OUT/run.log" 2>&1 || stop "copy $(basename "$f")"
done
in_collector chmod +x /study/benchharness
[[ "$(in_collector sha256sum /study/benchharness | cut -d' ' -f1)" == "$(cat "$OUT/benchharness.sha256")" ]] || stop "the harness in the collector is not the one built"
for f in "$DIAG"/trace-off-{1,2,3}.jsonl; do
  [[ "$(in_collector sha256sum "/study/$(basename "$f")" | cut -d' ' -f1)" == "$(sha256sum "$f" | cut -d' ' -f1)" ]] ||
    stop "$(basename "$f") in the collector is not the frozen one"
done

GW_SVC="$(k -n "$GW_NS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')"
[[ -n "$GW_SVC" ]] || stop "no gateway Service"
GW_URL="http://$GW_SVC.$GW_NS.svc:8080"
identity >"$OUT/identity-start.json" || stop "identity"
GATEWAY_SHA="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["argo"].get("gpu-platform-gateway") or "")' "$OUT/identity-start.json")"
GATEWAY_IMAGE="$(python3 -c 'import json,sys; i=json.load(open(sys.argv[1]))["images"].get("gateway") or []; print(i[0].split("://")[-1] if len(i)==1 else "")' "$OUT/identity-start.json")"
if [[ -n "$STUDY_REHEARSAL" ]]; then
  GATEWAY_SHA="${GATEWAY_SHA:-$(git -C "$REPO" rev-parse HEAD)}"
  [[ "$GATEWAY_IMAGE" == sha256:* ]] && GATEWAY_IMAGE="local/gateway@$GATEWAY_IMAGE"
fi
[[ "$GATEWAY_SHA" =~ ^[0-9a-f]{40}$ && "$GATEWAY_IMAGE" == *@sha256:* ]] || stop "cannot name the gateway build (sha '$GATEWAY_SHA', image '$GATEWAY_IMAGE')"

# The first start pulls the 9.1 GiB image onto both nodes, which a cell's budget cannot hold, so it is done here,
# outside every cell, with the first cell's arm; each cell still starts its own engines fresh.
SEEN_UIDS=""
log "first start of the first arm's engines, outside every cell"
set_arm Dedicated2 || stop "could not ask for the first start"
first="$(wait_fresh Dedicated2 "$FIRST_START")" || stop "the first start did not finish within ${FIRST_START} s"
SEEN_UIDS="$first"
log "first start done: $first"

CELL_NO=0
for seed in "${SEEDS[@]}"; do
  for arm in $(order "$seed"); do
    CELL_NO=$((CELL_NO + 1))
    name="$seed-$arm"
    D="$OUT/cells/$name"
    REPLAY_STARTED=0
    REPLAY_NAME=""
    if (($(date +%s) + CELL_BUDGET + TEARDOWN_RESERVE > STUDY_DEADLINE)); then
      stop "cell $name would not finish before the teardown reserve; the remaining cells are not started"
    fi
    mkdir -p "$D"
    CELL_END=$(($(date +%s) + CELL_BUDGET))
    CALL_END=$CELL_END
    log "== cell $CELL_NO of 6: $name, to end by $(date -u -d "@$CELL_END" +%H:%M:%SZ)"
    read -r E1 E2 <<<"${ARM_ENGINES[$arm]}"
    set_arm "$arm" || fail_cell "could not set the topology"
    k -n "$GW_NS" delete pod -l app.kubernetes.io/component=gateway --wait=false >>"$OUT/run.log" 2>&1 || fail_cell "could not replace the gateway"
    budget=$((CELL_END - $(date +%s) - CELL_AFTER_FRESH))
    ((budget > WAIT_ENGINE)) && budget=$WAIT_ENGINE
    ((budget > 0)) || fail_cell "no time left for fresh engines"
    fresh="$(wait_fresh "$arm" "$budget")" || fail_cell "no two fresh ready engines and a fresh gateway within ${budget} s"
    read -r U1 IP1 N1 U2 IP2 N2 GU GIP <<<"$fresh"
    SEEN_UIDS+=" $fresh"
    log "cell $name: engines on $N1 and $N2, ready $(($(date +%s) - (CELL_END - CELL_BUDGET))) s after the cell start"
    [[ "$N1" != "$N2" ]] || fail_cell "both engines are on node $N1"
    policies_ok "$arm" || fail_cell "the tenants do not resolve to one policy each in the arm's namespaces"
    for e in $E1 $E2; do
      f="${e##*/}"
      pod="$(pods_json "$e" | live_one | cut -d' ' -f1)"
      k -n "${e%%/*}" logs "$pod" >"$D/engine-$f.log" 2>>"$OUT/run.log" || fail_cell "engine $f's log is unreadable"
      grep -m1 'non-default args' "$D/engine-$f.log" >"$D/engine-$f-args.txt" || fail_cell "engine $f logged no non-default args"
      if [[ -z "$STUDY_REHEARSAL" ]]; then
        # The v0.27.1-a10g profile: caching off, the pilot's 512-token step, priority scheduling.
        for want in "'enable_prefix_caching': False" "'max_num_batched_tokens': 512" "'scheduling_policy': 'priority'"; do
          grep -qF "$want" "$D/engine-$f-args.txt" || fail_cell "engine $f does not report $want"
        done
        grep -qE '\bversion 0\.27\.1\b' "$D/engine-$f.log" || fail_cell "engine $f is not vLLM 0.27.1"
      fi
    done
    for ip in "$IP1" "$IP2"; do
      in_collector wget -qO "/study/warmup-$name-$ip.out" -T 120 --header "Content-Type: application/json" \
        --post-file /study/warmup-premium.json "http://$ip:8000/v1/chat/completions" || fail_cell "the warm-up of $ip failed"
    done
    for w in premium contender; do
      key="$([[ $w == premium ]] && echo "$PREMIUM_KEY" || echo "$CONTENDER_KEY")"
      in_collector wget -qO "/study/warmup-$name-$w.out" -T 120 --header "Authorization: Bearer $key" \
        --header "Content-Type: application/json" --post-file "/study/warmup-$w.json" "$GW_URL/v1/chat/completions" ||
        fail_cell "the $w warm-up through the gateway failed"
      [[ "$(in_collector grep -c 'data: \[DONE\]' "/study/warmup-$name-$w.out")" == 1 ]] || fail_cell "the $w warm-up did not complete"
    done
    engine_idle "$IP1" 120 || fail_cell "engine 1 was not idle before the replay"
    engine_idle "$IP2" 120 || fail_cell "engine 2 was not idle before the replay"
    metrics_of "$IP1:8000" >"$D/metrics-engine-1-before.prom" || fail_cell "engine 1 metrics before"
    metrics_of "$IP2:8000" >"$D/metrics-engine-2-before.prom" || fail_cell "engine 2 metrics before"
    metrics_of "$GIP:8081" >"$D/metrics-gateway-before.prom" || fail_cell "gateway metrics before"

    i=$((seed - 850))
    E_IMAGE="$(pods_json "$E1" | python3 -c 'import json,sys; p=[p for p in json.load(sys.stdin)["items"] if not p["metadata"].get("deletionTimestamp")][0]; print(p["status"]["containerStatuses"][0]["imageID"].split("://")[-1])')"
    [[ -n "$STUDY_REHEARSAL" && "$E_IMAGE" == sha256:* ]] && E_IMAGE="local/engine@$E_IMAGE"
    python3 "$REPO/hack/eks-serve/holdcap-study/derive_manifest.py" "$DIAG/manifest-off-$i.yaml" "$D/manifest.json" --arm "$arm" \
      --gateway-url "$GW_URL" --gateway-sha "$GATEWAY_SHA" --gateway-image "$GATEWAY_IMAGE" --engine-image "$E_IMAGE" \
      --study "$STUDY_ID" >>"$OUT/run.log" 2>&1 || fail_cell "derive manifest"
    k -n "$COLLECTOR_NS" cp "$D/manifest.json" "collector:/study/manifest-$name.json" >>"$OUT/run.log" 2>&1 || fail_cell "copy manifest"

    # The full check runs again here, so a Pod that arrived during the warm-ups cannot share a card with the replay.
    why="$(topology_ok "$arm" "$U1" "$N1" "$U2" "$N2")" || fail_cell "before the replay: $why"
    RESTARTS_BEFORE="$(engine_restarts "$arm")" || fail_cell "could not read the engines' restart counts before the replay"
    GATEWAY_BEFORE="$(gateway_state)" || fail_cell "could not read the gateway's Pod before the replay"
    [[ "$GATEWAY_BEFORE" == "$GU "* ]] || fail_cell "the gateway's Pod is no longer the cell's $GU"
    # The registration checks the product's identity before the replay as well as after it, so a change between cells
    # stops the study before this replay's card time is spent.
    # Its two reads are held to 30 s each, inside the cell's budget, which the measured cells left more than 500 s of.
    K_CAP=30 identity >"$D/identity-before.json" || fail_cell "could not read the product's identity before the replay"
    cmp -s "$D/identity-before.json" "$OUT/identity-start.json" || stop "the product's identity changed before cell $name's replay"
    : >"$D/samples.jsonl"
    (while [[ ! -f "$D/.stop-sampling" ]]; do sample_tick || true; sleep 5; done) &
    SAMPLER=$!
    python3 -c 'import json,sys; json.dump(dict(cell=sys.argv[1], outcome="running", startedUnixNanos=int(sys.argv[2]),
        engine1=sys.argv[3], engine1UID=sys.argv[4], engine1Node=sys.argv[5], engine2=sys.argv[6], engine2UID=sys.argv[7],
        engine2Node=sys.argv[8], gatewayUID=sys.argv[9]), open(sys.argv[10], "w"), indent=1, sort_keys=True)' \
      "$name" "$(date +%s%N)" "$E1" "$U1" "$N1" "$E2" "$U2" "$N2" "$GU" "$D/cell.json"
    # Written before the launch, so the GPU case can tell a collector that never ran a replay, and so holds no rows,
    # from one whose launch stalled or whose runner was killed.
    touch "$OUT/replay-launched"
    REPLAY_STARTED=1
    REPLAY_NAME="$name"
    # Bounded, since the exec stream can stall after the replay started; REPLAY_STARTED already lets fail_cell cancel it.
    within 30 -n "$COLLECTOR_NS" exec collector -- sh -c "cd /study && rm -f replay-$name.rc && (nohup ./benchharness replay --manifest manifest-$name.json --require-provenance \
      --request-id-prefix study-$name --target $GW_URL --api-keys premium-1=$PREMIUM_KEY,standard-noisy=$CONTENDER_KEY \
      --raw-out raw-$name.jsonl >replay-$name.log 2>&1; echo \$? >replay-$name.rc) >/dev/null 2>&1 &" ||
      { stop_sampler; fail_cell "could not start the replay"; }
    rc=""
    while (($(date +%s) < CELL_END - 240)); do
      sleep 10
      # Bounded, since a stalled exec stream would otherwise hold the poll past CELL_END and into the teardown reserve.
      rc="$(within 15 -n "$COLLECTOR_NS" exec collector -- cat "/study/replay-$name.rc" 2>/dev/null || true)"
      [[ -n "$rc" ]] && break
    done
    stop_sampler
    [[ "$rc" == 0 ]] || fail_cell "the replay exited '${rc:-without finishing}'"
    engine_idle "$IP1" 60 || log "cell $name: engine 1 was not idle 60 s after the replay; the after metrics are read anyway"
    engine_idle "$IP2" 60 || log "cell $name: engine 2 was not idle 60 s after the replay; the after metrics are read anyway"
    metrics_of "$IP1:8000" >"$D/metrics-engine-1-after.prom" || fail_cell "engine 1 metrics after"
    metrics_of "$IP2:8000" >"$D/metrics-engine-2-after.prom" || fail_cell "engine 2 metrics after"
    metrics_of "$GIP:8081" >"$D/metrics-gateway-after.prom" || fail_cell "gateway metrics after"
    for f in "raw-$name.jsonl:raw.jsonl" "raw-$name.jsonl.sender.json:raw.jsonl.sender.json" "raw-$name.jsonl.status.json:raw.jsonl.status.json" "replay-$name.log:replay.log"; do
      k -n "$COLLECTOR_NS" cp "collector:/study/${f%%:*}" "$D/${f##*:}" >>"$OUT/run.log" 2>&1 || fail_cell "copy ${f%%:*}"
    done
    [[ "$(in_collector sha256sum "/study/raw-$name.jsonl" | cut -d' ' -f1)" == "$(sha256sum "$D/raw.jsonl" | cut -d' ' -f1)" ]] ||
      fail_cell "the copied raw rows differ from the collector's"
    fb_before="$(fallbacks "$D/metrics-gateway-before.prom" 2>&1)" || fail_cell "gateway metrics before: $fb_before"
    fb_after="$(fallbacks "$D/metrics-gateway-after.prom" 2>&1)" || fail_cell "gateway metrics after: $fb_after"
    [[ "$fb_before" == "$fb_after" ]] || fail_cell "the gateway fell back to another backend during the replay ($fb_before, then $fb_after)"
    why="$(topology_ok "$arm" "$U1" "$N1" "$U2" "$N2")" || fail_cell "after the replay: $why"
    [[ "$(engine_restarts "$arm")" == "$RESTARTS_BEFORE" ]] || fail_cell "an engine's container restarted during the replay"
    [[ "$(gateway_state)" == "$GATEWAY_BEFORE" ]] || fail_cell "the gateway's Pod was replaced or its container restarted during the replay"
    identity >"$D/identity-after.json" || fail_cell "identity after"
    cmp -s "$D/identity-after.json" "$OUT/identity-start.json" || stop "the product's identity changed after cell $name"
    # The scorer's checks of the rows and samples, before the next cell's engines are paid for; the cell is not yet
    # marked complete, so this one call does not require it.
    why="$(python3 -c '
import sys
sys.path.insert(0, sys.argv[1])
import score_pool as sp
sp.Cell(sys.argv[2], int(sys.argv[3]), sys.argv[4], sp.DEFAULT_DIAGNOSTIC, require_complete=False)' "$HERE" "$OUT" "$seed" "$arm" 2>&1)" ||
      fail_cell "the rows fail the scorer's checks: $(tail -1 <<<"$why")"
    python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["outcome"]="complete"; d["endedUnixNanos"]=int(sys.argv[2]); json.dump(d, open(sys.argv[1],"w"), indent=1, sort_keys=True)' \
      "$D/cell.json" "$(date +%s%N)"
    (cd "$D" && sha256sum raw.jsonl raw.jsonl.sender.json raw.jsonl.status.json samples.jsonl metrics-*.prom engine-*-args.txt manifest.json identity-after.json cell.json >SHA256SUMS)
    log "cell $name complete: $(wc -l <"$D/raw.jsonl") rows, $(wc -l <"$D/samples.jsonl") samples"
    CALL_END=$((STUDY_DEADLINE - TEARDOWN_RESERVE))
  done
done

log "every cell complete; scoring"
set +e
python3 "$HERE/score_pool.py" "$OUT" >"$OUT/verdict.txt" 2>"$OUT/score.err"
rc=$?
set -e
tee -a "$OUT/run.log" <"$OUT/verdict.txt"
if [[ "$rc" != 0 ]] || ! head -1 "$OUT/verdict.txt" | grep -q '^verdict: '; then
  stop "the scorer exited $rc without a verdict; see score.err"
fi
# The engines are left at zero so the session's scale-down finds no GPU Pod of this study.
if [[ -z "$STUDY_REHEARSAL" ]]; then
  for e in $ALL_ENGINES; do
    k -n "${e%%/*}" patch inferencedeployment "${e##*/}" --type merge -p '{"spec":{"replicas":0}}' >>"$OUT/run.log" 2>&1 || true
  done
fi
exit 0
