#!/usr/bin/env bash
#
# Runs hack/m5c-matrix.sh -- the real script, unmodified -- on a local kind cluster.
#
# WHY THIS EXISTS
#
# hack/m5c-matrix.sh had never executed anywhere but on a rented A10G. Three paid runs found nine defects in
# it and two of those, the missing R1 arm and the probe tenants nobody had a key for, were plain in the
# script and were bought with a card anyway. Static tests now catch those two. What they cannot reach is the
# part that only runs: the arm loop, gen-trace's R1 filtering, the replay's credentials, the report, and the
# pre-registered readings evaluating the evidence the run actually wrote.
#
# So this drives the real script. Not a reimplementation of its steps -- hack/test/rehearse-m5c-deploy.sh is
# that, and it proved the routing chain works, which is a different and smaller claim.
#
# WHAT IS SUBSTITUTED, AND WHY THAT IS HONEST
#
# Two things need hardware and are replaced in a THROWAWAY COPY of the tree, never in the tracked one:
#
#   * the engines. Real vLLM needs a card, so the copy's manifests deploy `benchharness stub-serve` under
#     the same names, the same Service names and the same nvidia.com/gpu request. What the matrix does with
#     them -- roll them out, wait, route a tenant to each -- is unchanged.
#   * the device plugins. The real ones enumerate devices through NVML, so the copy's overlays deploy
#     config/device-plugin's simulator with FAKE_GPU_COUNT set to what each arm's topology advertises, and
#     the stub engines carry the CUDA_MPS_PIPE_DIRECTORY a real plugin would set on an MPS client. Nothing
#     here is MPS; what is exercised is that the matrix ASKS, not that the answer means anything.
#
# Nothing about the matrix is altered. It is read from the copy only so the substitutions have somewhere to
# live, and the copy is made from the working tree so that what runs here is what is about to be committed.
#
# WHAT THIS STILL CANNOT SAY
#
# Every number. A stub answers in milliseconds and a real engine answers in seconds, so nothing printed here
# is a measurement and nothing here can tell whether two engines fit on one card. It answers "does the
# instrument run end to end and produce the evidence its readings expect", which is the question three paid
# runs were spending money on.
set -euo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2

cd "$(dirname "$0")/../.." || exit 1
ROOT=$(pwd)

CLUSTER="${CLUSTER:-m5c-matrix-rehearse}"
KCTX="kind-$CLUSTER"
OPERATOR_NS="gpu-platform-control-plane-system"
GW_IMAGE="${GW_IMAGE:-gateway:m5c}"
STUB_IMAGE="${STUB_IMAGE:-benchstub:m5c-rehearse}"
SIM_IMAGE="gpu-simulator:latest"
KEEP="${KEEP:-0}"
WORK="$(mktemp -d)"
SRC="$WORK/src"

# Short compared with the real run's 420 s, but LONG ENOUGH FOR THE READINGS TO BE EVALUABLE.
#
# The first version used six seconds at six a second, which produced about two dozen premium completions --
# below the hundred a nearest-rank p99 needs to be anything but the slowest request, so every reading came
# back not-evaluable and the rehearsal called that a pass. A rehearsal that accepts evidence its own readings
# cannot read is testing that the pipe is connected, not that anything flows through it.
#
# At 12/s for 40 s with the contender at a third of arrivals, premium gets about 360 requests. Stubs answer
# in milliseconds, so this costs seconds.
RATE="${RATE:-12}"
DURATION_MS="${DURATION_MS:-40000}"

say()  { printf '== %s\n' "$*"; }
fail() { printf 'REHEARSAL FAILED: %s\n' "$*" >&2; exit 1; }
k() { kubectl --context "$KCTX" "$@"; }

for b in kind kubectl docker go; do
  command -v "$b" >/dev/null || fail "$b is not on PATH"
done
docker info >/dev/null 2>&1 || fail "the docker daemon is not reachable"

# BENCHMARK_CR rehearses the path where a GpuSharingBenchmark supplies the load instead of the environment.
#
# WHY IT HAS TO BE REHEARSED HERE. The runner's compiled-CR block reads environment variables and refuses
# when they disagree with the CR, and this script passed RATE, the weights, REPS and ARMS by hand -- so the
# block was skipped on every rehearsal and would first execute on a rented card. Three guards in this
# repository have already been written in a place nothing could reach; a fourth bought with a GPU is not a
# discovery anyone needs to make twice.
#
# The compiled block is SOURCED rather than parsed, because that is exactly what an operator does with it.
BENCHMARK_CR="${BENCHMARK_CR:-}"
if [ -n "$BENCHMARK_CR" ]; then
  [ -f "$BENCHMARK_CR" ] || fail "BENCHMARK_CR=$BENCHMARK_CR does not exist"
  [ -z "${ARMS:-}" ] || fail "ARMS and BENCHMARK_CR are both set. The CR compiles to its own arm list, and passing one here would rehearse the disagreement the runner refuses instead of the path it allows."
  [ -z "${REPS:-}" ] || fail "REPS and BENCHMARK_CR are both set. The CR declares its repetition count."
  CGO_ENABLED=0 go build -o "$WORK/bh-compile" ./cmd/benchharness || fail "build benchharness to compile the CR"
  "$WORK/bh-compile" compile-plan --cr "$BENCHMARK_CR" --duration-ms "$DURATION_MS" --study sharing-matrix-2026-09-10 > "$WORK/plan.env" \
    || fail "the CR did not compile; the refusal above names every unsupported value"
  # Sourced into THIS shell so the checks below see the same arms the runner will.
  set -a
  # shellcheck disable=SC1090
  . "$WORK/plan.env" || fail "could not source the compiled plan"
  set +a
  [ -n "${BENCHMARK_CR_SHA256:-}" ] || fail "the compiled block carries no BENCHMARK_CR_SHA256, so the runner's compiled-CR guard would not engage and this rehearsal would prove nothing"
  say "load compiled from $BENCHMARK_CR: arms [$ARMS], ${REPS} repetition(s), rate $RATE, noisy weight $NOISY_WEIGHT"
fi

cleanup() {
  if [ "$KEEP" = "1" ]; then
    say "KEEP=1: cluster $CLUSTER and $WORK left in place"
  else
    ko_delete "$CLUSTER" "$KO_MARK" >/dev/null 2>&1 || true
    rm -rf "$WORK"
  fi
}
trap cleanup EXIT

# A control plane and a worker, matching the shape hack/m5c-gpu-session.sh builds on the instance.
#
# A single-node cluster is not a smaller version of that: the matrix derives its GPU node as the one that is
# NOT the control plane, so on a single-node cluster that selector matches nothing.
cat > "$WORK/kind.yaml" <<KINDEOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
KINDEOF
say "cluster $CLUSTER"
ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" --wait 120s >/dev/null || fail "kind create cluster"

say "CRDs and the gateway's ClusterRole"
kubectl kustomize config/crd | k apply -f - >/dev/null || fail "apply the CRDs"
k create ns "$OPERATOR_NS" --dry-run=client -o yaml | k apply -f - >/dev/null
kubectl kustomize config/gateway > "$WORK/gw-all.yaml" || fail "render config/gateway"
awk 'BEGIN{RS="\n---\n"} /(^|\n)kind: (ClusterRole|ClusterRoleBinding|Role|RoleBinding|ServiceAccount)(\n|$)/ {print "---"; print $0}' \
  "$WORK/gw-all.yaml" > "$WORK/gw-rbac.yaml"
grep -q "name: gateway-role" "$WORK/gw-rbac.yaml" || fail "no gateway-role in the rendered overlay"
k apply -f "$WORK/gw-rbac.yaml" >/dev/null || fail "apply the gateway RBAC"

say "build the gateway, the engine stub and the GPU simulator"
CGO_ENABLED=0 GOOS=linux go build -o "$WORK/gateway" ./cmd/gateway || fail "build gateway"
CGO_ENABLED=0 GOOS=linux go build -o "$WORK/benchharness" ./cmd/benchharness || fail "build benchharness"
printf 'FROM gcr.io/distroless/static:nonroot\nCOPY gateway /gateway\nUSER 65532:65532\nENTRYPOINT ["/gateway"]\n' > "$WORK/Dockerfile"
docker build -q -t "$GW_IMAGE" "$WORK" >/dev/null || fail "build the gateway image"
# busybox rather than distroless, because the matrix ASKS the engine whether it is an MPS client and a
# distroless image has no shell to answer with. The real vLLM image has one. Using distroless here made the
# matrix refuse the mps arm for the right reason on the wrong evidence -- "could not ask" rather than "not a
# client" -- which is a distinction the runner now draws and this rehearsal should not blur.
printf 'FROM busybox:1.36\nCOPY benchharness /benchharness\nENTRYPOINT ["/benchharness","stub-serve"]\n' > "$WORK/Dockerfile"
docker build -q -t "$STUB_IMAGE" "$WORK" >/dev/null || fail "build the stub image"
docker build -q -t "$SIM_IMAGE" -f Dockerfile.gpu-simulator . >/dev/null || fail "build the simulator image"
for img in "$GW_IMAGE" "$STUB_IMAGE" "$SIM_IMAGE"; do
  kind load docker-image "$img" --name "$CLUSTER" >/dev/null || fail "kind load $img"
done

# ---------------------------------------------------------------- the throwaway copy
#
# Taken from the WORKING TREE rather than from HEAD, because the point is to run what is about to be
# committed. The matrix resolves everything relative to its own directory, so hack/ and config/ are all it
# needs beside it.
say "copy the tree, then substitute the two things that need hardware"
mkdir -p "$SRC"
cp -r hack config "$SRC/" || fail "copy the tree"

# The engines. Same names, same Service names, same nvidia.com/gpu request, a stub behind them.
# The stub engine's args, in the one form each mode needs.
#
# IV=1 rehearses the instrument-validation study, whose harness inserts the arm's vLLM flags after the
# manifest's `- --port=8000` line and refuses a manifest without exactly one; a flow-style list has none.
# So that mode writes the list one item per line with the port, and stub-serve answers --port the way vLLM
# does, by printing its non-default args. Every other mode keeps the flow-style list it always had.
stub_engine_args() {
  if [ -n "${IV_UNDER_TEST:-}" ]; then
    printf '\n            - --addr=:8000\n            - --metrics'
    # IV=2 rehearses session 2, whose warm-up refuses a cell unless its verification requests take 231 ms +/- 5%.
    # The stub answers every request in that time, so the rehearsal drives W's passing path rather than its refusal.
    case "${IV_UNDER_TEST:-}" in 2 | 3 | 4) printf '\n            - --ttft-ms=231' ;; esac
    printf '\n            - --port=8000'
  else
    printf '["--addr=:8000", "--metrics"]'
  fi
}
# The component label each stub engine carries.
#
# Each stub carries the label its real manifest carries, so a selector that would miss on a GPU misses here too.
# config/vllm/deployment.yaml labels the exclusive engine `vllm` and config/vllm-shared/engine-{a,b}.yaml label theirs `vllm-shared`.
# The stub once labelled every engine `vllm-shared`, which hid that the instrument-validation path finds the exclusive pod by `vllm` until its first rehearsal cell refused.
# A stub that matched selectors the real engine would not would rehearse a harness that cannot run.
stub_engine_component() {
  if [ "$1" = vllm-qwen25-3b ]; then
    printf vllm
  else
    printf vllm-shared
  fi
}
stub_engine_manifest() {
  local name="$1" out="$2"
  cat > "$out" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $name
  labels: {app.kubernetes.io/component: $(stub_engine_component "$name")}
spec:
  replicas: 1
  selector: {matchLabels: {engine: $name}}
  template:
    metadata:
      labels: {engine: $name, app.kubernetes.io/component: $(stub_engine_component "$name")}
    spec:
      # The shared IPC namespace, for the same reason the pipe directory below is here.
      #
      # The matrix now asks for hostIPC before it asks about the pipe: a pod in its own IPC namespace cannot
      # reach the control daemon whatever its environment says, so the three facts the old check read could
      # all be true of a pod that was not an MPS client. This stub models a correct cluster, so it declares
      # what a correct cluster declares -- and config/vllm-shared/engine-*.yaml now does too, which is what
      # made the contradiction visible.
      hostIPC: true
      containers:
        - name: vllm
          image: $STUB_IMAGE
          imagePullPolicy: IfNotPresent
          # --metrics, so the matrix's engine-metrics scrape meets a page in vLLM's names and its .prom path
          # runs here; without it every phase was an .err and only the failure path had ever executed. The
          # matrix runs its gateway with admission off, so no guard reads this page during a cell.
          args: $(stub_engine_args)
          # The marker the matrix's MPS client check looks for, on a directory that exists.
          #
          # The real plugin sets this on a client container at allocation. The simulator does not, so without
          # it the mps arm would refuse here -- correctly, since a stub is not an MPS client. Supplying it
          # exercises that check's PASS path; its refusal path is mutation-tested rather than rehearsed,
          # because a rehearsal that could not complete four arms would stop covering everything after them.
          env:
            - {name: CUDA_MPS_PIPE_DIRECTORY, value: /tmp}
          ports: [{containerPort: 8000, name: http}]
          resources:
            limits:
              nvidia.com/gpu: 1
---
apiVersion: v1
kind: Service
metadata:
  name: $name
spec:
  selector: {engine: $name}
  ports: [{name: http, port: 8000, targetPort: http}]
EOF
}
# Set before the manifests are written, because stub_engine_args reads it; empty in every other mode.
IV_UNDER_TEST="${IV:-}"
case "$IV_UNDER_TEST" in
  '') ;;
  2) IV_STUDY=instrument-validation-s2-2026-10-05 ;;
  # Session 3: session 2's path with the revision pins, which the stub reports back as vLLM does.
  3) IV_STUDY=instrument-validation-s3-2026-10-06 ;;
  # Session 4: session 3's path with a conditioning request closing every warm-up.
  4) IV_STUDY=instrument-validation-s4-2026-10-06 ;;
  *) IV_STUDY=instrument-validation-2026-10-05 ;;
esac
# PILOT=1 rehearses the prospective-admission pilot's two stages (docs/superpowers/specs/
# 2026-10-08-measuring-prospective-admission-design.md, "Rehearsals before purchase").
#
# Its stub manifest has the real manifest's shape, which the pilot's renderer proves it changed in exactly four
# places: the engine flags as one list, the 2048 budget and the port each on their own line, and the hf-cache
# volume mounted and declared. The model is not passed positionally, because the stub's flag parser stops at the
# first positional argument.
PILOT_UNDER_TEST="${PILOT:-}"
# MPSCAP=1 rehearses the MPS capability session's one cell (study mps-capability-2026-10-24) through the real matrix.
MPSCAP_UNDER_TEST="${MPSCAP:-}"
# Any other value rehearsed stages A and B while its name suggested something else (v26 review, C37).
case "$PILOT_UNDER_TEST" in "" | 1 | D | E | F | G | H) ;; *) echo "PILOT is ${PILOT_UNDER_TEST@Q}; it is 1 for stages A and B, D, E, F, G or H" >&2; exit 2 ;; esac
# The two ineligible arms the rehearsal must show (design page, "Rehearsals before purchase"): stage A's off-2 has
# its step log stopped mid-cell by the stub, and stage B's R1-3 has one request's gateway record deleted after the
# run. Request 40 is past the cell's start, so the log stops with records before it, as a plugin that died would.
PILOT_STOP_AT="pp-A-off-2-40"
PILOT_STOP_CELL="A off-2"
PILOT_DELETE_CELL="B R1-3"
stub_pilot_engine_manifest() {
  local out="$1"
  cat > "$out" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: vllm-qwen25-3b
  labels: {app.kubernetes.io/component: vllm}
spec:
  replicas: 1
  selector: {matchLabels: {engine: vllm-qwen25-3b}}
  template:
    metadata:
      labels: {engine: vllm-qwen25-3b, app.kubernetes.io/component: vllm}
    spec:
      containers:
        - name: vllm
          image: $STUB_IMAGE
          imagePullPolicy: IfNotPresent
          args:
            - --metrics
            - --dtype=half
            - --max-model-len=16384
            - --max-num-seqs=64
            - --gpu-memory-utilization=0.90
            - --no-enable-prefix-caching
            - --max-num-batched-tokens=2048
            - --port=8000
            - --stub-stop-step-log-at=$PILOT_STOP_AT
          ports: [{containerPort: 8000, name: http}]
          resources:
            limits:
              nvidia.com/gpu: 1
          volumeMounts:
            - name: hf-cache
              mountPath: /root/.cache/huggingface
      volumes:
        - name: hf-cache
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: vllm-qwen25-3b
spec:
  selector: {engine: vllm-qwen25-3b}
  ports: [{name: http, port: 8000, targetPort: http}]
EOF
}
if [ -n "$PILOT_UNDER_TEST" ]; then
  stub_pilot_engine_manifest "$SRC/config/vllm/deployment.yaml"
else
  stub_engine_manifest vllm-qwen25-3b "$SRC/config/vllm/deployment.yaml"
fi
: > "$SRC/config/vllm/service.yaml"   # the Service is in the file above; this one must stay applyable
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: m5c-rehearse-noop\ndata: {}\n' > "$SRC/config/vllm/service.yaml"
stub_engine_manifest vllm-shared-a "$SRC/config/vllm-shared/engine-a.yaml"
stub_engine_manifest vllm-shared-b "$SRC/config/vllm-shared/engine-b.yaml"

# The device plugins. One simulator per overlay, named what the matrix waits for, advertising what the arm's
# topology advertises.
sim_overlay() {
  local dir="$1" ds="$2" count="$3"
  rm -rf "$SRC/config/$dir"; mkdir -p "$SRC/config/$dir"
  sed -e "s/^  name: gpu-simulator$/  name: $ds/" \
      -e "s/app.kubernetes.io\/component: gpu-simulator/app.kubernetes.io\/component: $ds/" \
      -e "s/^          value: \"1\"$/          value: \"$count\"/" \
      -e "s/^        - name: gpu-simulator$/        - name: gpu-simulator/" \
      config/device-plugin/daemonset.yaml > "$SRC/config/$dir/daemonset.yaml"
  # FAKE_GPU_COUNT sits at a different indentation than the sed above assumes in some versions, so it is
  # set explicitly and checked rather than hoped for.
  python3 - "$SRC/config/$dir/daemonset.yaml" "$count" <<'PY'
import re,sys
p,count=sys.argv[1],sys.argv[2]
s=open(p).read()
s=re.sub(r'(name: FAKE_GPU_COUNT\n(\s*)value: )"[0-9]+"', lambda m: m.group(1)+'"%s"'%count, s)
s=s.replace('image: gpu-simulator:latest','image: gpu-simulator:latest\n        imagePullPolicy: IfNotPresent')
open(p,'w').write(s)
PY
  grep -q "value: \"$count\"" "$SRC/config/$dir/daemonset.yaml" \
    || fail "the $dir stub does not advertise $count devices, so the matrix's exact-count wait would never pass"
  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: %s\nresources:\n  - daemonset.yaml\n' \
    "$OPERATOR_NS" > "$SRC/config/$dir/kustomization.yaml"
}
sim_overlay nvidia-device-plugin-whole-card  nvidia-device-plugin-whole-card  1
sim_overlay nvidia-device-plugin-timeslicing nvidia-device-plugin-timeslicing 2
sim_overlay nvidia-device-plugin-mps         nvidia-device-plugin-mps         2

# The MPS arm additionally waits for a control daemon, which has no simulator. A no-op DaemonSet under that
# name is what lets the arm proceed; it stands for the daemon's PRESENCE and for nothing about MPS.
cat >> "$SRC/config/nvidia-device-plugin-mps/daemonset.yaml" <<EOF
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: nvidia-mps-control-daemon
spec:
  selector: {matchLabels: {app: mps-control-stub}}
  template:
    metadata: {labels: {app: mps-control-stub}}
    spec:
      tolerations: [{operator: Exists}]
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.9
EOF
# The capability session's B0 reads the plugin and the daemon by the real overlay's Pod labels, so the copy carries
# them; otherwise B0 would find no Pod and the rehearsal would test the copy rather than the matrix.
if [ -n "$MPSCAP_UNDER_TEST" ]; then
  python3 - "$SRC/config/nvidia-device-plugin-mps/daemonset.yaml" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace("app.kubernetes.io/component: nvidia-device-plugin-mps\n", "app.kubernetes.io/component: nvidia-device-plugin-mps-plugin\n")
labels = "{app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: nvidia-mps-control-daemon}"
s = s.replace("selector: {matchLabels: {app: mps-control-stub}}", "selector: {matchLabels: " + labels + "}")
s = s.replace("metadata: {labels: {app: mps-control-stub}}", "metadata: {labels: " + labels + "}")
open(p, "w").write(s)
PY
  grep -q "component: nvidia-device-plugin-mps-plugin" "$SRC/config/nvidia-device-plugin-mps/daemonset.yaml" \
    && grep -q "component: nvidia-mps-control-daemon}" "$SRC/config/nvidia-device-plugin-mps/daemonset.yaml" \
    || fail "the copy's MPS overlay does not carry the real overlay's Pod labels, so B0 would read nothing"
fi

say "run the REAL hack/m5c-matrix.sh against this cluster"
# Derived WITHOUT discarding stderr, which is how the first version of this line failed silently.
#
# On a single-node cluster the selector matched nothing, jsonpath on the empty list made kubectl exit
# non-zero, `2>/dev/null` removed the only clue, and `set -e` ended the script between two say lines with no
# message at all. This repository's own rules say not to send a script's stderr to /dev/null for exactly
# that reason, and the failure it predicts is the one that happened.
GPU_NODE=$(k get nodes -l '!node-role.kubernetes.io/control-plane' \
  -o go-template='{{if .items}}{{(index .items 0).metadata.name}}{{end}}') \
  || fail "could not list the cluster's non-control-plane nodes"
[ -n "$GPU_NODE" ] \
  || fail "this cluster has no worker node, so the matrix has nowhere to put an engine and its own node derivation would find nothing"
say "  card node $GPU_NODE"
OUT_DIR="$WORK/run"

# One variable decides what the matrix runs AND what this script expects, so the two cannot disagree.
ARMS_UNDER_TEST="${ARMS:-R1 shared timeSlicing mps}"

# SWEEP rehearses the tail-crossing BE sweep: the latency-critical rate held, one be<NN>-shared arm per BE
# rate, independent arrivals and a seed per repetition.
#
# It exists because the sweep's first version passed every plan check and then died on the real path's load
# banner with "RATE: unbound variable" -- after the cluster and the images were built. PLAN_ONLY exits
# before that line, so only a run of the real path could find it, and an independent review found it instead.
# The rates are this rehearsal's, not the registration's: a stub cell must reach the 100-completion tail floor
# in DURATION_MS, which the registered 0.2864 req/s does not in forty seconds.
SWEEP_UNDER_TEST="${SWEEP:-}"
if [ -n "$SWEEP_UNDER_TEST" ]; then
  [ -z "${ARMS:-}" ] || fail "ARMS and SWEEP are both set. A sweep's arms are built from SWEEP, and passing an arm list would rehearse the refusal instead of the path."
  ARMS_UNDER_TEST="R1"; _l=0
  for _ in $SWEEP_UNDER_TEST; do _l=$(( _l + 1 )); ARMS_UNDER_TEST="$ARMS_UNDER_TEST $(printf 'be%02d-shared' "$_l")"; done
  SWEEP_PREMIUM_RATE="${PREMIUM_RATE:-4}"
  SWEEP_SEEDS=$(seq 11 $(( 10 + ${REPS:-1} )) | tr '\n' ' ')
fi

# LADDER rehearses the capacity ladder instead of the frozen matrix, on the same cluster.
#
# It is the same script under test either way. What differs is the plan it builds -- rungs of different
# loads in a counterbalanced order, and one isolated-baseline cell at whichever rung it ends on -- and a
# rehearsal that could only drive the matrix would leave every line of that plan unexecuted until a card was
# paying for it, which is what this file exists to stop.
#
# A stub answers in milliseconds, so every rung MEETS the registered target and the ladder climbs to the
# top. That is the CONTINUE path and the baseline purchase, end to end. The STOP path cannot be reached with
# a stub that is never slow, and it is covered where it is decided: TestLadderStoppingRule in
# internal/bench, and the ladder-verdict exit code checked in hack/test/check-m5c-static.sh.
LADDER_UNDER_TEST="${LADDER:-}"
# LADDER_FORCE_STOP drives the REAL runner through the branch a free cluster cannot reach.
#
# A stub answers in milliseconds, so every rung meets the target and the ladder always climbs. The stopping
# branch therefore never executes here -- and the first paid ladder died in it: the runner read $? after an
# `if`, which is the if statement's status and not the command's, so a verdict that correctly said STOP and
# exited 10 arrived as 0 and was reported as an unscorable rung. The exit code had been pinned; the script's
# READING of it had not.
#
# The shim forwards every subcommand to the real binary and answers only ladder-verdict, so what runs is the
# real matrix, the real cells and the real evidence -- with one verdict replaced.
LADDER_FORCE_STOP="${LADDER_FORCE_STOP:-}"
# LADDER=default uses rungs solved offline against the real gen-trace for THIS rehearsal's trace length.
#
# They are not the pre-registration's rungs and must not be mistaken for them: those offer 4,655 premium
# requests over 505 seconds, which is eight minutes of stub per cell for no information. What these
# reproduce is the SHAPE the ladder's own refusals check -- the contender pinned at exactly 139 offers at
# both rungs while the premium count doubles, and a premium tail above the registered 500-sample floor. A
# rehearsal whose cells the evaluator would refuse is a rehearsal of a refusal.
if [ "$LADDER_UNDER_TEST" = default ]; then
  LADDER_UNDER_TEST="14.560234:0.18426137 26.350037:0.09098256"
  DURATION_MS="${LADDER_DURATION_MS:-60000}"
fi

# A recorder in place of the instance's S3 uploader, so the per-cell hook is EXERCISED rather than assumed.
#
# On the instance this hook copies each cell's raw file to the bucket the moment the cell completes, which
# is what stops a Spot interruption taking every cell before it. Unset it and the matrix behaves exactly as
# it did; that is deliberate and it is also how a hook quietly stops being called. This proves it is.
# It records WHICH FILES the hook could send, not only that it was called.
#
# The first version wrote one line per call naming the raw file, and that is the whole cell check: a hook
# that uploaded the raw file and nothing else passed it. Measured on the 2026-10-02 run's own bucket --
# `cells/` held 15 objects, every one a `raw-*.jsonl`, while the manifest, the trace, the port-forward log
# and every accumulating TSV existed only inside the end-of-run archive. An instance that went away mid-run
# left rows with nothing to place them against. So the recorder now lists what the real hook would copy,
# and the assertion below holds the per-cell set.
#
# $OUT is read from the environment because that is how the matrix passes it, and reading it here is what
# makes this stub exercise the same contract the instance's hook does.
cat > "$WORK/cell-hook" <<'HOOK'
#!/bin/bash
printf '%s %s %s\n' "$2" "$3" "$(basename "$1")" >> "$CELL_HOOK_LOG"
out="${OUT:-$(dirname "$1")}"
for f in "$out/raw-$2-$3.jsonl" "$out/trace-$2-$3.jsonl" "$out/manifest-$2-$3.yaml" \
         "$out/port-forward-$2-$3.log"; do
  [ -f "$f" ] && printf '%s %s %s\n' "$2" "$3" "$(basename "$f")" >> "$CELL_FILES_LOG"
done
for f in cell-environment.tsv cell-timings.tsv cell-judgements.tsv applied-values.tsv load-source.txt; do
  [ -f "$out/$f" ] && printf 'run - %s\n' "$f" >> "$CELL_FILES_LOG"
done
HOOK
chmod +x "$WORK/cell-hook"
# The pilot's evidence sidecar, recorded rather than uploaded: each call copies what it was handed, so the check
# below can see that live rows and a live gateway record left during the replay.
mkdir -p "$WORK/sidecar"
cat > "$WORK/sidecar-hook" <<'HOOK'
#!/bin/bash
# Kept per stage, by the run directory the files came from, so one stage's copies cannot stand in for the other's.
d="$(dirname "$0")/sidecar/$(basename "$(dirname "$1")")"
mkdir -p "$d" && cp "$1" "$2" "$d/"
HOOK
chmod +x "$WORK/sidecar-hook"
export CELL_HOOK_LOG="$WORK/cells-seen.txt"
: > "$CELL_HOOK_LOG"
export CELL_FILES_LOG="$WORK/cell-files-seen.txt"
: > "$CELL_FILES_LOG"

set +e
BH_FOR_MATRIX="$WORK/benchharness"
if [ -n "$LADDER_FORCE_STOP" ]; then
  cat > "$WORK/bh-shim" <<SHIM
#!/bin/bash
if [ "\$1" = ladder-verdict ]; then
  echo "LADDER: STOP"
  echo "forced by the rehearsal, to drive the runner's stopping branch" >&2
  exit 10
fi
exec "$WORK/benchharness" "\$@"
SHIM
  chmod +x "$WORK/bh-shim"
  BH_FOR_MATRIX="$WORK/bh-shim"
fi

if [ -n "$PILOT_UNDER_TEST" ]; then
  # Stage A, then stage B at the rate R that benchharness fit-pilot-rate fits on stage A's P blocks, as the paid
  # pilot does between its sessions. The frozen tuple fixes the prompts, caps and timeout; the trace length is not
  # frozen, so the rehearsal runs 20-second cells.
  pilot_rc=0
  PILOT_R=""
  # PILOT=D rehearses the admission diagnostic's stage D alone, under its own study (design page, "v25").
  pilot_stages="A B"; pilot_study=prospective-pilot-2026-10-08
  if [ "$PILOT_UNDER_TEST" = D ]; then pilot_stages=D; pilot_study=admission-diagnostic-2026-10-10; fi
  # PILOT=E rehearses v26's stage E, at its frozen seeds, which the matrix requires (design page, "v26").
  if [ "$PILOT_UNDER_TEST" = E ]; then pilot_stages=E; pilot_study=admission-frontier-2026-10-10; fi
  # PILOT=F rehearses v27's calibration stage F, one block at its frozen seed (design page, "v27").
  if [ "$PILOT_UNDER_TEST" = F ]; then pilot_stages=F; pilot_study=admission-length-calibration-2026-10-10; fi
  # PILOT=G rehearses C3's calibration stage G: stage F's cells under its own study, seed and contender rate.
  if [ "$PILOT_UNDER_TEST" = G ]; then pilot_stages=G; pilot_study=admission-headroom-calibration-2026-10-24; fi
  # PILOT=H rehearses C3's main study: stage H's three blocks one after another, as three sessions run them, each on
  # its own seed and block, scored together.
  if [ "$PILOT_UNDER_TEST" = H ]; then pilot_stages="H1 H2 H3"; pilot_study=admission-headroom-main-2026-10-25; fi
  for stage in $pilot_stages; do
    if [ "$stage" = B ]; then
      fit_args=()
      for b in 1 2 3; do fit_args+=(-cell "$OUT_DIR-A/raw-prospective-$b.jsonl:$OUT_DIR-A/gateway-record-prospective-$b.jsonl"); done
      fit=$("$WORK/benchharness" fit-pilot-rate "${fit_args[@]}" 2>&1) || { printf '%s\n' "$fit"; fail "R could not be fitted on stage A"; }
      printf '%s\n' "$fit"
      PILOT_R=$(printf '%s\n' "$fit" | sed -n 's/^R=\([0-9][0-9]*\)$/\1/p')
      [ -n "$PILOT_R" ] || fail "fit-pilot-rate printed no R"
      say "stage B runs the static arm at the fitted R=$PILOT_R"
    fi
    ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
        DEADLINE_EPOCH=$(( $(date +%s) + 7200 )) \
        GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$WORK/benchharness" \
        ENGINE_PIN_WAIVED=1 STUDY="$pilot_study" PILOT_STAGE="${stage%[123]}" PILOT_STATIC_RATE="$PILOT_R" \
        PILOT_BLOCK="$(case "$stage" in H?) echo "${stage#H}" ;; esac)" \
        MODEL_REVISION=aa8e72537993ba99e69dfaafa59ed015b17504d1 \
        REPS="$(case "$stage" in F | G | H?) echo 1 ;; *) echo 3 ;; esac)" SEEDS="$(case "$stage" in A) echo '301 302 303' ;; B) echo '311 312 313' ;; D) echo '321 322 323' ;; E) echo '861 862 863' ;; F) echo 871 ;; G) echo 891 ;; H1) echo 882 ;; H2) echo 892 ;; H3) echo 893 ;; esac)" \
        PREMIUM_RATE=9.25 PILOT_NOISY_RATE="$(case "$stage" in G | H?) echo 0.375 ;; *) echo 0.5 ;; esac)" PREMIUM_WEIGHT=1 PROBE_WEIGHT=0 DURATION_MS="${PILOT_DURATION_MS:-20000}" \
        PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 \
        PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 OUT="$OUT_DIR-$stage" \
        CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
        CELL_SIDECAR_HOOK="$WORK/sidecar-hook" PP_SIDECAR_INTERVAL_S=5 \
        bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix-$stage.log"
    pilot_rc=${PIPESTATUS[0]}
    [ "$pilot_rc" = 0 ] || break
  done
  cp "$WORK/matrix-${stage}.log" "$WORK/matrix.log"
  ( exit "$pilot_rc" )
elif [ -n "$MPSCAP_UNDER_TEST" ]; then
  # The registered load and three phases half an hour away, so nothing here runs out; the deadlines are tested in
  # hack/test/check-mps-capability-lib.sh, with seconds-away epochs.
  mpscap_end=$(( $(date +%s) + 1800 ))
  ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
      DEADLINE_EPOCH=$(( $(date +%s) + 3600 )) \
      GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$WORK/benchharness" \
      ENGINE_PIN_WAIVED=1 STUDY=mps-capability-2026-10-24 ARMS=mps REPS=1 \
      RATE=2 PREMIUM_WEIGHT=1 NOISY_WEIGHT=0.054 PROBE_WEIGHT=0 DURATION_MS=120000 \
      MPSCAP_PHASE1_END="$mpscap_end" MPSCAP_PHASE2_END="$mpscap_end" MPSCAP_PHASE3_END="$mpscap_end" \
      OUT="$OUT_DIR" CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
      bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix.log"
elif [ -n "$IV_UNDER_TEST" ]; then
  # No load and no DURATION_MS: the study refuses both, and each arm's trace length is its own.
  # Three serial arms, one of each engine mode, because the modes are what this path changes per cell; burst and
  # stagger differ only in trace length, and rehearsing them would cost an hour and cover nothing new.
  ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
      DEADLINE_EPOCH=$(( $(date +%s) + 3600 )) \
      GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$WORK/benchharness" \
      ENGINE_PIN_WAIVED=1 STUDY="$IV_STUDY" \
      REPS=1 ARMS="serial-log serial-nolog serial-async" OUT="$OUT_DIR" \
      CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
      bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix.log"
elif [ -n "$LADDER_UNDER_TEST" ]; then
  # RATE, ARMS, REPS and NOISY_WEIGHT are deliberately NOT passed: the script refuses a run that was given
  # both a ladder and a single load, and passing them here would rehearse a refusal instead of a ladder.
  ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
      DEADLINE_EPOCH=$(( $(date +%s) + 3600 )) \
      GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$BH_FOR_MATRIX" \
      ENGINE_PIN_WAIVED=1 \
      DURATION_MS="$DURATION_MS" PREMIUM_WEIGHT=1 PROBE_WEIGHT=0 \
      LADDER="$LADDER_UNDER_TEST" LADDER_STUDY="${LADDER_STUDY:-}" OUT="$OUT_DIR" \
      CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
      bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix.log"
elif [ -n "$SWEEP_UNDER_TEST" ]; then
  # RATE, NOISY_WEIGHT and ARMS are deliberately NOT passed: the runner refuses each of them beside a sweep.
  ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
      DEADLINE_EPOCH=$(( $(date +%s) + 3600 )) \
      GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$WORK/benchharness" \
      ENGINE_PIN_WAIVED=1 STUDY=tail-crossing-lc256-2026-10-04 \
      DURATION_MS="$DURATION_MS" PREMIUM_WEIGHT=1 PROBE_WEIGHT=0 \
      PREMIUM_RATE="$SWEEP_PREMIUM_RATE" SWEEP="$SWEEP_UNDER_TEST" SEEDS="$SWEEP_SEEDS" \
      REPS="${REPS:-1}" OUT="$OUT_DIR" \
      CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
      bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix.log"
elif [ -n "$BENCHMARK_CR" ]; then
  # The load is NOT passed here. Every one of RATE, the weights, REPS, ARMS, the prompt lengths and the
  # tokenizer revision is already exported from the compiled block, and passing any of them again would be
  # the second source the runner exists to refuse -- so a rehearsal that passed them would be rehearsing the
  # refusal rather than the path. DURATION_MS and STUDY come from the block too, having been given to
  # compile-plan as the two values the CR cannot carry.
  ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
      DEADLINE_EPOCH=$(( $(date +%s) + 3600 )) \
      GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$WORK/benchharness" \
      ENGINE_PIN_WAIVED=1 OUT="$OUT_DIR" \
      CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
      bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix.log"
else
  ( cd "$SRC" && PLATFORM=kind KCTX="$KCTX" GPU_NODE="$GPU_NODE" \
      DEADLINE_EPOCH=$(( $(date +%s) + 3600 )) \
      GATEWAY_BIN="$WORK/gateway" BENCHHARNESS_BIN="$WORK/benchharness" \
      RATE="$RATE" DURATION_MS="$DURATION_MS" ENGINE_PIN_WAIVED=1 \
      PREMIUM_WEIGHT=1 NOISY_WEIGHT=0.5 PROBE_WEIGHT=0 \
      REPS="${REPS:-1}" ARMS="$ARMS_UNDER_TEST" OUT="$OUT_DIR" \
      CELL_DONE_HOOK="$WORK/cell-hook" CELL_HOOK_LOG="$CELL_HOOK_LOG" \
      bash hack/m5c-matrix.sh ) 2>&1 | tee "$WORK/matrix.log"
fi
rc=${PIPESTATUS[0]}
set -e
[ "$rc" = "0" ] || { tail -25 "$WORK/matrix.log"; fail "the matrix exited $rc -- the log above is what it said"; }

# The instrument-validation path is checked on its own terms and ends here.
#
# The checks below this block are the sharing studies': two tenants, an R1 arm, readings. This study has none
# of them, and what it adds -- a per-arm engine and a per-cell engine log -- is checked from the files the
# matrix wrote, not from its exit status alone, because the matrix refusing nothing is what is under test.
# The capability cell is checked bar by bar from its journal, with the real classifier, and ends here.
#
# What kind can show: the plugin and the daemon read around a simulated advertisement of two, both engine Pods by
# UID, a replay of both tenants through the real path, and the diagnostics before cleanup. What it cannot: there is
# no MPS daemon behind the stub's pipe directory, so B3 must FAIL, and no nvidia-smi here, so B4 must be UNMEASURED.
# Either one passing would mean an instrument accepted a stand-in.
if [ -n "$MPSCAP_UNDER_TEST" ]; then
  say "check the capability cell's journal"
  journal="$OUT_DIR/mps-journal.jsonl"
  [ -s "$journal" ] || fail "the capability cell wrote no journal at $journal"
  "$WORK/benchharness" mps-capability-verdict --journal "$journal" >"$WORK/mpscap-verdict.txt" 2>&1 \
    || fail "the journal could not be read: $(cat "$WORK/mpscap-verdict.txt")"
  for want in "B0 pass" "B1 pass" "B2 pass" "B3 fail" "B4 unmeasured" "B5 pass"; do
    grep -qx "$want" "$WORK/mpscap-verdict.txt" || fail "the journal does not read '$want': $(grep '^B[0-5] ' "$WORK/mpscap-verdict.txt" | paste -sd';')"
  done
  grep -q '"bar":"B3".*CONTROL=no' "$journal" || fail "B3 failed for a reason other than the missing control socket: $(grep '"bar":"B3"' "$journal" | tail -1)"
  # The session writes launch_time_read and termination_confirmed; without them the run is INVALID, and that is right
  # for a matrix run on its own.
  head -1 "$WORK/mpscap-verdict.txt" | grep -qx "MPS: INVALID" || fail "a matrix run with no session facts read as $(head -1 "$WORK/mpscap-verdict.txt")"
  [ -s "$OUT_DIR/mpscap/diag/inventory.tsv" ] || fail "the diagnostics left no inventory"
  for need in describe-pods-m5c-a.txt describe-pods-m5c-b.txt events-all.json logs-nvidia-device-plugin-mps-plugin.txt logs-nvidia-mps-control-daemon.txt; do
    awk -F'\t' -v n="$need" '$1 == n && $2 == 0' "$OUT_DIR/mpscap/diag/inventory.tsv" | grep -q . \
      || fail "the diagnostics did not collect $need: $(grep "$need" "$OUT_DIR/mpscap/diag/inventory.tsv")"
  done
  grep -q '"name":"no_healthy_devices_event","value":false' "$journal" || fail "B2 recorded no refusal fact"
  cat "$WORK/mpscap-verdict.txt"
  say "REHEARSAL PASSED: the capability cell ran bar by bar on kind; B3 failed on the stub's missing socket and B4 was unmeasured with no nvidia-smi, as kind requires."
  exit 0
fi

if [ -n "$PILOT_UNDER_TEST" ]; then
  if [ "$PILOT_UNDER_TEST" = D ] || [ "$PILOT_UNDER_TEST" = E ] || [ "$PILOT_UNDER_TEST" = F ] || [ "$PILOT_UNDER_TEST" = G ] || [ "$PILOT_UNDER_TEST" = H ]; then
    st="$PILOT_UNDER_TEST"
    # Stage H's three sessions each hold one block, and each is checked as stage G's one block is.
    st_dirs="$OUT_DIR-$st"; [ "$st" != H ] || st_dirs="$OUT_DIR-H1 $OUT_DIR-H2 $OUT_DIR-H3"
    for d in $st_dirs; do
    say "check what stage $st's cells wrote in $(basename "$d")"
    st_arms=$(. "$ROOT/hack/lib/prospective-pilot.sh" && pp_stage_arms "$st" | grep -vx R1 | tr '\n' ' ') || fail "no arms for stage $st"
    st_reps="1 2 3"; case "$st" in F | G | H) st_reps=1 ;; esac
    cells="R1-1"; for a in $st_arms; do for r in $st_reps; do cells="$cells $a-$r"; done; done
    want_n=$(( 1 + $(echo $st_reps | wc -w) * $(echo $st_arms | wc -w) ))
    n_raw=$(find "$d" -maxdepth 1 -name 'raw-*-[0-9].jsonl' | wc -l)
    [ "$n_raw" = "$want_n" ] || fail "stage $st holds $n_raw raw files, not R1 once and [$st_arms] in $(echo $st_reps | wc -w) block(s)"
    for cell in $cells; do
      arm=${cell%-*}; rep=${cell##*-}
      for need in "raw-$cell.jsonl" "step-log-$cell.jsonl" "gateway-record-$cell.jsonl" "engine-samples-$cell.tsv"; do
        [ -s "$d/$need" ] || fail "stage $st cell $cell: no $need"
      done
      # Every cell eligible, not merely scored: an inconclusive verdict over ineligible cells is a broken capture
      # that the verdict's prefix alone accepted (v26 review, C38).
      [ ! -e "$d/ineligible-$cell.txt" ] || fail "stage $st cell $cell is ineligible: $(cat "$d/ineligible-$cell.txt")"
      grep -q 'fence-' "$d/step-log-$cell.jsonl" || fail "stage $st cell $cell: the fence is not in the step log"
      # Each arm decided every contender through its own mode, and no other.
      case "$arm" in
        hold | hold-cap | hold-cap-*) grep -q '"reason":"serial_prefill_' "$d/gateway-record-$cell.jsonl" \
          || fail "stage $st cell $cell: no serial-prefill decision in its gateway record" ;;
        fixed-* | fixedS-* | sizeaware-*) grep -q '"reason":"fixed_spacing_' "$d/gateway-record-$cell.jsonl" \
          || fail "stage $st cell $cell: no fixed-spacing decision in its gateway record" ;;
        *) ! grep -qE '"reason":"(serial_prefill|fixed_spacing)_' "$d/gateway-record-$cell.jsonl" \
          || fail "stage $st cell $cell: a held decision in an arm without a hold" ;;
      esac
      # The cap is checked cell by cell, through the cell's own index, not as one record somewhere in the arm
      # (v26 review, C40).
      idx=$(awk -F'\t' -v a="$arm" -v r="$rep" '$2 == a && $3 == r {print $1}' "$d/cell-timings.tsv")
      [ -n "$idx" ] || fail "stage $st cell $cell: not in cell-timings.tsv"
      cap_seen=$(awk -F'\t' -v i="$idx" '$1 == i && $4 == "process"' "$d/applied-values.tsv" | grep -c "long_prefill_token_threshold': 384" || true)
      want_cap=$(. "$ROOT/hack/lib/prospective-pilot.sh" && pp_arm_prefill_cap "$arm") || fail "no cap registered for $arm"
      if [ "$want_cap" = 384 ]; then [ "$cap_seen" -ge 1 ] || fail "stage $st cell $cell: its engine did not report the 384 prefill cap"
      else [ "$cap_seen" = 0 ] || fail "stage $st cell $cell: an engine without the cap reported it"; fi
    done
    done
    if [ "$st" = H ]; then
      # Scored as the purchase will be, the three sessions together. The 20-second traces are not the frozen ones, so
      # each cell's provenance line fails by design; every other validity line must hold.
      verdict=$(python3 "$ROOT/hack/prospective-pilot/pilot_report.py" headroom-main $st_dirs | python3 -c '
import json, sys
v = json.load(sys.stdin)
bad = [x["line"] + " " + str(x["value"])[:80] for x in v["validity"] if x["state"] != "holds" and not x["line"].endswith("is the registered cell")]
if bad:
    print("validity failed beyond provenance, %d line(s): " % len(bad) + "; ".join(bad))
    sys.exit(1)
print(v["verdict"][:200] + " | size-aware: " + v["size_aware"][:80] + " | cap-only: " + v["cap_only"][:80])') || fail "stage $st: $verdict"
    elif [ "$st" = D ]; then
      verdict=$(python3 "$ROOT/hack/prospective-pilot/pilot_report.py" diagnostic "$d" | python3 -c 'import json,sys; print(json.load(sys.stdin)["verdict"])') \
        || fail "the report could not score the diagnostic"
      case "$verdict" in "observed on these traces"* | "not met: "* | "inconclusive: "*) ;; *) fail "the diagnostic's verdict is not one of the three: $verdict" ;; esac
    else
      sc=$(case "$st" in F) echo calibration ;; G) echo headroom ;; *) echo frontier ;; esac)
      # The rehearsal's 20-second traces are not the frozen ones, so each cell's provenance line fails by design;
      # every other validity line must hold, or the purchase would be inconclusive for an apparatus reason.
      verdict=$(python3 "$ROOT/hack/prospective-pilot/pilot_report.py" "$sc" "$d" | python3 -c '
import json, sys
v = json.load(sys.stdin)
bad = [x["line"] + " " + str(x["value"])[:80] for x in v["validity"] if x["state"] != "holds" and not x["line"].endswith("is the registered cell")]
if bad:
    # Every line and their count, since a list cut at six showed three failing cells where there were six.
    print("validity failed beyond provenance, %d line(s): " % len(bad) + "; ".join(bad))
    sys.exit(1)
print(v["verdict"][:200])') || fail "stage $st: $verdict"
    fi
    say "the stub's verdict, which says nothing about the card: $verdict"
    say "STAGE $st REHEARSAL: R1 once and [$st_arms] in $(echo $st_reps | wc -w) block(s) per session, $(echo $st_dirs | wc -w) session(s), each arm's mode and cap cell by cell, every cell eligible, scored"
    exit 0
  fi
  say "check what the pilot's cells wrote"
  for stage in A B; do
    d="$OUT_DIR-$stage"
    [ -s "$d/calibration.txt" ] || fail "stage $stage: no calibration record"
    [ -s "$d/phases.tsv" ] && [ -s "$d/cell-uploads.tsv" ] || fail "stage $stage: no phase or upload timing record"
    # The stage's arms crossed with blocks 1 to 3, not the raw files that happen to exist: a cell the matrix never
    # ran has no file to check, so a loop over files passed with an arm or a block missing (review of 60f3674).
    stage_arms=$(. "$ROOT/hack/lib/prospective-pilot.sh" && pp_stage_arms "$stage") || fail "no arms for stage $stage"
    n_raw=$(find "$d" -maxdepth 1 -name 'raw-*-[0-9].jsonl' ! -name 'raw-warmup-*' | wc -l)
    [ "$n_raw" = $(( $(printf '%s\n' $stage_arms | wc -l) * 3 )) ] || fail "stage $stage holds $n_raw raw files for arms [$stage_arms] x 3 blocks"
    for cell in $(for a in $stage_arms; do printf '%s-1 %s-2 %s-3 ' "$a" "$a" "$a"; done); do
      [ -s "$d/raw-$cell.jsonl" ] || fail "stage $stage cell $cell: no raw rows"
      # The sidecar ran during the replay: at a 5 s interval a 20 s replay uploads at least twice, every time
      # successfully, and the live rows it carried are this cell's.
      n_up=$(awk -F'\t' -v c="$cell" '$1 == c && $5 == 0' "$d/sidecar-uploads.tsv" 2>/dev/null | wc -l)
      [ "$n_up" -ge 2 ] || fail "stage $stage cell $cell: $n_up successful sidecar upload(s) during its replay"
      [ -s "$WORK/sidecar/$(basename "$d")/live-raw-$cell.jsonl" ] && [ -s "$WORK/sidecar/$(basename "$d")/live-gateway-record-$cell.jsonl" ] \
        || fail "stage $stage cell $cell: the sidecar never carried its live rows and gateway record"
      for need in "step-log-$cell.jsonl" "engine-log-$cell.txt" "gateway-record-$cell.jsonl" "raw-$cell.jsonl.sender.json"; do
        [ -s "$d/$need" ] || fail "stage $stage cell $cell: no $need"
      done
      [ ! -e "$d/ineligible-$cell.txt" ] || fail "stage $stage cell $cell is ineligible: $(cat "$d/ineligible-$cell.txt")"
      python3 "$ROOT/hack/prospective-pilot/pilot_evidence.py" terminal "$d/step-log-$cell.jsonl" \
        || fail "stage $stage cell $cell: the step log is not complete"
      grep -q '"ev":"arrive"' "$d/gateway-record-$cell.jsonl" && grep -q '"ev":"done"' "$d/gateway-record-$cell.jsonl" \
        || fail "stage $stage cell $cell: the gateway record lacks arrive or done lines"
      if [ "$stage $cell" = "$PILOT_STOP_CELL" ]; then
        ! grep -q 'fence-' "$d/step-log-$cell.jsonl" || fail "stage $stage cell $cell: the stub was told to stop its step log and the fence is in it"
      else
        grep -q 'fence-' "$d/step-log-$cell.jsonl" || fail "stage $stage cell $cell: the fence is not in the step log"
      fi
    done
  done
  # The deleted record: both lines of one request, after the run, as a lost record would look.
  read -r del_stage del_cell <<<"$PILOT_DELETE_CELL"
  del_rec="$OUT_DIR-$del_stage/gateway-record-$del_cell.jsonl"
  # sed quits at its first match rather than feeding head, whose early close is a SIGPIPE that pipefail turns into
  # a failed rehearsal once the record is long enough (review of 547434d).
  del_id=$(sed -n 's/.*"ev":"done","requestId":"\([^"]*\)".*/\1/p;T;q' "$del_rec")
  [ -n "$del_id" ] || fail "no done line to delete in $del_rec"
  grep -v "\"requestId\":\"$del_id\"" "$del_rec" > "$del_rec.tmp" && mv "$del_rec.tmp" "$del_rec"
  # The report must mark exactly the two injected cells ineligible, for their own reasons, and the formulas must
  # then be unavailable.
  python3 - "$ROOT/hack/prospective-pilot" "$OUT_DIR-A" "$OUT_DIR-B" "$PILOT_STOP_CELL" "$PILOT_DELETE_CELL" <<'PY' || fail "the report did not mark the injected arms as registered"
import sys
sys.path.insert(0, sys.argv[1])
import pilot_report as pr
dirs = {"A": sys.argv[2], "B": sys.argv[3]}
want = {tuple(sys.argv[4].split()): "fence", tuple(sys.argv[5].split()): "no gateway record"}
bad = {}
for st, d in dirs.items():
    rep = pr.stage_report(d, st)
    assert not rep["missing_cells"], rep["missing_cells"]
    for c in rep["cells"]:
        if not c["eligible"]:
            bad[(st, "%s-%d" % (c["arm"], c["rep"]))] = c["problems"]
assert set(bad) == set(want), "ineligible: %s, want %s" % (bad, list(want))
for k, why in want.items():
    assert any(why in p for p in bad[k]), "%s ineligible for %s, want %r" % (k, bad[k], why)
f = pr.formulas(dirs["A"], dirs["B"])
assert not f["available"], f
print("injected: %s" % {k: v for k, v in bad.items()})
PY
  say "PILOT REHEARSAL: both stages, every other cell captured complete, fenced, calibrated and timed; the stopped step log and the deleted record each made their arm ineligible, and the formulas unavailable"
  exit 0
fi
if [ -n "$IV_UNDER_TEST" ]; then
  say "check what the instrument-validation cells wrote"
  for arm in serial-log serial-nolog serial-async; do
    log="$OUT_DIR/engine-log-$arm-1.txt"
    [ -s "$log" ] || fail "$arm: no engine log at $log"
    n=$(awk 'index($0, "Iteration(") {c++} END {print c+0}' "$log")
    proc=$(awk -F'\t' -v a="$arm" '$2 == a && $4 == "process" {print $6}' "$OUT_DIR/applied-values.tsv")
    case "$arm" in
      serial-log)
        [ "$n" -gt 0 ] || fail "$arm: its engine log holds no Iteration( line"
        python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import iterlog; iterlog.check_indices(iterlog.parse(open(sys.argv[2])))' \
          "$ROOT/hack/tail-crossing-model" "$log" || fail "$arm: the evaluator refused its engine log"
        ;;
      *) [ "$n" = 0 ] || fail "$arm: its engine log holds $n Iteration( line(s)" ;;
    esac
    case "$arm:$proc" in
      serial-log:*"'async_scheduling': False"*"'enable_logging_iteration_details': True"*) ;;
      serial-nolog:*"'async_scheduling': False"*) case "$proc" in *enable_logging_iteration_details*) fail "$arm: $proc" ;; esac ;;
      serial-async:*"non-default args:"*) case "$proc" in *async_scheduling*|*enable_logging_iteration_details*) fail "$arm: $proc" ;; esac ;;
      *) fail "$arm: the recorded process line does not show the arm's engine: ${proc:-nothing}" ;;
    esac
    [ -s "$OUT_DIR/raw-$arm-1.jsonl" ] || fail "$arm: no raw rows"
    if [ "$IV_UNDER_TEST" = 3 ] || [ "$IV_UNDER_TEST" = 4 ]; then
      case "$proc" in
        *"'revision': '"*"'tokenizer_revision': '"*) ;;
        *) fail "$arm: session 3 pins the revision and the recorded process line does not report it: ${proc:-nothing}" ;;
      esac
    fi
    if [ "$IV_UNDER_TEST" = 2 ] || [ "$IV_UNDER_TEST" = 3 ] || [ "$IV_UNDER_TEST" = 4 ]; then
      # Session 2's warm-up, read by the evaluator's own functions: W on the verification requests, and the boundary
      # that separates warm-up iterations from measured ones in a logged cell.
      [ -s "$OUT_DIR/raw-warmup-$arm-1.jsonl" ] || fail "$arm: no warm-up rows"
      [ -s "$OUT_DIR/warmup-boundary-$arm-1.txt" ] || fail "$arm: no warm-up boundary"
      python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import instrument_gates as g
g.check_warmup(sys.argv[2], sys.argv[3], 1)
if sys.argv[3].endswith("-log"):
    m = g.measured_iters(sys.argv[2], sys.argv[3], 1, True)
    print("measured iterations after the boundary:", len(m))' "$ROOT/hack/tail-crossing-model" "$OUT_DIR" "$arm" \
        || fail "$arm: the evaluator refused its warm-up or boundary"
    fi
    say "  $arm: engine log with $n iteration line(s); process line ${proc:0:120}"
  done
  say "REHEARSAL PASSED: the instrument-validation study ran serial-log, serial-nolog and serial-async end to end, each on its own engine."
  say "What this did NOT cover: the burst and stagger arms' lengths, any number, and real vLLM's own output."
  exit 0
fi

# ---------------------------------------------------------------- what the run must have produced
#
# The expectation is ARMS x REPS, and it is built BEFORE looking at the directory.
#
# The first version of this section listed four arm names and repetition 1, and the per-cell check derived
# what it expected from `ls raw-*.jsonl` -- so a run that silently produced no second repetition had no
# repetition-2 files AND no repetition-2 callbacks, both sides shrank together, and the comparison passed.
# A check whose expectation comes from the thing it is checking cannot fail. The arms come from ARMS for the
# same reason: the next paid run is three arms, and a rehearsal that can only rehearse four is not
# rehearsing it.
say "check what the matrix wrote"
want_cells=""
# tenants_in is defined HERE, above every caller.
#
# It used to sit two hundred lines below the forced-STOP branch that now calls it, which in bash is not a
# forward declaration -- it is "tenants_in: command not found" and a failed assertion that looks like a
# failed run. The same shape cost a paid session earlier today, in the wrapper, where a refusal was placed
# above the definition of fail().
# R1 IS THE POINT OF THIS CHECK. It is the isolated baseline, so its trace must carry the premium tenant and
# nothing else -- gen-trace filters the contender out of the same trace when the arm is R1. A run whose R1
# carried the contender would be measuring the contended case and dividing by it.
tenants_in() {
  python3 -c "
import json,sys,collections
c=collections.Counter()
for line in open(sys.argv[1]):
    c[json.loads(line).get('tenant','?')]+=1
print(' '.join(sorted(c)))
" "$1"
}

if [ -n "$LADDER_FORCE_STOP" ]; then
  # The forced verdict says STOP at the FIRST rung, so the run must be exactly three cells: the rung's two
  # topologies and the isolated baseline bought at that rung. Nothing above it may exist.
  #
  # This is the assertion the first paid ladder needed and did not have. It ran the two cells of rung 1, got
  # a correct STOP, misread the exit code and ended the session reporting the rung unscorable.
  for want in rung01-shared rung01-timeSlicing rung01-R1; do
    [ -s "$OUT_DIR/raw-$want-1.jsonl" ] \
      || fail "a forced STOP at rung 1 must leave $want measured; the runner did not act on the stopping verdict"
  done
  if compgen -G "$OUT_DIR/raw-rung02-"'*.jsonl' >/dev/null; then
    fail "the runner climbed past a rung it was told to stop at: $(cd "$OUT_DIR" && ls raw-rung02-*.jsonl | tr '\n' ' ')"
  fi
  grep -q "which is the registered stopping point" "$WORK/matrix.log" \
    || fail "the runner stopped without saying it was the registered rule; on a paid run that message is the only thing distinguishing a stop from a failure"
  grep -q "could not score rung" "$WORK/matrix.log" \
    && fail "the runner read the stopping verdict as an unscorable rung -- which is exactly the defect that ended the first paid ladder"
  # THE ASSERTIONS THAT ARE NOT ABOUT STOPPING RUN HERE TOO.
  #
  # This branch used to exit before them, so breaking the baseline's tenant filter or the per-cell handover
  # SPECIFICALLY on the stopping path left this mode green -- and the stopping path is the one a real ladder
  # takes at its last rung, which is where the baseline is bought. A review pointed that out; the exit is
  # now after them rather than before.
  r1_tenants=$(tenants_in "$OUT_DIR/raw-rung01-R1-1.jsonl")
  [ "$r1_tenants" = "premium-1" ] \
    || fail "the baseline bought at the stopping rung carries tenants [$r1_tenants] and must carry only premium-1"
  seen_cells=$(sort "$CELL_HOOK_LOG" 2>/dev/null || true)
  for want in rung01-shared rung01-timeSlicing rung01-R1; do
    printf '%s' "$seen_cells" | grep -q "^$want 1 raw-$want-1.jsonl$" \
      || fail "the per-cell hook never saw $want. On the instance that hook is what puts each cell in the bucket while the card is still running, and the stopping path is where the last cell of a real ladder is bought"
  done
  say "  the baseline carries only premium-1, and all three cells were handed over as they completed"
  say "REHEARSAL PASSED: a STOP verdict stopped the ladder at rung 1 and bought its baseline there, and nothing above it ran."
  exit 0
fi
if [ -n "$LADDER_UNDER_TEST" ]; then
  # Derived from the LADDER SPEC, not from the files, for the reason the comment above gives. The order is
  # derived too: odd rungs run the control first and even rungs the split, and a rehearsal that accepted any
  # order would let the counterbalance -- the one thing this design buys over the frozen matrix -- silently
  # stop happening.
  want_order=""
  reh_rung=0
  reh_first=0
  reh_last=0
  for entry in $LADDER_UNDER_TEST; do
    reh_rung=$(( reh_rung + 1 ))
    # A skipped rung holds its position and buys nothing, so it is neither expected nor counted as the
    # first or last purchase. This loop counted positions, so a skip-led ladder -- which is what a
    # repetition of rungs 2 and 3 is -- demanded rung-1 files that were deliberately not bought.
    [ "$entry" != skip ] || continue
    [ "$reh_first" != 0 ] || reh_first=$reh_rung
    reh_last=$reh_rung
    if [ $(( reh_rung % 2 )) -eq 1 ]; then reh_order="shared timeSlicing"; else reh_order="timeSlicing shared"; fi
    for reh_topology in $reh_order; do
      reh_label=$(printf 'rung%02d-%s' "$reh_rung" "$reh_topology")
      [ -s "$OUT_DIR/raw-$reh_label-1.jsonl" ] \
        || fail "no raw evidence for $reh_label. The ladder reported success, so this is a cell that ran and wrote nothing"
      want_cells="$want_cells$reh_label 1 raw-$reh_label-1.jsonl
"
      want_order="$want_order$reh_label
"
    done
  done
  # And the isolated baseline, once, at the rung the ladder ended on. With a stub every rung meets the
  # target, so the ladder climbs to the top and the baseline belongs to the last rung.
  [ "$reh_last" != 0 ] || fail "the ladder under test buys no rung at all; every entry is skip"
  LADDER_TOP_LABEL=$(printf 'rung%02d-R1' "$reh_last")
  [ -s "$OUT_DIR/raw-$LADDER_TOP_LABEL-1.jsonl" ] \
    || fail "the ladder climbed every rung and never bought its isolated baseline. Without it, 'the split ran out of capacity' and 'one engine ran out of capacity' are the same observation"
  want_cells="$want_cells$LADDER_TOP_LABEL 1 raw-$LADDER_TOP_LABEL-1.jsonl
"
  want_order="$want_order$LADDER_TOP_LABEL
"
  got_order=$(grep -oE 'cell [0-9]+/[0-9]+: rung[0-9]+-[A-Za-z0-9]+' "$WORK/matrix.log" | sed 's/.*: //')
  [ "$(printf '%s' "$want_order")" = "$got_order" ] \
    || fail "the ladder did not run its cells in the counterbalanced order.
  wanted: $(printf '%s' "$want_order" | tr '\n' ';')
  ran:    $(printf '%s' "$got_order" | tr '\n' ';')"
  say "  the rungs alternated which topology went first, which is the counterbalance"
else
  for arm in $ARMS_UNDER_TEST; do
    for rep in $(seq 1 "${REPS:-1}"); do
      # An arm that was REFUSED and recorded is allowed to have no evidence. Only that arm.
      #
      # This rehearsal has no MPS control daemon, so the mps arm cannot become a real MPS client and the
      # matrix refuses it as a registered outcome -- reading 4c. Demanding a raw file from it therefore
      # failed a rehearsal that behaved correctly, which it had been doing since the CONTROL=no check
      # arrived without a rehearsal of its own.
      #
      # The exemption is narrow on purpose: it requires the refusal FILE the report reads, so an arm that
      # silently wrote nothing still fails. Waiving the check for a name would be the false green this
      # suite exists to catch.
      if [ -s "$OUT_DIR/refused-$arm.txt" ]; then
        say "  $arm was refused and recorded, so no raw evidence is expected from it"
        continue
      fi
      [ -s "$OUT_DIR/raw-$arm-$rep.jsonl" ] \
        || fail "no raw evidence for $arm repetition $rep, and no refused-$arm.txt either. The matrix reported success, so this is a cell that ran and wrote nothing"
      want_cells="$want_cells$arm $rep raw-$arm-$rep.jsonl
"
    done
  done
fi
want_cells=$(printf '%s' "$want_cells" | sort)
# And nothing EXTRA: a file for an arm or repetition nobody asked for is a run that is not the one requested.
got_files=$(for f in "$OUT_DIR"/raw-*.jsonl; do
  b=$(basename "$f" .jsonl); b=${b#raw-}
  printf '%s %s %s\n' "${b%-*}" "${b##*-}" "$(basename "$f")"
done | sort)
[ "$want_cells" = "$got_files" ] \
  || fail "the evidence on disk is not ARMS x REPS.
  wanted: $(printf '%s' "$want_cells" | tr '\n' ';')
  found:  $(printf '%s' "$got_files" | tr '\n' ';')"

# EVERY repetition, not the first. A repetition replayed from a different trace is a defect the runner
# guards against elsewhere, and a rehearsal that only ever looked at repetition 1 was taking the guard's
# word for it rather than checking the evidence.
if [ -n "$LADDER_UNDER_TEST" ]; then
  # The ladder's baseline is called rung04-R1, and gen-trace's contender filter used to ask `arm == "R1"` --
  # a literal that would have looked straight past it and produced a "baseline" carrying the contender.
  # bench.IsIsolatedBaseline is what fixed that, and this is the cell that proves it on real evidence.
  r1_tenants=$(tenants_in "$OUT_DIR/raw-$LADDER_TOP_LABEL-1.jsonl")
  [ "$r1_tenants" = "premium-1" ] \
    || fail "the ladder's baseline $LADDER_TOP_LABEL carries tenants [$r1_tenants] and must carry only premium-1. A baseline that includes the contender is the contended case wearing the baseline's name"
  say "  the ladder's baseline carries only premium-1, under a name that is not the literal R1"
else
  for rep in $(seq 1 "${REPS:-1}"); do
    r1_tenants=$(tenants_in "$OUT_DIR/raw-R1-$rep.jsonl")
    [ "$r1_tenants" = "premium-1" ] \
      || fail "the R1 arm's repetition $rep carries tenants [$r1_tenants] and must carry only premium-1. R1 is the isolated baseline both bars divide by, and one that includes the contender is the contended case wearing the baseline's name"
  done
  say "  R1 carries only premium-1, in every repetition"
fi

# EVERY cell must have been handed over, and the check compares WHICH ONES rather than how many.
#
# The first version of this compared totals only, so four callbacks for R1 and none for the other three
# would have passed -- a check for "once per cell" that could not tell one cell from another. The hook is
# handed (file, arm, repetition), so the multiset of those triples is what has to match the files on disk.
seen_cells=$(sort "$CELL_HOOK_LOG" 2>/dev/null || true)
if [ "$want_cells" != "$seen_cells" ]; then
  fail "the per-cell hook did not see exactly the cells that were written. On the instance that hook is what
  puts each cell in the bucket while the card is still running, so a cell it does not see is a cell an
  interruption takes with it.
  expected: $(printf '%s' "$want_cells" | tr '\n' ';')
  seen:     $(printf '%s' "$seen_cells" | tr '\n' ';')"
fi
say "  every cell was handed over as it completed, by (arm, repetition): $(printf '%s' "$seen_cells" | tr '\n' ';')"

# AND EACH HANDOVER CARRIED THE CELL, not just its rows.
#
# A raw file alone cannot be placed after the instance is gone: nothing says what load produced it, nothing
# records the card it ran on, and nothing can check it against the trace it replayed. This asserts the four
# per-cell artefacts were all present and visible to the hook at the moment it fired, which is the property
# the instance's uploader depends on -- it copies what exists when it is called.
#
# Derived from the cells the hook actually saw rather than from a list, for the reason want_cells is: a
# hard-coded set cannot rehearse a run with different arms, and a set derived from the files being checked
# cannot fail.
missing_artefacts=""
while read -r f_arm f_rep _; do
  [ -n "$f_arm" ] || continue
  for want in "raw-$f_arm-$f_rep.jsonl" "trace-$f_arm-$f_rep.jsonl" \
              "manifest-$f_arm-$f_rep.yaml" "port-forward-$f_arm-$f_rep.log"; do
    grep -qx "$f_arm $f_rep $want" "$CELL_FILES_LOG" \
      || missing_artefacts="$missing_artefacts $want"
  done
done <<EOF
$seen_cells
EOF
[ -z "$missing_artefacts" ] || fail "the per-cell handover did not carry everything the cell is made of:$missing_artefacts.
  On the instance the hook copies what exists when it fires, so a file absent here is a file a Spot
  interruption takes with the card -- and rows whose manifest and trace are gone cannot be placed."
# The run-wide records travel too: they are rewritten as the run proceeds and the copy that matters is the
# last one that got off the machine.
for want in cell-timings.tsv cell-judgements.tsv load-source.txt; do
  grep -qx "run - $want" "$CELL_FILES_LOG" \
    || fail "$want was never present when a cell completed, so no interrupted run would carry it. It is written per cell precisely so an interruption cannot take it."
done
say "  and each handover carried its manifest, trace and port-forward log, with the run records beside them"

# Every manifest the run wrote names its gateway by content, one binary and the pinned base (issue 323).
# Only a run reaches the measured gen-trace calls, so this is the one place their flags are checked executing.
want_base=$(sed -n 's/^GW_BASE="\(.*\)"$/\1/p' hack/m5c-matrix.sh)
[ -n "$want_base" ] || fail "hack/m5c-matrix.sh defines no GW_BASE, so the gateway's base cannot be checked"
gw_ids=$(for m in "$OUT_DIR"/manifest-*.yaml "$OUT_DIR"/warmup-manifest-*.yaml; do
  [ -f "$m" ] || continue
  printf '%s %s\n' "$(sed -n 's/^gatewayBinarySHA256: //p' "$m")" "$(sed -n 's/^gatewayBase: //p' "$m")"
done | sort | uniq -c)
[ "$(printf '%s\n' "$gw_ids" | grep -c .)" = 1 ] \
  && printf '%s\n' "$gw_ids" | grep -qE "^ *[0-9]+ [0-9a-f]{64} ${want_base//./\\.}$" \
  || fail "the run's manifests do not all name one gateway binary on $want_base:
$gw_ids"
say "  and every manifest names the gateway by its binary hash and the pinned base: $(printf '%s' "$gw_ids" | awk '{print $1" manifest(s), "substr($2,1,12)}')"

# The contended cell these two checks read: the matrix's `shared` arm, or the ladder's first rung.
if [ -n "$LADDER_UNDER_TEST" ]; then
  # The FIRST rung this ladder bought, which is not rung 1 when the ladder is skip-led.
  CONTENDED_CELL="raw-$(printf 'rung%02d' "$reh_first")-shared-1.jsonl"
elif [ -n "$SWEEP_UNDER_TEST" ]; then
  CONTENDED_CELL="raw-be01-shared-1.jsonl"
else
  CONTENDED_CELL="raw-shared-1.jsonl"
fi
shared_tenants=$(python3 -c "
import json,sys,collections
c=collections.Counter()
for line in open(sys.argv[1]):
    c[json.loads(line).get('tenant','?')]+=1
print(' '.join(sorted(c)))
" "$OUT_DIR/$CONTENDED_CELL")
[ "$shared_tenants" = "premium-1 standard-noisy" ] \
  || fail "the shared arm's evidence carries [$shared_tenants]; it must carry both tenants and no others, or the trace is not the one this study registered"
say "  shared carries both tenants and no unauthenticated third"

# Nothing may have been refused on credentials. This is the defect spot-run.sh has recorded three times.
refused=$(python3 -c "
import json,sys
n=0
for line in open(sys.argv[1]):
    d=json.loads(line)
    if d.get('status') in (401,403) or d.get('httpStatus') in (401,403): n+=1
print(n)
" "$OUT_DIR/$CONTENDED_CELL")
[ "$refused" = "0" ] \
  || fail "$refused requests were refused on credentials. Every tenant the trace sends must have a key, and this is the fourth time that has not been true"
say "  no request was refused on credentials"

# ---------------------------------------------------------------- and the readings must run
say "evaluate the pre-registered readings over the evidence the matrix wrote"
args=()
for f in "$OUT_DIR"/raw-*.jsonl; do args+=(--raw "$f"); done

if [ -n "$SWEEP_UNDER_TEST" ]; then
  # The tail-crossing studies have no implemented readings yet -- the pooled estimand is the registration's
  # precondition 5 -- so what is asserted is that the report READS the sweep's evidence: every level is a
  # row, the per-repetition pairing holds, and nothing is refused. Then the engine-metrics files, which only
  # a real cell writes.
  set +e
  go run ./cmd/benchharness report "${args[@]}" > "$WORK/report.txt" 2>"$WORK/report.err"
  report_rc=$?
  set -e
  [ "$report_rc" = "0" ] || { tail -20 "$WORK/report.txt"; cat "$WORK/report.err"; fail "the report exited $report_rc over the sweep's own evidence"; }
  for arm in $ARMS_UNDER_TEST; do
    grep -qE "^ *$arm " "$WORK/report.txt" || { cat "$WORK/report.txt"; fail "the report has no row for $arm"; }
  done
  # The readings block, with every level read rather than refused: a stub's tail is short and uncensored,
  # so a refusal here means the instrument, not the evidence.
  grep -q "TAIL-CROSSING READINGS (tail-crossing-lc256-2026-10-04)" "$WORK/report.txt" \
    || { tail -20 "$WORK/report.txt"; fail "the report printed no tail-crossing readings over the sweep's own evidence"; }
  if sed -n '/TAIL-CROSSING READINGS/,$p' "$WORK/report.txt" | grep -q 'NOT READ'; then
    sed -n '/TAIL-CROSSING READINGS/,$p' "$WORK/report.txt"
    fail "a level of the rehearsal's own sweep was not read"
  fi
  sed -n '/TAIL-CROSSING READINGS/,$p' "$WORK/report.txt" | sed 's/^/  /'
  # Every phase a .prom, and the stub's completed-request counter higher after the replay than before it:
  # the pair a real cell's decomposition is computed from, read the way the analysis will read it.
  for arm in $ARMS_UNDER_TEST; do
    for rep in $(seq 1 "${REPS:-1}"); do
      for phase in before after; do
        f="$OUT_DIR/engine-metrics-$arm-$rep-$phase.prom"
        [ -f "$f" ] || fail "cell $arm rep $rep has no $phase .prom: $(cat "$OUT_DIR/engine-metrics-$arm-$rep-$phase.err" 2>/dev/null | head -3 | tr '\n' ' ')"
      done
      b=$(awk '$1 == "vllm:request_success_total" {print $2}' "$OUT_DIR/engine-metrics-$arm-$rep-before.prom")
      a=$(awk '$1 == "vllm:request_success_total" {print $2}' "$OUT_DIR/engine-metrics-$arm-$rep-after.prom")
      raw=$(wc -l < "$OUT_DIR/raw-$arm-$rep.jsonl")
      { [ -n "$b" ] && [ -n "$a" ] && [ "$a" -gt "$b" ]; } \
        || fail "cell $arm rep $rep: the engine's counter read ${b:-absent} before and ${a:-absent} after a replay of $raw rows"
      say "  $arm rep $rep: engine counter $b -> $a across a replay of $raw rows"
    done
  done
  grep -q '^sweep: ' "$OUT_DIR/load-source.txt" || fail "load-source.txt does not record the sweep"
  say "REHEARSAL PASSED: the real script ran a sweep of [$ARMS_UNDER_TEST] end to end, the report read it, and every cell phase left an engine-metrics file."
  say "What this did NOT cover: every number, and whether the stub's /metrics resembles vLLM's -- the files above say what it answered."
  exit 0
fi
if [ -n "$LADDER_UNDER_TEST" ]; then
  # The ladder's readings are its own, and what a stub produces is knowable in advance: it answers in
  # milliseconds, so every rung meets the target, no bracket is closed, and the registered outcome is L6 --
  # a lower bound on both topologies and explicitly not an extrapolation.
  #
  # Asserting the ANSWER here is safe in a way it is not for the sharing matrix, because this is not a
  # measurement. It is the one reading a cluster with no card can legitimately produce, and if the ladder
  # produced any other one over this evidence the instrument is not doing what the pre-registration says.
  set +e
  go run ./cmd/benchharness report "${args[@]}" > "$WORK/report.txt" 2>"$WORK/report.err"
  report_rc=$?
  set -e
  [ "$report_rc" = "0" ] || { tail -20 "$WORK/report.txt"; cat "$WORK/report.err"; fail "the ladder report exited $report_rc over its own evidence"; }
  grep -q "CAPACITY LADDER" "$WORK/report.txt" \
    || { tail -20 "$WORK/report.txt"; fail "the report did not evaluate the ladder's readings over the ladder's own evidence"; }
  grep -qE '^\s*ANSWER: L6$' "$WORK/report.txt" \
    || { sed -n '/CAPACITY LADDER/,$p' "$WORK/report.txt"; fail "a stub meets the target at every rung, so the registered answer is L6 -- a lower bound. Anything else means the criterion or the stopping rule is not the one the pre-registration describes"; }
  # ANCHORED ON THE CELL TABLE, because the word INVALID also appears in reading L0's NAME -- which is
  # printed whether or not it fired. The first version of this line grepped the whole report and failed a
  # ladder whose five cells were all scored and whose answer was exactly the registered L6.
  #
  # (An earlier version of this comment also claimed `grep -q X && { ... }` would trip `set -e` here. It
  # does not: bash exempts every command of an && list but the last, and `set -e; false && true; echo ok`
  # prints ok. Checked rather than remembered, because a comment that states an invariant has to be true.)
  if grep -qE '^ +rung[0-9]+-[A-Za-z0-9]+ .*INVALID' "$WORK/report.txt"; then
    sed -n '/CAPACITY LADDER/,$p' "$WORK/report.txt"
    fail "a ladder cell was refused as unscorable; the rehearsal's own cells must be scorable or it is rehearsing a refusal"
  fi
  sed -n '/CAPACITY LADDER/,$p' "$WORK/report.txt" | sed 's/^/  /'
  say "REHEARSAL PASSED: the real script ran the ladder end to end, in the counterbalanced order, bought its baseline at the rung it ended on, and its readings answered L6."
  say "What this did NOT cover: every number, the STOP path (no stub is ever slow), and whether two engines fit on one card."
  exit 0
fi
# A NON-ZERO EXIT IS EXPECTED HERE, and distinguishing it from a crash is the point.
#
# An INVALID reading now exits non-zero, so that automation writing `report ... || fail` cannot accept a run
# the readings have declared unusable. Stub engines answer in milliseconds and therefore produce no
# contention at all, which is reading 4's INVALID -- the correct answer for this evidence. What this
# rehearsal must tell apart is "the report said the run is invalid", which is a working instrument, from
# "the report could not read the evidence", which is not.
set +e
go run ./cmd/benchharness report "${args[@]}" > "$WORK/report.txt" 2>"$WORK/report.err"
report_rc=$?
set -e
if ! grep -q "PRE-REGISTERED READINGS" "$WORK/report.txt"; then
  tail -20 "$WORK/report.txt"; cat "$WORK/report.err"
  fail "the report exited $report_rc without evaluating any readings over this study's own evidence"
fi
# ANCHORED on the reading id, because "[FIRED] 4" also matches 4b and 4c and those are different verdicts.
if [ "$report_rc" != "0" ] && ! grep -qE '^\s*\[FIRED\] (4|4b|4c) ' "$WORK/report.txt"; then
  cat "$WORK/report.err"
  fail "the report exited $report_rc and no INVALID reading fired, so the non-zero status is a failure rather than a verdict"
fi
sed -n '/PRE-REGISTERED READINGS/,$p' "$WORK/report.txt" | sed 's/^/  /'

# THE READINGS MUST HAVE BEEN ABLE TO LOOK, which is not the same as having run.
#
# Every reading here can come back not-evaluable, deliberately, because a reading that reports "did not
# fire" when it could not be computed is indistinguishable from one that looked and found nothing. That
# design makes this check necessary: the first version of this rehearsal asserted only that the readings
# printed, and passed on evidence so thin that reading 4 declined and every reading after it was skipped.
#
# Which readings FIRE is not asserted and must not be. That is the study's answer and it belongs to the
# card, not to a stub that replies in a millisecond.
if sed -n '/PRE-REGISTERED READINGS/,$p' "$WORK/report.txt" | grep -qE '^\s*\[ N/E \] 4 '; then
  fail "reading 4 could not be evaluated over the matrix's own evidence, so nothing below it was evaluated either. The instrument ran and could not read what it wrote, which is the state this rehearsal exists to distinguish from a pass"
fi

# WHAT THIS CAN AND CANNOT SAY, stated because the line it replaces said more than it had.
#
# It used to print "the readings below it were reached". They are not: a fired reading 4 returns from the
# evaluator immediately, so an INVALID verdict -- which is the correct verdict for stub evidence -- means
# readings 1, 2, 3 and 5 were never evaluated at all. Claiming a verification that did not happen is worse
# than not claiming one, because it is the line a reader trusts instead of scrolling.
#
# So the claim is the one this rehearsal can support: reading 4 had evidence it could read. Whether the
# readings below it work is the business of the unit tests, which construct the summaries they need.
if sed -n '/PRE-REGISTERED READINGS/,$p' "$WORK/report.txt" | grep -qE '^\s*\[FIRED\] 4'; then
  say "  reading 4 (or 4b/4c) fired INVALID, which short-circuits the evaluator -- the readings below it were NOT reached"
  say "  that is the correct verdict for stub evidence, and it is all this rehearsal can say about them"
else
  say "  reading 4 was evaluable and did not fire, so the readings below it were reached"
fi

say "REHEARSAL PASSED: the real matrix ran $ARMS_UNDER_TEST at ${REPS:-1} repetition(s) end to end and its readings were evaluated."
say "What this did NOT cover: every number, and whether two engines fit on one card."
