#!/usr/bin/env bash
# Rehearses the hold-cap product transfer study's runner on a throwaway kind cluster, against a stub engine.
#
#   hack/eks-serve/holdcap-study/rehearse-kind.sh            # build, run all six cells, score, delete the cluster
#   STUDY_ID=gpu-hours-saved-2026-12-12 hack/eks-serve/holdcap-study/rehearse-kind.sh   # the nine cells of that study
#   STUDY_ID=holdcap-capacity-2026-12-12 hack/eks-serve/holdcap-study/rehearse-kind.sh  # the capacity study's 21 cells
#   STUB_TTFT_MS=3000 STUDY_ID=holdcap-capacity-2026-12-12 hack/eks-serve/holdcap-study/rehearse-kind.sh
#   STUDY_ID=holdcap-reproduce-2026-12-13 hack/eks-serve/holdcap-study/rehearse-kind.sh  # the reproduction study's 6 cells
#                                                            # the same with a stub slow enough that HoldCap refuses
#   hack/eks-serve/holdcap-study/rehearse-kind.sh set-arm A  # used by run.sh during a rehearsal; not for operators
#
# What it exercises: the two tenants on one backend under three ResourceQuotas, the gateway's real per-backend
# HoldCap path (serial-prefill and priority binding) and its Off path, engine replacement, the collector replaying
# the full frozen traces, metrics read by Pod IP, export, hashing, and the scorer.
# What it fakes, and so does not exercise: the controller-rendered engine and the status gate. The CRD pins the vLLM
# image, which cannot run here, so the operator renders the engine's Deployment and is then stopped; the Deployment
# is pointed at `benchharness stub-serve`, and status.admission is written by this script. That gate was shown on an
# A10G (hack/holdcap-conformance/runs/20261011T030610Z/README.md) and is covered by envtest.
set -euo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../../lib/kind-owned.sh" || exit 2

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
CLUSTER=hcstudy
CONTEXT=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
SERVE_NS=serve-a
SERVE_INFD=qwen25-3b-holdcap
TAG=hcstudy
KUEUE_VERSION=v0.18.3
# Representative of the A10G's shape, not of its numbers: a first token after 80 ms and a token every 20 ms.
# STUB_TTFT_MS raises the first token's delay, so the gateway's serial prefill holds each contender that long and, past
# one contender every few seconds, refuses some at maxHold: the path a broken rung takes, which the default never reaches.
STUB_TTFT_MS="${STUB_TTFT_MS:-80}"
[[ "$STUB_TTFT_MS" =~ ^[0-9]+$ ]] || { echo "STUB_TTFT_MS must be a whole number of milliseconds" >&2; exit 2; }
STUB_ARGS="--port=8000 --metrics --tokens-from-request --ttft-ms=$STUB_TTFT_MS --itl-ms=20"
# With failures injected, the stub also answers every request of at most 16 tokens, each contender's, in one content
# frame, so a contender with no content gaps crosses the runner and the scorer end to end (the 2026-12-13 review, P1-2).
[[ -z "${STUDY_INJECT_EXEC_FAILURES:-}" ]] || STUB_ARGS+=" --stub-coalesce-up-to=16"

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }

engine_deploy() { k -n "$SERVE_NS" get deploy -l "app.kubernetes.io/instance=$SERVE_INFD" -o jsonpath='{.items[0].metadata.name}'; }

# set_arm points the stub at the arm and writes the status the stopped operator would have written.
set_arm() {
  local arm=$1 dep gen args before after
  dep="$(engine_deploy)"
  if [[ "$arm" == HoldCap ]]; then
    k -n "$SERVE_NS" patch inferencedeployment "$SERVE_INFD" --type merge -p '{"spec":{"admission":{"mode":"HoldCap","maxHold":"25s"}}}'
    args="$STUB_ARGS --long-prefill-token-threshold=384"
  else
    k -n "$SERVE_NS" patch inferencedeployment "$SERVE_INFD" --type merge -p '{"spec":{"admission":{"mode":"Off","maxHold":null}}}'
    args="$STUB_ARGS"
  fi
  before="$(k -n "$SERVE_NS" get deploy "$dep" -o jsonpath='{.spec.template.spec.containers[0].args}')"
  k -n "$SERVE_NS" patch deploy "$dep" --type json -p "$(python3 -c '
import json, sys
print(json.dumps([{"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": sys.argv[1].split()}]))' "$args")"
  after="$(k -n "$SERVE_NS" get deploy "$dep" -o jsonpath='{.spec.template.spec.containers[0].args}')"
  # The same arm twice changes no template, so the Pod is deleted to give the cell a fresh engine.
  if [[ "$before" == "$after" ]]; then
    k -n "$SERVE_NS" delete pod -l "app.kubernetes.io/instance=$SERVE_INFD" --wait=false
  fi
  gen="$(k -n "$SERVE_NS" get inferencedeployment "$SERVE_INFD" -o jsonpath='{.metadata.generation}')"
  write_status "$arm" "$gen"
}

# write_status writes what the stopped operator would: the admission in force and, since #365, the EngineInForce
# condition the gateway binds a tier on. A merge patch replaces the conditions list whole, which a stub does not mind.
write_status() {
  local arm=$1 gen=$2 now
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  k -n "$SERVE_NS" patch inferencedeployment "$SERVE_INFD" --subresource=status --type merge -p "{\"status\":{
    \"admission\":{\"mode\":\"$arm\",\"observedGeneration\":$gen},
    \"conditions\":[{\"type\":\"EngineInForce\",\"status\":\"True\",\"reason\":\"RenderedEngineInForce\",
      \"message\":\"written by the rehearsal for the stub engine\",\"observedGeneration\":$gen,\"lastTransitionTime\":\"$now\"}]}}"
}

if [[ "${1:-}" == set-arm ]]; then
  set_arm "$2"
  exit 0
fi

EXDIR="$REPO/hack/eks-serve/holdcap-study/rehearsal-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$EXDIR"
LOG="$EXDIR/rehearsal.log"
log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG"; }
die() {
  log "REHEARSAL FAILED at: $*"
  exit 1
}
cleanup() {
  [[ "${KEEP:-0}" == 1 ]] && { log "KEEP=1: leaving $CLUSTER"; return; }
  ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 && log "deleted $CLUSTER" || log "could not delete $CLUSTER"
}
trap cleanup EXIT

export PATH="$REPO/bin:$PATH"
command -v kustomize >/dev/null || (cd "$REPO" && make kustomize >>"$LOG" 2>&1) || die "kustomize"
cd "$REPO"
log "images"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gateway GATEWAY_IMG=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"
make docker-build-benchharness BENCHHARNESS_IMG=benchharness:$TAG >>"$LOG" 2>&1 || die "stub image"

log "cluster"
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --config hack/kind-config.yaml >>"$LOG" 2>&1 || die "kind create"
for img in controller:$TAG gateway:$TAG gpu-simulator:$TAG benchharness:$TAG; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $img"
done
k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
kustomize build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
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

log "gateway"
kustomize build config/gateway-kind | k apply -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$SYS" set image deploy -l app.kubernetes.io/component=gateway "*=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
k -n "$SYS" create secret generic gateway-api-keys --from-literal=placeholder=nobody >>"$LOG" 2>&1 || die "key secret"
k -n "$SYS" rollout status deploy -l app.kubernetes.io/component=gateway --timeout=240s >>"$LOG" 2>&1 ||
  k -n "$SYS" rollout status "deploy/$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')" --timeout=240s >>"$LOG" 2>&1 ||
  die "gateway rollout"

log "serving bundle, rendered by the operator and then pointed at the stub"
k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 || true
for _ in $(seq 1 20); do k apply -k config/serving >>"$LOG" 2>&1 && break; sleep 3; done
for _ in $(seq 1 60); do [[ -n "$(engine_deploy 2>/dev/null)" ]] && break; sleep 2; done
DEP="$(engine_deploy)"
[[ -n "$DEP" ]] || die "the operator rendered no engine Deployment"
# The study's tenants go in while the operator still runs, because their ResourceQuotas are its to create; once
# created, the API server enforces them with the operator stopped. run.sh applies the same file again, unchanged.
k apply -f "$HERE/tenants.yaml" >>"$LOG" 2>&1 || die "tenants"
for _ in $(seq 1 60); do
  n="$(k -n "$SERVE_NS" get resourcequota -o json | python3 -c 'import json,sys; print(sum(1 for q in json.load(sys.stdin)["items"] if "requests.nvidia.com/gpu" in (q.get("status",{}).get("hard") or {})))')"
  [[ "$n" -ge 3 ]] && break
  sleep 3
done
[[ "$n" -ge 3 ]] || die "the operator did not create the study's two ResourceQuotas ($n with a GPU limit)"
k -n "$SYS" scale "$OP" --replicas=0 >>"$LOG" 2>&1 || die "stop the operator"
k -n "$SYS" wait --for=delete pod -l control-plane=controller-manager --timeout=120s >>"$LOG" 2>&1 || true
k -n "$SERVE_NS" get deploy "$DEP" -o yaml >"$EXDIR/engine-deployment-as-rendered.yaml"
k -n "$SERVE_NS" patch deploy "$DEP" --type json -p "$(python3 -c '
import json, sys
print(json.dumps([
    {"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": "benchharness:" + sys.argv[1]},
    {"op": "replace", "path": "/spec/template/spec/containers/0/imagePullPolicy", "value": "IfNotPresent"},
    {"op": "replace", "path": "/spec/template/spec/containers/0/command", "value": ["/benchharness", "stub-serve"]},
    {"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": sys.argv[2].split() + ["--long-prefill-token-threshold=384"]},
]))' "$TAG" "$STUB_ARGS")" >>"$LOG" 2>&1 || die "point the engine at the stub"
# The rendered affinity asks for a g5 node marked for GPU work; one kind worker is labelled to be it.
W="$(k get nodes -o name | grep worker | head -1)"
k label "$W" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite >>"$LOG" 2>&1 || die "label worker"
gen="$(k -n "$SERVE_NS" get inferencedeployment "$SERVE_INFD" -o jsonpath='{.metadata.generation}')"
write_status HoldCap "$gen" >>"$LOG" 2>&1 || die "status"
k -n "$SERVE_NS" rollout status "deploy/$DEP" --timeout=240s >>"$LOG" 2>&1 || die "stub engine rollout"

log "runner"
# STUDY_ID picks the registered run to rehearse; each repetition's cells get the budget each the runner gives them,
# plus the 40 minutes it keeps in reserve.
STUDY_ID="${STUDY_ID:-holdcap-product-transfer-bound-off-2026-10-21}"
# shellcheck source=hack/eks-serve/holdcap-study/lib.sh
. "$HERE/lib.sh"
REPEATS="$(holdcap_repeats "$STUDY_ID")" || die "STUDY_ID=$STUDY_ID is not a registered run"
CELLS=$((3 * $(holdcap_arms "$STUDY_ID" | wc -w)))
export CONTEXT EXDIR STUDY_ID STUDY_REHEARSAL=1 WAIT_ENGINE=300
export STUDY_DEADLINE=$(($(date +%s) + REPEATS * CELLS * $(holdcap_cell_budget "$STUDY_ID") + 2400 + 600))
# STUDY_INJECT_EXEC_FAILURES=1 puts a kubectl in front of the runner's that fails every third call of each kind on a
# cell's replay path (start, replay poll, sampler poll, copy, checksum), as one API-server stream reset did on
# 2026-12-12 and ended a registered study.
# Every second injected failure first runs the command, since a reset can come after the collector acted.
# Every third, not every second: a copy and its checksum share one retry loop, and with every second call of each
# failing, one file could lose all three attempts in a healthy run.
if [[ -n "${STUDY_INJECT_EXEC_FAILURES:-}" ]]; then
  INJECT_DIR="$EXDIR/inject"
  mkdir -p "$INJECT_DIR/bin"
  : >"$INJECT_DIR/injected.log"
  sed -e "s|@REAL@|$(command -v kubectl)|; s|@DIR@|$INJECT_DIR|" >"$INJECT_DIR/bin/kubectl" <<'SHIM'
#!/usr/bin/env bash
args="$*"
kind=""
case " $args" in
*" exec collector -- sh -c cd /study && { mkdir started-"*) kind=start ;;
*" exec collector -- cat /study/replay-"*) kind=replay-poll ;;
*" exec collector -- test -e /study/sampler-"*) kind=sampler-poll ;;
*" exec collector -- sha256sum /study/raw-"* | *" exec collector -- sha256sum /study/replay-"* | \
  *" exec collector -- sha256sum /study/sample"*) kind=checksum ;;
*" cp collector:/study/raw-"* | *" cp collector:/study/replay-"* | *" cp collector:/study/sample"*) kind=copy ;;
esac
# The fourth copy stalls for 60 s before it runs, as a stream that stops moving does; the runner's 20 s cap on an
# attempt must cut it off and retry it inside the cell's deadline (the 2026-12-13 review, P1-3).
if [[ "$kind" == copy && "$(($(cat "@DIR@/count-copy" 2>/dev/null || echo 0) + 1))" == 4 ]]; then
  echo 4 >"@DIR@/count-copy"
  echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) copy-stall 4 $args" >>"@DIR@/injected.log"
  sleep 60
  exec @REAL@ "$@"
fi
if [[ -n "$kind" ]]; then
  # Each kind keeps its own count, so every kind is hit however many calls of another kind a cell makes.
  n=$(($(cat "@DIR@/count-$kind" 2>/dev/null || echo 0) + 1))
  echo "$n" >"@DIR@/count-$kind"
  if ((n % 3 == 0)); then
    ran=0
    if ((n % 6 == 0)); then
      @REAL@ "$@" >/dev/null 2>&1
      ran=1
    fi
    # The replay's start carries the study's API keys, which the log must not keep.
    echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) $kind $n ran=$ran $(sed -E 's/(--api-keys )[^ ]+/\1<masked>/g' <<<"$args")" >>"@DIR@/injected.log"
    echo "error: error reading from error stream: next reader: read: connection reset by peer (injected)" >&2
    exit 1
  fi
fi
exec @REAL@ "$@"
SHIM
  chmod +x "$INJECT_DIR/bin/kubectl"
  export PATH="$INJECT_DIR/bin:$PATH"
  # The copy cap is lowered so the stall above is cut off in seconds, and the sampler fails every third call of each
  # of its in-cluster reads before it reaches the API, which its retries must absorb (the 2026-12-13 review, P2-5).
  export COPY_ATTEMPT_MAX=20 STUDY_INJECT_SAMPLER_EVERY=3
  log "injecting a reset into every third call of each kind on the cells' replay path"
fi
if ! "$HERE/run.sh"; then
  die "runner stopped: $(cat "$EXDIR/holdcap-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
fi
log "runner finished"
# The rehearsal passes only when the runner finished and the scorer produced a verdict at all; which verdict a stub
# earns is not the point, but no verdict means the evidence could not be read.
for ((rep = 1; rep <= REPEATS; rep++)); do
  RD="$(repetition_dir "$EXDIR/holdcap-study" "$rep" "$REPEATS")"
  verdict="$(head -1 "$RD/verdict.txt" 2>/dev/null || true)"
  [[ "$verdict" == verdict:* ]] || die "the scorer produced no verdict for repetition $rep"
  # Only the hold-cap study's runs write the contender report.
  if [[ "$(holdcap_scorer "$STUDY_ID")" == score.py ]]; then
    [[ -s "$RD/report.txt" ]] || die "the contender report is missing for repetition $rep"
  fi
  log "repetition $rep: $verdict"
done
# With failures injected, the rehearsal passes only if they were injected, on every kind of call they target, and no
# cell lost a sample to them: no unreadable field, and no interval longer than the sampler's 5 s plus a second.
if [[ -n "${STUDY_INJECT_EXEC_FAILURES:-}" ]]; then
  injected=$(wc -l <"$INJECT_DIR/injected.log")
  ((injected >= CELLS)) || die "only $injected failures were injected over $CELLS cells; the perturbation did not apply"
  for kind in 'mkdir started-' 'cat /study/replay-' 'test -e /study/sampler-' 'sha256sum /study/' 'cp collector:/study/'; do
    grep -qF -- "$kind" "$INJECT_DIR/injected.log" || die "no injected failure hit '$kind'"
  done
  python3 - "$EXDIR/holdcap-study" <<'PY' || die "a cell lost samples under injected failures"
import glob, json, sys
bad = []
for f in sorted(glob.glob(f"{sys.argv[1]}/**/cells/*/samples.jsonl", recursive=True)):
    rows = [json.loads(l) for l in open(f)]
    gaps = [(b["t"] - a["t"]) / 1e9 for a, b in zip(rows, rows[1:])]
    dashes = sum(1 for r in rows for k, v in r.items() if v == "-")
    if len(rows) < 2:
        print(f"{f.split('/')[-2]}: {len(rows)} samples, too few to measure intervals, unreadable fields {dashes}")
        bad.append(f)
        continue
    print(f"{f.split('/')[-2]}: {len(rows)} samples, longest interval {max(gaps):.2f} s, unreadable fields {dashes}")
    if max(gaps) > 6.0 or dashes:
        bad.append(f)
sys.exit(1 if bad else 0)
PY
  grep -q ' copy-stall ' "$INJECT_DIR/injected.log" || die "no copy was stalled"
  python3 - "$EXDIR/holdcap-study" <<'PY' || die "a sampler injected no read failure, or a contender was not answered in one frame"
import glob, json, sys
bad = []
for d in sorted(glob.glob(f"{sys.argv[1]}/**/cells/*/", recursive=True)):
    err = open(d + "sampler.err").read() if glob.glob(d + "sampler.err") else ""
    injected = [l for l in err.splitlines() if l.startswith("holdcap-sample: injected ")]
    n = int(injected[-1].split()[2]) if injected else 0
    rows = [json.loads(l) for l in open(d + "raw.jsonl")]
    single = sum(1 for r in rows if r["tenant"] == "standard-noisy" and r.get("engineOutputTokens") == 16
                 and not r.get("contentGapsMicros"))
    contenders = sum(1 for r in rows if r["tenant"] == "standard-noisy")
    print(f"{d.rstrip('/').split('/')[-1]}: {n} injected sampler read failures; {single} of {contenders} contenders in one frame")
    if n == 0 or single == 0:
        bad.append(d)
sys.exit(1 if bad else 0)
PY
  log "injected $injected failures, a stalled copy, sampler read failures and single-frame contenders; every cell kept every sample"
fi
