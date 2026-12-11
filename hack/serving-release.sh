#!/usr/bin/env bash
# Deploys InferenceDeployment candidates on the CPU benchharness stub in kind, smokes each through the gateway,
# and restores the last known good CR spec when one fails.
#
# What it proves and what it does not is hack/serving-release.md.
# The cluster setup follows hack/gateway-replica-limit.sh: Kueue CRDs, the operator, the gateway, one tenant.
#
#   MODE=self-test (default)  runs the three fixed candidates; green only if the healthy one passes and both bad
#                             ones fail and are restored.
#   MODE=gate CANDIDATE=file  runs one candidate; red when it fails, even if the restore succeeds.
#   CORRUPT_LKG=1             corrupts the saved spec after it is saved, so the self-test must turn red.
#   OUT=dir                   where logs, CRs and raw smoke output go; KEEP=1 leaves the cluster up.
#   CLUSTER=name              the kind cluster to create; it must not exist yet, and the default is new per run.
#
# The verdict is hack/serving-release/check_summary.py's, read from the evidence in summary.json.
# Exit 0 is a pass, 1 a verdict that failed, 2 a setup failure.
# Only a cluster this run created is ever deleted.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

MODE=${MODE:-self-test}
# A per-run name, so a run never lands on, or tears down, a cluster someone else made under a shared name.
CLUSTER=${CLUSTER:-serving-release-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
SERVING_NS=serving
NAME=stub
TAG=serving-release
STUB_IMG=benchharness:$TAG
# Apart from gateway-replica-limit.sh's 31080 and kind-config-gateway-path.yaml's 3008x, so the runs can coexist.
GW_PORT=31090
URL="http://127.0.0.1:$GW_PORT/v1/chat/completions"
TTFT_BOUND_MS=${TTFT_BOUND_MS:-1000}
# The controller sets ProgressDeadlineSeconds to 600, so a wait that long would let Kubernetes, not this job,
# decide; three minutes is ample for a stub image that is already loaded on the node.
WAIT_S=${WAIT_S:-180}
# One smoke's whole budget: the 30s route settle plus three requests at the TTFT bound plus 15s each, rounded up.
SMOKE_BUDGET_S=${SMOKE_BUDGET_S:-90}
SRC=hack/serving-release
OUT=${OUT:-${RUNNER_TEMP:-/tmp}/serving-release-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
# Everything private to the run, the ownership mark included, lives here, so a run without it must not go on.
# It is made absolute, because kind records the mount by its absolute path and a relative TMPDIR would hide it.
WORK=$(mktemp -d) && WORK=$(realpath "$WORK") && [ -d "$WORK" ] \
  || { echo "serving-release: cannot make a private directory" >&2; exit 2; }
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
# A setup failure exits 2, apart from a verdict's 1, so a must-fail check cannot mistake a broken cluster for a
# caught regression.
die() {
  log "SETUP FAILED at: $*"
  jq -n --arg mode "$MODE" --arg step "$*" '{mode: $mode, verdict: "setup-failed", step: $step}' >"$OUT/summary.json"
  tail -20 "$LOG" >&2
  exit 2
}
trap teardown EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# A setting the script cannot honour is refused before anything is built, rather than failing halfway.
for setting in WAIT_S TTFT_BOUND_MS SMOKE_BUDGET_S; do
  [[ ${!setting} =~ ^[1-9][0-9]*$ ]] || die "$setting must be a positive whole number, got '${!setting}'"
done
# Ownership is checked with docker inspect and docker rm, so kind must put its nodes on docker too.
[ "${KIND_EXPERIMENTAL_PROVIDER:-docker}" = docker ] || die "KIND_EXPERIMENTAL_PROVIDER=$KIND_EXPERIMENTAL_PROVIDER; this script supports docker only"

case "$MODE" in
  self-test) CANDIDATES=(healthy ttft-regression never-ready) ;;
  gate)
    [ -n "${CANDIDATE:-}" ] && [ -f "$CANDIDATE" ] || die "MODE=gate needs CANDIDATE set to a spec file, got '${CANDIDATE:-}'"
    # The run writes under OUT, so a candidate there could be overwritten mid-run; every step reads a private copy.
    # This refusal writes nothing, because die's summary.json could be the very file it refuses.
    case "$(realpath "$CANDIDATE")" in "$(realpath "$OUT")"/*) echo "serving-release: CANDIDATE must not be inside OUT ($OUT)" >&2; exit 2 ;; esac
    cp "$CANDIDATE" "$WORK/candidate.yaml" || die "copy $CANDIDATE"
    CANDIDATE=$WORK/candidate.yaml
    CANDIDATES=(gate) ;;
  *) die "MODE=$MODE is neither self-test nor gate" ;;
esac
# A corrupted spec is only meaningful as a self-test of the restore; in a gate it would just fake a failure.
[ "${CORRUPT_LKG:-0}" = 1 ] && [ "$MODE" != self-test ] && die "CORRUPT_LKG=1 is only for MODE=self-test"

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
log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), mode $MODE, corrupt_lkg ${CORRUPT_LKG:-0}"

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
    extraMounts:
      - {hostPath: $OWNER_DIR, containerPath: /serving-release-owner, readOnly: true}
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
# Kueue's Deployment is Available before its webhook Service answers, and that webhook mutates every Deployment,
# so the first operator apply was refused with "connection refused" in one local run out of two.
# Applies are retried for a minute rather than waited on a guessed signal; a real error still fails after that.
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
k -n "$NS" create secret generic gateway-api-keys --from-literal=key-a=tenant-a >>"$LOG" 2>&1 || die "api keys"
run k -n "$NS" set image deploy/gateway "gateway=gateway:$TAG" || die "gateway image set"
run k -n "$NS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"

log "== tenant"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# The rate limit is generous on purpose: a smoke refused with 429 would be a failure of this job, not of a release.
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "tenant policy and gateway Service"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: tenant-a-quota
spec:
  tenant: tenant-a
  targetNamespace: $SERVING_NS
  gpuClass: l40s
  limits:
    gpuCount: 4
  rateLimit:
    requestsPerMinute: 600
    burst: 50
---
apiVersion: v1
kind: Service
metadata:
  name: gateway-serving-release
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}
EOF

# spec_doc reduces an InferenceDeployment to what a release is: its identity and its spec, never its status or
# server-set metadata, so replacing with it is exactly "serve this spec".
spec_doc() {
  jq '{apiVersion, kind,
       metadata: {name: .metadata.name, namespace: .metadata.namespace,
                  labels: (.metadata.labels // {}),
                  annotations: ((.metadata.annotations // {}) | del(."kubectl.kubernetes.io/last-applied-configuration"))},
       spec}'
}

# release_apply puts a spec file in place by replacing the whole object, which is what a restore has to mean:
# a merge would keep any field the candidate added and the saved spec lacks.
# It prints the generation the replace produced, which the wait must see observed.
# A refused replace is retried, because a transient API error is not a verdict on the spec.
# Its caller records a final refusal as apply-failed, never as fail, so a must-fail check cannot credit it.
# Its callers capture stdout as the generation, so every message here goes to stderr, and only a number is printed.
release_apply() {
  local file=$1 doc i gen
  doc=$(k create --dry-run=client -o json -f "$file" 2>>"$LOG") || { log "  $file does not parse as a Kubernetes object" >&2; return 1; }
  if [ "$(jq -r '.kind + "/" + .metadata.namespace + "/" + .metadata.name' <<<"$doc")" != "InferenceDeployment/$SERVING_NS/$NAME" ]; then
    log "  $file is not InferenceDeployment $SERVING_NS/$NAME" >&2
    return 1
  fi
  for i in 1 2 3; do
    if gen=$(spec_doc <<<"$doc" | k replace -o jsonpath='{.metadata.generation}' -f - 2>>"$LOG") && [[ $gen =~ ^[0-9]+$ ]]; then
      echo "$gen"
      return 0
    fi
    log "  replace with $file refused (attempt $i)" >&2
    sleep 5
  done
  return 1
}

# await_release waits until the controller has observed this generation, rendered the spec's model into the
# Deployment, and every replica of that rendering is Ready.
# Degraded alone is not read as the answer: it arrives only at the 600 s ProgressDeadline, after this wait ends.
# wait.json records the facts of the last poll, so the checker can tell a release that never converged from one
# this job could not read: result is ready, timeout, or read-error when the last poll could not read the objects.
await_release() {
  local gen=$1 file=$2 out=$3 model uri deadline infd dep facts pods seen=false
  model=$(k create --dry-run=client -o json -f "$file" | jq -r '.spec.model.name')
  uri=$(k create --dry-run=client -o json -f "$file" | jq -r '.spec.model.storageUri')
  deadline=$(( $(date +%s) + WAIT_S ))
  while :; do
    infd=$(k -n "$SERVING_NS" get inferencedeployment "$NAME" -o json 2>>"$LOG") || infd=
    dep=$(k -n "$SERVING_NS" get deploy "$NAME" -o json 2>>"$LOG") || dep=
    facts=$(jq -cn --argjson i "${infd:-null}" --argjson d "${dep:-null}" --argjson gen "$gen" --arg m "$model" --arg u "$uri" '
      {wantGeneration: $gen,
       readError: ($i == null or $d == null),
       observedGeneration: ($i.status.observedGeneration // 0),
       phase: $i.status.phase,
       renderedNew: ($d.spec.template.spec.containers[0].args == ["--model", $m, "--model-path", $u]),
       replicasConverged: ($d != null
         and ($d.status.observedGeneration // 0) == $d.metadata.generation
         and ($d.spec.replicas // 0) > 0
         and ($d.status.replicas // 0) == $d.spec.replicas
         and ($d.status.updatedReplicas // 0) == $d.spec.replicas
         and ($d.status.readyReplicas // 0) == $d.spec.replicas),
       infdStatus: $i.status, deploymentStatus: $d.status, renderedArgs: $d.spec.template.spec.containers[0].args}
      | .ready = ((.readError | not) and .observedGeneration >= $gen and .phase == "Ready"
                  and (($i.status.readyReplicas // 0) > 0) and .renderedNew and .replicasConverged)' 2>>"$LOG") \
      || facts='{"readError": true, "ready": false}'
    # A never-Ready release must have started a Pod of the new rendering that ran without becoming Ready; an image
    # that never pulled would also leave the replicas unconverged, without testing anything.
    # It is remembered across polls, because the probes restart that container and a last sample can miss it.
    # A restart counts too: an image that never pulled never ran, so it never restarts.
    if [ "$seen" != true ] && [ -n "$dep" ]; then
      pods=$(k -n "$SERVING_NS" get pods -o json \
        -l "$(jq -r '.spec.selector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<<"$dep" 2>>"$LOG")" \
        2>>"$LOG") || pods=
      # The Pod must carry this spec's own arguments, not whatever the Deployment rendered at that poll.
      seen=$(jq -r --argjson p "${pods:-null}" '[$p.items[]?
        | select(.spec.containers[0].args == ["--model", $m, "--model-path", $u])
        | (.status.containerStatuses[0] // {}) as $c
        | select($c.ready == false and ($c.state.running != null or ($c.restartCount // 0) > 0))]
        | length > 0' --arg m "$model" --arg u "$uri" -n 2>>"$LOG") || seen=false
    fi
    # The Deployment's replica counts leave out a terminating Pod, and a replaced Pod drains for 30s before it exits.
    # Until it is gone it still answers on the gateway's open connections with the old model, so it must be gone first.
    if [ "$(jq -r .ready <<<"$facts")" = true ]; then
      pods=$(k -n "$SERVING_NS" get pods -o json \
        -l "$(jq -r '.spec.selector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<<"$dep" 2>>"$LOG")" \
        2>>"$LOG") || pods=
      facts=$(jq -c --argjson p "${pods:-null}" --arg m "$model" --arg u "$uri" '
        .otherPods = (if $p == null then null else [$p.items[]
          | select(.metadata.deletionTimestamp != null or .spec.containers[0].args != ["--model", $m, "--model-path", $u])
          | .metadata.name] end)
        | .ready = (.otherPods == [])' <<<"$facts" 2>>"$LOG") || facts='{"readError": true, "ready": false}'
    fi
    if [ "$(jq -r .ready <<<"$facts")" = true ]; then
      jq '. + {result: "ready"}' <<<"$facts" >"$out"
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      [ "$seen" = true ] || seen=false
      # What the pods looked like at the end, so a false here can be read back from the log.
      jq -c '[.items[]? | {name: .metadata.name, args: .spec.containers[0].args[1],
        state: (.status.containerStatuses[0].state // {} | keys), restarts: .status.containerStatuses[0].restartCount,
        ready: .status.containerStatuses[0].ready}]' <<<"${pods:-null}" >>"$LOG" 2>&1
      jq --argjson waited "$WAIT_S" --argjson seen "$seen" '. + {newPodStartedUnready: $seen, result: (if .readError then "read-error" else "timeout" end),
        waitedSeconds: $waited}' <<<"$facts" >"$out"
      return 1
    fi
    sleep 3
  done
}

# json_or_null prints the file compacted when it holds exactly one JSON object, else null, so a crashed or
# missing step leaves null and never a verdict.
json_or_null() {
  local v
  v=$(jq -cs 'if length == 1 and (.[0] | type) == "object" then .[0] else null end' "$1" 2>/dev/null)
  echo "${v:-null}"
}

# verify is the one check a release gets, used alike for v1, a candidate and a restore: Ready at its own
# generation, then the gateway smoke against its own model name.
# The smoke runs even after a failed wait, because what the old Pod answered is the evidence of why it failed.
# It writes evidence.json, what was observed rather than a verdict, and the checker decides what that shows.
# timeout is a backstop only; smoke.py ends itself inside SMOKE_BUDGET_S, so the restore after it is always reached.
verify() {
  local gen=$1 file=$2 dir=$3 model ready=pass smoke=pass smoke_exit
  model=$(k create --dry-run=client -o json -f "$file" | jq -r '.spec.model.name')
  await_release "$gen" "$file" "$dir/wait.json" || ready=fail
  timeout --kill-after=5 $((SMOKE_BUDGET_S + 15)) python3 -I "$SRC/smoke.py" --url "$URL" --key key-a \
    --model "$model" --ttft-bound-ms "$TTFT_BOUND_MS" --requests 3 --budget-s "$SMOKE_BUDGET_S" \
    --raw "$dir/smoke-raw.txt" >"$dir/smoke.json" 2>>"$LOG"
  smoke_exit=$?
  [ "$smoke_exit" = 0 ] || smoke=fail
  jq -n --argjson gen "$gen" --arg model "$model" --argjson exit "$smoke_exit" \
    --argjson wait "$(json_or_null "$dir/wait.json")" --argjson smoke "$(json_or_null "$dir/smoke.json")" \
    '{applied: true, generation: $gen, model: $model, wait: $wait, smoke: $smoke, smokeExit: $exit}' >"$dir/evidence.json"
  log "  ready $ready, smoke $smoke (exit $smoke_exit): $(jq -c '[.requests[] | {status, ttft_ms, causes}]' "$dir/smoke.json" 2>/dev/null)"
  [ "$ready" = pass ] && [ "$smoke" = pass ]
}

snapshot() { k -n "$SERVING_NS" get inferencedeployment "$NAME" -o yaml >"$1" 2>>"$LOG"; }

log "== v1"
mkdir -p "$OUT/v1"
cp "$SRC/v1.yaml" "$OUT/v1/spec.yaml"
run k apply -f "$SRC/v1.yaml" || die "create v1"
gen=$(k -n "$SERVING_NS" get inferencedeployment "$NAME" -o jsonpath='{.metadata.generation}')
# A running v1 is not by that fact a good one, so it is saved only once its own smoke has passed.
verify "$gen" "$SRC/v1.yaml" "$OUT/v1" || die "v1 did not pass its own smoke, so there is no last known good spec"
snapshot "$OUT/v1/cr.yaml"
LKG=$OUT/last-known-good.json
k -n "$SERVING_NS" get inferencedeployment "$NAME" -o json | spec_doc >"$LKG" || die "save last known good"
log "saved last known good: $(jq -c .spec "$LKG")"
if [ "${CORRUPT_LKG:-0}" = 1 ]; then
  # Valid YAML with a slow profile, so the replace itself succeeds and only the restore's smoke can catch it.
  { jq '.spec.model.storageUri = "stub://profile?tokens=4&ttft-ms=2500&itl-ms=2"' "$LKG" >"$WORK/lkg" && mv "$WORK/lkg" "$LKG" \
    && jq -e '.spec.model.storageUri | test("ttft-ms=2500")' "$LKG" >/dev/null; } || die "corrupt the saved spec"
  log "CORRUPT_LKG=1: the saved spec now has $(jq -r .spec.model.storageUri "$LKG"); the self-test must turn red"
fi

# restore re-applies the saved spec and holds it to the same verification v1 passed.
restore() {
  local dir=$1 gen
  mkdir -p "$dir"
  gen=$(release_apply "$LKG") || { log "  restore: replace failed"; echo '{"applied": false}' >"$dir/evidence.json"; return 1; }
  verify "$gen" "$LKG" "$dir"
}

results=()
for entry in "${CANDIDATES[@]}"; do
  name=$entry
  file=$SRC/candidates/$name.yaml
  [ "$MODE" = gate ] && file=$CANDIDATE
  dir=$OUT/$name
  # A reused OUT must not lend this candidate an earlier run's evidence; the rest of the directory, which may hold
  # the candidate file itself, is kept.
  rm -rf "$dir/candidate" "$dir/restore"
  mkdir -p "$dir/candidate"
  log "== candidate $name"
  snapshot "$dir/before.yaml"
  cp "$file" "$dir/candidate.yaml"
  # A candidate the API never accepted was not tested, and its evidence says so, so it cannot stand in for a fail.
  cand=fail
  if gen=$(release_apply "$file"); then
    verify "$gen" "$file" "$dir/candidate" && cand=pass
  else
    log "  candidate did not apply"
    echo '{"applied": false}' >"$dir/candidate/evidence.json"
  fi
  snapshot "$dir/candidate-cr.yaml"
  # The self-test starts every candidate from v1, so a healthy one is reset to the saved spec too; in a gate a
  # passing candidate is the new release and stays.
  if [ "$cand" != pass ] || [ "$MODE" = self-test ]; then
    log "  restoring last known good"
    restore "$dir/restore"
  fi
  snapshot "$dir/after.yaml"
  results+=("$(jq -n --arg n "$name" --argjson run "$(json_or_null "$dir/candidate/evidence.json")" \
    --argjson rest "$(json_or_null "$dir/restore/evidence.json")" '{candidate: $n, run: $run, restore: $rest}')")
done

# The rows carry evidence only; which candidates must appear and why each must fail is the checker's table.
printf '%s\n' "${results[@]}" | jq -s --arg mode "$MODE" --argjson corrupt "$([ "${CORRUPT_LKG:-0}" = 1 ] && echo true || echo false)" \
  --argjson bound "$TTFT_BOUND_MS" --argjson v1 "$(json_or_null "$OUT/v1/evidence.json")" \
  '{mode: $mode, corruptLastKnownGood: $corrupt, ttftBoundMs: $bound, v1: $v1, candidates: .}' \
  >"$OUT/evidence-summary.json" || die "write the summary"
# A gate is judged against the model its candidate file names, read here rather than from the evidence.
checker_args=(--expect "$MODE")
if [ "$MODE" = gate ]; then
  cand_doc=$(k create --dry-run=client -o json -f "$CANDIDATE" 2>>"$LOG")
  checker_args+=(--candidate-model "$(jq -r '.spec.model.name // empty' <<<"$cand_doc" 2>>"$LOG")"
                 --candidate-uri "$(jq -r '.spec.model.storageUri // empty' <<<"$cand_doc" 2>>"$LOG")")
fi
judgement=$(python3 -I "$SRC/check_summary.py" "${checker_args[@]}" "$OUT/evidence-summary.json" 2>>"$LOG")
status=$?
jq --argjson j "$(jq -c 'select(type == "object")' <<<"$judgement" 2>/dev/null || echo null)" \
  '. + {verdict: ($j.verdict // "checker-failed"), judgement: $j}' "$OUT/evidence-summary.json" >"$OUT/summary.json" \
  || die "write summary.json"
rm -f "$OUT/evidence-summary.json"
log "== summary\n$(jq -c '{verdict, judgement}' "$OUT/summary.json")"
case $status in
  0)
    # A corrupted saved spec that passed means the corruption never reached a restore, which is not a pass.
    if [ "${CORRUPT_LKG:-0}" = 1 ]; then
      log "CORRUPT_LKG=1: the self-test passed, so the corrupted restore was not caught"
      exit 3
    fi
    exit 0 ;;
  1) ;;
  *) log "SETUP FAILED at: check_summary.py exited $status"; exit 2 ;;
esac
# With CORRUPT_LKG=1 the self-test must fail, and exit 1 must mean it failed for the restore's sake, so the
# corrupted-LKG table is checked too; a red run for any other reason exits 3.
if [ "${CORRUPT_LKG:-0}" = 1 ] && ! python3 -I "$SRC/check_summary.py" --expect corrupted-lkg "$OUT/summary.json" >>"$LOG" 2>&1; then
  log "CORRUPT_LKG=1: the self-test failed, but not as a corrupted restore must; see the corrupted-lkg judgement above"
  exit 3
fi
exit 1
