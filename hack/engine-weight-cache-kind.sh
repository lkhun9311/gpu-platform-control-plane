#!/usr/bin/env bash
# Checks the operator's --engine-weight-cache-dir on kind, with no GPU and no cloud.
#
# The node is labelled and given one fake nvidia.com/gpu so the vLLM engine Pod schedules.
# Docker Hub is made unreachable from the node after Kueue is up, so the 9 GB vLLM image is never pulled.
# The kubelet mounts volumes before it pulls, so everything checked here happens before the pull fails.
#
# The run records each check in summary.json:
#   rendered   with the flag, the engine Deployment's hf-cache is a hostPath at <dir>/<namespace>, DirectoryOrCreate
#   created    the kubelet created that directory on the node for the first engine Pod
#   survives   a file left there by the first Pod is still there after the Pod is replaced, and the new Pod mounts the same path
#   isolated   a second namespace gets its own directory, and the first namespace's file is not in it
#   psa        a namespace enforcing Pod Security baseline gets no engine Pod, and the refusal names hostPath
#   default    without the flag, a new engine Deployment's hf-cache is an emptyDir again
#
# What it does not show: that vLLM reads the cached weights instead of downloading them, which needs a GPU.
#
#   OUT=dir      where logs and objects go
#   KEEP=1       leaves the cluster up
#   CLUSTER=name the kind cluster to create; it must not exist yet, and only a cluster this run created is deleted
#   KIND_CPUSET  CPUs to hold the kind node to
#
# Exit 0 is every check passing, 1 a check that failed, 2 a setup failure.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2

KUEUE_VERSION=v0.18.3
CLUSTER=${CLUSTER:-weight-cache-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NODE=$CLUSTER-control-plane
NS=gpu-platform-control-plane-system
CACHE_DIR=/var/lib/gpuaas/hf-cache
TAG=weight-cache
WAIT_S=${WAIT_S:-180}
OUT=${OUT:-${RUNNER_TEMP:-/tmp}/engine-weight-cache-kind-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
mkdir -p "$OUT"
WORK=$(mktemp -d) || exit 2
KUBECONFIG=$OUT/kubeconfig
export KUBECONFIG
OWN_CLUSTER=0
declare -A RESULT

log() { echo -e "$*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
  rm -rf "$WORK"
  if [ "$OWN_CLUSTER" = 1 ] && [ "${KEEP:-0}" != 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
}
die() {
  log "SETUP FAILED at: $*"
  jq -n --arg step "$*" '{verdict: "setup-failed", step: $step}' >"$OUT/summary.json"
  tail -20 "$LOG" >&2
  exit 2
}
trap teardown EXIT
check() {
  RESULT[$1]=$2
  log "  $1 $2: $3"
}

export PATH="$PWD/bin:$PATH"
for tool in docker kind kubectl kustomize jq; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
kind get clusters 2>>"$LOG" | grep -qx -- "$CLUSTER" && die "kind cluster $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create"
log "commit $(git rev-parse HEAD), dirty files: $(git status --porcelain | wc -l), cluster $CLUSTER"

log "== build"
run make docker-build IMG=controller:$TAG || die "operator image"

log "== cluster"
run ko_create "$CLUSTER" "$KO_MARK" --kubeconfig "$KUBECONFIG" || die "kind create"
OWN_CLUSTER=1
# Other sessions share this machine, so the node is capped rather than left to grow.
run docker update --memory 4g --memory-swap 4g "$NODE" || die "cap the node's memory"
if [ -n "${KIND_CPUSET:-}" ]; then
  run docker update --cpuset-cpus "$KIND_CPUSET" "$NODE" || die "pin the node to CPUs $KIND_CPUSET"
fi
run kind load docker-image "controller:$TAG" --name "$CLUSTER" || die "kind load operator"

log "== kueue, CRDs, operator with --engine-weight-cache-dir=$CACHE_DIR"
run k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" || die "kueue"
run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
# Kueue's image is pulled by now, and the engine's image is the only other one the node would fetch.
# Pointing Docker Hub at nowhere makes that pull fail at once instead of moving 9 GB.
run docker exec "$NODE" sh -c 'printf "0.0.0.0 registry-1.docker.io\n0.0.0.0 index.docker.io\n" >>/etc/hosts' || die "block Docker Hub on the node"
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
[ -n "$OPDEP" ] || die "find the operator Deployment"
run k -n "$NS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
run k -n "$NS" patch "$OPDEP" --type=json \
  -p "[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--engine-weight-cache-dir=$CACHE_DIR\"}]" || die "operator flag"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"

log "== a node the A10G profile accepts, with one fake GPU"
run k label node "$NODE" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite || die "label the node"
run k patch node "$NODE" --subresource=status --type=json \
  -p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"4"}]' || die "give the node fake GPUs"

engine() {
  local ns=$1 name=$2
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: $name
  namespace: $ns
spec:
  model:
    name: qwen
    storageUri: hf://Qwen/Qwen2.5-3B-Instruct
  image: vllm/vllm-openai@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967
  gpuCount: 1
  replicas: 1
  port: 8000
  engine:
    vllm:
      profile: v0.27.1-a10g
      modelRevision: aa8e72537993ba99e69dfaafa59ed015b17504d1
EOF
}
cache_volume() { k -n "$1" get deploy "$2" -o json 2>>"$LOG" | jq -c '.spec.template.spec.volumes[] | select(.name == "hf-cache")'; }
# The engine Pod of a Deployment, once one exists; its name changes when it is replaced.
engine_pod() { k -n "$1" get pods -l "app.kubernetes.io/instance=$2" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG"; }
wait_for() {
  local what=$1 deadline=$(( $(date +%s) + WAIT_S ))
  shift
  while [ "$(date +%s)" -lt "$deadline" ]; do
    "$@" && return 0
    sleep 3
  done
  log "  timed out waiting for $what"
  return 1
}
# Volumes are set up before the image pull, so a Pod past ContainerCreating with a pull error has its hostPath mounted.
pod_mounted() {
  local reason
  reason=$(k -n "$1" get pod "$2" -o jsonpath='{.status.containerStatuses[0].state.waiting.reason}' 2>>"$LOG")
  case "$reason" in ErrImagePull | ImagePullBackOff) return 0 ;; esac
  return 1
}
node_has() { docker exec "$NODE" test -e "$1"; }

for ns in serve-a serve-b; do k create namespace "$ns" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1; done

log "== rendered"
engine serve-a qwen | k apply -f - >>"$LOG" 2>&1 || die "create the serve-a engine"
wait_for "the serve-a Deployment" sh -c "kubectl --context $KCTX -n serve-a get deploy qwen >/dev/null 2>&1" || die "serve-a Deployment"
vol=$(cache_volume serve-a qwen)
echo "$vol" >"$OUT/serve-a-volume.json"
if [ "$(jq -r '.hostPath.path // ""' <<<"$vol")" = "$CACHE_DIR/serve-a" ] && [ "$(jq -r '.hostPath.type // ""' <<<"$vol")" = DirectoryOrCreate ] \
  && [ "$(jq -r 'has("emptyDir")' <<<"$vol")" = false ]; then
  check rendered pass "$vol"
else
  check rendered fail "$vol"
fi

log "== created"
pod_a=""
wait_for "a serve-a engine Pod" sh -c "[ -n \"\$(kubectl --context $KCTX -n serve-a get pods -l app.kubernetes.io/instance=qwen -o name 2>/dev/null)\" ]" || true
pod_a=$(engine_pod serve-a qwen)
if [ -n "$pod_a" ] && wait_for "$pod_a to mount and fail its pull" pod_mounted serve-a "$pod_a" && node_has "$CACHE_DIR/serve-a"; then
  check created pass "pod $pod_a, $CACHE_DIR/serve-a exists on the node"
else
  check created fail "pod '${pod_a}', directory present: $(node_has "$CACHE_DIR/serve-a" && echo yes || echo no)"
fi
k -n serve-a get pods -o wide >"$OUT/serve-a-pods.txt" 2>&1
k -n serve-a get events --sort-by=.lastTimestamp >"$OUT/serve-a-events.txt" 2>&1

log "== survives"
run docker exec "$NODE" sh -c "echo from-$pod_a >$CACHE_DIR/serve-a/marker" || log "  could not write the marker"
run k -n serve-a delete pod "$pod_a" --wait=true --timeout=60s
pod_a2=""
replaced() { pod_a2=$(engine_pod serve-a qwen); [ -n "$pod_a2" ] && [ "$pod_a2" != "$pod_a" ]; }
if wait_for "a replacement serve-a Pod" replaced && wait_for "$pod_a2 to mount" pod_mounted serve-a "$pod_a2"; then
  marker=$(docker exec "$NODE" cat "$CACHE_DIR/serve-a/marker" 2>>"$LOG")
  path2=$(k -n serve-a get pod "$pod_a2" -o json | jq -r '.spec.volumes[] | select(.name == "hf-cache") | .hostPath.path')
  if [ "$marker" = "from-$pod_a" ] && [ "$path2" = "$CACHE_DIR/serve-a" ]; then
    check survives pass "replacement $pod_a2 mounts $path2, marker '$marker' kept"
  else
    check survives fail "replacement $pod_a2 mounts '$path2', marker '$marker'"
  fi
else
  check survives fail "no mounted replacement Pod"
fi

log "== isolated"
engine serve-b qwen | k apply -f - >>"$LOG" 2>&1 || die "create the serve-b engine"
pod_b=""
wait_for "a serve-b engine Pod" sh -c "[ -n \"\$(kubectl --context $KCTX -n serve-b get pods -l app.kubernetes.io/instance=qwen -o name 2>/dev/null)\" ]" || true
pod_b=$(engine_pod serve-b qwen)
if [ -n "$pod_b" ] && wait_for "$pod_b to mount" pod_mounted serve-b "$pod_b"; then
  path_b=$(k -n serve-b get pod "$pod_b" -o json | jq -r '.spec.volumes[] | select(.name == "hf-cache") | .hostPath.path')
  if [ "$path_b" = "$CACHE_DIR/serve-b" ] && node_has "$CACHE_DIR/serve-b" && ! node_has "$CACHE_DIR/serve-b/marker"; then
    check isolated pass "serve-b mounts $path_b, which holds no serve-a marker"
  else
    check isolated fail "serve-b mounts '$path_b'"
  fi
else
  check isolated fail "no mounted serve-b Pod"
fi

log "== psa"
k create namespace serve-psa --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
run k label namespace serve-psa pod-security.kubernetes.io/enforce=baseline --overwrite || die "label serve-psa"
engine serve-psa qwen | k apply -f - >>"$LOG" 2>&1 || die "create the serve-psa engine"
refused() { k -n serve-psa get events -o json 2>>"$LOG" | jq -e '[.items[] | select(.reason == "FailedCreate") | .message] | any(test("hostPath"))' >/dev/null; }
if wait_for "a FailedCreate naming hostPath in serve-psa" refused && [ -z "$(engine_pod serve-psa qwen)" ]; then
  check psa pass "$(k -n serve-psa get events -o json | jq -r '[.items[] | select(.reason == "FailedCreate") | .message][0]' | cut -c1-200)"
else
  check psa fail "events: $(k -n serve-psa get events -o json | jq -c '[.items[] | {reason, message}]' | cut -c1-300)"
fi

log "== default"
run k -n "$NS" patch "$OPDEP" --type=json -p '[{"op":"remove","path":"/spec/template/spec/containers/0/args/'"$(k -n "$NS" get "$OPDEP" -o json | jq '.spec.template.spec.containers[0].args | index("--engine-weight-cache-dir='"$CACHE_DIR"'")')"'"}]' || die "drop the operator flag"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout without the flag"
k create namespace serve-default --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
engine serve-default qwen | k apply -f - >>"$LOG" 2>&1 || die "create the serve-default engine"
wait_for "the serve-default Deployment" sh -c "kubectl --context $KCTX -n serve-default get deploy qwen >/dev/null 2>&1" || die "serve-default Deployment"
vol=$(cache_volume serve-default qwen)
if [ "$(jq -r 'has("emptyDir")' <<<"$vol")" = true ] && [ "$(jq -r 'has("hostPath")' <<<"$vol")" = false ]; then
  check default pass "$vol"
else
  check default fail "$vol"
fi

for ns in serve-a serve-b serve-psa serve-default; do k -n "$ns" delete inferencedeployment --all --wait=false >>"$LOG" 2>&1; done
summary='{}'
for c in rendered created survives isolated psa default; do
  summary=$(jq --arg c "$c" --arg r "${RESULT[$c]:-missing}" '.[$c] = $r' <<<"$summary")
done
jq '. + {verdict: (if [.[]] | all(. == "pass") then "pass" else "fail" end)}' <<<"$summary" >"$OUT/summary.json"
log "summary: $(jq -c . "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
