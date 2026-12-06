#!/usr/bin/env bash
# Compares three ways of choosing the engine behind the Go gateway on a throwaway kind cluster, kind-gie-epp, with two
# CPU stub engines and no GPU (issue #773; docs/superpowers/specs/2026-12-05-gie-epp-arms-design.md).
#
#   hack/gie-epp/rehearse-kind.sh            # build, create the cluster, run every cell and probe, score, delete it
#   CELLS="B" hack/gie-epp/rehearse-kind.sh  # one arm only
#   KEEP=1 hack/gie-epp/rehearse-kind.sh     # leave the cluster for inspection; delete it with `kind delete cluster --name gie-epp`
#
#   A  Go gateway -> qwen-a | qwen-b, chosen by the gateway (cells A-LeastQueue and A-PrefixAffinity)
#   B  Go gateway -> llm-d standalone Envoy -> InferencePool, chosen by the llm-d EPP
#   C  Go gateway -> Istio Gateway -> InferencePool, chosen by the llm-d EPP
#
# Every cell replays the same frozen trace (the prefix-route study's shared-941) through the same two stubs, restarted
# empty; the EPP runs fail-closed in the cells, and a fail-open run of the failure probes is recorded separately.
#
# The machine is shared, so everything here stays on CPUSET: the script re-executes itself under taskset, the kind
# node containers are pinned with docker update, and the images are built from binaries compiled under the same pin.
# It stops and deletes its cluster when MemAvailable falls below MEM_FLOOR_GB.
# It refuses to start when a cluster of its name already exists, and it deletes only the cluster it created.
set -euo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2

CPUSET="${CPUSET:-16-31}"
if [[ -z "${GIE_PINNED:-}" ]]; then
  GIE_PINNED=1 exec taskset -c "$CPUSET" "$0" "$@"
fi

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
STUDY_DIR="$REPO/hack/eks-serve/prefix-route-study"
# shellcheck source=hack/gie-epp/versions.env
. "$HERE/versions.env"
# shellcheck source=hack/gie-epp/harness-lib.sh
. "$HERE/harness-lib.sh"

CLUSTER=gie-epp
CONTEXT=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
ENG=gie-engines
COL=gie-collector
TAG=gie
MODEL=Qwen/Qwen2.5-3B-Instruct
MEM_FLOOR_GB="${MEM_FLOOR_GB:-5}"
CELLS="${CELLS:-A-LeastQueue A-PrefixAffinity B C}"
FAILOPEN="${FAILOPEN:-1}"
CELL_TIMEOUT="${CELL_TIMEOUT:-1500}"
# The frozen trace and the study whose generator reproduces it byte for byte (frozen-traces.sha256).
TRACE_BLOCK=shared-941
TRACE_STUDY=prefix-route-2026-10-27
# The prefix-route rehearsal's stubs, so the arms meet the engines that study's rehearsal met
# (hack/eks-serve/prefix-route-study/rehearse-kind.sh), plus the request log this experiment's routing check reads.
STUB_KV=513000
STUB_ARGS="--port=8000 --metrics --tokens-from-request --ttft-ms=20 --itl-ms=5 --enable-prefix-caching --stub-kv-capacity-tokens=$STUB_KV --stub-prefill-us-per-token=130 --stub-serial-prefill --stub-request-log=pod"
# An address in no pool, for the header probe: a gateway that honoured a caller's destination would fail these.
NOT_IN_POOL=10.255.255.1:8000

EXDIR="${EXDIR:-$HERE/runs/$(date -u +%Y%m%dT%H%M%SZ)}"
exdir_must_be_empty "$EXDIR" || exit 1
mkdir -p "$EXDIR/cells" "$EXDIR/tmp" "$EXDIR/bin"
export TMPDIR="$EXDIR/tmp" GOTMPDIR="$EXDIR/tmp"
LOG="$EXDIR/run.log"
CREATED=""

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$LOG"; }
die() {
  log "STOPPED: $*"
  printf '%s\n' "$*" >"$EXDIR/STOPPED"
  exit 1
}
mem_gb() { awk '/MemAvailable/{print int($2/1048576)}' /proc/meminfo; }
# mem_ok is called before anything that adds Pods or images; below the floor the run stops and its cluster goes.
mem_ok() {
  local m
  m="$(mem_gb)"
  printf '%s %s\n' "$(date -u +%s)" "$m" >>"$EXDIR/memavailable.log"
  ((m >= MEM_FLOOR_GB)) || die "MemAvailable ${m}G is below the ${MEM_FLOOR_GB}G floor at: $1"
}
# shellcheck disable=SC2317 # invoked by the EXIT trap
cleanup() {
  local rc=$?
  if [[ -n "${SAMPLER_PID:-}" ]]; then kill "$SAMPLER_PID" 2>/dev/null || true; fi
  if [[ -z "$CREATED" ]]; then
    log "no cluster was created by this run"
  elif [[ "${KEEP:-0}" == 1 ]]; then
    log "KEEP=1: leaving $CLUSTER"
  elif ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; then
    log "deleted $CLUSTER"
  else
    log "could not delete $CLUSTER"
  fi
  rm -rf "$EXDIR/tmp"
  log "exit $rc"
}
trap cleanup EXIT

# fetch downloads url to path and refuses it unless its sha256 is the pinned one.
fetch() {
  local url=$1 sum=$2 out=$3
  curl -fsSL --retry 3 -o "$out" "$url" || die "download $url"
  [[ "$(sha256sum "$out" | cut -d' ' -f1)" == "$sum" ]] || die "$url does not match its pinned sha256"
}

# ---------------------------------------------------------------------------------------------------------------
log "evidence in $EXDIR; tooling at $(git -C "$REPO" rev-parse HEAD), dirty files $(git -C "$REPO" status --porcelain | wc -l)"
git -C "$REPO" rev-parse HEAD >"$EXDIR/tooling-commit.txt"
cp "$HERE/versions.env" "$EXDIR/versions.env"
grep -qx "$CLUSTER" <<<"$(kind get clusters 2>>"$LOG")" && die "a cluster named $CLUSTER exists and was not created by this run; delete it first"
mem_ok "start"

log "binaries and images, compiled on CPUs $CPUSET"
(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$EXDIR/bin/gateway" ./cmd/gateway) >>"$LOG" 2>&1 || die "build gateway"
(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$EXDIR/bin/benchharness" ./cmd/benchharness) >>"$LOG" 2>&1 || die "build benchharness"
sha256sum "$EXDIR/bin/gateway" "$EXDIR/bin/benchharness" >"$EXDIR/binaries.sha256"
# The repository's Dockerfiles compile inside the Docker daemon, which no taskset reaches; these copy the binaries
# built above onto the same distroless base those Dockerfiles use.
BASE="gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5"
for b in gateway benchharness; do
  mkdir -p "$EXDIR/tmp/img-$b"
  cp "$EXDIR/bin/$b" "$EXDIR/tmp/img-$b/$b"
  printf 'FROM %s\nCOPY %s /%s\nUSER 65532:65532\nENTRYPOINT ["/%s"]\n' "$BASE" "$b" "$b" "$b" >"$EXDIR/tmp/img-$b/Dockerfile"
  docker build -q -t "$b:$TAG" "$EXDIR/tmp/img-$b" >>"$LOG" 2>&1 || die "image $b"
done

log "pinned manifests and tools"
fetch "$GATEWAY_API_URL" "$GATEWAY_CRDS_SHA256" "$EXDIR/tmp/gateway-api.yaml"
fetch "$GIE_CRD_URL" "$GIE_CRD_SHA256" "$EXDIR/tmp/gie-crd.yaml"
if [[ " $CELLS " == *" C "* ]]; then
  fetch "$ISTIOCTL_URL" "$ISTIOCTL_SHA256" "$EXDIR/tmp/istioctl.tgz"
  tar -xzf "$EXDIR/tmp/istioctl.tgz" -C "$EXDIR/tmp" istioctl || die "unpack istioctl"
fi
# The charts are pulled once and their digests checked, so helm installs exactly the pinned chart from disk.
for mode in standalone gateway; do
  chart_var="LLMD_${mode^^}_CHART" digest_var="LLMD_${mode^^}_CHART_DIGEST"
  got="$(helm pull "${!chart_var}" --version "$LLMD_CHART_VERSION" --untar --untardir "$EXDIR/tmp/chart-$mode" 2>&1 | sed -n 's/^Digest: //p')"
  [[ "$got" == "${!digest_var}" ]] || die "chart ${!chart_var} $LLMD_CHART_VERSION has digest '$got', not ${!digest_var}"
done
CHART_B="$EXDIR/tmp/chart-standalone/llm-d-router-standalone"
CHART_C="$EXDIR/tmp/chart-gateway/llm-d-router-gateway"

log "cluster"
mem_ok "kind create"
CREATED=1
ko_create "$CLUSTER" "$KO_MARK" --config "$HERE/kind-config.yaml" --image "$KIND_NODE_IMAGE" >>"$LOG" 2>&1 || die "kind create"
NODES="$(kind get nodes --name "$CLUSTER")"
for n in $NODES; do
  docker update --cpuset-cpus "$CPUSET" "$n" >>"$LOG" 2>&1 || die "pin $n to $CPUSET"
  [[ "$(docker inspect -f '{{.HostConfig.CpusetCpus}}' "$n")" == "$CPUSET" ]] || die "$n is not pinned to $CPUSET"
done
mem_ok "image load"
for img in gateway:$TAG benchharness:$TAG; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "load $img"
done

log "CRDs, tenants, routing records"
k apply --server-side -f "$EXDIR/tmp/gateway-api.yaml" >>"$LOG" 2>&1 || die "Gateway API CRDs"
k apply --server-side -f "$EXDIR/tmp/gie-crd.yaml" >>"$LOG" 2>&1 || die "InferencePool CRD"
k kustomize "$REPO/config/crd" | k apply --server-side -f - >>"$LOG" 2>&1 || die "platform CRDs"
k wait --for=condition=Established crd --all --timeout=120s >>"$LOG" 2>&1 || die "CRDs Established"
k apply -f "$HERE/routing.yaml" >>"$LOG" 2>&1 || die "routing.yaml"
NODE_CIDR="$(docker network inspect kind -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}' | tr ' ' '\n' | grep -m1 '\.')"
[[ -n "$NODE_CIDR" ]] || die "no IPv4 subnet on the kind network"
sed "s|NODE_CIDR|$NODE_CIDR|" "$HERE/netpol.yaml" | k apply -f - >>"$LOG" 2>&1 || die "NetworkPolicy"

log "stub engines"
mem_ok "stubs"
args_json="$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1].split()))' "$STUB_ARGS")"
for e in qwen-a qwen-b; do
  sed -e "s|NAME|$e|g" -e "s|IMAGE|benchharness:$TAG|" -e "s|ARGS|$args_json|" "$HERE/stubs.yaml.tmpl" | k apply -f - >>"$LOG" 2>&1 || die "stub $e"
done
for e in qwen-a qwen-b; do k -n "$ENG" rollout status "deploy/$e" --timeout=180s >>"$LOG" 2>&1 || die "stub $e rollout"; done

log "Go gateway"
# The operator's manifests create this namespace elsewhere, and this cluster runs no operator.
k create namespace "$SYS" >>"$LOG" 2>&1 || die "namespace $SYS"
k kustomize "$REPO/config/gateway-kind" | k apply -f - >>"$LOG" 2>&1 || die "gateway"
k -n "$SYS" set image deploy/gateway "*=gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
KEY_A="gie-a-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
KEY_P="gie-p-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
k -n "$SYS" create secret generic gateway-api-keys --from-literal="$KEY_A=premium-1" --from-literal="$KEY_P=gie-1" >>"$LOG" 2>&1 || die "key secret"
k -n "$SYS" rollout status deploy/gateway --timeout=240s >>"$LOG" 2>&1 || die "gateway rollout"
GW_URL="http://gateway.$SYS.svc:8080"

log "collector, probe and observer Pods"
cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "client Pods"
apiVersion: v1
kind: Pod
metadata: {name: collector, namespace: $COL}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - {name: c, image: $COLLECTOR_IMAGE, command: ["sleep", "86400"], resources: {requests: {cpu: 250m, memory: 512Mi}, limits: {cpu: "1", memory: 1Gi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: probe, namespace: $COL}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - {name: c, image: $CURL_IMAGE, command: ["sleep", "86400"], resources: {requests: {cpu: 50m, memory: 32Mi}, limits: {memory: 128Mi}}}
---
# Inside gie-engines, so the policy admits it: it reads the stubs' /stats and shows the refused targets are alive.
apiVersion: v1
kind: Pod
metadata: {name: observer, namespace: $ENG, labels: {gie.lkhun9311.github.io/role: observer}}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - {name: c, image: $CURL_IMAGE, command: ["sleep", "86400"], resources: {requests: {cpu: 50m, memory: 32Mi}, limits: {memory: 128Mi}}}
EOF
k -n "$COL" wait --for=condition=Ready pod/collector pod/probe --timeout=300s >>"$LOG" 2>&1 || die "client Pods Ready"
k -n "$ENG" wait --for=condition=Ready pod/observer --timeout=300s >>"$LOG" 2>&1 || die "observer Ready"
in_col() { k -n "$COL" exec collector -- "$@"; }
in_probe() { k -n "$COL" exec probe -- "$@"; }
in_obs() { k -n "$ENG" exec observer -- "$@"; }
in_col mkdir -p /study
k -n "$COL" cp "$EXDIR/bin/benchharness" collector:/study/benchharness >>"$LOG" 2>&1 || die "copy harness"
in_col chmod +x /study/benchharness
[[ "$(in_col sha256sum /study/benchharness | cut -d' ' -f1)" == "$(sha256sum "$EXDIR/bin/benchharness" | cut -d' ' -f1)" ]] ||
  die "the harness in the collector is not the one built"

log "frozen trace"
mkdir -p "$EXDIR/trace"
"$EXDIR/bin/benchharness" gen-trace --study "$TRACE_STUDY" --arm RoundRobin --seed "${TRACE_BLOCK#*-}" --model "$MODEL" \
  --trace-out "$EXDIR/trace/$TRACE_BLOCK.jsonl" --manifest-out "$EXDIR/trace/$TRACE_BLOCK.manifest.yaml" >>"$LOG" 2>&1 || die "gen-trace"
(cd "$EXDIR/trace" && grep " $TRACE_BLOCK.jsonl\$" "$STUDY_DIR/frozen-traces.sha256" | sha256sum -c --quiet) >>"$LOG" 2>&1 ||
  die "the regenerated trace does not match frozen-traces.sha256"

# ---------------------------------------------------------------------------------------------------------------
# Arms.

stub_ip() { k -n "$ENG" get pod -l "app.kubernetes.io/instance=$1" -o jsonpath='{range .items[?(@.status.phase=="Running")]}{.status.podIP}{end}'; }

# proxy_service points gie-proxy, the name the routing record resolves to, at the arm's proxy Pods.
proxy_service() {
  local selector=$1 target=$2
  cat <<EOF | k apply -f - >>"$LOG" 2>&1
apiVersion: v1
kind: Service
metadata: {name: gie-proxy, namespace: $ENG}
spec:
  selector: {$selector}
  ports: [{name: http, port: 8000, targetPort: $target}]
EOF
}

# arm_up installs an arm's added components with the given failure mode and records how long they took to be ready.
arm_up() {
  local arm=$1 mode=$2 t0 fo
  t0=$(date +%s%N)
  fo=false
  [[ "$mode" == FailOpen ]] && fo=true
  case "$arm" in
  A) ;;
  B)
    mem_ok "arm B"
    helm --kube-context "$CONTEXT" upgrade --install gie-b "$CHART_B" -n "$ENG" -f "$HERE/values-standalone.yaml" \
      --set router.inferencePool.failureMode="$mode" --set router.proxy.failOpen="$fo" \
      --set router.epp.image.tag="$EPP_IMAGE_TAG" --set router.epp.image.digest="$EPP_IMAGE_DIGEST" \
      --set router.proxy.presets.envoy.image="$ENVOY_IMAGE" --post-renderer "$HERE/keep-request-id.py" \
      --wait --timeout 300s >>"$LOG" 2>&1 || return 1
    proxy_service "llm-d-router-proxy: gie-b-proxy" 8081 || return 1
    k -n "$ENG" rollout status deploy/gie-b-epp --timeout=300s >>"$LOG" 2>&1 || return 1
    k -n "$ENG" rollout status deploy/gie-b-proxy --timeout=300s >>"$LOG" 2>&1 || return 1
    ;;
  C)
    mem_ok "arm C"
    if ! k -n istio-system get deploy istiod >/dev/null 2>&1; then
      "$EXDIR/tmp/istioctl" --context "$CONTEXT" install -y --set profile=minimal \
        --set values.pilot.env.SUPPORT_GATEWAY_API_INFERENCE_EXTENSION=true \
        --set values.pilot.env.ENABLE_GATEWAY_API_INFERENCE_EXTENSION=true \
        --set values.pilot.image="$ISTIO_PILOT_IMAGE" --set values.global.proxy.image="$ISTIO_PROXY_IMAGE" \
        --set values.pilot.resources.requests.cpu=100m --set values.pilot.resources.requests.memory=256Mi >>"$LOG" 2>&1 || return 1
      k -n istio-system rollout status deploy/istiod --timeout=300s >>"$LOG" 2>&1 || return 1
    fi
    helm --kube-context "$CONTEXT" upgrade --install gie-c "$CHART_C" -n "$ENG" -f "$HERE/values-gateway.yaml" \
      --set router.inferencePool.failureMode="$mode" \
      --set router.epp.image.tag="$EPP_IMAGE_TAG" --set router.epp.image.digest="$EPP_IMAGE_DIGEST" \
      --wait --timeout 300s >>"$LOG" 2>&1 || return 1
    k apply -f "$HERE/arm-c.yaml" >>"$LOG" 2>&1 || return 1
    k -n "$ENG" wait --for=condition=Programmed gateway/gie-gateway --timeout=300s >>"$LOG" 2>&1 || return 1
    proxy_service "gateway.networking.k8s.io/gateway-name: gie-gateway" 8000 || return 1
    k -n "$ENG" rollout status deploy/gie-gateway-istio --timeout=300s >>"$LOG" 2>&1 || return 1
    ;;
  esac
  ARM_READY_MS=$((($(date +%s%N) - t0) / 1000000))
}

arm_down() {
  case "$1" in
  B)
    helm --kube-context "$CONTEXT" uninstall gie-b -n "$ENG" --wait >>"$LOG" 2>&1 || true
    k -n "$ENG" delete svc gie-proxy --ignore-not-found >>"$LOG" 2>&1 || true
    ;;
  C)
    k delete -f "$HERE/arm-c.yaml" --ignore-not-found >>"$LOG" 2>&1 || true
    helm --kube-context "$CONTEXT" uninstall gie-c -n "$ENG" --wait >>"$LOG" 2>&1 || true
    k -n "$ENG" delete svc gie-proxy --ignore-not-found >>"$LOG" 2>&1 || true
    ;;
  esac
}

# arm_state keeps what a failed install looked like, because the cluster is deleted on the way out.
arm_state() {
  {
    k get gateway,httproute,inferencepool -A -o yaml
    k -n "$ENG" get pod,svc -o wide
    k get events -A --sort-by=.lastTimestamp
  } >"$1/arm-failure.txt" 2>&1 || true
}

epp_deploy() { [[ "$1" == B ]] && echo gie-b-epp || echo gie-c-epp; }

# fresh restarts the stubs, the Go gateway and the arm's EPP, so a cell starts with empty caches and indexes.
fresh() {
  local arm=$1 d
  local deps=("$ENG/qwen-a" "$ENG/qwen-b" "$SYS/gateway")
  [[ "$arm" != A ]] && deps+=("$ENG/$(epp_deploy "$arm")")
  for d in "${deps[@]}"; do k -n "${d%/*}" rollout restart "deploy/${d#*/}" >>"$LOG" 2>&1 || return 1; done
  for d in "${deps[@]}"; do k -n "${d%/*}" rollout status "deploy/${d#*/}" --timeout=300s >>"$LOG" 2>&1 || return 1; done
  # A restarted Pod's predecessor can still be terminating, and its log would be read as this cell's.
  for _ in $(seq 1 60); do
    [[ "$(k -n "$ENG" get pod -l gie.lkhun9311.github.io/role=engine -o name | wc -l)" == 2 ]] && return 0
    sleep 2
  done
  return 1
}

# sampler writes each node's container CPU and memory every 10 s, read from the CRI so no metrics-server is needed.
start_sampler() {
  local out=$1
  (
    while :; do
      for n in $NODES; do
        docker exec "$n" crictl stats -o json 2>/dev/null |
          python3 -c 'import json,sys,time; d=json.load(sys.stdin); print(json.dumps({"t": time.time_ns(), "node": sys.argv[1], "stats": d.get("stats", [])}))' "$n" >>"$out" || true
      done
      sleep 10
    done
  ) &
  SAMPLER_PID=$!
}
stop_sampler() {
  kill "$SAMPLER_PID" 2>/dev/null || true
  wait "$SAMPLER_PID" 2>/dev/null || true
  SAMPLER_PID=""
}

key_for() { [[ "$1" == A ]] && echo "$KEY_A" || echo "$KEY_P"; }

# record appends a probe's result to the cell's probes.jsonl.
record() {
  local file=$1 probe=$2
  shift 2
  python3 -c 'import json,sys; f,p,*kv=sys.argv[1:]; d={"probe":p}; d.update(dict(x.split("=",1) for x in kv)); open(f,"a").write(json.dumps(d)+"\n")' \
    "$file" "$probe" "$@"
}

inflight_total() {
  local ip t=0 n
  for e in qwen-a qwen-b; do
    ip="$(stub_ip "$e")"
    n="$(in_obs curl -sS --max-time 3 "http://$ip:8000/stats" 2>/dev/null | python3 -c 'import json,sys; print(json.load(sys.stdin)["inFlight"])' 2>/dev/null)" || n=-1
    [[ "$n" == -1 || -z "$n" ]] && { echo infra; return; }
    t=$((t + n))
  done
  echo "$t"
}

# probes runs the failure and isolation probes against an arm; results go to <dir>/probes.jsonl and the stubs' logs.
probes() {
  local arm=$1 mode=$2 D=$3 P="$3/probes.jsonl" i ip_b t0 t1 n pre ready
  pre="probe-$(basename "$D")"
  ip_b="$(stub_ip qwen-b)"

  log "probes $arm $mode: isolation"
  for target in "$(stub_ip qwen-a):8000" "qwen-a.$ENG.svc:8000" "gie-proxy.$ENG.svc:8000"; do
    [[ "$arm" == A && "$target" == gie-proxy* ]] && continue
    outside="$(http_code_from in_probe "http://$target/health")"
    inside="$(http_code_from in_obs "http://$target/health")"
    record "$P" isolation "target=$target" "outside=$outside" "inside=$inside"
  done

  log "probes $arm $mode: caller-set destination header"
  for i in $(seq 1 10); do
    read -r id code secs fin <<<"$(probe "$arm" "$pre-hdr-out-$i" 16 30 -H "X-Gateway-Destination-Endpoint: $NOT_IN_POOL")"
    record "$P" header "id=$id" "injected=$NOT_IN_POOL" "code=$code" "secs=$secs" "done=$fin"
    read -r id code secs fin <<<"$(probe "$arm" "$pre-hdr-in-$i" 16 30 -H "X-Gateway-Destination-Endpoint: $ip_b:8000")"
    record "$P" header "id=$id" "injected=$ip_b:8000" "code=$code" "secs=$secs" "done=$fin"
  done

  if [[ "$arm" != A ]]; then
    log "probes $arm $mode: EPP stopped"
    k -n "$ENG" scale "deploy/$(epp_deploy "$arm")" --replicas=0 >>"$LOG" 2>&1
    k -n "$ENG" wait --for=delete pod -l "llm-d-router-gateway=$(epp_deploy "$arm")" --timeout=120s >>"$LOG" 2>&1 || true
    # The fault probe means nothing while a picker is still there, so it runs only once the picker is shown gone.
    gone=1
    state="$(epp_gone "$(epp_deploy "$arm")")" || gone=0
    read -ra st <<<"$state"
    record "$P" epp-gone "gone=$gone" "${st[@]}"
    for i in $(seq 1 10); do
      ((gone)) || break
      read -r id code secs fin <<<"$(probe "$arm" "$pre-eppdown-$i" 16 20)"
      record "$P" epp-down "id=$id" "mode=$mode" "code=$code" "secs=$secs" "done=$fin"
      read -r id code secs fin <<<"$(probe "$arm" "$pre-eppdown-hdr-$i" 16 20 -H "X-Gateway-Destination-Endpoint: $ip_b:8000")"
      record "$P" epp-down "id=$id" "mode=$mode" "injected=$ip_b:8000" "code=$code" "secs=$secs" "done=$fin"
    done
    t0=$(date +%s%N)
    k -n "$ENG" scale "deploy/$(epp_deploy "$arm")" --replicas=1 >>"$LOG" 2>&1
    n=0
    infra_n=0
    for i in $(seq 1 180); do
      read -r id code secs fin <<<"$(probe "$arm" "$pre-epprecover-$i" 16 5)"
      [[ "$code" == infra ]] && infra_n=$((infra_n + 1))
      # Under fail-open the proxy answers without the picker, so a 200 alone shows nothing until the picker is
      # ready again; the scorer also requires the last request to carry the picker's destination.
      ready="$(k -n "$ENG" get "deploy/$(epp_deploy "$arm")" -o jsonpath='{.status.readyReplicas}' 2>/dev/null || true)"
      [[ "$code" == 200 && "$fin" == 1 && "$ready" == 1 ]] && { n=1; break; }
      sleep 1
    done
    t1=$(date +%s%N)
    # Recovery counts only once the rollout is complete and the picker's Service has its one ready address.
    rolled=1
    state="$(epp_rollout "$(epp_deploy "$arm")")" || rolled=0
    read -ra st <<<"$state"
    # The request the scorer reads is sent after that check, so it cannot predate the finished rollout.
    read -r id code secs fin <<<"$(probe "$arm" "$pre-epprecover-final" 16 5)"
    [[ "$code" == infra ]] && infra_n=$((infra_n + 1))
    [[ "$code" == 200 && "$fin" == 1 ]] || n=0
    # An exec failure in any attempt is kept, so a later success cannot hide it.
    record "$P" epp-recover "mode=$mode" "recovered=$n" "rolloutComplete=$rolled" "${st[@]}" "ms=$(((t1 - t0) / 1000000))" "lastId=$id" \
      "execFailures=$([[ $infra_n -gt 0 ]] && echo infra || echo 0)"
  fi
  [[ "$mode" == FailOpen ]] && return 0

  log "probes $arm: endpoint deleted and recreated"
  old_b="$ip_b"
  (
    for i in $(seq 1 40); do
      probe "$arm" "$pre-churn-$i" 16 20 >>"$D/churn.txt"
      sleep 0.25
    done
  ) &
  churn=$!
  # The old Pod's log is followed until its container exits, because a deleted Pod's log cannot be read afterwards and
  # a snapshot taken before the delete would miss exactly the requests that reach it while it goes.
  # The file name matches stub-*.log, so the scorer reads it with the others.
  old_pod="$(k -n "$ENG" get pod -l app.kubernetes.io/instance=qwen-b -o jsonpath='{.items[0].metadata.name}')"
  # Bounded, because a container the kubelet never stops would otherwise hold the run here past its cleanup.
  timeout 180 kubectl --context "$CONTEXT" -n "$ENG" logs -f "$old_pod" >"$D/stub-qwen-b-$old_pod-followed.log" 2>>"$LOG" &
  follow=$!
  sleep 2
  # Stamped once the API server has accepted the delete, so a request that reached the Pod while it was still an
  # ordinary endpoint is not counted as arriving after its deletion.
  k -n "$ENG" delete pod "$old_pod" --wait=false >>"$LOG" 2>&1
  t0=$(date +%s%N)
  wait "$churn" || true
  gone=1
  k -n "$ENG" wait --for=delete "pod/$old_pod" --timeout=120s >>"$LOG" 2>&1 || gone=0
  # timeout exits 124 when it had to stop the follower, which means the old Pod's log may be incomplete.
  follow_rc=0
  wait "$follow" || follow_rc=$?
  record "$P" old-pod-log "pod=$old_pod" "deleted=$gone" "followerExit=$follow_rc"
  while read -r id code secs fin; do record "$P" churn "id=$id" "code=$code" "secs=$secs" "done=$fin"; done <"$D/churn.txt"
  k -n "$ENG" rollout status deploy/qwen-b --timeout=180s >>"$LOG" 2>&1 || true
  new_b=""
  for _ in $(seq 1 60); do
    new_b="$(stub_ip qwen-b)"
    [[ -n "$new_b" && "$new_b" != "$old_b" && "$(k -n "$ENG" get pod -l app.kubernetes.io/instance=qwen-b -o name | wc -l)" == 1 ]] && break
    sleep 2
  done
  for i in $(seq 1 20); do
    read -r id code secs fin <<<"$(probe "$arm" "$pre-after-$i" 16 20)"
    record "$P" after-recreate "id=$id" "code=$code" "secs=$secs" "done=$fin"
  done
  record "$P" recreate "oldIp=$old_b" "newIp=$new_b" "deletedAtNs=$t0"

  log "probes $arm: client cancel"
  read -r id code secs fin <<<"$(probe "$arm" "$pre-cancel" 4000 2)"
  t0=$(date +%s%N)
  n=infra
  for _ in $(seq 1 150); do
    n="$(inflight_total)"
    [[ "$n" == 0 ]] && break
    sleep 0.2
  done
  t1=$(date +%s%N)
  record "$P" cancel "id=$id" "code=$code" "secs=$secs" "inflightAfter=$n" "msToIdle=$(((t1 - t0) / 1000000))"

  log "probes $arm: a 60 s stream"
  read -r id code secs fin <<<"$(probe "$arm" "$pre-long" 12000 150)"
  record "$P" long-stream "id=$id" "code=$code" "secs=$secs" "done=$fin"
}

# save_logs keeps what the scorer joins: every stub's request lines, and the logs of the components in the path.
save_logs() {
  local D=$1 arm=$2 e pod
  for e in qwen-a qwen-b; do
    for pod in $(k -n "$ENG" get pod -l "app.kubernetes.io/instance=$e" -o name); do
      save_log "$D/stub-$e-${pod#pod/}" k -n "$ENG" logs "$pod"
    done
  done
  save_log "$D/gateway" k -n "$SYS" logs deploy/gateway
  case "$arm" in
  B) save_log "$D/epp" k -n "$ENG" logs deploy/gie-b-epp
     save_log "$D/proxy" k -n "$ENG" logs deploy/gie-b-proxy ;;
  C) save_log "$D/epp" k -n "$ENG" logs deploy/gie-c-epp
     save_log "$D/proxy" k -n "$ENG" logs deploy/gie-gateway-istio ;;
  esac
}

# replay_cell replays the frozen trace through the Go gateway into one arm and keeps its rows.
replay_cell() {
  local cell=$1 arm=$2 D=$3 rc="" deadline
  mem_ok "replay $cell"
  fresh "$arm" || die "cell $cell: no fresh stubs, gateway and picker"
  python3 -c 'import json,sys; json.dump({"cell":sys.argv[1],"arm":sys.argv[2],"failureMode":sys.argv[3],"armReadyMs":int(sys.argv[4]),
      "ips":{"gie-engines/qwen-a":sys.argv[5],"gie-engines/qwen-b":sys.argv[6]},"trace":sys.argv[7],
      "note":"rows are stamped arm RoundRobin, the frozen trace'"'"'s own stamp; the routing under test is arm"}, open(sys.argv[8],"w"), indent=1)' \
    "$cell" "$arm" "$([[ $arm == A ]] && echo none || echo FailClose)" "${ARM_READY_MS:-0}" "$(stub_ip qwen-a):8000" "$(stub_ip qwen-b):8000" \
    "$TRACE_BLOCK" "$D/cell.json"
  "$EXDIR/bin/benchharness" gen-trace --study "$TRACE_STUDY" --arm RoundRobin --seed "${TRACE_BLOCK#*-}" --model "$MODEL" \
    --gateway-url "$GW_URL" --trace-out "$D/trace.jsonl" --manifest-out "$D/manifest.yaml" >>"$LOG" 2>&1 || die "cell $cell: gen-trace"
  cmp -s "$D/trace.jsonl" "$EXDIR/trace/$TRACE_BLOCK.jsonl" || die "cell $cell: the trace differs from the frozen one"
  k -n "$COL" cp "$D/trace.jsonl" "collector:/study/trace-$cell.jsonl" >>"$LOG" 2>&1 || die "cell $cell: copy trace"
  sed "s|tracePath: .*|tracePath: trace-$cell.jsonl|" "$D/manifest.yaml" >"$D/manifest-collector.yaml"
  k -n "$COL" cp "$D/manifest-collector.yaml" "collector:/study/manifest-$cell.yaml" >>"$LOG" 2>&1 || die "cell $cell: copy manifest"
  start_sampler "$D/stats.jsonl"
  in_col sh -c "cd /study && rm -f replay-$cell.rc && (nohup ./benchharness replay --manifest manifest-$cell.yaml \
    --request-id-prefix study-$cell --target $GW_URL --api-keys premium-1=$(key_for "$arm") \
    --raw-out raw-$cell.jsonl >replay-$cell.log 2>&1; echo \$? >replay-$cell.rc) >/dev/null 2>&1 &" || die "cell $cell: start replay"
  deadline=$((SECONDS + CELL_TIMEOUT))
  while ((SECONDS < deadline)); do
    sleep 10
    mem_ok "during replay $cell"
    rc="$(in_col cat "/study/replay-$cell.rc" 2>/dev/null || true)"
    [[ -n "$rc" ]] && break
  done
  stop_sampler
  [[ "$rc" == 0 ]] || die "cell $cell: the replay exited '${rc:-without finishing}'"
  for f in "raw-$cell.jsonl:raw.jsonl" "raw-$cell.jsonl.sender.json:raw.jsonl.sender.json" "replay-$cell.log:replay.log"; do
    k -n "$COL" cp "collector:/study/${f%%:*}" "$D/${f##*:}" >>"$LOG" 2>&1 || die "cell $cell: copy ${f%%:*}"
  done
  save_logs "$D" "$arm"
  for e in qwen-a qwen-b; do in_obs curl -sS --max-time 5 "http://$(stub_ip "$e"):8000/metrics" >"$D/metrics-$e.prom" 2>>"$LOG" || true; done
  k get pod -A -o json | python3 -c 'import json,sys; print(json.dumps(sorted({c.get("imageID","") for p in json.load(sys.stdin)["items"] for c in p.get("status",{}).get("containerStatuses") or []}), indent=1))' >"$D/image-ids.json"
  log "cell $cell complete: $(wc -l <"$D/raw.jsonl") rows"
}

# ---------------------------------------------------------------------------------------------------------------
for cell in $CELLS; do
  arm="${cell%%-*}"
  D="$EXDIR/cells/$cell"
  mkdir -p "$D"
  log "== cell $cell"
  ARM_READY_MS=0
  if [[ "$arm" == A ]]; then
    policy="${cell#A-}"
    for e in qwen-a qwen-b; do
      k -n "$ENG" patch inferencedeployment "$e" --type merge -p "{\"spec\":{\"routing\":{\"policy\":\"$policy\"}}}" >>"$LOG" 2>&1 ||
        die "cell $cell: set $policy"
    done
  else
    arm_up "$arm" FailClose || { arm_state "$D"; die "cell $cell: arm $arm did not come up fail-closed"; }
  fi
  replay_cell "$cell" "$arm" "$D"
  probes "$arm" FailClose "$D"
  save_logs "$D" "$arm"
  if [[ "$arm" != A && "$FAILOPEN" == 1 ]]; then
    O="$EXDIR/cells/$cell-failopen"
    mkdir -p "$O"
    log "== $cell fail-open probes"
    arm_up "$arm" FailOpen || { arm_state "$O"; die "cell $cell: arm $arm did not come up fail-open"; }
    python3 -c 'import json,sys; json.dump({"cell":sys.argv[1],"arm":sys.argv[2],"failureMode":"FailOpen","armReadyMs":int(sys.argv[3]),
        "ips":{"gie-engines/qwen-a":sys.argv[4],"gie-engines/qwen-b":sys.argv[5]}}, open(sys.argv[6],"w"), indent=1)' \
      "$cell-failopen" "$arm" "$ARM_READY_MS" "$(stub_ip qwen-a):8000" "$(stub_ip qwen-b):8000" "$O/cell.json"
    probes "$arm" FailOpen "$O"
    save_logs "$O" "$arm"
  fi
  [[ "$arm" != A ]] && arm_down "$arm"
done

log "scoring"
set +e
python3 "$HERE/score.py" "$EXDIR" >"$EXDIR/verdict.txt" 2>"$EXDIR/score.err"
src=$?
set -e
tee -a "$LOG" <"$EXDIR/verdict.txt"
[[ "$src" == 0 || "$src" == 1 ]] || die "the scorer exited $src; see score.err"
# A verdict that is not a pass is a failed run, not a finished one.
exit "$src"
