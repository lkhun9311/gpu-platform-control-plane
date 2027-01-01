#!/usr/bin/env bash
# Rehearses the observe study's runner on a throwaway kind cluster, with the benchharness stub in place of vLLM.
#
#   bash hack/eks-serve/observe-study/rehearse-kind.sh     (under the host's kind lock with flock, where one is kept)
#
# What runs unchanged: the operator's rendering of an InferenceDeployment, the gateway and its routing, the client Pod,
# the copies into it, capacityrun, the sampler, the ladder's choice of each next step, its drains and both scorers.
# What is substituted: the engine (a stub whose running capacity is MAX_RUNNING, so the ladder finds a bracket), no GPU
# and so no device exporter, and the contract's time compressed by REHEARSAL_SCALE.
# So the timeline must score INVALID here, for the device series alone, and the ladder must close its search.
# The rehearsal exits 0 only when both did; the record is under hack/eks-serve/observe-study/rehearsals/<UTC time>.
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../../lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/../../.." || exit 1
if [ -f go.mod ]; then
  GOTOOLCHAIN="go$(awk '/^go [0-9]/{print $2}' go.mod)"
  export GOTOOLCHAIN
fi
set -uo pipefail

CLUSTER=observe-rh
CTX=kind-$CLUSTER
NS=gpu-platform-control-plane-system
TAG=observe-rh
SCALE="${REHEARSAL_SCALE:-0.1}"
# The 50 and 60 req/s rungs must sit well below saturation so one holds, while 1.5 times a held rung must exceed it for a real overload.
MAX_RUNNING="${MAX_RUNNING:-96}"
REC="hack/eks-serve/observe-study/rehearsals/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$REC" || exit 1
REC="$(cd "$REC" && pwd)"
LOG=$REC/rehearsal.log
log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
k() { kubectl --context "$CTX" "$@"; }
# shellcheck disable=SC2317 # reached through the EXIT trap.
teardown() {
  if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; fi
}
trap teardown EXIT
die() {
  log "FAILED: $*"
  k get pods -A -o wide >"$REC/failure-pods.txt" 2>&1 || true
  exit 1
}

log "cluster $CLUSTER"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" >>"$LOG" 2>&1 || die "kind create"
k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
log "images"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "benchharness image"
for i in controller gateway benchharness; do kind load docker-image "$i:$TAG" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $i"; done
log "CRDs, operator, gateway, and the serve-a tenant as config/serving declares it"
kubectl kustomize config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
kubectl kustomize config/operator | k apply --server-side -f - >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
k -n "$NS" set image "$DEP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout"
kubectl kustomize config/gateway | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$NS" create secret generic gateway-api-keys --from-literal=seed-key=serve-a >>"$LOG" 2>&1 || die "api keys"
k -n "$NS" set image deploy/gateway gateway=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
k -n "$NS" rollout status deploy/gateway --timeout=180s >>"$LOG" 2>&1 || die "gateway rollout"
k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 || die "resourceflavor"
k create namespace serve-a >>"$LOG" 2>&1 || die "serve-a"
k apply -f config/serving/gpuquotapolicy.yaml >>"$LOG" 2>&1 || die "serve-a policy"

# The stand-in keeps the real engine's name, namespace, served model name and admission; only what a CPU can run differs.
python3 - "$TAG" "$MAX_RUNNING" >"$REC/engine-rehearsal.yaml" <<'PY' || die "render the stand-in engine"
import sys, yaml
d = yaml.safe_load(open("hack/eks-serve/observe-study/engine.yaml"))
d["spec"]["model"]["storageUri"] = f"stub://profile?tokens=128&ttft-ms=20&itl-ms=8&max-running={sys.argv[2]}&finish-reasons=on&metrics=on&usage=request"
d["spec"]["image"] = f"benchharness:{sys.argv[1]}"
d["spec"]["gpuCount"] = 0
# The operator passes no port flag, and the stub listens on its own default.
d["spec"]["port"] = 8090
d["spec"].pop("gpuClass", None)
d["spec"].pop("engine", None)
print(yaml.safe_dump(d))
PY

EXDIR="$REC/exdir"
mkdir -p "$EXDIR"
log "prepare"
CONTEXT=$CTX EXDIR=$EXDIR REHEARSAL=1 REHEARSAL_SCALE=$SCALE ENGINE_FILE="$REC/engine-rehearsal.yaml" \
  bash hack/eks-serve/observe-study/run.sh prepare >>"$LOG" 2>&1 || die "prepare: $(cat "$EXDIR/observe-study/STOPPED" 2>/dev/null)"
log "run"
rc=0
RUNNER="$EXDIR/observe-study/tooling/hack/eks-serve/observe-study/run.sh"
CONTEXT=$CTX EXDIR=$EXDIR REHEARSAL=1 REHEARSAL_SCALE=$SCALE ENGINE_WAIT_S=300 STUDY_DEADLINE=$(($(date +%s) + 3600)) TEARDOWN_RESERVE=60 \
  bash "$RUNNER" run >>"$LOG" 2>&1 || rc=$?
log "run exit $rc; $(cat "$EXDIR/observe-study/STOPPED" 2>/dev/null)"

# What the rehearsal must have shown.
ok=1
tl="$EXDIR/observe-study/timeline/timeline.json"
if [ -f "$tl" ]; then
  python3 - "$tl" <<'PY' | tee -a "$LOG" || ok=0
import json, sys
t = json.load(open(sys.argv[1]))
# A CPU rehearsal lacks only the exporter and the GPU allocation that supplies its device series.
expected = ("complete dcgm ticks", "gap in the dcgm series", "V3 0 device UUIDs", "requests 0 GPUs")
bad = [r for r in t["reasons"] if not any(e in r for e in expected)]
print("timeline", t["verdict"], "non-device reasons:", bad)
sys.exit(0 if t["verdict"] == "INVALID" and not bad else 1)
PY
else
  log "no timeline.json"
  ok=0
fi
rep="$EXDIR/observe-study/ladder/report.json"
if [ -f "$rep" ]; then
  python3 - "$rep" <<'PY' | tee -a "$LOG" || ok=0
import json, sys
r = json.load(open(sys.argv[1]))
for k, v in r["paths"].items():
    print(k, v["result"], "cycle:", (v["cycle"] or {}).get("overload"), (v["cycle"] or {}).get("recovery", {}).get("recovery_s"))
sys.exit(0 if r["complete"] else 1)
PY
else
  log "no report.json"
  ok=0
fi
k -n "$NS" logs deploy/gateway --tail=200 >"$REC/gateway-tail.log" 2>&1 || true
((rc == 0 && ok == 1)) && log "REHEARSAL PASS" && exit 0
log "REHEARSAL FAIL (run exit $rc)"
exit 1
