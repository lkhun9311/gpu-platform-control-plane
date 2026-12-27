#!/usr/bin/env bash
# Checks the capacity-aware rollout of a rendered Triton engine on kind, with simulated GPUs and no cloud.
#
# The node is labelled as a g5.xlarge and given fake nvidia.com/gpu capacity, which each check sets anew.
# A stub answers under the pinned Triton digest, so the operator's own rendering starts and becomes Ready.
# The stub refuses to start unless model.json is where the rendering puts it, which envtest cannot show.
# The operator runs under its own ClusterRole, so the check also shows that no right is missing.
#
# The run records each check in summary.json:
#   spare     two GPUs: a surge rollout completes, and CapacityBlocked is never True
#   blocked   one GPU, taken: CapacityBlocked is True within BOUND_S of the release, and the old engine keeps serving
#   freed     a second GPU appears: the same rollout completes and the condition turns False
#   last      ReplaceOne with one replica: the API server refuses it and names the alternatives
#   replace   ReplaceOne with two replicas on two GPUs: no third engine is made, one or more is Ready in every sample, and the rollout completes
#   quota     a ResourceQuota of one GPU beside two free ones: the reason is QuotaExceeded
#   deadline  only with DEADLINE=1, eleven minutes: a blocked release is still not Degraded after the Deployment gave up
#
# Then the control API and the gateway join the cluster, and hack/triton-rollout/release-phase.sh makes a release and a rollback through them:
#   release_ready       the release's stream ends READY, and each of two replicas proves the released revision
#   release_mismatch    a replica that was given another revision keeps it at SERVED_MISMATCH and is named alone
#   release_unverified  a replica whose annotation was edited after it started keeps it UNVERIFIED, with that reason
#   rollback            the rollback is held out by a replica on the released revision, and is READY without it
# Those four are decided by hack/triton-rollout/judge.py from the recorded streams, and one whose evidence is missing is "no result".
#
# What it does not show: anything about Triton, a model, a real device or how long a real engine takes.
#
#   OUT=dir        where logs and objects go
#   KEEP=1         leaves the cluster up
#   CLUSTER=name   the kind cluster to create; it must not exist yet, and only a cluster this run created is deleted
#   KIND_CPUSET    CPUs to hold the kind node to
#   MIN_AVAIL_GIB  refuses to start with less memory available (default 10)
#   GRPC_PORT      the port on this host for the control API (default 39191)
#
# Exit 0 is every check passing, 1 a check that failed, 2 a setup failure, 3 no check that failed and one without a result.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$(dirname "$0")/lib/grpc-tls.sh" || exit 2
# shellcheck source=hack/lib/kube-token-issuer.sh
. "$(dirname "$0")/lib/kube-token-issuer.sh" || exit 2
# shellcheck source=hack/triton-rollout/release-phase.sh
. "$(dirname "$0")/triton-rollout/release-phase.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2

CLUSTER=${CLUSTER:-triton-rollout-$(date -u +%H%M%S)-$$}
KCTX=kind-$CLUSTER
NODE=$CLUSTER-control-plane
KIND_NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
STUB_BASE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
SYS=gpu-platform-control-plane-system
NS=serve
TAG=triton-rollout
BOUND_S=30
WAIT_S=${WAIT_S:-240}
OUT=${OUT:-${RUNNER_TEMP:-/tmp}/triton-rollout-kind-$(date -u +%Y%m%dT%H%M%SZ)}
LOG=$OUT/log.txt
mkdir -p "$OUT"
KUBECONFIG=$OUT/kubeconfig
export KUBECONFIG
OWN_CLUSTER=0
CHECKS=(spare blocked freed last replace quota)
[ "${DEADLINE:-0}" = 1 ] && CHECKS+=(deadline)
CHECKS+=(release_ready release_mismatch release_unverified rollback)
declare -A RESULT

log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" --request-timeout=30s "$@"; }
# shellcheck disable=SC2317,SC2329 # invoked by the EXIT trap
teardown() {
  release_phase_end
  if [ "$OWN_CLUSTER" = 1 ] && [ "${KEEP:-0}" != 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
}
die() {
  log "SETUP FAILED at: $*"
  if [ "$OWN_CLUSTER" = 1 ]; then
    { k get pods -A -o wide; k -n "$NS" get inferencedeployment,deploy -o yaml; k -n "$SYS" logs deploy/gpu-platform-control-plane-controller-manager --tail=80; } >"$OUT/failure.txt" 2>&1
  fi
  jq -n --arg step "$*" '{verdict: "setup-failed", step: $step}' >"$OUT/summary.json"
  exit 2
}
trap teardown EXIT
check() {
  RESULT[$1]=$2
  log "  $1 $2: $3"
}

export PATH="$PWD/bin:$PATH"
for tool in docker kind kubectl jq go python3 openssl ss; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
avail_kib=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
((avail_kib >= ${MIN_AVAIL_GIB:-10} * 1024 * 1024)) || die "MemAvailable is $((avail_kib / 1024)) MiB, under ${MIN_AVAIL_GIB:-10} GiB"
if ss -ltn | awk '{print $4}' | grep -qE "[:.]$API_PORT\$"; then die "port $API_PORT is in use; set GRPC_PORT"; fi
git rev-parse HEAD >"$OUT/commit.txt"
log "commit $(cat "$OUT/commit.txt"), dirty files: $(git status --porcelain | wc -l), cluster $CLUSTER"

log "== build"
run make docker-build IMG=controller:$TAG || die "operator image"
mkdir -p "$OUT/stub"
cat >"$OUT/stub/main.py" <<'PY'
"""A stand-in for Triton's OpenAI-compatible frontend: it takes the rendered command line and serves readiness."""
import argparse
import http.server
import json
import os
import pathlib
import signal

p = argparse.ArgumentParser()
p.add_argument("--model-repository", required=True)
p.add_argument("--tokenizer", required=True)
p.add_argument("--openai-port", type=int, required=True)
p.add_argument("--default-max-tokens", type=int, required=True)
a = p.parse_args()
# Triton takes every directory of the repository for a model, so a stray one is an error here.
models = sorted(d.name for d in pathlib.Path(a.model_repository).iterdir())
assert models == ["qwen"], models
model = json.loads((pathlib.Path(a.model_repository) / "qwen/1/model.json").read_text())
assert 'backend: "vllm"' in (pathlib.Path(a.model_repository) / "qwen/config.pbtxt").read_text()
print("serving", model["model"], model["revision"], flush=True)


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        # The model list has the fields of Triton's own frontend and no other: neither an address nor a revision.
        body = json.dumps({"object": "list", "data": [
            {"id": models[0], "created": 0, "object": "model", "owned_by": "Triton Inference Server"}]}).encode()
        self.send_response(200 if self.path in ("/health/ready", "/v1/models") else 404)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


# The first process of a container ignores a signal it does not handle, and would hold every rollout for the grace period.
signal.signal(signal.SIGTERM, lambda *_: os._exit(0))
http.server.ThreadingHTTPServer(("", a.openai_port), Handler).serve_forever()
PY
printf 'FROM %s\nCOPY main.py /opt/tritonserver/python/openai/openai_frontend/main.py\n' "$STUB_BASE" >"$OUT/stub/Dockerfile"
run docker build -t "tritonstub:$TAG" "$OUT/stub" || die "stub image"
release_images

log "== cluster"
run ko_create "$CLUSTER" "$KO_MARK" --image "$KIND_NODE_IMAGE" --kubeconfig "$KUBECONFIG" --wait 120s || die "kind create"
OWN_CLUSTER=1
# Other sessions share this machine, so the node is capped rather than left to grow.
run docker update --memory 6g --memory-swap 6g "$NODE" || die "cap the node's memory"
if [ -n "${KIND_CPUSET:-}" ]; then
  run docker update --cpuset-cpus "$KIND_CPUSET" "$NODE" || die "pin the node to CPUs $KIND_CPUSET"
fi
for img in controller tritonstub control-api gateway; do
  run kind load docker-image "$img:$TAG" --name "$CLUSTER" || die "load $img"
done
# The CRD pins the image by digest, so the stub answers under that name and nothing is pulled.
run docker exec "$NODE" ctr -n k8s.io images tag --force "docker.io/library/tritonstub:$TAG" "$TRITON_IMAGE" || die "name the stub after the pinned image"

log "== CRDs and operator"
for d in crd operator; do kubectl kustomize "config/$d" >"$OUT/$d.yaml" || die "render $d"; done
run k apply --server-side -f config/kueue-crds -f "$OUT/crd.yaml" || die "CRDs"
run k wait --for=condition=Established crd --all --timeout=60s || die "CRDs Established"
k create namespace "$SYS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "namespace $SYS"
run k apply --server-side -f "$OUT/operator.yaml" || die "operator"
OP=deploy/gpu-platform-control-plane-controller-manager
run k -n "$SYS" set image "$OP" "*=controller:$TAG" || die "operator image set"
run k -n "$SYS" rollout status "$OP" --timeout=180s || die "operator rollout"
run k label node "$NODE" node.kubernetes.io/instance-type=g5.xlarge platform.lkhun9311.github.io/gpu=true --overwrite || die "label the node"
run k create namespace "$NS" || die "namespace $NS"

# gpus N sets the node's simulated GPUs; the kubelet copies capacity to allocatable at its next status update.
gpus() {
  run k patch node "$NODE" --subresource=status --type=json \
    -p "[{\"op\":\"add\",\"path\":\"/status/capacity/nvidia.com~1gpu\",\"value\":\"$1\"},{\"op\":\"add\",\"path\":\"/status/allocatable/nvidia.com~1gpu\",\"value\":\"$1\"}]" || die "give the node $1 fake GPUs"
  wait_for "$1 allocatable GPUs" allocatable "$1" || die "$1 allocatable GPUs"
}
allocatable() { [ "$(k get node "$NODE" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>>"$LOG")" = "$1" ]; }
wait_for() {
  local what=$1 deadline=$((SECONDS + WAIT_S))
  shift
  while ((SECONDS < deadline)); do
    "$@" && return 0
    sleep 1
  done
  log "  timed out waiting for $what"
  return 1
}
# spec NAME REPLICAS POLICY prints one Triton deployment that surges, and engine creates it.
spec() {
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $1, namespace: $NS}
spec:
  model: {name: qwen, storageUri: "hf://Qwen/Qwen2.5-3B-Instruct"}
  image: $TRITON_IMAGE
  gpuCount: 1
  replicas: $2
  engine:
    rollout: Surge
    capacityPolicy: $3
    triton: {profile: 26.10-vllm-a10g, modelRevision: aa8e72537993ba99e69dfaafa59ed015b17504d1, defaultMaxTokens: 1024}
EOF
}
engine() { spec "$@" | k apply -f - >>"$LOG" 2>&1 || die "create $1"; }
# release NAME DIGIT changes the model revision, which is what a new model is to the rollout.
release() {
  run k -n "$NS" patch inferencedeployment "$1" --type=merge \
    -p "{\"spec\":{\"engine\":{\"triton\":{\"modelRevision\":\"$(printf "$2%.0s" $(seq 40))\"}}}}" || die "release $1"
}
status() { k -n "$NS" get inferencedeployment "$1" -o json 2>>"$LOG"; }
# ready NAME: the controller has seen the current generation and every replica runs it.
ready() { [ "$(status "$1" | jq -r '.status.phase == "Ready" and .status.observedGeneration == .metadata.generation')" = true ]; }
capacity() { status "$1" | jq -r '.status.conditions // [] | map(select(.type == "CapacityBlocked"))[0] | "\(.status // "absent") \(.reason // "") \(.message // "")"'; }
is_blocked() { [[ "$(capacity "$1")" == "True "* ]]; }
blocked_for() { [[ "$(capacity "$1")" == "True $2 "* ]]; }
# serving_pods NAME prints the UIDs of the Ready Pods.
serving_pods() {
  k -n "$NS" get pods -l "app.kubernetes.io/instance=$1" -o json 2>>"$LOG" |
    jq -r '.items[] | select(.metadata.deletionTimestamp == null) | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.uid' | sort
}
gone() { [ -z "$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$1" -o name 2>>"$LOG")" ]; }
remove() {
  { status "$1"; k -n "$NS" get deploy "$1" -o json; k -n "$NS" get pods -o wide; } >"$OUT/$1-objects.txt" 2>&1
  run k -n "$NS" delete inferencedeployment "$1" --wait=true --timeout=120s || die "delete $1"
  wait_for "$1's Pods to go" gone "$1" || die "$1's Pods to go"
}

log "== spare"
gpus 2
engine spare 1 Wait
wait_for "spare to serve" ready spare || die "the first engine to serve"
release spare 1
seen=no
end=$((SECONDS + WAIT_S))
while ((SECONDS < end)) && ! ready spare; do
  is_blocked spare && seen="$(capacity spare)"
  sleep 1
done
if ready spare && [ "$seen" = no ]; then check spare pass "completed, never blocked"; else check spare fail "phase $(status spare | jq -r .status.phase), blocked: $seen"; fi

log "== blocked"
wait_for "the replaced engine to go" sh -c "[ \"\$(kubectl --context $KCTX -n $NS get pods -o name | wc -l)\" = 1 ]" || die "one engine left"
gpus 1
before=$(serving_pods spare)
release spare 2
t0=$SECONDS
wait_for "the condition" is_blocked spare
took=$((SECONDS - t0))
# The scheduler's own words replace the count once the surge Pod exists.
wait_for "the scheduler's word" sh -c "kubectl --context $KCTX -n $NS get inferencedeployment spare -o json | jq -e '.status.conditions[] | select(.type == \"CapacityBlocked\" and (.message | contains(\"the scheduler finds no place\")))' >/dev/null"
word=$?
if ((took <= BOUND_S)) && [ "$word" = 0 ] && blocked_for spare NoSpareGPU && [ -n "$before" ] && [ "$(serving_pods spare)" = "$before" ]; then
  check blocked pass "after ${took}s: $(capacity spare)"
else
  check blocked fail "after ${took}s: $(capacity spare); serving '$before' then '$(serving_pods spare)'"
fi

if [ "${DEADLINE:-0}" = 1 ]; then
  log "== deadline"
  WAIT_S=720 wait_for "the Deployment to give up" sh -c "kubectl --context $KCTX -n $NS get deploy spare -o json | jq -e '.status.conditions[] | select(.reason == \"ProgressDeadlineExceeded\")' >/dev/null" || die "the Deployment to give up"
  sleep 15
  phase=$(status spare | jq -r .status.phase)
  if [ "$phase" = Progressing ]; then check deadline pass "phase $phase"; else check deadline fail "phase $phase"; fi
fi

log "== freed"
gpus 2
if wait_for "the rollout to go on" ready spare && [[ "$(capacity spare)" == "False "* ]]; then
  check freed pass "$(capacity spare)"
else
  check freed fail "phase $(status spare | jq -r .status.phase), $(capacity spare)"
fi
remove spare

log "== last"
if refusal=$(spec last 1 ReplaceOne | k apply -f - 2>&1); then
  check last fail "one replica was accepted: $refusal"
elif [[ "$refusal" == *"ReplaceOne requires two or more replicas"*"rollout Recreate"* ]]; then
  check last pass "refused: $refusal"
else
  check last fail "refused for another reason: $refusal"
fi

log "== replace"
gpus 2
engine replace 2 ReplaceOne
wait_for "replace to serve" ready replace || die "two engines to serve"
release replace 1
least=2
most=0
samples=0
end=$((SECONDS + 2 * WAIT_S))
while ((SECONDS < end)) && ! ready replace; do
  # A failed read is not a sample; it would count as no engine at all.
  read -r n all <<<"$(k -n "$NS" get deploy replace -o json 2>>"$LOG" | jq -r '"\(.status.readyReplicas // 0) \(.status.replicas // 0)"')"
  if [ -n "$n" ]; then
    samples=$((samples + 1))
    ((n < least)) && least=$n
    ((all > most)) && most=$all
  fi
  sleep 1
done
if ready replace && ((samples > 0)) && ((least == 1)) && ((most == 2)); then
  check replace pass "completed; at least $least Ready and at most $most engines in $samples samples"
else
  check replace fail "phase $(status replace | jq -r .status.phase), least $least Ready and most $most engines in $samples samples, $(capacity replace)"
fi
remove replace

log "== quota"
run k -n "$NS" create quota gpu --hard=requests.nvidia.com/gpu=1 || die "quota"
wait_for "the quota to be counted" sh -c "[ \"\$(kubectl --context $KCTX -n $NS get resourcequota gpu -o json | jq -r '.status.used[\"requests.nvidia.com/gpu\"]')\" = 0 ]" || die "the quota to be counted"
engine quota 1 Wait
wait_for "quota to serve" ready quota || die "the engine under quota to serve"
release quota 1
if wait_for "the quota's refusal" blocked_for quota QuotaExceeded; then check quota pass "$(capacity quota)"; else check quota fail "$(capacity quota)"; fi
remove quota
k -n "$NS" get events --sort-by=.lastTimestamp >"$OUT/capacity-events.txt" 2>&1

release_phase

k -n "$NS" get events --sort-by=.lastTimestamp >"$OUT/events.txt" 2>&1
k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
grep -c 'is forbidden: User' "$OUT/operator.log" >"$OUT/forbidden-count.txt"
summary='{}'
for c in "${CHECKS[@]}"; do
  summary=$(jq --arg c "$c" --arg r "${RESULT[$c]:-missing}" '.[$c] = $r' <<<"$summary")
done
# A check that never ran is "missing", which is no result either.
jq '. + {verdict: ([.[]] | if any(. == "fail") then "fail" elif all(. == "pass") then "pass" else "no result" end)}' <<<"$summary" >"$OUT/summary.json"
log "summary: $(jq -c . "$OUT/summary.json")"
verdict=$(jq -r .verdict "$OUT/summary.json")
[ "$verdict" != "no result" ] || exit 3
[ "$verdict" = pass ] || exit 1
