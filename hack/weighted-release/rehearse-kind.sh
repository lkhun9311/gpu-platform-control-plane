#!/usr/bin/env bash
# Rehearses a release in weighted steps on CPU stub engines in a throwaway kind cluster, with the real operator, the real
# gateway in two replicas, the admission policy that holds the weight, and the driver running under the release identity.
#
# The design and what it guarantees: docs/superpowers/specs/2026-12-29-weighted-release-steps-design.md.
# The cluster setup and the ownership rules are hack/model-release/rehearse-kind.sh's.
#
# Five scenarios, each on a model of its own, with a client sending through the gateway the whole time:
#   good      a healthy candidate goes 10, 50, 100 and completes
#   failing   a candidate that answers its probes and fails every request is rolled back after the first step
#   resume    the driver's Pod is killed inside a step, and its replacement finishes the release
#   evidence  a gateway replica is replaced inside a cohort: the release freezes and is not rolled back
#   unproven  the old revision cannot serve when the candidate fails: the rollback waits and says why
#
#   OUT=dir         the run directory; KEEP=1 leaves the cluster up.
#   CLUSTER=name    the kind cluster to create; it must not exist yet.
#   SCENARIOS       which to run, space separated (default all five).
#   STEP_S, RATE    seconds a step is observed for (default 25) and requests a second (default 20).
#
# Exit 0 is a pass, 1 a scenario that failed or a working tree with uncommitted changes, 2 a setup failure.
# Only a cluster this run created is ever deleted.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

# The Kubernetes minor that EKS runs, so a pass here says something about it.
NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
CLUSTER=${CLUSTER:-weighted-release-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
API_NS=control-api
SERVING_NS=serving
TENANT=tenant-a
KEY=key-a
TAG=weighted-release
STUB_IMG=benchharness:$TAG
GW_PORT=31098
GW=http://127.0.0.1:$GW_PORT
WAIT_S=${WAIT_S:-240}
STEP_S=${STEP_S:-25}
RATE=${RATE:-20}
GRACE_S=20
SCENARIOS=${SCENARIOS:-good failing resume evidence unproven}
SRC=hack/weighted-release
OUT=${OUT:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/weighted-release-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
WORK=$(mktemp -d) && WORK=$(realpath "$WORK") && [ -d "$WORK" ] \
  || { echo "weighted-release: cannot make a private directory" >&2; exit 2; }
mkdir -p "$OUT"

log()  { echo -e "$*" | tee -a "$LOG"; }
run()  { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k()    { kubectl --context "$KCTX" "$@"; }
OWN_CLUSTER=0
CREATING=0
NODE_ID=
BG_PIDS=()
# The node mounts this run's own empty directory, so one docker inspect tells this run's container from a same-named one.
OWNER_DIR=$WORK/owner
mkdir -p "$OWNER_DIR"
node_id() {
  local id srcs
  read -r id srcs < <(docker inspect -f '{{.Id}}{{range .Mounts}} {{.Source}}{{end}}' "$CLUSTER-control-plane" 2>>"$LOG") || return 1
  [ -n "$id" ] && [[ " $srcs " == *" $OWNER_DIR "* ]] || return 1
  echo "$id"
}
# The run keeps its own kubeconfig, so it never writes to the caller's.
KUBECONFIG=$(mktemp "$OUT/kubeconfig.XXXXXX") || { echo "cannot make a kubeconfig in $OUT" >&2; exit 2; }
export KUBECONFIG
stop_bg() {
  local pid
  for pid in "${BG_PIDS[@]:-}"; do [ -n "$pid" ] && kill "$pid" 2>/dev/null; done
  BG_PIDS=()
}
teardown() {
  stop_bg
  rm -rf "$WORK"
  [ "${KEEP:-0}" = 1 ] || rm -f "$KUBECONFIG"
  if [ "$OWN_CLUSTER" = 1 ] || { [ "$CREATING" = 1 ] && NODE_ID=$(node_id); }; then
    if [ "${KEEP:-0}" = 1 ]; then
      echo "teardown: KEEP=1, cluster $CLUSTER left up" >>"$LOG"
    else
      # By the container's ID and not by the cluster's name, so a cluster made since under the name is left alone.
      docker rm -f -v "$NODE_ID" >>"$LOG" 2>&1 || echo "teardown: could not remove node $NODE_ID of $CLUSTER" | tee -a "$LOG" >&2
    fi
    OWN_CLUSTER=0
  elif [ "$CREATING" = 1 ]; then
    echo "teardown: kind create for $CLUSTER was interrupted; its node is this run's only if it mounts $OWNER_DIR" | tee -a "$LOG" >&2
  fi
}
die() {
  log "SETUP FAILED at: $*"
  jq -n --arg step "$*" '{result: "setup-failed", step: $step}' >"$OUT/summary.json"
  tail -20 "$LOG" >&2
  exit 2
}
trap teardown EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for setting in WAIT_S STEP_S RATE; do
  [[ ${!setting} =~ ^[1-9][0-9]*$ ]] || die "$setting must be a positive whole number, got '${!setting}'"
done
for s in $SCENARIOS; do
  case $s in good|failing|resume|evidence|unproven) ;; *) die "unknown scenario $s" ;; esac
done
[ "${KIND_EXPERIMENTAL_PROVIDER:-docker}" = docker ] || die "this script supports kind on docker only"
export PATH="$PWD/bin:$PATH"
command -v kustomize >/dev/null || make kustomize >>"$LOG" 2>&1 || die "make kustomize"
for tool in docker kind kubectl kustomize jq curl python3; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
cluster_exists() {
  local list
  list=$(kind get clusters 2>>"$LOG") || return 2
  grep -qx -- "$CLUSTER" <<<"$list"
}
cluster_exists; case $? in
  0) die "kind cluster $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create" ;;
  2) die "kind get clusters" ;;
esac
COMMIT=$(git rev-parse HEAD)
# A verdict is about a commit, so files that differ from it leave the run without one.
DIRTY=$(git status --porcelain | wc -l)
log "commit $COMMIT, dirty files: $DIRTY, scenarios: $SCENARIOS"

log "== build"
run make docker-build IMG=controller:$TAG || die "operator image"
run make docker-build-gateway GATEWAY_IMG=gateway:$TAG || die "gateway image"
run make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMG" || die "stub image"
run docker build -t platformctl:$TAG -f Dockerfile.platformctl . || die "platformctl image"

log "== cluster $CLUSTER"
cluster_exists; case $? in
  0) die "kind cluster $CLUSTER appeared during the build; this run will not touch it" ;;
  2) die "kind get clusters" ;;
esac
cat >"$WORK/kind.yaml" <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
    extraMounts:
      - {hostPath: $OWNER_DIR, containerPath: /weighted-release-owner, readOnly: true}
YAML
CREATING=1
run kind create cluster --name "$CLUSTER" --image "$NODE_IMAGE" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG" --retain \
  || die "kind create; a node without this run's mount is not touched"
NODE_ID=$(node_id) || NODE_ID=
[ -n "$NODE_ID" ] || die "find a node of $CLUSTER that mounts $OWNER_DIR; whatever holds the name is left up"
OWN_CLUSTER=1
CREATING=0
for img in controller:$TAG gateway:$TAG "$STUB_IMG" platformctl:$TAG; do
  run kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
done

log "== kueue, CRDs, operator, gateway, policy, driver"
# The operator's controllers watch Kueue kinds and do not start their caches without these CRDs.
run k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml || die "kueue"
run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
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
run k -n "$NS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"
apply_kustomization config/gateway || die "gateway"
k -n "$NS" create secret generic gateway-api-keys --from-literal=$KEY=$TENANT >>"$LOG" 2>&1 || die "api keys"
# Two replicas, so that a cohort's counts are in more than one process and one of them can be replaced.
# They stop as the replicas of config/gateway-ha do: the base is for a single replica and closes its port at the signal.
# New connections went to such a Pod for a second after that, and ten requests of one run had no answer.
# A patch names no version, so the status that the deployment controller writes meanwhile is no conflict.
run k -n "$NS" patch deploy gateway --type=json \
  -p '[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":"gateway:'"$TAG"'"},{"op":"replace","path":"/spec/replicas","value":2},
    {"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--shutdown-linger=5s"},
    {"op":"add","path":"/spec/template/spec/containers/0/lifecycle","value":{"preStop":{"sleep":{"seconds":5}}}},
    {"op":"replace","path":"/spec/template/spec/terminationGracePeriodSeconds","value":45}]' \
  || die "gateway image and replicas"
run k -n "$NS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"
# The admission policy that holds the weight and the record for the release identity.
run k apply --server-side -f config/policy/release-owned-fields.yaml || die "release policy"
# The release API itself is not deployed: the driver needs its ServiceAccount and nothing else of it.
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "release identity, tenant keys and budget"
apiVersion: v1
kind: Namespace
metadata:
  name: $API_NS
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: control-api
  namespace: $API_NS
---
apiVersion: v1
kind: Secret
metadata:
  name: release-steps-tenant-keys
  namespace: $API_NS
stringData:
  $SERVING_NS: $KEY
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: release-steps-budget
  namespace: $API_NS
data:
  state: ok
YAML
kustomize build config/release-steps | sed "s|image: platformctl:latest|image: platformctl:$TAG|" | k apply --server-side -f - >>"$LOG" 2>&1 || die "driver"
run k -n "$API_NS" rollout status deploy/release-steps --timeout=180s || die "driver rollout"

log "== tenant"
k create namespace "$SERVING_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
cat <<YAML | k apply -f - >>"$LOG" 2>&1 || die "tenant policy and the gateway's NodePort"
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
  name: gateway-weighted-release
  namespace: $NS
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: gpu-platform-control-plane
    app.kubernetes.io/component: gateway
  ports:
    - {name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}
YAML

GW_FLAGS=(-gateway-url "http://gateway.$NS.svc:8080" -gateway-namespace "$NS" -tenant-keys /var/run/release-steps/tenant-keys)
# ctl runs platformctl inside the driver's Pod, so every start, abort and status is asked as the release identity.
ctl() { k -n "$API_NS" exec deploy/release-steps -- /platformctl release-steps "$@"; }
driver_pod() { k -n "$API_NS" get pods -l app.kubernetes.io/component=release-steps --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG"; }
now() { date +%s.%N; }

# deployment applies one InferenceDeployment that its owner has handed to the release identity, and waits until it serves.
deployment() {
  local name=$1 model=$2 uri=$3 deadline
  cat <<YAML | k apply -f - >>"$LOG" 2>&1 || return 1
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: $name
  namespace: $SERVING_NS
  labels:
    platform.lkhun9311.github.io/release-owner: control-api
spec:
  model:
    name: $model
    storageUri: "$uri"
  image: $STUB_IMG
  gpuCount: 0
  replicas: 1
  port: 8090
YAML
  deadline=$(( $(date +%s) + WAIT_S ))
  until [ "$(k -n "$SERVING_NS" get inferencedeployment "$name" -o jsonpath='{.status.phase}' 2>>"$LOG")" = Ready ] \
     && [ "$(k -n "$SERVING_NS" get deploy "$name" -o jsonpath='{.status.readyReplicas}' 2>>"$LOG")" = 1 ]; do
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 2
  done
}
status() { ctl status -namespace "$SERVING_NS" -candidate "$1" 2>>"$LOG"; }
# await_record waits until the candidate's record matches a jq condition, and prints the status that did.
await_record() {
  local cand=$1 cond=$2 max=$3 deadline st
  deadline=$(( $(date +%s) + max ))
  while :; do
    st=$(status "$cand") && jq -e "$cond" <<<"$st" >/dev/null 2>&1 && { echo "$st"; return 0; }
    [ "$(date +%s)" -ge "$deadline" ] && { echo "${st:-null}"; return 1; }
    sleep 1
  done
}
# follow keeps one driver Pod's lines, from the scenario's start on.
follow() {
  local pod=$1 dir=$2
  k -n "$API_NS" logs -f "$pod" --since-time="$SINCE" >"$dir/driver-$pod.log" 2>>"$LOG" &
  BG_PIDS+=($!)
}
# watch_weight writes the candidate's weight and phase about four times a second, as the API server has them.
watch_weight() {
  local cand=$1 dir=$2
  while :; do
    k -n "$SERVING_NS" get inferencedeployment "$cand" -o json 2>/dev/null \
      | jq -c --argjson at "$(now)" '{at: $at, weight: (.metadata.annotations["platform.lkhun9311.github.io/traffic-weight"] // ""),
          phase: ((.metadata.annotations["platform.lkhun9311.github.io/release-steps"] // "{}") | fromjson | .phase // "")}' >>"$dir/timeline.jsonl"
    sleep 0.25
  done
}

scenario() {
  local name=$1 dir=$OUT/$1 model=m-$1 stable=m-$1 cand=m-$1-c curi st st2 pod pod2 gwpod gone blocked load_at at ok=0
  mkdir -p "$dir"
  log "== scenario $name"
  curi="stub://profile/$model/r2?tokens=2&ttft-ms=5&itl-ms=2&say=candidate"
  case $name in failing|unproven) curi="stub://profile/$model/r2?tokens=2&fail-status=503" ;; esac
  # The old revision is made first, and the candidate a second later, because a release goes from the older to the younger.
  deployment "$stable" "$model" "stub://profile/$model/r1?tokens=2&ttft-ms=5&itl-ms=2&say=stable" || { log "  the old revision never served"; return 1; }
  sleep 2
  deployment "$cand" "$model" "$curi" || { log "  the candidate never served"; return 1; }
  SINCE=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  pod=$(driver_pod)
  follow "$pod" "$dir"
  rm -f "$dir/stop"
  local load=
  start_load() {
    python3 -I "$SRC/loadgen.py" --url "$GW/v1/chat/completions" --key "$KEY" --model "$model" --words stable,candidate \
      --rows "$dir/rows.jsonl" --stop-file "$dir/stop" --rate "$RATE" --max-s 900 >>"$LOG" 2>&1 &
    load=$!
    BG_PIDS+=("$load")
  }
  watch_weight "$cand" "$dir" &
  BG_PIDS+=($!)
  # Before the release the candidate is an ordinary second deployment, and the client's rows from here on show what it got.
  # The unproven scenario sends nothing yet: its candidate fails at the first request, and the old revision has to be down by then.
  [ "$name" = unproven ] || { start_load; sleep 5; }
  if ! ctl start "${GW_FLAGS[@]}" -namespace "$SERVING_NS" -candidate "$cand" -stable "$stable" -release "$name" \
        -steps "10:${STEP_S}s,50:${STEP_S}s,100:${STEP_S}s" -candidate-artifact "$curi" -min-samples 20 -max-error-permille 50 \
        -grace "${GRACE_S}s" -proof-max-age 60s >"$dir/start.json" 2>"$dir/start.err"; then
    log "  the release did not start: $(tail -1 "$dir/start.err")"
  else
    case $name in
      good)
        st=$(await_record "$cand" '.record.phase == "completed"' $((STEP_S * 3 + 120))); ok=$?
        sleep 10 ;;
      failing)
        st=$(await_record "$cand" '.record.phase == "rolled-back"' $((STEP_S + 120))); ok=$?
        sleep 15 ;;
      resume)
        # Killed inside the second step, with no time to end anything: the step's record is all its replacement has.
        st=$(await_record "$cand" '.record.phase == "observing" and .record.step == 1' $((STEP_S + 90))); ok=$?
        sleep 5
        st=$(status "$cand")
        run k -n "$API_NS" delete pod "$pod" --grace-period=0 --force
        at=$(now)
        until pod2=$(driver_pod) && [ -n "$pod2" ] && [ "$pod2" != "$pod" ]; do sleep 1; done
        follow "$pod2" "$dir"
        jq -n --argjson at "$at" --arg a "$pod" --arg b "$pod2" --argjson st "${st:-null}" \
          '{at: $at, podBefore: $a, podAfter: $b, phaseAtKill: $st.record.phase, stepAtKill: $st.record.step}' >"$dir/kill.json"
        st=$(await_record "$cand" '.record.phase == "completed"' $((STEP_S * 2 + 120))); ok=$?
        sleep 10 ;;
      evidence)
        sleep 8
        st=$(status "$cand")
        gwpod=$(k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')
        run k -n "$NS" delete pod "$gwpod" --wait=false
        at=$(now)
        st2=$(await_record "$cand" '.record.phase == "frozen"' $((STEP_S + GRACE_S + 120))); ok=$?
        # Held for a while longer, so that a rollback that was coming would be seen.
        sleep 20
        k -n "$NS" get pod "$gwpod" >/dev/null 2>&1 && gone=false || gone=true
        jq -n --argjson at "$at" --arg pod "$gwpod" --argjson gone "$gone" --argjson st "${st:-null}" \
          '{at: $at, pod: $pod, podGone: $gone, phaseAtKill: $st.record.phase}' >"$dir/kill.json"
        status "$cand" | jq --argjson until "$(now)" '. + {heldUntil: $until}' >"$dir/status-frozen.json"
        ctl abort "${GW_FLAGS[@]}" -namespace "$SERVING_NS" -candidate "$cand" >"$dir/abort.json" 2>>"$LOG"
        st=$(await_record "$cand" '.record.phase == "rolled-back"' 60) || ok=1
        sleep 5 ;;
      unproven)
        # The operator is stopped first, or it would bring the old revision's replica straight back.
        run k -n "$NS" scale "$OPDEP" --replicas=0
        run k -n "$SERVING_NS" scale deploy "$stable" --replicas=0
        at=$(now)
        # The first request is sent only once the served revision check finds no replica of the old revision that stays.
        until [ "$(ctl served "${GW_FLAGS[@]}" -namespace "$SERVING_NS" -name "$stable" 2>>"$LOG" | jq -r .Answering)" = 0 ]; do
          [ "$(date +%s)" -ge $(( ${at%.*} + 15 )) ] && { log "  the old revision still answers"; ok=1; break; }
          sleep 0.5
        done
        load_at=$(now)
        start_load
        st=$(await_record "$cand" '.record.phase == "frozen" and .record.rollbackDue == true' $((STEP_S + GRACE_S + 120))) || ok=1
        blocked=$(now)
        sleep 20
        status "$cand" | jq --argjson at "$blocked" --argjson until "$(now)" '. + {at: $at, heldUntil: $until}' >"$dir/status-blocked.json"
        run k -n "$NS" scale "$OPDEP" --replicas=1
        run k -n "$SERVING_NS" scale deploy "$stable" --replicas=1
        jq -n --argjson down "$at" --argjson load "$load_at" --argjson up "$(now)" '{downAt: $down, loadAt: $load, restoredAt: $up}' >"$dir/down.json"
        st=$(await_record "$cand" '.record.phase == "rolled-back"' 180) || ok=1
        sleep 5 ;;
    esac
    [ "$ok" = 0 ] || log "  the release did not reach the expected state in time: $(jq -c '.record | {phase, step, reason}' <<<"${st:-null}" 2>/dev/null)"
  fi
  status "$cand" >"$dir/status-final.json" || echo null >"$dir/status-final.json"
  touch "$dir/stop"
  if [ -n "$load" ]; then wait "$load" 2>/dev/null; echo "$?" >"$dir/loadgen.exit"; else echo "not started" >"$dir/loadgen.exit"; fi
  stop_bg
  # Every driver process's lines about this candidate, each marked with the Pod that wrote it.
  : >"$dir/driver-events.jsonl"
  for f in "$dir"/driver-*.log; do
    [ -f "$f" ] || continue
    pod=$(basename "$f" .log); pod=${pod#driver-}
    grep '^{' "$f" | jq -c --arg p "$pod" --arg c "$cand" 'select(.candidate == $c) | . + {process: $p}' >>"$dir/driver-events.jsonl" 2>>"$LOG"
  done
  k -n "$SERVING_NS" get inferencedeployment "$stable" "$cand" -o json >"$dir/objects.json" 2>>"$LOG"
  k -n "$NS" logs -l app.kubernetes.io/component=gateway --since-time="$SINCE" --prefix --tail=-1 >"$dir/gateway.log" 2>>"$LOG" || true
  python3 -I "$SRC/check.py" "$name" "$dir" >"$dir/checks.json" 2>>"$LOG"
  log "  $(jq -c '{result, failed: [.checks[] | select(.ok | not) | .check]}' "$dir/checks.json")"
  # The model's deployments go, so the next scenario's gateway and driver have one release to look at.
  run k -n "$SERVING_NS" delete inferencedeployment "$stable" "$cand" --wait=true --timeout=120s
  [ "$(jq -r .result "$dir/checks.json")" = pass ]
}

# What an edit as somebody else does to the weight, asked once of the admission policy the cluster runs.
log "== the weight is held at admission"
deployment m-held m-held "stub://profile/m-held/r1?tokens=2&say=stable" || die "a deployment for the admission check"
k -n "$SERVING_NS" annotate inferencedeployment m-held platform.lkhun9311.github.io/traffic-weight=100/x/r1.1 >"$OUT/admission.txt" 2>&1 \
  && ADMISSION=admitted || ADMISSION=refused
grep -q "release identity only" "$OUT/admission.txt" || ADMISSION="$ADMISSION-without-the-policy's-words"
log "  a cluster administrator's edit of the weight was $ADMISSION"
run k -n "$SERVING_NS" delete inferencedeployment m-held --wait=true --timeout=120s

overall=0
results=()
for s in $SCENARIOS; do
  scenario "$s" && r=pass || { r=fail; overall=1; }
  results+=("$(jq -c --arg n "$s" --arg r "$r" '{scenario: $n, result: $r, figures}' "$OUT/$s/checks.json" 2>/dev/null \
    || jq -cn --arg n "$s" '{scenario: $n, result: "fail", figures: {}}')")
done
[ "$ADMISSION" = refused ] || overall=1
k -n "$API_NS" logs deploy/release-steps --tail=-1 >"$OUT/driver-last.log" 2>>"$LOG" || true
k get pods -A -o wide >"$OUT/pods.txt" 2>>"$LOG" || true
# A run from a tree with uncommitted changes has no commit its result is about, so it is not a pass whatever the scenarios say.
if [ "$overall" != 0 ]; then RESULT=fail; elif [ "$DIRTY" != 0 ]; then RESULT=no-verdict-dirty-tree; overall=1; else RESULT=pass; fi
printf '%s\n' "${results[@]}" | jq -s --arg commit "$COMMIT" --argjson dirty "$DIRTY" --arg result "$RESULT" --arg admission "$ADMISSION" \
  --argjson step "$STEP_S" --argjson rate "$RATE" \
  '{commit: $commit, dirtyFiles: $dirty, result: $result, stepSeconds: $step, requestsPerSecond: $rate, adminWeightEdit: $admission, scenarios: .}' \
  >"$OUT/summary.json" || die "write summary.json"
log "== summary\n$(jq -c '{commit, dirtyFiles, result, scenarios: [.scenarios[] | {scenario, result}]}' "$OUT/summary.json")"
exit "$overall"
