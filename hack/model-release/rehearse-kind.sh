#!/usr/bin/env bash
# Runs the model release pipeline end to end on CPU stub engines in a throwaway kind cluster: a canary beside the
# stable InferenceDeployment, a RoundRobin split through the gateway, the gate on the gateway's own records, then
# promote or roll back, each with a guard load that the stable backend must answer without a failure.
#
# The design, the gate rule and what this does not claim: docs/superpowers/specs/2026-12-11-model-release-pipeline-design.md.
# The cluster setup and the ownership rules are hack/serving-release.sh's, copied.
#
#   MODE=rehearse (default)   promotes r2 over the committed stable (r1), then rolls back r3 (TTFT 2.5 s) over r2;
#                             green only when the verdicts are promote then rollback and every check below holds.
#   MODE=release CANDIDATE=ref  one candidate reference against the committed stable; green only on a promotion.
#   OUT=dir                   the run directory; KEEP=1 leaves the cluster up.
#   CLUSTER=name              the kind cluster to create; it must not exist yet, and the default is new per run.
#   REQUESTS, CONCURRENCY     the window's traffic (default 240 at 4); RoundRobin gives each arm half.
#
# Exit 0 is a pass, 1 a release or a check that failed, 2 a setup failure.
# Only a cluster this run created is ever deleted.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

MODE=${MODE:-rehearse}
# A per-run name, so a run never lands on, or tears down, a cluster someone else made under a shared name.
CLUSTER=${CLUSTER:-model-release-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
SERVING_NS=serving
BASE=stub-chat
TENANT=tenant-a
KEY=key-a
TAG=model-release
STUB_IMG=benchharness:$TAG
# Apart from serving-release.sh's 31090 and gateway-replica-limit.sh's 31080, so the runs can coexist.
GW_PORT=31096
METRICS_PORT=31097
GW=http://127.0.0.1:$GW_PORT
URL=$GW/v1/chat/completions
METRICS_URL=http://127.0.0.1:$METRICS_PORT/metrics
WAIT_S=${WAIT_S:-180}
REQUESTS=${REQUESTS:-240}
CONCURRENCY=${CONCURRENCY:-4}
# The guard runs for the whole action and stops when it ends; this only bounds a stuck action.
GUARD_MAX_S=${GUARD_MAX_S:-600}
SRC=hack/model-release
REL=(python3 -I "$SRC/release.py")
STABLE_MANIFEST=config/model-release/serving/stable.yaml
OUT=${OUT:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/model-release-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
# Everything private to the run, the ownership mark included, lives here, so a run without it must not go on.
# It is made absolute, because kind records the mount by its absolute path and a relative TMPDIR would hide it.
WORK=$(mktemp -d) && WORK=$(realpath "$WORK") && [ -d "$WORK" ] \
  || { echo "model-release: cannot make a private directory" >&2; exit 2; }
mkdir -p "$OUT"

log()  { echo -e "$*" | tee -a "$LOG"; }
run()  { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k()    { kubectl --context "$KCTX" "$@"; }
# OWN_CLUSTER turns 1 only once kind create has succeeded for a name that did not exist before this run and the
# control-plane container's ID is recorded in NODE_ID.
# CREATING marks the window in which create ran but its result is not known, as when a signal lands during it.
OWN_CLUSTER=0
CREATING=0
NODE_ID=
# The node mounts this run's own empty directory, so one docker inspect can tell this run's container from a
# same-named one that replaced it, even the moment create returns.
OWNER_DIR=$WORK/owner
mkdir -p "$OWNER_DIR"
# node_id prints the control-plane container's ID only when that container mounts OWNER_DIR.
node_id() {
  local id srcs
  read -r id srcs < <(docker inspect -f '{{.Id}}{{range .Mounts}} {{.Source}}{{end}}' "$CLUSTER-control-plane" 2>>"$LOG") || return 1
  [ -n "$id" ] && [[ " $srcs " == *" $OWNER_DIR "* ]] || return 1
  echo "$id"
}
# The run keeps its own kubeconfig, so it never writes to or prunes entries in the caller's.
# The file is new to this run, so the teardown that removes it can never remove an earlier run's.
KUBECONFIG=$(mktemp "$OUT/kubeconfig.XXXXXX") || { echo "cannot make a kubeconfig in $OUT" >&2; exit 2; }
export KUBECONFIG
# teardown is the one cleanup path, run by the EXIT trap after a normal end, a die and a signal alike.
teardown() {
  # A guard still running would keep sending to a cluster that is about to go.
  [ -n "${GUARD_PID:-}" ] && kill "$GUARD_PID" 2>/dev/null
  rm -rf "$WORK"
  [ "${KEEP:-0}" = 1 ] || rm -f "$KUBECONFIG"
  if [ "$OWN_CLUSTER" = 1 ]; then
    if [ "${KEEP:-0}" = 1 ]; then
      echo "teardown: KEEP=1, cluster $CLUSTER left up; its kubeconfig is $KUBECONFIG" >>"$LOG"
    else
      # kind delete looks the nodes up by name again, so this removes the one container this run created, by its ID.
      # The cluster has that single node, and a container of the same name made since is left alone.
      docker rm -f -v "$NODE_ID" >>"$LOG" 2>&1 || echo "teardown: could not remove node $NODE_ID of $CLUSTER" | tee -a "$LOG" >&2
    fi
    OWN_CLUSTER=0
  elif [ "$CREATING" = 1 ] && NODE_ID=$(node_id); then
    # Create was interrupted after this run's marked node started, so that node is this run's to remove.
    if [ "${KEEP:-0}" = 1 ]; then
      echo "teardown: KEEP=1, half-made node $NODE_ID of $CLUSTER left up" >>"$LOG"
    else
      docker rm -f -v "$NODE_ID" >>"$LOG" 2>&1 || echo "teardown: could not remove node $NODE_ID of $CLUSTER" | tee -a "$LOG" >&2
    fi
  elif [ "$CREATING" = 1 ]; then
    # Whether create finished is unknown, so the name alone is not enough to delete it.
    echo "teardown: kind create for $CLUSTER was interrupted; its node is this run's only if it mounts $OWNER_DIR (docker inspect $CLUSTER-control-plane)" | tee -a "$LOG" >&2
  fi
}
# A setup failure exits 2, apart from a release's 1, so a broken cluster is never read as a rolled-back candidate.
die() {
  log "SETUP FAILED at: $*"
  jq -n --arg mode "$MODE" --arg step "$*" '{mode: $mode, result: "setup-failed", step: $step}' >"$OUT/summary.json"
  tail -20 "$LOG" >&2
  exit 2
}
trap teardown EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# A setting the script cannot honour is refused before anything is built, rather than failing halfway.
for setting in WAIT_S REQUESTS CONCURRENCY GUARD_MAX_S; do
  [[ ${!setting} =~ ^[1-9][0-9]*$ ]] || die "$setting must be a positive whole number, got '${!setting}'"
done
# Ownership is checked with docker inspect and docker rm, so kind must put its nodes on docker too.
[ "${KIND_EXPERIMENTAL_PROVIDER:-docker}" = docker ] || die "KIND_EXPERIMENTAL_PROVIDER=$KIND_EXPERIMENTAL_PROVIDER; this script supports docker only"

# The committed stable manifest names the reference it was rendered from, so the release starts from what Argo
# would have synced.
COMMITTED_REF=$(sed -n 's|^ *"model-release.platform.lkhun9311.github.io/ref": "\(.*\)"$|\1|p' "$STABLE_MANIFEST")
[ -n "$COMMITTED_REF" ] && [ -f "$COMMITTED_REF" ] || die "$STABLE_MANIFEST names no reference file"
case "$MODE" in
  rehearse) SCENARIOS=("promote|$COMMITTED_REF|config/model-release/models/stub-chat/r2.json|promote"
                       "rollback|config/model-release/models/stub-chat/r2.json|config/model-release/models/stub-chat/r3.json|rollback") ;;
  release)
    [ -n "${CANDIDATE:-}" ] && [ -f "$CANDIDATE" ] || die "MODE=release needs CANDIDATE set to a model reference, got '${CANDIDATE:-}'"
    # The run writes under OUT, so a candidate there could be overwritten mid-run; every step reads a private copy.
    case "$(realpath "$CANDIDATE")" in "$(realpath "$OUT")"/*) echo "model-release: CANDIDATE must not be inside OUT ($OUT)" >&2; exit 2 ;; esac
    SCENARIOS=("release|$COMMITTED_REF|$CANDIDATE|promote") ;;
  *) die "MODE=$MODE is neither rehearse nor release" ;;
esac
# Every reference is copied once, here, and only the copy is read from now on: verified, rendered, recorded.
# The build takes minutes, so a file in the working tree could change between the check and the use; the copy
# cannot, and the record names the repository path it came from and the copy's sha256.
# The files a reference lists are copied with it, under $OUT/refs/artifacts, and the copy is what is verified again
# at each decision.
# A reference that does not match its files is refused before a cluster exists, so nothing unverified is served.
mkdir -p "$OUT/refs/artifacts"
ARTIFACTS="$OUT/refs/artifacts"
FROZEN=()
for s in "${SCENARIOS[@]}"; do
  IFS='|' read -r name sref cref expect <<<"$s"
  cp "$sref" "$OUT/refs/$name-stable.json" && cp "$cref" "$OUT/refs/$name-candidate.json" || die "snapshot $sref $cref"
  run "${REL[@]}" snapshot-artifacts --to "$ARTIFACTS" "$OUT/refs/$name-stable.json" "$OUT/refs/$name-candidate.json" \
    || die "snapshot-artifacts $sref $cref (snapshots in $OUT/refs)"
  FROZEN+=("$name|$OUT/refs/$name-stable.json|$OUT/refs/$name-candidate.json|$expect|$sref|$cref")
done
SCENARIOS=("${FROZEN[@]}")
cp "$COMMITTED_REF" "$OUT/refs/committed.json" || die "snapshot $COMMITTED_REF"
# The stable manifest is frozen with its references, so the first sync and the promotion patch read the same file.
mkdir -p "$WORK/serving" && cp config/model-release/serving/* "$WORK/serving/" || die "snapshot config/model-release/serving"

export PATH="$PWD/bin:$PATH"
command -v kustomize >/dev/null || make kustomize >>"$LOG" 2>&1 || die "make kustomize"
for tool in docker kind kubectl kustomize jq curl python3; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
# cluster_exists answers 0 when the name is taken, 1 when it is free, and 2 when kind cannot list its clusters.
cluster_exists() {
  local list
  list=$(kind get clusters 2>>"$LOG") || return 2
  grep -qx -- "$CLUSTER" <<<"$list"
}
cluster_exists; case $? in
  0) die "kind cluster $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create" ;;
  2) die "kind get clusters" ;;
esac
log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), mode $MODE"

log "== build"
run make docker-build IMG=controller:$TAG || die "operator image"
run make docker-build-gateway GATEWAY_IMG=gateway:$TAG || die "gateway image"
run make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMG" || die "stub image"

log "== cluster $CLUSTER"
# Checked again after the build, which takes minutes; kind create refuses a taken name as well.
cluster_exists; case $? in
  0) die "kind cluster $CLUSTER appeared during the build; this run will not touch it" ;;
  2) die "kind get clusters" ;;
esac
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
      - {containerPort: $METRICS_PORT, hostPort: $METRICS_PORT, listenAddress: "127.0.0.1", protocol: TCP}
    extraMounts:
      - {hostPath: $OWNER_DIR, containerPath: /model-release-owner, readOnly: true}
EOF
# --retain stops kind from deleting by name when create fails: if another run took the name while this one
# provisioned, the nodes kind would delete are that run's.
# CREATING stays 1 until ownership is settled, so a failure or a signal at any point in between reaches the
# teardown branch that removes a node carrying this run's mount, and only such a node.
CREATING=1
run kind create cluster --name "$CLUSTER" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG" --retain \
  || die "kind create; a node without this run's mount is not touched"
NODE_ID=$(node_id) || NODE_ID=
[ -n "$NODE_ID" ] || die "find a node of $CLUSTER that mounts $OWNER_DIR; whatever holds the name is left up"
OWN_CLUSTER=1
CREATING=0
for img in controller:$TAG gateway:$TAG "$STUB_IMG"; do
  run kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
done

log "== kueue, CRDs, operator, gateway"
# The operator's controllers watch Kueue kinds and do not start their caches without these CRDs.
run k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml || die "kueue"
run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
# Kueue's webhook can refuse the first applies for a moment after its Deployment is Available
# (hack/serving-release.sh says how that was found), so applies are retried for a minute.
apply_kustomization() {
  local dir=$1 i
  for i in $(seq 1 12); do
    kustomize build "$dir" | k apply --server-side -f - >>"$LOG" 2>&1 && return 0
    log "  apply $dir failed (attempt $i), retrying"
    sleep 5
  done
  return 1
}
apply_kustomization config/crd || die "CRDs"
k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
apply_kustomization config/operator || die "operator"
OPDEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
# Both kustomizations pin an ECR digest a kind node cannot pull, so the local builds are set explicitly.
run k -n "$NS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"
apply_kustomization config/gateway || die "gateway"
k -n "$NS" create secret generic gateway-api-keys --from-literal=$KEY=$TENANT >>"$LOG" 2>&1 || die "api keys"
# The gate reads each request's diagnostics entry, which the gateway keeps only when asked to.
k -n "$NS" get deploy gateway -o json \
  | jq --arg img "gateway:$TAG" '.spec.template.spec.containers[0].image = $img
      | .spec.template.spec.containers[0].args = ((.spec.template.spec.containers[0].args // []) + ["--diagnostics-requests=20000"])' \
  | k replace -f - >>"$LOG" 2>&1 || die "gateway image and diagnostics flag"
run k -n "$NS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"

log "== tenant"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# The rate limit is generous on purpose: a 429 inside the window would be refused as unattributed, not judged.
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "tenant policy and gateway Services"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: tenant-a-quota
spec:
  tenant: $TENANT
  targetNamespace: $SERVING_NS
  gpuClass: l40s
  limits:
    gpuCount: 4
  rateLimit:
    requestsPerMinute: 12000
    burst: 600
---
apiVersion: v1
kind: Service
metadata:
  name: gateway-model-release
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}
---
# The gateway's metrics port stays off its own Service on purpose (config/gateway/service.yaml); this one exists
# only inside the throwaway cluster, so the gate can scrape the counters from the host.
apiVersion: v1
kind: Service
metadata:
  name: gateway-model-release-metrics
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: metrics, port: 8081, targetPort: metrics, nodePort: $METRICS_PORT}
EOF

# await_ready waits until the controller has observed this generation of InferenceDeployment name, rendered the
# spec's model into its Deployment, and every replica of that rendering is Ready; it writes the last poll's facts.
await_ready() {
  local name=$1 gen=$2 uri=$3 out=$4 deadline infd dep facts
  deadline=$(( $(date +%s) + WAIT_S ))
  while :; do
    infd=$(k -n "$SERVING_NS" get inferencedeployment "$name" -o json 2>>"$LOG") || infd=
    dep=$(k -n "$SERVING_NS" get deploy "$name" -o json 2>>"$LOG") || dep=
    facts=$(jq -cn --argjson i "${infd:-null}" --argjson d "${dep:-null}" --argjson gen "$gen" --arg m "$BASE" --arg u "$uri" '
      {name: $i.metadata.name, wantGeneration: $gen,
       readError: ($i == null or $d == null),
       observedGeneration: ($i.status.observedGeneration // 0),
       phase: $i.status.phase,
       renderedArgs: $d.spec.template.spec.containers[0].args,
       renderedNew: ($d.spec.template.spec.containers[0].args == ["--model", $m, "--model-path", $u]),
       replicasConverged: ($d != null
         and ($d.status.observedGeneration // 0) == $d.metadata.generation
         and ($d.spec.replicas // 0) > 0
         and ($d.status.replicas // 0) == $d.spec.replicas
         and ($d.status.updatedReplicas // 0) == $d.spec.replicas
         and ($d.status.readyReplicas // 0) == $d.spec.replicas)}
      | .ready = ((.readError | not) and .observedGeneration >= $gen and .phase == "Ready"
                  and .renderedNew and .replicasConverged)' 2>>"$LOG") \
      || facts='{"readError": true, "ready": false}'
    if [ "$(jq -r .ready <<<"$facts")" = true ]; then
      jq '. + {result: "ready"}' <<<"$facts" >"$out"
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      jq --argjson waited "$WAIT_S" '. + {result: "timeout", waitedSeconds: $waited}' <<<"$facts" >"$out"
      return 1
    fi
    sleep 3
  done
}

# apply_infd applies one rendered InferenceDeployment and prints the generation the API server gave it.
apply_infd() {
  k apply -o jsonpath='{.metadata.generation}' -f "$1" 2>>"$LOG"
}

# await_gone waits until the InferenceDeployment and the Pods it rendered no longer exist.
await_gone() {
  local name=$1 deadline
  deadline=$(( $(date +%s) + WAIT_S ))
  while k -n "$SERVING_NS" get inferencedeployment "$name" >/dev/null 2>&1 \
     || [ -n "$(k -n "$SERVING_NS" get deploy "$name" -o name 2>/dev/null)" ]; do
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 2
  done
}

# identity is what "the stable object was not written" compares: the generation and the spec, never the status.
identity() {
  k -n "$SERVING_NS" get inferencedeployment "$BASE" -o json 2>>"$LOG" | jq -c '{generation: .metadata.generation, spec}'
}

log "== stable from $STABLE_MANIFEST"
# Applying the kustomization directory stands in for the Argo CD sync of it.
kustomize build "$WORK/serving" >"$WORK/stable.yaml" || die "kustomize build of the frozen config/model-release/serving"
grep -q "image: $STUB_IMG\$" "$WORK/stable.yaml" || die "$STABLE_MANIFEST does not run $STUB_IMG, the image this run loads"
mkdir -p "$OUT/initial"
cp "$WORK/stable.yaml" "$OUT/initial/stable.yaml"
gen=$(apply_infd "$WORK/stable.yaml") || die "apply the committed stable"
await_ready "$BASE" "$gen" "$(jq -r .storageUri "$OUT/refs/committed.json")" "$OUT/initial/wait.json" || die "the committed stable never became Ready"
run "${REL[@]}" settle --url "$URL" --key "$KEY" --model "$BASE" --run-id initial \
  --backends "$SERVING_NS/$BASE" --max-s 60 || die "the gateway never routed to the stable backend"

STABLE_BACKEND=$SERVING_NS/$BASE
CANARY_BACKEND=$SERVING_NS/$BASE-canary
GUARD_PID=

# start_guard keeps traffic on the model while an action runs; stop_guard ends it and checks it.
start_guard() {
  local dir=$1
  rm -f "$dir/guard.stop"
  # The scrapes around the guard are what can say no request fell back to another backend under its header.
  run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/guard-metrics-before.json"
  "${REL[@]}" guard --url "$URL" --key "$KEY" --model "$BASE" --run-id "$(basename "$dir")" --concurrency 2 \
    --stop-file "$dir/guard.stop" --max-s "$GUARD_MAX_S" --rows "$dir/guard-rows.jsonl" >>"$LOG" 2>&1 &
  GUARD_PID=$!
}
# stop_guard fails when the guard exited non-zero, which it does when its deadline ran out before the stop file,
# or when the stable backend did not answer a request sent by the action's start and one sent after its end.
stop_guard() {
  local dir=$1 started=$2 ended=$3 status
  # The guard keeps sending for a few seconds after the action, so requests that resolved the route just before the
  # change are also in its rows, and some are sent after the action's end.
  sleep 5
  touch "$dir/guard.stop"
  wait "$GUARD_PID"
  status=$?
  GUARD_PID=
  GUARD_EXIT=$status
  run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/guard-metrics-after.json"
  "${REL[@]}" guard-check --rows "$dir/guard-rows.jsonl" --stable-backend "$STABLE_BACKEND" \
    --action-start "$started" --action-end "$ended" --metrics-before "$dir/guard-metrics-before.json" \
    --metrics-after "$dir/guard-metrics-after.json" --tenant "$TENANT" --model "$BASE" >"$dir/guard.json" 2>>"$LOG" \
    || return 1
  [ "$status" = 0 ] || { log "  the guard exited $status, so it stopped sending before the action ended"; return 1; }
}

# workload_json saves a Deployment and its Pods, which rollout-check compares across a promotion.
workload_json() {
  local name=$1 prefix=$2 dep sel
  dep=$(k -n "$SERVING_NS" get deploy "$name" -o json 2>>"$LOG") || dep=null
  echo "$dep" >"$prefix-deployment.json"
  sel=$(jq -r '.spec.selector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<<"$dep" 2>>"$LOG")
  if [ -n "$sel" ]; then
    k -n "$SERVING_NS" get pods -l "$sel" -o json >"$prefix-pods.json" 2>>"$LOG" || echo '{"items": []}' >"$prefix-pods.json"
  else
    echo '{"items": []}' >"$prefix-pods.json"
  fi
}

# await_pods_gone waits until no Pod named in a workload_json Pod list exists.
# The action ends only once the replaced Pods are gone, so the guard covers their drain and their shutdown too.
# Without it the guard stopped while the old Pod was still terminating, and a cut at its exit would go unseen.
await_pods_gone() {
  local list=$1 deadline name left
  deadline=$(( $(date +%s) + WAIT_S ))
  while :; do
    left=
    for name in $(jq -r '.items[].metadata.name' "$list" 2>>"$LOG"); do
      k -n "$SERVING_NS" get pod "$name" >/dev/null 2>&1 && left="$left $name"
    done
    [ -z "$left" ] && return 0
    [ "$(date +%s)" -ge "$deadline" ] && { log "  Pods still present after ${WAIT_S}s:$left"; return 1; }
    sleep 2
  done
}

# diagnose saves what explains a failed request after the fact: the gateway's log and the serving namespace's events.
# The rehearsal on ae6cffcf kept neither, so the error behind its two 502s could not be read back.
diagnose() {
  local dir=$1
  k -n "$NS" logs deploy/gateway --since=15m >"$dir/gateway.log" 2>>"$LOG" || true
  k -n "$SERVING_NS" get events -o json >"$dir/events.json" 2>>"$LOG" || true
}

# release_one runs one candidate against the stable now in the cluster; it writes the scenario's release record
# and sets SCENARIO_RESULT to pass or fail.
# It runs in this shell, not a subshell, so the teardown trap still knows the guard it may have started.
# expected_action is the action a scenario's expected verdict calls for.
expected_action() {
  if [ "$1" = promote ]; then echo promote; else echo remove-canary; fi
}

release_one() {
  local name=$1 sref=$2 cref=$3 expect=$4 ssrc=$5 csrc=$6 dir verdict gen ok=true before after_id action reason
  local started ended decision baseline_ok=true
  dir=$OUT/$name
  SCENARIO_RESULT=fail
  rm -rf "$dir"
  mkdir -p "$dir/gitops"
  echo '{}' >"$dir/canary-wait.json"
  log "== release $name: $(jq -r '.name + "@" + .revision' "$cref") over $(jq -r '.name + "@" + .revision' "$sref"), expect $expect"
  before=$(identity) || before=
  echo "$before" >"$dir/stable-before.json"
  # The scenario's stable reference must be what serves now, or a failed earlier transition would leave this one
  # judging a canary against a stable its record does not name.
  k -n "$SERVING_NS" get inferencedeployment "$BASE" -o json >"$dir/stable-live.json" 2>>"$LOG" \
    || echo null >"$dir/stable-live.json"
  # The Deployment and its Pods are read too, so a spec that names the reference while old Pods still serve is refused.
  workload_json "$BASE" "$dir/baseline"
  "${REL[@]}" baseline-check --ref "$sref" --live "$dir/stable-live.json" --deployment "$dir/baseline-deployment.json" \
    --pods "$dir/baseline-pods.json" >"$dir/baseline.json" 2>>"$LOG" || baseline_ok=false
  [ -s "$dir/baseline.json" ] || echo null >"$dir/baseline.json"

  GUARD_EXIT=
  echo null >"$dir/rollout.json"
  "${REL[@]}" render --ref "$cref" --ref-source "$csrc" --role canary --base "$BASE" --namespace "$SERVING_NS" \
    --image "$STUB_IMG" --out "$dir/canary.yaml" 2>>"$LOG" || { log "  render canary failed"; return; }
  if [ "$baseline_ok" != true ]; then
    # Nothing is deployed against a baseline that is not the expected one; the record names what does serve.
    log "  the live stable is not a converged $(jq -r '.name + "@" + .revision' "$sref"): $(jq -c '{reason, live, convergence}' "$dir/baseline.json" 2>/dev/null)"
    ok=false
    jq -n --slurpfile b "$dir/baseline.json" '{schema: "model-release-record/v1", verdict: "refused",
      reasons: [{code: ($b[0].reason // "baseline-differs"),
                 detail: "the live stable is not the scenario'"'"'s stable reference, serving and converged"}],
      baseline: $b[0]}' >"$dir/record.json"
  elif ! gen=$(apply_infd "$dir/canary.yaml") || ! await_ready "$BASE-canary" "$gen" "$(jq -r .storageUri "$cref")" "$dir/canary-wait.json"; then
    # A canary that never served was not judged, so the record says refused and the canary is removed.
    log "  canary never became Ready"
    jq -n --slurpfile w "$dir/canary-wait.json" '{schema: "model-release-record/v1", verdict: "refused",
      reasons: [{code: "canary-not-ready", detail: "the canary did not become Ready at its generation"}], wait: $w[0]}' \
      >"$dir/record.json"
  elif ! run "${REL[@]}" settle --url "$URL" --key "$KEY" --model "$BASE" --run-id "$name-settle" \
      --backends "$STABLE_BACKEND,$CANARY_BACKEND" --max-s 60; then
    log "  the gateway never routed to both arms"
    jq -n '{schema: "model-release-record/v1", verdict: "refused",
      reasons: [{code: "split-not-seen", detail: "settle did not see both backends answer within 60 s"}]}' >"$dir/record.json"
  else
    # The scrapes bracket the window, and a failed scrape leaves its file absent, which the gate refuses.
    run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/metrics-before.json"
    # A failed load or decide still falls through to the canary's removal, so no unjudged canary keeps serving.
    if ! run "${REL[@]}" load --url "$URL" --diag-base "$GW" --key "$KEY" --model "$BASE" --run-id "$name" \
        --requests "$REQUESTS" --concurrency "$CONCURRENCY" --rows "$dir/rows.jsonl" --window "$dir/window.json"; then
      log "  load failed"
      ok=false
      jq -n '{schema: "model-release-record/v1", verdict: "refused",
        reasons: [{code: "load-failed", detail: "the load step failed, so there is no window to judge"}]}' >"$dir/record.json"
    else
      run "${REL[@]}" scrape --url "$METRICS_URL" --out "$dir/metrics-after.json"
      if ! run "${REL[@]}" decide --rows "$dir/rows.jsonl" --window "$dir/window.json" \
          --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" --stable-ref "$sref" --canary-ref "$cref" \
          --stable-ref-source "$ssrc" --canary-ref-source "$csrc" --artifacts-root "$ARTIFACTS" --stable-backend "$STABLE_BACKEND" --canary-backend "$CANARY_BACKEND" --tenant "$TENANT" --out "$dir/record.json"; then
        log "  decide failed"
        ok=false
        jq -n '{schema: "model-release-record/v1", verdict: "refused",
          reasons: [{code: "decide-failed", detail: "decide wrote no record"}]}' >"$dir/record.json"
      else
        # The record must recompute from the files it names before anything acts on it; recheck.txt says how it did.
        "${REL[@]}" recheck --record "$dir/record.json" --rows "$dir/rows.jsonl" --window "$dir/window.json" \
          --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" >"$dir/recheck.txt" 2>&1 || ok=false
        # The action is release.py's, which promotes only a promote record that rechecks; the verdict alone never does.
        # A failed action still removes the canary below, but it is a failed scenario, not a quiet remove-canary.
        if ! decision=$("${REL[@]}" action --record "$dir/record.json" --rows "$dir/rows.jsonl" --window "$dir/window.json" \
            --before "$dir/metrics-before.json" --after "$dir/metrics-after.json" 2>>"$LOG"); then
          log "  action failed"
          ok=false
          decision=
        fi
      fi
    fi
  fi
  verdict=$(jq -r .verdict "$dir/record.json")
  action=$(jq -r '.action // empty' <<<"${decision:-null}" 2>/dev/null)
  reason=$(jq -r '.reason // empty' <<<"${decision:-null}" 2>/dev/null)
  # Anything but an explicit promote, a missing or unreadable decision included, removes the canary.
  if [ "$action" != promote ]; then
    action=remove-canary
    reason=${reason:-"no promote decision (verdict $verdict)"}
  fi
  log "  verdict $verdict: $(jq -c '[.reasons[]?.code]' "$dir/record.json"), arms $(jq -c '.arms // {} | map_values({rows, errors, ttftP99Ms})' "$dir/record.json")"

  log "  action $action: $reason"

  start_guard "$dir"
  # The guard sends before the action starts, so its rows can show the stable backend answering at the start.
  sleep 3
  started=$(date +%s.%N)
  workload_json "$BASE-canary" "$dir/canary-before"
  if [ "$action" = promote ]; then
    # The promotion is the stable manifest rendered from the candidate; in kind it is applied as Argo would sync it.
    "${REL[@]}" render --ref "$cref" --ref-source "$csrc" --role stable --base "$BASE" --namespace "$SERVING_NS" \
      --image "$STUB_IMG" --out "$dir/gitops/stable.yaml" 2>>"$LOG" || ok=false
    diff -u --label "a/$STABLE_MANIFEST" --label "b/$STABLE_MANIFEST" "$WORK/serving/stable.yaml" "$dir/gitops/stable.yaml" \
      >"$dir/promotion.patch"
    workload_json "$BASE" "$dir/stable-before"
    if gen=$(apply_infd "$dir/gitops/stable.yaml") \
        && await_ready "$BASE" "$gen" "$(jq -r .storageUri "$cref")" "$dir/stable-wait.json"; then
      # A promotion that changed no Pod template rolled nothing, and the guard over it would test no rolling update.
      workload_json "$BASE" "$dir/stable-after"
      "${REL[@]}" rollout-check --dep-before "$dir/stable-before-deployment.json" \
        --dep-after "$dir/stable-after-deployment.json" --pods-before "$dir/stable-before-pods.json" \
        --pods-after "$dir/stable-after-pods.json" --model "$BASE" --uri "$(jq -r .storageUri "$cref")" \
        >"$dir/rollout.json" 2>>"$LOG" || { log "  the stable Deployment did not roll to new Ready Pods with a drain"; ok=false; }
      await_pods_gone "$dir/stable-before-pods.json" || ok=false
      # The canary goes only once the stable serves the new version, so neither arm is ever missing.
      run k -n "$SERVING_NS" delete inferencedeployment "$BASE-canary" --wait=true || ok=false
      await_gone "$BASE-canary" || ok=false
      await_pods_gone "$dir/canary-before-pods.json" || ok=false
    else
      log "  the promoted stable did not become Ready; the canary is left serving beside it"
      ok=false
    fi
  else
    run k -n "$SERVING_NS" delete inferencedeployment "$BASE-canary" --ignore-not-found --wait=true || ok=false
    await_gone "$BASE-canary" || ok=false
    await_pods_gone "$dir/canary-before-pods.json" || ok=false
  fi
  ended=$(date +%s.%N)
  stop_guard "$dir" "$started" "$ended" || ok=false
  diagnose "$dir"
  after_id=$(identity) || after_id=
  echo "$after_id" >"$dir/stable-after.json"

  local untouched=null
  if [ "$action" = remove-canary ]; then
    if [ -n "$before" ] && [ "$before" = "$after_id" ]; then untouched=true; else untouched=false; ok=false; fi
  fi
  [ "$verdict" = "$expect" ] || ok=false
  # The action that ran must be the one the expected verdict calls for, not only the verdict.
  [ "$action" = "$(expected_action "$expect")" ] || { log "  action $action, expected $(expected_action "$expect")"; ok=false; }
  [ "$(k -n "$SERVING_NS" get inferencedeployment "$BASE-canary" -o name 2>/dev/null)" = "" ] || ok=false
  [ -s "$dir/guard.json" ] || echo null >"$dir/guard.json"
  jq --arg action "$action" --arg reason "$reason" --argjson untouched "$untouched" --arg expect "$expect" \
     --argjson ok "$ok" --slurpfile guard "$dir/guard.json" --slurpfile rollout "$dir/rollout.json" \
     --arg recheck "$(tail -1 "$dir/recheck.txt" 2>/dev/null)" --arg guardExit "${GUARD_EXIT:-}" \
     --arg ssrc "$ssrc" --arg csrc "$csrc" --slurpfile baseline "$dir/baseline.json" \
     '. + {driver: {action: $action, actionReason: $reason, expected: $expect, stableUntouched: $untouched,
                    baseline: ($baseline[0] // null),
                    guard: ($guard[0] // null), guardExit: $guardExit, rollout: ($rollout[0] // null),
                    recheck: $recheck, refSources: {stable: $ssrc, candidate: $csrc}, passed: $ok}}' \
     "$dir/record.json" >"$dir/release-record.json" \
    || { log "  could not write the release record"; return; }
  log "  action $action, guard $(jq -c '{rows, stableRows, stableFailures, failures}' "$dir/guard.json" 2>/dev/null), stable untouched $untouched, passed $ok"
  [ "$ok" = true ] && SCENARIO_RESULT=pass
}

results=()
overall=0
for s in "${SCENARIOS[@]}"; do
  IFS='|' read -r name sref cref expect ssrc csrc <<<"$s"
  release_one "$name" "$sref" "$cref" "$expect" "$ssrc" "$csrc"
  r=$SCENARIO_RESULT
  results+=("$(jq -cn --arg n "$name" --arg r "$r" --slurpfile rec "$OUT/$name/release-record.json" \
    '{scenario: $n, result: $r, verdict: ($rec[0].verdict // null), driver: ($rec[0].driver // null)}' 2>/dev/null \
    || jq -cn --arg n "$name" '{scenario: $n, result: "fail", verdict: null}')")
  [ "$r" = pass ] || overall=1
done
printf '%s\n' "${results[@]}" | jq -s --arg mode "$MODE" --arg commit "$(git rev-parse HEAD)" --argjson overall "$overall" \
  '{mode: $mode, commit: $commit, result: (if $overall == 0 then "pass" else "fail" end), scenarios: .}' >"$OUT/summary.json" \
  || die "write summary.json"
log "== summary\n$(jq -c . "$OUT/summary.json")"
exit "$overall"
