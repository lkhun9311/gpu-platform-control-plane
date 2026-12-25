#!/usr/bin/env bash
# OTel export under load on kind: many traced requests through the gateway, and the usage counters through a real
# collector, each checked against what the client saw and what the usage ledger holds.
#
# hack/tracing-kind.sh showed one request's trace reaching Jaeger, and the usage OTLP export was only tested in-process.
# This run sends N requests (default 300) at concurrency C (default 16) from a client Pod inside the cluster, each with
# a traceparent whose trace id it chose, then reads every trace back from Jaeger, the ledger from /usage/records, the
# last exported usage counters from the collector's file exporter, and the collector's own failure counters.
#
#   bash hack/otel-load-kind.sh                     writes hack/otel-load-kind-<UTC time>/
#   N=1000 C=32 KEEP=1 bash hack/otel-load-kind.sh  more load, and the cluster is kept for inspection
#
# verdict.json is PASS only when every request was answered, every trace id is in Jaeger, the ledger equals the
# client, the last OTLP counters equal the ledger, and nothing reports an export failure.
# A measurement that could not be taken is a FAIL reason, never a zero.
# The cluster is deleted at the end unless KEEP=1.
#
#   BLOCKS="control graceful abrupt control graceful abrupt control graceful abrupt" C=64 bash hack/otel-load-kind.sh
#                                                   the collector outage cell (experiments/otel-collector-fault/CONTRACT.md)
#
# BLOCKS replaces the one burst with paced blocks of PACE_RPS for BLOCK_S each, each followed by quiet until the
# gateway's span counters stop moving (at most SETTLE_S).
# A graceful block scales the collector to zero FAULT_AT_S into the block, so it gets SIGTERM and its own shutdown
# flush; an abrupt block first SIGKILLs the collector process from the reader sidecar before the scale-down.
# Both hold it at zero until FAULT_HOLD_S after the fault began, scale it back and wait for it, stamping each step;
# a control block leaves it alone.
# N is then the blocks' total, and the cell's verdict, cell-verdict.json from experiments/otel-collector-fault/score.py,
# decides the exit status, because the run's own verdict.json fails by design whenever a fault lost a trace.
#
#   TARGET=existing KUBE_CONTEXT=ctx CONFIRM_CONTEXT=ctx IMAGE_PREFIX=registry/path IMAGE_TAG=tag \
#     IMAGE_COMMIT=sha [NETPOL_ALLOW_ALL=yes] bash hack/otel-load-kind.sh
#                                                   the same run on a cluster someone else made, such as an EKS session's
#
# TARGET=existing creates no cluster and builds no image.
# It pulls controller, gateway and benchharness from IMAGE_PREFIX at IMAGE_TAG, which must have been built from
# IMAGE_COMMIT, and that must be HEAD, because nothing here can read the commit back out of an image.
# It refuses a context whose kueue-system, operator, tracing or tenant namespaces already exist, because it installs
# Kueue, the CRDs, the operator and the gateway itself and a copy another run left would conflict with them.
# At the end it deletes only what it labelled as its own: the tracing and tenant namespaces and the two policies,
# plus the two Secrets it made; Kueue, the CRDs, the operator and the gateway stay, as hack/e2e-kind/run.sh leaves them.
# NETPOL_ALLOW_ALL=yes puts an allow-all NetworkPolicy in every namespace the run uses before any Pod starts there,
# for a VPC CNI in strict mode, which denies every Pod that no policy selects.
# Functions reached only through trap and wait_for look unused to shellcheck.
# shellcheck disable=SC2329
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

TARGET=${TARGET:-kind}
CLUSTER=${CLUSTER:-otelload}
CTX=kind-$CLUSTER
KEEP=${KEEP:-0}
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}
N=${N:-300}
C=${C:-16}
# The OTLP metric reader's interval, short so the run does not wait a minute for the SDK default's next export.
EXPORT_INTERVAL_MS=${EXPORT_INTERVAL_MS:-5000}
# usage=request makes the stub send its usage chunk only when asked, as vLLM does, so the client's own ask is what
# brings the token counts back to it.
STUB_URI=${STUB_URI:-"stub://profile?tokens=16&ttft-ms=5&itl-ms=2&usage=request"}
TAG=tracing
OP_IMG=controller:$TAG
GW_IMG=gateway:$TAG
STUB_IMG=benchharness:$TAG
OUT=${OUT:-hack/otel-load-$TARGET-$(date -u +%Y%m%dT%H%M%SZ)}
SYS=gpu-platform-control-plane-system
OTLP=http://otel-collector.tracing.svc:4317
USAGE_TOKEN=otel-load-usage-token
# Two tenants, each with its own namespace and model, so the comparison is per tenant and model and not only a total.
TENANTS="otel-a otel-b"
RUN_ID=$(python3 -c 'import secrets; print(secrets.token_hex(4))')
LOAD_TIMEOUT=${LOAD_TIMEOUT:-900}
JAEGER_WAIT=${JAEGER_WAIT:-120}
# The label on everything TARGET=existing deletes at the end, so a namespace of the same name another run made is
# never deleted by this one.
OWN_LABEL=otel-load.lkhun9311.github.io/run
NETPOL_ALLOW_ALL=${NETPOL_ALLOW_ALL:-no}
TOOLS="kind kubectl docker python3"
BLOCKS=${BLOCKS:-}
CONTRACT=${CONTRACT:-experiments/otel-collector-fault/contract.json}
# The defaults are the registered cell's (experiments/otel-collector-fault/contract.json).
PACE_RPS=${PACE_RPS:-10}
BLOCK_S=${BLOCK_S:-210}
FAULT_AT_S=${FAULT_AT_S:-30}
FAULT_HOLD_S=${FAULT_HOLD_S:-90}
# This is the gates.A2.max_follow_wait_s bound registered in the collector fault contract.
MAX_FOLLOW_WAIT_S=15
# The longest a block may wait after its load for the gateway's span counters to stop moving; a block whose counters
# never settle is refused by the cell's scorer rather than read while spans are still queued.
SETTLE_S=${SETTLE_S:-180}
# ENGINE=vllm puts the first tenant on the pinned vLLM engine on one A10G, so the spans cross a real engine's stream.
# The second tenant stays on the stub, because the card is one and the comparison is per tenant either way.
# MAX_TOKENS caps each answer, which the stub does by its own profile and a real engine only when asked.
ENGINE=${ENGINE:-stub}
case "$ENGINE" in
  stub) MAX_TOKENS=${MAX_TOKENS:-} ;;
  vllm)
    [ "$TARGET" = existing ] || [ "${1:-}" = --render-vllm ] ||
      { echo "ABORT: ENGINE=vllm needs a GPU node, so TARGET=existing" >&2; exit 1; }
    MAX_TOKENS=${MAX_TOKENS:-16}
    ;;
  *) echo "ABORT: ENGINE must be stub or vllm, not '$ENGINE'" >&2; exit 1 ;;
esac
case "$MAX_TOKENS" in "" | [1-9] | [1-9][0-9] | [1-9][0-9][0-9]) ;; *) echo "ABORT: MAX_TOKENS must be 1 to 999" >&2; exit 1 ;; esac
VLLM_IMAGE=vllm/vllm-openai@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967
VLLM_REVISION=aa8e72537993ba99e69dfaafa59ed015b17504d1
COLLECTOR_LOG_ERE=$'^(Timestamp: |[0-9]{4}-[0-9]{2}-[0-9]{2}T[^[:space:]]+\t(debug|info|warn|error)\t)'

render_vllm_tenant() {
  local t=$1
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $t-quota}
spec:
  tenant: $t
  targetNamespace: serving-$t
  gpuClass: a10g
  limits: {gpuCount: 1}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: model-$t, namespace: serving-$t}
spec:
  model:
    name: model-$t
    storageUri: hf://Qwen/Qwen2.5-3B-Instruct
  image: $VLLM_IMAGE
  gpuClass: a10g
  gpuCount: 1
  replicas: 1
  port: 8000
  engine:
    vllm:
      profile: v0.27.1-a10g
      modelRevision: $VLLM_REVISION
EOF
}

render_client_script() {
  cat <<'SH'
#!/bin/sh
n_workers=$1
target=$2
plan=${3:-/work/plan.tsv}
mkdir -p /work/out
cs() { read -r up _ </proc/uptime; echo "${up%.*}${up#*.}"; }
t0=$(( $(cs) + 100 ))
[ -n "${4:-}" ] && echo "$t0" >"/work/out/t0.$4"
w=0
while [ "$w" -lt "$n_workers" ]; do
  awk -v w="$w" -v c="$n_workers" 'NR % c == w' "$plan" | while IFS="$(printf '\t')" read -r idx tid pid tenant model rid plen off blk; do
    if [ -n "$off" ]; then
      wait_cs=$(( t0 + off - $(cs) ))
      [ "$wait_cs" -gt 0 ] && sleep "$((wait_cs / 100)).$(printf %02d $((wait_cs % 100)))"
    fi
    content=$(head -c "$plen" /dev/zero | tr '\0' x)
    body="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$content\"}]MAXTOK,\"stream\":true,\"stream_options\":{\"include_usage\":true}}"
    start=$(cs)
    wget -S -T 60 -O "/work/out/$idx.body" \
      --header "Authorization: Bearer $tenant-key" --header 'Content-Type: application/json' \
      --header "X-Request-Id: $rid" --header "traceparent: 00-$tid-$pid-01" \
      --post-data "$body" "$target" 2>"/work/out/$idx.hdr"
    rc=$?
    echo "$idx $start $(cs)" >>"/work/out/time.$w"
    echo "$idx $rc" >>"/work/out/exit.$w"
  done &
  w=$((w + 1))
done
wait
touch /work/out/done
SH
}

substitute_max_tokens() {
  local path=$1 max_tokens=$2
  if [ -n "$max_tokens" ]; then
    sed -i "s/]MAXTOK,/],\\\\\"max_tokens\\\\\":$max_tokens,/" "$path"
  else
    sed -i 's/]MAXTOK,/],/' "$path"
  fi
  ! grep -q MAXTOK "$path"
}

# The render-only entry point exercises production renderers without reaching any cluster-facing validation or command.
if [ "${1:-}" = --render-vllm ]; then
  [ "$#" -eq 2 ] || { echo "usage: $0 --render-vllm OUTPUT_DIR" >&2; exit 2; }
  mkdir -p "$2"
  render_vllm_tenant otel-a >"$2/manifests.yaml" || exit 1
  render_client_script >"$2/run.sh" || exit 1
  substitute_max_tokens "$2/run.sh" "$MAX_TOKENS" || exit 1
  exit 0
fi

case "$TARGET" in
  kind) ;;
  existing)
    [ -n "${KUBE_CONTEXT:-}" ] || { echo "ABORT: TARGET=existing needs KUBE_CONTEXT" >&2; exit 1; }
    # The confirmation is a second spelling of the name, so a context left in the environment cannot be run on by
    # accident.
    [ "${CONFIRM_CONTEXT:-}" = "$KUBE_CONTEXT" ] ||
      { echo "ABORT: set CONFIRM_CONTEXT=$KUBE_CONTEXT to run on that cluster" >&2; exit 1; }
    for v in IMAGE_PREFIX IMAGE_TAG IMAGE_COMMIT; do
      [ -n "${!v:-}" ] || { echo "ABORT: TARGET=existing needs $v; it pulls its images by reference" >&2; exit 1; }
    done
    case "$NETPOL_ALLOW_ALL" in yes | no) ;; *) echo "ABORT: NETPOL_ALLOW_ALL must be yes or no" >&2; exit 1 ;; esac
    CTX=$KUBE_CONTEXT
    OP_IMG=$IMAGE_PREFIX/controller:$IMAGE_TAG
    GW_IMG=$IMAGE_PREFIX/gateway:$IMAGE_TAG
    STUB_IMG=$IMAGE_PREFIX/benchharness:$IMAGE_TAG
    # docker stays, because the collector's config is still validated by its own image before anything is applied.
    TOOLS="kubectl docker python3"
    ;;
  *) echo "ABORT: TARGET must be kind or existing, not '$TARGET'" >&2; exit 1 ;;
esac

for tool in $TOOLS; do
  command -v "$tool" >/dev/null || { echo "ABORT: $tool not found" >&2; exit 1; }
done
python3 -c 'import yaml' 2>/dev/null || { echo "ABORT: python3 has no yaml module" >&2; exit 1; }
[ -f "$CONTRACT" ] || { echo "ABORT: collector fault contract not found at $CONTRACT" >&2; exit 1; }
[ -x "$KUSTOMIZE" ] || { echo "ABORT: kustomize not found at $KUSTOMIZE; set KUSTOMIZE" >&2; exit 1; }
case "$N$C" in *[!0-9]*) echo "ABORT: N and C must be positive integers" >&2; exit 1 ;; esac
[ "$N" -ge 1 ] && [ "$C" -ge 1 ] || { echo "ABORT: N and C must be positive integers" >&2; exit 1; }
if [ -n "$BLOCKS" ]; then
  for b in $BLOCKS; do
    case "$b" in
      control | graceful | abrupt) ;;
      *) echo "ABORT: BLOCKS holds '$b'; each block is control, graceful or abrupt" >&2; exit 1 ;;
    esac
  done
  case "$PACE_RPS$BLOCK_S$FAULT_AT_S$FAULT_HOLD_S$SETTLE_S" in
    *[!0-9]*) echo "ABORT: PACE_RPS, BLOCK_S, FAULT_AT_S, FAULT_HOLD_S and SETTLE_S must be whole numbers" >&2; exit 1 ;;
  esac
  [ "$PACE_RPS" -ge 1 ] && [ "$BLOCK_S" -ge 1 ] || { echo "ABORT: PACE_RPS and BLOCK_S must be at least 1" >&2; exit 1; }
  # The fault must end inside its block, or the block's last requests would not show recovery.
  [ $((FAULT_AT_S + FAULT_HOLD_S)) -lt "$BLOCK_S" ] ||
    { echo "ABORT: FAULT_AT_S + FAULT_HOLD_S must be less than BLOCK_S" >&2; exit 1; }
  N=$(( $(wc -w <<<"$BLOCKS") * PACE_RPS * BLOCK_S ))
  export JAEGER_MEMORY=${JAEGER_MEMORY:-2Gi}
fi
# The list is read whole before grep, because under pipefail grep -q's early exit can SIGPIPE kind and turn a match
# into a failed pipeline, which would read an existing cluster as absent.
if [ "$TARGET" = kind ] && grep -qxF -- "$CLUSTER" <<<"$(kind get clusters)"; then
  echo "ABORT: a kind cluster named $CLUSTER exists; this run creates its own and will not reuse one" >&2
  exit 1
fi

mkdir -p "$OUT"
cp "$CONTRACT" "$OUT/contract.json" || { echo "ABORT: could not record collector fault contract $CONTRACT" >&2; exit 1; }
LOG=$OUT/run.log
WORK=$(mktemp -d)
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
die() { log "ABORT: $*"; exit 1; }
k() { kubectl --context "$CTX" "$@"; }
CREATED=0
# Set once TARGET=existing has made its first object, so a run refused before that deletes nothing.
OWNED=0
cleanup() {
  rm -rf "$WORK"
  if [ "$CREATED" = 1 ] && [ "$KEEP" != 1 ]; then
    log "deleting kind cluster $CLUSTER"
    ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "kind delete failed; delete $CLUSTER by hand"
  fi
  if [ "$OWNED" = 1 ] && [ "$KEEP" != 1 ]; then
    log "deleting what this run labelled $OWN_LABEL=$RUN_ID on $CTX"
    # The policies go first and are waited on, because the operator still runs and releases their finalizers, and
    # their namespaces' ResourceQuotas go with them.
    k delete gpuquotapolicies -l "$OWN_LABEL=$RUN_ID" --ignore-not-found --wait=true --timeout=120s >>"$LOG" 2>&1 ||
      log "the policies labelled $OWN_LABEL=$RUN_ID were not deleted within 120s"
    k delete namespace -l "$OWN_LABEL=$RUN_ID" --wait=false >>"$LOG" 2>&1 ||
      log "the namespaces labelled $OWN_LABEL=$RUN_ID were not deleted"
    # The operator's namespace was refused if it existed, so these two Secrets are this run's.
    k -n "$SYS" delete secret gateway-api-keys usage-token --ignore-not-found >>"$LOG" 2>&1 ||
      log "the gateway's key and usage token Secrets were not deleted"
  fi
}
trap cleanup EXIT
# A caller's timeout ends this run with TERM, and only an exit through the trap deletes what it made on a cluster
# that outlives it.
# The kind path keeps its own behaviour, since its cluster goes with it either way.
if [ "$TARGET" = existing ]; then
  trap 'exit 130' INT
  trap 'exit 143' TERM
fi

setimage() {
  python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    if d["kind"] == "Deployment":
        c = d["spec"]["template"]["spec"]["containers"][0]
        c["image"] = sys.argv[1]
        c["imagePullPolicy"] = "IfNotPresent"
print(yaml.safe_dump_all(docs))' "$1"
}
wait_for() {
  local what=$1 timeout=$2; shift 2
  local end=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$end" ]; do
    "$@" && return 0
    sleep 3
  done
  log "timed out after ${timeout}s waiting for $what"
  return 1
}
probe() { k -n tracing exec deploy/probe -- "$@"; }

# The collector as config/tracing-kind ships it, plus three kind-only changes made here rather than in the shared
# manifests: a file exporter on the metrics pipeline, because the debug exporter's log text is not a format to read
# counter values from; the collector's own telemetry on 0.0.0.0:8888, stated rather than left to a default that has
# moved between releases; and a busybox sidecar sharing the file's volume, because the collector image has no shell.
collector_overlay() {
  python3 -c '
import os, sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    name = d["metadata"]["name"]
    if d["kind"] == "ConfigMap" and name == "otel-collector":
        cfg = yaml.safe_load(d["data"]["config.yaml"])
        cfg["exporters"]["file/usage"] = {"path": "/otel-out/metrics.jsonl"}
        cfg["service"]["pipelines"]["metrics"]["exporters"].append("file/usage")
        cfg["service"]["telemetry"] = {"metrics": {"readers": [
            {"pull": {"exporter": {"prometheus": {"host": "0.0.0.0", "port": 8888}}}}]}}
        d["data"]["config.yaml"] = yaml.safe_dump(cfg, sort_keys=False)
        open(sys.argv[1], "w").write(d["data"]["config.yaml"])
    if d["kind"] == "Deployment" and name == "otel-collector":
        spec = d["spec"]["template"]["spec"]
        col = spec["containers"][0]
        col.setdefault("volumeMounts", []).append({"name": "otel-out", "mountPath": "/otel-out"})
        open(sys.argv[2], "w").write(col["image"])
        spec["volumes"].append({"name": "otel-out", "emptyDir": {}})
        # One process namespace, so the abrupt fault can SIGKILL the collector from the reader: the kubelet sends
        # SIGTERM first even to a force-deleted Pod, and on kind the collector finished its shutdown in that moment.
        spec["shareProcessNamespace"] = True
        # The reader exits on SIGTERM: a bare sleep as PID 1 ignores it, and the Pod then outlived a graceful stop by its
        # whole 30 s grace, so a rehearsal timed the sidecar and not the collector.
        spec["containers"].append({"name": "reader", "image": "busybox:1.37.0", "imagePullPolicy": "IfNotPresent",
            "command": ["sh", "-c", "trap \"exit 0\" TERM; while :; do sleep 1; done"],
            "volumeMounts": [{"name": "otel-out", "mountPath": "/otel-out"}]})
    # BLOCKS keeps the traces of every block in Jaeger memory until the end, several times what the default run keeps.
    if d["kind"] == "Deployment" and name == "jaeger" and os.environ.get("JAEGER_MEMORY"):
        d["spec"]["template"]["spec"]["containers"][0]["resources"]["limits"]["memory"] = os.environ["JAEGER_MEMORY"]
print(yaml.safe_dump_all(docs))' "$WORK/collector-config.yaml" "$WORK/collector-image"
}

# TARGET=existing only: the collector and Jaeger kept off every node of the GPU groups.
# The GPU taint already keeps an untolerating Pod off them, so a toleration added to either manifest later is refused
# here rather than left to place them on a paid node; the affinity says the same by label, which holds even on a GPU
# node someone has untainted.
# The labels are the three the GPU groups carry in infra/aws/cluster/eks.tf, and the CPU group carries none of them.
placement_overlay() {
  python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
seen = set()
for d in docs:
    name = d["metadata"]["name"]
    if d["kind"] == "Deployment" and name in ("otel-collector", "jaeger"):
        spec = d["spec"]["template"]["spec"]
        if spec.get("tolerations"):
            sys.exit("%s carries tolerations %r, and this run keeps it off the GPU nodes" % (name, spec["tolerations"]))
        if spec.get("affinity") or spec.get("nodeSelector"):
            sys.exit("%s already sets its own placement, which this overlay would silently replace" % name)
        spec["affinity"] = {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {"nodeSelectorTerms": [
            {"matchExpressions": [{"key": k, "operator": "DoesNotExist"} for k in (
                "platform.lkhun9311.github.io/gpu", "platform.lkhun9311.github.io/train",
                "platform.lkhun9311.github.io/gpu-sharing")]}]}}}
        seen.add(name)
if seen != {"otel-collector", "jaeger"}:
    sys.exit("the tracing manifests no longer hold both the otel-collector and jaeger Deployments: %r" % sorted(seen))
print(yaml.safe_dump_all(docs))'
}

# own_ns NAME: TARGET=existing creates NAME labelled as this run's, so the cleanup deletes it and nothing else.
own_ns() {
  k create namespace "$1" >>"$LOG" 2>&1 && OWNED=1 && k label namespace "$1" "$OWN_LABEL=$RUN_ID" >>"$LOG" 2>&1 &&
    enrol_ns "$1"
}
# enrol_ns NAME: with NETPOL_ALLOW_ALL=yes, the allow-all policy strict mode needs, before any Pod starts in NAME.
# The policy exists before the Pods, so no Pod's first connections depend on how soon the agent applies a later one.
enrol_ns() {
  [ "$NETPOL_ALLOW_ALL" = yes ] || return 0
  k apply -f - >>"$LOG" 2>&1 <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: otel-load-allow-all, namespace: $1}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress: [{}]
  egress: [{}]
EOF
}

{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_tracked_files=$(git status --porcelain --untracked-files=no -- cmd internal config hack/otel-load-kind.sh | wc -l)"
  echo "run_id=$RUN_ID"
  echo "n=$N c=$C export_interval_ms=$EXPORT_INTERVAL_MS"
  echo "stub=$STUB_URI"
  echo "engine=$ENGINE max_tokens=${MAX_TOKENS:-none}"
  echo "tenants=$TENANTS"
} >"$OUT/provenance.txt"

if [ "$TARGET" = existing ]; then
  # The kind path records this count; a run on a cluster that bills is refused instead, because its evidence would be
  # of no commit.
  dirty=$(git status --porcelain --untracked-files=no -- cmd internal config hack/otel-load-kind.sh) ||
    die "could not read the tree's state"
  [ -z "$dirty" ] || die "uncommitted changes under cmd/, internal/, config/ or this script; TARGET=existing runs only a commit"
  [ "$IMAGE_COMMIT" = "$(git rev-parse HEAD)" ] ||
    die "IMAGE_COMMIT=$IMAGE_COMMIT is not HEAD $(git rev-parse HEAD), so the images are not of the commit this run records"
  server=$(k version -o json 2>>"$LOG" | python3 -c 'import json, sys; print(json.load(sys.stdin)["serverVersion"]["gitVersion"])' 2>>"$LOG") ||
    die "the API server of $CTX did not answer"
  for ns in tracing kueue-system "$SYS" $(for t in $TENANTS; do echo "serving-$t"; done); do
    found=$(k get namespace "$ns" --ignore-not-found -o name 2>>"$LOG") || die "could not read namespace $ns on $CTX"
    [ -z "$found" ] || die "namespace $ns already exists on $CTX; this run installs its own and conflicts with another's"
  done
  # A cluster-scoped policy outlives its tenant's namespace, so a name left by another run is refused by name too.
  if k get crd gpuquotapolicies.platform.lkhun9311.github.io >/dev/null 2>&1; then
    for t in $TENANTS; do
      found=$(k get gpuquotapolicy "$t-quota" --ignore-not-found -o name 2>>"$LOG") || die "could not read policy $t-quota"
      [ -z "$found" ] || die "GPUQuotaPolicy $t-quota already exists on $CTX"
    done
  fi
  nodes=$(k get nodes -o json 2>>"$LOG" | python3 -c '
import json, sys
for n in json.load(sys.stdin)["items"]:
    l = n["metadata"].get("labels", {})
    taints = ",".join("%s=%s:%s" % (t["key"], t.get("value", ""), t["effect"]) for t in n["spec"].get("taints", []))
    print("node=%s instance_type=%s nodegroup=%s taints=%s" % (n["metadata"]["name"],
          l.get("node.kubernetes.io/instance-type", "none"), l.get("eks.amazonaws.com/nodegroup", "none"), taints or "none"))
' 2>>"$LOG") || die "could not read the nodes of $CTX"
  {
    echo "target=existing"
    echo "context=$CTX"
    echo "server_version=$server"
    echo "images=$OP_IMG $GW_IMG $STUB_IMG"
    echo "image_commit=$IMAGE_COMMIT"
    echo "netpol_allow_all=$NETPOL_ALLOW_ALL"
    echo "$nodes"
  } >>"$OUT/provenance.txt"
fi
cat "$OUT/provenance.txt" >>"$LOG"

log "== collector overlay, validated before any cluster exists"
"$KUSTOMIZE" build config/tracing-kind | collector_overlay >"$WORK/tracing.yaml" || die "collector overlay"
cp "$WORK/collector-config.yaml" "$OUT/collector-config.yaml"
# A config the collector rejects would otherwise surface only as a crash-looping Pod after the cluster is up.
docker run --rm -v "$WORK/collector-config.yaml:/conf/config.yaml:ro" "$(cat "$WORK/collector-image")" \
  validate --config=/conf/config.yaml >>"$LOG" 2>&1 || die "the collector refused the overlaid config"

if [ "$TARGET" = kind ]; then
  log "== images"
  docker build -q -t "$OP_IMG" . >>"$LOG" 2>&1 || die "build $OP_IMG"
  docker build -q -t "$GW_IMG" -f Dockerfile.gateway . >>"$LOG" 2>&1 || die "build $GW_IMG"
  docker build -q -t "$STUB_IMG" -f Dockerfile.benchharness . >>"$LOG" 2>&1 || die "build $STUB_IMG"

  log "== cluster $CLUSTER"
  ko_create "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || die "kind create"
  CREATED=1
  # Only the images built here are side-loaded; the collector, Jaeger and busybox are pulled by the node, because kind
  # refuses to import a multi-platform public image whose other platforms' layers the local Docker never fetched.
  for img in "$OP_IMG" "$GW_IMG" "$STUB_IMG"; do
    kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load $img"
  done
else
  log "== context $CTX, server $server, images by reference at $IMAGE_PREFIX:$IMAGE_TAG"
  placement_overlay <"$WORK/tracing.yaml" >"$WORK/tracing-placed.yaml" 2>>"$LOG" || die "placement overlay"
  mv "$WORK/tracing-placed.yaml" "$WORK/tracing.yaml" || die "placement overlay"
  # tracing is made here, labelled, and the stack's own Namespace object then finds it in place.
  own_ns tracing || die "namespace tracing"
  # Kueue's and the operator's namespaces stay after the run, like the installs in them, so they are not labelled.
  if [ "$NETPOL_ALLOW_ALL" = yes ]; then
    for ns in kueue-system "$SYS"; do
      k create namespace "$ns" >>"$LOG" 2>&1 && enrol_ns "$ns" || die "namespace $ns with its allow-all policy"
    done
  fi
fi

log "== collector, Jaeger, the probe and the load client"
k apply -f "$WORK/tracing.yaml" >>"$LOG" 2>&1 || die "tracing stack"
k -n tracing create deployment probe --image=busybox:1.37.0 -- sleep 86400 >>"$LOG" 2>&1 || die "probe"
# The client is a bare Pod in the cluster, because through a port-forward a client's closed connection does not
# reach the server and requests it gave up on stay open on the gateway's side.
# A bare Pod is refused until the fresh namespace's default ServiceAccount exists.
# A Deployment's controller retries that refusal on its own, and a bare Pod does not.
for _ in $(seq 60); do k -n tracing get serviceaccount default >/dev/null 2>&1 && break; sleep 1; done
k -n tracing run loadclient --image=busybox:1.37.0 --restart=Never -- sleep 86400 >>"$LOG" 2>&1 || die "load client"
for d in otel-collector jaeger probe; do
  k -n tracing rollout status "deploy/$d" --timeout=300s >>"$LOG" 2>&1 || die "$d rollout"
done
k -n tracing wait --for=condition=Ready pod/loadclient --timeout=300s >>"$LOG" 2>&1 || die "load client not Ready"

log "== kueue, operator and gateway, tracing and usage export on"
"$KUSTOMIZE" build config/kueue-controller >"$WORK/kueue.yaml" || die "kustomize kueue"
for i in $(seq 30); do
  k apply --server-side -f "$WORK/kueue.yaml" >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "kueue apply"
  sleep 10
done
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
for i in $(seq 30); do
  k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "resourceflavor"
  sleep 10
done
"$KUSTOMIZE" build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
"$KUSTOMIZE" build config/operator | setimage "$OP_IMG" | k apply --server-side -f - >>"$LOG" 2>&1 || die "operator"
keys=()
for t in $TENANTS; do keys+=("--from-literal=$t-key=$t"); done
k -n "$SYS" create secret generic gateway-api-keys "${keys[@]}" >>"$LOG" 2>&1 || die "api keys"
k -n "$SYS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
"$KUSTOMIZE" build config/gateway | setimage "$GW_IMG" | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
d=gpu-platform-control-plane-controller-manager
k -n "$SYS" set env "deploy/$d" OTEL_EXPORTER_OTLP_ENDPOINT="$OTLP" OTEL_EXPORTER_OTLP_INSECURE=true >>"$LOG" 2>&1 ||
  die "tracing env on $d"
k -n "$SYS" rollout status "deploy/$d" --timeout=300s >>"$LOG" 2>&1 || die "$d rollout"
# The gateway gets its whole change in one patch, so it restarts once and its usage series start from one process.
# --trust-client-trace-context is on because without it the gateway starts a new trace linked to the caller's, and the
# trace id this run chose would never be the one Jaeger holds; the client here is the run itself.
# The ledger is on an emptyDir, which outlives a container restart, so a restart shows up as a second series and not
# as missing rows.
k -n "$SYS" patch deploy/gateway --type=json -p "$(python3 -c '
import json, sys
otlp, interval = sys.argv[1], sys.argv[2]
print(json.dumps([
  {"op": "add", "path": "/spec/template/spec/containers/0/args", "value": [
    "--usage-ledger-path=/var/lib/usage/usage.db", "--usage-bearer-token-file=/etc/usage-token/token",
    "--usage-otlp-endpoint=" + otlp, "--trust-client-trace-context"]},
  {"op": "add", "path": "/spec/template/spec/containers/0/env/-",
   "value": {"name": "OTEL_EXPORTER_OTLP_ENDPOINT", "value": otlp}},
  {"op": "add", "path": "/spec/template/spec/containers/0/env/-",
   "value": {"name": "OTEL_EXPORTER_OTLP_INSECURE", "value": "true"}},
  {"op": "add", "path": "/spec/template/spec/containers/0/env/-",
   "value": {"name": "OTEL_METRIC_EXPORT_INTERVAL", "value": interval}},
  {"op": "add", "path": "/spec/template/spec/volumes", "value": [
    {"name": "usage", "emptyDir": {}}, {"name": "usage-token", "secret": {"secretName": "usage-token"}}]},
  {"op": "add", "path": "/spec/template/spec/containers/0/volumeMounts", "value": [
    {"name": "usage", "mountPath": "/var/lib/usage"},
    {"name": "usage-token", "mountPath": "/etc/usage-token", "readOnly": True}]},
]))' "$OTLP" "$EXPORT_INTERVAL_MS")" >>"$LOG" 2>&1 || die "gateway patch"
k -n "$SYS" rollout status deploy/gateway --timeout=300s >>"$LOG" 2>&1 || die "gateway rollout"

log "== tenants and stub engines"
for t in $TENANTS; do
  if [ "$TARGET" = kind ]; then
    k create namespace "serving-$t" >>"$LOG" 2>&1 || die "namespace serving-$t"
  else
    own_ns "serving-$t" || die "namespace serving-$t"
  fi
  if [ "$ENGINE" = vllm ] && [ "$t" = "${TENANTS%% *}" ]; then
    render_vllm_tenant "$t" | k apply -f - >>"$LOG" 2>&1 || die "policy and vLLM engine for $t"
  else
    k apply -f - >>"$LOG" 2>&1 <<EOF || die "policy and backend for $t"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $t-quota}
spec:
  tenant: $t
  targetNamespace: serving-$t
  gpuClass: l40s
  limits: {gpuCount: 4}
  trainingQuota: true
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: model-$t, namespace: serving-$t}
spec:
  model:
    name: model-$t
    storageUri: "$STUB_URI"
  image: $STUB_IMG
  gpuCount: 0
  replicas: 1
  port: 8090
EOF
  fi
  if [ "$TARGET" = existing ]; then
    k label gpuquotapolicy "$t-quota" "$OWN_LABEL=$RUN_ID" >>"$LOG" 2>&1 || die "label policy $t-quota"
  fi
done
for t in $TENANTS; do
  wait_for "the backend Deployment of $t" 120 k -n "serving-$t" get deploy "model-$t" >/dev/null ||
    die "the operator made no Deployment for $t"
  # A real engine downloads its weights and builds its graphs first, which took minutes on the A10G before.
  wait_s=300
  [ "$ENGINE" = vllm ] && wait_s=1800
  k -n "serving-$t" rollout status "deploy/model-$t" --timeout="${wait_s}s" >>"$LOG" 2>&1 || die "backend rollout for $t"
done

if [ "$TARGET" = existing ]; then
  log "== where every Pod of the run landed"
  # Each Pod with its node's instance type and node group, and the digest the node pulled, so the record says which
  # machines and which image bytes produced the numbers.
  namespaces="tracing kueue-system $SYS $(for t in $TENANTS; do echo "serving-$t"; done)"
  # Each read that fails ends the group, so a namespace that could not be listed is not recorded as holding no Pod.
  { k get nodes -o json || exit 1; for ns in $namespaces; do k -n "$ns" get pods -o json || exit 1; done; } 2>>"$LOG" | python3 -c '
import json, sys
docs, dec, text, i = [], json.JSONDecoder(), sys.stdin.read(), 0
while i < len(text):
    if text[i].isspace():
        i += 1
        continue
    d, i = dec.raw_decode(text, i)
    docs.append(d)
nodes = {n["metadata"]["name"]: n for n in docs[0]["items"]}
print("namespace\tpod\tnode\tinstance_type\tnodegroup\tgpu_taint\timage_ids")
bad = []
for doc in docs[1:]:
    for p in doc["items"]:
        node = nodes.get(p["spec"].get("nodeName", ""), {"metadata": {"labels": {}}, "spec": {}})
        l = node["metadata"].get("labels", {})
        gpu = any(t["key"] == "nvidia.com/gpu" for t in node["spec"].get("taints", []))
        ids = ",".join(s.get("imageID", "") for s in p.get("status", {}).get("containerStatuses", []))
        print("\t".join([p["metadata"]["namespace"], p["metadata"]["name"], p["spec"].get("nodeName", "none"),
                         l.get("node.kubernetes.io/instance-type", "none"), l.get("eks.amazonaws.com/nodegroup", "none"),
                         str(gpu).lower(), ids or "none"]))
        if gpu and p["metadata"]["namespace"] == "tracing":
            bad.append(p["metadata"]["name"])
if bad:
    sys.exit("tracing Pods on a GPU-tainted node: %s" % " ".join(bad))
' >"$OUT/placement.tsv" 2>>"$LOG" || die "the placement record could not be written, or a tracing Pod is on a GPU node"
fi

# A smoke request per tenant waits out the gateway's informer; its id says smoke, so the comparison with the client
# leaves it out, while the comparison of the ledger with OTLP keeps it, since both count every row.
SMOKE=0
smoke() {
  SMOKE=$((SMOKE + 1))
  probe wget -q -O /dev/null -T 10 \
    --header "Authorization: Bearer $1-key" --header 'Content-Type: application/json' \
    --header "X-Request-Id: otel-smoke-$RUN_ID-$SMOKE" \
    --post-data "{\"model\":\"model-$1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" \
    "http://gateway.$SYS.svc:8080/v1/chat/completions" 2>>"$LOG"
}
for t in $TENANTS; do
  wait_for "a 200 through the gateway for $t" 120 smoke "$t" || die "the gateway did not answer $t"
done

log "== the plan: $N requests, each with its own trace id"
# Tenants alternate and prompt lengths cycle, so both series and token counts differ across requests.
# With BLOCKS, two more columns: the request's intended start in centiseconds from its block's start, evenly spaced
# at PACE_RPS, and the block's index; the request id names the block too.
python3 - "$N" "$RUN_ID" "$TENANTS" "$BLOCKS" "$PACE_RPS" "$BLOCK_S" >"$OUT/plan.tsv" <<'PY' || die "plan"
import secrets, sys
n, run, tenants = int(sys.argv[1]), sys.argv[2], sys.argv[3].split()
blocks, rate, block_s = sys.argv[4].split(), int(sys.argv[5]), int(sys.argv[6])
lengths = [4, 64, 400, 1600]
per_block = rate * block_s
for i in range(n):
    t = tenants[i % len(tenants)]
    row = [str(i), secrets.token_hex(16), secrets.token_hex(8), t, "model-" + t,
           "otel-load-%s-%d" % (run, i), str(lengths[(i // len(tenants)) % len(lengths)])]
    if blocks:
        b, j = divmod(i, per_block)
        row[5] = "otel-load-%s-b%d-%d" % (run, b, i)
        row += [str(j * 100 // rate), str(b)]
    print("\t".join(row))
PY
# Each worker takes every C-th line and sends them one after another, so at most C requests are in flight.
# busybox wget is the client because the image is already in this run; -S puts the status line on stderr for both a
# success and a refusal, and its exit code is kept apart so a connection that never got a status is not read as one.
# A plan line with an offset waits for it, so BLOCKS pacing is open loop as long as a worker is free; each request's
# start and end are written in centiseconds of the kernel's uptime, the one clock busybox reads finer than a second,
# and the block's zero goes to t0.<block> so lag and latency can both be read back.
render_client_script >"$WORK/run.sh" || die "render the client script"
# The cap is written into the client here, because the client script is fixed text with no settings of its own.
substitute_max_tokens "$WORK/run.sh" "$MAX_TOKENS" || die "max_tokens into the client"
# The files go in as a base64 argument, not through `exec -i` stdin.
# On EKS on 2026-12-11 the stdin push exited 0 and the Pod sent no request at all, so stdin was not trusted again.
# The cause was not established, so each file is also checked by checksum before it is used.
# The first argument is the exec target, a Pod name or deploy/<name>, because the probe Pod receives files the same way.
push_to_pod() {
  local pod="$1" src="$2" dst="$3" want got
  local chunk
  want="$(sha256sum "$src" | cut -d' ' -f1)"
  k -n tracing exec "$pod" -- sh -c 'mkdir -p "$(dirname "$1")" && : >"$1.b64"' _ "$dst" || die "push $dst to $pod"
  # Exec arguments travel in the request URL, so the file goes in 6000-character pieces to stay far below URL limits.
  while IFS= read -r chunk; do
    k -n tracing exec "$pod" -- sh -c 'printf %s "$1" >>"$2.b64"' _ "$chunk" "$dst" || die "push $dst to $pod"
  done < <(base64 -w0 "$src" | fold -w 6000; echo)
  k -n tracing exec "$pod" -- sh -c 'base64 -d <"$1.b64" >"$1" && rm "$1.b64"' _ "$dst" || die "decode $dst in $pod"
  got="$(k -n tracing exec "$pod" -- sha256sum "$dst" | cut -d' ' -f1)" || die "read back $dst from $pod"
  [[ "$got" == "$want" ]] || die "$dst in $pod has sha256 '$got', not the pushed file's $want"
}
# A matching checksum of an empty source would pass, so the caller also states how many lines the file must hold.
lines_in_pod() {
  local pod="$1" dst="$2" want="$3" n
  n="$(k -n tracing exec "$pod" -- sh -c 'wc -l <"$1"' _ "$dst")" || die "count the lines of $dst in $pod"
  [[ "$n" =~ ^[[:space:]]*[0-9]+[[:space:]]*$ && "$n" -eq "$want" ]] || die "$pod holds '$n' lines in $dst, not $want"
}
push_to_pod loadclient "$OUT/plan.tsv" /work/plan.tsv
push_to_pod loadclient "$WORK/run.sh" /work/run.sh
lines_in_pod loadclient /work/plan.tsv "$N"
log "the client Pod holds all $N planned requests and the client script, both checked by sha256"

# BLOCKS only: what each block needs read before, during and after it.
nsnow() { date +%s%N; }
# The client's uptime between two host readings, so a host stamp can be placed on the client's clock to within half
# the bracket.
clock_probe() {
  local h1 u h2
  h1=$(nsnow)
  u=$(k -n tracing exec loadclient -- cat /proc/uptime 2>>"$LOG") || u="unread"
  h2=$(nsnow)
  echo "$h1 ${u%% *} $h2" >"$1"
}
# The gateway's and the collector's own series at a named moment; a collector that is down leaves an empty file and
# an error line rather than nothing.
snap() {
  local d=$1 label=$2
  probe wget -q -O - -T 10 "http://$GW_IP:8081/metrics" >"$d/gateway-metrics.$label.txt" 2>>"$LOG" ||
    echo "$label $(nsnow) gateway metrics unread" >>"$d/snap-errors.txt"
  k -n tracing exec deploy/otel-collector -c reader -- wget -q -O - -T 5 http://localhost:8888/metrics \
    >"$d/collector-telemetry.$label.txt" 2>>"$LOG" || echo "$label $(nsnow) collector telemetry unread" >>"$d/snap-errors.txt"
  # A replaced Pod shows no restart, so the two whose counts and traces must span the run are named at each moment.
  echo "$label gateway $(pod_uids "$SYS" app.kubernetes.io/component=gateway || echo unread)" >>"$d/pods.tsv"
  echo "$label jaeger $(pod_uids tracing app=jaeger || echo unread)" >>"$d/pods.tsv"
  echo "$label $(nsnow)" >>"$d/snaps.tsv"
}
pod_uids() { k -n "$1" get pod -l "$2" -o jsonpath='{.items[*].metadata.uid}' 2>>"$LOG"; }
collector_uids() { pod_uids tracing app=otel-collector; }
# collector_gone: the list was read and is empty; a failed read says nothing about the Pod.
collector_gone() { local uids; uids=$(collector_uids) && [ -z "$uids" ]; }
# The collector's own counters and usage file live in its Pod and go with it, so they are copied out every 5 s and
# just before a fault, each copy named by the host time it was taken.
scrape_collector() {
  local d=$1
  mkdir -p "$d/collector"
  while [ ! -e "$d/collector/stop" ]; do
    k -n tracing exec deploy/otel-collector -c reader -- wget -q -O - -T 4 http://localhost:8888/metrics \
      >"$d/collector/$(nsnow).prom" 2>/dev/null || true
    sleep 5
  done
}
# The outage: the collector scaled to zero (after abrupt first SIGKILLs it from the reader sidecar), held there, scaled back;
# every step stamped in host nanoseconds.
fault_block() {
  local d=$1 started=$2 kind=$3 at end
  at=$(( started + FAULT_AT_S * 1000000000 ))
  while [ "$(nsnow)" -lt "$at" ]; do sleep 0.2; done
  snap "$d" prefault
  k -n tracing exec deploy/otel-collector -c reader -- cat /otel-out/metrics.jsonl >"$d/otlp-metrics.prefault.jsonl" 2>>"$LOG" ||
    echo "prefault $(nsnow) usage export file unread" >>"$d/snap-errors.txt"
  echo "old_uids $(collector_uids)" >>"$d/fault.tsv"
  # The old collector's own log to its end, so whether a graceful stop finished its shutdown is read, not assumed.
  k -n tracing logs -f -l app=otel-collector -c collector --tail=20 >"$d/collector-old.log" 2>&1 &
  local follow=$!
  # Wait for recognizable output so the follower cannot attach to a restarted collector after the abrupt fault.
  at=$(( $(nsnow) + MAX_FOLLOW_WAIT_S * 1000000000 ))
  while ! grep -Eq "$COLLECTOR_LOG_ERE" \
      "$d/collector-old.log" 2>/dev/null && [ "$(nsnow)" -lt "$at" ]; do
    sleep 0.2
  done
  if grep -Eq "$COLLECTOR_LOG_ERE" \
      "$d/collector-old.log" 2>/dev/null; then
    echo "follow_attached $(nsnow)" >>"$d/fault.tsv"
  else
    echo "follow_unattached $(nsnow)" >>"$d/fault.tsv"
  fi
  echo "fault_start $(nsnow)" >>"$d/fault.tsv"
  # The abrupt fault is SIGKILL from the reader, before any scale-down, so no shutdown of the collector's own begins.
  # The container the kubelet restarts meanwhile holds nothing from before, and the scale-down removes it.
  # shellcheck disable=SC2016 # pidof runs in the reader.
  if [ "$kind" = abrupt ]; then
    if k -n tracing exec deploy/otel-collector -c reader -- sh -c 'p=$(pidof otelcol) && kill -9 $p' >>"$LOG" 2>&1; then
      echo "sigkilled $(nsnow)" >>"$d/fault.tsv"
    else
      echo "sigkill_failed $(nsnow)" >>"$d/fault.tsv"
    fi
  fi
  k -n tracing scale deploy/otel-collector --replicas=0 >>"$LOG" 2>&1 || echo "scale_down_failed $(nsnow)" >>"$d/fault.tsv"
  end=$(( $(date +%s) + 120 ))
  while [ "$(date +%s)" -lt "$end" ]; do
    if collector_gone; then echo "collector_gone $(nsnow)" >>"$d/fault.tsv"; break; fi
    sleep 0.5
  done
  kill "$follow" 2>/dev/null
  wait "$follow" 2>/dev/null
  at=$(( $(awk '$1=="fault_start"{print $2}' "$d/fault.tsv") + FAULT_HOLD_S * 1000000000 ))
  while [ "$(nsnow)" -lt "$at" ]; do sleep 0.2; done
  echo "restore_start $(nsnow)" >>"$d/fault.tsv"
  k -n tracing scale deploy/otel-collector --replicas=1 >>"$LOG" 2>&1 || echo "scale_up_failed $(nsnow)" >>"$d/fault.tsv"
  if k -n tracing rollout status deploy/otel-collector --timeout=300s >>"$LOG" 2>&1; then
    echo "ready $(nsnow)" >>"$d/fault.tsv"
  fi
  echo "new_uids $(collector_uids)" >>"$d/fault.tsv"
}
# spans_accounted COUNTERS: every span that ended was exported or refused by an export call.
spans_accounted() {
  awk '/stage="ended"/{e=$2; seen=1} /stage="exported"/{x=$2} /stage="export_error"/{f=$2} END{exit !(seen && e == x + f)}' <<<"$1"
}
trace_counters() { grep '^gpuaas_gateway_trace_spans_total' "$1" 2>/dev/null; }
# After a block's load, the gateway's span counters are read every 5 s until nothing can still be queued or in an export call.
# Every ended span accounted for says so at once.
# Spans the queue dropped are never accounted for, and an export call in flight moves no counter until it returns.
# So the counters must then stand still for longer than the 5 s batch delay and the 30 s an export call may take.
settle() {
  local d=$1 end prev="" cur same=0
  end=$(( $(date +%s) + SETTLE_S ))
  while [ "$(date +%s)" -lt "$end" ]; do
    sleep 5
    probe wget -q -O - -T 10 "http://$GW_IP:8081/metrics" >"$d/settle.txt" 2>>"$LOG" || continue
    cur=$(trace_counters "$d/settle.txt")
    if [ -n "$cur" ] && [ "$cur" = "$prev" ]; then same=$((same + 1)); else same=0; fi
    if [ "$same" -ge 8 ] || { [ "$same" -ge 1 ] && spans_accounted "$cur"; }; then
      echo "settled $(nsnow)" >>"$d/fault.tsv"
      return 0
    fi
    prev=$cur
  done
  echo "unsettled $(nsnow)" >>"$d/fault.tsv"
}

if [ -n "$BLOCKS" ]; then
  GW_POD=$(k -n "$SYS" get pod -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')
  GW_IP=$(k -n "$SYS" get pod "$GW_POD" -o jsonpath='{.status.podIP}')
  log "== load: blocks '$BLOCKS' at $PACE_RPS req/s for ${BLOCK_S}s each, each followed by its settle, from the client Pod"
  printf 'blocks=%s\npace_rps=%s\nblock_s=%s\nfault_at_s=%s\nfault_hold_s=%s\nsettle_s=%s\nconcurrency=%s\njaeger_memory=%s\ntarget=%s\nengine=%s\nmax_tokens=%s\n' \
    "$BLOCKS" "$PACE_RPS" "$BLOCK_S" "$FAULT_AT_S" "$FAULT_HOLD_S" "$SETTLE_S" "$C" "$JAEGER_MEMORY" "$TARGET" "$ENGINE" \
    "${MAX_TOKENS:-none}" >"$OUT/blocks.txt"
  LOAD_START=$(now)
  bi=0
  for kind in $BLOCKS; do
    d=$OUT/blocks/$bi
    mkdir -p "$d"
    echo "$kind" >"$d/kind.txt"
    k -n tracing exec loadclient -- sh -c 'awk -F "\t" -v b="$1" "\$9 == b" /work/plan.tsv >"/work/plan.$1.tsv"' _ "$bi" ||
      die "split block $bi's plan in the client Pod"
    lines_in_pod loadclient "/work/plan.$bi.tsv" $((PACE_RPS * BLOCK_S))
    clock_probe "$d/clock-before.txt"
    snap "$d" start
    started=$(nsnow)
    echo "launch $started" >"$d/fault.tsv"
    fpid=""
    scrape_collector "$d" &
    spid=$!
    if [ "$kind" != control ]; then
      fault_block "$d" "$started" "$kind" &
      fpid=$!
    fi
    log "block $bi ($kind) started"
    timeout "$LOAD_TIMEOUT" kubectl --context "$CTX" -n tracing exec loadclient -- \
      sh /work/run.sh "$C" "http://gateway.$SYS.svc:8080/v1/chat/completions" "/work/plan.$bi.tsv" "$bi" >>"$LOG" 2>&1 ||
      log "block $bi: the load command exited non-zero; what the client wrote is still read"
    echo "load_end $(nsnow)" >>"$d/fault.tsv"
    [ -z "$fpid" ] || wait "$fpid"
    snap "$d" end
    settle "$d"
    snap "$d" settled
    touch "$d/collector/stop"
    wait "$spid"
    clock_probe "$d/clock-after.txt"
    bi=$((bi + 1))
  done
  LOAD_END=$(now)
else
  log "== load: $N requests at concurrency $C from the client Pod"
  LOAD_START=$(now)
  timeout "$LOAD_TIMEOUT" kubectl --context "$CTX" -n tracing exec loadclient -- \
    sh /work/run.sh "$C" "http://gateway.$SYS.svc:8080/v1/chat/completions" >>"$LOG" 2>&1 ||
    log "the load command exited non-zero; what the client wrote is still read"
  LOAD_END=$(now)
fi
log "load from $LOAD_START to $LOAD_END"
mkdir -p "$OUT/client-raw"
k -n tracing exec loadclient -- tar cf - -C /work out | tar xf - -C "$OUT/client-raw" ||
  log "copying the client's files failed; the verdict reads what arrived"

GW_POD=$(k -n "$SYS" get pod -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')
GW_IP=$(k -n "$SYS" get pod "$GW_POD" -o jsonpath='{.status.podIP}')
# /usage/records is read from the probe, because 8081 is on no Service and the probe already reaches Pod IPs.
records_page() {
  probe wget -q -O - -T 10 --header "Authorization: Bearer $USAGE_TOKEN" \
    "http://$GW_IP:8081/usage/records?after=$1&limit=5000" 2>>"$LOG"
}
max_seq() { records_page 0 | python3 -c 'import json, sys; print(json.load(sys.stdin)["maxSeq"])' 2>>"$LOG"; }

log "== waiting for the ledger to settle"
# The recorder writes each row after its response ends, so the row count is read until it stops moving.
prev=""
settled=""
end=$(( $(date +%s) + 120 ))
while [ "$(date +%s)" -lt "$end" ]; do
  cur=$(max_seq) || cur=""
  if [ -n "$cur" ] && [ "$cur" = "$prev" ]; then settled=$cur; break; fi
  prev=$cur
  sleep 5
done
SETTLED_NS=$(python3 -c 'import time; print(time.time_ns())')
echo "ledger_settled_max_seq=${settled:-none} at_unix_ns=$SETTLED_NS" >>"$OUT/provenance.txt"
log "ledger max seq ${settled:-did not settle}"
after=0
: >"$OUT/ledger-records.jsonl"
while [ -n "$settled" ]; do
  records_page "$after" >"$WORK/page.json" || { log "reading /usage/records after $after failed"; break; }
  after=$(python3 - "$WORK/page.json" "$OUT/ledger-records.jsonl" <<'PY'
import json, sys
page = json.load(open(sys.argv[1]))
with open(sys.argv[2], "a") as f:
    for r in page["records"]:
        f.write(json.dumps(r) + "\n")
print(page["records"][-1]["seq"] if page["records"] else "")
PY
) || { log "parsing /usage/records failed"; break; }
  [ -n "$after" ] || break
done
probe wget -q -O - -T 10 --header "Authorization: Bearer $USAGE_TOKEN" "http://$GW_IP:8081/usage" \
  >"$OUT/usage-report.json" 2>>"$LOG" || log "reading /usage failed"

log "== waiting for a usage export taken after the ledger settled"
# The counters are cumulative, so one export collected after the ledger stopped moving carries the final values.
otlp_file() { k -n tracing exec deploy/otel-collector -c reader -- cat /otel-out/metrics.jsonl 2>>"$LOG"; }
has_fresh_export() {
  otlp_file >"$OUT/otlp-metrics.jsonl" && python3 - "$OUT/otlp-metrics.jsonl" "$SETTLED_NS" <<'PY' 2>>"$LOG"
import json, sys
latest = 0
for line in open(sys.argv[1]):
    line = line.strip()
    if not line:
        continue
    for rm in json.loads(line).get("resourceMetrics", []):
        for sm in rm.get("scopeMetrics", []):
            for m in sm.get("metrics", []):
                if m.get("name") == "gpuaas.usage.requests":
                    for p in m.get("sum", {}).get("dataPoints", []):
                        latest = max(latest, int(p.get("timeUnixNano", 0)))
sys.exit(0 if latest > int(sys.argv[2]) else 1)
PY
}
wait_for "a usage export after the ledger settled" $(( EXPORT_INTERVAL_MS * 4 / 1000 + 30 )) has_fresh_export ||
  log "no usage export after the ledger settled; the verdict will say so"

log "== fetching every trace from Jaeger"
mkdir -p "$OUT/jaeger"
cut -f2 "$OUT/plan.tsv" >"$WORK/ids"
# The ids go in the way the plan does: on EKS the same stdin push left this list empty, and the fetcher then reported
# nothing missing.
push_to_pod deploy/probe "$WORK/ids" /jq/ids
lines_in_pod deploy/probe /jq/ids "$N"
# A round fetches every id still missing; a 404 leaves no file, so a trace is never recorded as found from an error.
cat >"$WORK/fetch.sh" <<'SH'
#!/bin/sh
cd /jq || exit 1
missing=0
while read -r id; do
  [ -s "$id.json" ] && continue
  if wget -q -T 10 -O "$id.tmp" "http://jaeger:16686/api/traces/$id" 2>>fetch.err; then mv "$id.tmp" "$id.json"; else rm -f "$id.tmp"; missing=$((missing + 1)); fi
done <ids
echo "$missing"
SH
push_to_pod deploy/probe "$WORK/fetch.sh" /jq/fetch.sh
end=$(( $(date +%s) + JAEGER_WAIT ))
missing=unknown
while :; do
  missing=$(probe sh /jq/fetch.sh 2>>"$LOG") || missing=unknown
  log "traces still missing from Jaeger: $missing"
  [ "$missing" = 0 ] && break
  [ "$(date +%s)" -ge "$end" ] && break
  sleep 5
done
# A found trace may have been fetched before its last batch of spans arrived, so every trace is fetched once more
# after the gateway's batch delay, and the span counts come from that second read.
sleep 10
probe sh -c 'rm -f /jq/*.json' >>"$LOG" 2>&1
probe sh /jq/fetch.sh >>"$LOG" 2>&1
probe tar cf - -C /jq . | tar xf - -C "$OUT/jaeger" || log "copying the traces failed; the verdict reads what arrived"

log "== the collector's and the gateway's own failure signals"
k -n tracing exec deploy/otel-collector -c reader -- wget -q -O - -T 10 http://localhost:8888/metrics \
  >"$OUT/collector-telemetry.txt" 2>>"$LOG" || { log "reading the collector's telemetry failed"; : >"$OUT/collector-telemetry.txt"; }
k -n tracing logs deploy/otel-collector -c collector >"$OUT/collector.log" 2>&1
k -n "$SYS" logs "$GW_POD" >"$OUT/gateway.log" 2>&1
k -n "$SYS" logs "$GW_POD" --previous >"$OUT/gateway-previous.log" 2>/dev/null || : >"$OUT/gateway-previous.log"
k -n "$SYS" get pod "$GW_POD" -o jsonpath='{.status.containerStatuses[0].restartCount}' >"$OUT/gateway-restarts.txt" 2>>"$LOG"
k -n tracing get pod -l app=jaeger -o jsonpath='{.items[*].status.containerStatuses[0].restartCount}' >"$OUT/jaeger-restarts.txt" 2>>"$LOG"
probe wget -q -O - -T 10 "http://$GW_IP:8081/metrics" >"$OUT/gateway-metrics.txt" 2>>"$LOG" ||
  log "reading the gateway's /metrics failed"

log "== verdict"
python3 - "$OUT" "$N" "$SETTLED_NS" "${settled:-}" <<'PY' | tee -a "$LOG"
import collections, glob, json, os, re, sys

out, n, settled_ns, settled_seq = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), sys.argv[4]
reasons = []
checks = {}

# --- the client: every planned request, with its status and the usage the stream carried.
plan = [line.rstrip("\n").split("\t") for line in open(os.path.join(out, "plan.tsv")) if line.strip()]
raw = os.path.join(out, "client-raw", "out")
exits = {}
for f in glob.glob(os.path.join(raw, "exit.*")):
    for line in open(f):
        idx, code = line.split()
        exits[idx] = int(code)
client = []
# BLOCKS adds an offset and a block index after these seven columns; this verdict does not read them.
for idx, tid, pid, tenant, model, rid, plen in (p[:7] for p in plan):
    row = {"idx": int(idx), "request_id": rid, "trace_id": tid, "tenant": tenant, "model": model,
           "prompt_chars": int(plen), "wget_exit": exits.get(idx), "status": None, "done": False,
           "content_chunks": 0, "prompt_tokens": None, "completion_tokens": None}
    hdr = os.path.join(raw, idx + ".hdr")
    if os.path.exists(hdr):
        m = re.search(r"HTTP/1\.[01] (\d{3})", open(hdr, errors="replace").read())
        row["status"] = int(m.group(1)) if m else None
    body = os.path.join(raw, idx + ".body")
    if os.path.exists(body):
        for line in open(body, errors="replace"):
            line = line.strip()
            if not line.startswith("data:"):
                continue
            data = line[5:].strip()
            if data == "[DONE]":
                row["done"] = True
                continue
            try:
                obj = json.loads(data)
            except ValueError:
                continue
            if obj.get("usage"):
                row["prompt_tokens"] = obj["usage"].get("prompt_tokens")
                row["completion_tokens"] = obj["usage"].get("completion_tokens")
            elif obj.get("choices"):
                row["content_chunks"] += 1
    client.append(row)
with open(os.path.join(out, "requests.jsonl"), "w") as f:
    for row in client:
        f.write(json.dumps(row) + "\n")
answered = [r for r in client if r["status"] == 200 and r["done"] and r["prompt_tokens"] is not None
            and r["completion_tokens"] is not None]
checks["client"] = {"planned": n, "answered_200_with_usage": len(answered),
                    "statuses": dict(collections.Counter(str(r["status"]) for r in client)),
                    "wget_exits": dict(collections.Counter(str(r["wget_exit"]) for r in client))}
if len(client) != n or len(answered) != n:
    reasons.append("%d of %d requests were answered 200 with a usage chunk and [DONE]" % (len(answered), n))

# --- Jaeger: each chosen trace id, found or not, and its span count.
traces = {}
for r in client:
    p = os.path.join(out, "jaeger", r["trace_id"] + ".json")
    spans = None
    ops = []
    if os.path.exists(p):
        try:
            data = json.load(open(p)).get("data") or []
            if data:
                spans = len(data[0]["spans"])
                ops = sorted(s["operationName"] for s in data[0]["spans"])
        except (ValueError, KeyError, TypeError):
            spans = None
    traces[r["trace_id"]] = {"found": bool(spans), "spans": spans, "operations": ops}
with open(os.path.join(out, "traces.jsonl"), "w") as f:
    for tid, t in traces.items():
        f.write(json.dumps(dict(trace_id=tid, **t)) + "\n")
found = sum(1 for t in traces.values() if t["found"])
checks["jaeger"] = {"found": found, "missing": n - found,
                    "span_counts": dict(collections.Counter(str(t["spans"]) for t in traces.values()))}
if found != n:
    reasons.append("%d of %d trace ids were not found in Jaeger" % (n - found, n))

# --- the ledger: every row, and the load's rows joined to the client by request id.
ledger = []
lp = os.path.join(out, "ledger-records.jsonl")
if settled_seq and os.path.exists(lp):
    ledger = [json.loads(l) for l in open(lp) if l.strip()]
ledger_ok = bool(settled_seq) and len(ledger) == int(settled_seq or 0)
checks["ledger"] = {"settled_max_seq": settled_seq or None, "rows_read": len(ledger)}
if not ledger_ok:
    reasons.append("the ledger was not read whole (settled max seq %s, rows read %d)" % (settled_seq or "none", len(ledger)))

def totals(rows, key, inp, outp):
    t = collections.defaultdict(lambda: [0, 0, 0])
    for r in rows:
        k = key(r)
        t[k][0] += 1
        t[k][1] += inp(r) or 0
        t[k][2] += outp(r) or 0
    return {"|".join(k): v for k, v in t.items()}

load_ids = {r["request_id"] for r in client}
load_rows = [r for r in ledger if r["requestId"] in load_ids]
per_id = collections.Counter(r["requestId"] for r in load_rows)
checks["ledger"]["load_rows"] = len(load_rows)
checks["ledger"]["other_rows"] = len(ledger) - len(load_rows)
checks["ledger"]["load_ids_without_a_row"] = len(load_ids - set(per_id))
checks["ledger"]["load_ids_with_more_than_one_row"] = sum(1 for c in per_id.values() if c > 1)
client_tot = totals(answered, lambda r: (r["tenant"], r["model"]), lambda r: r["prompt_tokens"],
                    lambda r: r["completion_tokens"])
ledger_tot = totals(load_rows, lambda r: (r["tenant"], r["model"]), lambda r: r["inputTokens"],
                    lambda r: r["outputTokens"])
checks["client_vs_ledger"] = {"key": "tenant|model: [requests, input_tokens, output_tokens]",
                              "client": client_tot, "ledger": ledger_tot}
if ledger_ok and client_tot != ledger_tot:
    reasons.append("the ledger's totals for the load differ from the client's")
# Two rows with their tokens swapped leave every total equal, so each answer is also held to its own row.
rows_by_id = {r["requestId"]: r for r in load_rows}
differ = [r["request_id"] for r in answered if r["request_id"] in rows_by_id and
          (r["tenant"], r["model"], r["prompt_tokens"] or 0, r["completion_tokens"] or 0) !=
          tuple(rows_by_id[r["request_id"]][k] or 0 for k in ("tenant", "model", "inputTokens", "outputTokens"))]
checks["client_vs_ledger"]["requests_that_differ"] = len(differ)
if ledger_ok and differ:
    reasons.append("%d requests differ from their own ledger row (first: %s)" % (len(differ), differ[0]))

# --- OTLP: the last exported value of each cumulative series, summed over gateway processes.
# An empty string can be written as a value object with no field at all, and a refused row's model is exactly that.
def anyvalue(a):
    return next(iter(a.get("value", {}).values()), "")

latest = {}
fresh = 0
overflow = False
temporalities = set()
names = ("gpuaas.usage.requests", "gpuaas.usage.input_tokens", "gpuaas.usage.output_tokens")
op = os.path.join(out, "otlp-metrics.jsonl")
if os.path.exists(op):
    for line in open(op):
        line = line.strip()
        if not line:
            continue
        for rm in json.loads(line).get("resourceMetrics", []):
            res = {a["key"]: anyvalue(a) for a in rm.get("resource", {}).get("attributes", [])}
            inst = res.get("service.instance.id", "")
            for sm in rm.get("scopeMetrics", []):
                for m in sm.get("metrics", []):
                    if m.get("name") not in names:
                        continue
                    temporalities.add(m.get("sum", {}).get("aggregationTemporality"))
                    for p in m.get("sum", {}).get("dataPoints", []):
                        attrs = {a["key"]: anyvalue(a) for a in p.get("attributes", [])}
                        if "otel.metric.overflow" in attrs:
                            overflow = True
                        t = int(p.get("timeUnixNano", 0))
                        fresh = max(fresh, t)
                        key = (inst, m["name"], attrs.get("tenant"), attrs.get("model"), attrs.get("outcome"),
                               attrs.get("accuracy"))
                        if key not in latest or t >= latest[key][0]:
                            latest[key] = (t, int(p.get("asInt", 0)))
otlp = collections.defaultdict(int)
for (inst, name, tenant, model, outcome, accuracy), (_, v) in latest.items():
    otlp["%s|%s|%s|%s|%s" % (name, tenant, model, outcome, accuracy)] += v
# The ledger in the counters' own terms: a refused row is labelled with an empty model, and a token counter moves only
# by a positive count, so a series whose ledger sum is zero has no data point to compare and is left out.
expect = collections.defaultdict(int)
for r in ledger:
    model = "" if r["outcome"] == "refused" else r["model"]
    base = "%s|%s|%s|%s" % (r["tenant"], model, r["outcome"], r["accuracy"])
    expect["gpuaas.usage.requests|" + base] += 1
    expect["gpuaas.usage.input_tokens|" + base] += r["inputTokens"]
    expect["gpuaas.usage.output_tokens|" + base] += r["outputTokens"]
expect = {k: v for k, v in expect.items() if v}
instances = sorted({k[0] for k in latest})
checks["otlp_vs_ledger"] = {"key": "metric|tenant|model|outcome|accuracy", "otlp": dict(otlp), "ledger": expect,
                            "gateway_instances": instances, "latest_export_unix_ns": fresh,
                            "ledger_settled_unix_ns": settled_ns,
                            "temporalities": sorted(str(t) for t in temporalities), "overflow": overflow}
if not latest:
    reasons.append("no usage counters were read from the collector's file exporter")
elif fresh <= settled_ns:
    reasons.append("no usage export was collected after the ledger settled, so the last values may predate it")
if overflow:
    reasons.append("an otel.metric.overflow data point was exported, so some usage cannot be attributed")
if latest and ledger_ok and dict(otlp) != expect:
    reasons.append("the last OTLP counter values differ from the ledger")

# --- failure signals: the collector's own counters, which must be present, and the gateway's log.
tel = open(os.path.join(out, "collector-telemetry.txt"), errors="replace").read()
series = collections.defaultdict(float)
for line in tel.splitlines():
    m = re.match(r"^(otelcol_[a-z_]+?)(?:_total)?(\{[^}]*\})?\s+([0-9.eE+-]+)$", line)
    if m:
        series[m.group(1)] += float(m.group(3))
required = ["otelcol_receiver_accepted_spans", "otelcol_receiver_refused_spans", "otelcol_exporter_sent_spans",
            "otelcol_exporter_send_failed_spans", "otelcol_receiver_accepted_metric_points",
            "otelcol_receiver_refused_metric_points", "otelcol_exporter_sent_metric_points",
            "otelcol_exporter_send_failed_metric_points"]
absent = [s for s in required if s not in series]
failing = {s: v for s, v in series.items()
           if re.search(r"(send_failed|enqueue_failed|refused|dropped|failed)", s) and v > 0}
checks["collector"] = {"series": dict(series), "required_absent": absent, "failure_series_above_zero": failing}
if absent:
    reasons.append("the collector's telemetry lacks %s, so its failures could not be read" % ", ".join(absent))
if failing:
    reasons.append("the collector reports failures: %s" % json.dumps(failing))
pattern = re.compile(r"traces export|metrics export|failed to upload|exporter.*(fail|error)|dropped.*span|span.*dropped", re.I)
gw_lines = []
for f in ("gateway.log", "gateway-previous.log"):
    p = os.path.join(out, f)
    if os.path.exists(p):
        gw_lines += [l.rstrip("\n") for l in open(p, errors="replace") if pattern.search(l)]
restarts = open(os.path.join(out, "gateway-restarts.txt")).read().strip() or None
lost = None
gm = os.path.join(out, "gateway-metrics.txt")
if os.path.exists(gm):
    for line in open(gm):
        if line.startswith("gpuaas_gateway_usage_records_lost_total"):
            lost = (lost or 0) + float(line.split()[-1])
checks["gateway"] = {"export_error_log_lines": gw_lines[:50], "export_error_log_line_count": len(gw_lines),
                     "restarts": restarts, "usage_records_lost_total": lost}
if not os.path.exists(os.path.join(out, "gateway.log")) or os.path.getsize(os.path.join(out, "gateway.log")) == 0:
    reasons.append("the gateway's log could not be read")
if gw_lines:
    reasons.append("the gateway logged %d export failure lines" % len(gw_lines))

verdict = {"verdict": "FAIL" if reasons else "PASS", "reasons": reasons, "checks": checks}
json.dump(verdict, open(os.path.join(out, "verdict.json"), "w"), indent=1, sort_keys=True)
print("verdict: %s" % verdict["verdict"])
for r in reasons:
    print("  - " + r)
print("client: %d/%d answered; jaeger: %d/%d found, span counts %s" % (
    len(answered), n, found, n, checks["jaeger"]["span_counts"]))
print("client vs ledger: %s" % ("equal" if ledger_ok and client_tot == ledger_tot else "NOT equal or unread"))
print("otlp vs ledger: %s (gateway instances %d)" % (
    "equal" if latest and ledger_ok and dict(otlp) == expect else "NOT equal or unread", len(instances)))
print("collector failure series above zero: %s; absent: %s" % (failing or "none", absent or "none"))
sys.exit(0 if not reasons else 1)
PY
rc=${PIPESTATUS[0]}
log "raw files and verdict.json in $OUT"
if [ -n "$BLOCKS" ]; then
  # The run's own verdict fails whenever a fault lost a trace, which is what a fault block is for; the cell's scorer
  # reads the same files by block and decides.
  python3 experiments/otel-collector-fault/score.py "$OUT" "$OUT/contract.json" | tee -a "$LOG"
  rc=${PIPESTATUS[0]}
  log "cell-verdict.json in $OUT"
fi
exit "$rc"
