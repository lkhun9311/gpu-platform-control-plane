#!/usr/bin/env bash
# Checks the operator's --engine-weight-cache-dir on kind, with no GPU and no cloud.
#
# The node is labelled and given fake nvidia.com/gpu capacity so the vLLM engine Pods schedule.
# Docker Hub is made unreachable from the node after Kueue is up, so the 9 GB vLLM image is never pulled.
# The kubelet mounts volumes before it pulls, so a Pod waiting on a failed pull has its volumes in place.
#
# The run records each check in summary.json:
#   rendered   in an opted-in namespace, the engine's hf-cache is a hostPath at <dir>/<namespace>-<uid>, and the annotation says so
#   created    the kubelet created that directory on the node for the first engine Pod
#   survives   a file written into it on the node is still there after the first Pod is replaced, and the new Pod mounts the same path
#   optin      a namespace without the opt-in label keeps the emptyDir; labelling it afterwards re-renders its engine to its own hostPath
#   reused     a namespace deleted and created again under the same name gets a new directory, without the old one's file
#   psa        an opted-in namespace enforcing Pod Security baseline keeps the emptyDir, says why, and still gets its engine Pod
#   default    once the operator runs without the flag, an engine that had a hostPath is back on an emptyDir
#
# What it does not show: that the engine container can write there, since the image is never pulled, and that vLLM reads the cached weights instead of downloading them, which needs a GPU.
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
OPT_IN=platform.lkhun9311.github.io/engine-weight-cache=hostPath
ANNOTATION='platform\.lkhun9311\.github\.io/engine-weight-cache'
TAG=weight-cache
WAIT_S=${WAIT_S:-180}
OUT=${OUT:-${RUNNER_TEMP:-/tmp}/engine-weight-cache-kind-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
mkdir -p "$OUT"
KUBECONFIG=$OUT/kubeconfig
export KUBECONFIG
OWN_CLUSTER=0
declare -A RESULT

log() { echo -e "$*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
teardown() {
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

log "== a node the A10G profile accepts, with fake GPUs"
run k label node "$NODE" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite || die "label the node"
run k patch node "$NODE" --subresource=status --type=json \
  -p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"8"}]' || die "give the node fake GPUs"

engine() {
  local ns=$1
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: qwen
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
# The Deployment's hf-cache volume, or nothing when the read fails or there is none yet.
cache_volume() { k -n "$1" get deploy qwen -o json 2>>"$LOG" | jq -c '.spec.template.spec.volumes[]? | select(.name == "hf-cache")'; }
cache_note() { k -n "$1" get deploy qwen -o jsonpath="{.metadata.annotations.$ANNOTATION}" 2>>"$LOG"; }
host_path() { jq -r '.hostPath.path // ""' <<<"$(cache_volume "$1")"; }
is_empty_dir() { [ "$(jq -r 'has("emptyDir") and (has("hostPath") | not)' <<<"$(cache_volume "$1")")" = true ]; }
uid() { k get namespace "$1" -o jsonpath='{.metadata.uid}' 2>>"$LOG"; }
# The one engine Pod of a namespace; it prints nothing for none, and fails when the read itself fails.
engine_pod() {
  local names
  names=$(k -n "$1" get pods -l app.kubernetes.io/instance=qwen -o jsonpath='{.items[*].metadata.name}' 2>>"$LOG") || return 1
  echo "$names"
}
# Volumes are set up before the image pull, so a Pod waiting on a failed pull has its hf-cache mounted.
pod_mounted() {
  local reason
  reason=$(k -n "$1" get pod "$2" -o jsonpath='{.status.containerStatuses[0].state.waiting.reason}' 2>>"$LOG")
  case "$reason" in ErrImagePull | ImagePullBackOff) return 0 ;; esac
  return 1
}
# One Pod, mounted, whose name is not $2; it sets POD.
POD=""
one_mounted_pod() {
  POD=$(engine_pod "$1") || return 1
  [ -n "$POD" ] && [ "$POD" = "${POD%% *}" ] && [ "$POD" != "${2:-}" ] && pod_mounted "$1" "$POD"
}
# yes or no for a path on the node; anything else, including an empty answer, is a failed read and not an absence.
node_path() { docker exec "$NODE" sh -c "if [ -e '$1' ]; then echo yes; else echo no; fi" 2>>"$LOG"; }

log "== rendered"
k create namespace serve-a --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
run k label namespace serve-a "$OPT_IN" --overwrite || die "opt serve-a in"
uid_a=$(uid serve-a)
engine serve-a | k apply -f - >>"$LOG" 2>&1 || die "create the serve-a engine"
want_a=$CACHE_DIR/serve-a-$uid_a
if [ -n "$uid_a" ] && wait_for "the serve-a hostPath" sh -c "[ \"\$(kubectl --context $KCTX -n serve-a get deploy qwen -o jsonpath='{.spec.template.spec.volumes[?(@.name==\"hf-cache\")].hostPath.path}' 2>/dev/null)\" = '$want_a' ]" \
  && [ "$(cache_note serve-a)" = "hostPath $want_a" ]; then
  check rendered pass "$(cache_volume serve-a), annotation '$(cache_note serve-a)'"
else
  check rendered fail "$(cache_volume serve-a), annotation '$(cache_note serve-a)', want $want_a"
fi

log "== created"
pod_a=""
if wait_for "a mounted serve-a Pod" one_mounted_pod serve-a; then
  pod_a=$POD
fi
if [ -n "$pod_a" ] && [ "$(node_path "$want_a")" = yes ]; then
  check created pass "pod $pod_a, $want_a exists on the node"
else
  check created fail "pod '$pod_a', directory present: '$(node_path "$want_a")'"
fi

log "== survives"
run docker exec "$NODE" sh -c "echo from-$pod_a >$want_a/marker" || log "  could not write the marker"
run k -n serve-a delete pod "$pod_a" --wait=true --timeout=60s
if [ -n "$pod_a" ] && wait_for "a replacement serve-a Pod" one_mounted_pod serve-a "$pod_a"; then
  marker=$(docker exec "$NODE" cat "$want_a/marker" 2>>"$LOG")
  path2=$(k -n serve-a get pod "$POD" -o json | jq -r '.spec.volumes[] | select(.name == "hf-cache") | .hostPath.path')
  if [ "$marker" = "from-$pod_a" ] && [ "$path2" = "$want_a" ]; then
    check survives pass "replacement $POD mounts $path2, marker '$marker' kept"
  else
    check survives fail "replacement $POD mounts '$path2', marker '$marker'"
  fi
else
  check survives fail "no mounted replacement Pod"
fi

log "== optin"
k create namespace serve-b --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
engine serve-b | k apply -f - >>"$LOG" 2>&1 || die "create the serve-b engine"
wait_for "the serve-b Deployment" sh -c "kubectl --context $KCTX -n serve-b get deploy qwen >/dev/null 2>&1" || die "serve-b Deployment"
before=$(cache_volume serve-b)
note_before=$(cache_note serve-b)
# Only the Namespace watch re-renders the engine after this label; nothing about the InferenceDeployment changes.
run k label namespace serve-b "$OPT_IN" --overwrite || die "opt serve-b in"
want_b=$CACHE_DIR/serve-b-$(uid serve-b)
if [ "$(jq -r 'has("emptyDir")' <<<"$before")" = true ] && [[ "$note_before" == *"is not labelled"* ]] \
  && wait_for "serve-b to move to its hostPath" sh -c "[ \"\$(kubectl --context $KCTX -n serve-b get deploy qwen -o jsonpath='{.spec.template.spec.volumes[?(@.name==\"hf-cache\")].hostPath.path}' 2>/dev/null)\" = '$want_b' ]"; then
  check optin pass "before the label $before ('$note_before'), after it $(host_path serve-b)"
else
  check optin fail "before the label $before ('$note_before'), after it '$(host_path serve-b)', want $want_b"
fi

log "== reused"
old_a=$want_a
run k delete namespace serve-a --wait=true --timeout=180s || die "delete serve-a"
k create namespace serve-a --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
run k label namespace serve-a "$OPT_IN" --overwrite || die "opt the new serve-a in"
engine serve-a | k apply -f - >>"$LOG" 2>&1 || die "create the new serve-a engine"
new_a=$CACHE_DIR/serve-a-$(uid serve-a)
if wait_for "a mounted Pod in the new serve-a" one_mounted_pod serve-a \
  && [ "$(host_path serve-a)" = "$new_a" ] && [ "$new_a" != "$old_a" ] \
  && [ "$(node_path "$old_a/marker")" = yes ] && [ "$(node_path "$new_a/marker")" = no ]; then
  check reused pass "the new serve-a mounts $new_a, without the marker the old one left in $old_a"
else
  check reused fail "the new serve-a mounts '$(host_path serve-a)' (old $old_a), old marker '$(node_path "$old_a/marker")', new marker '$(node_path "$new_a/marker")'"
fi

log "== psa"
# Shaped like config/tenant/bundle.yaml.tmpl's namespace, with the opt-in an administrator might add by mistake.
k create namespace serve-psa --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
run k label namespace serve-psa "$OPT_IN" pod-security.kubernetes.io/enforce=baseline pod-security.kubernetes.io/enforce-version=v1.31 --overwrite || die "label serve-psa"
engine serve-psa | k apply -f - >>"$LOG" 2>&1 || die "create the serve-psa engine"
if wait_for "a mounted serve-psa Pod" one_mounted_pod serve-psa && is_empty_dir serve-psa \
  && [[ "$(cache_note serve-psa)" == *'Pod Security "baseline"'* ]]; then
  check psa pass "pod $POD on $(cache_volume serve-psa), annotation '$(cache_note serve-psa)'"
else
  check psa fail "pod '$POD', $(cache_volume serve-psa), annotation '$(cache_note serve-psa)'"
fi

log "== default"
idx=$(k -n "$NS" get "$OPDEP" -o json | jq '.spec.template.spec.containers[0].args | index("--engine-weight-cache-dir='"$CACHE_DIR"'")')
[ "$idx" != null ] || die "find the operator flag to drop"
run k -n "$NS" patch "$OPDEP" --type=json -p "[{\"op\":\"remove\",\"path\":\"/spec/template/spec/containers/0/args/$idx\"}]" || die "drop the operator flag"
run k -n "$NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout without the flag"
if wait_for "serve-b back on an emptyDir" is_empty_dir serve-b && [[ "$(cache_note serve-b)" == *"without --engine-weight-cache-dir"* ]]; then
  check default pass "$(cache_volume serve-b), annotation '$(cache_note serve-b)'"
else
  check default fail "$(cache_volume serve-b), annotation '$(cache_note serve-b)'"
fi

for ns in serve-a serve-b serve-psa; do
  k -n "$ns" get deploy,pods -o wide >"$OUT/$ns-objects.txt" 2>&1
  k -n "$ns" get events --sort-by=.lastTimestamp >"$OUT/$ns-events.txt" 2>&1
  k -n "$ns" delete inferencedeployment --all --wait=false >>"$LOG" 2>&1
done
summary='{}'
for c in rendered created survives optin reused psa default; do
  summary=$(jq --arg c "$c" --arg r "${RESULT[$c]:-missing}" '.[$c] = $r' <<<"$summary")
done
jq '. + {verdict: (if [.[]] | all(. == "pass") then "pass" else "fail" end)}' <<<"$summary" >"$OUT/summary.json"
log "summary: $(jq -c . "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
