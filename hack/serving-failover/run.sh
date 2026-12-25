#!/usr/bin/env bash
# Runs the serving failover study's repetitions on a cluster that is already up, and scores them.
#
# The registration is hack/serving-failover/README.md; score.py decides every verdict from what this writes.
#
#   TARGET=eks CONTEXT=<ctx> CONFIRM_CONTEXT=<ctx> OPERATOR_IMAGE=<registry>/gpu-platform-e2e/controller:<tag> \
#     DEADLINE=<epoch> hack/serving-failover/run.sh <out-dir>
#   TARGET=kind CONTEXT=kind-failover ... (only from rehearse-kind.sh, which builds the cluster first)
#
# On EKS it needs, and checks before touching anything: exactly two Ready nodes labelled
# platform.lkhun9311.github.io/gpu=true, each advertising one nvidia.com/gpu through the real device plugin, of one
# instance type; the gateway in gpu-platform-control-plane-system; the serve-a tenant with its GPUQuotaPolicy.
# It then, as recorded deviations from main that the cleanup puts back:
#   - turns off automated sync on gpu-platform-root and gpu-platform-operator, which would undo the next two changes;
#   - runs the operator from OPERATOR_IMAGE, this branch's build, because main's operator has no serving eviction;
#   - adds the DCGM fault path flags to the operator, with --gpu-fault-evict-serving in every arm but C;
#   - applies config/dcgm-exporter-fault, the exporter with its own host engine so dcgmi can inject into its cache;
#   - deletes serve-a's GitOps engine, raises serve-a's GPU quota to 2 for the surge arm, and adds a gateway key.
# The engine is a real vLLM (releases-surge/v1's image, weights and revision) rendered by the operator.
#
# Environment:
#   TARGET            eks or kind (required)
#   CONTEXT           kube context (required, never the default); on eks repeated in CONFIRM_CONTEXT
#   DEADLINE          epoch seconds by which this run must have finished its cleanup (required)
#   OPERATOR_IMAGE    eks: the operator image built from this commit (required on eks)
#   ARMS              the repetitions in order (default the registered "N1 B1 C1 E1 C2 E2 C3 E3 S1 S2 S3")
#   CTRL_WINDOW       seconds the control arm watches the engine stay (default 300; the kind rehearsal passes less)
#   KEEP              1 leaves this run's objects in place
#
# Exit 0 is a passing score, 1 a stop or a failing score.
# Expected on EKS: about 15 minutes of preparation (two vLLM cold starts), then about 75 minutes of repetitions.
set -uo pipefail
OUT=$(realpath -m -- "${1:?usage: run.sh <out-dir>}") || exit 2
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
cd "$REPO" || exit 2
# shellcheck source=hack/serving-failover/lib.sh
source "$HERE/lib.sh" || exit 2

TARGET=${TARGET:?TARGET must be eks or kind}
CONTEXT=${CONTEXT:?CONTEXT must name the cluster}
DEADLINE=${DEADLINE:?DEADLINE must be epoch seconds}
ARMS=${ARMS:-N1 B1 C1 E1 C2 E2 C3 E3 S1 S2 S3}
CTRL_WINDOW=${CTRL_WINDOW:-300}
# The control's 300 s is registered; only the rehearsal may shorten it, and score.py refuses a shorter paid control.
[[ "${TARGET:-}" != eks ]] || ((CTRL_WINDOW >= 300)) || { echo "TARGET=eks needs CTRL_WINDOW of at least the registered 300 s" >&2; exit 2; }
TEARDOWN_RESERVE=${TEARDOWN_RESERVE:-600}
REP_ROLL_WAIT_S=600
SYS=gpu-platform-control-plane-system
RUNNER_NS=failover-client
GPU_LABEL=platform.lkhun9311.github.io/gpu
# The registered timings; score.py holds the same numbers as its bounds.
STEADY_S=35
SUSTAIN_S=120
MOVE_BOUND_S=900
QUIET_S=130
LOAD_INTERVAL_S=0.5
LOAD_TIMEOUT_S=30
FIELD_XID=230
FIELD_SBE=310

case "$TARGET" in
  eks)
    # The study ran on 2026-12-13, and its runner was found since to change a cluster in ways a rerun has to fix first.
    [[ "${FAILOVER_STUDY_REOPENED:-}" == yes ]] || { echo "the failover study is closed on EKS (hack/serving-failover/README.md, Status)" >&2; exit 2; }
    [[ "${CONFIRM_CONTEXT:-}" == "$CONTEXT" ]] || { echo "CONFIRM_CONTEXT must repeat CONTEXT" >&2; exit 2; }
    [[ "$CONTEXT" != kind-* ]] || { echo "TARGET=eks with a kind context" >&2; exit 2; }
    OPERATOR_IMAGE=${OPERATOR_IMAGE:?TARGET=eks needs OPERATOR_IMAGE, the operator built from this commit}
    MODE=dcgm NS=serve-a TENANT=serve-a ENGINE=failover MODEL=qwen25-failover PORT=8000
    EXPORTER_SELECTOR=app.kubernetes.io/component=dcgm-exporter
    PROBE_IMAGE=$EKS_PROBE_IMAGE
    PROBE_PASS="Test PASSED"
    ROLL_WAIT_S=1500
    ;;
  kind)
    [[ "$CONTEXT" == kind-* ]] || { echo "TARGET=kind needs a kind context" >&2; exit 2; }
    MODE=fake NS=failover TENANT=failover ENGINE=eng MODEL=stub PORT=8090
    EXPORTER_SELECTOR=app.kubernetes.io/component=gpu-simulator
    PROBE_IMAGE=$CLIENT_IMAGE
    PROBE_PASS="probe ok"
    ROLL_WAIT_S=300
    ;;
  *) echo "TARGET must be eks or kind" >&2; exit 2 ;;
esac

# A used directory holds an earlier run's saved/ markers, which this run's cleanup would act on, so it is refused here,
# before the cleanup trap exists or the cluster is touched.
[[ ! -e "$OUT" || -z "$(ls -A "$OUT")" ]] || { echo "$OUT is not empty; each run needs a fresh output directory" >&2; exit 2; }
mkdir -p "$OUT" || exit 2
LOG=$OUT/run.log
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
# kl is for the calls that last longer than one request: watches, the load's exec and rollout waits.
kl() { kubectl --context "$CONTEXT" "$@"; }
log() { printf '%s  %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG" >&2; }
now() { date +%s.%N; }
stop() {
  log "STOP: $*"
  echo "$*" >"$OUT/STOPPED"
  exit 1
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
# wait_until LIMIT CMD...: CMD until it succeeds, for at most LIMIT seconds and never past the cleanup's reserve.
wait_until() {
  local limit=$1 end cap
  shift
  end=$(($(date +%s) + limit))
  cap=$((DEADLINE - TEARDOWN_RESERVE))
  ((end <= cap)) || end=$cap
  while (($(date +%s) < end)); do
    "$@" >/dev/null 2>>"$LOG" && return 0
    sleep 2
  done
  return 1
}

# ---------------------------------------------------------------------------------------------------------------------
# Restoring what this run changed.

SAVED=$OUT/saved
mkdir -p "$SAVED"
cleanup() {
  local rc=$?
  stop_watches
  if [[ "${KEEP:-0}" == 1 ]]; then
    log "KEEP=1: leaving this run's objects"
    return
  fi
  log "cleanup"
  # Only what this run made or changed is undone, each recorded under saved/ when it happened, so a run that stopped in
  # its preflight leaves a cluster it found faulted, or another run's objects, as it found them.
  # No node may be left quarantined by this run's injections: zero into both cards, then the operator clears them.
  # The clear is confirmed before the fault path is turned off below, because a latched taint outlives an operator that
  # no longer reads the fault source.
  local quarantined=""
  if [[ -e "$SAVED/injected" ]]; then
    for n in $(gpu_nodes 2>/dev/null); do inject "$n" "$FIELD_XID" 0 >>"$LOG" 2>&1 || true; inject "$n" "$FIELD_SBE" 0 >>"$LOG" 2>&1 || true; done
    quarantined=$(clear_quarantine)
  fi
  if [[ -e "$SAVED/engine-applied" ]]; then
    # Waited for, so the restored GitOps engines below find their quota free.
    kl --request-timeout=0 -n "$NS" delete inferencedeployment "$ENGINE" --ignore-not-found --wait=true --timeout=300s >>"$LOG" 2>&1 || true
  fi
  [[ ! -e "$SAVED/runner-ns-created" ]] || k delete namespace "$RUNNER_NS" --ignore-not-found --wait=false >>"$LOG" 2>&1 || true
  if [[ -s "$SAVED/key" ]]; then
    k -n "$SYS" patch secret gateway-api-keys --type json -p "[{\"op\":\"remove\",\"path\":\"/data/$(cat "$SAVED/key")\"}]" >>"$LOG" 2>&1 || true
  fi
  if [[ -n "$quarantined" ]]; then
    # On EKS the operator flags, the exporter overlay, the NodeHealths and Argo stay as the study set them, so the latch
    # can still clear; saved/ holds every original for the hand restore.
    log "cleanup INCOMPLETE: $quarantined still carry the gpu-fault taint; the fault path is left on"
    echo "$quarantined" >"$OUT/CLEANUP-INCOMPLETE"
  fi
  if [[ "$TARGET" == eks ]]; then
    if [[ -z "$quarantined" && -s "$SAVED/operator-deploy.json" ]]; then
      python3 -I - "$SAVED/operator-deploy.json" >"$SAVED/operator-restore.json" <<'PY' && k -n "$SYS" patch "$(cat "$SAVED/operator-name")" --type json -p "$(cat "$SAVED/operator-restore.json")" >>"$LOG" 2>&1 || log "cleanup: could not restore the operator"
import json, sys
c = json.load(open(sys.argv[1]))["spec"]["template"]["spec"]["containers"][0]
print(json.dumps([{"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": c["image"]},
                  {"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": c.get("args", [])}]))
PY
    fi
    if [[ -s "$SAVED/quota" ]]; then
      k patch gpuquotapolicy serve-a-quota --type merge -p "{\"spec\":{\"limits\":{\"gpuCount\":$(cat "$SAVED/quota")}}}" >>"$LOG" 2>&1 || true
    fi
    # The serving Application does not sync on its own, so the engines this run removed come back from their saved copy.
    if [[ -s "$SAVED/gitops-engines.json" ]]; then
      k create -f "$SAVED/gitops-engines.json" >>"$LOG" 2>&1 || log "cleanup: could not recreate $NS's GitOps engines; saved/gitops-engines.json holds them"
    fi
    if [[ -z "$quarantined" && -s "$SAVED/nodehealths-created" ]]; then
      # shellcheck disable=SC2046 # one name per line, none with spaces
      k delete nodehealth $(cat "$SAVED/nodehealths-created") --ignore-not-found --wait=false >>"$LOG" 2>&1 || true
    fi
    if [[ -e "$SAVED/rbac-run" ]]; then
      k delete clusterrolebinding,clusterrole -l "failover-run=$(cat "$SAVED/rbac-run")" --ignore-not-found >>"$LOG" 2>&1 || true
    fi
    if [[ -z "$quarantined" && -e "$SAVED/exporter-touched" ]]; then
      # Back to exactly what was there: the overlay's objects removed, then the saved ones created as they were.
      k delete -f "$SAVED/exporter-fault.yaml" --ignore-not-found --wait=true >>"$LOG" 2>&1 || true
      if [[ -s "$SAVED/exporter-before.json" ]] && grep -q '"metadata"' "$SAVED/exporter-before.json"; then
        k create -f "$SAVED/exporter-before.json" >>"$LOG" 2>&1 || log "cleanup: could not restore the exporter; saved/exporter-before.json holds it"
      fi
    fi
    for app in gpu-platform-operator gpu-platform-root; do
      [[ -z "$quarantined" && -e "$SAVED/argo-$app" ]] || continue
      bash "$HERE/argo-auto.sh" restore "$CONTEXT" "$app" "$SAVED/argo-$app" >>"$LOG" 2>&1 ||
        log "cleanup: could not restore $app's automated sync; saved/argo-$app holds it"
    done
  fi
  log "cleanup done (exit $rc)"
  [[ -z "$quarantined" ]] || exit 1
}
trap cleanup EXIT

# ---------------------------------------------------------------------------------------------------------------------
# Reading the cluster.

gpu_nodes() {
  case "$TARGET" in
    eks) k get nodes -l "$GPU_LABEL=true" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' ;;
    kind) k get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' ;;
  esac
}
# node_selector: the kubectl selector for the study's GPU nodes, so other nodes joining or leaving change no snapshot.
node_selector() {
  case "$TARGET" in
    eks) echo "-l $GPU_LABEL=true" ;;
    kind) echo "" ;;
  esac
}
# shellcheck disable=SC2046 # the selector is two words or none
node_uids() { k get nodes $(node_selector) -o json | python3 -I -c 'import json,sys; print(json.dumps({n["metadata"]["name"]: n["metadata"]["uid"] for n in json.load(sys.stdin)["items"]}, sort_keys=True))'; }
other_node() { gpu_nodes | grep -vx "$1"; }
exporter_pod() { k -n "$SYS" get pods -l "$EXPORTER_SELECTOR" --field-selector "spec.nodeName=$1,status.phase=Running" -o jsonpath='{.items[0].metadata.name}'; }
tainted() { k get node "$1" -o jsonpath='{.spec.taints[*].key}' | tr ' ' '\n' | grep -qx platform.lkhun9311.github.io/gpu-fault; }
# pod_gone NAME UID: the engine Pod with this UID is no longer there; a read that failed does not say so.
pod_gone() {
  local uid
  uid=$(k -n "$NS" get pod "$1" --ignore-not-found -o jsonpath='{.metadata.uid}' 2>>"$LOG") && [[ "$uid" != "$2" ]]
}
# untainted needs a node read that succeeded: a failed one counted as clear would let the runner inject into a card that
# is already quarantined.
untainted() {
  local keys
  keys=$(k get node "$1" -o jsonpath='{.spec.taints[*].key}') || return 1
  ! tr ' ' '\n' <<<"$keys" | grep -qx platform.lkhun9311.github.io/gpu-fault
}
# clear_quarantine: the GPU nodes still tainted after up to 180 s, one per line, empty when all cleared.
# A read that fails counts as still tainted, so a cleanup that could not see the nodes never reports them clear.
# It is not capped by the deadline, because it runs inside the reserve the deadline keeps for the cleanup.
clear_quarantine() {
  local n nodes keys end left
  end=$(($(date +%s) + 180))
  while :; do
    left=""
    if ! nodes=$(gpu_nodes 2>>"$LOG") || [[ -z "$nodes" ]]; then
      left="(the GPU nodes could not be listed)"
    else
      for n in $nodes; do
        if ! keys=$(k get node "$n" -o jsonpath='{.spec.taints[*].key}' 2>>"$LOG"); then left+="$n "; continue; fi
        ! tr ' ' '\n' <<<"$keys" | grep -qx platform.lkhun9311.github.io/gpu-fault || left+="$n "
      done
    fi
    [[ -n "$left" && $(date +%s) -lt $end ]] || break
    sleep 3
  done
  echo "${left% }"
}

# engine_pod prints "name uid node" of the one Ready, not terminating engine Pod, or fails.
engine_pod() {
  k -n "$NS" get pods -l "app.kubernetes.io/instance=$ENGINE" -o json | python3 -I -c '
import json, sys
ps = [p for p in json.load(sys.stdin)["items"]]
live = [p for p in ps if not p["metadata"].get("deletionTimestamp")]
ready = [p for p in live if any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))]
if len(ps) != 1 or len(ready) != 1:
    sys.exit(1)
p = ready[0]
print(p["metadata"]["name"], p["metadata"]["uid"], p["spec"]["nodeName"])'
}

# converged [STRATEGY]: the engine Deployment carries STRATEGY (when given), has finished the rollout that put it there,
# and runs one Ready Pod and nothing else.
# The strategy is part of the test because the operator renders an InferenceDeployment change a moment later, so the
# Deployment of the previous arm would otherwise read as converged.
converged() {
  k -n "$NS" get deploy "$ENGINE" -o json | python3 -I -c '
import json, sys
d = json.load(sys.stdin); s = d.get("status", {})
want = sys.argv[1] if len(sys.argv) > 1 else ""
ok = (not want or d["spec"].get("strategy", {}).get("type") == want) and (
      s.get("observedGeneration", 0) >= d["metadata"]["generation"] and s.get("replicas") == 1
      and s.get("updatedReplicas") == 1 and s.get("readyReplicas") == 1 and s.get("availableReplicas") == 1)
sys.exit(0 if ok else 1)' "$@" && engine_pod >/dev/null
}

# ---------------------------------------------------------------------------------------------------------------------
# The stimulus: a value written into DCGM's cache on one node's card.

inject() {
  local node=$1 field=$2 value=$3 pod
  pod=$(exporter_pod "$node") && [[ -n "$pod" ]] || { echo "no exporter Pod on $node"; return 1; }
  touch "$SAVED/injected"
  case "$MODE" in
    fake) k create --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/inject?gpu=0&field=$field&value=$value&offset=$(fault_offset)" -f "$OUT/empty.json" ;;
    dcgm) k -n "$SYS" exec "$pod" -c hostengine -- dcgmi test --inject --gpuid 0 -f "$field" -v "$value" --offset "$(fault_offset)" ;;
  esac
}
readback() {
  local node=$1 field=$2 pod out
  pod=$(exporter_pod "$node") && [[ -n "$pod" ]] || return 1
  case "$MODE" in
    fake) k get --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/introspect?gpu=0&field=$field" | tr -d '[:space:]' ;;
    dcgm)
      # dmon prints "GPU 0 <value>"; introspection would print the cache's metadata, not the value.
      out=$(k -n "$SYS" exec "$pod" -c hostengine -- dcgmi dmon -e "$field" -i 0 -c 1) || return 1
      awk '$1 == "GPU" && $2 == "0" {v = $3} END {if (v == "") exit 1; print v}' <<<"$out" ;;
  esac
}
readback_is() { [[ "$(readback "$1" "$2")" == "$3" ]]; }
# card_uuid NODE: the UUID the node's exporter labels its card with.
card_uuid() {
  local pod
  pod=$(exporter_pod "$1") && [[ -n "$pod" ]] || return 1
  k get --raw "/api/v1/namespaces/$SYS/pods/$pod:9400/proxy/metrics" | sed -n 's/.*UUID="\([^"]*\)".*/\1/p' | sort -u | head -1
}

# ---------------------------------------------------------------------------------------------------------------------
# Watches, stamped on this host by watch.py.

WATCH_PIDS=()
# Each watch's kubectl is the background job, writing into watch.py through a process substitution, so stopping the
# kubectl ends watch.py's input and watch.py writes its end line, which is how the scorer knows the watch ran to the end.
start_watches() {
  local dir=$1 f
  WATCH_PIDS=()
  # kubectl is started directly, not through kl, so $! is kubectl itself and stop_watches ends the right process.
  kubectl --context "$CONTEXT" get pods -A -w --output-watch-events -o json 2>>"$LOG" > >(python3 -I "$HERE/watch.py" pod >"$dir/pods.jsonl") &
  WATCH_PIDS+=($!)
  kubectl --context "$CONTEXT" get nodes -w --output-watch-events -o json 2>>"$LOG" > >(python3 -I "$HERE/watch.py" node >"$dir/nodes.jsonl") &
  WATCH_PIDS+=($!)
  kubectl --context "$CONTEXT" -n "$NS" get endpointslices -l "kubernetes.io/service-name=$ENGINE" -w --output-watch-events -o json 2>>"$LOG" \
    > >(python3 -I "$HERE/watch.py" endpointslice >"$dir/endpoints.jsonl") &
  WATCH_PIDS+=($!)
  kubectl --context "$CONTEXT" get nodehealths -w --output-watch-events -o json 2>>"$LOG" > >(python3 -I "$HERE/watch.py" nodehealth >"$dir/nodehealths.jsonl") &
  WATCH_PIDS+=($!)
  # Each watch must have delivered its first objects before the repetition starts, or its silence would read as calm.
  for f in pods nodes endpoints nodehealths; do
    wait_until 30 has_lines "$dir/$f.jsonl" 2 || { echo "the $f watch delivered nothing in 30 s"; return 1; }
  done
}
# has_lines FILE N: read again on every call, so wait_until sees the file grow.
has_lines() { [[ -f "$1" ]] && (($(wc -l <"$1") >= $2)); }
stop_watches() {
  local p
  for p in "${WATCH_PIDS[@]}"; do kill -TERM "$p" 2>/dev/null; done
  for p in "${WATCH_PIDS[@]}"; do wait "$p" 2>/dev/null; done
  # watch.py writes its end line once its input closes, a moment after its kubectl is gone; the scorer checks for it.
  ((${#WATCH_PIDS[@]} == 0)) || sleep 2
  WATCH_PIDS=()
}

# ---------------------------------------------------------------------------------------------------------------------
# The arm's configuration: operator flags and the engine's rollout.

operator_dep() { k -n "$SYS" get deploy -l control-plane=controller-manager -o name; }
leader_is_current() {
  local holder pods
  holder=$(k -n "$SYS" get lease 4b07920a.lkhun9311.github.io -o jsonpath='{.spec.holderIdentity}') || return 1
  pods=$(k -n "$SYS" get pods -l control-plane=controller-manager -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"|"}{.metadata.name}{"\n"}{end}' | sed -n 's/^|//p')
  [[ -n "$holder" ]] && grep -qx "${holder%%_*}" <<<"$pods"
}
set_operator() {
  local evict=$1 dep args patch
  dep=$(operator_dep) && [[ $(wc -w <<<"$dep") == 1 ]] || { echo "not exactly one operator Deployment: $dep"; return 1; }
  args=$(k -n "$SYS" get "$dep" -o jsonpath='{.spec.template.spec.containers[0].args}') || return 1
  patch=$(python3 -I - "$args" "$evict" "$EXPORTER_SELECTOR" "${OPERATOR_IMAGE:-}" <<'PY'
import json, sys
args, evict, sel, image = json.loads(sys.argv[1] or "[]"), sys.argv[2] == "yes", sys.argv[3], sys.argv[4]
keep = [a for a in args if not a.startswith("--gpu-fault-")]
want = keep + ["--gpu-fault-source=dcgm", "--gpu-fault-exporter-selector=" + sel] + (["--gpu-fault-evict-serving"] if evict else [])
ops = [] if want == args else [{"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": want}]
if image:
    ops.append({"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": image})
print(json.dumps(ops))
PY
  ) || return 1
  if [[ "$patch" != "[]" ]]; then
    k -n "$SYS" patch "$dep" --type json -p "$patch" >>"$LOG" 2>&1 || return 1
  fi
  kl --request-timeout=0 -n "$SYS" rollout status "$dep" --timeout=300s >>"$LOG" 2>&1 || { echo "operator rollout"; return 1; }
  # Read back from the running Pods, not assumed from the patch.
  local running
  running=$(k -n "$SYS" get pods -l control-plane=controller-manager -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"|"}{.spec.containers[0].args}{"\n"}{end}' | grep -v '^[^|]')
  grep -q -- '--gpu-fault-source=dcgm' <<<"$running" || { echo "the running operator has no fault source: $running"; return 1; }
  # A new operator Pod acts only once it holds the lease, which the old one does not release on exit, so a repetition that
  # started before the handover would time the lease's expiry as detection.
  wait_until 120 leader_is_current || { echo "no running operator Pod holds the leader lease"; return 1; }
  if [[ "$evict" == yes ]]; then
    grep -q -- '--gpu-fault-evict-serving' <<<"$running" || { echo "the running operator has no serving eviction"; return 1; }
  else
    ! grep -q -- '--gpu-fault-evict-serving' <<<"$running" || { echo "the control's operator still evicts serving"; return 1; }
  fi
}

set_rollout() {
  local want=$1 wait_s=${2:-$ROLL_WAIT_S}
  case "$TARGET" in
    eks) k -n "$NS" patch inferencedeployment "$ENGINE" --type merge -p "{\"spec\":{\"engine\":{\"rollout\":\"$want\"}}}" >>"$LOG" 2>&1 || return 1 ;;
    kind)
      # The stub is served through the generic rendering, which leaves the strategy to whoever sets it.
      if [[ "$want" == Surge ]]; then
        k -n "$NS" patch deploy "$ENGINE" --type merge -p '{"spec":{"strategy":{"type":"RollingUpdate","rollingUpdate":{"maxSurge":1,"maxUnavailable":0}}}}' >>"$LOG" 2>&1 || return 1
      else
        k -n "$NS" patch deploy "$ENGINE" --type json -p '[{"op":"replace","path":"/spec/strategy","value":{"type":"Recreate"}}]' >>"$LOG" 2>&1 || return 1
      fi ;;
  esac
  local strategy=Recreate
  [[ "$want" != Surge ]] || strategy=RollingUpdate
  wait_until "$wait_s" converged "$strategy" || { echo "the engine did not settle within $wait_s s on $want"; return 2; }
  local got
  got=$(k -n "$NS" get deploy "$ENGINE" -o jsonpath='{.spec.strategy.type}')
  case "$want" in
    Surge) [[ "$got" == RollingUpdate ]] ;;
    *) [[ "$got" == Recreate ]] ;;
  esac || { echo "the Deployment's strategy is $got, not the $want the arm needs"; return 1; }
}

# ---------------------------------------------------------------------------------------------------------------------
# Preparation, once.

prepare() {
  local n types capacity
  echo '{}' >"$OUT/empty.json"
  mapfile -t NODES < <(gpu_nodes)
  [[ ${#NODES[@]} == 2 ]] || stop "expected exactly two GPU nodes, found ${#NODES[@]}: ${NODES[*]}"
  for n in "${NODES[@]}"; do
    [[ "$(k get node "$n" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}')" == 1 ]] || stop "$n does not advertise one nvidia.com/gpu"
    untainted "$n" || stop "$n already carries the gpu-fault taint, or could not be read"
  done
  if [[ "$TARGET" == eks ]]; then
    types=$(k get nodes -l "$GPU_LABEL=true" -o jsonpath='{range .items[*]}{.metadata.labels.node\.kubernetes\.io/instance-type}{"\n"}{end}' | sort -u)
    [[ $(wc -l <<<"$types") == 1 ]] || stop "the two GPU nodes are not one instance type: $types"
    echo "$types" >"$OUT/instance-type.txt"
    # The paid study is allowed only on Spot capacity, so refuse before creating any cluster object.
    for n in "${NODES[@]}"; do
      capacity=$(k get node "$n" -o jsonpath='{.metadata.labels.eks\.amazonaws\.com/capacityType}') || stop "read capacity type for $n"
      [[ "$capacity" == SPOT ]] || stop "$n has eks.amazonaws.com/capacityType=${capacity:-<missing>}, not SPOT"
    done
    k get nodes -l "$GPU_LABEL=true" -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.labels.eks\.amazonaws\.com/capacityType}{"\n"}{end}' >"$OUT/capacity.txt"
  fi
  # The client, in a namespace of its own that the scorer leaves out of P6.
  k create namespace "$RUNNER_NS" >>"$LOG" 2>&1 || stop "namespace $RUNNER_NS exists or cannot be made"
  touch "$SAVED/runner-ns-created"
  [[ "$TARGET" != eks ]] || prepare_eks
  node_uids >"$OUT/node-uids-start.json" || stop "read node UIDs"
  k -n "$RUNNER_NS" create configmap failover-client --from-file=load.py="$HERE/load.py" >>"$LOG" 2>&1 || stop "client ConfigMap"
  k apply -f - >>"$LOG" 2>&1 <<EOF || stop "client Pod"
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
  kl --request-timeout=0 -n "$RUNNER_NS" wait --for=condition=Ready pod/client --timeout=300s >>"$LOG" 2>&1 || stop "client Pod not Ready"
  [[ "$(k -n "$RUNNER_NS" exec client -- sha256sum /scripts/load.py | cut -d' ' -f1)" == "$(sha256sum "$HERE/load.py" | cut -d' ' -f1)" ]] ||
    stop "/scripts/load.py in the client is not the committed file"

  local key svc
  key="failover-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  k -n "$SYS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$key\":\"$TENANT\"}}" >>"$LOG" 2>&1 || stop "gateway key"
  echo "$key" >"$SAVED/key"
  svc=$(k -n "$SYS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}') && [[ -n "$svc" ]] || stop "no gateway Service"
  URL="http://$svc.$SYS.svc:8080/v1/chat/completions"

  operator_can_move || stop "the operator's service account cannot move serving Pods"
  set_operator yes || stop "operator: $(set_operator yes 2>&1 | tail -1)"
  apply_engine || stop "the engine did not come up"
  # Both nodes must read clear before any repetition, or the first one would start quarantined.
  for n in "${NODES[@]}"; do
    inject "$n" "$FIELD_XID" 0 >>"$LOG" 2>&1 || stop "baseline injection on $n"
    inject "$n" "$FIELD_SBE" 0 >>"$LOG" 2>&1 || stop "baseline injection on $n"
  done
  for n in "${NODES[@]}"; do wait_until 60 untainted "$n" || stop "$n did not read clear"; done
  # Either node can receive a fault, so a benign round trip proves the computed offset works on both before running a cell.
  for n in "${NODES[@]}"; do
    inject "$n" "$FIELD_SBE" 1 >>"$LOG" 2>&1 || stop "offset $(fault_offset) preflight injection failed on $n"
    wait_until 60 readback_is "$n" "$FIELD_SBE" 1 || stop "offset $(fault_offset) preflight on $n did not read back 1 within 60 s"
    inject "$n" "$FIELD_SBE" 0 >>"$LOG" 2>&1 || stop "offset $(fault_offset) preflight clear injection failed on $n"
    wait_until 60 readback_is "$n" "$FIELD_SBE" 0 || stop "offset $(fault_offset) preflight on $n did not read back 0 within 60 s"
  done
  {
    provenance_revision
    echo "target=$TARGET mode=$MODE"
    echo "operator_image=$(k -n "$SYS" get "$(operator_dep)" -o jsonpath='{.spec.template.spec.containers[0].image}')"
    echo "engine_image=$(k -n "$NS" get deploy "$ENGINE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
  } >"$OUT/provenance.txt"
}

# operator_can_move: the operator's account may do everything displaceServing does, read back through the API server.
operator_can_move() {
  local sa
  local -a permission
  sa=$(k -n "$SYS" get "$(operator_dep)" -o jsonpath='{.spec.template.spec.serviceAccountName}') && [[ -n "$sa" ]] || return 1
  while IFS=' ' read -r -a permission; do
    [[ "$(k auth can-i "${permission[@]}" -A --as "system:serviceaccount:$SYS:$sa")" == yes ]] ||
      { log "operator cannot ${permission[*]}"; return 1; }
  done < <(operator_move_checks)
}

# grant_operator_moves: main's operator role predates serving eviction, and Argo, which would install this branch's role,
# is off for the run, so the run binds the extra verbs itself and the cleanup removes them.
grant_operator_moves() {
  local sa run
  sa=$(k -n "$SYS" get "$(operator_dep)" -o jsonpath='{.spec.template.spec.serviceAccountName}') && [[ -n "$sa" ]] || return 1
  run=$(head -c 6 /dev/urandom | od -An -tx1 | tr -d ' \n') && [[ -n "$run" ]] || return 1
  # Written before the objects, so a run killed between them still removes the one it made.
  echo "$run" >"$SAVED/rbac-run"
  # Created and not applied: apply would take over a grant that is already there, and the cleanup would then delete it.
  eviction_rbac_manifest "$sa" "$SYS" "$run" | k create -f - >>"$LOG" 2>&1
}

prepare_eks() {
  local app phase dep gitops
  for app in gpu-platform-root gpu-platform-operator; do
    phase=$(k -n argocd get application "$app" -o jsonpath='{.status.operationState.phase}') || stop "read $app"
    [[ "$phase" != Running ]] || stop "$app is syncing; its automated sync is not removed under it"
    bash "$HERE/argo-auto.sh" save "$CONTEXT" "$app" "$SAVED/argo-$app" >>"$LOG" 2>&1 ||
      stop "turn off $app's automated sync"
  done
  dep=$(operator_dep) || stop "operator Deployment"
  echo "$dep" >"$SAVED/operator-name"
  k -n "$SYS" get "$dep" -o json >"$SAVED/operator-deploy.json" || stop "save the operator Deployment"
  operator_can_move 2>/dev/null || grant_operator_moves || stop "grant the operator the serving eviction verbs"
  # Whatever the fault overlay will overwrite is saved as it is, so the cleanup puts back this cluster's exporter and
  # not an assumed one.
  kubectl kustomize config/dcgm-exporter-fault >"$SAVED/exporter-fault.yaml" || stop "render the fault exporter"
  k get -f "$SAVED/exporter-fault.yaml" --ignore-not-found -o json | python3 -I -c '
import json, sys
# With nothing there yet, kubectl prints nothing at all, which is an empty list and not an error.
d = json.loads(sys.stdin.read() or "{}")
items = d.get("items", [d] if d.get("kind") else [])
for o in items:
    o.pop("status", None)
    for k in ("uid", "resourceVersion", "generation", "creationTimestamp", "managedFields"):
        o["metadata"].pop(k, None)
print(json.dumps({"apiVersion": "v1", "kind": "List", "items": items}))' >"$SAVED/exporter-before.json" || stop "save the exporter"
  touch "$SAVED/exporter-touched"
  # The operator reads faults only for nodes that have a NodeHealth, and the EKS operator does not provision them.
  local n have
  for n in "${NODES[@]}"; do
    have=$(k get nodehealths -o jsonpath="{range .items[?(@.spec.nodeName=='$n')]}{.metadata.name}{end}") || stop "list NodeHealths"
    [[ -z "$have" ]] || continue
    k apply -f - >>"$LOG" 2>&1 <<EOF || stop "NodeHealth for $n"
apiVersion: platform.lkhun9311.github.io/v1
kind: NodeHealth
metadata: {name: failover-$n}
spec: {nodeName: $n}
EOF
    echo "failover-$n" >>"$SAVED/nodehealths-created"
  done
  k apply -f "$SAVED/exporter-fault.yaml" >>"$LOG" 2>&1 || stop "apply the fault exporter"
  kl --request-timeout=0 -n "$SYS" rollout status ds/dcgm-exporter --timeout=600s >>"$LOG" 2>&1 || stop "fault exporter rollout"
  for n in "${NODES[@]}"; do
    wait_until 120 readback "$n" "$FIELD_XID" || stop "dcgmi cannot read field $FIELD_XID on $n"
  done
  # The GitOps engine holds serve-a's card; the serving Application has no automated sync, so the deletion stays.
  gitops=$(k -n "$NS" get inferencedeployment -o name) || stop "list serve-a engines"
  if [[ -n "$gitops" ]]; then
    # Saved without what the server assigns, so the cleanup can create them again as they were declared.
    k -n "$NS" get $gitops -o json | python3 -I -c '
import json, sys
d = json.load(sys.stdin)
items = d["items"] if "items" in d else [d]
for o in items:
    o.pop("status", None)
    for k in ("uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "finalizers", "deletionTimestamp"):
        o["metadata"].pop(k, None)
print(json.dumps({"apiVersion": "v1", "kind": "List", "items": items}))' >"$SAVED/gitops-engines.json" || stop "save $gitops"
    log "removing $gitops from $NS"
    kl --request-timeout=0 -n "$NS" delete $gitops --wait=true --timeout=300s >>"$LOG" 2>&1 || stop "delete $gitops"
  fi
  k get gpuquotapolicy serve-a-quota -o jsonpath='{.spec.limits.gpuCount}' >"$SAVED/quota" || stop "read serve-a quota"
  # Two, for every arm, so the surge's second engine is admitted; an arm with one replica never uses the second.
  k patch gpuquotapolicy serve-a-quota --type merge -p '{"spec":{"limits":{"gpuCount":2}}}' >>"$LOG" 2>&1 || stop "raise serve-a quota"
  wait_until 300 sh -c "kubectl --context '$CONTEXT' -n $NS get resourcequota -o json | grep -q '\"requests.nvidia.com/gpu\": \"2\"'" ||
    stop "serve-a's ResourceQuota did not reach 2 GPUs"
  # The vLLM image is pulled onto both cards' nodes before any repetition, so no move times a 9 GiB pull on one node and
  # not the other.
  # The weights are still downloaded on every start, into the rendered emptyDir, which is the same for every move.
  local img n
  img=$(engine_spec Recreate | sed -n 's/^  image: //p')
  [[ -n "$img" ]] || stop "no image in the engine spec"
  for n in "${NODES[@]}"; do
    k apply -f - >>"$LOG" 2>&1 <<EOF || stop "prepull on $n"
apiVersion: v1
kind: Pod
metadata: {name: prepull-$n, namespace: $RUNNER_NS}
spec:
  restartPolicy: Never
  nodeName: $n
  tolerations: [{operator: Exists}]
  containers: [{name: pull, image: "$img", command: ["true"]}]
EOF
  done
  for n in "${NODES[@]}"; do
    wait_until 1200 sh -c "kubectl --context '$CONTEXT' -n $RUNNER_NS get pod prepull-$n -o jsonpath='{.status.phase}' | grep -qx Succeeded" ||
      stop "the engine image did not land on $n within 1200 s"
    k -n "$RUNNER_NS" delete pod "prepull-$n" --wait=false >>"$LOG" 2>&1
  done
  # The cluster must accept the engine before anything waits on it.
  engine_spec Recreate | k create --dry-run=server -f - >>"$LOG" 2>&1 || stop "the cluster refuses the engine spec, so its CRD is not this study's"
}

engine_spec() {
  case "$TARGET" in
    eks) eks_engine_spec "$ENGINE" "$MODEL" "$1" ;;
    kind) cat <<EOF ;;
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $ENGINE, namespace: $NS}
spec:
  model: {name: $MODEL, storageUri: "stub://failover?ready-after-ms=15000&tokens=4&usage=request"}
  image: $STUB_IMAGE
  gpuCount: 1
  replicas: 1
  port: $PORT
EOF
  esac
}

apply_engine() {
  touch "$SAVED/engine-applied"
  engine_spec Recreate | k apply -f - >>"$LOG" 2>&1 || return 1
  wait_until 60 k -n "$NS" get deploy "$ENGINE" || return 1
  set_rollout Recreate
}

# ---------------------------------------------------------------------------------------------------------------------
# One repetition.

# fault_offset: how far ahead each sample is injected, longer than the longest repetition by a margin.
# DCGM's own polling overtakes an injected sample once its timestamp passes, which would end the fault mid-measurement,
# so the offset follows the budgets, CTRL_WINDOW included, instead of a fixed number.
# A later injection at the same offset is newer still, so the clear supersedes the fault
# (docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md).
fault_offset() {
  local a b max=0
  for a in C N E; do
    b=$(rep_budget "$a")
    ((b <= max)) || max=$b
  done
  echo $((max + 300))
}
rep_budget() {
  case "$1" in
    C) echo $((STEADY_S + CTRL_WINDOW + 200)) ;;
    N | B) echo $((STEADY_S + QUIET_S + 120)) ;;
    *) echo $((STEADY_S + MOVE_BOUND_S + SUSTAIN_S + LOAD_TIMEOUT_S + 300)) ;;
  esac
}

run_rep() {
  local tag=$1 arm=${1:0:1} rep=${1:1} dir eng old_name old_uid faulted other t_inj0 t_inj1 seen field value window_end
  local rollout_why rollout_rc
  dir=$OUT/reps/$tag
  mkdir -p "$dir"
  case "$arm" in
    C) set_operator no ;;
    *) set_operator yes ;;
  esac || { echo "operator for $arm"; return 1; }
  case "$arm" in
    S) rollout_why=$(set_rollout Surge "$REP_ROLL_WAIT_S") ;;
    *) rollout_why=$(set_rollout Recreate "$REP_ROLL_WAIT_S") ;;
  esac
  rollout_rc=$?
  case "$rollout_rc" in
    0) ;;
    2) echo "NOT RUN: $rollout_why"; return 2 ;;
    *) echo "rollout for $arm: $rollout_why"; return 1 ;;
  esac
  # The arm's setup can take a cold start, so the measurement's own budget is checked again once it is done.
  if (($(date +%s) + $(rep_budget "$arm") + TEARDOWN_RESERVE > DEADLINE)); then
    echo "NOT RUN: after its setup, its measurement would pass the deadline"
    return 2
  fi
  eng=$(engine_pod) || { echo "no single Ready engine"; return 1; }
  read -r old_name old_uid faulted <<<"$eng"
  other=$(other_node "$faulted")
  log "$tag: engine $old_name on $faulted, other $other"
  node_uids >"$dir/node-uids-start.json"
  local prior_load="" attempt
  if load_running; then
    prior_load=1
    for attempt in 1 2 3; do
      kill_load
      if ! load_running; then
        prior_load=""
        break
      fi
      ((attempt == 3)) || sleep 5
    done
  fi
  if [[ -n "$prior_load" ]]; then
    echo "NOT RUN: a load client is still running"
    return 1
  fi
  start_watches "$dir" || return 1
  local stopfile=/tmp/stop-$tag
  kl -n "$RUNNER_NS" exec client -- python3 /scripts/load.py --url "$URL" --key "$(cat "$SAVED/key")" --model "$MODEL" \
    --interval-s "$LOAD_INTERVAL_S" --duration-s 3600 --timeout-s "$LOAD_TIMEOUT_S" --stop-file "$stopfile" \
    >"$dir/load.jsonl" 2>"$dir/load.err" &
  local load_pid=$!
  sleep "$STEADY_S"
  clock_probe >"$dir/clock-before.json" || log "$tag: clock probe failed"

  case "$arm" in
    N) field="" value="" ;;
    B) field=$FIELD_SBE value=1 ;;
    *) field=$FIELD_XID value=79 ;;
  esac
  t_inj0=$(now)
  [[ -z "$field" ]] || inject "$faulted" "$field" "$value" >>"$LOG" 2>&1 || log "$tag: injection call failed"
  t_inj1=$(now)
  seen=""
  [[ -z "$field" ]] || seen=$(readback "$faulted" "$field" 2>>"$LOG")

  local gpu_json='{}'
  case "$arm" in
    E | S)
      local deadline=$(( ${t_inj0%.*} + MOVE_BOUND_S )) new=""
      while (($(date +%s) < deadline)); do
        new=$(engine_pod 2>/dev/null) && [[ "$(awk '{print $3}' <<<"$new")" == "$other" ]] && break
        new=""
        sleep 2
      done
      [[ -n "$new" ]] && log "$tag: engine moved: $new" || log "$tag: no engine Ready on $other within $MOVE_BOUND_S s"
      # A surging engine serves beside the old one until that is deleted, and P3 counts only what it served after.
      while [[ -n "$new" ]] && (($(date +%s) < deadline)) && ! pod_gone "$old_name" "$old_uid"; do sleep 1; done
      [[ -n "$new" && "$TARGET" == eks ]] && gpu_json=$(gpu_evidence "$(awk '{print $1}' <<<"$new")" "$faulted" "$other" before)
      # The scorer's window runs from the first success's end, which can be a whole request timeout after its send.
      sleep $((SUSTAIN_S + LOAD_TIMEOUT_S + 15))
      [[ -n "$new" && "$TARGET" == eks ]] && gpu_json=$(gpu_evidence "$(awk '{print $1}' <<<"$new")" "$faulted" "$other" after "$gpu_json")
      ;;
    C) sleep "$CTRL_WINDOW" ;;
    *) sleep "$QUIET_S" ;;
  esac
  window_end=$(now)
  clock_probe >"$dir/clock-after.json" || log "$tag: clock probe failed"
  local load_stuck=""
  stop_load "$stopfile" "$load_pid" || load_stuck=1

  local t_clear0="" t_clear1="" probe='null'
  if [[ -n "$field" ]]; then
    t_clear0=$(now)
    inject "$faulted" "$field" 0 >>"$LOG" 2>&1 || log "$tag: clear call failed"
    t_clear1=$(now)
    wait_until 60 untainted "$faulted" || log "$tag: $faulted still tainted 60 s after the clear"
    [[ "$arm" == E || "$arm" == S ]] && probe=$(return_probe "$faulted" "$tag")
  fi
  # Refusal happens after the clear so a failed stop never leaves the node quarantined into the next repetition.
  # A bounded local kill also refuses because it may truncate load evidence even when the in-Pod client is gone.
  [[ -z "$load_stuck" ]] || { stop_watches; echo "the load stream did not stop cleanly and cleanup was attempted"; return 1; }
  sleep 3
  stop_watches
  node_uids >"$dir/node-uids-end.json"
  ARM=$arm REP=$rep FAULTED=$faulted OTHER=$other VALUE=$value SEEN=$seen T_INJ0=$t_inj0 T_INJ1=$t_inj1 T_END=$window_end \
    T_CLEAR0=$t_clear0 T_CLEAR1=$t_clear1 OLD_NAME=$old_name OLD_UID=$old_uid DIR=$dir GPU_JSON=$gpu_json PROBE=$probe \
    MODE=$MODE TARGET=$TARGET NS=$NS ENGINE=$ENGINE RUNNER_NS=$RUNNER_NS python3 -I - <<'PY'
import json, os
e = os.environ
num = lambda k: float(e[k]) if e.get(k) else None
txt = lambda k: e[k] if e.get(k) else None
d = e["DIR"]
meta = {"arm": e["ARM"], "rep": int(e["REP"]), "mode": e["MODE"], "target": e["TARGET"],
        "faulted": e["FAULTED"], "other": e["OTHER"], "value": txt("VALUE"), "stimulus_seen": txt("SEEN"),
        "t_inj0": num("T_INJ0"), "t_inj1": num("T_INJ1"), "t_window_end": num("T_END"),
        "t_clear0": num("T_CLEAR0"), "t_clear1": num("T_CLEAR1"),
        "old_pod": {"name": e["OLD_NAME"], "uid": e["OLD_UID"]}, "engine_ns": e["NS"], "engine": e["ENGINE"], "runner_ns": e["RUNNER_NS"],
        "node_uids_start": json.load(open(os.path.join(d, "node-uids-start.json"))),
        "node_uids_end": json.load(open(os.path.join(d, "node-uids-end.json"))),
        "reading_token": "DCGM_FI_DEV_ECC_SBE_VOL_TOTAL=1", "expect_gpu": e["TARGET"] == "eks",
        "gpu": json.loads(e["GPU_JSON"] or "{}"), "return_probe": json.loads(e["PROBE"] or "null")}
probes = [os.path.join(d, f) for f in ("clock-before.json", "clock-after.json")]
if all(os.path.isfile(f) and os.path.getsize(f) for f in probes):
    meta["clock"] = [json.load(open(f)) for f in probes]
with open(os.path.join(d, "rep.json"), "w") as f:
    json.dump(meta, f, indent=1, sort_keys=True)
PY
}

# load_running: treats an unreadable Pod as occupied because starting another client could overlap an unseen process.
load_running() {
  local state
  state=$(kl --request-timeout=30s -n "$RUNNER_NS" exec client -- python3 -c 'import os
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
  kl --request-timeout=30s -n "$RUNNER_NS" exec client -- python3 -c 'import os, signal
for p in os.listdir("/proc"):
    if p.isdigit() and int(p) != os.getpid():
        try:
            if b"/scripts/load.py" in open(f"/proc/{p}/cmdline", "rb").read():
                os.kill(int(p), signal.SIGKILL)
        except OSError:
            pass' >>"$LOG" 2>&1
}
# stop_load STOPFILE PID: asks the client to stop and waits for it while retrying the stop file through API blips.
# Its wait is bounded by one request timeout plus a margin and by the cleanup reserve because the client otherwise runs for its whole hour.
# Hitting the bound kills the local stream and in-Pod client but fails because load.jsonl may have lost its end record.
# An in-time exit succeeds only after confirming no in-Pod client remains because overlap would corrupt the next repetition.
stop_load() {
  local stopfile=$1 pid=$2 end cap timed_out=""
  for _ in 1 2 3 4 5; do
    kl --request-timeout=30s -n "$RUNNER_NS" exec client -- touch "$stopfile" >>"$LOG" 2>&1 && break
    sleep 3
  done
  end=$(($(date +%s) + LOAD_TIMEOUT_S + 30))
  cap=$((DEADLINE - TEARDOWN_RESERVE))
  ((end <= cap)) || end=$cap
  while kill -0 "$pid" 2>/dev/null; do
    if (($(date +%s) >= end)); then
      kill "$pid" 2>/dev/null
      timed_out=1
      break
    fi
    sleep 1
  done
  if [[ -n "$timed_out" ]]; then
    kill_load || return 1
    return 1
  fi
  if load_running; then
    kill_load || return 1
    load_running && return 1
  fi
  return 0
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

# run_rep_guarded TAG: run_rep in the same subshell as its watches, so a repetition that stops still ends them.
run_rep_guarded() {
  local rc
  run_rep "$1"
  rc=$?
  stop_watches
  return "$rc"
}

# gpu_evidence POD FAULTED OTHER before|after [previous-json]: the new engine's card and its own success counter.
gpu_evidence() {
  local pod=$1 faulted=$2 other=$3 when=$4 prev=${5:-'{}'} uuid count
  uuid=$(k -n "$NS" exec "$pod" -- nvidia-smi --query-gpu=uuid --format=csv,noheader 2>>"$LOG" | tr -d '[:space:]')
  # Without nvidia-smi in the image, CUDA's own answer from inside the engine's container, in the same GPU-<uuid> form.
  [[ -n "$uuid" ]] || uuid=$(k -n "$NS" exec "$pod" -- python3 -c 'import torch; print("GPU-" + str(torch.cuda.get_device_properties(0).uuid))' 2>>"$LOG" | tr -d '[:space:]')
  # Missing, not zero, when it cannot be read: engine-success.sh prints nothing then.
  count=$(bash "$HERE/engine-success.sh" "$CONTEXT" "$NS" "$pod" "$PORT" 2>>"$LOG")
  python3 -I - "$prev" "$when" "$uuid" "$count" "$(card_uuid "$faulted")" "$(card_uuid "$other")" <<'PY'
import json, sys
g = json.loads(sys.argv[1])
when, uuid, count, faulted, other = sys.argv[2:7]
g["new_pod_uuid"], g["faulted_card_uuid"], g["other_card_uuid"] = uuid, faulted, other
g["success_" + when] = float(count) if count else None
if g.get("success_before") is not None and g.get("success_after") is not None:
    g["new_pod_success_delta"] = g["success_after"] - g["success_before"]
print(json.dumps(g, sort_keys=True))
PY
}

# return_probe NODE TAG: a one-GPU Pod the scheduler must place on the cleared node, through its usual filters.
return_probe() {
  local node=$1 name t0 ended phase got logs
  name="probe-$(tr '[:upper:]' '[:lower:]' <<<"$2")"
  local cmd='["python3", "-c", "print(\"probe ok\")"]'
  [[ "$TARGET" == eks ]] && cmd='null'
  t0=$(date +%s.%N)
  k apply -f - >>"$LOG" 2>&1 <<EOF || { echo '{"ok": false, "why": "create"}'; return; }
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
      command: $cmd
      resources: {limits: {nvidia.com/gpu: 1}}
EOF
  wait_until 180 sh -c "kubectl --context '$CONTEXT' -n $RUNNER_NS get pod $name -o jsonpath='{.status.phase}' | grep -Eq 'Succeeded|Failed'"
  # Read before the logs and the delete, so a slow cleanup is not counted into the time the probe took to run.
  ended=$(date +%s.%N)
  phase=$(k -n "$RUNNER_NS" get pod "$name" -o jsonpath='{.status.phase}')
  got=$(k -n "$RUNNER_NS" get pod "$name" -o jsonpath='{.spec.nodeName}')
  logs=$(k -n "$RUNNER_NS" logs "$name" 2>>"$LOG")
  k -n "$RUNNER_NS" delete pod "$name" --wait=false >>"$LOG" 2>&1
  python3 -I -c 'import json,sys; ok = sys.argv[1] == "Succeeded" and sys.argv[4] in sys.argv[3]
print(json.dumps({"ok": ok, "node": sys.argv[2], "phase": sys.argv[1], "elapsed_s": round(float(sys.argv[5]) - float(sys.argv[6]), 3)}))' \
    "$phase" "$got" "$logs" "$PROBE_PASS" "$ended" "$t0"
}

# ---------------------------------------------------------------------------------------------------------------------

log "serving failover: target $TARGET, arms $ARMS, out $OUT"
prepare
# Made here and not by the first repetition, so a study whose every repetition was skipped is still scored as unrun.
mkdir -p "$OUT/reps"
for tag in $ARMS; do
  need=$(rep_budget "${tag:0:1}")
  if (($(date +%s) + need + TEARDOWN_RESERVE > DEADLINE)); then
    log "$tag NOT RUN: $need s would pass the deadline"
    echo "$tag" >>"$OUT/not-run.txt"
    continue
  fi
  why=$(run_rep_guarded "$tag")
  case $? in
    0) ;;
    2) log "$tag $why"; echo "$tag $why" >>"$OUT/not-run.txt"; rm -rf "$OUT/reps/$tag" ;;
    *) log "$tag stopped: $why"; echo "$tag $why" >>"$OUT/rep-stops.txt"; stop_watches ;;
  esac
done
node_uids >"$OUT/node-uids-end.json"
# A repetition that stopped leaves its directory without rep.json, and the scorer counts it INVALID; one never run is in
# not-run.txt, and the scorer is told the registered arms so an arm with nothing scored is not a pass.
python3 -I "$HERE/score.py" "$OUT/reps" --json "$OUT/verdict.json" | tee "$OUT/verdict.txt"
rc=${PIPESTATUS[0]}
[[ ! -s "$OUT/rep-stops.txt" && ! -s "$OUT/not-run.txt" ]] || { log "repetitions stopped or not run; see rep-stops.txt and not-run.txt"; rc=1; }
exit "$rc"
