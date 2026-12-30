#!/usr/bin/env bash
# Runs the replica memory study on kind: which one change to today's gateway settings stops the restart under overload.
#
# Issue #1154: in gwha-run-2 the single gateway replica was OOM killed in each of three ramps, at the start of 4000
# requests per second, while its last memory reading was 30 to 40% of its limit.
# That run read resident memory every five seconds and nothing else, so it could not say what filled the memory.
#
# Every arm is today's manifest (config/gateway) with the arguments of that run's as-is arm, and one change:
#   asis        nothing changed
#   mem         the memory limit raised to MEM_LIMIT
#   cpu         the CPU limit raised to CPU_LIMIT
#   gomemlimit  GOMEMLIMIT set to GOMEMLIMIT_VALUE
#   bound       --replica-max-requests=BOUND
# Every run is one ramp on a fresh gateway Pod, and records the requests the gateway held, its heap and resident
# memory, the Pod cgroup's memory.peak and memory.events, and the container's last state.
# Scorer: hack/gateway-ha/replica_memory_score.py, which refuses a verdict when any of that is missing.
#
# Usage:
#   hack/gateway-ha/replica-memory-kind.sh <out-dir>
#   RENDER_ONLY=1 hack/gateway-ha/replica-memory-kind.sh <out-dir>   renders every arm's manifest and stops; no cluster
#
# Environment:
#   REPS              repetitions of every arm (3; fewer is a rehearsal the scorer gives no result for)
#   RATES, STEP       the ramp; the default is the registered ladder from 800 to 5000 requests per second, 30 s a step
#   MEM_LIMIT         512Mi
#   CPU_LIMIT         1000m
#   GOMEMLIMIT_VALUE  192MiB, three quarters of today's 256Mi limit
#   BOUND             1024
#   KEEP              1 leaves the cluster in place
#
# It creates its own kind cluster under a private kubeconfig, refuses a cluster of the same name it did not create,
# and deletes only what it created.
# The default kube context is never used.
# Every failure exits non-zero and names its step, so a broken setup cannot pass for a run.
# shellcheck disable=SC2317 # the functions below run through lib.sh's gated, which shellcheck cannot follow
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
# shellcheck source=hack/gateway-ha/lib.sh
. "$(dirname "$0")/lib.sh" || exit 2
# The output directory is taken relative to where the script was started, before it moves to the repository root.
OUT=$(realpath -m -- "${1:?usage: replica-memory-kind.sh <out-dir>}") || exit 2
cd "$(dirname "$0")/../.." || exit 1

REPS=${REPS:-3}
[[ "$REPS" =~ ^[1-9][0-9]*$ ]] || { echo "REPS must be a whole number above zero" >&2; exit 2; }
RATES=${RATES:-800,1200,1600,2000,2500,3000,4000,5000}
STEP=${STEP:-30s}
MEM_LIMIT=${MEM_LIMIT:-512Mi}
CPU_LIMIT=${CPU_LIMIT:-1000m}
GOMEMLIMIT_VALUE=${GOMEMLIMIT_VALUE:-192MiB}
BOUND=${BOUND:-1024}
[[ "$BOUND" =~ ^[1-9][0-9]*$ ]] || { echo "BOUND must be a whole number above zero" >&2; exit 2; }
RENDER_ONLY=${RENDER_ONLY:-0}
if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then
  echo "$OUT is not empty; an earlier run's evidence would mix with this one's" >&2
  exit 2
fi
mkdir -p "$OUT/runs" || exit 1
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/log.txt
: >"$LOG"

STUDY=gateway-replica-memory-2026-12-30
ARMS="asis mem cpu gomemlimit bound"
CLUSTER=gwmem
NS=gateway-ha
SNS=gateway-ha-serving
OP_NS=gpu-platform-control-plane-system
TAG=gwmem
# The client Pod reuses this image for its shell, tar and gzip, as the gateway HA study does; no Redis runs here.
CLIENT_IMG=redis:7.4.7-alpine
CLIENT_DIGEST=sha256:02f2cc4882f8bf87c79a220ac958f58c700bdec0dfb9b9ea61b62fb0e8f1bfcf
CLIENT_CPU=2
# The health gate before every run, with the gateway HA study's numbers.
# shellcheck disable=SC2034 # read by lib.sh
GATE_RATE=20 GATE_STEP=5s GATE_TRIES=30 GATE_SETTLE_S=4
STEADY_PROFILE="stub://profile?tokens=8&ttft-ms=20&itl-ms=5"
# The as-is arm's arguments in gwha-run-2, so today's arm here is the arm that restarted there.
ASIS_ARGS='"--rate-limit-store=memory","--tenant-max-inflight=tenant-load=100000,tenant-gcap=100000,tenant-cap=20"'
# How often the gateway's metrics and the Pod's cgroup are read during a ramp.
SAMPLE_S=2
GW_URL="http://gwha-gateway.$NS.svc:8080/v1/chat/completions"
# shellcheck disable=SC2034 # read by lib.sh
DIRECT_URL="http://stub.$SNS.svc:8090/v1/chat/completions"
REPLICAS=1
RUN_ID=$(date -u +%Y%m%dT%H%M%SZ)-$$
echo "$RUN_ID" >"$OUT/run-id.txt" || exit 1
TMPROOT=${TMPDIR:-/tmp}
WORK=$(mktemp -d "$TMPROOT/gwmem-XXXXXX") || exit 1
KCFG=$WORK/kubeconfig
KCTX=kind-$CLUSTER

log() { echo -e "$(date -u +%H:%M:%SZ) $*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --kubeconfig "$KCFG" --context "$KCTX" "$@"; }

CREATED=0
TORN=0
# teardown runs once, from whichever of die, a signal, the normal end or the EXIT trap reaches it first.
teardown() {
  [ "$TORN" = 0 ] || return 0
  TORN=1
  if [ "$CREATED" = 1 ]; then
    if [ "${KEEP:-0}" = 1 ]; then
      log "KEEP=1: leaving the cluster $CLUSTER in place"
    else
      ko_delete "$CLUSTER" "$KO_MARK" "$KCFG" >>"$LOG" 2>&1 || echo "teardown: kind delete refused or failed" >>"$LOG"
    fi
  fi
  rm -rf "$WORK"
}
die() { log "FAILED at: $*"; tail -25 "$LOG" >&2; teardown; exit 1; }
trap 'teardown; exit 130' INT
trap 'teardown; exit 143' TERM
# An unbound variable under set -u exits without reaching die, and must not leave the cluster behind.
trap teardown EXIT

for tool in jq python3 git; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
KUSTOMIZE=$(command -v kustomize || echo "$PWD/bin/kustomize")
[ -x "$KUSTOMIZE" ] || { run make kustomize && KUSTOMIZE=$PWD/bin/kustomize; } || die "make kustomize"

COMMIT=$(git rev-parse HEAD)
DIRTY=$(git status --porcelain -- cmd internal experiments config hack/gateway-ha | wc -l)
log "study $STUDY reps $REPS rates $RATES step $STEP commit $COMMIT, uncommitted files under cmd internal experiments config hack/gateway-ha: $DIRTY"

# arm_setting ARM prints the arm's four settings as JSON, which is what the scorer compares the Pod with.
arm_setting() {
  local mem=256Mi cpu=500m gml="" bound=0
  case "$1" in
    asis) ;;
    mem) mem=$MEM_LIMIT ;;
    cpu) cpu=$CPU_LIMIT ;;
    gomemlimit) gml=$GOMEMLIMIT_VALUE ;;
    bound) bound=$BOUND ;;
    *) return 1 ;;
  esac
  jq -nc --arg arm "$1" --arg mem "$mem" --arg cpu "$cpu" --arg gml "$gml" --argjson bound "$bound" \
    '{arm: $arm, memory_limit: $mem, cpu_limit: $cpu, gomemlimit: $gml, bound: $bound}'
}

# render_arm ARM writes the arm's manifest to $WORK/render-ARM/rendered.yaml and a copy to the output directory.
# It reads the limits it starts from out of config/gateway, and refuses when they are not the ones the arms assume,
# because an arm named "one change from today" would then be two.
render_arm() {
  local arm=$1 dir="$WORK/render-$1" args=$ASIS_ARGS extra=""
  mkdir -p "$dir"
  case "$arm" in
    asis) ;;
    mem) extra="
    - op: replace
      path: /spec/template/spec/containers/0/resources/limits/memory
      value: $MEM_LIMIT" ;;
    cpu) extra="
    - op: replace
      path: /spec/template/spec/containers/0/resources/limits/cpu
      value: $CPU_LIMIT" ;;
    gomemlimit) extra="
    - op: add
      path: /spec/template/spec/containers/0/env/-
      value: {name: GOMEMLIMIT, value: $GOMEMLIMIT_VALUE}" ;;
    bound) args="$args,\"--replica-max-requests=$BOUND\"" ;;
    *) die "unknown arm $arm" ;;
  esac
  cat >"$dir/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: $NS
namePrefix: gwha-
labels:
- pairs: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}
resources:
- $(python3 -c 'import os,sys; print(os.path.relpath(sys.argv[1], sys.argv[2]))' "$PWD/config/gateway" "$dir")
patches:
- target: {kind: Deployment, name: gateway}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args
      value: [$args]$extra
EOF
  "$KUSTOMIZE" build "$dir" >"$dir/rendered.yaml" 2>>"$LOG" || die "render $arm"
  # The base pins a registry digest this cluster cannot pull; exactly one image line is replaced, or none is applied.
  [ "$(grep -c '^ *image: ' "$dir/rendered.yaml")" = 1 ] || die "render $arm has other than one image line"
  sed -i -E "s#^( *image: ).*#\1gateway:$TAG#" "$dir/rendered.yaml"
  # What was rendered is read back and compared with the arm's settings, so a patch that changed nothing stops here.
  local got want
  got=$(python3 - "$dir/rendered.yaml" <<'EOF'
import json, re, sys
text = open(sys.argv[1], encoding="utf-8").read()
dep = [d for d in text.split("\n---\n") if re.search(r"^kind: Deployment$", d, re.M)]
assert len(dep) == 1, "other than one Deployment"
d = dep[0]
limits = re.search(r"limits:\n\s+cpu: (\S+)\n\s+memory: (\S+)\n", d)
gml = re.search(r"- name: GOMEMLIMIT\n\s+value: (\S+)\n", d)
bound = re.search(r"--replica-max-requests=([0-9]+)", d)
replicas = re.search(r"^  replicas: (\d+)$", d, re.M)
assert replicas and replicas.group(1) == "1", "the manifest is not one replica"
print(json.dumps({"memory_limit": limits.group(2), "cpu_limit": limits.group(1).strip('"'),
                  "gomemlimit": gml.group(1) if gml else "", "bound": int(bound.group(1)) if bound else 0},
                 sort_keys=True))
EOF
  ) || die "read back the rendered $arm"
  want=$(arm_setting "$arm" | jq -cS 'del(.arm)') || die "settings of $arm"
  [ "$(jq -cS . <<<"$got")" = "$want" ] || die "the rendered $arm carries $got, and the arm is $want"
  cp "$dir/rendered.yaml" "$OUT/gateway-$arm.yaml"
}

log "== render"
for arm in $ARMS; do render_arm "$arm"; done
if [ "$RENDER_ONLY" = 1 ]; then
  log "RENDER_ONLY=1: every arm rendered into $OUT; no cluster was created"
  teardown
  exit 0
fi

for tool in docker kubectl go kind; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done

log "== build"
CGO_ENABLED=0 go build -buildvcs=false -o "$WORK/loadgen" ./experiments/gateway-ha/loadgen || die "build loadgen"
GATEWAY_IMAGE=gateway:$TAG
STUB_IMAGE=benchharness:$TAG
run make docker-build IMG=controller:$TAG || die "operator image"
run make docker-build-gateway GATEWAY_IMG="$GATEWAY_IMAGE" || die "gateway image"
run make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMAGE" || die "stub image"
run docker pull "$CLIENT_IMG" || die "client image pull"
got=$(docker inspect --format '{{range .RepoDigests}}{{.}} {{end}}' "$CLIENT_IMG")
grep -q "$CLIENT_DIGEST" <<<"$got" || die "client image digest is [$got], not $CLIENT_DIGEST"

log "== cluster $CLUSTER"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
  - role: worker
EOF
# ko_create refuses a name that is taken, so a cluster this run did not create is never touched.
run ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --kubeconfig "$KCFG" --config "$WORK/kind.yaml" || die "kind create (refused if $CLUSTER exists)"
CREATED=1
for img in controller:$TAG "$GATEWAY_IMAGE" "$STUB_IMAGE"; do
  run kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
done
# The pulled image is a multi-platform index, and kind's import fails on platforms whose layers are not here.
run docker save --platform linux/amd64 -o "$WORK/client.tar" "$CLIENT_IMG" || die "save client image"
run kind load image-archive "$WORK/client.tar" --name "$CLUSTER" || die "kind load client archive"
log "== kueue, CRDs, operator"
# The operator's controllers watch Kueue kinds and do not start their caches without these CRDs.
run k apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml || die "kueue"
run k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s || die "kueue Available"
"$KUSTOMIZE" build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$OP_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1
# Kueue's webhook answers after its Deployment is Available, so the first apply is retried.
applied=0
for _ in $(seq 1 30); do
  if "$KUSTOMIZE" build config/operator | k apply --server-side -f - >>"$LOG" 2>&1; then applied=1; break; fi
  sleep 5
done
[ "$applied" = 1 ] || die "operator"
OPDEP=$(k -n "$OP_NS" get deploy -o name | grep controller-manager | head -1)
run k -n "$OP_NS" set image "$OPDEP" "*=controller:$TAG" || die "operator image set"
run k -n "$OP_NS" rollout status "$OPDEP" --timeout=180s || die "operator rollout"

log "== namespaces, client, tenant and stub"
for ns in "$NS" "$SNS"; do
  cat <<EOF | k create -f - >>"$LOG" 2>&1 || die "namespace $ns"
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
  labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}
EOF
done
k -n "$NS" create secret generic gateway-api-keys --from-literal=key-load=tenant-load >>"$LOG" 2>&1 || die "api keys"
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "client"
apiVersion: v1
kind: Pod
metadata: {name: gwha-client, namespace: $NS}
spec:
  containers:
    - name: client
      image: $CLIENT_IMG
      imagePullPolicy: Never
      command: ["sleep", "infinity"]
      # Two cores, as in the gateway HA study, so the load generator's own lag stays out of the result.
      resources: {requests: {cpu: "$CLIENT_CPU", memory: 512Mi}}
EOF
run k -n "$NS" wait --for=condition=Ready pod/gwha-client --timeout=180s || die "client Ready"
run k -n "$NS" cp "$WORK/loadgen" gwha-client:/tmp/loadgen || die "copy loadgen"
run k -n "$NS" exec gwha-client -- sh -c 'chmod +x /tmp/loadgen && mkdir -p /tmp/runs' || die "loadgen executable"
cat >"$WORK/tenants.yaml" <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: gwha-tenant-load, labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}}
spec:
  tenant: tenant-load
  targetNamespace: $SNS
  gpuClass: l40s
  limits: {gpuCount: 4}
  rateLimit: {requestsPerMinute: 2000000000, burst: 1000000}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: stub, namespace: $SNS}
spec:
  model: {name: stub, storageUri: "$STEADY_PROFILE"}
  image: $STUB_IMAGE
  gpuCount: 0
  replicas: 2
  port: 8090
EOF
k apply -f "$WORK/tenants.yaml" >>"$LOG" 2>&1 || die "policy and stub"
for _ in $(seq 1 60); do k -n "$SNS" get deploy stub >/dev/null 2>&1 && break; sleep 3; done
run k -n "$SNS" rollout status deploy/stub --timeout=240s || die "stub rollout"

# --- helpers -------------------------------------------------------------------------------------------------------

cx() { k -n "$NS" exec gwha-client -- "$@"; }
host_ms() { python3 -c 'import time; print(f"{time.time()*1000:.3f}")'; }
gw_pod() { k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG"; }
ready_endpoints() {
  k -n "$NS" get endpointslices -l kubernetes.io/service-name=gwha-gateway \
    -o jsonpath='{range .items[*].endpoints[?(@.conditions.ready==true)]}x{end}' 2>>"$LOG" | wc -c
}
# smoke waits for one request through the gateway to complete.
smoke() {
  for _ in $(seq 1 40); do
    if cx sh -c "wget -qO- --header 'Authorization: Bearer key-load' --header 'Content-Type: application/json' \
      --post-data '{\"model\":\"stub\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}' '$GW_URL'" 2>>"$LOG" \
      | grep -q '^data: \[DONE\]'; then
      return 0
    fi
    sleep 3
  done
  die "smoke request never completed through the gateway"
}

# fresh_arm ARM replaces the gateway with a new Pod of the arm, so no run starts on a Pod an earlier ramp filled or
# restarted, and the Pod's cgroup counters begin at this run.
fresh_arm() {
  local arm=$1 n=0
  k -n "$NS" delete deploy gwha-gateway --ignore-not-found --wait=true >>"$LOG" 2>&1 || die "delete previous gateway"
  for _ in $(seq 1 90); do [ -z "$(k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o name 2>>"$LOG")" ] && break; sleep 1; done
  k apply --server-side -f "$WORK/render-$arm/rendered.yaml" >>"$LOG" 2>&1 || die "apply $arm"
  run k -n "$NS" rollout status deploy/gwha-gateway --timeout=240s || die "rollout $arm"
  for _ in $(seq 1 180); do
    n=$(ready_endpoints)
    [ "$n" = 1 ] && return 0
    sleep 1
  done
  die "gateway of $arm has $n ready endpoints, wanted 1"
}

# CGROUP_READ_SH runs in the node with the Pod's cgroup directory as $1, and prints "scope<TAB>key<TAB>value" lines.
# It is kept as a text, and not inline, so the scorer's test can run it on a directory of its own.
# shellcheck disable=SC2016 # expanded by the node's shell
CGROUP_READ_SH='
d=$1
for f in memory.current memory.peak memory.max; do printf "pod\t%s\t%s\n" "$f" "$(cat "$d/$f")"; done
while read -r key value; do printf "pod\tmemory.events.%s\t%s\n" "$key" "$value"; done <"$d/memory.events"
for c in "$d"/*/; do
  [ -f "$c/memory.max" ] || continue
  b=$(basename "$c")
  for f in memory.current memory.peak memory.max; do printf "%s\t%s\t%s\n" "$b" "$f" "$(cat "$c/$f")"; done
  while read -r key value; do printf "%s\tmemory.events.%s\t%s\n" "$b" "$key" "$value"; done <"$c/memory.events"
done
'
# SAMPLE_AWK turns the gateway's metrics page into one row of the samples file.
# It is a text for the same reason.
# shellcheck disable=SC2016 # an awk program
SAMPLE_AWK='
/^process_cpu_seconds_total /{c=$2} /^process_resident_memory_bytes /{r=$2} /^go_memstats_heap_inuse_bytes /{h=$2}
/^gpuaas_gateway_replica_requests /{n=$2} /^gpuaas_gateway_replica_requests_peak /{p=$2}
/^gpuaas_gateway_replica_refusals_total\{/{x+=$2}
END {printf "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t, pod, restarts, c, r, h, n, p, (r == "" ? "" : x + 0)}
'

# cgroup_dir POD prints "<node> <directory>" of the Pod's cgroup on its kind node.
# The directory is named after the Pod's uid, with dashes as underscores under the systemd driver.
cgroup_dir() {
  local uid node dir
  uid=$(k -n "$NS" get pod "$1" -o jsonpath='{.metadata.uid}' 2>>"$LOG") || return 1
  node=$(k -n "$NS" get pod "$1" -o jsonpath='{.spec.nodeName}' 2>>"$LOG") || return 1
  [ -n "$uid" ] && [ -n "$node" ] || return 1
  dir=$(docker exec "$node" find /sys/fs/cgroup -type d \( -name "*pod${uid//-/_}*" -o -name "*pod${uid}*" \) 2>>"$LOG" | head -1)
  [ -n "$dir" ] || return 1
  echo "$node $dir"
}

# cgroup_read NAME NODE DIR appends one reading of the Pod's cgroup and of each container's to NAME.cgroup.tsv.
# The Pod's cgroup outlives a container restart, so its memory.peak and memory.events cover a container that was killed
# between two readings.
cgroup_read() {
  local name=$1 node=$2 dir=$3 ms out
  ms=$(host_ms)
  out=$(docker exec "$node" sh -c "$CGROUP_READ_SH" sh "$dir" 2>>"$LOG") || { echo "cgroup read of $name failed at $ms" >>"$LOG"; return 1; }
  awk -v ms="$ms" '{print ms "\t" $0}' <<<"$out" >>"$OUT/runs/$name.cgroup.tsv"
}

# sample_loop NAME POD NODE DIR reads the gateway's metrics and the Pod's cgroup every SAMPLE_S until its stop file appears.
# A reading the gateway did not answer is written with empty columns, so a gap is seen and not taken for a quiet spell.
sample_loop() {
  local name=$1 pod=$2 node=$3 dir=$4 stop=$WORK/stop-$1 f=$OUT/runs/$1.samples.tsv m restarts
  while [ ! -e "$stop" ]; do
    restarts=$(k -n "$NS" get pod "$pod" -o jsonpath='{.status.containerStatuses[0].restartCount}' 2>>"$LOG")
    m=$(k get --raw "/api/v1/namespaces/$NS/pods/$pod:8081/proxy/metrics" 2>>"$LOG") || m=""
    awk -v t="$(host_ms)" -v pod="$pod" -v restarts="$restarts" "$SAMPLE_AWK" <<<"$m" >>"$f"
    cgroup_read "$name" "$node" "$dir" || true
    sleep "$SAMPLE_S"
  done
}

# ramp ARM REP runs one ramp on the arm's Pod, which the gate has just passed.
ramp() {
  local arm=$1 rep=$2 name=ramp-$1-r$2 pod where node dir sampler waited=0
  pod=$(gw_pod)
  [ -n "$pod" ] || die "$name: no gateway Pod"
  where=$(cgroup_dir "$pod") || die "$name: the cgroup of $pod was not found on its node"
  node=${where%% *}; dir=${where#* }
  arm_setting "$arm" >"$OUT/runs/$name.arm.json" || die "$name: arm record"
  printf 'unix_ms\tscope\tkey\tvalue\n' >"$OUT/runs/$name.cgroup.tsv"
  printf 'unix_ms\tpod\trestarts\tcpu_seconds\trss_bytes\theap_inuse_bytes\theld\theld_peak\trefused\n' >"$OUT/runs/$name.samples.tsv"
  # The first reading is before any load, so the scorer can show the counters started at nothing.
  cgroup_read "$name" "$node" "$dir" || die "$name: first cgroup reading"
  # No stop rule: every arm is offered every step, or a restart at one step would hide what the next step does.
  cx sh -c "nohup /tmp/loadgen -url '$GW_URL' -key key-load -model stub -rates '$RATES' -step '$STEP' -timeout 30s \
    -out /tmp/runs/$name.jsonl >/tmp/runs/$name.log 2>&1 &" >>"$LOG" 2>&1 || die "start loadgen $name"
  sample_loop "$name" "$pod" "$node" "$dir" &
  sampler=$!
  until cx test -s "/tmp/runs/$name.meta.json" 2>/dev/null; do
    sleep 5
    waited=$((waited + 5))
    [ "$waited" -lt 1800 ] || { touch "$WORK/stop-$name"; wait "$sampler"; die "loadgen $name did not finish in 1800s"; }
  done
  touch "$WORK/stop-$name"
  wait "$sampler"
  # The last reading is after the load ended, which the scorer requires before it calls a run free of kills.
  cgroup_read "$name" "$node" "$dir" || die "$name: last cgroup reading"
  k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o json >"$OUT/runs/$name.pod-final.json" 2>>"$LOG" || die "$name: pod record"
  k -n "$NS" describe pod "$pod" >"$OUT/runs/$name.describe.txt" 2>&1 || true
  previous_logs "$name" after
  # The rows are compressed in the Pod: a ramp writes several hundred thousand, and the scorer reads them compressed.
  cx gzip -f "/tmp/runs/$name.jsonl" >>"$LOG" 2>&1 || die "$name: compress rows"
  for f in "$name.jsonl.gz" "$name.meta.json" "$name.log"; do
    run k -n "$NS" cp "gwha-client:/tmp/runs/$f" "$OUT/runs/$f" || die "copy $f"
  done
  cx rm -f "/tmp/runs/$name.jsonl.gz" >/dev/null 2>&1 || true
  log "  $name: $(tail -1 "$OUT/runs/$name.log") | restarts $(jq -r '.items[0].status.containerStatuses[0].restartCount' "$OUT/runs/$name.pod-final.json") last $(jq -r '.items[0].status.containerStatuses[0].lastState.terminated.reason // "none"' "$OUT/runs/$name.pod-final.json")"
}

# --- the study -----------------------------------------------------------------------------------------------------

jq -n --arg study "$STUDY" --argjson reps "$REPS" --arg commit "$COMMIT" --argjson dirty "$DIRTY" --arg rates "$RATES" \
  --arg step "$STEP" --arg arms "$ARMS" --arg gw "$GATEWAY_IMAGE" --arg stub "$STUB_IMAGE" \
  --argjson settings "$(for arm in $ARMS; do arm_setting "$arm"; done | jq -sc .)" \
  '{study: $study, reps: $reps, commit: $commit, dirty_files: $dirty, rates: ($rates | split(",") | map(tonumber)),
    step: $step, arms: ($arms | split(" ")), settings: $settings, target: "kind", images: {gateway: $gw, stub: $stub}}' \
  >"$OUT/manifest.json" || die "manifest"

for rep in $(seq 1 "$REPS"); do
  # The arm order turns by one each repetition, so a drift over the run does not always fall on the same arm.
  order=$(python3 -c 'import sys; a = sys.argv[2].split(); r = (int(sys.argv[1]) - 1) % len(a); print(" ".join(a[r:] + a[:r]))' "$rep" "$ARMS")
  for arm in $order; do
    log "== rep $rep arm $arm"
    fresh_arm "$arm"
    smoke
    gated "ramp-$arm-r$rep" gw ramp "$arm" "$rep"
  done
done

log "== score"
k get nodes -o wide >"$OUT/nodes.txt" 2>>"$LOG"
python3 -I hack/gateway-ha/replica_memory_score.py "$OUT" | tee "$OUT/replica-memory-score.txt" >>"$LOG"
status=${PIPESTATUS[0]}
log "scorer exit $status (0: every arm has a verdict; 1: something has no result or no verdict)"
tail -40 "$OUT/replica-memory-score.txt"
teardown
exit "$status"
