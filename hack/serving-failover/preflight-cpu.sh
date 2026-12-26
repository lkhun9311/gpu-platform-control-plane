#!/usr/bin/env bash
# Checks, on a cluster with no GPU node yet, what the serving failover study needs from it that a GPU node cannot add.
# STUDY=failover runs it after serve-rehearse and before buying the cards, so a refusal here costs CPU time only.
#
#   TARGET=eks CONTEXT=<ctx> CONFIRM_CONTEXT=<ctx> OPERATOR_IMAGE=<image@sha256:...> DEADLINE=<epoch> \
#     hack/serving-failover/preflight-cpu.sh <out-dir>
#
# Exit 0 writes PASSED, exit 1 writes FAILED naming the first check that failed, and exit 2 is a refusal that touched nothing.
# checks.tsv holds one row per check with its result, its seconds and what it saw.
set -uo pipefail

refuse() { printf '%s\n' "$*" >&2; exit 2; }

[[ $# == 1 ]] || refuse "usage: preflight-cpu.sh <out-dir>"
OUT=$(realpath -m -- "$1") || exit 2
HERE=$(cd "$(dirname "$0")" && pwd) || exit 2
REPO=$(cd "$HERE/../.." && pwd) || exit 2
cd "$REPO" || exit 2
# shellcheck source=hack/serving-failover/lib.sh
source "$HERE/lib.sh" || exit 2

case "${TARGET:-}" in
  eks)
    [[ -n "${CONTEXT:-}" && "${CONFIRM_CONTEXT:-}" == "$CONTEXT" ]] || refuse "CONFIRM_CONTEXT must repeat CONTEXT"
    [[ "$CONTEXT" != kind-* ]] || refuse "TARGET=eks with a kind context"
    [[ "${OPERATOR_IMAGE:-}" == *@sha256:* ]] || refuse "TARGET=eks needs OPERATOR_IMAGE pinned by digest"
    ENGINE_NS=${ENGINE_NS:-serve-a}
    ;;
  kind)
    [[ "${CONTEXT:-}" == kind-* ]] || refuse "TARGET=kind needs a kind context"
    [[ -n "${OPERATOR_IMAGE:-}" ]] || refuse "OPERATOR_IMAGE is required"
    ENGINE_NS=${ENGINE_NS:-failover}
    ;;
  *) refuse "TARGET must be eks or kind" ;;
esac
[[ "${DEADLINE:-}" =~ ^[0-9]{1,12}$ ]] || refuse "DEADLINE must be epoch seconds"
# A registry or proxy error the kubelet or API server would clear on its own retry must not refuse a whole session,
# so a pull error must persist, and the Pod proxy keep failing, for PREFLIGHT_GRACE_S before a check fails on it.
PREFLIGHT_GRACE_S=${PREFLIGHT_GRACE_S:-120}
[[ "$PREFLIGHT_GRACE_S" =~ ^[1-9][0-9]{0,2}$ ]] || refuse "PREFLIGHT_GRACE_S must be 1 to 999 seconds"
# The grace is timed on EPOCHREALTIME, which bash has only since 5.0.
[[ -n "${EPOCHREALTIME:-}" ]] || refuse "bash 5.0 or later is needed to time the grace"
[[ ! -e "$OUT" || ( -d "$OUT" && -z "$(ls -A -- "$OUT")" ) ]] || refuse "$OUT is not empty; use a fresh output directory"
mkdir -p -- "$OUT" || exit 2

NS=failover-preflight
RUN_ID=preflight-$(date +%s)-$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')
# The probe listens on 9400 because the EKS node security group admits the API server's Pod proxy only on the ports
# infra/aws/cluster/eks.tf lists, and 9400 is the one the runner's exporter reads go through.
PROBE_PORT=9400
SYS=gpu-platform-control-plane-system
LOG=$OUT/preflight.log
STEP=$OUT/.step
: >"$LOG" && : >"$OUT/checks.tsv" || exit 2

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
step() { printf '%s\n' "$*" >"$STEP"; }

# chg: the runner's own way of making an object and undoing exactly it, so this namespace is labelled with this run,
# written down before it is made, and deleted only by its UID.
chg() { python3 -I "$HERE/changes.py" --context "$CONTEXT" --dir "$OUT" --run "$RUN_ID" "$@"; }

check_namespace() {
  local result
  result=$(chg create ns 2>&1 <<<"{\"apiVersion\":\"v1\",\"kind\":\"Namespace\",\"metadata\":{\"name\":\"$NS\"}}") ||
    { printf 'create namespace %s: %s\n' "$NS" "$result"; return 1; }
}

# check_unclaimed: nothing the runner creates is there already, and the tenant runs no engine but the GitOps one.
# The runner refuses both, and by then two cards would be billing.
check_unclaimed() {
  local got
  step "read the names the runner will create"
  got=$(kubectl kustomize config/dcgm-exporter-fault | k get --ignore-not-found -o name -f -) || { echo "read the exporter's names"; return 1; }
  [[ -z "$got" ]] || { echo "already in the cluster: ${got//$'\n'/ }"; return 1; }
  got=$(k get namespace/failover-client clusterrole/failover-serving-eviction clusterrolebinding/failover-serving-eviction --ignore-not-found -o name) ||
    { echo "read the runner's names"; return 1; }
  [[ -z "$got" ]] || { echo "already in the cluster: ${got//$'\n'/ }"; return 1; }
  step "list the engines in $ENGINE_NS"
  got=$(k -n "$ENGINE_NS" get inferencedeployments -o json) || { echo "list the engines in $ENGINE_NS"; return 1; }
  got=$(jq -r '.items[] | .metadata.name + " " + (.metadata.labels["argocd.argoproj.io/instance"] // "-")' <<<"$got") || { echo "parse the engines"; return 1; }
  [[ -z "$got" || "$got" == "qwen25-3b-holdcap gpu-platform-serving" ]] || { echo "engines that are not the GitOps one: ${got//$'\n'/ }"; return 1; }
  echo "no name is taken"
}

check_argo() {
  local apps app
  apps=$(k -n argocd get applications -o json) || { echo "read Argo CD Applications"; return 1; }
  jq -r '.items[] | [.metadata.name, .spec.source.targetRevision, .status.sync.revision, .status.sync.status, .status.health.status] | @tsv' \
    <<<"$apps" >"$OUT/argo-apps.tsv" || { echo "record Argo CD Applications"; return 1; }
  for app in gpu-platform-root gpu-platform-operator; do
    jq -e --arg app "$app" 'any(.items[]; .metadata.name == $app and (.status.sync.revision // "") != "")' \
      <<<"$apps" >/dev/null || { echo "$app is missing or has no sync revision"; return 1; }
  done
  echo "required Applications have sync revisions"
}

check_rbac() {
  local deployments sa answer granted=yes
  local -a permission
  deployments=$(k -n "$SYS" get deploy -l control-plane=controller-manager -o json) ||
    { echo "read controller-manager Deployments"; return 1; }
  jq -e '.items | length == 1' <<<"$deployments" >/dev/null ||
    { echo "expected exactly one controller-manager Deployment in $SYS"; return 1; }
  sa=$(jq -er '.items[0].spec.template.spec.serviceAccountName | select(. != null and . != "")' <<<"$deployments") ||
    { echo "controller-manager Deployment has no serviceAccountName"; return 1; }
  while IFS=' ' read -r -a permission; do
    answer=$(k auth can-i "${permission[@]}" -A --as "system:serviceaccount:$SYS:$sa")
    printf '%s: %s\n' "${permission[*]}" "${answer:-no answer}" >&2
    [[ "$answer" == yes ]] || granted=no
  done < <(operator_move_checks)
  if [[ "$granted" == yes ]]; then
    echo "already granted"
    return 0
  fi
  # A server dry run exposes escalation denials without changing the live grant, and create refuses a leftover the run would refuse too.
  eviction_rbac_manifest "$sa" "$SYS" | k create --dry-run=server -f - >&2 ||
    { echo "server dry-run refused eviction RBAC"; return 1; }
  echo "server dry-run accepted eviction RBAC"
}

pod_manifest() {
  local name=$1 image
  image=$(jq -nc --arg image "$2" '$image') || return 1
  shift 2
  # Leaving out tolerations keeps the probes off the tainted GPU node groups.
  cat <<EOF
---
apiVersion: v1
kind: Pod
metadata:
  name: $name
spec:
  restartPolicy: Never
  containers:
    - name: probe
      image: $image
      imagePullPolicy: IfNotPresent
      command:
EOF
  printf '        - "%s"\n' "$@"
}

check_exec_proxy() {
  local output
  step "create probe Pod"
  pod_manifest probe "$CLIENT_IMAGE" python3 -m http.server "$PROBE_PORT" | k -n "$NS" create -f - >&2 ||
    { echo "create probe Pod"; return 1; }
  step "wait for probe Ready"
  k --request-timeout=0 -n "$NS" wait --for=condition=Ready pod/probe --timeout=300s >&2 ||
    { echo "probe Pod did not become Ready"; return 1; }
  step "exec probe"
  output=$(k -n "$NS" exec probe -- python3 -c 'print("exec-ok")') ||
    { echo "probe exec failed"; return 1; }
  [[ "$output" == exec-ok ]] || { echo "probe exec did not print exec-ok"; return 1; }
  step "read probe Pod proxy"
  # Ready means the container started, not that http.server has bound its port, so the first refusals are retried.
  local give_up=$(($(now_ms) + PREFLIGHT_GRACE_S * 1000))
  until output=$(k get --raw "/api/v1/namespaces/$NS/pods/probe:$PROBE_PORT/proxy/") && [[ -n "$output" ]]; do
    (($(now_ms) < give_up)) || { echo "probe Pod proxy gave no response for ${PREFLIGHT_GRACE_S} s"; return 1; }
    sleep 2
  done
  echo "exec and Pod proxy responded"
}

check_dry_run() {
  local node rollout
  step "read a node name"
  node=$(k get nodes -o jsonpath='{.items[0].metadata.name}') && [[ -n "$node" ]] ||
    { echo "could not read a node name for the NodeHealth"; return 1; }
  step "dry-run NodeHealth"
  k create --dry-run=server -f - >&2 <<EOF || { echo "server refused NodeHealth failover-preflight-dryrun"; return 1; }
apiVersion: platform.lkhun9311.github.io/v1
kind: NodeHealth
metadata: {name: failover-preflight-dryrun}
spec: {nodeName: $node}
EOF
  step "dry-run the Pod that freezes an engine"
  stopper_manifest stopper "$NS" "$node" 0 | k create --dry-run=server -f - >&2 || { echo "server refused the hostPID Pod"; return 1; }
  for rollout in Recreate Surge; do
    step "dry-run InferenceDeployment $rollout"
    eks_engine_spec failover qwen25-failover "$rollout" "$ENGINE_NS" | k create --dry-run=server -f - >&2 ||
      { echo "server refused InferenceDeployment failover with $rollout"; return 1; }
  done
  echo "NodeHealth and both InferenceDeployment rollouts accepted"
}

# now_ms: milliseconds since the epoch.
# A grace is timed on this rather than on SECONDS, which counts whole wall-clock seconds: two readings 3 apart can be
# taken 2.05 s apart, so a grace on SECONDS ends up to a second early.
now_ms() { local us=${EPOCHREALTIME//[!0-9]/}; echo $((us / 1000)); }

wait_for_pods() {
  local snapshot states pod phase waiting complete
  local -A pull_error_since=()
  while true; do
    snapshot=$(k -n "$NS" get pods "$@" -o json) || { echo "read Pod status for $*"; return 1; }
    states=$(jq -r '(.items // [.])[] |
      [.metadata.name, (.status.phase // "-"), (.status.containerStatuses[0].state.waiting.reason // "-")] | @tsv' <<<"$snapshot") ||
      { echo "parse Pod status for $*"; return 1; }
    complete=0
    while IFS=$'\t' read -r pod phase waiting; do
      case "$waiting" in
        InvalidImageName|CreateContainerConfigError)
          echo "$pod: $waiting"
          return 1
          ;;
        ErrImagePull|ImagePullBackOff)
          # The kubelet retries a failed pull, so only an error that outlasts the grace is a registry that refuses.
          : "${pull_error_since[$pod]:=$(now_ms)}"
          if (($(now_ms) - pull_error_since[$pod] >= PREFLIGHT_GRACE_S * 1000)); then
            echo "$pod: $waiting for ${PREFLIGHT_GRACE_S} s"
            return 1
          fi
          ;;
        # Only a Pod with no waiting reason ends the clock, so another waiting reason between retries does not restart it.
        -) unset "pull_error_since[$pod]" ;;
      esac
      case "$phase" in
        Failed)
          k --request-timeout=5s -n "$NS" logs "$pod" >&2 || true
          echo "$pod: phase Failed"
          return 1
          ;;
        Succeeded) ((complete += 1)) ;;
      esac
    done <<<"$states"
    if ((complete == $#)); then
      printf '%s\n' "$snapshot"
      return 0
    fi
    sleep 2
  done
}

check_controller() {
  local result help image_id
  local -a args
  mapfile -t args < <(operator_flag_probe_args)
  step "create controller Pod"
  pod_manifest controller "$OPERATOR_IMAGE" "${args[@]}" | k -n "$NS" create -f - >&2 ||
    { echo "create controller Pod"; return 1; }
  step "wait for controller to exit"
  result=$(wait_for_pods controller) || { echo "$result"; return 1; }
  step "read controller help"
  help=$(k -n "$NS" logs controller) || { echo "read controller logs"; return 1; }
  printf '%s\n' "$help" >&2
  [[ "$help" == *gpu-fault-evict-serving* ]] || { echo "controller help omitted gpu-fault-evict-serving"; return 1; }
  [[ "$help" == *engine-liveness-probe* ]] || { echo "controller help omitted engine-liveness-probe"; return 1; }
  image_id=$(jq -er '.status.containerStatuses[0].imageID | select(. != null and . != "")' <<<"$result") ||
    { echo "controller Pod has no imageID"; return 1; }
  echo "both flags present, imageID=$image_id"
}

check_prepull() {
  local rendered exporters result details i
  local -a images pods=()
  step "render the fault exporter"
  rendered=$(kubectl kustomize config/dcgm-exporter-fault) || { echo "render the fault exporter"; return 1; }
  exporters=$(awk '$1 == "image:" {gsub(/["\047]/, "", $2); print $2}' <<<"$rendered" | sort -u) ||
    { echo "collect fault exporter images"; return 1; }
  [[ -n "$exporters" ]] || { echo "the fault exporter overlay rendered no images"; return 1; }
  mapfile -t images <<<"$exporters"
  for i in "${!images[@]}"; do
    pods+=("prepull-$i")
  done
  step "create the prepull Pods"
  # Creating every Pod before polling lets the nodes pull the images concurrently.
  (
    for i in "${!images[@]}"; do
      pod_manifest "${pods[$i]}" "${images[$i]}" true || exit 1
    done
  ) | k -n "$NS" create -f - >&2 || { echo "create prepull Pods"; return 1; }
  step "wait for all prepull Pods to exit"
  result=$(wait_for_pods "${pods[@]}") || { echo "$result"; return 1; }
  details=$(jq -er '[(.items // [.])[] |
    .status.containerStatuses[0].imageID as $id |
    if $id == null or $id == "" then error("missing imageID for " + .metadata.name)
    else "\(.spec.containers[0].image) imageID=\($id)" end] | join(", ")' \
    <<<"$result") || { echo "prepull Pods did not report imageIDs"; return 1; }
  echo "$details"
}

bounded() {
  local check=$1 bound=$2 now remaining duration
  now=$(date +%s%3N) || return 1
  remaining=$((10#$DEADLINE * 1000 - now))
  ((remaining > 0)) || { echo "deadline reached"; return 1; }
  ((remaining <= bound * 1000)) || remaining=$((bound * 1000))
  printf -v duration '%d.%03d' "$((remaining / 1000))" "$((remaining % 1000))"
  # A process group timeout also bounds requests and pipelines that stall outside kubectl's request timer.
  timeout --signal=KILL "$duration" bash -uo pipefail -c "$check"
}

record() {
  printf '%s\t%s\t%s\t%s\n' "$@" | tee -a "$OUT/checks.tsv" "$LOG"
}

run_check() {
  local check=$1 bound=$2 start=$SECONDS detail rc status=FAIL current=""
  : >"$STEP" || return 1
  detail=$(bounded "check_${check//-/_}" "$bound" 2>>"$LOG")
  rc=$?
  case "$rc" in
    0) status=PASS ;;
    124|137)
      read -r current <"$STEP" || true
      detail="timed out${current:+ while attempting to $current}"
      ;;
  esac
  rm -f -- "$STEP"
  detail=${detail//$'\n'/ }
  detail=${detail//$'\r'/ }
  detail=${detail//$'\t'/ }
  if [[ "$status" == FAIL ]]; then
    detail=${detail:-check failed}
    printf '%s: %s\n' "$check" "$detail" >"$OUT/FAILED"
  fi
  if [[ "$check" != namespace || "$status" == FAIL ]]; then
    record "$check" "$status" "$((SECONDS - start))" "$detail" || return 1
  fi
  [[ "$status" == PASS ]]
}

cleanup() {
  local rc=$?
  trap '' TERM INT
  # Whether this run made the namespace is the journal's to say: a create whose answer was lost is in it, and a
  # namespace another run made since is not this run's label.
  if ! timeout --signal=KILL 150 python3 -I "$HERE/changes.py" --context "$CONTEXT" --dir "$OUT" --run "$RUN_ID" undo ns --wait 120 >>"$LOG" 2>&1; then
    printf 'could not delete namespace %s\n' "$NS" | tee -a "$LOG" >&2
    [[ -e "$OUT/FAILED" ]] || printf 'cleanup: could not delete namespace %s\n' "$NS" >"$OUT/FAILED"
    exit 1
  fi
  # Said only now, because a check that leaves something behind has not passed.
  ((rc != 0)) || touch "$OUT/PASSED" || exit 1
}

# Exporting the check functions lets timeout supervise each worker and its kubectl children.
export HERE RUN_ID CONTEXT TARGET OUT STEP NS PROBE_PORT PREFLIGHT_GRACE_S SYS REPO ENGINE_NS CLIENT_IMAGE OPERATOR_IMAGE
export -f k chg stopper_manifest step now_ms pod_manifest wait_for_pods eks_engine_spec operator_move_checks eviction_rbac_manifest operator_flag_probe_args
export -f check_namespace check_unclaimed check_argo check_rbac check_exec_proxy check_dry_run check_controller check_prepull

trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
run_check namespace 60 || exit 1
if [[ "$TARGET" == eks ]]; then
  run_check argo 30 || exit 1
  run_check unclaimed 60 || exit 1
else
  record argo SKIP 0 "kind has no Argo CD" || exit 1
  record unclaimed SKIP 0 "the rehearsal builds its own cluster" || exit 1
fi
run_check rbac 60 || exit 1
run_check exec-proxy 300 || exit 1
run_check dry-run 60 || exit 1
run_check controller 300 || exit 1
run_check prepull 600 || exit 1
