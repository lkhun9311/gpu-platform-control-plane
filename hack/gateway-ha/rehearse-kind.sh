#!/usr/bin/env bash
# Runs the gateway HA study end to end on CPU stubs and scores it.
#
# Registration: docs/superpowers/specs/2026-12-12-gateway-ha-registration.md (study gateway-ha-2026-12-12).
# Scorer: hack/gateway-ha/score.py, run on the evidence at the end.
#
# Two targets:
#   TARGET=kind (default)  creates its own kind cluster (one control plane, two workers) under a private kubeconfig,
#                          refuses a cluster of the same name it did not create, and deletes only what it created.
#   TARGET=existing        runs on a cluster someone else made, CPU nodes only, through KUBE_CONTEXT; it installs
#                          nothing cluster-wide but its own ClusterRole, binding and policies, refuses namespaces that
#                          already exist, and removes what it created on the way out.
#
# Usage:
#   hack/gateway-ha/rehearse-kind.sh <out-dir>
#   TARGET=existing KUBE_CONTEXT=<ctx> GWHA_CONFIRM_CONTEXT=<ctx> IMAGE_PREFIX=<registry/path> \
#     hack/gateway-ha/rehearse-kind.sh <out-dir>
#
# Environment:
#   REPS        repetitions of every test (3, the registered number; fewer is a rehearsal the scorer calls inconclusive)
#   KEEP        1 leaves the cluster (kind) or the study's objects (existing) in place
#   KUBE_CONTEXT, GWHA_CONFIRM_CONTEXT   TARGET=existing only; both must name the same context, which must not be empty
#   IMAGE_PREFIX                         TARGET=existing only; the gateway and stub images are built from this commit
#                                        and pushed as <prefix>/gateway and <prefix>/benchharness, tagged gwha-<time>
#
# The default kube context is never used: kind runs on its own kubeconfig file, and existing on the named context.
# Every failure exits non-zero and names its step, so a broken setup cannot pass for a run.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
# shellcheck source=hack/gateway-ha/lib.sh
. "$(dirname "$0")/lib.sh" || exit 2
# The output directory is taken relative to where the script was started, before it moves to the repository root.
OUT=$(realpath -m -- "${1:?usage: rehearse-kind.sh <out-dir>}") || exit 2
cd "$(dirname "$0")/../.." || exit 1

TARGET=${TARGET:-kind}
REPS=${REPS:-3}
[[ "$REPS" =~ ^[1-9][0-9]*$ ]] || { echo "REPS must be a whole number above zero" >&2; exit 2; }
case "$TARGET" in kind|existing) ;; *) echo "TARGET must be kind or existing, not '$TARGET'" >&2; exit 2 ;; esac
if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then
  echo "$OUT is not empty; an earlier run's evidence would mix with this one's" >&2
  exit 2
fi
mkdir -p "$OUT/runs" || exit 1
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/log.txt
: >"$LOG"

STUDY=gateway-ha-2026-12-12
CLUSTER=gwha
NS=gateway-ha
SNS=gateway-ha-serving
OP_NS=gpu-platform-control-plane-system
TAG=gwha
REDIS_IMG=redis:7.4.7-alpine
# The digest the unit tests pin; the run checks the image it uses has it, so the two cannot differ by a tag move.
REDIS_DIGEST=sha256:02f2cc4882f8bf87c79a220ac958f58c700bdec0dfb9b9ea61b62fb0e8f1bfcf
# The client Pod's CPU request; an EKS t3.large has two vCPUs in all, so there it asks for one.
if [ "$TARGET" = kind ]; then CLIENT_CPU=2; else CLIENT_CPU=1; fi
# The health gate before every run: a probe at GATE_RATE for GATE_STEP must complete every request, up to GATE_TRIES times.
GATE_RATE=20
GATE_STEP=5s
GATE_TRIES=30
GATE_SETTLE_S=4
STEADY_PROFILE="stub://profile?tokens=8&ttft-ms=20&itl-ms=5"
CAP_PROFILE="stub://profile?tokens=50&ttft-ms=20&itl-ms=20"
# Streams of about 15 s, longer than the 10 s lease, so test E's streams outlive a Redis restart and need renewal and
# reassertion to keep their slots.
LONG_PROFILE="stub://profile?tokens=60&ttft-ms=20&itl-ms=250"
RAMP_RATES=50,100,200,400,800,1200,1600,2000,2500,3000,4000,5000,6000,8000,10000,12000,16000
# A ramp stops after the first step that breaks the SLO or the lag bound, read as the scorer reads it, because no step
# above that one can change max sustained RPS.
RAMP_STOP="-stop-below-completed 0.5 -stop-error-rate 0.001 -stop-ttft-p99-ms 250 -stop-lag-p99-ms 20 -warmup 5s"
# Each fault is aimed at one admission gate, so the other cannot answer for it: tenant-grl has only a rate limit and
# tenant-gcap only an in-flight cap, while tenant-load, the ramp's tenant, passes through both.
CAPS="tenant-load=100000,tenant-gcap=100000,tenant-cap=20"
LEASE_TTL_S=10
# Test D holds Redis down this long, so its fault window carries about a thousand requests per tenant at 100 req/s.
REDIS_DOWN_S=10
GW_URL="http://gwha-gateway.$NS.svc:8080/v1/chat/completions"
DIRECT_URL="http://stub.$SNS.svc:8090/v1/chat/completions"
CAPSTUB="http://stubcap.$SNS.svc:8090"
LONGSTUB="http://stublong.$SNS.svc:8090"
LABEL=gwha.lkhun9311.github.io/study=$STUDY
# This run's own id, carried by every cluster-scoped object it creates, so its teardown deletes only those.
RUN_ID=$(date -u +%Y%m%dT%H%M%SZ)-$$
# Written before anything is created, so a caller that cuts this run short can still delete exactly what it made.
echo "$RUN_ID" >"$OUT/run-id.txt" || exit 1
TMPROOT=${TMPDIR:-/tmp}
WORK=$(mktemp -d "$TMPROOT/gwha-XXXXXX") || exit 1

log() { echo -e "$(date -u +%H:%M:%SZ) $*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }

if [ "$TARGET" = kind ]; then
  KCFG=$WORK/kubeconfig
  KCTX=kind-$CLUSTER
  k() { kubectl --kubeconfig "$KCFG" --context "$KCTX" "$@"; }
else
  KCTX=${KUBE_CONTEXT:-}
  [ -n "$KCTX" ] || { echo "TARGET=existing needs KUBE_CONTEXT; the default context is never used" >&2; exit 2; }
  [ "${GWHA_CONFIRM_CONTEXT:-}" = "$KCTX" ] || { echo "GWHA_CONFIRM_CONTEXT must repeat KUBE_CONTEXT ($KCTX)" >&2; exit 2; }
  [ -n "${IMAGE_PREFIX:-}" ] || { echo "TARGET=existing needs IMAGE_PREFIX, where this commit's images are pushed" >&2; exit 2; }
  k() { kubectl --context "$KCTX" "$@"; }
fi

CREATED_NS=""
TORN=0
# teardown runs once, from whichever of die, a signal, the normal end or the EXIT trap reaches it first.
teardown() {
  [ "$TORN" = 0 ] || return 0
  TORN=1
  if [ "${KEEP:-0}" = 1 ]; then
    log "KEEP=1: leaving the $TARGET objects in place"
  elif [ "$TARGET" = kind ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KCFG" >>"$LOG" 2>&1 || echo "teardown: kind delete refused or failed" >>"$LOG"
  else
    # Only what this run created: its namespaces, and its cluster-scoped objects by this run's own label.
    for ns in $CREATED_NS; do k delete namespace "$ns" --wait=false >>"$LOG" 2>&1 || true; done
    k delete gpuquotapolicies,clusterrole,clusterrolebinding -l "$RUN_LABEL_KEY=$RUN_ID" --ignore-not-found >>"$LOG" 2>&1 || true
  fi
  rm -rf "$WORK"
}
die() { log "FAILED at: $*"; tail -25 "$LOG" >&2; teardown; exit 1; }
trap 'teardown; exit 130' INT
trap 'teardown; exit 143' TERM
# An unbound variable under set -u exits without reaching die, and must not leave the cluster behind.
trap teardown EXIT

for tool in docker kubectl jq go python3 git; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
KUSTOMIZE=$(command -v kustomize || echo "$PWD/bin/kustomize")
[ -x "$KUSTOMIZE" ] || { run make kustomize && KUSTOMIZE=$PWD/bin/kustomize; } || die "make kustomize"
[ "$TARGET" = existing ] || command -v kind >/dev/null || die "missing tool kind"

COMMIT=$(git rev-parse HEAD)
DIRTY=$(git status --porcelain -- cmd internal experiments config hack/gateway-ha | wc -l)
log "study $STUDY target $TARGET reps $REPS commit $COMMIT, uncommitted files under cmd internal experiments config hack/gateway-ha: $DIRTY"

log "== build"
CGO_ENABLED=0 go build -buildvcs=false -o "$WORK/loadgen" ./experiments/gateway-ha/loadgen || die "build loadgen"
if [ "$TARGET" = kind ]; then
  GATEWAY_IMAGE=gateway:$TAG
  STUB_IMAGE=benchharness:$TAG
  run make docker-build IMG=controller:$TAG || die "operator image"
  run make docker-build-gateway GATEWAY_IMG="$GATEWAY_IMAGE" || die "gateway image"
  run make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMAGE" || die "stub image"
  run docker pull "$REDIS_IMG" || die "redis pull"
  got=$(docker inspect --format '{{range .RepoDigests}}{{.}} {{end}}' "$REDIS_IMG")
  grep -q "$REDIS_DIGEST" <<<"$got" || die "redis image digest is [$got], not $REDIS_DIGEST"
  REDIS_REF=$REDIS_IMG
  REDIS_PULL=Never
else
  # Built here rather than named by the caller, so the images that run are this commit's and carry the in-flight flags.
  GATEWAY_IMAGE=$IMAGE_PREFIX/gateway:gwha-$(date -u +%Y%m%dT%H%M%SZ)
  STUB_IMAGE=$IMAGE_PREFIX/benchharness:${GATEWAY_IMAGE##*:}
  run make docker-build-gateway GATEWAY_IMG="$GATEWAY_IMAGE" || die "gateway image"
  run make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMAGE" || die "stub image"
  run docker push "$GATEWAY_IMAGE" || die "push gateway"
  run docker push "$STUB_IMAGE" || die "push stub"
  REDIS_REF=$REDIS_IMG@$REDIS_DIGEST
  REDIS_PULL=IfNotPresent
fi

if [ "$TARGET" = kind ]; then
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
  for img in controller:$TAG "$GATEWAY_IMAGE" "$STUB_IMAGE"; do
    run kind load docker-image "$img" --name "$CLUSTER" || die "kind load $img"
  done
  # The pulled Redis is a multi-platform index, and kind's import fails on platforms whose layers are not here.
  run docker save --platform linux/amd64 -o "$WORK/redis.tar" "$REDIS_IMG" || die "save redis"
  run kind load image-archive "$WORK/redis.tar" --name "$CLUSTER" || die "kind load redis archive"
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
else
  log "== existing cluster $KCTX"
  k get crd inferencedeployments.platform.lkhun9311.github.io gpuquotapolicies.platform.lkhun9311.github.io >>"$LOG" 2>&1 \
    || die "the cluster has no platform CRDs; install the operator first"
  k -n "$OP_NS" get deploy -o name 2>>"$LOG" | grep -q controller-manager || die "no operator in $OP_NS"
  # CPU nodes only: a node advertising GPUs means the run could be scheduled onto, and billed against, a card.
  gpus=$(k get nodes -o json | jq '[.items[].status.allocatable["nvidia.com/gpu"] // "0" | tonumber] | add')
  [ "$gpus" = 0 ] || die "the cluster advertises $gpus GPU(s); this study runs on CPU nodes only"
fi

log "== namespaces, Redis, client"
for ns in "$NS" "$SNS"; do
  k get namespace "$ns" >/dev/null 2>&1 && die "namespace $ns already exists and this run did not create it"
  # The namespace is created with its ownership labels in one request, so no interruption can leave one unlabelled,
  # which neither this teardown nor the session's clear would remove and which would block every later run.
  # create, not apply, so a namespace made since the check above is refused rather than adopted.
  cat <<EOF | k create -f - >>"$LOG" 2>&1 || die "namespace $ns"
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
  labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}
EOF
  CREATED_NS="$CREATED_NS $ns"
done
k -n "$NS" create secret generic gateway-api-keys \
  --from-literal=key-load=tenant-load --from-literal=key-rl=tenant-rl --from-literal=key-cap=tenant-cap \
  --from-literal=key-grl=tenant-grl --from-literal=key-gcap=tenant-gcap >>"$LOG" 2>&1 \
  || die "api keys"
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "redis and client"
apiVersion: apps/v1
kind: Deployment
metadata: {name: gateway-redis, namespace: $NS}
spec:
  replicas: 1
  selector: {matchLabels: {app: gwha-redis}}
  template:
    metadata: {labels: {app: gwha-redis}}
    spec:
      containers:
        - name: redis
          image: $REDIS_REF
          imagePullPolicy: $REDIS_PULL
          # No persistence, so a stopped Redis comes back empty, which test D measures.
          # DEBUG is allowed from inside the Pod only, for test F's freeze.
          args: ["--save", "", "--appendonly", "no", "--enable-debug-command", "local"]
          ports: [{containerPort: 6379, name: redis}]
          readinessProbe: {tcpSocket: {port: 6379}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: gateway-redis, namespace: $NS}
spec:
  selector: {app: gwha-redis}
  ports: [{name: redis, port: 6379, targetPort: redis}]
---
apiVersion: v1
kind: Pod
metadata: {name: gwha-client, namespace: $NS}
spec:
  containers:
    - name: client
      # The pinned Redis image is reused for its shell and tar, so the client needs no image of its own.
      image: $REDIS_REF
      imagePullPolicy: $REDIS_PULL
      command: ["sleep", "infinity"]
      # Two cores, because above 8000 requests per second one core raised the loadgen's lag p99 to several ms.
      resources: {requests: {cpu: "$CLIENT_CPU", memory: 512Mi}}
EOF
run k -n "$NS" rollout status deploy/gateway-redis --timeout=180s || die "redis rollout"
run k -n "$NS" wait --for=condition=Ready pod/gwha-client --timeout=180s || die "client Ready"
run k -n "$NS" cp "$WORK/loadgen" gwha-client:/tmp/loadgen || die "copy loadgen"
run k -n "$NS" exec gwha-client -- sh -c 'chmod +x /tmp/loadgen && mkdir -p /tmp/runs' || die "loadgen executable"

log "== tenants and stubs"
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
kind: GPUQuotaPolicy
metadata: {name: gwha-tenant-rl, labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}}
spec:
  tenant: tenant-rl
  targetNamespace: $SNS
  gpuClass: l40s
  limits: {gpuCount: 4}
  rateLimit: {requestsPerMinute: 600, burst: 10}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: gwha-tenant-cap, labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}}
spec:
  tenant: tenant-cap
  targetNamespace: $SNS
  gpuClass: l40s
  limits: {gpuCount: 4}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: gwha-tenant-grl, labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}}
spec:
  tenant: tenant-grl
  targetNamespace: $SNS
  gpuClass: l40s
  limits: {gpuCount: 4}
  rateLimit: {requestsPerMinute: 2000000000, burst: 1000000}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: gwha-tenant-gcap, labels: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}}
spec:
  tenant: tenant-gcap
  targetNamespace: $SNS
  gpuClass: l40s
  limits: {gpuCount: 4}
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
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: stubcap, namespace: $SNS}
spec:
  model: {name: stubcap, storageUri: "$CAP_PROFILE"}
  image: $STUB_IMAGE
  gpuCount: 0
  replicas: 1
  port: 8090
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: stublong, namespace: $SNS}
spec:
  model: {name: stublong, storageUri: "$LONG_PROFILE"}
  image: $STUB_IMAGE
  gpuCount: 0
  replicas: 1
  port: 8090
EOF
why=$(claim_cluster_scoped "$WORK/tenants.yaml" "$RUN_ID") || die "$why"
k apply -f "$WORK/tenants.yaml" >>"$LOG" 2>&1 || die "policies and stubs"
for d in stub stubcap stublong; do
  for _ in $(seq 1 60); do k -n "$SNS" get deploy "$d" >/dev/null 2>&1 && break; sleep 3; done
  run k -n "$SNS" rollout status "deploy/$d" --timeout=240s || die "stub $d rollout"
done

# --- helpers -------------------------------------------------------------------------------------------------------

cx() { k -n "$NS" exec gwha-client -- "$@"; }
pod_now() { cx /tmp/loadgen -now 2>>"$LOG" | tr -d '\r'; }
host_ms() { python3 -c 'import time; print(f"{time.time()*1000:.3f}")'; }
# event NAME EVENT BEFORE AFTER OK [DETAIL] records one drill action, and whether the action itself is known to have
# taken effect, which the scorer requires.
# An empty stamp would write a line the scorer refuses, so it stops the run here instead, where the cause is known.
event() {
  [ -n "$3" ] && [ -n "$4" ] || die "event $2 of $1 has an empty stamp"
  jq -nc --arg e "$2" --argjson b "$3" --argjson a "$4" --argjson ok "$5" --arg d "${6:-}" \
    '{event: $e, before_ms: $b, after_ms: $a, ok: $ok, detail: $d}' >>"$OUT/runs/$1.events.jsonl" || die "event $2 of $1"
}
redis() { k -n "$NS" exec deploy/gateway-redis -- redis-cli "$@"; }

# start_load NAME URL KEY MODEL RATES STEP [extra flags] runs the loadgen detached in the client Pod.
# Detached, so a dropped exec stream cannot kill a run that the scorer would then refuse as interrupted.
start_load() {
  local name=$1 url=$2 key=$3 model=$4 rates=$5 step=$6
  shift 6
  cx sh -c "nohup /tmp/loadgen -url '$url' ${key:+-key '$key'} -model '$model' -rates '$rates' -step '$step' \
    -timeout 30s $* -out /tmp/runs/$name.jsonl >/tmp/runs/$name.log 2>&1 &" >>"$LOG" 2>&1 || die "start loadgen $name"
}
# wait_load NAME LIMIT_S waits for the run's metadata, which the loadgen writes last, then copies the run out.
wait_load() {
  local name=$1 limit=$2 waited=0
  until cx test -s "/tmp/runs/$name.meta.json" 2>/dev/null; do
    sleep 5
    waited=$((waited + 5))
    [ "$waited" -lt "$limit" ] || die "loadgen $name did not finish in ${limit}s"
  done
  for f in "$name.jsonl" "$name.meta.json" "$name.log"; do
    run k -n "$NS" cp "gwha-client:/tmp/runs/$f" "$OUT/runs/$f" || die "copy $f"
  done
  cx rm -f "/tmp/runs/$name.jsonl" >/dev/null 2>&1 || true
  log "  $name: $(cat "$OUT/runs/$name.log" | tail -1)"
}

gw_pods() { k -n "$NS" get pods -l app.kubernetes.io/component=gateway --field-selector=status.phase=Running -o name 2>>"$LOG"; }
ready_endpoints() {
  k -n "$NS" get endpointslices -l kubernetes.io/service-name=gwha-gateway \
    -o jsonpath='{range .items[*].endpoints[?(@.conditions.ready==true)]}x{end}' 2>>"$LOG" | wc -c
}
wait_ready() {
  local want=$1 n=0
  for _ in $(seq 1 180); do
    n=$(ready_endpoints)
    [ "$n" = "$want" ] && [ "$(gw_pods | wc -l)" = "$want" ] && return 0
    sleep 1
  done
  die "gateway has $n ready endpoints, wanted $want"
}
# smoke waits for one request through the gateway to complete, which also waits out a Redis hold.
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

CURRENT_ARM=""
REPLICAS=0
OVERLAY_LINGER=$(grep -oE -- '--shutdown-linger=[0-9a-z.]+' config/gateway-ha/deployment-patch.yaml)
[ "$(wc -l <<<"$OVERLAY_LINGER")" = 1 ] && [ -n "$OVERLAY_LINGER" ] || die "config/gateway-ha names no single --shutdown-linger"
# apply_arm renders the arm's gateway, replaces whatever gateway runs, and returns once it serves.
apply_arm() {
  local arm=$1 base args why dir="$WORK/render-$1"
  case "$arm" in
    asis) base=config/gateway; REPLICAS=1
      args="[\"--rate-limit-store=memory\",\"--tenant-max-inflight=$CAPS\"]" ;;
    # The patch replaces the overlay's whole argument list, so the overlay's linger is named again here; before it was,
    # every to-be run went without the linger the overlay ships.
    tobe) base=config/gateway-ha; REPLICAS=3
      args="[\"--rate-limit-store=redis\",\"--rate-limit-redis-addr=gateway-redis:6379\",\"--rate-limit-redis-failure-policy=closed\",\"--tenant-max-inflight=$CAPS\",\"--tenant-inflight-lease-ttl=${LEASE_TTL_S}s\",\"$OVERLAY_LINGER\"]" ;;
    control) base=config/gateway; REPLICAS=3
      args="[\"--rate-limit-store=memory\",\"--tenant-max-inflight=$CAPS\"]" ;;
  esac
  [ "$arm" = "$CURRENT_ARM" ] && return 0
  mkdir -p "$dir"
  cat >"$dir/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: $NS
namePrefix: gwha-
labels:
- pairs: {gwha.lkhun9311.github.io/study: $STUDY, gwha.lkhun9311.github.io/run: $RUN_ID}
resources:
- $(python3 -c 'import os,sys; print(os.path.relpath(sys.argv[1], sys.argv[2]))' "$PWD/$base" "$dir")
patches:
- target: {kind: Deployment, name: gateway}
  patch: |-
    - op: add
      path: /spec/template/spec/containers/0/args
      value: $args
    - op: replace
      path: /spec/replicas
      value: $REPLICAS
EOF
  "$KUSTOMIZE" build "$dir" >"$dir/rendered.yaml" 2>>"$LOG" || die "render $arm"
  # The base pins a registry digest this cluster may not pull; exactly one image line is replaced, or none is applied.
  [ "$(grep -c '^ *image: ' "$dir/rendered.yaml")" = 1 ] || die "render $arm has other than one image line"
  sed -i -E "s#^( *image: ).*#\1$GATEWAY_IMAGE#" "$dir/rendered.yaml"
  cp "$dir/rendered.yaml" "$OUT/gateway-$arm.yaml"
  # The previous arm goes first and entirely, so no request reaches a Pod of two arms at once.
  k -n "$NS" delete deploy gwha-gateway --ignore-not-found --wait=true >>"$LOG" 2>&1 || die "delete previous gateway"
  k -n "$NS" delete pdb gwha-gateway --ignore-not-found >>"$LOG" 2>&1 || true
  for _ in $(seq 1 90); do [ -z "$(k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o name 2>>"$LOG")" ] && break; sleep 1; done
  why=$(claim_cluster_scoped "$dir/rendered.yaml" "$RUN_ID") || die "$why"
  k apply --server-side -f "$dir/rendered.yaml" >>"$LOG" 2>&1 || die "apply $arm"
  run k -n "$NS" rollout status deploy/gwha-gateway --timeout=240s || die "rollout $arm"
  wait_ready "$REPLICAS"
  smoke
  CURRENT_ARM=$arm
  k -n "$NS" get pods -o wide >"$OUT/pods-$arm-$(date -u +%H%M%S).txt" 2>>"$LOG"
  log "arm $arm: $REPLICAS replica(s) serving"
}

# sample_loop NAME samples every gateway Pod's CPU seconds and resident memory every 5 s until its stop file appears.
sample_loop() {
  local name=$1 stop=$WORK/stop-$1 f=$OUT/runs/$1.samples.tsv p m
  printf 'unix_ms\tpod\tcpu_seconds\trss_bytes\n' >"$f"
  while [ ! -e "$stop" ]; do
    for p in $(gw_pods); do
      m=$(k get --raw "/api/v1/namespaces/$NS/pods/${p#pod/}:8081/proxy/metrics" 2>>"$LOG") || continue
      awk -v t="$(host_ms)" -v pod="${p#pod/}" '/^process_cpu_seconds_total /{c=$2} /^process_resident_memory_bytes /{r=$2}
        END {if (c != "" && r != "") printf "%s\t%s\t%s\t%s\n", t, pod, c, r}' <<<"$m" >>"$f"
    done
    sleep 5
  done
}
# clock_offset NAME records the client Pod's clock less this host's, which places host-stamped samples on the rows' clock.
clock_offset() {
  local h0 p h1
  h0=$(host_ms); p=$(pod_now); h1=$(host_ms)
  [ -n "$p" ] || die "could not read the client Pod's clock"
  printf '%s\t%s\n' "$1" "$(python3 -c "print(f'{$p - ($h0 + $h1) / 2:.3f}')")" >>"$OUT/clock-offsets.tsv"
}

ramp() {
  local arm=$1 rep=$2 name=ramp-$1-r$2 sampler=""
  clock_offset "$name"
  if [ "$arm" = direct ]; then
    start_load "$name" "$DIRECT_URL" "" stub "$RAMP_RATES" 30s "$RAMP_STOP"
  else
    previous_logs "$name" before
    start_load "$name" "$GW_URL" key-load stub "$RAMP_RATES" 30s "$RAMP_STOP"
    sample_loop "$name" &
    sampler=$!
  fi
  wait_load "$name" 1800
  if [ -n "$sampler" ]; then touch "$WORK/stop-$name"; wait "$sampler"; fi
  # A gateway restarted under the ramp left its last words in the previous container's log.
  [ "$arm" = direct ] || previous_logs "$name" after
}

podkill() {
  local arm=$1 rep=$2 name=podkill-$1-r$2 victim b a
  start_load "$name" "$GW_URL" key-load stub 100 60s
  sleep 20
  victim=$(gw_pods | head -1)
  local uid ok=false gone=false
  uid=$(k -n "$NS" get "$victim" -o jsonpath='{.metadata.uid}' 2>>"$LOG")
  b=$(pod_now); run k -n "$NS" delete "$victim" --grace-period=0 --force --wait=false && ok=true; a=$(pod_now)
  # The delete's acknowledgement is not the stop, so the event is valid only once the Pod with that uid is gone.
  # A victim whose uid could not be read cannot be shown gone, and a read that failed keeps waiting.
  [ -n "$uid" ] || ok=false
  for _ in $(seq 1 60); do
    [ "$(pod_state "$victim" "$uid")" = gone ] && { gone=true; break; }
    sleep 0.5
  done
  [ "$gone" = true ] || ok=false
  event "$name" kill "$b" "$a" "$ok" "victim ${victim#pod/} uid $uid gone=$gone"
  wait_load "$name" 180
  wait_ready "$REPLICAS"
  smoke
}

rolling() {
  local arm=$1 rep=$2 name=rolling-$1-r$2 b a
  start_load "$name" "$GW_URL" key-load stub 100 90s
  sleep 15
  b=$(pod_now); run k -n "$NS" rollout restart deploy/gwha-gateway || die "rollout restart"; a=$(pod_now)
  event "$name" restart "$b" "$a" true
  b=$(pod_now); run k -n "$NS" rollout status deploy/gwha-gateway --timeout=200s || die "rollout status"; a=$(pod_now)
  event "$name" rollout_complete "$b" "$a" true
  wait_load "$name" 240
  wait_ready "$REPLICAS"
  smoke
}

# stub_reset STUB and stub_stats STUB act on one stub's counters, so each test's served count and peak are its own.
stub_reset() { cx wget -qO- --post-data= "$1/stats/reset" >/dev/null 2>>"$LOG" || die "stub stats reset $1"; }
stub_stats() { cx wget -qO- "$1/stats" 2>>"$LOG"; }

# gw_metrics prints each gateway Pod's per-tenant request and in-flight counters as {pod: {series: value}}.
# Taken before and after a correctness test, they show which replicas the test's requests reached.
gw_metrics() {
  local p m series out="{}"
  for p in $(gw_pods); do
    m=$(k get --raw "/api/v1/namespaces/$NS/pods/${p#pod/}:8081/proxy/metrics" 2>>"$LOG") || continue
    series=$(grep -E '^gpuaas_gateway_(requests_total|inflight_decisions_total|rate_limited_total)\{' <<<"$m" |
      jq -Rn '[inputs | capture("^(?<k>[^ ]+) (?<v>[^ ]+)$") | {key: .k, value: (.v | tonumber)}] | from_entries')
    out=$(jq -c --arg pod "${p#pod/}" --argjson s "${series:-"{}"}" '.[$pod] = $s' <<<"$out")
  done
  echo "$out"
}

# limit_test TEST ARM REP KEY RATE STEP: a run against the cap stub whose served count and peak are the evidence.
# A fresh connection per request lets the Service spread the requests over every replica, and each replica's counters
# before and after show that it did.
limit_test() {
  local test=$1 arm=$2 rep=$3 key=$4 rate=$5 step=$6 name=$1-$2-r$3 before after mb ma
  # The previous run's streams end before the reset, or its tail would count in this run's peak.
  sleep 3
  stub_reset "$CAPSTUB"
  before=$(stub_stats "$CAPSTUB") || die "stub stats"
  mb=$(gw_metrics)
  start_load "$name" "$GW_URL" "$key" stubcap "$rate" "$step" -fresh-conns
  wait_load "$name" 240
  sleep 3
  after=$(stub_stats "$CAPSTUB") || die "stub stats"
  ma=$(gw_metrics)
  jq -n --argjson b "$before" --argjson a "$after" '{before: $b, after: $a}' >"$OUT/runs/$name.stub.json" || die "stub json $name"
  jq -n --argjson b "$mb" --argjson a "$ma" '{before: $b, after: $a}' >"$OUT/runs/$name.gw-metrics.json" ||
    die "gateway metrics $name"
}

# fresh_redis replaces the Redis Pod, so no container restart back-off carries over, and waits out the hold it causes.
fresh_redis() {
  run k -n "$NS" rollout restart deploy/gateway-redis || die "redis restart"
  run k -n "$NS" rollout status deploy/gateway-redis --timeout=120s || die "redis rollout"
  sleep $((LEASE_TTL_S + 3))
  smoke
}

# redis_stop_and_back NAME... stops Redis without saving, then stamps when it answers PING again, for every run named.
# The stop is known to have happened only if at least one PING after it failed, so that count is the event's proof.
redis_stop_and_back() {
  local b a sb sa last failed=0 n stopped
  sb=$(pod_now); redis SHUTDOWN NOSAVE >>"$LOG" 2>&1; sa=$(pod_now)
  last=$sa
  for _ in $(seq 1 600); do
    b=$(pod_now)
    if redis PING 2>>"$LOG" | grep -q PONG; then
      a=$(pod_now)
      stopped=false
      [ "$failed" -gt 0 ] && stopped=true
      for n in "$@"; do
        event "$n" redis_stop "$sb" "$sa" "$stopped" "failed pings $failed"
        event "$n" redis_back "$last" "$a" true
      done
      return 0
    fi
    failed=$((failed + 1))
    last=$b
    sleep 0.2
  done
  die "Redis did not answer PING again"
}

# redis_down_for SECONDS NAME... keeps Redis unavailable for SECONDS, then stamps when it answers PING again.
# A SHUTDOWN NOSAVE was answered again within a second because the container restarted at once, so in two of three
# repetitions test D's fault window held 4 requests and the scorer rightly called it not exercised.
# Scaling the Deployment to zero holds the outage for as long as the test needs, and Redis keeps no data either way.
# The stop is proven by the Pod's deletion, not by a PING.
# With no Pod, kubectl exec waits up to a minute for one to run, and that wait once stretched a 10s hold to 70s.
# So every PING here gives up after a second.
redis_down_for() {
  local hold=$1 b a sb sa last failed=0 n stopped=false
  shift
  sb=$(pod_now)
  run k -n "$NS" scale deploy/gateway-redis --replicas=0 || die "redis scale to 0"
  run k -n "$NS" wait --for=delete pod -l app=gwha-redis --timeout=60s || die "redis Pod did not go away"
  sa=$(pod_now)
  stopped=true
  sleep "$hold"
  last=$(pod_now)
  run k -n "$NS" scale deploy/gateway-redis --replicas=1 || die "redis scale to 1"
  for _ in $(seq 1 600); do
    b=$(pod_now)
    if k -n "$NS" exec --pod-running-timeout=1s deploy/gateway-redis -- redis-cli PING 2>>"$LOG" | grep -q PONG; then
      a=$(pod_now)
      for n in "$@"; do
        event "$n" redis_stop "$sb" "$sa" "$stopped" "Pod deleted, held down ${hold}s, failed pings after scale-up $failed"
        event "$n" redis_back "$last" "$a" true
      done
      return 0
    fi
    failed=$((failed + 1))
    last=$b
    sleep 0.2
  done
  die "Redis did not answer PING again"
}

# gate_both NAME OTHER runs one health gate and records it for both runs, which start together on the same arm.
gate_both() {
  health_gate "$1" gw || return 1
  cp "$OUT/runs/$1.gate.json" "$OUT/runs/$2.gate.json" || die "gate copy $2"
}

# rediskill REP runs test D on both gates at once: tenant-grl meets only the rate limit, tenant-gcap only the in-flight
# cap, so a fail-open in either cannot hide behind the other's refusal.
rediskill() {
  local name=rediskill-tobe-r$1 cap=rediskillcap-tobe-r$1
  fresh_redis
  gate_both "$name" "$cap" || { log "  $name, $cap: skipped, the arm failed its health gate"; return 0; }
  start_load "$name" "$GW_URL" key-grl stub 100 90s
  start_load "$cap" "$GW_URL" key-gcap stub 100 90s
  sleep 20
  redis_down_for "$REDIS_DOWN_S" "$name" "$cap"
  wait_load "$name" 240
  wait_load "$cap" 240
  smoke
}

# capkill REP runs test E with streams longer than the lease, so the slots held across the Redis restart are kept only
# by renewal and reassertion, and a lease that lapsed would let the cap be exceeded.
capkill() {
  local name=capkill-tobe-r$1 before after
  fresh_redis
  health_gate "$name" gw || { log "  $name: skipped, the arm failed its health gate (runs/$name.gate.json)"; return 0; }
  sleep 3
  stub_reset "$LONGSTUB"
  before=$(stub_stats "$LONGSTUB") || die "stub stats"
  start_load "$name" "$GW_URL" key-cap stublong 40 90s -fresh-conns
  sleep 30
  redis_stop_and_back "$name"
  wait_load "$name" 300
  sleep 3
  after=$(stub_stats "$LONGSTUB") || die "stub stats"
  jq -n --argjson b "$before" --argjson a "$after" '{before: $b, after: $a}' >"$OUT/runs/$name.stub.json" || die "stub json $name"
  smoke
}

# redisfreeze REP runs test F on both gates at once, as rediskill does.
redisfreeze() {
  local name=redisfreeze-tobe-r$1 cap=redisfreezecap-tobe-r$1 b a out="" ok=false
  fresh_redis
  gate_both "$name" "$cap" || { log "  $name, $cap: skipped, the arm failed its health gate"; return 0; }
  start_load "$name" "$GW_URL" key-grl stub 100 60s
  start_load "$cap" "$GW_URL" key-gcap stub 100 60s
  sleep 20
  b=$(pod_now); out=$(redis DEBUG SLEEP 8 2>>"$LOG") && grep -q OK <<<"$out" && ok=true; a=$(pod_now)
  event "$name" freeze "$b" "$a" "$ok" "$out"
  event "$cap" freeze "$b" "$a" "$ok" "$out"
  wait_load "$name" 180
  wait_load "$cap" 180
  smoke
}

# ONLY=rediskill reruns test D alone, on the arm it applies to, after its fault was found too short to exercise.
# The scorer then refuses every other test as missing, which is expected for such a run and not a result.
# It is parsed here, outside the study, so the test that every study line passes the gate first still reads them all.
case "${ONLY:-}" in
  "") D_ONLY=false ;;
  rediskill) D_ONLY=true ;;
  *) die "ONLY=$ONLY: only rediskill is supported" ;;
esac

# --- the study -----------------------------------------------------------------------------------------------------

: >"$OUT/clock-offsets.tsv"
for rep in $(seq 1 "$REPS"); do
  if $D_ONLY; then
    log "== rep $rep test D only"
    apply_arm tobe
    rediskill "$rep"
    continue
  fi
  # The arm order alternates by repetition, so a drift over the run does not always favour the same arm.
  if [ $((rep % 2)) = 1 ]; then order="asis tobe"; else order="tobe asis"; fi
  for arm in $order; do
    log "== rep $rep arm $arm"
    apply_arm "$arm"
    gated "ramp-$arm-r$rep" gw ramp "$arm" "$rep"
    gated "podkill-$arm-r$rep" gw podkill "$arm" "$rep"
    gated "rolling-$arm-r$rep" gw rolling "$arm" "$rep"
    gated "ratelimit-$arm-r$rep" gw limit_test ratelimit "$arm" "$rep" key-rl 30 60s
    gated "cap-$arm-r$rep" gw limit_test cap "$arm" "$rep" key-cap 40 60s
    if [ "$arm" = tobe ]; then
      # Each of these replaces Redis and waits out its hold first, so the gate runs after that inside the scenario.
      rediskill "$rep"
      capkill "$rep"
      redisfreeze "$rep"
    fi
  done
  log "== rep $rep control and direct"
  apply_arm control
  gated "ratelimit-control-r$rep" gw limit_test ratelimit control "$rep" key-rl 30 60s
  gated "cap-control-r$rep" gw limit_test cap control "$rep" key-cap 40 60s
  gated "ramp-direct-r$rep" direct ramp direct "$rep"
done

log "== manifest and score"
k get nodes -o wide >"$OUT/nodes.txt" 2>>"$LOG"
python3 - "$OUT" "$STUDY" "$REPS" "$COMMIT" "$DIRTY" "$TARGET" "$GATEWAY_IMAGE" "$STUB_IMAGE" "$REDIS_REF" <<'EOF' || die "manifest"
import json, sys
out, study, reps, commit, dirty, target, gw, stub, redis = sys.argv[1:]
offsets = {}
for line in open(f"{out}/clock-offsets.tsv"):
    name, off = line.split()
    offsets[name] = float(off)
json.dump({"study": study, "reps": int(reps), "commit": commit, "dirty_files": int(dirty), "target": target,
           "images": {"gateway": gw, "stub": stub, "redis": redis}, "clock_offsets_ms": offsets},
          open(f"{out}/manifest.json", "w"), indent=2)
EOF
python3 -I hack/gateway-ha/score.py "$OUT" | tee "$OUT/score.txt" >>"$LOG"
status=${PIPESTATUS[0]}
log "scorer exit $status (0: every registered number computed; 1: something refused or inconclusive)"
teardown
exit "$status"
