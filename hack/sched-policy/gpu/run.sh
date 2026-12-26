#!/usr/bin/env bash
# Runs the GPU half of the scheduling policy study on a cluster that exists (issue 1011); it buys nothing itself.
# Registration: docs/superpowers/specs/2026-12-26-scheduling-policies-gpu-design.md
#
# Usage: CONTEXT=... OUT=... SCHED_SHAPE=2x1|2x4 DEADLINE=<epoch second> hack/sched-policy/gpu/run.sh prepare|run
#   prepare  what needs no GPU: the hub, the exporter, the trainer's code, and a server's answer to the queues and the jobs
#   run      the nodes' check, the calibration, every cell in the registered order and the score
# hack/eks-gitops-session.sh STUDY=sched calls both on EKS, and hack/sched-policy/gpu/rehearse-kind.sh on a throwaway kind cluster.
# SCHED_REHEARSAL=1 and the other SCHED_ settings below belong to the rehearsal, and the session refuses them.
set -euo pipefail
cd "$(dirname "$0")/../../.."
: "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}"
SCHED_SHAPE=${SCHED_SHAPE:-2x1}
case $SCHED_SHAPE in 2x1) per_node=1 ;; 2x4) per_node=4 ;; *) echo "run.sh: SCHED_SHAPE=$SCHED_SHAPE is not 2x1 or 2x4" >&2; exit 2 ;; esac
# pytorch/pytorch:2.5.1-cuda12.4-cudnn9-runtime by its manifest, the image the repository's two-GPU and four-GPU runs trained in.
export SCHED_IMAGE=${SCHED_IMAGE:-docker.io/pytorch/pytorch@sha256:c8268a92a69bd500f8be0e665b2630ee006dadaf7bfbc24249141b15ff622755}
HUB_IMAGE=${SCHED_HUB_IMAGE:-docker.io/library/python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016}
SCHED_REHEARSAL=${SCHED_REHEARSAL:-0}
export SCHED_SHAPE SCHED_REHEARSAL DEADLINE
export HUB_LOCAL=http://127.0.0.1:${HUB_PORT:-18080}
HERE=hack/sched-policy/gpu
EXPORTER_NS=gpu-platform-control-plane-system
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/run.log
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
# A rollout is a watch, which a request timeout would cut, so its own bound ends it.
rollout() { kubectl --context "$CONTEXT" "${@:1:2}" rollout status "$3" --timeout="$4" >>"$LOG" 2>&1; }
die() {
  echo "$*" >"$OUT/STOPPED"
  echo "run.sh: $*" >&2
  exit 1
}

prepare() {
  local kueue want digest
  # The policies' behaviour is that of one Kueue release, so another one in the cluster is another study.
  want=$(sed -n 's/^version=//p' config/kueue-controller/RELEASE)
  kueue=$(k -n kueue-system get deploy kueue-controller-manager -o jsonpath='{.spec.template.spec.containers[*].image}') || die "could not read the cluster's Kueue"
  # The cluster names the release by the digest its kustomization pins, so the tag is not in the image.
  digest=$(sed -n '\#name: registry.k8s.io/kueue/kueue$#{n;s/^ *digest: //p}' config/kueue-controller/kustomization.yaml)
  [[ -n "$digest" && "$kueue" == *"/kueue/kueue@$digest" ]] || die "the cluster runs Kueue '$kueue' and the study is registered on $want, $digest"
  rollout -n kueue-system deploy/kueue-controller-manager 300s || die "Kueue is not ready"
  local ns source fake=""
  for ns in sched-study tenant-x tenant-y; do
    k create namespace "$ns" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "namespace $ns"
  done
  source=dcgm-exporter.$EXPORTER_NS.svc:9400
  if [ "$SCHED_REHEARSAL" = 1 ]; then
    source=http://127.0.0.1:8080/fake/metrics fake=$per_node
  else
    # It selects the GPU nodes, so without one it starts no Pod and only its objects are checked here.
    k apply -k "$HERE/dcgm" >>"$LOG" 2>&1 || die "the GPU exporter's objects were refused"
  fi
  k create configmap sched-hub -n sched-study --from-file=hub.py="$HERE/hub.py" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "the hub's code"
  k create configmap sched-train -n tenant-x --from-file=train.py="$HERE/train.py" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "the trainer's code"
  k create configmap sched-train -n tenant-y --from-file=train.py="$HERE/train.py" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "the trainer's code"
  sed -e "s#HUB_IMAGE#$HUB_IMAGE#" -e "s#DCGM_SOURCE#$source#" -e "s#FAKE_CARDS_COUNT#$fake#" "$HERE/hub.yaml" | k apply -f - >>"$LOG" 2>&1 || die "the hub"
  rollout -n sched-study deploy/sched-hub 180s || die "the hub is not ready"
  # Everything a cell creates is shown to the server first, because a refusal after the purchase would be paid for.
  PYTHONPATH=$HERE python3 -B -c '
import json, sys, cells
n = cells.SHAPES[sys.argv[1]]
made = [cells.job("probe", "b0", "x", {"STEPS": 1}, sys.argv[2]), cells.job("probe", "o0", "y", {"STEPS": 1}, sys.argv[2], cards=n)]
for policy in ("never", "any"):
    print(json.dumps({"apiVersion": "v1", "kind": "List", "items": cells.queues(policy, n) + made}))' "$SCHED_SHAPE" "$SCHED_IMAGE" >"$OUT/probe.jsonl" || die "the cells' objects could not be made"
  local objects
  while read -r objects; do
    k create --dry-run=server -f - <<<"$objects" >>"$LOG" 2>&1 || die "the server refused what the cells create, see run.log"
  done <"$OUT/probe.jsonl"
  echo "run.sh: prepared on Kueue $want without a GPU"
}

forward_pid=
stop_forward() { [ -z "$forward_pid" ] || { pkill -P "$forward_pid" || true; kill "$forward_pid" 2>>"$LOG" || true; }; }

run() {
  [ ! -e "$OUT/cells" ] || die "$OUT already holds cells"
  {
    echo "commit=${SCHED_COMMIT:-$(git rev-parse HEAD)}"
    echo "shape=$SCHED_SHAPE rehearsal=$SCHED_REHEARSAL"
    echo "image=$SCHED_IMAGE"
    echo "hub_image=$HUB_IMAGE"
    echo "kueue=$(sed -n 's/^image=//p' config/kueue-controller/RELEASE)"
  } >"$OUT/provenance.txt"
  # S0: both nodes with their GPUs, and nobody on them, or a cell would wait for a GPU its queues do not know is taken.
  local nodes busy why
  nodes=$(k get nodes -l platform.lkhun9311.github.io/train=true -o json) || die "S0: could not read the nodes"
  why=$(python3 -c '
import json, sys
want, nodes = sys.argv[1], json.load(sys.stdin)["items"]
got = [n["status"].get("allocatable", {}).get("nvidia.com/gpu", "none") for n in nodes]
print(f"{len(got)} nodes with GPUs {got}")
sys.exit(got != [want, want])' "$per_node" <<<"$nodes") || die "S0: want 2 nodes with $per_node GPUs each, and there are $why"
  busy=$(k get pods -A -o json | python3 -c '
import json, sys
def gpus(p):
    return sum(int(c.get("resources", {}).get("limits", {}).get("nvidia.com/gpu", 0)) for c in p["spec"]["containers"])
print(" ".join(p["metadata"]["namespace"] + "/" + p["metadata"]["name"] for p in json.load(sys.stdin)["items"]
               if gpus(p) and p["status"].get("phase") not in ("Succeeded", "Failed")))') || die "S0: could not read the Pods"
  [ -z "$busy" ] || die "S0: GPUs are asked for by $busy"
  if [ "$SCHED_REHEARSAL" != 1 ]; then
    rollout -n "$EXPORTER_NS" ds/dcgm-exporter 300s || die "S0: the GPU exporter is not ready on every GPU node"
  fi
  echo "run.sh: S0: $why and none is taken"
  (while :; do
    kubectl --context "$CONTEXT" -n sched-study port-forward --address 127.0.0.1 svc/sched-hub "${HUB_PORT:-18080}:8080" >>"$OUT/port-forward.log" 2>&1 || true
    sleep 1
  done) &
  forward_pid=$!
  trap stop_forward EXIT
  # drive.py waits for the forward itself, and it reads the repository's own replay module beside it.
  python3 -B -u "$HERE/drive.py" calibrate "$CONTEXT" "$OUT" 2>&1 | tee -a "$LOG" || die "the calibration stopped: $(tail -n 1 "$LOG")"
  python3 -B -u "$HERE/drive.py" cells "$CONTEXT" "$OUT" 2>&1 | tee -a "$LOG" || die "the cells stopped: $(tail -n 1 "$LOG")"
  local rc=0
  python3 -B "$HERE/score_gpu.py" "$OUT" >"$OUT/verdict.txt" 2>&1 || rc=$?
  cat "$OUT/verdict.txt"
  # A refuted prediction is a result; 2 says that there is none, and so does a scorer that did not reach its end.
  [ "$rc" -gt 1 ] || grep -qx 'scored to the end' "$OUT/verdict.txt" || die "the scorer crashed: $(tail -n 1 "$OUT/verdict.txt")"
  [ "$rc" -le 1 ] || die "the scorer found no result: $(grep -im1 'no result\|not measured:' "$OUT/verdict.txt" || echo "exit $rc")"
}

case ${1:-} in prepare) prepare ;; run) run ;; *) echo "usage: run.sh prepare|run" >&2; exit 2 ;; esac
