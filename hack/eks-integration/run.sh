#!/usr/bin/env bash
# Runs the integration phases on a cluster that is already up, in priority order, each with its own judge and archive.
#
# On EKS it attaches to the hold-cap capacity session's cluster after the study has scored, with the study's card still
# bought, and creates no node: hack/eks-gitops-session.sh calls it with INTEGRATION=yes and keeps the teardown.
# On kind, rehearse-kind.sh creates a cluster and calls it with a CPU stub in place of vLLM.
#
#   TARGET=eks CONTEXT=<ctx> CONFIRM_CONTEXT=<ctx> IMAGES_ENV=<images.env> DEADLINE=<epoch> \
#     hack/eks-integration/run.sh <out-dir>
#
# Phases, in the order they run; one whose budget no longer fits before DEADLINE less TEARDOWN_RESERVE is skipped,
# and its directory says so, so a short window drops the lowest priorities first:
#   trace-bill  (P1, budget 2400 s)  OTel across the request path and the billing run, and billing against the real
#               engine's counts: N traced requests through a gateway with its usage ledger to vLLM, a control API
#               pulling the ledger into Postgres, and billing's Spring Batch Job reading it over gRPC.
#               Judged by judge_trace.py and by hack/billing-e2e-kind/score.py on the same requests.
#   ha          (P2, budget 2400 s)  three gateway replicas sharing Redis in front of the same engine: a Pod kill and a
#               rolling restart under steady load, three repetitions each, and one of each on a single replica for
#               contrast; judged by judge_ha.py with hack/gateway-ha/score.py's drill rules.
#   linger      (P2, budget 4800 s)  the shutdown linger's control arm: LINGER_PAIRS randomized pairs of rollout restarts
#               of the same image, the overlay's linger against --shutdown-linger=0s, under long streams to the engine
#               and a keep-alive probe of /readyz, after one unit with no rollout; judged by judge_linger.py, a one-sided
#               Fisher exact test on failed units.
#   redis       (P2, budget 1500 s)  the gateway HA study's tests D and F against the same engine: Redis held down for
#               REDIS_DOWN_S and frozen for 8 s, REDIS_REPS repetitions, one tenant meeting only the rate limit and one
#               only the in-flight cap; judged by judge_redis.py with hack/gateway-ha/score.py's drill rules.
#               The engine changes no judged quantity here, since a refused request never reaches it; it is in the path
#               so the admitted requests and the recovery are the real engine's.
#   gitops      (P2, budget 1800 s)  the Argo CD promotion and git revert drill with PROFILE=ha, through GITOPS_DRILL.
#               hack/argo-revert-drill.sh creates its own kind cluster today, so this phase records that it was not run
#               until the drill accepts TARGET=existing; the call is written for that interface.
#   canary      (P3, budget 0 s)     not run on one A10G: two engines rendered at the profile's 0.90 memory share cannot
#               share one card, and the release study's two-card mode (STUDY=release RELEASE_CARDS=2) is where it fits.
#
# Environment:
#   TARGET            eks or kind (required)
#   CONTEXT           kube context (required; never the default), repeated in CONFIRM_CONTEXT
#   IMAGES_ENV        the file images.sh wrote (required)
#   DEADLINE          epoch seconds by which this run must have finished its own cleanup (required)
#   TEARDOWN_RESERVE  seconds kept before DEADLINE for the cleanup (default 600)
#   PHASES            space-separated subset, in this order (default "trace-bill ha linger redis gitops canary");
#                     ha, linger and redis bring the engine up themselves when trace-bill is not run first
#   N, C, MAX_TOKENS  the trace-bill load: requests, concurrency and max_tokens (default 300, 16, 64)
#   HA_RATE           the drills' offered rate in requests per second (default 20)
#   LINGER_PAIRS, LINGER_SEED   linger units per arm and the seed of their order (default 8, from the run id)
#   LINGER_RATE, LINGER_TOKENS, PROBE_RATE   the linger phase's streams per second, their max_tokens with ignore_eos,
#                     and the probe's requests per second (default 4, 512, 50)
#   REDIS_REPS, REDIS_DOWN_S    the redis phase's repetitions and outage (default 3, 10)
#   SERVE_NS, SERVE_INFD   TARGET=eks: the GitOps engine whose card this run takes (default serve-a, qwen25-3b-holdcap)
#   NETPOL_ALLOW_ALL  yes puts an allow-all policy in each namespace first (default yes on eks, no on kind)
#   KEEP              1 leaves this run's objects in place
#   ENGINE_EXTRA_ARGS TARGET=eks: flags added to this run's engine, separated by spaces, such as
#                     "--enable-log-requests --enable-log-outputs", which make vLLM keep its own record of what it generated
#   ENGINE_STUB_IMAGE TARGET=eks on a kind context only: the stub image, by digest, that this run's copy of the GitOps
#                     engine runs in place of vLLM, so a rehearsal goes through every step the EKS run takes; and
#   ENGINE_STUB_URI   the profile it answers with
#
# On EKS the GitOps engine is scaled to zero replicas first, because the card holds one engine; the study's archive is
# never read or written, and the engine object is left at zero for the session's teardown, which deletes the cluster.
# Every namespace, policy and binding this run creates carries eksint.lkhun9311.github.io/run=<run id>, and the cleanup
# deletes by that label only.
# The archive is redacted of account ids, node names, resource ids, home paths and public addresses before it is sealed,
# and a leftover fails the run.
# Expected on EKS: trace-bill about 25 minutes (engine load up to 15), ha about 30, linger about 65 (17 units of about
# 4 minutes each, an arm replaced in each), redis about 20 (six drills of about 3 minutes), gitops not run; about 1 GiB
# of memory on this machine.
# shellcheck disable=SC2329
set -uo pipefail
OUT=$(realpath -m -- "${1:?usage: run.sh <out-dir>}") || exit 2
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/../.." || exit 1
# shellcheck source=hack/eks-integration/lib.sh
. "$HERE/lib.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$HERE/../lib/grpc-tls.sh" || exit 2
# shellcheck source=hack/lib/kube-token-issuer.sh
. "$HERE/../lib/kube-token-issuer.sh" || exit 2

TARGET=${TARGET:-}
CONTEXT=${CONTEXT:-}
TEARDOWN_RESERVE=${TEARDOWN_RESERVE:-600}
PHASES=${PHASES:-trace-bill ha linger redis gitops canary}
N=${N:-300}
C=${C:-16}
MAX_TOKENS=${MAX_TOKENS:-64}
SERVE_NS=${SERVE_NS:-serve-a}
SERVE_INFD=${SERVE_INFD:-qwen25-3b-holdcap}
KEEP=${KEEP:-0}
# The drills' offered rate: hack/gateway-ha drove a CPU stub at 100/s; one A10G with this model holds far less, and a
# drill whose baseline already fails measures the engine, not the gateway, so the real engine is driven at 20/s.
HA_RATE=${HA_RATE:-20}
# The gateway phases' client Pod's CPU request and how long its Ready wait may take.
# A rehearsal sets a request no node can hold to force the timeout the EKS run hit, and checks what it leaves behind.
CLIENT_CPU=${CLIENT_CPU:-250m}
CLIENT_WAIT_S=${CLIENT_WAIT_S:-300}
# CLIENT_CPU_LIMIT, when set, caps the client Pod, so a kind rehearsal can show the loadgens keep up on no more than the
# request, a floor the EKS Pod is guaranteed under contention; the paid run leaves it unset, so the Pod may use more.
CLIENT_CPU_LIMIT=${CLIENT_CPU_LIMIT:-}
abort() { echo "run.sh: $*" >&2; exit 2; }
case "$TARGET" in
  eks) NETPOL_ALLOW_ALL=${NETPOL_ALLOW_ALL:-yes} ;;
  kind) NETPOL_ALLOW_ALL=${NETPOL_ALLOW_ALL:-no} ;;
  *) abort "TARGET must be eks or kind, not '$TARGET'" ;;
esac
[ -n "$CONTEXT" ] || abort "CONTEXT is required; the default context is never used"
[ "${CONFIRM_CONTEXT:-}" = "$CONTEXT" ] || abort "set CONFIRM_CONTEXT=$CONTEXT to run on that cluster"
[ -r "${IMAGES_ENV:-}" ] || abort "IMAGES_ENV must name the file images.sh wrote"
[[ "${DEADLINE:-}" =~ ^[0-9]+$ ]] || abort "DEADLINE must be epoch seconds"
ENGINE_EXTRA_ARGS=${ENGINE_EXTRA_ARGS:-}
ENGINE_STUB_IMAGE=${ENGINE_STUB_IMAGE:-}
ENGINE_STUB_URI=${ENGINE_STUB_URI:-}
if [ -n "$ENGINE_STUB_IMAGE$ENGINE_STUB_URI" ]; then
  # A stub on the paid card would answer every request, and its numbers would read as the engine's.
  [ "$TARGET" = eks ] && [[ "$CONTEXT" == kind-* ]] || abort "ENGINE_STUB_IMAGE rehearses the EKS path on a kind context; TARGET=$TARGET CONTEXT=$CONTEXT is not one"
  [[ "$ENGINE_STUB_IMAGE" =~ @sha256:[0-9a-f]{64}$ && -n "$ENGINE_STUB_URI" ]] || abort "ENGINE_STUB_IMAGE must name a digest, as the engine on EKS does, and needs ENGINE_STUB_URI"
fi
[[ "$N" =~ ^[1-9][0-9]*$ && "$C" =~ ^[1-9][0-9]*$ && "$MAX_TOKENS" =~ ^[1-9][0-9]*$ && "$HA_RATE" =~ ^[1-9][0-9]*$ ]] ||
  abort "N, C, MAX_TOKENS and HA_RATE must be whole numbers"
for p in $PHASES; do
  case "$p" in trace-bill | ha | linger | redis | gitops | canary) ;; *) abort "PHASES names '$p'; known: trace-bill ha linger redis gitops canary" ;; esac
done
for t in kubectl jq python3 git openssl; do command -v "$t" >/dev/null || abort "missing $t"; done
# shellcheck disable=SC1090
. "$IMAGES_ENV"
for v in IMAGES_COMMIT GATEWAY_IMAGE STUB_IMAGE CONTROL_API_IMAGE BILLING_IMAGE IMAGE_PULL; do
  [ -n "${!v:-}" ] || abort "$IMAGES_ENV sets no $v"
done
COMMIT=$(git rev-parse HEAD)
REDACT_LITERAL=""
[[ "$GATEWAY_IMAGE" =~ ^([0-9]{12})\.dkr\.ecr\. ]] && REDACT_LITERAL=${BASH_REMATCH[1]}
# Nothing here can read a commit back out of an image, so the images must have been built from this very commit.
[ "$IMAGES_COMMIT" = "$COMMIT" ] || abort "the images were built from $IMAGES_COMMIT, and this tree is $COMMIT"
if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then abort "$OUT is not empty"; fi
mkdir -p "$OUT" || exit 1
LOG=$OUT/run.log
: >"$LOG"
exec 3>&1
WORK=$(mktemp -d "${TMPDIR:-/tmp}/eksint-XXXXXX") || exit 1
chmod 700 "$WORK"
RUN_ID=$(date -u +%Y%m%dT%H%M%SZ)-$(head -c 3 /dev/urandom | od -An -tx1 | tr -d ' \n')
RUN_ID=$(tr "[:upper:]" "[:lower:]" <<<"$RUN_ID") # Kubernetes names must be lowercase RFC 1123, and the id names a GPUQuotaPolicy.
echo "$RUN_ID" >"$OUT/run-id.txt"

# Names this run uses; every namespace is created by own_ns and refused if it exists.
NS_T=eksint-tracing
NS_G=eksint-gateway
NS_E=eksint-engine
NS_C=eksint-client
NS_H=eksint-ha
CNS=control-api
BNS=billing
TENANT=eksint
OTLP=http://otel-collector.$NS_T.svc:4317
JAEGER=http://jaeger.$NS_T.svc:16686
SYS_OP_NS=gpu-platform-control-plane-system
if [ "$TARGET" = eks ]; then
  MODEL=Qwen/Qwen2.5-3B-Instruct
  ENGINE_PORT=8000
else
  MODEL=Qwen/Qwen2.5-3B-Instruct
  ENGINE_PORT=8090
fi
STUB_URI="stub://profile?tokens=32&ttft-ms=5&itl-ms=2&usage=request"
GPU_CLASS=a10g
REDIS_IMG=redis:7.4.7-alpine
REDIS_DIGEST=sha256:02f2cc4882f8bf87c79a220ac958f58c700bdec0dfb9b9ea61b62fb0e8f1bfcf
# The rehearsal price and rate billing-e2e-kind.sh seeds; neither is a list or market figure.
PRICE_VERSION=1
PRICE_IN=3.000000
PRICE_OUT=15.000000
KRW_PER_USD=1400.000000
ADMIN=root
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
USAGE_TOKEN=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
ADMIN_B64=$(printf '%s:%s' "$ADMIN" "$ADMIN_PW" | base64 -w0)

{
  echo "commit=$COMMIT"
  echo "target=$TARGET run_id=$RUN_ID phases=$PHASES"
  echo "n=$N c=$C max_tokens=$MAX_TOKENS"
  echo "deadline=$(date -u -d "@$DEADLINE" +%Y-%m-%dT%H:%M:%SZ) teardown_reserve_s=$TEARDOWN_RESERVE"
  echo "gateway_image=$GATEWAY_IMAGE"
  echo "control_api_image=$CONTROL_API_IMAGE"
  echo "billing_image=$BILLING_IMAGE"
} >"$OUT/provenance.txt"

CLEANED=0
cleanup() {
  [ "$CLEANED" = 0 ] || return 0
  CLEANED=1
  if [ "$KEEP" = 1 ]; then
    log "KEEP=1: this run's objects stay, labelled $EKSINT_LABEL=$RUN_ID"
  else
    log "cleanup: deleting what carries $EKSINT_LABEL=$RUN_ID"
    # Policies first and waited on, so the operator releases their finalizers before their namespaces go.
    k delete gpuquotapolicies -l "$EKSINT_LABEL=$RUN_ID" --ignore-not-found --wait=true --timeout=120s >>"$LOG" 2>&1 || true
    k delete clusterrolebinding,clusterrole -l "$EKSINT_LABEL=$RUN_ID" --ignore-not-found >>"$LOG" 2>&1 || true
    k delete namespace -l "$EKSINT_LABEL=$RUN_ID" --wait=false >>"$LOG" 2>&1 || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# phase_dir NAME: each phase's archive, sealed on its own so one phase's failure never invalidates another's record.
phase_dir() { mkdir -p "$OUT/$1" && echo "$OUT/$1"; }
# skip NAME WHY: the phase's directory says it was not run and why, which a reader must see instead of no directory.
skip() {
  local d
  d=$(phase_dir "$1")
  printf 'SKIPPED: %s\n' "$2" >"$d/verdict.txt"
  log "phase $1 skipped: $2"
}

# --- shared stack ------------------------------------------------------------------------------------------------
# Each phase runs in a subshell of its own, so the engine being up is a file, not a variable.
stack_up() { [ -e "$WORK/stack-up" ]; }
# placement: every Deployment of this run except the engine stays off the GPU nodes by label, so nothing but the
# engine can land on, or hold, the paid card.
PLACEMENT='{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[
  {"key":"platform.lkhun9311.github.io/gpu","operator":"DoesNotExist"},
  {"key":"platform.lkhun9311.github.io/train","operator":"DoesNotExist"},
  {"key":"platform.lkhun9311.github.io/gpu-sharing","operator":"DoesNotExist"}]}]}}}'

# render_into NS: rewrites a rendered stream into NS, drops Namespace objects, keeps workloads off GPU nodes, and sets
# the pull policy the images need; it refuses a workload that already tolerates the GPU taint.
render_into() {
  python3 -I -c '
import json, sys, yaml
ns, placement, pull = sys.argv[1], json.loads(sys.argv[2]), sys.argv[3]
out = []
for d in yaml.safe_load_all(sys.stdin):
    if not d or d["kind"] == "Namespace":
        continue
    if d["kind"] not in ("ClusterRole", "ClusterRoleBinding"):
        d["metadata"]["namespace"] = ns
    spec = None
    if d["kind"] == "Deployment":
        spec = d["spec"]["template"]["spec"]
    elif d["kind"] == "CronJob":
        spec = d["spec"]["jobTemplate"]["spec"]["template"]["spec"]
    if spec is not None:
        if spec.get("tolerations"):
            sys.exit("%s %s tolerates %r; this run keeps it off the GPU nodes" % (d["kind"], d["metadata"]["name"], spec["tolerations"]))
        spec["affinity"] = placement
        for c in spec["containers"]:
            if "imagePullPolicy" in c and c["imagePullPolicy"] == "Never":
                c["imagePullPolicy"] = pull
    out.append(d)
print(yaml.safe_dump_all(out))' "$1" "$PLACEMENT" "$IMAGE_PULL"
}

# workloads_only: the Deployments and CronJobs of a rendered stream, which is what the archive needs to say what ran.
# RBAC objects stay out of the archive; they are the repository's own files and say nothing about this run.
workloads_only() {
  python3 -I -c '
import sys, yaml
print(yaml.safe_dump_all([d for d in yaml.safe_load_all(sys.stdin) if d and d["kind"] in ("Deployment", "CronJob")]))'
}

# label_run: adds the run label to every object in a stream, so cluster-scoped ones are found by the cleanup.
label_run() {
  python3 -I -c '
import sys, yaml
key, val = sys.argv[1], sys.argv[2]
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    d["metadata"].setdefault("labels", {})[key] = val
print(yaml.safe_dump_all(docs))' "$EKSINT_LABEL" "$RUN_ID"
}

stack_tracing() {
  own_ns "$NS_T" >>"$LOG" || return 1
  kubectl kustomize config/tracing-kind 2>>"$LOG" | render_into "$NS_T" | label_run >"$WORK/tracing.yaml" || return 1
  k apply -f "$WORK/tracing.yaml" >>"$LOG" 2>&1 || return 1
  kwait "$NS_T" rollout status deploy/otel-collector --timeout=300s || return 1
  kwait "$NS_T" rollout status deploy/jaeger --timeout=300s
}

stack_client() {
  own_ns "$NS_C" >>"$LOG" || return 1
  k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $NS_C, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  affinity: $(tr -d '\n' <<<"$PLACEMENT")
  containers:
    - name: client
      image: busybox:1.37.0
      command: ["sleep", "86400"]
      resources: {requests: {cpu: 500m, memory: 256Mi}}
EOF
  kwait "$NS_C" wait --for=condition=Ready pod/client --timeout=300s
}
cx() { k -n "$NS_C" exec client -- "$@"; }

# stack_engine: the engine this run's gateways route to, behind a Service of its own, fronted by an InferenceDeployment
# with route-to-unowned-service, the routing record the gateway follows to a Deployment made by hand.
# On EKS it is the GitOps engine's own Pod template, with the trace endpoint added; on kind it is the CPU stub.
stack_engine() {
  own_ns "$NS_E" >>"$LOG" || return 1
  if [ "$TARGET" = eks ]; then
    k -n "$SERVE_NS" get deploy "$SERVE_INFD" -o json >"$OUT/trace-bill/gitops-engine-deployment.json" 2>>"$LOG" || {
      echo "could not read the GitOps engine $SERVE_NS/$SERVE_INFD"
      return 1
    }
    k -n "$SERVE_NS" get inferencedeployment "$SERVE_INFD" -o json >"$OUT/trace-bill/gitops-engine-before.json" 2>>"$LOG" || return 1
    # The card holds one engine, so the study's goes to zero first; the session's teardown deletes the cluster after.
    run k -n "$SERVE_NS" patch inferencedeployment "$SERVE_INFD" --type merge -p '{"spec":{"replicas":0}}' || return 1
    local sel
    sel=$(jq -r '.spec.selector.matchLabels | to_entries | map("\(.key)=\(.value)") | join(",")' \
      "$OUT/trace-bill/gitops-engine-deployment.json") || return 1
    [ -n "$sel" ] || { echo "the GitOps engine's Deployment has no selector to wait on"; return 1; }
    wait_until 600 bash -c "[ -z \"\$(kubectl --context '$CONTEXT' -n '$SERVE_NS' get pods -l '$sel' -o name 2>/dev/null)\" ]" || {
      echo "the GitOps engine's Pod did not leave within 600 s"
      return 1
    }
    python3 -I - "$OUT/trace-bill/gitops-engine-deployment.json" "$NS_E" "$OTLP" "$EKSINT_LABEL" "$RUN_ID" "$MODEL" \
      "$ENGINE_EXTRA_ARGS" "$ENGINE_STUB_IMAGE" "$ENGINE_STUB_URI" >"$WORK/engine.json" <<'PY' || return 1
import json, sys
src, ns, otlp, key, run, model, extra, stub_image, stub_uri = sys.argv[1:]
d = json.load(open(src))
tpl = d["spec"]["template"]
c = tpl["spec"]["containers"][0]
args = []
skip_next = False
for a in c["args"]:
    # HoldCap's prefill cap belongs to the study's engine, and this run's gateways admit with admission off.
    if a.startswith("--long-prefill-token-threshold"):
        continue
    if a.startswith("--served-model-name="):
        if a.split("=", 1)[1] != model:
            sys.exit("the GitOps engine serves %r, and this run sends %r" % (a.split("=", 1)[1], model))
        # A second served name, stub, lets the HA phase's loadgen, which always asks for model stub, reach this engine.
        args += ["--served-model-name", model, "stub"]
        continue
    args.append(a)
if not any(a.startswith("--served-model-name") for a in c["args"]):
    sys.exit("the GitOps engine names no --served-model-name, so the rendering is not the one this run was written for")
args.append("--otlp-traces-endpoint=" + otlp)
args += extra.split()
if stub_image:
    # Only what the CPU cannot run is changed: the image, and the flags the stub does not know.
    # The device, the node selection, the tolerations, the memory, the probes and the port stay the engine's.
    if args[0] != model:
        sys.exit("the engine's first argument is %r, not the model, so the stub's arguments cannot be derived" % args[0])
    known = [a for a in args[1:] if a.startswith("--") and not a.startswith(("--otlp-", "--enable-log-", "--served-model-name"))]
    c["image"] = stub_image
    args = ["--model", model, "--model-path", stub_uri] + known
c["args"] = args
c.setdefault("env", []).append({"name": "OTEL_SERVICE_NAME", "value": "vllm"})
# The operator's ServiceAccount lives in the engine's own namespace, and vLLM calls no API, so the default one serves.
tpl["spec"].pop("serviceAccountName", None)
tpl["spec"].pop("serviceAccount", None)
# A gate the source Pod carried would hold this copy unscheduled with nothing here to lift it.
tpl["spec"].pop("schedulingGates", None)
labels = {"app": "eksint-vllm", key: run}
tpl["metadata"] = {"labels": labels, "annotations": {"kubectl.kubernetes.io/default-container": c["name"]}}
out = {"apiVersion": "apps/v1", "kind": "Deployment",
       "metadata": {"name": "eksint-vllm", "namespace": ns, "labels": {key: run}},
       "spec": {"replicas": 1, "strategy": {"type": "Recreate"}, "selector": {"matchLabels": {"app": "eksint-vllm"}},
                "template": tpl}}
json.dump(out, sys.stdout, indent=1)
PY
  else
    jq -n --arg ns "$NS_E" --arg img "$STUB_IMAGE" --arg pull "$IMAGE_PULL" --arg model "$MODEL" --arg uri "$STUB_URI" \
      --arg key "$EKSINT_LABEL" --arg run "$RUN_ID" '
      {apiVersion: "apps/v1", kind: "Deployment", metadata: {name: "eksint-vllm", namespace: $ns, labels: {($key): $run}},
       spec: {replicas: 1, selector: {matchLabels: {app: "eksint-vllm"}},
         template: {metadata: {labels: {app: "eksint-vllm", ($key): $run}},
           spec: {containers: [{name: "server", image: $img, imagePullPolicy: $pull,
             args: ["--model", $model, "--model-path", $uri], ports: [{name: "http", containerPort: 8090}],
             readinessProbe: {httpGet: {path: "/health", port: "http"}}}]}}}}' >"$WORK/engine.json" || return 1
  fi
  cp "$WORK/engine.json" "$OUT/trace-bill/engine-deployment.json"
  k apply -f "$WORK/engine.json" >>"$LOG" 2>&1 || return 1
  local svc
  for svc in eksint-vllm stub; do
    k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: v1
kind: Service
metadata: {name: $svc, namespace: $NS_E, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  selector: {app: eksint-vllm}
  ports: [{name: http, port: $ENGINE_PORT, targetPort: http}]
EOF
  done
  # Two routing records on the one engine: the served model, and stub for the HA phase's loadgen.
  # replicas 0 keeps the operator from starting an engine of its own, and the annotation keeps the gateway routing to
  # the Service above, which the operator reports as a conflict because it did not make it.
  local name model
  for name in eksint-vllm stub; do
    if [ "$name" = stub ]; then model=stub; else model=$MODEL; fi
    k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: $name
  namespace: $NS_E
  labels: {$EKSINT_LABEL: $RUN_ID}
  annotations: {platform.lkhun9311.github.io/route-to-unowned-service: "true"}
spec:
  model: {name: "$model", storageUri: "$STUB_URI"}
  image: $STUB_IMAGE
  gpuCount: 0
  replicas: 0
  port: $ENGINE_PORT
EOF
  done
  k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: eksint-$RUN_ID, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  tenant: $TENANT
  targetNamespace: $NS_E
  gpuClass: $GPU_CLASS
  limits: {gpuCount: 1}
EOF
  # Weights load and memory profiling take minutes on a fresh Pod, which the startup probe the template carries allows.
  kwait "$NS_E" rollout status deploy/eksint-vllm --timeout=1200s
}

# gateway_manifest NAME_PREFIX NS BASE ARGS_JSON REPLICAS EXTRA_ENV_JSON: config/gateway or config/gateway-ha rendered
# into NS under a prefix, with this commit's image, the given arguments and environment.
gateway_manifest() {
  local prefix=$1 ns=$2 base=$3 args=$4 replicas=$5 env=$6 dir=$WORK/gw-$1
  mkdir -p "$dir"
  cat >"$dir/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: $ns
namePrefix: $prefix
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
      value: $replicas
EOF
  kubectl kustomize "$dir" 2>>"$LOG" | python3 -I -c '
import json, sys, yaml
img, pull, env, placement = sys.argv[1], sys.argv[2], json.loads(sys.argv[3]), json.loads(sys.argv[4])
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
images = 0
for d in docs:
    if d["kind"] == "Deployment":
        spec = d["spec"]["template"]["spec"]
        spec["affinity"] = placement
        for c in spec["containers"]:
            c["image"], c["imagePullPolicy"] = img, pull
            c.setdefault("env", []).extend(env)
            images += 1
if images != 1:
    sys.exit("the rendered gateway has %d containers, not one" % images)
print(yaml.safe_dump_all(docs))' "$GATEWAY_IMAGE" "$IMAGE_PULL" "$env" "$PLACEMENT" | label_run
}

# --- phase trace-bill ---------------------------------------------------------------------------------------------
phase_trace_bill() {
  local D=$OUT/trace-bill why
  mkdir -p "$D"
  log "trace-bill: tracing backend, client, engine"
  stack_tracing || { echo "the collector or Jaeger did not come up"; return 1; }
  stack_client || { echo "the client Pod did not come up"; return 1; }
  why=$(stack_engine) || { echo "engine: ${why:-see run.log}"; return 1; }
  : >"$WORK/stack-up"

  log "trace-bill: gateway with its usage ledger and traces"
  own_ns "$NS_G" >>"$LOG" || return 1
  k -n "$NS_G" create secret generic gateway-api-keys >>"$LOG" 2>&1 || return 1
  k -n "$NS_G" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || return 1
  k -n "$NS_G" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || return 1
  # The client is a Pod of this run inside the cluster, so the gateway trusts its traceparent, and the trace id the
  # client chose is the one the gateway, the engine and the ledger carry.
  gateway_manifest eksint- "$NS_G" config/gateway \
    '["--admission-mode=off","--trust-client-trace-context=true","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]' \
    1 "[{\"name\":\"OTEL_EXPORTER_OTLP_ENDPOINT\",\"value\":\"$OTLP\"},{\"name\":\"OTEL_SERVICE_NAME\",\"value\":\"gpuaas-gateway\"}]" \
    >"$WORK/gateway.yaml" || return 1
  python3 -I - "$WORK/gateway.yaml" <<'PY' || return 1
import sys, yaml
p = sys.argv[1]
docs = [d for d in yaml.safe_load_all(open(p)) if d]
for d in docs:
    if d["kind"] == "Deployment":
        spec = d["spec"]["template"]["spec"]
        spec["volumes"] = [{"name": "usage", "emptyDir": {}}, {"name": "prices", "configMap": {"name": "usage-prices"}},
                           {"name": "usage-token", "secret": {"secretName": "usage-token"}}]
        spec["containers"][0]["volumeMounts"] = [{"name": "usage", "mountPath": "/var/lib/usage"},
            {"name": "prices", "mountPath": "/etc/usage", "readOnly": True},
            {"name": "usage-token", "mountPath": "/etc/usage-token", "readOnly": True}]
open(p, "w").write(yaml.safe_dump_all(docs))
PY
  workloads_only <"$WORK/gateway.yaml" >"$D/gateway.yaml"
  k apply --server-side -f "$WORK/gateway.yaml" >>"$LOG" 2>&1 || return 1
  kwait "$NS_G" rollout status deploy/eksint-gateway --timeout=300s || return 1
  k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: v1
kind: Service
metadata: {name: gateway-usage, namespace: $NS_G, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
EOF
  local GW=http://eksint-gateway.$NS_G.svc:8080/v1/chat/completions
  local USAGE=http://gateway-usage.$NS_G.svc:8081
  local API=http://control-api.$CNS.svc:8080

  log "trace-bill: control API and billing, each with the OpenTelemetry agent"
  local agent_env
  agent_env=$(jq -nc --arg otlp "$OTLP" '[
    {name: "JAVA_TOOL_OPTIONS", value: "-javaagent:/app/otel/opentelemetry-javaagent.jar"},
    {name: "OTEL_EXPORTER_OTLP_ENDPOINT", value: $otlp}, {name: "OTEL_EXPORTER_OTLP_PROTOCOL", value: "grpc"},
    {name: "OTEL_TRACES_EXPORTER", value: "otlp"}, {name: "OTEL_METRICS_EXPORTER", value: "none"},
    {name: "OTEL_LOGS_EXPORTER", value: "none"}, {name: "OTEL_INSTRUMENTATION_SPRING_BATCH_ENABLED", value: "true"},
    {name: "OTEL_RESOURCE_PROVIDERS_AWS_ENABLED", value: "false"}, {name: "OTEL_RESOURCE_PROVIDERS_GCP_ENABLED", value: "false"}]')
  # The agent's cloud resource providers would ask the node's metadata service for the account and instance ids and put
  # them on every span, which this archive must not carry; they are off, and REDACT_LITERAL catches the account anyway.
  own_ns "$CNS" >>"$LOG" || return 1
  k -n "$CNS" create secret generic control-api-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || return 1
  k -n "$CNS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || return 1
  # The control API's gRPC port serves TLS only, and its Pod waits for this Secret.
  { grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "control-api.$CNS.svc"; } >>"$LOG" 2>&1 || return 1
  k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 || return 1
  # Billing calls with its ServiceAccount's own token, which this cluster's apiserver signs, so the control API gets the
  # apiserver's public keys and the one binding that token needs.
  ISSUER=$(kube_token_issuer "$WORK" k 2>>"$LOG") || return 1
  cat >"$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: $ADMIN, password: "{noop}$ADMIN_PW", role: ADMIN}
  tokens:
    issuers:
      - issuer: "$ISSUER"
        kind: WORKLOAD
        audience: control-api
        jwk-set-file: /etc/control-api/jwks.json
        callers:
          - {subject: "system:serviceaccount:$BNS:billing", role: USAGE_READER}
  usage:
    pull-interval: 2s
    sources:
      - {name: gateway, url: "$USAGE", token-file: /etc/usage-token/token}
EOF
  k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" --from-file=jwks.json="$WORK/jwks.json" >>"$LOG" 2>&1 || return 1
  # Postgres keeps its data in an emptyDir: an EKS cluster here has no default StorageClass, and the session is the data's
  # whole life.
  sed -e "s/GATEWAY_NS/$NS_G/g" -e "s#control-api:TAG#$CONTROL_API_IMAGE#" services/control-api/deploy/kind.yaml |
    python3 -I -c '
import json, sys, yaml
env, svc = json.loads(sys.argv[1]), sys.argv[2]
out = []
for d in yaml.safe_load_all(sys.stdin):
    if not d or d["kind"] in ("Namespace", "PersistentVolumeClaim"):
        continue
    if d["kind"] == "Deployment":
        spec = d["spec"]["template"]["spec"]
        for v in spec.get("volumes", []):
            if "persistentVolumeClaim" in v:
                del v["persistentVolumeClaim"]
                v["emptyDir"] = {}
        if d["metadata"]["name"] == "control-api":
            spec["containers"][0].setdefault("env", []).extend(env + [{"name": "OTEL_SERVICE_NAME", "value": svc}])
    out.append(d)
print(yaml.safe_dump_all(out))' "$agent_env" control-api | render_into "$CNS" | python3 -I -c '
import sys, yaml
# The Role and RoleBinding in the gateway namespace keep their namespace; render_into moved them, so they go back.
gw = sys.argv[1]
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
for d in docs:
    if d["kind"] in ("Role", "RoleBinding"):
        d["metadata"]["namespace"] = gw
print(yaml.safe_dump_all(docs))' "$NS_G" | label_run >"$WORK/control-api.yaml" || return 1
  workloads_only <"$WORK/control-api.yaml" >"$D/control-api.yaml"
  k apply -f "$WORK/control-api.yaml" >>"$LOG" 2>&1 || return 1
  kwait "$CNS" rollout status deploy/postgres --timeout=300s || return 1
  kwait "$CNS" rollout status deploy/control-api --timeout=600s || return 1
  cpsql() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -v ON_ERROR_STOP=1 -tAc "$1"; }

  own_ns "$BNS" >>"$LOG" || return 1
  k -n "$BNS" create secret generic billing-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || return 1
  # Billing verifies the control API with this CA; its key stays in the private directory.
  k -n "$BNS" create configmap control-api-ca --from-file=ca.crt="$WORK/ca.crt" >>"$LOG" 2>&1 || return 1
  sed -e "s#billing:TAG#$BILLING_IMAGE#" services/control-api/deploy/billing-kind.yaml | python3 -I -c '
import json, sys, yaml
env = json.loads(sys.argv[1])
out = []
for d in yaml.safe_load_all(sys.stdin):
    if not d or d["kind"] in ("Namespace", "PersistentVolumeClaim"):
        continue
    if d["kind"] == "Deployment":
        for v in d["spec"]["template"]["spec"].get("volumes", []):
            if "persistentVolumeClaim" in v:
                del v["persistentVolumeClaim"]
                v["emptyDir"] = {}
    if d["kind"] == "CronJob":
        c = d["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]
        c.setdefault("env", []).extend(env + [{"name": "OTEL_SERVICE_NAME", "value": "billing"}])
    out.append(d)
print(yaml.safe_dump_all(out))' "$agent_env" | render_into "$BNS" | label_run >"$WORK/billing.yaml" || return 1
  workloads_only <"$WORK/billing.yaml" >"$D/billing.yaml"
  k apply -f "$WORK/billing.yaml" >>"$LOG" 2>&1 || return 1
  kwait "$BNS" rollout status deploy/billing-postgres --timeout=300s || return 1
  bpsql() { k -n "$BNS" exec deploy/billing-postgres -- psql -U billing -d billing -v ON_ERROR_STOP=1 -tAc "$1"; }
  job_from_cronjob() {
    k -n "$BNS" create job "$1" --from=cronjob/billing-rate --dry-run=client -o json |
      jq ".spec.backoffLimit = 0 | .metadata.labels[\"$EKSINT_LABEL\"] = \"$RUN_ID\" | $2" | k apply -f - >>"$LOG" 2>&1
  }
  wait_job() {
    local end=$(($(date +%s) + $2)) s=""
    while [ "$(date +%s)" -lt "$end" ]; do
      s=$(k -n "$BNS" get job "$1" -o jsonpath='{.status.succeeded}/{.status.failed}' 2>>"$LOG") || s=""
      case $s in 1/* | */[1-9]*) break ;; esac
      sleep 3
    done
    echo "$s"
  }
  job_from_cronjob billing-migrate '(.spec.template.spec.containers[0].env |= map(if .name == "BILLING_RUN_ENABLED" then .value = "false" else . end))' || return 1
  local migrated=""
  for _ in $(seq 1 90); do
    migrated=$(bpsql "SELECT count(*) FROM flyway_schema_history WHERE success AND version IN ('1', '2', '3')" 2>>"$LOG") || migrated=""
    [ "$migrated" = 3 ] && break
    sleep 5
  done
  [ "$migrated" = 3 ] || { echo "billing's Flyway migrations V1 to V3 did not all succeed"; return 1; }
  wait_job billing-migrate 60 >>"$LOG"
  k -n "$BNS" delete job billing-migrate --wait=true >>"$LOG" 2>&1 || return 1
  local RATE_DATE
  RATE_DATE=$(date -u -d yesterday +%Y-%m-%d)
  bpsql "BEGIN;
INSERT INTO token_price_versions (version, description) VALUES ($PRICE_VERSION, 'integration rehearsal price, not a list price');
INSERT INTO token_prices (version, model, input_usd_per_mtok, output_usd_per_mtok) VALUES ($PRICE_VERSION, '$MODEL', $PRICE_IN, $PRICE_OUT);
INSERT INTO fx_rates (base, quote, rate_date, version, krw_per_usd, source, source_date)
  VALUES ('USD', 'KRW', DATE '$RATE_DATE', 1, $KRW_PER_USD, 'integration rehearsal fixed rate, not a market rate', DATE '$RATE_DATE');
COMMIT;" >>"$LOG" 2>&1 || { echo "could not seed the price and the rate"; return 1; }

  log "trace-bill: tenant and key through the control API"
  api() {
    if [ "$1" = POST ]; then
      cx wget -q -O - -T 30 --header "Authorization: Basic $ADMIN_B64" --header 'Content-Type: application/json' --post-data "${3:-}" "$API$2"
    else
      cx wget -q -O - -T 30 --header "Authorization: Basic $ADMIN_B64" "$API$2"
    fi
  }
  wait_until 300 cx wget -q -O /dev/null -T 5 "$API/actuator/health/readiness" || { echo "the control API never answered ready"; return 1; }
  api POST /api/v1/tenants "{\"id\":\"$TENANT\",\"displayName\":\"EKS integration\"}" >>"$LOG" || return 1
  local KEY
  KEY=$(api POST "/api/v1/tenants/$TENANT/keys" '{"scopes":["inference"]}' | jq -r .secret) || return 1
  [ -n "$KEY" ] && [ "$KEY" != null ] || { echo "the control API returned no key"; return 1; }
  # The HA phase sends as the same tenant with a key of its own, so it never depends on this key's lifetime.
  printf '%s' "$KEY" >"$WORK/key"

  log "trace-bill: smoke until the gateway serves the key"
  local smoke=0 ok=""
  for _ in $(seq 1 60); do
    smoke=$((smoke + 1))
    cx wget -q -O /dev/null -T 60 --header "Authorization: Bearer $KEY" --header 'Content-Type: application/json' \
      --post-data "{\"model\":\"$MODEL\",\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" "$GW" 2>>"$LOG" && { ok=1; break; }
    sleep 5
  done
  [ -n "$ok" ] || { echo "the gateway did not serve the issued key after $smoke tries"; return 1; }
  local FROM_S FROM TO_S TO
  FROM_S=$(($(date +%s) + 2))
  while [ "$(date +%s)" -le "$FROM_S" ]; do sleep 1; done
  FROM=$(date -u -d "@$FROM_S" +%Y-%m-%dT%H:%M:%SZ)

  log "trace-bill: $N traced requests at concurrency $C"
  # Each request carries a traceparent whose trace id the client chose: the run's 16 hex digits and the request's index,
  # so the judge can name every trace it must find without reading anything the system under test wrote.
  local TRACE_HEX RID_PREFIX
  TRACE_HEX=$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')
  RID_PREFIX=eksint-$RUN_ID
  local LOAD_SH='n=$1 c=$2 prefix=$3 key=$4 model=$5 target=$6 trace=$7 maxtok=$8
mkdir -p /work/out
w=0
while [ "$w" -lt "$c" ]; do
  (i=$w
  while [ "$i" -lt "$n" ]; do
    case $((i % 4)) in 0) plen=4 ;; 1) plen=64 ;; 2) plen=400 ;; *) plen=1600 ;; esac
    content=$(head -c "$plen" /dev/zero | tr "\0" x)
    tid=$(printf "%s%016x" "$trace" "$i")
    sid=$(printf "%016x" $((i + 1)))
    echo "$i $tid" >>"/work/out/trace.$w"
    body="{\"model\":\"$model\",\"max_tokens\":$maxtok,\"messages\":[{\"role\":\"user\",\"content\":\"$content\"}],\"stream\":true,\"stream_options\":{\"include_usage\":true}}"
    wget -S -T 300 -O "/work/out/$i.body" --header "Authorization: Bearer $key" --header "Content-Type: application/json" \
      --header "X-Request-Id: $prefix-$i" --header "traceparent: 00-$tid-$sid-01" --post-data "$body" "$target" 2>"/work/out/$i.hdr"
    echo "$i $?" >>"/work/out/exit.$w"
    i=$((i + c))
  done) &
  w=$((w + 1))
done
wait
touch /work/out/done'
  local LOAD_START
  LOAD_START=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  timeout 1500 kubectl --context "$CONTEXT" -n "$NS_C" exec client -- sh -c "$LOAD_SH" load "$N" "$C" "$RID_PREFIX" \
    "$KEY" "$MODEL" "$GW" "$TRACE_HEX" "$MAX_TOKENS" >>"$LOG" 2>&1 || log "the load command exited non-zero; what the client wrote is still judged"
  log "trace-bill: load from $LOAD_START to $(date -u +%H:%M:%SZ)"
  mkdir -p "$D/client-raw"
  cx tar cf - -C /work out | tar xf - -C "$D/client-raw" || { echo "could not copy the client's files"; return 1; }

  log "trace-bill: the ledger settles, the window closes"
  records_page() { cx wget -q -O - -T 10 --header "Authorization: Bearer $USAGE_TOKEN" "$USAGE/usage/records?after=$1&limit=5000" 2>>"$LOG"; }
  local prev="" settled="" cur end
  end=$(($(date +%s) + 180))
  while [ "$(date +%s)" -lt "$end" ]; do
    cur=$(records_page 0 | jq -r .maxSeq) || cur=""
    if [ -n "$cur" ] && [ "$cur" = "$prev" ]; then settled=$cur; break; fi
    prev=$cur
    sleep 5
  done
  [ -n "$settled" ] || { echo "the gateway's ledger did not stop moving within 180 s"; return 1; }
  TO_S=$(($(date +%s) + 2))
  while [ "$(date +%s)" -le "$TO_S" ]; do sleep 1; done
  TO=$(date -u -d "@$TO_S" +%Y-%m-%dT%H:%M:%SZ)
  local after=0 last
  : >"$D/gateway-records.jsonl"
  while :; do
    records_page "$after" >"$WORK/page.json" || { echo "could not read /usage/records after $after"; return 1; }
    jq -c '.records[]' "$WORK/page.json" >>"$D/gateway-records.jsonl" || return 1
    last=$(jq -r '.records[-1].seq // empty' "$WORK/page.json") || return 1
    [ -n "$last" ] || break
    after=$last
  done

  log "trace-bill: the control API vouches for the window, billing rates it"
  local caught=false mark
  end=$(($(date +%s) + 180))
  while [ "$(date +%s)" -lt "$end" ]; do
    mark=$(cpsql "SELECT caught_up_at >= TIMESTAMPTZ '$TO' FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || mark=""
    [ "$mark" = t ] && { caught=true; break; }
    sleep 2
  done
  while [ "$(date +%s)" -le $((TO_S + 11)) ]; do sleep 1; done
  local BILL_START_US
  BILL_START_US=$(($(date +%s) * 1000000))
  job_from_cronjob billing-rate-eksint "(.spec.template.spec.containers[0].args = [\"--from=$FROM\", \"--to=$TO\", \"--tenant=$TENANT\"])
    | (.spec.template.spec.containers[0].env += [{\"name\": \"BILLING_SETTLE_AFTER\", \"value\": \"10s\"}])" || return 1
  local job_state
  job_state=$(wait_job billing-rate-eksint 900)
  log "trace-bill: rating Job $job_state (succeeded/failed)"
  k -n "$BNS" logs job/billing-rate-eksint >"$D/billing-job.log" 2>&1 || true
  jq -n --arg s "$job_state" '($s | split("/")) as $p | {succeeded: (($p[0] // "") | if . == "" then 0 else tonumber end),
    failed: (($p[1] // "") | if . == "" then 0 else tonumber end)}' >"$D/job.json" || return 1

  log "trace-bill: archive the ledgers and the invoice"
  local W="tenant_id = '$TENANT' AND window_from = TIMESTAMPTZ '$FROM' AND window_to = TIMESTAMPTZ '$TO'"
  bpsql "SELECT row_to_json(i) FROM invoices i WHERE $W" >"$D/invoice.json" 2>>"$LOG"
  bpsql "SELECT coalesce(json_agg(l ORDER BY entry_id), '[]') FROM invoice_lines l WHERE $W" >"$D/invoice-lines.json" 2>>"$LOG"
  bpsql "SELECT coalesce(json_agg(r ORDER BY id), '[]') FROM invoice_reconciliations r WHERE $W" >"$D/reconciliations.json" 2>>"$LOG"
  bpsql "SELECT coalesce(json_agg(p), '[]') FROM token_prices p" >"$D/prices.json" 2>>"$LOG"
  bpsql "SELECT row_to_json(f) FROM fx_rates f WHERE version = 1 AND rate_date = DATE '$RATE_DATE'" >"$D/fx.json" 2>>"$LOG"
  cpsql "SELECT coalesce(json_agg(u ORDER BY ended_at), '[]') FROM (SELECT entry_id, request_id, tenant_id, model, outcome,
    accuracy, input_tokens, output_tokens, ended_at, trace_id FROM usage_ledger WHERE tenant_id = '$TENANT') u" >"$D/control-api-ledger.json" 2>>"$LOG"
  cpsql "SELECT row_to_json(c) FROM ingest_cursors c WHERE source = 'gateway'" >"$D/ingest-cursor.json" 2>>"$LOG"

  log "trace-bill: read every trace back from Jaeger"
  # Spans reach Jaeger through the collector's batch processor, and the Java agent's exporter flushes on its own
  # schedule, so the read waits for the billing trace to appear rather than a fixed time.
  local JSH='jaeger=$1; mkdir -p /work/jaeger; cd /work/jaeger
for f in /work/out/trace.*; do
  while read -r i tid; do
    wget -q -O "$tid.json" -T 20 "$jaeger/api/traces/$tid" || echo "$tid" >>missing.txt
  done <"$f"
done
wget -q -O services.json -T 20 "$jaeger/api/services" || true'
  sleep 15
  kubectl --context "$CONTEXT" -n "$NS_C" exec client -- sh -c "$JSH" jaeger "$JAEGER" >>"$LOG" 2>&1 || true
  # Billing writes one trace for every statement outside a request, and Jaeger answers with the newest up to the limit.
  # On 2026-12-26 one window had 125, and the two that cross to the control API were the 21st and the 43rd newest.
  # So the query asks for traces with a gRPC span of billing, by the attribute's old name and then its stable one.
  # The judge refuses an answer that reaches the limit, because what Jaeger left out is unknown.
  local svc_ok="" tag BILL_TRACE_LIMIT=100
  for _ in $(seq 1 24); do
    for tag in rpc.system rpc.system.name; do
      cx wget -q -O - -T 20 "$JAEGER/api/traces?service=billing&tags=%7B%22$tag%22%3A%22grpc%22%7D&start=$BILL_START_US&end=$((($(date +%s) + 60) * 1000000))&limit=$BILL_TRACE_LIMIT" \
        >"$WORK/billing-traces.json" 2>>"$LOG" && [ "$(jq '.data | length' "$WORK/billing-traces.json" 2>/dev/null)" -gt 0 ] 2>/dev/null &&
        { svc_ok=1; break 2; }
    done
    sleep 5
  done
  [ -n "$svc_ok" ] || log "trace-bill: Jaeger returned no billing trace with a gRPC span within 120 s; the judge reports it"
  cp "$WORK/billing-traces.json" "$D/jaeger-billing.json" 2>/dev/null || echo '{"data":[]}' >"$D/jaeger-billing.json"
  mkdir -p "$D/jaeger"
  cx tar cf - -C /work jaeger | tar xf - -C "$D" || { echo "could not copy the traces"; return 1; }

  k get pods -A -o json | jq -r '.items[] | .metadata as $m | .status.containerStatuses[]? |
    [$m.namespace, $m.name, .name, .image, .imageID] | @tsv' >"$D/images.tsv" 2>>"$LOG" || true
  k -n "$NS_G" logs deploy/eksint-gateway --tail=300 >"$D/gateway.log" 2>&1 || true
  k -n "$CNS" logs deploy/control-api --tail=300 >"$D/control-api.log" 2>&1 || true
  k -n "$NS_E" logs deploy/eksint-vllm --tail=300 >"$D/engine.log" 2>&1 || true
  k -n "$NS_T" logs deploy/otel-collector --tail=200 >"$D/collector.log" 2>&1 || true
  local setup not_shown
  if [ -n "$ENGINE_STUB_IMAGE" ]; then
    setup="- kind, CPU stub engine (\`$ENGINE_STUB_URI\`) in the GitOps engine's own Pod template, no GPU; every other step is the EKS run's."
    not_shown="- A GPU engine, a real tokenizer, or vLLM's own spans: the stub emits none."
  elif [ "$TARGET" = eks ]; then
    setup="- EKS, one g5.xlarge Spot A10G running vLLM v0.27.1 (the GitOps engine's own Pod template, with --otlp-traces-endpoint), the control API, billing and their Postgres on the CPU node."
    not_shown="- More than one tenant, model, window or price version; any engine but this one vLLM build and model."
  else
    setup="- kind, CPU stub engine (\`$STUB_URI\`), no GPU; the same manifests and images as the EKS run."
    not_shown="- A GPU engine, a real tokenizer, or vLLM's own spans: the stub emits none."
  fi
  jq -n --arg commit "$COMMIT" --arg tenant "$TENANT" --arg model "$MODEL" --argjson n "$N" --argjson c "$C" \
    --arg from "$FROM" --arg to "$TO" --arg prefix "$RID_PREFIX" --argjson pv "$PRICE_VERSION" --arg stub "$STUB_URI" \
    --argjson caught "$caught" --argjson smoke "$smoke" --arg target "$TARGET" --arg trace "$TRACE_HEX" \
    --argjson maxtok "$MAX_TOKENS" --arg setup "$setup" --arg notshown "$not_shown" --arg stubimage "$ENGINE_STUB_IMAGE" \
    --argjson tracelimit "$BILL_TRACE_LIMIT" '
    {commit: $commit, clean: true, tenant: $tenant, model: $model, n: $n, c: $c, window_from: $from, window_to: $to,
     request_id_prefix: $prefix, price_version: $pv, stub_uri: $stub, settle_after: "10s", smoke_tries: $smoke,
     caught_up_at_launch: $caught, accept_not_caught_up: [], target: $target, trace_prefix: $trace,
     max_tokens: $maxtok, billing_trace_limit: $tracelimit, engine: (if $target == "eks" and $stubimage == "" then "vllm" else "stub" end),
     setup_line: $setup, not_shown_line: $notshown}' >"$D/settings.json" || return 1

  log "trace-bill: judge"
  python3 -I hack/billing-e2e-kind/score.py "$D" >"$D/billing-verdict.txt" 2>&1
  local brc=$?
  python3 -I "$HERE/judge_trace.py" "$D" >"$D/trace-verdict.txt" 2>&1
  local trc=$?
  log "trace-bill: billing $(head -1 "$D/billing-verdict.txt"), traces $(head -1 "$D/trace-verdict.txt")"
  { echo "billing: $(head -1 "$D/billing-verdict.txt")"; echo "trace: $(head -1 "$D/trace-verdict.txt")"; } >"$D/verdict.txt"
  [ "$brc" = 0 ] && [ "$trc" = 0 ]
}

# --- phase ha -----------------------------------------------------------------------------------------------------
# ensure_engine brings up the tracing backend, the client and the engine when no earlier phase of this run did, so the
# gateway phases can run alone; with trace-bill first it does nothing.
ensure_engine() {
  stack_up && return 0
  local why
  mkdir -p "$OUT/trace-bill"
  log "$1: no earlier phase brought the engine up; bringing it up"
  stack_tracing || { echo "the collector or Jaeger did not come up"; return 1; }
  stack_client || { echo "the client Pod did not come up"; return 1; }
  why=$(stack_engine) || { echo "engine: ${why:-see run.log}"; return 1; }
  : >"$WORK/stack-up"
}

# ha_stack PHASE_DIR: the gateway phases' namespace, Redis, client Pod and loadgen, made once per run, and the
# variables and functions hack/gateway-ha/lib.sh expects, set again in every phase's subshell.
ha_stack() {
  local D=$1
  mkdir -p "$D/runs"
  ensure_engine "${D##*/}" || return 1
  if [ ! -e "$WORK/ha-stack-up" ]; then
    ha_stack_create || return 1
    : >"$WORK/ha-stack-up"
  fi
  # shellcheck disable=SC2034
  NS=$NS_H SNS=$NS_E GATE_RATE=20 GATE_STEP=5s GATE_TRIES=30 GATE_SETTLE_S=4
  # shellcheck disable=SC2034
  GW_URL=http://gwha-gateway.$NS_H.svc:8080/v1/chat/completions DIRECT_URL=http://stub.$NS_E.svc:$ENGINE_PORT/v1/chat/completions
  cx() { k -n "$NS_H" exec gwha-client -- "$@"; }
  host_ms() { python3 -c 'import time; print(f"{time.time()*1000:.3f}")'; }
  pod_now() { cx /tmp/loadgen -now 2>>"$LOG" | tr -d '\r'; }
  die() { log "${D##*/}: FAILED at: $*"; return 1; }
  # shellcheck source=hack/gateway-ha/lib.sh
  . hack/gateway-ha/lib.sh
}

ha_stack_create() {
  log "ha: namespace, Redis, client, loadgen"
  CGO_ENABLED=0 go build -buildvcs=false -o "$WORK/loadgen" ./experiments/gateway-ha/loadgen >>"$LOG" 2>&1 || { echo "could not build the loadgen"; return 1; }
  own_ns "$NS_H" >>"$LOG" || return 1
  k -n "$NS_H" create secret generic gateway-api-keys --from-literal=key-load="$TENANT" >>"$LOG" 2>&1 || return 1
  local redis_ref=$REDIS_IMG@$REDIS_DIGEST client_limit=""
  [ -z "$CLIENT_CPU_LIMIT" ] || client_limit=", limits: {cpu: $CLIENT_CPU_LIMIT}"
  k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: apps/v1
kind: Deployment
metadata: {name: gateway-redis, namespace: $NS_H, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  replicas: 1
  selector: {matchLabels: {app: gwha-redis}}
  template:
    metadata: {labels: {app: gwha-redis}}
    spec:
      affinity: $(tr -d '\n' <<<"$PLACEMENT")
      containers:
        - name: redis
          image: $redis_ref
          # DEBUG is off by default since Redis 7, and the redis phase freezes Redis with DEBUG SLEEP; local allows it
          # only from inside the Pod, which is where redis_cli runs it.
          args: ["--save", "", "--appendonly", "no", "--enable-debug-command", "local"]
          ports: [{containerPort: 6379, name: redis}]
          readinessProbe: {tcpSocket: {port: 6379}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: gateway-redis, namespace: $NS_H, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  selector: {app: gwha-redis}
  ports: [{name: redis, port: 6379, targetPort: redis}]
---
apiVersion: v1
kind: Pod
metadata: {name: gwha-client, namespace: $NS_H, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  affinity: $(tr -d '\n' <<<"$PLACEMENT")
  containers:
    - name: client
      image: $redis_ref
      command: ["sleep", "infinity"]
      # The loadgens send at most a few dozen requests a second, and a request is a reservation, not a cap.
      # A whole core is the likeliest reason this Pod never became Ready on EKS, where a study's collector already held
      # a core of one t3.large, so the Pod asks for what the loadgens use.
      resources: {requests: {cpu: $CLIENT_CPU, memory: 256Mi}$client_limit}
EOF
  kwait "$NS_H" rollout status deploy/gateway-redis --timeout=300s || return 1
  kwait "$NS_H" wait --for=condition=Ready pod/gwha-client --timeout="${CLIENT_WAIT_S}s" || return 1
  run k -n "$NS_H" cp "$WORK/loadgen" gwha-client:/tmp/loadgen || return 1
  run k -n "$NS_H" exec gwha-client -- sh -c 'chmod +x /tmp/loadgen && mkdir -p /tmp/runs' || return 1
}

phase_ha() {
  local D=$OUT/ha
  ha_stack "$D" || return 1
  local SAVED_OUT=$OUT
  OUT=$D
  local rc=0 arm rep
  for arm in tobe asis; do
    ha_arm "$arm" || { rc=1; break; }
    local reps=3
    [ "$arm" = asis ] && reps=1
    for rep in $(seq 1 "$reps"); do
      gated "podkill-$arm-r$rep" "$arm" ha_podkill "$arm" "$rep" || rc=1
      gated "rolling-$arm-r$rep" "$arm" ha_rolling "$arm" "$rep" || rc=1
    done
  done
  OUT=$SAVED_OUT
  cx() { k -n "$NS_C" exec client -- "$@"; }
  [ "$rc" = 0 ] || { echo "a drill or an arm failed; see run.log"; return 1; }
  jq -n --arg engine "$([ "$TARGET" = eks ] && echo vllm || echo stub)" --argjson rate "$HA_RATE" \
    '{engine: $engine, drill_rate: $rate, arms: {tobe: 3, asis: 1}}' >"$D/settings.json"
  python3 -I "$HERE/judge_ha.py" "$D" >"$D/verdict.txt" 2>&1
  local jrc=$?
  client_kept_up "$D" || return 1
  return "$jrc"
}

# client_kept_up D: the phase's loadgens sent at their registered rates, read from their own rows, or the phase fails.
# The client Pod asks for 250m rather than a core, and a starved client sends fewer requests into a fault window, so a
# verdict stands only beside the evidence that the client was not what set the pace.
client_kept_up() {
  local d=$1 line rc
  line=$(python3 -I "$HERE/client_keeps_up.py" "$d/runs" "$d/client-keepup.json" 2>&1)
  rc=$?
  printf 'client: %s\n' "$line" >>"$d/verdict.txt"
  [ "$rc" = 0 ] || { echo "$line, so the verdict is void"; return 1; }
}

REPLICAS=0
# OVERLAY_LINGER is the --shutdown-linger config/gateway-ha ships, read from the overlay itself.
# The arms below replace the overlay's whole argument list, which once dropped the linger without anyone noticing, so the
# to-be arm names it again and ha_arm checks the running Pods carry it.
OVERLAY_LINGER=$(grep -oE -- '--shutdown-linger=[0-9a-z.]+' config/gateway-ha/deployment-patch.yaml)
[ "$(wc -l <<<"$OVERLAY_LINGER")" = 1 ] && [ -n "$OVERLAY_LINGER" ] || abort "config/gateway-ha names no single --shutdown-linger"
TOBE_ARGS='"--admission-mode=off","--rate-limit-store=redis","--rate-limit-redis-addr=gateway-redis:6379","--rate-limit-redis-failure-policy=closed","--tenant-inflight-lease-ttl=10s"'

# ha_arm ARM: replaces whatever gateway runs in NS_H with ARM, and returns once it serves with the linger it should have.
#   asis   config/gateway, one replica, in-process limits
#   tobe   config/gateway-ha, three replicas sharing Redis, the overlay's linger
#   tobe0  tobe with --shutdown-linger=0s, the linger phase's control
#   tober  tobe with the in-flight cap on tenant $TENANT only, so tenant $TENANT_RL meets the rate limit alone
ha_arm() {
  local arm=$1 base args linger=""
  case "$arm" in
    asis) base=config/gateway; REPLICAS=1; args='["--admission-mode=off","--rate-limit-store=memory","--tenant-max-inflight=*=100000"]' ;;
    tobe | tobe0) base=config/gateway-ha; REPLICAS=3
      linger=$OVERLAY_LINGER
      [ "$arm" = tobe0 ] && linger=--shutdown-linger=0s
      args="[$TOBE_ARGS,\"--tenant-max-inflight=*=100000\",\"$linger\"]" ;;
    tober) base=config/gateway-ha; REPLICAS=3; linger=$OVERLAY_LINGER
      args="[$TOBE_ARGS,\"--tenant-max-inflight=$TENANT=100000\",\"$linger\"]" ;;
    *) echo "no arm $arm"; return 1 ;;
  esac
  k -n "$NS_H" delete deploy gwha-gateway --ignore-not-found --wait=true >>"$LOG" 2>&1 || return 1
  k -n "$NS_H" delete pdb gwha-gateway --ignore-not-found >>"$LOG" 2>&1 || true
  wait_until 120 bash -c "[ -z \"\$(kubectl --context '$CONTEXT' -n '$NS_H' get pods -l app.kubernetes.io/component=gateway -o name)\" ]" || return 1
  gateway_manifest gwha- "$NS_H" "$base" "$args" "$REPLICAS" '[]' >"$WORK/ha-$arm.yaml" || return 1
  workloads_only <"$WORK/ha-$arm.yaml" >"$OUT/gateway-$arm.yaml"
  k apply --server-side -f "$WORK/ha-$arm.yaml" >>"$LOG" 2>&1 || return 1
  kwait "$NS_H" rollout status deploy/gwha-gateway --timeout=300s || return 1
  if [ -n "$linger" ]; then
    local got
    got=$(pod_lingers)
    [ "$got" = "$linger" ] || { echo "arm $arm: the gateway Pods run '$got', not $linger"; return 1; }
  fi
  log "ha: arm $arm, $REPLICAS replica(s)${linger:+, $linger}"
}

# pod_lingers: the distinct --shutdown-linger arguments the live gateway Pods were started with, comma-joined, - if none.
pod_lingers() {
  k -n "$NS_H" get pods -l app.kubernetes.io/component=gateway -o json 2>>"$LOG" | jq -r '
    [.items[] | select(.metadata.deletionTimestamp == null) | .spec.containers[0] | (.args // [])[]
     | select(startswith("--shutdown-linger="))] | unique | join(",") | if . == "" then "-" else . end'
}

ha_event() {
  jq -nc --arg e "$2" --argjson b "$3" --argjson a "$4" --argjson ok "$5" --arg d "${6:-}" \
    '{event: $e, before_ms: $b, after_ms: $a, ok: $ok, detail: $d}' >>"$OUT/runs/$1.events.jsonl"
}
ha_load() {
  local name=$1 step=$2
  cx sh -c "nohup /tmp/loadgen -url '$GW_URL' -key key-load -model stub -rates $HA_RATE -step '$step' -timeout 30s \
    -out /tmp/runs/$name.jsonl >/tmp/runs/$name.log 2>&1 &" >>"$LOG" 2>&1
}
ha_wait() {
  local name=$1 limit=$2 waited=0 f
  until cx test -s "/tmp/runs/$name.meta.json" 2>/dev/null; do
    sleep 5
    waited=$((waited + 5))
    [ "$waited" -lt "$limit" ] || return 1
  done
  for f in "$name.jsonl" "$name.meta.json" "$name.log"; do
    run k -n "$NS_H" cp "gwha-client:/tmp/runs/$f" "$OUT/runs/$f" || return 1
  done
}
ha_podkill() {
  local arm=$1 rep=$2 name=podkill-$1-r$2 victim uid b a ok=false gone=false
  ha_load "$name" 60s || return 1
  sleep 20
  victim=$(k -n "$NS_H" get pods -l app.kubernetes.io/component=gateway --field-selector=status.phase=Running -o name | head -1)
  uid=$(k -n "$NS_H" get "$victim" -o jsonpath='{.metadata.uid}' 2>>"$LOG")
  b=$(pod_now)
  run k -n "$NS_H" delete "$victim" --grace-period=0 --force --wait=false && ok=true
  a=$(pod_now)
  [ -n "$uid" ] || ok=false
  for _ in $(seq 1 60); do
    [ "$(pod_state "$victim" "$uid")" = gone ] && { gone=true; break; }
    sleep 0.5
  done
  [ "$gone" = true ] || ok=false
  ha_event "$name" kill "$b" "$a" "$ok" "victim uid $uid gone=$gone"
  ha_wait "$name" 180 || return 1
  kwait "$NS_H" rollout status deploy/gwha-gateway --timeout=300s
}
ha_rolling() {
  local arm=$1 rep=$2 name=rolling-$1-r$2 b a
  ha_load "$name" 90s || return 1
  sleep 15
  b=$(pod_now)
  run k -n "$NS_H" rollout restart deploy/gwha-gateway || return 1
  a=$(pod_now)
  ha_event "$name" restart "$b" "$a" true
  b=$(pod_now)
  kwait "$NS_H" rollout status deploy/gwha-gateway --timeout=200s || return 1
  a=$(pod_now)
  ha_event "$name" rollout_complete "$b" "$a" true
  ha_wait "$name" 240
}

# --- phase linger -------------------------------------------------------------------------------------------------
# The control arm for the shutdown linger: LINGER_PAIRS pairs of rollouts, one on the to-be arm with the overlay's
# linger and one with --shutdown-linger=0s, in an order drawn per pair from LINGER_SEED and written down before the first
# unit runs.
# Each unit is a fresh arm and one rollout restart of the same image, so the arms differ in the linger alone, never in
# the direction of a version change.
# Two clients run through every rollout: long streams to the engine, which a drain that ends too early cuts, and a
# keep-alive probe of the gateway's /readyz on the same port, which meets the idle-connection race at a rate the engine
# could not serve.
# A unit fails when any request sent after the restart failed; judge_linger.py compares the arms' failed units with a
# one-sided Fisher exact test, as the registration fixes.
LINGER_PAIRS=${LINGER_PAIRS:-8}
LINGER_SEED=${LINGER_SEED:-}
LINGER_RATE=${LINGER_RATE:-4}
LINGER_TOKENS=${LINGER_TOKENS:-512}
PROBE_RATE=${PROBE_RATE:-50}
LINGER_STEP_S=150
LINGER_RESTART_AT_S=30

phase_linger() {
  local D=$OUT/linger
  ha_stack "$D" || return 1
  local SAVED_OUT=$OUT rc=0 pair arm unit
  OUT=$D
  [ -n "$LINGER_SEED" ] || LINGER_SEED=$(cksum <<<"$RUN_ID" | cut -d' ' -f1)
  python3 -I - "$LINGER_SEED" "$LINGER_PAIRS" >"$D/order.tsv" <<'PY' || { OUT=$SAVED_OUT; return 1; }
import random, sys
rng = random.Random(int(sys.argv[1]))
print("pair\tfirst\tsecond")
for p in range(1, int(sys.argv[2]) + 1):
    a = ["tobe", "tobe0"]
    rng.shuffle(a)
    print("%d\t%s\t%s" % (p, a[0], a[1]))
PY
  jq -n --argjson seed "$LINGER_SEED" --argjson pairs "$LINGER_PAIRS" --argjson rate "$LINGER_RATE" \
    --argjson tokens "$LINGER_TOKENS" --argjson probe "$PROBE_RATE" --arg linger "$OVERLAY_LINGER" \
    --argjson step "$LINGER_STEP_S" --argjson restart "$LINGER_RESTART_AT_S" \
    --arg engine "$([ "$TARGET" = eks ] && echo vllm || echo stub)" \
    '{engine: $engine, seed: $seed, pairs: $pairs, chat_rate: $rate, max_tokens: $tokens, ignore_eos: true,
      probe_rate: $probe, tobe_linger: $linger, step_s: $step, restart_at_s: $restart}' >"$D/settings.json"
  # The baseline is a unit with no rollout, so a long stream the engine itself cannot finish inside the deadline shows
  # here, and not as a failure charged to either arm.
  if ha_arm tobe && gated baseline tobe linger_unit baseline tobe norollout; then :; else rc=1; fi
  # The baseline is read before any pair is bought: a stream the engine cannot finish with no rollout makes every pair
  # unattributable, and the judge would call the phase inconclusive after the whole hour.
  local bad
  bad=$(cat "$D/runs/baseline.chat.jsonl" "$D/runs/baseline.probe.jsonl" 2>/dev/null |
    jq -s '[.[] | select(.outcome != "completed")] | length' 2>>"$LOG") || bad=""
  if [ "$rc" != 0 ] || [ "$bad" != 0 ]; then
    log "linger: the baseline failed ${bad:-unreadable} request(s) or did not run; no pair is run"
    OUT=$SAVED_OUT
    cx() { k -n "$NS_C" exec client -- "$@"; }
    python3 -I "$HERE/judge_linger.py" "$D" >"$D/verdict.txt" 2>&1
    return 1
  fi
  while IFS=$'\t' read -r pair first second; do
    [ "$pair" = pair ] && continue
    for arm in "$first" "$second"; do
      unit=p$pair-$arm
      if ! ha_arm "$arm"; then rc=1; break 2; fi
      gated "$unit" "$arm" linger_unit "$unit" "$arm" rollout || rc=1
      [ "$(budget_left)" -gt 300 ] || { log "linger: out of budget after $unit"; rc=1; break 2; }
    done
  done <"$D/order.tsv"
  OUT=$SAVED_OUT
  cx() { k -n "$NS_C" exec client -- "$@"; }
  python3 -I "$HERE/judge_linger.py" "$D" >"$D/verdict.txt" 2>&1
  local jrc=$?
  client_kept_up "$D" || return 1
  [ "$rc" = 0 ] || { echo "a unit or an arm failed to run; see run.log and $D/verdict.txt"; return 1; }
  # The judge's own exit is the phase's, so a FAIL or INCONCLUSIVE is never recorded as done.
  [ "$jrc" = 0 ] || { echo "judged $(head -c 200 "$D/verdict.txt")"; return 1; }
}

# kill_loadgens: ends any loadgen still running in the client Pod, so one a stopped phase or unit left behind cannot run
# into the next; the client image has no pkill, so /proc is read directly.
kill_loadgens() {
  cx sh -c 'for p in /proc/[0-9]*; do case "$(tr "\0" " " <"$p/cmdline" 2>/dev/null)" in /tmp/loadgen*) kill "${p#/proc/}" ;; esac; done' \
    >>"$LOG" 2>&1 || true
}

# linger_unit NAME ARM rollout|norollout: the chat and probe clients for LINGER_STEP_S, a rollout restart at
# LINGER_RESTART_AT_S unless norollout, and a wait until every Pod the rollout replaced is gone, so a client that ended
# first cannot hide a failure that came later.
linger_unit() {
  local name=$1 arm=$2 mode=$3 b a old pods_before
  local probe_url=http://gwha-gateway.$NS_H.svc:8080/readyz
  kill_loadgens
  pods_before=$(k -n "$NS_H" get pods -l app.kubernetes.io/component=gateway -o json 2>>"$LOG" | pod_summary)
  echo "$pods_before" >"$OUT/runs/$name.pods-before.json"
  cx sh -c "nohup /tmp/loadgen -url '$GW_URL' -key key-load -model stub -rates $LINGER_RATE -step ${LINGER_STEP_S}s \
    -max-tokens $LINGER_TOKENS -ignore-eos -timeout $((LINGER_STEP_S + 60))s -out /tmp/runs/$name.chat.jsonl \
    >/tmp/runs/$name.chat.log 2>&1 &" >>"$LOG" 2>&1 || return 1
  cx sh -c "nohup /tmp/loadgen -url '$probe_url' -key key-load -model stub -rates $PROBE_RATE -step ${LINGER_STEP_S}s \
    -probe -timeout 10s -max-idle-conns 64 -out /tmp/runs/$name.probe.jsonl >/tmp/runs/$name.probe.log 2>&1 &" \
    >>"$LOG" 2>&1 || return 1
  sleep "$LINGER_RESTART_AT_S"
  if [ "$mode" = rollout ]; then
    old=$(jq -r '.pods | keys[]' <<<"$pods_before")
    b=$(pod_now)
    run k -n "$NS_H" rollout restart deploy/gwha-gateway || return 1
    a=$(pod_now)
    ha_event "$name" restart "$b" "$a" true "$arm $(pod_lingers)"
    kwait "$NS_H" rollout status deploy/gwha-gateway --timeout=300s || return 1
    b=$(pod_now)
    local p
    for p in $old; do
      k -n "$NS_H" wait --for=delete "pod/$p" --timeout=120s >>"$LOG" 2>&1 || ha_event "$name" note "$b" "$b" false "pod $p not gone"
    done
    a=$(pod_now)
    ha_event "$name" old_pods_gone "$b" "$a" true
  fi
  ha_wait "$name.chat" $((LINGER_STEP_S + 120)) || return 1
  ha_wait "$name.probe" 60 || return 1
}

# --- phase redis --------------------------------------------------------------------------------------------------
# hack/gateway-ha's tests D and F against the real engine: Redis held down for REDIS_DOWN_S, then frozen for 8 s by
# DEBUG SLEEP, each under load from two tenants at once.
# $TENANT meets only the in-flight cap and $TENANT_RL only the rate limit, so a fail-open in either gate cannot hide
# behind the other's refusal.
# Scored by hack/gateway-ha/score.py's own rules under the study's names (rediskill, rediskillcap, redisfreeze,
# redisfreezecap), by judge_redis.py.
TENANT_RL=eksint-rl
REDIS_REPS=${REDIS_REPS:-3}
REDIS_DOWN_S=${REDIS_DOWN_S:-10}

phase_redis() {
  local D=$OUT/redis
  ha_stack "$D" || return 1
  local SAVED_OUT=$OUT rc=0 rep
  OUT=$D
  if [ ! -e "$WORK/redis-tenant" ]; then
    k -n "$NS_H" patch secret gateway-api-keys --type merge \
      -p "{\"stringData\":{\"key-rl\":\"$TENANT_RL\"}}" >>"$LOG" 2>&1 || { OUT=$SAVED_OUT; return 1; }
    # A request rate no test reaches, so the limiter consults Redis on every request and refuses none while it is up.
    k apply -f - >>"$LOG" 2>&1 <<EOF || { OUT=$SAVED_OUT; return 1; }
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: eksint-rl-$RUN_ID, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  tenant: $TENANT_RL
  targetNamespace: $NS_E
  gpuClass: $GPU_CLASS
  limits: {gpuCount: 1}
  rateLimit: {requestsPerMinute: 2000000000, burst: 1000000}
EOF
    : >"$WORK/redis-tenant"
  fi
  jq -n --argjson rate "$HA_RATE" --argjson down "$REDIS_DOWN_S" --argjson reps "$REDIS_REPS" \
    --arg engine "$([ "$TARGET" = eks ] && echo vllm || echo stub)" \
    '{engine: $engine, drill_rate: $rate, redis_down_s: $down, reps: $reps, arm: "tober"}' >"$D/settings.json"
  ha_arm tober || rc=1
  # Both faults are checked to be possible before any scored load, so a refused DEBUG cannot void every F repetition.
  if [ "$rc" = 0 ] && ! redis_cli DEBUG SLEEP 0 2>>"$LOG" | grep -q OK; then
    log "redis: DEBUG SLEEP is refused, so test F cannot run; no drill is run"
    rc=1
  fi
  if [ "$rc" = 0 ]; then
    for rep in $(seq 1 "$REDIS_REPS"); do
      redis_kill "$rep" || { rc=1; redis_up; }
      redis_freeze "$rep" || rc=1
      [ "$(budget_left)" -gt 300 ] || { log "redis: out of budget after repetition $rep"; rc=1; break; }
    done
  fi
  OUT=$SAVED_OUT
  cx() { k -n "$NS_C" exec client -- "$@"; }
  python3 -I "$HERE/judge_redis.py" "$D" >"$D/verdict.txt" 2>&1
  local jrc=$?
  client_kept_up "$D" || return 1
  [ "$rc" = 0 ] || { echo "a drill failed to run; see run.log and $D/verdict.txt"; return 1; }
  [ "$jrc" = 0 ] || { echo "judged $(head -c 200 "$D/verdict.txt")"; return 1; }
}

redis_cli() { k -n "$NS_H" exec --pod-running-timeout=1s deploy/gateway-redis -- redis-cli "$@"; }

# fresh_redis replaces the Redis Pod, starts the lease hold its empty data causes and waits it out, then checks both
# tenants are served, so a repetition never begins inside a hold or with one tenant already refused.
# The hold starts at the first reservation that finds the data gone, not at the restart, so one request starts it.
fresh_redis() {
  kill_loadgens
  run k -n "$NS_H" rollout restart deploy/gateway-redis || return 1
  kwait "$NS_H" rollout status deploy/gateway-redis --timeout=120s || return 1
  local key n f attempt code status hold_file hold_started=0 redis_pods_ready=0
  # Rollout status can return before the old Pod exits, so wait until exec can only select the new Redis.
  for n in $(seq 1 60); do
    if [ "$(k -n "$NS_H" get pods -l app=gwha-redis -o json 2>>"$LOG" | jq -r \
      '.items as $pods | ($pods | length) == 1 and all($pods[]; .metadata.deletionTimestamp == null)' 2>>"$LOG")" = true ]; then
      redis_pods_ready=1
      break
    fi
    [ "$n" = 60 ] || sleep 1
  done
  if [ "$redis_pods_ready" != 1 ]; then
    log "redis: the old Redis Pod was still present after 60 s"
    return 1
  fi
  # The check's rows are kept beside the drills', so a check that fails says what the gateway answered.
  f="fresh-$(date -u +%H%M%S)"
  # The gateways reach a replaced Redis only after their connections recover, so the hold is started by a request
  # Redis actually answered, seen as the gateway saying it is recovering.
  for attempt in $(seq 1 20); do
    cx /tmp/loadgen -url "$GW_URL" -key key-load -model stub -rates 1 -step 1s -timeout 10s \
      -out /tmp/runs/hold-start.jsonl >>"$LOG" 2>&1 || true
    hold_file="$OUT/runs/$f-hold-$attempt.jsonl"
    if run k -n "$NS_H" cp gwha-client:/tmp/runs/hold-start.jsonl "$hold_file"; then
      code=$(jq -r '.code // ""' "$hold_file" 2>/dev/null | head -n 1)
      status=$(jq -r '.status // ""' "$hold_file" 2>/dev/null | head -n 1)
    else
      # The client image has no jq, so the row is read with sed there.
      code=$(cx sed -n 's/.*"code":"\([^"]*\)".*/\1/p' /tmp/runs/hold-start.jsonl 2>>"$LOG" | head -n 1) || code=""
      status=$(cx sed -n 's/.*"status":\([0-9]*\).*/\1/p' /tmp/runs/hold-start.jsonl 2>>"$LOG" | head -n 1) || status=""
    fi
    # A stale pooled connection can report the old Redis hold, so trust recovery only when the new Redis has a hold key.
    if [ "$code" = inflight_recovering ] && redis_cli --scan --pattern '*hold' 2>>"$LOG" | grep -q .; then
      hold_started=1
      break
    fi
    [ "$attempt" = 20 ] || sleep 1
  done
  if [ "$hold_started" != 1 ]; then
    log "redis: the recovery hold did not start after $attempt attempts; last answer: ${status:-unknown} ${code:-no code}"
    return 1
  fi
  sleep 13
  for key in key-load key-rl; do
    cx /tmp/loadgen -url "$GW_URL" -key "$key" -model stub -rates 5 -step 2s -timeout 10s \
      -out "/tmp/runs/tenant-check.jsonl" >>"$LOG" 2>&1 || return 1
    if ! run k -n "$NS_H" cp gwha-client:/tmp/runs/tenant-check.jsonl "$OUT/runs/$f-$key.jsonl"; then
      log "redis: tenant-check rows for $key could not be copied"
      return 1
    fi
    n=$(grep -c '"outcome":"completed"' "$OUT/runs/$f-$key.jsonl" 2>/dev/null)
    if [ "$n" != 10 ]; then
      log "redis: tenant $key completed ${n:-0} of 10 after the hold; answers: $(jq -r '"\(.status) \(.outcome) \(.code // "")"' \
        "$OUT/runs/$f-$key.jsonl" 2>/dev/null | sort | uniq -c | tr -s ' \n' ' ')"
      return 1
    fi
  done
}

# redis_up: Redis back at one replica and answering, after a drill that may have stopped with it at zero.
redis_up() {
  run k -n "$NS_H" scale deploy/gateway-redis --replicas=1 || return 1
  kwait "$NS_H" rollout status deploy/gateway-redis --timeout=120s
}

# two_loads NAME_RL NAME_CAP STEP: the rate-limited and the capped tenant's load, started together.
two_loads() {
  cx sh -c "nohup /tmp/loadgen -url '$GW_URL' -key key-rl -model stub -rates $HA_RATE -step '$3' -timeout 30s \
    -out /tmp/runs/$1.jsonl >/tmp/runs/$1.log 2>&1 &" >>"$LOG" 2>&1 || return 1
  cx sh -c "nohup /tmp/loadgen -url '$GW_URL' -key key-load -model stub -rates $HA_RATE -step '$3' -timeout 30s \
    -out /tmp/runs/$2.jsonl >/tmp/runs/$2.log 2>&1 &" >>"$LOG" 2>&1
}

# redis_kill REP: test D. Scaling Redis to zero holds the outage for REDIS_DOWN_S, where a SHUTDOWN was answered again
# within a second by the restarted container; the stop is proven by the Pod's deletion, and every PING after gives up
# after a second, because kubectl exec otherwise waits up to a minute for a Pod to run.
redis_kill() {
  local name=rediskill-tobe-r$1 cap=rediskillcap-tobe-r$1 sb sa last b a failed=0 back=false n
  fresh_redis || return 1
  if ! health_gate "$name" tober; then
    cp "$OUT/runs/$name.gate.json" "$OUT/runs/$cap.gate.json"
    log "  $name, $cap: skipped, the arm failed its health gate"
    return 0
  fi
  cp "$OUT/runs/$name.gate.json" "$OUT/runs/$cap.gate.json"
  two_loads "$name" "$cap" 90s || return 1
  sleep 20
  sb=$(pod_now)
  run k -n "$NS_H" scale deploy/gateway-redis --replicas=0 || return 1
  kwait "$NS_H" wait --for=delete pod -l app=gwha-redis --timeout=60s || return 1
  sa=$(pod_now)
  sleep "$REDIS_DOWN_S"
  last=$(pod_now)
  run k -n "$NS_H" scale deploy/gateway-redis --replicas=1 || return 1
  for _ in $(seq 1 600); do
    b=$(pod_now)
    if redis_cli PING 2>>"$LOG" | grep -q PONG; then a=$(pod_now); back=true; break; fi
    failed=$((failed + 1))
    last=$b
    sleep 0.2
  done
  [ "$back" = true ] || return 1
  for n in "$name" "$cap"; do
    ha_event "$n" redis_stop "$sb" "$sa" true "Pod deleted, held down ${REDIS_DOWN_S}s, failed pings after scale-up $failed"
    ha_event "$n" redis_back "$last" "$a" true
  done
  ha_wait "$name" 240 || return 1
  ha_wait "$cap" 240
}

# redis_freeze REP: test F, Redis answering nothing for 8 s while its connections stay open.
redis_freeze() {
  local name=redisfreeze-tobe-r$1 cap=redisfreezecap-tobe-r$1 b a out="" ok=false
  fresh_redis || return 1
  if ! health_gate "$name" tober; then
    cp "$OUT/runs/$name.gate.json" "$OUT/runs/$cap.gate.json"
    log "  $name, $cap: skipped, the arm failed its health gate"
    return 0
  fi
  cp "$OUT/runs/$name.gate.json" "$OUT/runs/$cap.gate.json"
  two_loads "$name" "$cap" 60s || return 1
  sleep 20
  b=$(pod_now); out=$(redis_cli DEBUG SLEEP 8 2>>"$LOG") && grep -q OK <<<"$out" && ok=true; a=$(pod_now)
  ha_event "$name" freeze "$b" "$a" "$ok" "$out"
  ha_event "$cap" freeze "$b" "$a" "$ok" "$out"
  ha_wait "$name" 180 || return 1
  ha_wait "$cap" 180
}

# --- phase gitops -------------------------------------------------------------------------------------------------
# The drill on feat/ha-zero-downtime-rollback creates a kind cluster of its own; it runs here once it accepts
# TARGET=existing with KUBE_CONTEXT, CONFIRM_CONTEXT and IMAGE_PREFIX, the contract every other phase runner keeps.
GITOPS_DRILL=${GITOPS_DRILL:-hack/argo-revert-drill.sh}
phase_gitops() {
  local D=$OUT/gitops
  mkdir -p "$D"
  if [ ! -f "$GITOPS_DRILL" ] || ! grep -q 'TARGET=existing' "$GITOPS_DRILL"; then
    echo "SKIPPED: $GITOPS_DRILL is absent or has no TARGET=existing, so it would create its own kind cluster" >"$D/verdict.txt"
    return 0
  fi
  local prefix=${GATEWAY_IMAGE%/*}
  TARGET=existing KUBE_CONTEXT="$CONTEXT" CONFIRM_CONTEXT="$CONTEXT" IMAGE_PREFIX="$prefix" PROFILE=ha REPS=3 \
    REFRESH=annotate bash "$GITOPS_DRILL" "$D/drill" >"$D/console.log" 2>&1
  local rc=$?
  { echo "drill exit $rc"; cat "$D/drill/verdict.txt" 2>/dev/null; } >"$D/verdict.txt"
  return "$rc"
}

# --- phase canary -------------------------------------------------------------------------------------------------
phase_canary() {
  local D=$OUT/canary
  mkdir -p "$D"
  echo "SKIPPED: two InferenceDeployment revisions of one model render two engines at --gpu-memory-utilization=0.90, which one A10G cannot hold at once; run it with STUDY=release RELEASE_CARDS=2" >"$D/verdict.txt"
  return 0
}

# --- the phases in order --------------------------------------------------------------------------------------------
# shellcheck source=hack/eks-integration/budgets.sh
. "$HERE/budgets.sh" || exit 2
fn_of() {
  case "$1" in trace-bill) echo phase_trace_bill ;; ha) echo phase_ha ;; linger) echo phase_linger ;; redis) echo phase_redis ;; gitops) echo phase_gitops ;; canary) echo phase_canary ;; esac
}
log "integration $RUN_ID on $CONTEXT ($TARGET), phases: $PHASES; deadline $(date -u -d "@$DEADLINE" +%H:%M:%SZ)"
run_phases
cleanup
finish_run || exit 1
exit "$overall"
