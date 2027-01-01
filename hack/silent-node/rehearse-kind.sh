#!/usr/bin/env bash
# Rehearses how long an engine stays on a GPU node that stopped answering, on a kind cluster of its own, with no cloud and no GPU.
#
#   bash hack/silent-node/rehearse-kind.sh
#
# It freezes workers with docker pause, for lengths below and above engine.silentNodeSeconds, and score.py judges what was recorded.
# score.py registers the cases; docs/superpowers/specs/2026-12-28-silent-node-design.md says what they ask.
# The engines are a stub under the pinned Triton digest, rendered by the real operator, on fake nvidia.com/gpu capacity.
# A frozen node is not a lost one: its kernel still accepts connections, so a client waits for its timeout where a dead node may refuse sooner.
# Clients use the deployment's Service directly, so what the gateway adds by asking another engine is not measured.
#
#   OUT=dir        where the evidence goes; it must not exist yet
#   CASES="a b"    runs only these cases; the verdict is then NO RESULT, because the others are missing
#   KEEP=1         leaves the cluster up, with every node thawed
#   CLUSTER=name   the kind cluster to create; only a cluster this run created is frozen or deleted
#   MIN_AVAIL_GIB  refuses to start with less memory available (default 12)
#
# Exit 0 PASS, 1 FAIL, 2 NO RESULT or a setup that failed.
set -uo pipefail
CLUSTER=${CLUSTER:-silent-node-$(date -u +%H%M%S)-$$}
if [ "$CLUSTER" = platform ]; then
  echo "this rehearsal freezes its nodes, so it never uses the cluster named platform" >&2
  exit 2
fi
cd "$(dirname "$0")/../.." || exit 2
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2

KCTX=kind-$CLUSTER
CP=$CLUSTER-control-plane
KIND_NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
STUB_BASE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
SYS=gpu-platform-control-plane-system
OP=deploy/gpu-platform-control-plane-controller-manager
NS=serve
TAG=silent-node
PORT=8080
# score.py's START_S, STEADY_S and AFTER_S, with a second of margin on the two it holds the runner to.
START_S=20
STEADY_S=21
AFTER_S=81
WAIT_S=240
OUT=${OUT:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/silent-node-$(date -u +%Y%m%dT%H%M%SZ)}
[ ! -e "$OUT" ] || { echo "$OUT exists" >&2; exit 2; }
mkdir -p "$OUT" || exit 2
LOG=$OUT/log.txt
# The cluster's credentials stay out of the evidence.
SECRET=$(mktemp -d) || exit 2
export KUBECONFIG=$SECRET/kubeconfig
OWN_CLUSTER=0
FROZEN=()
PIDS=()

log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" --request-timeout=30s "$@"; }
# Watches and the load outlive any request timeout.
# shellcheck disable=SC2329 # run calls it
klong() { kubectl --context "$KCTX" "$@"; }
now() { date +%s.%N; }
thaw() {
  local n rc=0
  for n in "${FROZEN[@]}"; do
    [ "$(docker inspect -f '{{.State.Paused}}' "$n" 2>>"$LOG")" != true ] || run docker unpause "$n" || rc=1
  done
  FROZEN=()
  return "$rc"
}
stop_background() {
  local p
  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done
  PIDS=()
}
# shellcheck disable=SC2317,SC2329 # invoked by the EXIT trap
teardown() {
  stop_background
  if [ "$OWN_CLUSTER" = 1 ]; then
    thaw || log "teardown: a node could not be thawed"
    if [ "${KEEP:-0}" = 1 ]; then
      log "KEEP=1: $CLUSTER stays, with its kubeconfig at $KUBECONFIG"
      return
    fi
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
  rm -rf "$SECRET"
}
die() {
  log "SETUP FAILED at: $*"
  if [ "$OWN_CLUSTER" = 1 ]; then
    { k get nodes -o wide; k get pods -A -o wide; k -n "$NS" get inferencedeployment -o yaml; k -n "$SYS" logs "$OP" --tail=80; } >"$OUT/failure.txt" 2>&1
  fi
  exit 2
}
trap teardown EXIT
trap 'exit 2' INT TERM
wait_for() {
  local what=$1 deadline=$((SECONDS + WAIT_S))
  shift
  while ((SECONDS < deadline)); do
    "$@" && return 0
    sleep 1
  done
  log "  timed out waiting for $what"
  return 1
}

for tool in docker kind kubectl jq python3; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
avail_kib=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
((avail_kib >= ${MIN_AVAIL_GIB:-12} * 1024 * 1024)) || die "MemAvailable is $((avail_kib / 1024)) MiB, under ${MIN_AVAIL_GIB:-12} GiB"
REGISTERED=$(python3 -B hack/silent-node/score.py --cases) || die "read the cases"
for c in ${CASES:-}; do
  grep -q "^$c " <<<"$REGISTERED" || die "no case is called $c"
done
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_files=$(git status --porcelain -- api internal cmd config hack/silent-node | wc -l)"
  echo "node_image=$KIND_NODE_IMAGE"
} >"$OUT/provenance.txt"
log "cluster $CLUSTER, evidence in $OUT"

log "== images"
run make docker-build IMG=controller:$TAG || die "operator image"
mkdir "$SECRET/stub" || die "stub"
cp hack/silent-node/stub.py "$SECRET/stub/main.py" || die "stub"
printf 'FROM %s\nENV STUB_START_S=%s\nCOPY main.py /opt/tritonserver/python/openai/openai_frontend/main.py\n' "$STUB_BASE" "$START_S" >"$SECRET/stub/Dockerfile"
run docker build -t "tritonstub:$TAG" "$SECRET/stub" || die "stub image"

log "== cluster"
run ko_create "$CLUSTER" "$KO_MARK" --image "$KIND_NODE_IMAGE" --config hack/silent-node/kind-config.yaml --kubeconfig "$KUBECONFIG" --wait 180s || die "kind create"
OWN_CLUSTER=1
mapfile -t WORKERS < <(k get nodes -l '!node-role.kubernetes.io/control-plane' -o json | jq -r '.items[].metadata.name' | sort)
[ "${#WORKERS[@]}" = 4 ] || die "four workers"
# Other sessions share this machine, so each node is capped rather than left to grow.
run docker update --memory 3g --memory-swap 3g "$CP" || die "cap the control plane's memory"
run docker update --memory 1536m --memory-swap 1536m "${WORKERS[@]}" || die "cap the workers' memory"
run kind load docker-image "controller:$TAG" "tritonstub:$TAG" --name "$CLUSTER" || die "load the images"
# The CRD pins the image by digest, so the stub answers under that name and nothing is pulled.
for n in "${WORKERS[@]}" "$CP"; do
  run docker exec "$n" ctr -n k8s.io images tag --force "docker.io/library/tritonstub:$TAG" "$TRITON_IMAGE" || die "name the stub after the pinned image on $n"
done

log "== CRDs and operator"
for d in crd operator; do kubectl kustomize "config/$d" >"$OUT/$d.yaml" || die "render $d"; done
run k apply --server-side -f config/kueue-crds -f "$OUT/crd.yaml" || die "CRDs"
run klong wait --for=condition=Established crd --all --timeout=60s || die "CRDs Established"
k create namespace "$SYS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "namespace $SYS"
run k apply --server-side -f "$OUT/operator.yaml" || die "operator"
run k -n "$SYS" set image "$OP" "*=controller:$TAG" || die "operator image set"
# On the control plane, which never freezes: an operator frozen with its engines could report nothing.
run k -n "$SYS" patch "$OP" --type=merge -p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"$CP\"},\"tolerations\":[{\"key\":\"node-role.kubernetes.io/control-plane\",\"operator\":\"Exists\"}]}}}}" || die "keep the operator on the control plane"
run klong -n "$SYS" rollout status "$OP" --timeout=240s || die "operator rollout"
run k create namespace "$NS" || die "namespace $NS"

log "== fake GPUs and the load client"
for n in "${WORKERS[@]}"; do
  run k label node "$n" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite || die "label $n"
  run k patch node "$n" --subresource=status --type=json \
    -p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"},{"op":"add","path":"/status/allocatable/nvidia.com~1gpu","value":"1"}]' || die "give $n a fake GPU"
done
run k create namespace silent-load || die "namespace silent-load"
# A Pod made before its namespace has the default ServiceAccount is refused.
wait_for "the default ServiceAccount" k -n silent-load get serviceaccount default -o name >>"$LOG" 2>&1 || die "the default ServiceAccount"
k -n silent-load create configmap load --from-file=hack/silent-node/load.py --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "load script"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "load client"
apiVersion: v1
kind: Pod
metadata: {name: load, namespace: silent-load}
spec:
  nodeName: $CP
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  tolerations: [{operator: Exists}]
  containers:
    - name: load
      image: docker.io/library/tritonstub:$TAG
      imagePullPolicy: Never
      command: [sleep, infinity]
      volumeMounts: [{name: load, mountPath: /load}]
  volumes: [{name: load, configMap: {name: load}}]
EOF
run klong -n silent-load wait --for=condition=Ready pod/load --timeout=120s || die "load client Ready"

# settled: every node is Ready, no node is marked for eviction, every worker has its GPU, and no engine is left.
# shellcheck disable=SC2329 # wait_for calls it
settled() {
  k get nodes -o json 2>>"$LOG" | jq -e '
    all(.items[]; any(.status.conditions[]?; .type == "Ready" and .status == "True")
      and all(.spec.taints[]?; .effect != "NoExecute"))
    and ([.items[] | select(.status.allocatable["nvidia.com/gpu"] == "1")] | length) == 4' >/dev/null &&
    [ "$(k -n "$NS" get pods -o json 2>>"$LOG" | jq '.items | length')" = 0 ]
}
# ready NAME: the controller has seen the current generation and every replica runs it.
# shellcheck disable=SC2329 # wait_for calls it
ready() {
  k -n "$NS" get inferencedeployment "$1" -o json 2>>"$LOG" |
    jq -e '.status.phase == "Ready" and .status.observedGeneration == .metadata.generation' >/dev/null
}
engine() {
  local name=$1 replicas=$2 limit=$3 wait=""
  [ "$limit" = 0 ] || wait="silentNodeSeconds: $limit"
  k apply -f - >>"$LOG" 2>&1 <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $name, namespace: $NS}
spec:
  model: {name: qwen, storageUri: "hf://Qwen/Qwen2.5-3B-Instruct"}
  image: $TRITON_IMAGE
  gpuCount: 1
  replicas: $replicas
  port: $PORT
  engine:
    triton: {profile: 26.10-vllm-a10g, modelRevision: aa8e72537993ba99e69dfaafa59ed015b17504d1, defaultMaxTokens: 1024}
    $wait
EOF
}
# watch KIND FILE get-args...: records a watch until it is stopped.
watch() {
  local kind=$1 file=$2
  shift 2
  # Called without a function around it, so $! is kubectl's own ID: stopping it ends the stream and watch.py writes its last line.
  kubectl --context "$KCTX" get "$@" -w --output-watch-events -o json > >(exec python3 -B hack/silent-node/watch.py "$kind" >"$file") 2>>"$LOG" &
  PIDS+=($!)
}
# shellcheck disable=SC2329 # wait_for calls it
ended() { [[ "$(tail -n 1 "$1" 2>/dev/null)" == *"$2"* ]]; }
# lines FILE N: a watch has written its first line and at least N objects.
# shellcheck disable=SC2329 # wait_for calls it
lines() { [ "$(wc -l <"$1" 2>/dev/null || echo 0)" -gt "$2" ]; }
all_paused() {
  local want=$1 n
  shift
  for n in "$@"; do
    [ "$(docker inspect -f '{{.State.Paused}}' "$n" 2>>"$LOG")" = "$want" ] || return 1
  done
}
until_time() { python3 -c 'import sys, time; time.sleep(max(0.0, float(sys.argv[1]) + float(sys.argv[2]) - time.time()))' "$1" "$2"; }

# one_case leaves whatever evidence there is; score.py decides whether it is enough.
one_case() {
  local name=$1 replicas=$2 limit=$3 freeze=$4 frozen=$5 d=$OUT/$1 engines ip load_pid direct
  local steady_begin freeze_begin freeze_end return_begin return_end window_end paused=false resumed=false
  mkdir "$d" || return 1
  wait_for "a settled cluster" settled || return 1
  engine "$name" "$replicas" "$limit" || return 1
  wait_for "$name to serve" ready "$name" || return 1
  engines=$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$name" -o json 2>>"$LOG" |
    jq -c '[.items[] | {name: .metadata.name, uid: .metadata.uid, node: .spec.nodeName, ip: .status.podIP}] | sort_by(.name)') || return 1
  mapfile -t FROZEN < <(jq -r --argjson n "$frozen" '.[:$n][].node' <<<"$engines")
  # Only workers this run created may be frozen, whatever the cluster answered.
  local n
  for n in "${FROZEN[@]}"; do
    [[ " ${WORKERS[*]} " == *" $n "* ]] || { FROZEN=(); log "  $n is not one of this run's workers"; return 1; }
  done
  ip=$(k -n "$NS" get service "$name" -o jsonpath='{.spec.clusterIP}') || return 1
  mapfile -t direct < <(jq -r --argjson n "$frozen" --arg port "$PORT" '.[:$n][] | "--direct", "\(.name)=http://\(.ip):\($port)/"' <<<"$engines")

  watch pod "$d/pods.jsonl" -n "$NS" pods
  watch node "$d/nodes.jsonl" nodes
  watch infd "$d/infd.jsonl" -n "$NS" inferencedeployment "$name"
  wait_for "the pod watch" lines "$d/pods.jsonl" "$replicas" && wait_for "the node watch" lines "$d/nodes.jsonl" 5 &&
    wait_for "the status watch" lines "$d/infd.jsonl" 1 || return 1
  kubectl --context "$KCTX" -n silent-load exec load -- python3 -B /load/load.py --url "http://$ip:$PORT/v1/completions" \
    --duration-s $((STEADY_S + freeze + AFTER_S + 30)) "${direct[@]}" >"$d/load.jsonl" 2>>"$LOG" &
  load_pid=$!
  PIDS+=("$load_pid")
  wait_for "the load" lines "$d/load.jsonl" 4 || return 1

  steady_begin=$(now)
  until_time "$steady_begin" "$STEADY_S"
  freeze_begin=$(now)
  run docker pause "${FROZEN[@]}" || return 1
  freeze_end=$(now)
  log "  froze ${FROZEN[*]} for $freeze s"
  until_time "$freeze_end" "$freeze"
  # Read at the end of the silence, so it proves that nothing thawed the nodes in between.
  all_paused true "${FROZEN[@]}" && paused=true
  return_begin=$(now)
  run docker unpause "${FROZEN[@]}" || return 1
  return_end=$(now)
  all_paused false "${FROZEN[@]}" && resumed=true
  until_time "$return_end" "$AFTER_S"
  window_end=$(now)
  wait "$load_pid" || log "  the load client did not end cleanly"
  stop_background
  for n in pods nodes infd; do WAIT_S=15 wait_for "the end of $n" ended "$d/$n.jsonl" '"end"'; done
  jq -n --arg case "$name" --argjson limit "$limit" --argjson engines "$engines" --argjson paused $paused --argjson resumed $resumed \
    --argjson steady_begin "$steady_begin" --argjson freeze_begin "$freeze_begin" --argjson freeze_end "$freeze_end" \
    --argjson return_begin "$return_begin" --argjson return_end "$return_end" --argjson window_end "$window_end" \
    --arg operator "$(k -n "$SYS" get pods -l control-plane=controller-manager -o json | jq -r '[.items[].spec.nodeName] | unique | join(",")')" \
    --arg client "$(k -n silent-load get pod load -o jsonpath='{.spec.nodeName}')" \
    '{case: $case, limit: $limit, engines: $engines, paused: $paused, resumed: $resumed, steady_begin: $steady_begin, freeze_begin: $freeze_begin,
      freeze_end: $freeze_end, return_begin: $return_begin, return_end: $return_end, window_end: $window_end,
      frozen: $ARGS.positional, operator_node: $operator, client_node: $client}' --args "${FROZEN[@]}" >"$d/rep.json"
  FROZEN=()
}

while read -r name replicas limit freeze frozen; do
  [ -z "${CASES:-}" ] || [[ " $CASES " == *" $name "* ]] || continue
  log "== $name: $replicas engine(s), limit ${limit} s, $frozen node(s) silent for $freeze s"
  one_case "$name" "$replicas" "$limit" "$freeze" "$frozen" </dev/null || log "  $name ended early; the scorer will say what is missing"
  stop_background
  thaw || die "thaw the nodes of $name"
  { k -n "$NS" get inferencedeployment,deploy,pods -o yaml; k get nodes; k get events -A --sort-by=.lastTimestamp; } >"$OUT/$name/objects.txt" 2>&1
  run klong -n "$NS" delete inferencedeployment "$name" --ignore-not-found --wait=true --timeout=120s || die "delete $name"
done <<<"$REGISTERED"

k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
python3 -B hack/silent-node/score.py "$OUT" --json "$OUT/verdict.json" | tee "$OUT/verdict.txt"
exit "${PIPESTATUS[0]}"
