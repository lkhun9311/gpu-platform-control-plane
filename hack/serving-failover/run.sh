#!/usr/bin/env bash
# Runs the serving failover study's repetitions on a cluster that is already up, and scores them.
#
# The registration is hack/serving-failover/README.md; score.py decides every verdict from what this writes.
#
#   FAILOVER_STUDY_CONFIRM=yes TARGET=eks CONTEXT=<ctx> CONFIRM_CONTEXT=<ctx> \
#     OPERATOR_IMAGE=<registry>/gpu-platform-e2e/controller@sha256:<digest> DEADLINE=<epoch> \
#     hack/serving-failover/run.sh <out-dir>
#   TARGET=kind CONTEXT=kind-failover ... (only from rehearse-kind.sh, which builds the cluster first)
#
# It reads before it writes: check_cluster refuses a cluster that is not the study's before anything is changed.
# It then makes these changes, each through changes.py, which writes it down first and undoes exactly it at the end:
#   - a namespace of its own for the client, and a gateway key of its own;
#   - on EKS, automated sync off on gpu-platform-root and gpu-platform-operator, which would undo the next change;
#   - the operator's image and its fault path flags, with --gpu-fault-evict-serving
#     in every arm but K and L, and --engine-liveness-probe in L alone;
#   - on EKS, config/dcgm-exporter-fault, the exporter with its own host engine so dcgmi can inject into its cache;
#   - a NodeHealth for each GPU node that has none, and the eviction verbs when the operator's role lacks them;
#   - the GitOps engine's replicas to 0, so its card is free, and the tenant's GPU quota to 2 for the surge.
#   - in K, E and S, SIGSTOP to every process of the engine's container, thawed again at the end of the repetition.
# It deletes nothing it did not create.
#
# Environment:
#   TARGET            eks or kind (required)
#   CONTEXT           kube context (required, never the default); on eks repeated in CONFIRM_CONTEXT
#   DEADLINE          epoch seconds by which this run must have finished its cleanup (required)
#   OPERATOR_IMAGE    eks: the operator image built from this commit, by digest (required on eks)
#   WINDOW            kind only: seconds each arm's requests are counted over (the registered 600 s on eks)
#   ARMS              kind only: some of the registered repetitions, in the registered order
#   KEEP              kind only: 1 leaves this run's changes in place
#
# Exit 0 says every repetition is there and valid, whatever the study found, and that the cleanup undid everything.
# Anything else is 1, or 2 for a refusal that touched nothing.
set -uo pipefail
refuse() { echo "$*" >&2; exit 2; }
OUT=$(realpath -m -- "${1:?usage: run.sh <out-dir>}") || exit 2
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
cd "$REPO" || exit 2
# shellcheck source=hack/serving-failover/lib.sh
source "$HERE/lib.sh" || exit 2

TARGET=${TARGET:?TARGET must be eks or kind}
CONTEXT=${CONTEXT:?CONTEXT must name the cluster}
DEADLINE=${DEADLINE:?DEADLINE must be epoch seconds}
[[ "$DEADLINE" =~ ^[0-9]{1,12}$ ]] || refuse "DEADLINE must be epoch seconds"
WINDOW=${WINDOW:-$WINDOW_S}
[[ "$WINDOW" =~ ^[1-9][0-9]{0,2}$ ]] && ((WINDOW <= WINDOW_S)) || refuse "WINDOW must be at most the registered $WINDOW_S seconds"
ARMS=${ARMS:-$STUDY_TAGS}
OPERATOR_IMAGE=${OPERATOR_IMAGE:-}
SYS=gpu-platform-control-plane-system
RUNNER_NS=failover-client
GPU_LABEL=platform.lkhun9311.github.io/gpu
TAINT=platform.lkhun9311.github.io/gpu-fault
# The Argo CD Application whose label says an engine is the GitOps one.
SERVING_APP=gpu-platform-serving
FIELD_XID=230
FIELD_SBE=310

case "$TARGET" in
  eks)
    [[ "${FAILOVER_STUDY_CONFIRM:-}" == yes ]] || refuse "TARGET=eks changes a paid cluster; it needs FAILOVER_STUDY_CONFIRM=yes"
    [[ "${CONFIRM_CONTEXT:-}" == "$CONTEXT" ]] || refuse "CONFIRM_CONTEXT must repeat CONTEXT"
    [[ "$CONTEXT" != kind-* ]] || refuse "TARGET=eks with a kind context"
    [[ "$OPERATOR_IMAGE" == *@sha256:* ]] || refuse "TARGET=eks needs OPERATOR_IMAGE, the operator built from this commit, by digest"
    [[ "$ARMS" == "$STUDY_TAGS" ]] || refuse "TARGET=eks runs the registered repetitions in the registered order, not ARMS=$ARMS"
    ((WINDOW == WINDOW_S)) || refuse "TARGET=eks needs the registered WINDOW of $WINDOW_S s"
    [[ "${KEEP:-0}" == 0 ]] || refuse "TARGET=eks always cleans up; KEEP=$KEEP is refused"
    MODE=dcgm NS=serve-a TENANT=serve-a ENGINE=failover MODEL=qwen25-failover PORT=8000
    GITOPS_ENGINE=qwen25-3b-holdcap QUOTA_POLICY=serve-a-quota
    EXPORTER_SELECTOR=app.kubernetes.io/component=dcgm-exporter
    # The vLLM image runs as root.
    ENGINE_USER=0
    ;;
  kind)
    [[ "$CONTEXT" == kind-* ]] || refuse "TARGET=kind needs a kind context"
    MODE=fake NS=failover TENANT=failover ENGINE=eng MODEL=stub PORT=8090
    GITOPS_ENGINE=gitops-engine QUOTA_POLICY=failover-quota
    EXPORTER_SELECTOR=app.kubernetes.io/component=gpu-simulator
    ENGINE_USER=65532
    ;;
  *) refuse "TARGET must be eks or kind" ;;
esac
# A tag becomes a directory name, and a repeated one would overwrite its own evidence.
rest=" $STUDY_TAGS "
for tag in $ARMS; do
  [[ "$rest" == *" $tag "* ]] || refuse "ARMS must be registered repetitions, each once, in the registered order: $STUDY_TAGS"
  rest=" ${rest#*" $tag "}"
done
# The cleanup's own time is kept too, so a deadline already near or past changes nothing.
(($(date +%s) + $(prepare_budget_s) + TEARDOWN_RESERVE_S <= DEADLINE)) ||
  refuse "DEADLINE leaves no room for the preparation ($(prepare_budget_s) s) and the cleanup ($TEARDOWN_RESERVE_S s)"

# A used directory holds an earlier run's journal, which this run's cleanup would act on, so it is refused here,
# before the cleanup trap exists or the cluster is touched.
[[ ! -e "$OUT" || -z "$(ls -A "$OUT")" ]] || refuse "$OUT is not empty; each run needs a fresh output directory"
SAVED=$OUT/saved
mkdir -p "$SAVED" "$OUT/reps" || exit 2
LOG=$OUT/run.log
RUN_ID=failover-$(date +%s)-$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')
echo "$RUN_ID" >"$OUT/run-id.txt" || exit 2
# No wait below goes past this, so the cleanup keeps its reserve.
CAP=$((DEADLINE - TEARDOWN_RESERVE_S))
SESSION_NODES="" NODES=() CHILDREN=() FAULT_PIDS=() WATCH_PIDS=() LOAD_PID="" WHY="" FROZEN=""

# Every call ends by CALL_S whatever the API server does; --request-timeout alone does not bound an exec.
k() { timeout -k 5 "$CALL_S" kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
chg() { python3 -I "$HERE/changes.py" --context "$CONTEXT" --dir "$SAVED" --run "$RUN_ID" "$@" 2>>"$LOG"; }
log() { printf '%s  %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG" >&2; }
now() { date +%s.%N; }
stop() {
  log "STOP: $*"
  echo "$*" >"$OUT/STOPPED"
  exit 1
}
# nap SECONDS: a sleep a signal can end, because bash runs a trap only once its foreground command has returned.
nap() {
  sleep "$1" &
  CHILDREN=("$!")
  wait "$!"
  CHILDREN=()
}
# wait_until LIMIT CMD...: CMD, run in this shell, until it succeeds, for at most LIMIT seconds and never past CAP.
wait_until() {
  local end=$(($(date +%s) + $1))
  shift
  ((end <= CAP)) || end=$CAP
  while :; do
    "$@" >/dev/null 2>>"$LOG" && return 0
    (($(date +%s) < end)) || return 1
    nap 2
  done
}
# provenance_revision records the supplied archive commit as clean because the archive cannot contain working-tree changes.
provenance_revision() {
  if [[ -n "${PINNED_COMMIT:-}" ]]; then
    echo "commit=$PINNED_COMMIT"
    echo "dirty=0"
  else
    echo "commit=$(git rev-parse HEAD)"
    echo "dirty=$(git status --porcelain -- cmd internal api hack/serving-failover | wc -l)"
  fi
}

# ---------------------------------------------------------------------------------------------------------------------
# Undoing what this run changed.

# still_faulted: every card this run wrote a value into, unless zero was written back, read back, and its node reads clear.
# It writes only over what this run left; a value that came later is reported and kept.
# It goes by the nodes that were injected and not by the ones listed now, so a node that lost its label is not forgotten.
# A node whose UID is gone took its host engine's memory, and the value in it, along.
still_faulted() {
  local node uid field last live end left="" ok got
  end=$(($(date +%s) + 180))
  while IFS=$'\t' read -r node uid field last; do
    live=$(k get node "$node" --ignore-not-found -o jsonpath='{.metadata.uid}' 2>>"$LOG") || { left+="$node (not read) "; continue; }
    [[ "$live" == "$uid" ]] || continue
    ok=""
    while :; do
      [[ "$last" == 0 ]] || { clear_own "$node" "$field" "$last" >>"$LOG" 2>&1 && last=0; }
      got=$(readback "$node" "$field" 2>>"$LOG") || got=""
      if [[ "$last" == 0 && "$got" == 0 ]] && untainted "$node" 2>>"$LOG"; then ok=1; break; fi
      (($(date +%s) < end)) || break
      sleep 3
    done
    [[ -n "$ok" ]] || left+="$node (field $field) "
  done < <(injected)
  echo "${left% }"
}

cleanup() {
  local rc=$? tag faulted="" kept="" wait_s
  # A second signal must not end the cleanup half way.
  trap '' INT TERM HUP
  # A signal or a freeze still on its way would land after the look at what there is to undo, so both are let finish.
  # Killing them here would not stop what they started in a Pod; 6 s is longer than stall.py goes on without them.
  if ((${#FAULT_PIDS[@]} > 0)); then
    wait "${FAULT_PIDS[@]}"
    sleep 6
  fi
  CAP=$(($(date +%s) + TEARDOWN_RESERVE_S))
  stop_watches
  # shellcheck disable=SC2086 # empty when no load runs
  kill "${CHILDREN[@]}" $LOAD_PID 2>/dev/null
  if [[ "${KEEP:-0}" == 1 ]]; then
    log "KEEP=1: leaving this run's changes; $SAVED holds how to undo them"
    return
  fi
  log "cleanup"
  # The clear is confirmed before the fault path is taken away below, because a latched taint outlives an operator that
  # no longer reads the fault source.
  faulted=$(still_faulted)
  # Newest change first: the engine goes before the quota and the GitOps engine come back, and Argo CD's sync comes last.
  while read -r tag; do
    [[ -n "$tag" ]] || continue
    if [[ -n "$faulted" && "$tag" =~ ^(operator|exporter|nodehealth|rbac|argo) ]]; then
      kept+="$tag "
      continue
    fi
    # The namespace holds the Pod that thaws, so it stays for as long as something is frozen.
    # Asked once more, because the engine has been deleted since, and a container that ended needs no thaw.
    if [[ "$tag" == runner-ns && -e "$SAVED/change-freeze.json" ]] && ! chg undo freeze; then
      log "cleanup: $RUNNER_NS is kept, because the frozen engine still needs its stopper Pod"
      continue
    fi
    case "$tag" in engine) wait_s=240 ;; runner-ns) wait_s=120 ;; *) wait_s=15 ;; esac
    chg undo "$tag" --wait "$wait_s" || log "cleanup: $tag was not undone; $SAVED/change-$tag.json holds it"
  done < <(chg tags)
  # What is still in the journal is still in the cluster, so this says it and not the count of failures above.
  tag=$(chg tags) || tag="(the journal could not be read)"
  if [[ -n "$faulted$tag" ]]; then
    {
      [[ -z "$faulted" ]] || echo "still faulted: $faulted; the operator, its rights, the exporter and Argo CD are left as the study set them so the latch can clear: $kept"
      [[ -z "$tag" ]] || printf 'not undone: %s\n' "$(tr '\n' ' ' <<<"$tag")"
    } | tee "$OUT/CLEANUP-INCOMPLETE" >>"$LOG"
    log "cleanup INCOMPLETE; see $OUT/CLEANUP-INCOMPLETE"
    exit 1
  fi
  log "cleanup done (exit $rc)"
}

# ---------------------------------------------------------------------------------------------------------------------
# Reading the cluster.

# nodes_now: "name uid" of the study's GPU nodes that are Ready, one per line.
nodes_now() {
  local -a sel=()
  [[ "$TARGET" != eks ]] || sel=(-l "$GPU_LABEL=true")
  k get nodes "${sel[@]}" -o json | python3 -I -c '
import json, sys
for n in json.load(sys.stdin)["items"]:
    if any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"].get("conditions", [])):
        print(n["metadata"]["name"], n["metadata"]["uid"])'
}
# nodes_json: the same as one JSON object, which rep.json carries and the scorer compares.
nodes_json() { nodes_now | python3 -I -c 'import json,sys; print(json.dumps(dict(l.split() for l in sys.stdin), sort_keys=True))'; }
node_uid() { python3 -I -c 'import json,sys; print(json.loads(sys.argv[1])[sys.argv[2]])' "$SESSION_NODES" "$1"; }
exporter_pod() {
  local pod
  pod=$(k -n "$SYS" get pods -l "$EXPORTER_SELECTOR" --field-selector "spec.nodeName=$1,status.phase=Running" -o jsonpath='{.items[*].metadata.name}') || return 1
  [[ -n "$pod" && "$pod" != *" "* ]] || { echo "not exactly one exporter Pod on $1: $pod" >&2; return 1; }
  echo "$pod"
}
# untainted needs a node read that succeeded: a failed one counted as clear would let the runner inject into a card that
# is already quarantined.
untainted() {
  local keys
  keys=$(k get node "$1" -o jsonpath='{.metadata.name} {.spec.taints[*].key}') && [[ -n "$keys" ]] || return 1
  ! tr ' ' '\n' <<<"$keys" | grep -qx "$TAINT"
}

# engine_pod prints "name uid node" of the one Ready, not terminating engine Pod, or fails; a second Pod is a failure too.
engine_pod() {
  k -n "$NS" get pods -l "app.kubernetes.io/instance=$ENGINE" -o json | python3 -I -c '
import json, sys
ps = json.load(sys.stdin)["items"]
ready = [p for p in ps if not p["metadata"].get("deletionTimestamp")
         and any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))]
if len(ps) != 1 or len(ready) != 1:
    sys.exit(1)
p = ready[0]
print(p["metadata"]["name"], p["metadata"]["uid"], p["spec"]["nodeName"])'
}
no_pods_of() { local got; got=$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$1" -o name) && [[ -z "$got" ]]; }

# converged STRATEGY yes|no: the engine Deployment carries STRATEGY and a liveness probe or none, has finished the rollout that put it there, and runs one
# Ready Pod and nothing else.
# Both are part of the test because the operator renders a change of either a moment later, so the
# Deployment of the previous arm would otherwise read as converged.
converged() {
  k -n "$NS" get deploy "$ENGINE" -o json | python3 -I -c '
import json, sys
d = json.load(sys.stdin); s = d.get("status", {})
live = "livenessProbe" in d["spec"]["template"]["spec"]["containers"][0]
# The stub of the rehearsal is always rendered with a probe.
ok = (d["spec"].get("strategy", {}).get("type") == sys.argv[1] and (sys.argv[3] != "eks" or live == (sys.argv[2] == "yes"))
      and s.get("observedGeneration", 0) >= d["metadata"]["generation"] and s.get("replicas") == 1
      and s.get("updatedReplicas") == 1 and s.get("readyReplicas") == 1 and s.get("availableReplicas") == 1)
sys.exit(0 if ok else 1)' "$1" "$2" "$TARGET" && engine_pod >/dev/null
}

# ---------------------------------------------------------------------------------------------------------------------
# The stimulus: a value written into DCGM's cache on one node's card.

FAULT_OFFSET_S=$(fault_offset_s)
inject() {
  local node=$1 field=$2 value=$3 pod uid
  pod=$(exporter_pod "$node") || return 1
  uid=$(node_uid "$node") || return 1
  # A value is written down before it is injected and a zero after, so a run that dies in either call has the card to clear.
  [[ "$value" == 0 ]] || printf '%s\t%s\t%s\t%s\n' "$node" "$uid" "$field" "$value" >>"$SAVED/injections.tsv" || return 1
  case "$MODE" in
    fake) k create --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/inject?gpu=0&field=$field&value=$value&offset=$FAULT_OFFSET_S" -f - <<<'{}' ;;
    dcgm) k -n "$SYS" exec "$pod" -c hostengine -- dcgmi test --inject --gpuid 0 -f "$field" -v "$value" --offset "$FAULT_OFFSET_S" ;;
  esac || return 1
  [[ "$value" != 0 ]] || printf '%s\t%s\t%s\t0\n' "$node" "$uid" "$field" >>"$SAVED/injections.tsv"
}
# injected [pending]: "node uid field last" of every card and field this run wrote to; with pending, those whose last value
# was not zero, which are the only ones the run may clear: any other reading on a card is not this run's.
injected() {
  [[ -s "$SAVED/injections.tsv" ]] || return 0
  awk -F'\t' -v want="${1:-}" '{last[$1 "\t" $2 "\t" $3] = $4}
    END {for (k in last) if (want == "" || last[k] != 0) print k "\t" last[k]}' "$SAVED/injections.tsv" | sort
}
readback() {
  local node=$1 field=$2 pod out
  pod=$(exporter_pod "$node") || return 1
  case "$MODE" in
    fake) k get --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/introspect?gpu=0&field=$field" | tr -d '[:space:]' ;;
    dcgm)
      # dmon prints "GPU 0 <value>"; introspection would print the cache's metadata, not the value.
      out=$(k -n "$SYS" exec "$pod" -c hostengine -- dcgmi dmon -e "$field" -i 0 -c 1) || return 1
      awk '$1 == "GPU" && $2 == "0" {v = $3} END {if (v == "") exit 1; print v}' <<<"$out" ;;
  esac
}
# clear_own NODE FIELD VALUE: writes zero over VALUE, the value this run left there, or over a zero, and over nothing else.
# A card that cannot be read, or that reads something the run did not write, is left as it is.
clear_own() {
  local got
  got=$(readback "$1" "$2") || return 1
  [[ "$got" == "$3" || "$got" == 0 ]] || { echo "$1 reads $got in field $2, which this run did not write; left as it is"; return 1; }
  inject "$1" "$2" 0
}
readback_is() { local got; got=$(readback "$1" "$2") && [[ "$got" == "$3" ]]; }
# never_faulted NODE: both fields read zero, or no value at all, before this run first writes to them.
# Anything else is a reading this run did not make, and writing zero over it would hide it.
never_faulted() {
  local field got
  for field in "$FIELD_XID" "$FIELD_SBE"; do
    got=$(readback "$1" "$field") || { WHY="field $field of $1 could not be read"; return 1; }
    [[ "$got" == 0 || "$got" == N/A ]] || { WHY="$1 already reports $got in field $field, which this run did not write"; return 1; }
  done
}
# card_label NODE LABEL: every distinct value the node's exporter gives LABEL, one per line.
card_label() {
  local pod out
  pod=$(exporter_pod "$1") && out=$(k get --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/metrics") || return 1
  sed -n "s/.*[{,]$2=\"\([^\"]*\)\".*/\1/p" <<<"$out" | sort -u
}

# ---------------------------------------------------------------------------------------------------------------------
# Watches, stamped on this host by watch.py.

# watch_into FILE KIND ARGS...: the watch's kubectl is the background job itself, writing into watch.py through a process
# substitution, so stopping it ends watch.py's input and watch.py writes its end line.
watch_into() {
  local file=$1 kind=$2
  shift 2
  kubectl --context "$CONTEXT" get "$@" -w --output-watch-events -o json 2>>"$LOG" > >(python3 -I "$HERE/watch.py" "$kind" >"$file") &
  WATCH_PIDS+=("$!")
}
start_watches() {
  local dir=$1 old_uid=$2 n
  WATCH_PIDS=()
  watch_into "$dir/pods.jsonl" pod pods -A
  watch_into "$dir/nodes.jsonl" node nodes
  watch_into "$dir/endpoints.jsonl" endpointslice endpointslices -n "$NS" -l "kubernetes.io/service-name=$ENGINE"
  watch_into "$dir/nodehealths.jsonl" nodehealth nodehealths
  # Each watch must have delivered what the baseline is judged by, or its silence would read as calm.
  watches_open() {
    grep -qF "\"$old_uid\"" "$dir/pods.jsonl" && grep -qF '"ready_pods"' "$dir/endpoints.jsonl" || return 1
    for n in "${NODES[@]}"; do
      grep -qF "\"name\": \"$n\"" "$dir/nodes.jsonl" && grep -qF "\"node\": \"$n\"" "$dir/nodehealths.jsonl" || return 1
    done
  }
  wait_until "$WATCH_WAIT_S" watches_open || { WHY="the watches did not deliver the first state in $WATCH_WAIT_S s"; return 1; }
}
stop_watches() {
  ((${#WATCH_PIDS[@]} > 0)) || return 0
  kill -TERM "${WATCH_PIDS[@]}" 2>/dev/null
  wait "${WATCH_PIDS[@]}" 2>/dev/null
  # watch.py writes its end line once its input closes, a moment after its kubectl is gone; the scorer checks for it.
  sleep 2
  WATCH_PIDS=()
}

# ---------------------------------------------------------------------------------------------------------------------
# The arm's configuration: the operator's recovery and the engine's rollout.

operator_dep() {
  local dep
  dep=$(k -n "$SYS" get deploy -l control-plane=controller-manager -o jsonpath='{.items[*].metadata.name}') || return 1
  [[ -n "$dep" && "$dep" != *" "* ]] || { echo "not exactly one operator Deployment: $dep" >&2; return 1; }
  echo "$dep"
}
# operator_runs "FLAGS": every operator Pod runs the current template, with exactly these of the arms' flags, and one of
# them holds the lease.
# A new Pod acts only once it holds the lease, which the old one does not release on exit, so a repetition that started
# before the handover would time the lease's expiry as detection.
operator_runs() {
  local dep pods holder
  dep=$(k -n "$SYS" get deploy "$OPERATOR" -o json) && pods=$(k -n "$SYS" get pods -l control-plane=controller-manager -o json) &&
    holder=$(k -n "$SYS" get lease 4b07920a.lkhun9311.github.io -o jsonpath='{.spec.holderIdentity}') || return 1
  python3 -I - "$1" "$holder" 3<<<"$dep" 4<<<"$pods" <<'PY'
import json, os, sys
want, holder = set(sys.argv[1].split()), sys.argv[2].split("_")[0]
d, pods = json.load(os.fdopen(3)), json.load(os.fdopen(4))["items"]
s, n = d["status"], d["spec"].get("replicas", 1)
c = d["spec"]["template"]["spec"]["containers"][0]
live = [p for p in pods if not p["metadata"].get("deletionTimestamp")]
same = all(p["spec"]["containers"][0]["args"] == c["args"] and p["spec"]["containers"][0]["image"] == c["image"] for p in live)
flags = c["args"]
sys.exit(not (s.get("observedGeneration", 0) >= d["metadata"]["generation"]
              and s.get("updatedReplicas") == s.get("availableReplicas") == s.get("replicas") == n == len(pods) == len(live)
              and same and "--gpu-fault-source=dcgm" in flags and {f for f in flags if f.startswith(("--gpu-fault-evict", "--engine-liveness"))} == want
              and holder in [p["metadata"]["name"] for p in live]))
PY
}
# set_operator "FLAGS": the same operator with these of the arms' flags; detection and the taint stay on in all.
set_operator() {
  local args
  args=$(k -n "$SYS" get deploy "$OPERATOR" -o jsonpath='{.spec.template.spec.containers[0].args}') || { WHY="read the operator's flags"; return 1; }
  args=$(python3 -I -c 'import json, sys
keep = [a for a in json.loads(sys.argv[1] or "[]") if not a.startswith(("--gpu-fault-", "--engine-liveness-probe"))]
print(json.dumps(keep + ["--gpu-fault-source=dcgm", "--gpu-fault-exporter-selector=" + sys.argv[3]]
                 + sys.argv[2].split()))' "$args" "$1" "$EXPORTER_SELECTOR") || return 1
  chg set operator-args Deployment "$SYS" "$OPERATOR" /spec/template/spec/containers/0/args "$args" || { WHY="set the operator's flags"; return 1; }
  wait_until "$OPERATOR_WAIT_S" operator_runs "$1" || { WHY="the operator did not settle with the flags \"$1\" in $OPERATOR_WAIT_S s"; return 1; }
}

set_rollout() {
  local want=$1 wait_s=$2 live=$3 strategy=Recreate
  [[ "$want" != Surge ]] || strategy=RollingUpdate
  case "$TARGET" in
    eks) k -n "$NS" patch inferencedeployment "$ENGINE" --type merge -p "{\"spec\":{\"engine\":{\"rollout\":\"$want\"}}}" ;;
    kind)
      # The stub is served through the generic rendering, which leaves the strategy to whoever sets it.
      if [[ "$want" == Surge ]]; then
        k -n "$NS" patch deploy "$ENGINE" --type merge -p '{"spec":{"strategy":{"type":"RollingUpdate","rollingUpdate":{"maxSurge":1,"maxUnavailable":0}}}}'
      else
        k -n "$NS" patch deploy "$ENGINE" --type json -p '[{"op":"replace","path":"/spec/strategy","value":{"type":"Recreate"}}]'
      fi ;;
  esac >>"$LOG" 2>&1 || { WHY="set the engine's rollout to $want"; return 1; }
  # An engine that was frozen is replaced, so every repetition begins with one that has started and never been stopped.
  [[ -z "$FROZEN" ]] || replace_frozen || { WHY="replace the engine that was frozen"; return 1; }
  wait_until "$wait_s" converged "$strategy" "$live" || { WHY="the engine did not settle within $wait_s s on $want with liveness probe $live"; return 1; }
}

# replace_frozen: deletes the engine Pod named in FROZEN, "name uid", by that UID; one that has gone already is fine.
replace_frozen() {
  local name=${FROZEN% *} uid=${FROZEN#* } live
  echo "{\"kind\":\"DeleteOptions\",\"apiVersion\":\"v1\",\"preconditions\":{\"uid\":\"$uid\"}}" |
    k delete --raw "/api/v1/namespaces/$NS/pods/$name" -f - >>"$LOG" 2>&1 || {
    live=$(k -n "$NS" get pod "$name" --ignore-not-found -o jsonpath='{.metadata.uid}' 2>>"$LOG") && [[ "$live" != "$uid" ]] || return 1
  }
  pod_left() { local got; got=$(k -n "$NS" get pod "$name" --ignore-not-found -o jsonpath='{.metadata.uid}') && [[ "$got" != "$uid" ]]; }
  wait_until "$READ_WAIT_S" pod_left || return 1
  FROZEN=""
}

# engine_answers POD LIMIT: asks the engine itself for one token, and prints what came back.
# On EKS the tenant's NetworkPolicy lets only the gateway reach an engine, and a refused packet looks like a frozen one, so
# the question is asked inside the engine's container; the stub's image has no Python, and nothing blocks the client on kind.
engine_answers() {
  local ip
  if [[ "$TARGET" == eks ]]; then
    k -n "$NS" exec "$1" -- python3 -c "$DIRECT_PROBE" "http://localhost:$PORT/v1/chat/completions" "$MODEL" "$2"
  else
    ip=$(k -n "$NS" get pod "$1" -o jsonpath='{.status.podIP}') && [[ -n "$ip" ]] || return 1
    k -n "$RUNNER_NS" exec client -- python3 -c "$DIRECT_PROBE" "http://$ip:$PORT/v1/chat/completions" "$MODEL" "$2"
  fi
}
gave_token() { [[ "$1" == *'"token": true'* ]]; }
stopper_on() { local i; for i in 0 1; do [[ "${NODES[$i]}" != "$1" ]] || echo "stopper-$i"; done; }
# freeze_state: how many processes of the frozen container are stopped and running now; none of either means it ended.
freeze_state() {
  local cid
  cid=$(python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1]))["container"])' "$SAVED/change-freeze.json") || return 1
  k -n "$RUNNER_NS" exec "$1" -- python3 /scripts/stall.py state "$cid"
}

# ---------------------------------------------------------------------------------------------------------------------
# Preparation, once.

# check_cluster: everything that can refuse, read before anything is written.
check_cluster() {
  local n listed got
  listed=$(nodes_now) || stop "list the GPU nodes"
  mapfile -t NODES < <(cut -d' ' -f1 <<<"$listed")
  [[ ${#NODES[@]} == 2 && -n "${NODES[1]}" ]] || stop "expected exactly two Ready GPU nodes, found: ${NODES[*]}"
  SESSION_NODES=$(nodes_json) || stop "read the GPU nodes' UIDs"
  for n in "${NODES[@]}"; do
    [[ "$(k get node "$n" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}')" == 1 ]] || stop "$n does not advertise one nvidia.com/gpu"
    untainted "$n" || stop "$n already carries the gpu-fault taint, or could not be read"
    if [[ "$TARGET" == eks ]]; then
      got=$(k get node "$n" -o jsonpath='{.metadata.labels.eks\.amazonaws\.com/nodegroup} {.metadata.labels.eks\.amazonaws\.com/capacityType} {.metadata.labels.node\.kubernetes\.io/instance-type}') || stop "read the labels of $n"
      # g5.xlarge is the one type the registration prices, and it carries one A10G.
      [[ "$got" == "gpu SPOT g5.xlarge" ]] || stop "$n is '$got', not a Spot g5.xlarge of the gpu group"
      echo "$n $got" >>"$OUT/capacity.txt" || stop "record the capacity"
    fi
  done
  # Another workload on these cards, or another engine in the tenant, is not this study's to move.
  got=$(k get pods -A -o json | python3 -I -c '
import json, sys
nodes, ns, engine = sys.argv[1].split(), sys.argv[2], sys.argv[3]
for p in json.load(sys.stdin)["items"]:
    m, s = p["metadata"], p["spec"]
    asks = any(int(c.get("resources", {}).get("limits", {}).get("nvidia.com/gpu", 0)) > 0 for c in s["containers"])
    ours = m["namespace"] == ns and m.get("labels", {}).get("app.kubernetes.io/instance") == engine
    if asks and not ours and s.get("nodeName") in nodes and p["status"].get("phase") not in ("Succeeded", "Failed"):
        print(m["namespace"] + "/" + m["name"])' "${NODES[*]}" "$NS" "$GITOPS_ENGINE") || stop "list the Pods that use a GPU"
  [[ -z "$got" ]] || stop "Pods this study does not know use the GPU nodes: $(tr '\n' ' ' <<<"$got")"
  got=$(k -n "$NS" get inferencedeployments -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.labels.argocd\.argoproj\.io/instance}{"\n"}{end}') || stop "list the engines in $NS"
  [[ -z "$got" || "$got" == "$GITOPS_ENGINE $SERVING_APP" ]] || stop "the engines in $NS are not just the GitOps one: $(tr '\n' ' ' <<<"$got")"
  HAS_GITOPS_ENGINE=$got
  OPERATOR=$(operator_dep) || stop "find the operator Deployment"
  SERVICE=$(k -n "$SYS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}') && [[ -n "$SERVICE" ]] || stop "no gateway Service"
  if [[ "$TARGET" == eks ]]; then
    for n in gpu-platform-root gpu-platform-operator; do
      got=$(k -n argocd get application "$n" -o jsonpath='{.metadata.name} {.status.operationState.phase}') || stop "read Application $n"
      [[ "$got" != *" Running" ]] || stop "$n is syncing; its automated sync is not turned off under it"
    done
  fi
}

client_manifest() {
  cat <<EOF
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $RUNNER_NS}
spec:
  containers:
    - name: client
      image: $CLIENT_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "infinity"]
      volumeMounts: [{name: scripts, mountPath: /scripts}]
  volumes: [{name: scripts, configMap: {name: failover-client}}]
EOF
}
pod_phase_is() { [[ "$(k -n "$RUNNER_NS" get pod "$1" -o jsonpath='{.status.phase}')" == "$2" ]]; }
clients_ready() { [[ "$(k -n "$RUNNER_NS" get pods client stopper-0 stopper-1 -o jsonpath='{.items[*].status.conditions[?(@.type=="Ready")].status}')" == "True True True" ]]; }

prepare() {
  local n key good
  chg create runner-ns <<<"{\"apiVersion\":\"v1\",\"kind\":\"Namespace\",\"metadata\":{\"name\":\"$RUNNER_NS\"}}" ||
    stop "namespace $RUNNER_NS exists or cannot be made"
  [[ "$TARGET" != eks ]] || prepare_eks
  operator_can_move || {
    n=$(k -n "$SYS" get deploy "$OPERATOR" -o jsonpath='{.spec.template.spec.serviceAccountName}') && [[ -n "$n" ]] || stop "the operator has no service account"
    # The operator's role in the cluster can predate serving eviction, and Argo CD, which would bring it, is off.
    eviction_rbac_manifest "$n" "$SYS" | chg create rbac || stop "grant the operator the serving eviction verbs"
  }
  # The operator reads faults only for nodes that have a NodeHealth, and it does not make them itself.
  for n in "${NODES[@]}"; do
    good=$(k get nodehealths -o jsonpath="{range .items[?(@.spec.nodeName=='$n')]}{.metadata.name}{end}") || stop "list NodeHealths"
    [[ -n "$good" ]] || chg create "nodehealth-$n" <<<"{\"apiVersion\":\"platform.lkhun9311.github.io/v1\",\"kind\":\"NodeHealth\",\"metadata\":{\"name\":\"failover-$n\"},\"spec\":{\"nodeName\":\"$n\"}}" ||
      stop "NodeHealth for $n"
  done
  for n in "${NODES[@]}"; do
    wait_until "$READ_WAIT_S" readback "$n" "$FIELD_XID" || stop "field $FIELD_XID of $n cannot be read"
    never_faulted "$n" || stop "$WHY"
  done
  if [[ -n "$HAS_GITOPS_ENGINE" ]]; then
    # Its replicas and not the object: the engine comes back by the same field, and nothing that hangs off it is lost.
    chg set gitops-engine InferenceDeployment "$NS" "$GITOPS_ENGINE" /spec/replicas 0 || stop "idle $GITOPS_ENGINE"
    wait_until "$IDLE_WAIT_S" no_pods_of "$GITOPS_ENGINE" || stop "$GITOPS_ENGINE still holds its card after $IDLE_WAIT_S s"
  fi
  # Two, for every arm, so the surge's second engine is admitted; an arm with one replica never uses the second.
  chg set quota GPUQuotaPolicy - "$QUOTA_POLICY" /spec/limits/gpuCount 2 || stop "raise the quota of $NS"
  wait_until "$QUOTA_WAIT_S" quota_is_two || stop "the ResourceQuota of $NS did not reach 2 GPUs"
  [[ "$TARGET" != eks ]] || prepull_engine
  k -n "$RUNNER_NS" create configmap failover-client --from-file=load.py="$HERE/load.py" --from-file=stall.py="$HERE/stall.py" >>"$LOG" 2>&1 || stop "client ConfigMap"
  client_manifest | k create -f - >>"$LOG" 2>&1 || stop "client Pod"
  for n in 0 1; do stopper_manifest "stopper-$n" "$RUNNER_NS" "${NODES[$n]}" "$ENGINE_USER" | k create -f - >>"$LOG" 2>&1 || stop "stopper Pod on ${NODES[$n]}"; done
  wait_until "$CLIENT_WAIT_S" clients_ready || stop "the client or a stopper Pod is not Ready"
  [[ "$(k -n "$RUNNER_NS" exec client -- sha256sum /scripts/load.py | cut -d' ' -f1)" == "$(sha256sum "$HERE/load.py" | cut -d' ' -f1)" ]] ||
    stop "/scripts/load.py in the client is not the committed file"
  # The cleanup removes the key from the cluster and, with its journal entry, from this directory.
  key="failover-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  KEY=$key
  chg set gateway-key Secret "$SYS" gateway-api-keys "/data/$key" "\"$(printf %s "$TENANT" | base64 -w0)\"" || stop "gateway key"
  URL="http://$SERVICE.$SYS.svc:8080/v1/chat/completions"
  if [[ -n "$OPERATOR_IMAGE" ]]; then
    chg set operator-image Deployment "$SYS" "$OPERATOR" /spec/template/spec/containers/0/image "\"$OPERATOR_IMAGE\"" || stop "set the operator image"
  fi
  set_operator "$(arm_flags H)" || stop "operator: $WHY"
  engine_spec | chg create engine || stop "create the engine"
  wait_until "$ENGINE_CREATE_WAIT_S" k -n "$NS" get deploy "$ENGINE" || stop "the operator rendered no Deployment for the engine"
  set_rollout Recreate "$ENGINE_START_WAIT_S" no || stop "$WHY"
  # Either node can receive a fault, so a benign round trip on both proves the injection works before a repetition needs it.
  for n in "${NODES[@]}"; do
    # Asked again, because the engine took minutes to start and a real reading may have come since.
    never_faulted "$n" || stop "$WHY"
    inject "$n" "$FIELD_XID" 0 >>"$LOG" 2>&1 || stop "write zero to field $FIELD_XID of $n"
    inject "$n" "$FIELD_SBE" 1 >>"$LOG" 2>&1 || stop "the benign preflight injection failed on $n"
    wait_until "$CLEAR_WAIT_S" readback_is "$n" "$FIELD_SBE" 1 || stop "the benign preflight value was not read back on $n"
    clear_own "$n" "$FIELD_SBE" 1 >>"$LOG" 2>&1 || stop "write zero to field $FIELD_SBE of $n"
    wait_until "$CLEAR_WAIT_S" readback_is "$n" "$FIELD_SBE" 0 || stop "zero was not read back on $n"
  done
  for n in "${NODES[@]}"; do wait_until "$CLEAR_WAIT_S" untainted "$n" || stop "$n did not read clear"; done
  CARDS=$(cards_json) || stop "each node's exporter must name one card, and the two must differ"
  try_freeze
  calibrate
  {
    provenance_revision
    echo "target=$TARGET mode=$MODE run=$RUN_ID"
    echo "operator_image=$(k -n "$SYS" get deploy "$OPERATOR" -o jsonpath='{.spec.template.spec.containers[0].image}')"
    echo "engine_image=$(k -n "$NS" get deploy "$ENGINE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
    echo "cards=$CARDS"
  } >"$OUT/provenance.txt" || stop "record the provenance"
}

# cards_json: each node's card by UUID; the simulated cards of the rehearsal share one name, and real ones never do.
cards_json() {
  local n
  for n in "${NODES[@]}"; do printf '%s %s\n' "$n" "$(card_label "$n" UUID | tr '\n' ',')"; done | python3 -I -c '
import json, sys
d = {n: u.strip(",") for n, u in (l.split() for l in sys.stdin)}
assert len(d) == 2 and all(u and "," not in u for u in d.values()), d
assert sys.argv[1] != "eks" or len(set(d.values())) == 2, d
print(json.dumps(d))' "$TARGET" 2>>"$LOG"
}

quota_is_two() {
  k -n "$NS" get resourcequota -o json | python3 -I -c 'import json, sys
sys.exit(not any(q["spec"].get("hard", {}).get("requests.nvidia.com/gpu") == "2" for q in json.load(sys.stdin)["items"]))'
}

# operator_can_move: the operator's account may do everything displaceServing does, read back through the API server.
operator_can_move() {
  local sa
  local -a permission
  sa=$(k -n "$SYS" get deploy "$OPERATOR" -o jsonpath='{.spec.template.spec.serviceAccountName}') && [[ -n "$sa" ]] || return 1
  while IFS=' ' read -r -a permission; do
    [[ "$(k auth can-i "${permission[@]}" -A --as "system:serviceaccount:$SYS:$sa" 2>>"$LOG")" == yes ]] ||
      { log "operator cannot ${permission[*]}"; return 1; }
  done < <(operator_move_checks)
}

prepare_eks() {
  local n model
  chg set argo-root application.argoproj.io argocd gpu-platform-root /spec/syncPolicy/automated absent || stop "turn off gpu-platform-root's automated sync"
  chg set argo-operator application.argoproj.io argocd gpu-platform-operator /spec/syncPolicy/automated absent || stop "turn off gpu-platform-operator's automated sync"
  # Created and never applied: a cluster that already runs an exporter under these names is refused and keeps it.
  kubectl kustomize config/dcgm-exporter-fault | chg create exporter || stop "create the fault exporter"
  wait_until "$EXPORTER_WAIT_S" exporter_everywhere || stop "the fault exporter did not start on both nodes"
  for n in "${NODES[@]}"; do
    wait_until "$READ_WAIT_S" card_label "$n" UUID || stop "the exporter on $n cannot be read"
    model=$(card_label "$n" modelName) && [[ "$model" == "NVIDIA A10G" ]] || stop "$n carries '$model', not one NVIDIA A10G"
  done
  # The cluster must accept the engine before anything waits on it.
  engine_spec | k create --dry-run=server -f - >>"$LOG" 2>&1 || stop "the cluster refuses the engine spec, so its CRD is not this study's"
}
exporter_everywhere() {
  local n
  for n in "${NODES[@]}"; do
    [[ "$(k -n "$SYS" get pod "$(exporter_pod "$n")" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == True ]] || return 1
  done
}

# prepull_engine: the vLLM image is on both nodes before any repetition, so no move times a pull of it.
# The weights are still downloaded on every start, into the rendered emptyDir, which is the same for every move.
prepull_engine() {
  local img i
  img=$(engine_spec | sed -n 's/^  image: //p')
  [[ -n "$img" ]] || stop "no image in the engine spec"
  for i in 0 1; do
    k create -f - >>"$LOG" 2>&1 <<EOF || stop "prepull on ${NODES[$i]}"
apiVersion: v1
kind: Pod
metadata: {name: prepull-$i, namespace: $RUNNER_NS}
spec:
  restartPolicy: Never
  nodeName: ${NODES[$i]}
  tolerations: [{operator: Exists}]
  containers: [{name: pull, image: "$img", command: ["true"]}]
EOF
  done
  prepulled() { pod_phase_is prepull-0 Succeeded && pod_phase_is prepull-1 Succeeded; }
  wait_until "$PREPULL_WAIT_S" prepulled || stop "the engine image did not land on both nodes within $PREPULL_WAIT_S s"
}

engine_spec() {
  case "$TARGET" in
    eks) eks_engine_spec "$ENGINE" "$MODEL" Recreate ;;
    kind) cat <<EOF ;;
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $ENGINE, namespace: $NS}
spec:
  model: {name: $MODEL, storageUri: "stub://failover?ready-after-ms=15000&tokens=4&usage=request&finish-reasons=on"}
  image: $STUB_IMAGE
  gpuCount: 1
  replicas: 1
  port: $PORT
EOF
  esac
}

# try_freeze: one freeze and thaw of the engine before any repetition rests on it, too short for a probe to give it up.
# The answer before is what makes the silence after mean something.
try_freeze() {
  local eng name uid node got
  eng=$(engine_pod) && read -r name uid node <<<"$eng" || stop "no single Ready engine"
  got=$(engine_answers "$name" 10 2>>"$LOG") && gave_token "$got" || stop "the engine did not answer a direct request: $got"
  # Replaced before the first repetition, like any engine that was stopped.
  FROZEN="$name $uid"
  chg freeze freeze "$NS" "$name" "$RUNNER_NS" "$(stopper_on "$node")" >"$OUT/freeze-trial.json" || stop "the engine could not be frozen"
  got=$(engine_answers "$name" 3 2>>"$LOG") && ! gave_token "$got" || stop "a frozen engine still answered: $got"
  chg undo freeze || stop "the engine could not be thawed"
  got=$(engine_answers "$name" 10 2>>"$LOG") && gave_token "$got" || stop "the thawed engine did not answer: $got"
}

# client ARGS...: load.py in the client Pod.
client() {
  kubectl --context "$CONTEXT" -n "$RUNNER_NS" exec client -- python3 /scripts/load.py --url "$URL" --key "$KEY" --model "$MODEL" \
    --timeout-s "$LOAD_TIMEOUT_S" "$@"
}
# calibrate: keeps the questions the healthy engine answers right three times in a row, before any fault.
# A question it gets wrong would show a broken recovery that never happened.
calibrate() {
  local n
  client --calibrate --questions "$("${TARGET}_questions")" >"$OUT/questions.json" 2>"$OUT/calibration.jsonl" &
  LOAD_PID=$!
  calibrated() { ! kill -0 "$LOAD_PID"; }
  wait_until "$CALIBRATE_WAIT_S" calibrated || stop "the engine did not answer the questions within $CALIBRATE_WAIT_S s"
  LOAD_PID=""
  n=$(python3 -I -c 'import json,sys; print(len(json.load(open(sys.argv[1]))))' "$OUT/questions.json" 2>>"$LOG") && ((n >= MIN_QUESTIONS)) ||
    stop "the healthy engine answered ${n:-no} questions right, fewer than $MIN_QUESTIONS; see calibration.jsonl"
}

# ---------------------------------------------------------------------------------------------------------------------
# One repetition.

# meta DIR KEY JSON...: merges into rep.json as the repetition goes, so what stops it later loses nothing seen before.
meta() {
  python3 -I - "$@" <<'PY'
import json, os, sys
path = os.path.join(sys.argv[1], "rep.json")
m = json.load(open(path)) if os.path.exists(path) else {}
args = sys.argv[2:]
m.update({k: json.loads(v) for k, v in zip(args[::2], args[1::2])})
with open(path + ".tmp", "w") as f:
    json.dump(m, f, indent=1, sort_keys=True)
os.replace(path + ".tmp", path)
PY
}
bool() { if "$@" >>"$LOG" 2>&1; then echo true; else echo false; fi; }

run_rep() {
  local tag=$1 dir=$OUT/reps/$1 name uid faulted other n eng nodes field value=null seen="" t0 left inject_pid="" freeze_pid="" inject_ok=null freeze_ok=null
  mkdir "$dir" && meta "$dir" protocol 3 window_s "$WINDOW" tag "\"$tag\"" target "\"$TARGET\"" complete false session_nodes "$SESSION_NODES" cards "$CARDS" \
    engine_ns "\"$NS\"" engine "\"$ENGINE\"" runner_ns "\"$RUNNER_NS\"" || { WHY="its directory could not be written"; return 1; }
  set_operator "$(arm_flags "$tag" | paste -sd' ')" || return 1
  if arm_liveness "$tag"; then n=yes; else n=no; fi
  set_rollout "$(arm_rollout "$tag")" "$ROLL_WAIT_S" "$n" || return 1
  # The setup can take a cold start, so the measurement's own budget is checked again once it is done.
  if (($(date +%s) + $(measure_budget_s "$tag" "$WINDOW") > CAP)); then
    WHY="after its setup, its measurement would pass the deadline"
    return 1
  fi
  # A replacement since the session began is another card, whatever its name.
  nodes=$(nodes_json) && [[ "$nodes" == "$SESSION_NODES" ]] || { WHY="the Ready GPU nodes are not the two the session began with"; return 1; }
  eng=$(engine_pod) || { WHY="no single Ready engine"; return 1; }
  read -r name uid faulted <<<"$eng"
  for n in "${NODES[@]}"; do
    [[ "$n" == "$faulted" ]] || other=$n
    for field in "$FIELD_XID" "$FIELD_SBE"; do
      readback_is "$n" "$field" 0 || { WHY="field $field of $n does not read 0 before the repetition"; return 1; }
    done
    untainted "$n" || { WHY="$n is tainted before the repetition"; return 1; }
  done
  if load_running; then
    kill_load
    nap 5
    ! load_running || { WHY="a load client is still running"; return 1; }
  fi
  log "$tag: engine $name on $faulted, other $other"
  meta "$dir" nodes_start "$nodes" faulted "\"$faulted\"" other "\"$other\"" old_pod "{\"name\": \"$name\", \"uid\": \"$uid\"}" || return 1
  # Read off the Pod that is about to be stopped, and not taken from the flag.
  n=$(k -n "$NS" get pod "$name" -o jsonpath='{.spec.containers[0].livenessProbe.periodSeconds}') || { WHY="the engine's probes could not be read"; return 1; }
  meta "$dir" liveness_period_s "${n:-null}" || return 1
  # The same question the frozen engine is asked later, so that its silence then is not a blocked path.
  n=$(engine_answers "$name" 10 2>>"$LOG") && gave_token "$n" || { WHY="the engine did not answer a direct request: $n"; return 1; }
  meta "$dir" direct_before "$n" || return 1
  start_watches "$dir" "$uid" || return 1

  # The clock is probed before the first request and after the last record, so no request ran outside the two.
  clock_probe >"$dir/clock-before.json" || { WHY="the client's clock could not be read"; return 1; }
  client --questions "$(<"$OUT/questions.json")" --interval-s "$LOAD_INTERVAL_S" --duration-s 7200 --stop-file "/tmp/stop-$tag" >"$dir/load.jsonl" 2>"$dir/load.err" &
  LOAD_PID=$!
  wait_until 20 test -s "$dir/load.jsonl" || { WHY="the load did not start"; return 1; }
  nap "$STEADY_S"

  t0=$(now)
  # Side by side, so the signal and the stall are one event and neither arm sees one long before the other.
  if arm_signals "$tag"; then inject "$faulted" "$FIELD_XID" 79 >>"$LOG" 2>&1 & inject_pid=$!; fi
  if arm_stalls "$tag"; then chg freeze freeze "$NS" "$name" "$RUNNER_NS" "$(stopper_on "$faulted")" >"$dir/freeze.json" & freeze_pid=$!; fi
  # shellcheck disable=SC2206 # empty when the arm has neither
  FAULT_PIDS=($inject_pid $freeze_pid)
  if [[ -n "$inject_pid" ]]; then if wait "$inject_pid"; then inject_ok=true; else inject_ok=false; fi; value='"79"'; fi
  if [[ -n "$freeze_pid" ]]; then if wait "$freeze_pid"; then freeze_ok=true; else freeze_ok=false; fi; FROZEN="$name $uid"; fi
  FAULT_PIDS=()
  meta "$dir" t_fault0 "$t0" t_fault1 "$(now)" value "$value" inject_ok "$inject_ok" freeze_ok "$freeze_ok"
  if [[ "$freeze_ok" == true ]]; then
    n=$(engine_answers "$name" 10 2>>"$LOG") || n='{"token": null}'
    meta "$dir" direct_after "$n" freeze "$(cat "$dir/freeze.json")"
  fi
  if [[ -n "$inject_pid" ]]; then
    # A read just after the write can still show the value before it.
    for n in 1 2 3 4 5; do
      seen=$(readback "$faulted" "$FIELD_XID" 2>>"$LOG") && [[ "$seen" == 79 ]] && break
      nap 1
    done
    meta "$dir" stimulus_seen "\"$seen\""
  fi

  # The window is counted from t0 in every arm, whatever happens in it.
  left=$WINDOW
  arm_signals "$tag" || left=$QUIET_S
  left=$((${t0%.*} + left + 2 - $(date +%s)))
  ((left <= 0)) || nap "$left"
  meta "$dir" t_window_end "$(now)" engine_end "$(engine_at_end "$faulted" "$other")"
  if [[ "$freeze_ok" == true ]]; then
    n=$(freeze_state "$(stopper_on "$faulted")" 2>>"$LOG") || n=null
    meta "$dir" freeze_end "$n"
  fi

  # A load that will not stop leaves no end line and is INVALID for that, but what its clients saw before is kept.
  stop_load "/tmp/stop-$tag" || log "$tag: the load did not stop cleanly"
  clock_probe >"$dir/clock-after.json" || log "$tag: clock probe failed"
  stop_watches
  nodes=$(nodes_json) || nodes=null
  # The evidence is whole before the engine is thawed and the signal cleared, so neither is part of any arm.
  [[ -z "$freeze_pid" ]] || chg undo freeze || { WHY="the frozen engine could not be thawed"; exit_after=1; return 1; }
  if [[ -n "$inject_pid" ]]; then
    clear_own "$faulted" "$FIELD_XID" 79 >>"$LOG" 2>&1 || log "$tag: the signal was not cleared"
    wait_until "$CLEAR_WAIT_S" untainted "$faulted" || log "$tag: $faulted still tainted $CLEAR_WAIT_S s after the clear"
  fi
  meta "$dir" nodes_end "$nodes" complete true \
    clock "[$(cat "$dir/clock-before.json"), $(grep . "$dir/clock-after.json" || echo null)]" || { WHY="its record could not be written"; return 1; }
  ! load_running || { WHY="its load is still running, so the next one would share the engine"; exit_after=1; }
}

# engine_at_end FAULTED OTHER: the one Ready engine when the window ends, with every card its container and the two nodes'
# exporters name, or null when there is none; a source that failed names no card, so it is seen as unread.
engine_at_end() {
  local eng name uid node mine=""
  eng=$(engine_pod 2>>"$LOG") && read -r name uid node <<<"$eng" || { echo null; return; }
  if [[ "$TARGET" == eks ]]; then
    mine=$(k -n "$NS" exec "$name" -- nvidia-smi --query-gpu=uuid --format=csv,noheader 2>>"$LOG") ||
      # Without nvidia-smi in the image, CUDA's own answer from inside the engine's container, in the same GPU-<uuid> form.
      mine=$(k -n "$NS" exec "$name" -- python3 -c 'import torch
for i in range(torch.cuda.device_count()): print("GPU-" + str(torch.cuda.get_device_properties(i).uuid))' 2>>"$LOG") || mine=""
  fi
  python3 -I -c 'import json, sys
pod, uid, node, mine, faulted, other = sys.argv[1:]
print(json.dumps({"pod": pod, "uid": uid, "node": node, "engine_uuids": sorted(set(mine.split())), "faulted_uuids": faulted.split(), "other_uuids": other.split()}))' \
    "$name" "$uid" "$node" "$mine" "$(card_label "$1" UUID 2>>"$LOG")" "$(card_label "$2" UUID 2>>"$LOG")"
}

# load_running: treats an unreadable Pod as occupied because starting another client could overlap an unseen process.
load_running() {
  local state
  state=$(k -n "$RUNNER_NS" exec client -- python3 -c 'import os
running = False
for p in os.listdir("/proc"):
    if p.isdigit() and int(p) != os.getpid():
        try:
            running = running or b"/scripts/load.py" in open(f"/proc/{p}/cmdline", "rb").read()
        except OSError:
            pass
print("running" if running else "stopped")' 2>>"$LOG") || return 0
  [[ "$state" != stopped ]]
}
# kill_load: ends any load.py left in the client Pod, so a client that missed its stop file cannot overlap the next one.
kill_load() {
  k -n "$RUNNER_NS" exec client -- python3 -c 'import os, signal
for p in os.listdir("/proc"):
    if p.isdigit() and int(p) != os.getpid():
        try:
            if b"/scripts/load.py" in open(f"/proc/{p}/cmdline", "rb").read():
                os.kill(int(p), signal.SIGKILL)
        except OSError:
            pass' >>"$LOG" 2>&1
}
# stop_load STOPFILE: asks the client to stop and waits for its last request, which is bounded by its own timeout.
# Past the bound it kills the client, which may leave load.jsonl without its end line, and says so by failing.
stop_load() {
  local end=$(($(date +%s) + STOP_LOAD_WAIT_S)) asked=""
  while kill -0 "$LOAD_PID" 2>/dev/null; do
    [[ -n "$asked" ]] || { k -n "$RUNNER_NS" exec client -- touch "$1" >>"$LOG" 2>&1 && asked=1; }
    if (($(date +%s) >= end)); then
      kill_load
      kill "$LOAD_PID" 2>/dev/null
      LOAD_PID=""
      return 1
    fi
    nap 1
  done
  LOAD_PID=""
}
# clock_probe: the client Pod's clock against this host's, as offset = client - midpoint, within half the round trip.
# load.py stamps on the client's clock; score.py moves those stamps onto this host's with these two probes.
clock_probe() {
  local a b c
  a=$(now)
  c=$(k -n "$RUNNER_NS" exec client -- python3 -c 'import time; print(repr(time.time()))') || return 1
  b=$(now)
  python3 -I -c 'import json,sys; a,b,c = map(float, sys.argv[1:4]); print(json.dumps({"offset_s": c - (a + b) / 2, "half_rtt_s": (b - a) / 2}))' "$a" "$b" "$c"
}

# end_rep: a repetition that stopped early leaves its watches, its load and possibly its fault, which the next would inherit.
# An engine it could not thaw ends the study, because the next repetition would begin with it.
end_rep() {
  local node uid field last
  stop_watches
  [[ -z "$LOAD_PID" ]] || { kill_load; kill "$LOAD_PID" 2>/dev/null; LOAD_PID=""; }
  chg undo freeze || { log "the frozen engine could not be thawed"; exit_after=1; }
  while IFS=$'\t' read -r node uid field last; do
    [[ "$(k get node "$node" --ignore-not-found -o jsonpath='{.metadata.uid}' 2>>"$LOG")" != "$uid" ]] || clear_own "$node" "$field" "$last" >>"$LOG" 2>&1
  done < <(injected pending)
}

run_study() {
  local tag before="" need exit_after=""
  for tag in $ARMS; do
    need=$(($(setup_budget_s "$tag" "$before") + $(measure_budget_s "$tag" "$WINDOW")))
    if (($(date +%s) + need > CAP)); then
      log "$tag NOT RUN: its $need s would pass the deadline"
      echo "$tag its $need s would pass the deadline" >>"$OUT/not-run.txt"
      continue
    fi
    before=$tag
    WHY="a record could not be written"
    if ! run_rep "$tag"; then
      log "$tag stopped: $WHY"
      echo "$tag $WHY" >>"$OUT/rep-stops.txt"
      # Its directory stays, and the scorer counts it as a repetition that has no verdict.
      meta "$OUT/reps/$tag" stopped "$(python3 -I -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$WHY")"
      end_rep
    fi
    [[ -z "$exit_after" ]] || { log "no further repetition: $WHY"; echo "after $tag: $WHY" >>"$OUT/not-run.txt"; break; }
  done
}

# publish: the verdict is there whole or not at all, and a verdict that could not be written is not a pass.
publish() {
  local rc
  python3 -I "$HERE/score.py" "$OUT/reps" --json "$OUT/verdict.json" >"$OUT/verdict.txt.tmp" 2>>"$LOG"
  rc=$?
  mv "$OUT/verdict.txt.tmp" "$OUT/verdict.txt" && [[ -s "$OUT/verdict.txt" && -s "$OUT/verdict.json" ]] || { log "the verdict could not be written"; return 1; }
  cat "$OUT/verdict.txt"
  return "$rc"
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
log "serving failover: target $TARGET, repetitions $ARMS, run $RUN_ID, out $OUT"
check_cluster
prepare
run_study
publish
exit
