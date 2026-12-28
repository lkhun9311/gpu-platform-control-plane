#!/usr/bin/env bash
# Rehearses the GPU release gate's runner on a throwaway kind cluster, with a stand-in for the vLLM engine.
#
#   CPUSET=16-31 hack/eks-serve/release-study/rehearse-kind.sh     # both runs, then delete the cluster
#   RUNS=normal KEEP=1 hack/eks-serve/release-study/rehearse-kind.sh
#   CARDS=2 CPUSET=16-31 hack/eks-serve/release-study/rehearse-kind.sh   # the two-card variant: its normal run only
#
# What runs unchanged: the CRD with its image pin, the operator's own rendering of each release and its Recreate
# rollout, the GPU ResourceQuota, the gateway and its routing, the client Pod, the prober, run.sh and the scorer.
# What is substituted: the engine.
# fake-vllm/ is tagged in every node's containerd under the pinned vLLM digest, so the kubelet runs it where the CRD
# requires that digest; it takes the rendered arguments, and its readiness, crash and prefill time are configuration.
# One kind worker is labelled as a g5.xlarge and the GPU simulator advertises one device on it; with CARDS=2 both
# workers are, so the two stand-in cards are two nodes of one device each, as the two g5.xlarge on EKS are.
#
# Two runs, each from a fresh evidence directory on the same cluster:
#   normal   must score pass under --expect rehearsal;
#   corrupt  CORRUPT_LKG=1 rewrites the saved spec to the 7B weights: it must score pass under --expect corrupted-lkg,
#            and the same evidence must fail under --expect rehearsal, or the restore check guards nothing.
# The rehearsal exits 0 only when both did what they must.
# With CARDS=2 only the normal run is made, and RUNS=corrupt is refused: lib.sh's release_rehearsal_runs says why.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../../lib/kind-owned.sh" || exit 2

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
CLUSTER="${KIND_CLUSTER:-relgpu}"
CONTEXT=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
TAG=relgpu
VLLM_REF=docker.io/vllm/vllm-openai@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967
KUEUE_VERSION=v0.18.3
CARDS="${CARDS:-1}"
[[ "$CARDS" == 1 || "$CARDS" == 2 ]] || { echo "CARDS must be 1 or 2, not '$CARDS'" >&2; exit 2; }
# The runs are settled before anything is built or created, so a refused combination costs nothing.
# shellcheck source=hack/eks-serve/release-study/lib.sh
. "$HERE/lib.sh" || exit 2
RUNS="$(release_rehearsal_runs "$CARDS" "${RUNS:-}")" || exit 2
# The never-ready candidate holds the whole wait, so a rehearsal shortens it; the paid run's is RELEASE_WAIT_S.
WAIT_S="${WAIT_S:-120}"
OUTROOT="$HERE/rehearsals/$(date -u +%Y%m%dT%H%M%SZ)-cards${CARDS:-1}"
mkdir -p "$OUTROOT"
LOG="$OUTROOT/rehearsal.log"

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG"; }
die() {
  log "REHEARSAL FAILED at: $*"
  exit 1
}
cleanup() {
  rm -f "$OUTROOT"/*/release-key.txt
  [[ "${KEEP:-0}" == 1 ]] && { log "KEEP=1: leaving $CLUSTER"; return; }
  if ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; then log "deleted $CLUSTER"; else log "could not delete $CLUSTER"; fi
}

# The machine is shared, and a kind cluster with a gateway, Kueue and an operator needs several GiB.
avail_gib=$(awk '/^MemAvailable:/ {printf "%d", $2 / 1048576}' /proc/meminfo)
((avail_gib >= 12)) || die "only ${avail_gib} GiB of memory available; the rehearsal waits for at least 12"
trap cleanup EXIT

export PATH="$REPO/bin:$PATH"
command -v kustomize >/dev/null || (cd "$REPO" && make kustomize >>"$LOG" 2>&1) || die "kustomize"
cd "$REPO" || die "cd $REPO"
log "commit $(git rev-parse HEAD), dirty files $(git status --porcelain | wc -l), runs: $RUNS, cards $CARDS, wait ${WAIT_S}s"
log "images"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"
docker build --provenance=false -t fakevllm:$TAG "$HERE/fake-vllm" >>"$LOG" 2>&1 || die "fake engine image"
docker pull -q python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016 >>"$LOG" 2>&1 || die "client image"

log "cluster $CLUSTER"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --config hack/kind-config.yaml >>"$LOG" 2>&1 || die "kind create"
# On a shared machine CPUSET keeps the kind nodes off CPUs another session holds.
if [[ -n "${CPUSET:-}" ]]; then
  for node in $(kind get nodes --name "$CLUSTER"); do
    docker update --cpuset-cpus "$CPUSET" "$node" >>"$LOG" 2>&1 || die "pin $node to CPUs $CPUSET"
  done
fi
for img in controller:$TAG gateway:$TAG gpu-simulator:$TAG fakevllm:$TAG; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $img"
done
# The python image is the client's, as on EKS; a FROM-only image cannot be kind-loaded, so its layers go in by archive.
if ! { docker save python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016 -o "$OUTROOT/.client.tar" >>"$LOG" 2>&1 &&
  kind load image-archive "$OUTROOT/.client.tar" --name "$CLUSTER" >>"$LOG" 2>&1; }; then
  log "the client image did not side-load; the node will pull it"
fi
rm -f "$OUTROOT/.client.tar"
for node in $(kind get nodes --name "$CLUSTER"); do
  docker exec "$node" ctr -n k8s.io images tag --force "docker.io/library/fakevllm:$TAG" "$VLLM_REF" >>"$LOG" 2>&1 ||
    die "tag the stand-in as the pinned vLLM digest on $node"
done

k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
kustomize build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
# Kueue's webhook answers a little after its Deployment is Available, and it mutates every Deployment.
for _ in $(seq 1 20); do kustomize build config/operator | k apply --server-side -f - >>"$LOG" 2>&1 && break; sleep 3; done
OP="$(k -n "$SYS" get deploy -o name | grep controller-manager | head -1)"
[[ -n "$OP" ]] || die "no operator Deployment"
k -n "$SYS" set image "$OP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$SYS" rollout status "$OP" --timeout=240s >>"$LOG" 2>&1 || die "operator rollout"
kustomize build config/device-plugin | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
k -n "$SYS" set image ds/gpu-simulator "*=gpu-simulator:$TAG" >>"$LOG" 2>&1 || die "simulator image"
k -n "$SYS" patch ds/gpu-simulator --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 || die "simulator pull policy"
k -n "$SYS" set env ds/gpu-simulator FAKE_GPU_COUNT=1 >>"$LOG" 2>&1 || die "simulator count"
k -n "$SYS" rollout status ds/gpu-simulator --timeout=180s >>"$LOG" 2>&1 || die "simulator rollout"
# The rendered affinity asks for a one-A10G g5 node marked for GPU work; as many workers as cards are labelled to be it.
workers="$(k get nodes -o name | grep worker | head -"$CARDS")"
[[ "$(grep -c . <<<"$workers")" == "$CARDS" ]] || die "the cluster has fewer than $CARDS workers"
for W in $workers; do
  k label "$W" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite >>"$LOG" 2>&1 || die "label $W"
done

log "gateway"
kustomize build config/gateway-kind | k apply -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$SYS" set image deploy -l app.kubernetes.io/component=gateway "*=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
k -n "$SYS" create secret generic gateway-api-keys --from-literal=placeholder=nobody >>"$LOG" 2>&1 || die "key secret"
k -n "$SYS" rollout status "deploy/$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')" \
  --timeout=240s >>"$LOG" 2>&1 || die "gateway rollout"

log "the GitOps serving bundle, as serve-sync leaves it on EKS"
k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 || true
for _ in $(seq 1 20); do k apply -k config/serving >>"$LOG" 2>&1 && break; sleep 3; done
k -n serve-a get inferencedeployment qwen25-3b-holdcap >>"$LOG" 2>&1 || die "config/serving's engine was not created"

# The deadline comes from the runner's own budget at the rehearsal's wait; a sum written here drifted from it once,
# when the served dwell was added, and the runner refused both runs.
budget=$(RELEASE_WAIT_S=$WAIT_S release_budget)
failed=""
for r in $RUNS; do
  EXDIR="$OUTROOT/$r"
  mkdir -p "$EXDIR"
  log "== run $r into $EXDIR"
  # The previous run left its last release serving; the next one starts from none, as the paid run does.
  if k -n serve-a get inferencedeployment release >/dev/null 2>&1; then
    k -n serve-a delete inferencedeployment release --wait=true --timeout=180s >>"$LOG" 2>&1 || die "delete the previous run's release"
    for _ in $(seq 1 36); do
      [[ -z "$(k -n serve-a get pod -l app.kubernetes.io/instance=release -o name 2>/dev/null)" ]] && break
      sleep 5
    done
  fi
  corrupt=""
  [[ "$r" == corrupt ]] && corrupt=1
  CONTEXT="$CONTEXT" EXDIR="$EXDIR" REHEARSAL=1 RELEASE_CARDS="$CARDS" "$HERE/run.sh" prepare >>"$LOG" 2>&1 || die "prepare ($r): $(cat "$EXDIR/release-study/STOPPED" 2>/dev/null)"
  # The run is the copy prepare pinned, as in the paid session, so the rehearsal runs the same path.
  S="$EXDIR/release-study"
  CONTEXT="$CONTEXT" EXDIR="$EXDIR" REHEARSAL=1 WAIT_S="$WAIT_S" CORRUPT_LKG="$corrupt" RELEASE_CARDS="$CARDS" \
    STUDY_DEADLINE=$(($(date +%s) + budget + 600 + 300)) bash "$S/tooling/hack/eks-serve/release-study/run.sh" run >>"$LOG" 2>&1
  rc=$?
  log "run $r exited $rc: $(head -1 "$S/verdict.txt" 2>/dev/null || cat "$S/STOPPED" 2>/dev/null)"
  if [[ "$r" == normal ]]; then
    ((rc == 0)) || failed="$failed normal(exit $rc)"
  else
    # The corruption must be caught as registered, and the same evidence scored as a normal run must fail.
    python3 -I "$S/tooling/hack/eks-serve/release-study/check_release.py" --expect rehearsal --cards "$CARDS" --probe "$S/probe.jsonl" "$S/summary.json" >"$S/as-normal.json" 2>>"$LOG"
    as_normal=$?
    log "the corrupted run scored as a normal rehearsal: exit $as_normal, $(jq -r .verdict "$S/as-normal.json" 2>/dev/null)"
    ((rc == 0 && as_normal == 1)) || failed="$failed corrupt(exit $rc, as normal $as_normal)"
  fi
done
[[ -z "$failed" ]] || die "runs that did not do what they must:$failed"
log "REHEARSAL PASSED: $RUNS"
