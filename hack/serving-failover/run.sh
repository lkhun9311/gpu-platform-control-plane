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
#   - the operator's image and its fault path flags, with --gpu-fault-evict-serving in every arm but C and D;
#   - on EKS, config/dcgm-exporter-fault, the exporter with its own host engine so dcgmi can inject into its cache;
#   - a NodeHealth for each GPU node that has none, and the eviction verbs when the operator's role lacks them;
#   - the GitOps engine's replicas to 0, so its card is free, and the tenant's GPU quota to 2 for the surge.
# It deletes nothing it did not create.
#
# Environment:
#   TARGET            eks or kind (required)
#   CONTEXT           kube context (required, never the default); on eks repeated in CONFIRM_CONTEXT
#   DEADLINE          epoch seconds by which this run must have finished its cleanup (required)
#   OPERATOR_IMAGE    eks: the operator image built from this commit, by digest (required on eks)
#   CTRL_WINDOW       kind only: seconds the control arms watch the engine stay (the registered 600 s on eks)
#   ARMS              kind only: some of the registered repetitions, in the registered order
#   KEEP              kind only: 1 leaves this run's changes in place
#
# Exit 0 is a passing score and a cleanup that undid everything; anything else is 1, or 2 for a refusal that touched nothing.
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
CTRL_WINDOW=${CTRL_WINDOW:-$CONTROL_S}
[[ "$CTRL_WINDOW" =~ ^[1-9][0-9]{0,3}$ ]] || refuse "CTRL_WINDOW must be a number of seconds"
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
    ((CTRL_WINDOW == CONTROL_S)) || refuse "TARGET=eks needs the registered CTRL_WINDOW of $CONTROL_S s"
    [[ "${KEEP:-0}" == 0 ]] || refuse "TARGET=eks always cleans up; KEEP=$KEEP is refused"
    MODE=dcgm NS=serve-a TENANT=serve-a ENGINE=failover MODEL=qwen25-failover PORT=8000
    GITOPS_ENGINE=qwen25-3b-holdcap QUOTA_POLICY=serve-a-quota
    EXPORTER_SELECTOR=app.kubernetes.io/component=dcgm-exporter
    PROBE_IMAGE=$EKS_PROBE_IMAGE PROBE_PASS="Test PASSED"
    ;;
  kind)
    [[ "$CONTEXT" == kind-* ]] || refuse "TARGET=kind needs a kind context"
    MODE=fake NS=failover TENANT=failover ENGINE=eng MODEL=stub PORT=8090
    GITOPS_ENGINE=gitops-engine QUOTA_POLICY=failover-quota
    EXPORTER_SELECTOR=app.kubernetes.io/component=gpu-simulator
    PROBE_IMAGE=$CLIENT_IMAGE PROBE_PASS="probe ok"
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
SESSION_NODES="" NODES=() CHILDREN=() WATCH_PIDS=() LOAD_PID="" WHY=""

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

# converged STRATEGY: the engine Deployment carries STRATEGY, has finished the rollout that put it there, and runs one
# Ready Pod and nothing else.
# The strategy is part of the test because the operator renders an InferenceDeployment change a moment later, so the
# Deployment of the previous arm would otherwise read as converged.
converged() {
  k -n "$NS" get deploy "$ENGINE" -o json | python3 -I -c '
import json, sys
d = json.load(sys.stdin); s = d.get("status", {})
ok = (d["spec"].get("strategy", {}).get("type") == sys.argv[1]
      and s.get("observedGeneration", 0) >= d["metadata"]["generation"] and s.get("replicas") == 1
      and s.get("updatedReplicas") == 1 and s.get("readyReplicas") == 1 and s.get("availableReplicas") == 1)
sys.exit(0 if ok else 1)' "$1" && engine_pod >/dev/null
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
    fake) echo '{}' | k create --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/inject?gpu=0&field=$field&value=$value&offset=$FAULT_OFFSET_S" -f - ;;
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
# operator_runs yes|no: every operator Pod runs the current template, with serving recovery on or off as asked, and one of
# them holds the lease.
# A new Pod acts only once it holds the lease, which the old one does not release on exit, so a repetition that started
# before the handover would time the lease's expiry as detection.
operator_runs() {
  local dep pods holder
  dep=$(k -n "$SYS" get deploy "$OPERATOR" -o json) && pods=$(k -n "$SYS" get pods -l control-plane=controller-manager -o json) &&
    holder=$(k -n "$SYS" get lease 4b07920a.lkhun9311.github.io -o jsonpath='{.spec.holderIdentity}') || return 1
  python3 -I - "$1" "$holder" 3<<<"$dep" 4<<<"$pods" <<'PY'
import json, os, sys
want, holder = sys.argv[1] == "yes", sys.argv[2].split("_")[0]
d, pods = json.load(os.fdopen(3)), json.load(os.fdopen(4))["items"]
s, n = d["status"], d["spec"].get("replicas", 1)
c = d["spec"]["template"]["spec"]["containers"][0]
live = [p for p in pods if not p["metadata"].get("deletionTimestamp")]
same = all(p["spec"]["containers"][0]["args"] == c["args"] and p["spec"]["containers"][0]["image"] == c["image"] for p in live)
flags = c["args"]
sys.exit(not (s.get("observedGeneration", 0) >= d["metadata"]["generation"]
              and s.get("updatedReplicas") == s.get("availableReplicas") == s.get("replicas") == n == len(pods) == len(live)
              and same and "--gpu-fault-source=dcgm" in flags and ("--gpu-fault-evict-serving" in flags) == want
              and holder in [p["metadata"]["name"] for p in live]))
PY
}
# set_operator yes|no: the same operator with its serving recovery on or off; detection and the taint stay on in both.
set_operator() {
  local args
  args=$(k -n "$SYS" get deploy "$OPERATOR" -o jsonpath='{.spec.template.spec.containers[0].args}') || { WHY="read the operator's flags"; return 1; }
  args=$(python3 -I -c 'import json, sys
keep = [a for a in json.loads(sys.argv[1] or "[]") if not a.startswith("--gpu-fault-")]
print(json.dumps(keep + ["--gpu-fault-source=dcgm", "--gpu-fault-exporter-selector=" + sys.argv[3]]
                 + (["--gpu-fault-evict-serving"] if sys.argv[2] == "yes" else [])))' "$args" "$1" "$EXPORTER_SELECTOR") || return 1
  chg set operator-args Deployment "$SYS" "$OPERATOR" /spec/template/spec/containers/0/args "$args" || { WHY="set the operator's flags"; return 1; }
  wait_until "$OPERATOR_WAIT_S" operator_runs "$1" || { WHY="the operator did not settle with serving recovery $1 in $OPERATOR_WAIT_S s"; return 1; }
}

set_rollout() {
  local want=$1 wait_s=$2 strategy=Recreate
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
  wait_until "$wait_s" converged "$strategy" || { WHY="the engine did not settle within $wait_s s on $want"; return 1; }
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
client_ready() { [[ "$(k -n "$RUNNER_NS" get pod client -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == True ]]; }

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
  k -n "$RUNNER_NS" create configmap failover-client --from-file=load.py="$HERE/load.py" >>"$LOG" 2>&1 || stop "client ConfigMap"
  client_manifest | k create -f - >>"$LOG" 2>&1 || stop "client Pod"
  wait_until "$CLIENT_WAIT_S" client_ready || stop "client Pod not Ready"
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
  set_operator yes || stop "operator: $WHY"
  engine_spec | chg create engine || stop "create the engine"
  wait_until "$ENGINE_CREATE_WAIT_S" k -n "$NS" get deploy "$ENGINE" || stop "the operator rendered no Deployment for the engine"
  set_rollout Recreate "$ENGINE_START_WAIT_S" || stop "$WHY"
  # Either node can receive a fault, so a benign round trip on both proves the injection works before a repetition needs it.
  for n in "${NODES[@]}"; do
    # Asked again, because the engine took minutes to start and a real reading may have come since.
    never_faulted "$n" || stop "$WHY"
    inject "$n" "$FIELD_SBE" 1 >>"$LOG" 2>&1 || stop "the benign preflight injection failed on $n"
    wait_until "$CLEAR_WAIT_S" readback_is "$n" "$FIELD_SBE" 1 || stop "the benign preflight value was not read back on $n"
    for key in "$FIELD_SBE" "$FIELD_XID"; do inject "$n" "$key" 0 >>"$LOG" 2>&1 || stop "write zero to field $key of $n"; done
    wait_until "$CLEAR_WAIT_S" readback_is "$n" "$FIELD_SBE" 0 || stop "zero was not read back on $n"
  done
  for n in "${NODES[@]}"; do wait_until "$CLEAR_WAIT_S" untainted "$n" || stop "$n did not read clear"; done
  CARDS=$(cards_json) || stop "each node's exporter must name one card, and the two must differ"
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
  local tag=$1 dir=$OUT/reps/$1 name uid faulted other n eng nodes field="" value=null inject_ok=null seen="" load_t0 t0 t1 clear0=null clear_ok=null
  mkdir "$dir" && meta "$dir" protocol 2 tag "\"$tag\"" target "\"$TARGET\"" complete false session_nodes "$SESSION_NODES" cards "$CARDS" \
    engine_ns "\"$NS\"" engine "\"$ENGINE\"" runner_ns "\"$RUNNER_NS\"" || { WHY="its directory could not be written"; return 1; }
  if arm_recovers "$tag"; then n=yes; else n=no; fi
  set_operator "$n" || return 1
  set_rollout "$(arm_rollout "$tag")" "$ROLL_WAIT_S" || return 1
  # The setup can take a cold start, so the measurement's own budget is checked again once it is done.
  if (($(date +%s) + $(measure_budget_s "$tag" "$CTRL_WINDOW") > CAP)); then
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
  start_watches "$dir" "$uid" || return 1

  # The clock is probed before the first request and after the last record, so no request ran outside the two.
  clock_probe >"$dir/clock-before.json" || { WHY="the client's clock could not be read"; return 1; }
  client --questions "$(<"$OUT/questions.json")" --interval-s "$LOAD_INTERVAL_S" --duration-s 7200 --stop-file "/tmp/stop-$tag" >"$dir/load.jsonl" 2>"$dir/load.err" &
  LOAD_PID=$!
  load_t0=$(date +%s)
  wait_until 20 test -s "$dir/load.jsonl" || { WHY="the load did not start"; return 1; }
  nap "$STEADY_S"

  case "$tag" in
    N*) field="" ;;
    B*) field=$FIELD_SBE value='"1"' ;;
    *) field=$FIELD_XID value='"79"' ;;
  esac
  t0=$(now)
  [[ -z "$field" ]] || inject_ok=$(bool inject "$faulted" "$field" "${value//\"/}")
  t1=$(now)
  meta "$dir" value "$value" inject_ok "$inject_ok" t_inj0 "$t0" t_inj1 "$t1"
  if [[ -n "$field" ]]; then
    # A read just after the write can still show the value before it.
    for n in 1 2 3 4 5; do
      seen=$(readback "$faulted" "$field" 2>>"$LOG") && [[ "\"$seen\"" == "$value" ]] && break
      nap 1
    done
    meta "$dir" stimulus_seen "\"$seen\""
  fi

  case "$tag" in
    [ES]*) follow_recovery "$dir" "$tag" "$uid" "$faulted" "$other" "${t0%.*}" ;;
    [CD]*) nap $((CTRL_WINDOW + 1)) ;;
    *) nap "$QUIET_S" ;;
  esac
  meta "$dir" t_window_end "$(now)"

  # The load goes on through the clear and the probe, so traffic never stops while the fault is on.
  if [[ -n "$field" ]]; then
    clear0=$(now)
    clear_ok=$(bool clear_own "$faulted" "$field" "${value//\"/}")
    meta "$dir" t_clear0 "$clear0" clear_ok "$clear_ok"
    wait_until "$CLEAR_WAIT_S" untainted "$faulted" || log "$tag: $faulted still tainted $CLEAR_WAIT_S s after the clear"
    [[ "$tag" != [ES]* ]] || return_probe "$dir" "$faulted" "$tag"
  fi
  # A load that will not stop leaves no end line and is INVALID for that, but what its clients saw before is kept.
  stop_load "/tmp/stop-$tag" || log "$tag: the load did not stop cleanly"
  clock_probe >"$dir/clock-after.json" || log "$tag: clock probe failed"
  stop_watches
  nodes=$(nodes_json) || nodes=null
  meta "$dir" nodes_end "$nodes" load_ran_s "$(($(date +%s) - load_t0))" complete true \
    clock "[$(cat "$dir/clock-before.json"), $(grep . "$dir/clock-after.json" || echo null)]" || { WHY="its record could not be written"; return 1; }
  ! load_running || { WHY="its load is still running, so the next one would share the engine"; exit_after=1; }
}

# follow_recovery DIR TAG OLD_UID FAULTED OTHER T0: watches the engine move and the client recover, and takes the two GPU
# readings around the recovery, until 120 s without a failed request have passed or the bound and those 120 s have.
follow_recovery() {
  local dir=$1 tag=$2 old=$3 faulted=$4 other=$5 end=$(($6 + RECOVER_BOUND_S + SUSTAIN_S + LOAD_TIMEOUT_S)) name="" uid node after="" state="" first="" second
  ((end <= CAP)) || end=$CAP
  while (($(date +%s) < end)); do
    # engine_pod answers only for a single Pod, so the old one is gone once another UID is seen.
    if [[ -z "$after" ]] && read -r name uid node < <(engine_pod 2>/dev/null) && [[ "$uid" != "$old" && "$node" == "$other" ]]; then
      after=$(python3 -I -c 'import json,sys,time; print(time.time() + json.load(open(sys.argv[1]))["offset_s"])' "$dir/clock-before.json")
      log "$tag: engine moved: $name on $node"
    fi
    if [[ -n "$after" ]]; then
      state=$(python3 -I "$HERE/score.py" --progress "$dir/load.jsonl" --after "$after" 2>>"$LOG")
      if [[ "$TARGET" == eks && -z "$first" && "$state" != waiting && -n "$state" ]]; then
        first=$(gpu_sample "$name" "$uid" "$faulted" "$other")
        meta "$dir" gpu_samples "[$first]"
      fi
      if [[ "$state" == sustained ]]; then
        log "$tag: $SUSTAIN_S s without a failed request"
        if [[ "$TARGET" == eks ]]; then
          second=$(gpu_sample "$name" "$uid" "$faulted" "$other")
          meta "$dir" gpu_samples "[$first, $second]"
        fi
        return 0
      fi
    fi
    nap 2
  done
  log "$tag: no sustained recovery within the bound"
}

# gpu_sample POD UID FAULTED OTHER: the engine's card and its own count of answers, with when the count was read.
# Every UUID each source gives is kept, and a source that failed gives none, so an ambiguous reading is seen as one.
gpu_sample() {
  local pod=$1 mine count t0 t1
  mine=$(k -n "$NS" exec "$pod" -- nvidia-smi --query-gpu=uuid --format=csv,noheader 2>>"$LOG") ||
    # Without nvidia-smi in the image, CUDA's own answer from inside the engine's container, in the same GPU-<uuid> form.
    mine=$(k -n "$NS" exec "$pod" -- python3 -c 'import torch
for i in range(torch.cuda.device_count()): print("GPU-" + str(torch.cuda.get_device_properties(i).uuid))' 2>>"$LOG") || mine=""
  t0=$(now)
  count=$(timeout -k 5 "$CALL_S" bash "$HERE/engine-success.sh" "$CONTEXT" "$NS" "$pod" "$PORT" 2>>"$LOG") || count=""
  t1=$(now)
  python3 -I -c 'import json, sys
pod, uid, t0, t1, count, mine, faulted, other = sys.argv[1:]
print(json.dumps({"pod": pod, "pod_uid": uid, "t0": float(t0), "t1": float(t1), "success": float(count) if count else None,
                  "engine_uuids": sorted(set(mine.split())), "faulted_uuids": faulted.split(), "other_uuids": other.split()}))' \
    "$pod" "$2" "$t0" "$t1" "$count" "$mine" "$(card_label "$3" UUID 2>>"$LOG")" "$(card_label "$4" UUID 2>>"$LOG")"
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

# return_probe DIR NODE TAG: a one-GPU Pod the scheduler must place on the cleared node, through its usual filters.
return_probe() {
  local dir=$1 node=$2 name cmd="" t_end phase got
  name="probe-${3,,}"
  [[ "$TARGET" == eks ]] || cmd='command: ["python3", "-c", "print(\"probe ok\")"]'
  k create -f - >>"$LOG" 2>&1 <<EOF || { meta "$dir" return_probe '{"ok": false, "why": "create"}'; return; }
apiVersion: v1
kind: Pod
metadata: {name: $name, namespace: $RUNNER_NS}
spec:
  restartPolicy: Never
  tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms: [{matchExpressions: [{key: kubernetes.io/hostname, operator: In, values: ["$node"]}]}]
  containers:
    - name: probe
      image: $PROBE_IMAGE
      imagePullPolicy: IfNotPresent
      resources: {limits: {nvidia.com/gpu: 1}}
      $cmd
EOF
  probe_ended() { pod_phase_is "$name" Succeeded || pod_phase_is "$name" Failed; }
  wait_until "$PROBE_WAIT_S" probe_ended
  # Read before the logs and the delete, so they are not counted into the time the probe took.
  t_end=$(now)
  phase=$(k -n "$RUNNER_NS" get pod "$name" -o jsonpath='{.status.phase}')
  got=$(k -n "$RUNNER_NS" get pod "$name" -o jsonpath='{.spec.nodeName}')
  k -n "$RUNNER_NS" logs "$name" >"$dir/probe.log" 2>>"$LOG"
  k -n "$RUNNER_NS" delete pod "$name" --wait=false >>"$LOG" 2>&1
  meta "$dir" return_probe "$(python3 -I -c 'import json, sys
phase, node, t_end, log, want = sys.argv[1:]
print(json.dumps({"ok": phase == "Succeeded" and want in open(log).read(), "phase": phase, "node": node, "t_end": float(t_end)}))' \
    "$phase" "$got" "$t_end" "$dir/probe.log" "$PROBE_PASS")"
}

# end_rep: a repetition that stopped early leaves its watches, its load and possibly its fault, which the next would inherit.
end_rep() {
  local node uid field last
  stop_watches
  [[ -z "$LOAD_PID" ]] || { kill_load; kill "$LOAD_PID" 2>/dev/null; LOAD_PID=""; }
  while IFS=$'\t' read -r node uid field last; do
    [[ "$(k get node "$node" --ignore-not-found -o jsonpath='{.metadata.uid}' 2>>"$LOG")" != "$uid" ]] || clear_own "$node" "$field" "$last" >>"$LOG" 2>&1
  done < <(injected pending)
}

run_study() {
  local tag before="" need exit_after=""
  for tag in $ARMS; do
    need=$(($(setup_budget_s "$tag" "$before") + $(measure_budget_s "$tag" "$CTRL_WINDOW")))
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
