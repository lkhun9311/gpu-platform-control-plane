#!/usr/bin/env bash
#
# The usage-to-invoice chain under faults: streamed requests through the gateway with its usage ledger on, the control
# API pulling that ledger into Postgres, and billing's rating Job reading the control API over gRPC as a USAGE_READER
# account and writing one invoice per cell.
#
#   bash hack/billing-e2e-kind.sh                       every cell on a fresh kind cluster, deleted at the end
#   CELLS="baseline engine-cut" bash hack/billing-e2e-kind.sh       a subset, in the order given
#   TARGET=eks KCTX=<context> EKSINT_RUN=<run id> bash hack/billing-e2e-kind.sh
#                                                       the same cells on the stack hack/eks-integration/run.sh left with
#                                                       KEEP=1, against the real vLLM it serves
#
# Each cell is one window and one invoice, and each injects one fault while its load runs:
#   baseline       none, N requests
#   dup-id         pairs of requests that share one X-Request-Id, with prompts of different lengths
#   redelivery     the control API's cursor is put back to where the cell began, so it reads every record a second time
#   api-restart    the control API Pod is killed while its cursor is inside the cell's rows
#   ingest-lag     the control API cannot reach the gateway's ledger; billing runs, then runs again once it can
#   mixed-late     finished, cut and refused requests in one window whose records reach the control API only after
#                  billing has run once; billing then runs again
#   batch-kill     billing's runner is killed after a committed chunk, and relaunched with the same parameters
#   engine-cut     the engine Pod of long streams is deleted once every stream is in flight
#   client-cancel  the client kills its long streams once every stream is in flight
#                  (both, and gw-killed, inject nothing and score HARNESS_ERROR unless every stream is in flight and
#                  received tokens in the second before)
#   gw-replaced    rows the control API has not read are in the gateway's file when the gateway Pod and its volume go
#   gw-killed      the gateway process is SIGKILLed in place with long streams in flight, from a hostPID Pod on its node
#   after-gap      none: a window after every fault, which must finalize, so a guard that blocks forever fails
# hack/billing-e2e-kind/score_cells.py scores every cell against the expectations registered in its docstring, and the
# baseline-shaped cells also through hack/billing-e2e-kind/score.py, which joins every client request to its gateway
# row, control API row and invoice line and recomputes the money from the client's own tokens.
#
# The client is a Pod inside the cluster, because through a port-forward a client's closed connection does not reach
# the server, and it counts its own requests and the usage each stream carried.
# A harness-only Service reads the gateway's ledger, so the control API's own path to it can be cut without blinding
# the harness.
#
# On kind the stub engine stands in for vLLM: qwen-billing answers 32 tokens, and qwen-long ends a stream at
# end-of-sequence after 60 tokens 10 ms apart, as vLLM did on an A10G, unless min_tokens holds it open to 2000.
# On EKS both are the engine the integration run deployed.
# A long stream asks for LONG_MAX_TOKENS as both max_tokens and min_tokens, so it lasts long enough to be cut.
# TARGET=eks creates nothing outside a client namespace and a read Service of its own, and deletes only those; the
# faults act on workloads it adopts from the named run (the gateway, control API and engine Pods, the control API's
# usage Service, which it restores), and it refuses a stack whose binaries lack the loss rows and gaps it scores.
#
# TARGET=existing KCTX=<context> CONFIRM_CONTEXT=<context> IMAGES_ENV=<file> AFTER_SETUP=<script> makes the kind stack on a
# cluster someone else made, from images that are already in a registry, and hands it to AFTER_SETUP.
# It is how a study of that stack repeats on EKS (hack/lib/studies-session.sh), and it runs none of the cells above.
# It installs Kueue, the CRDs, the operator and the gateway, so the cluster must hold none of them, and its caller deletes
# what it made.
# IMAGES_ENV is the file hack/eks-integration/images.sh writes, with a CONTROLLER_IMAGE line added.
#
# STOP_ON_NO_RESULT=1 judges each cell as it ends, by score_cells.py and compare_class.py together, and runs no further cell
# after one that is no result, with exit 3, so a paid session stops buying there.
# ENGINE_STUB=1 with TARGET=eks says that the attached stack's engine is the CPU stub, as in the kind rehearsal of the EKS
# path (hack/billing-e2e-kind/rehearse-eks-path.sh); it changes what the record calls the engine and nothing that runs.
#
# Expected cost on this host, estimated from the parts: about 35 to 45 minutes wall time (builds about 10 on a cold
# cache, each cell 1 to 4, batch-kill longest for its stale-after wait), about 4.5 GiB of memory at peak.
# It refuses to start under MIN_AVAIL_GIB (default 8) of MemAvailable, and while another kind cluster exists unless
# ALLOW_OTHER_KIND=1, because two clusters at once on this host have run it out of memory before.
# The cluster is its own (billing-e2e, no host ports), created fresh and deleted by the exit trap unless KEEP=1.
# A cluster of that name that already exists is refused, never deleted: it is someone else's.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$(dirname "$0")/lib/grpc-tls.sh" || exit 2
# shellcheck source=hack/lib/kube-token-issuer.sh
. "$(dirname "$0")/lib/kube-token-issuer.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

TARGET=${TARGET:-kind}
CLUSTER=billing-e2e
KEEP=${KEEP:-0}
N=${N:-200}
C=${C:-8}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-8}
ALLOW_OTHER_KIND=${ALLOW_OTHER_KIND:-0}
ACCEPT_NOT_CAUGHT_UP=${ACCEPT_NOT_CAUGHT_UP:-}
CAUGHT_UP_WAIT=${CAUGHT_UP_WAIT:-120}
STOP_ON_NO_RESULT=${STOP_ON_NO_RESULT:-0}
ENGINE_STUB=${ENGINE_STUB:-0}
ALL_CELLS="baseline dup-id redelivery api-restart ingest-lag mixed-late batch-kill engine-cut client-cancel gw-replaced gw-killed after-gap"
# The CPUs this rehearsal's builds and cluster may use; the host is shared with other work.
CPUSET=${CPUSET:-16-31}
TAG=billing-e2e
# A rehearsal price and rate, chosen so a few hundred requests come to whole cents; neither is a list or market figure.
PRICE_VERSION=1
PRICE_IN=3.000000
PRICE_OUT=15.000000
KRW_PER_USD=1400.000000
SETTLE_AFTER=10s
ADMIN=root
CNS=control-api
BNS=billing
billing_migrations() {
  local migration version
  for migration in services/billing/src/main/resources/db/migration/V*__*.sql; do
    [ -e "$migration" ] || continue
    version=${migration##*/V}
    printf '%s\n' "${version%%__*}"
  done
}
if [ "$TARGET" = eks ]; then
  # The names hack/eks-integration/run.sh gives its trace-bill stack.
  KCTX=${KCTX:-}
  EKSINT_RUN=${EKSINT_RUN:-}
  NS=${GW_NS:-eksint-gateway}
  GW_DEPLOY=${GW_DEPLOY:-eksint-gateway}
  ENGINE_NS=${ENGINE_NS:-eksint-engine}
  ENGINE_DEPLOY=${ENGINE_DEPLOY:-eksint-vllm}
  LONG_DEPLOY=$ENGINE_DEPLOY
  TENANT=${TENANT:-eksint}
  MODEL=${MODEL:-Qwen/Qwen2.5-3B-Instruct}
  LONG_MODEL=$MODEL
  LONG_MAX_TOKENS=${LONG_MAX_TOKENS:-1500}
  ENGINE_DESC="vLLM, the integration run's engine deployment $ENGINE_NS/$ENGINE_DEPLOY"
  [ "$ENGINE_STUB" != 1 ] || ENGINE_DESC="the CPU stub behind the integration run's engine deployment $ENGINE_NS/$ENGINE_DEPLOY, no GPU"
  CELLS=${CELLS:-$ALL_CELLS}
  ENGINE_ROLLOUT=${ENGINE_ROLLOUT:-1200}
else
  if [ "$TARGET" = existing ]; then KCTX=${KCTX:-}; else KCTX=kind-$CLUSTER; fi
  NS=gpu-platform-control-plane-system
  GW_DEPLOY=gateway
  ENGINE_NS=load-ns
  ENGINE_DEPLOY=qwen-billing
  LONG_DEPLOY=qwen-long
  TENANT=load
  MODEL=qwen2.5-3b-instruct
  LONG_MODEL=qwen-long-stub
  LONG_MAX_TOKENS=2000
  STUB_URI="stub://profile?tokens=32&ttft-ms=5&itl-ms=2&usage=request"
  LONG_URI="stub://profile?tokens=2000&ttft-ms=5&itl-ms=10&eos-after=60&usage=request"
  ENGINE_DESC="CPU stub ($STUB_URI; long streams $LONG_URI), no GPU"
  CELLS=${CELLS:-$ALL_CELLS}
  ENGINE_ROLLOUT=180
fi
die_early() { echo "ABORT: $*" >&2; exit 2; }

# Every refusal below runs before anything is built, created or written.
case $TARGET in kind | eks | existing) ;; *) die_early "TARGET must be kind, eks or existing, got '$TARGET'" ;; esac
[[ $N =~ ^[0-9]+$ ]] && [ "$N" -ge 1 ] && [ "$N" -le 5000 ] || die_early "N must be a whole number from 1 to 5000, got '$N'"
[[ $C =~ ^[0-9]+$ ]] && [ "$C" -ge 1 ] && [ "$C" -le "$N" ] || die_early "C must be a whole number from 1 to N, got '$C'"
[[ $MIN_AVAIL_GIB =~ ^[0-9]+$ ]] || die_early "MIN_AVAIL_GIB must be a whole number of GiB, got '$MIN_AVAIL_GIB'"
[[ $CAUGHT_UP_WAIT =~ ^[0-9]+$ ]] || die_early "CAUGHT_UP_WAIT must be a whole number of seconds, got '$CAUGHT_UP_WAIT'"
[[ $LONG_MAX_TOKENS =~ ^[0-9]+$ ]] || die_early "LONG_MAX_TOKENS must be a whole number, got '$LONG_MAX_TOKENS'"
[ -n "$CELLS" ] || die_early "CELLS is empty"
for cell in $CELLS; do
  grep -qw -- "$cell" <<<"$ALL_CELLS" || die_early "CELLS names '$cell'; known: $ALL_CELLS"
done
for v in STOP_ON_NO_RESULT ENGINE_STUB; do
  case ${!v} in 0 | 1) ;; *) die_early "$v must be 0 or 1, got '${!v}'" ;; esac
done
for tool in kubectl jq python3 git base64 openssl; do
  command -v "$tool" >/dev/null || die_early "missing $tool"
done
# The scripts the run's Pods run are read here, so a run without them stops before its cluster and images exist.
LOAD_SH=$(cat hack/billing-e2e-kind/load.sh 2>/dev/null) && [ -n "$LOAD_SH" ] ||
  die_early "cannot read hack/billing-e2e-kind/load.sh, the client's load"
INFLIGHT_SH=$(cat hack/billing-e2e-kind/streams-in-flight.sh 2>/dev/null) && [ -n "$INFLIGHT_SH" ] ||
  die_early "cannot read hack/billing-e2e-kind/streams-in-flight.sh, the cut cells' precheck"
GROWING_SH=$(cat hack/billing-e2e-kind/streams-growing.sh 2>/dev/null) && [ -n "$GROWING_SH" ] ||
  die_early "cannot read hack/billing-e2e-kind/streams-growing.sh, the check that tokens are arriving"
KILL_SH=$(cat hack/billing-e2e-kind/kill-process.sh 2>/dev/null) && [ -n "$KILL_SH" ] ||
  die_early "cannot read hack/billing-e2e-kind/kill-process.sh, the gateway's kill"
# The record names a commit, so what was built, or on EKS what scored and drove the cells, must be that commit.
dirty=$(git status --porcelain -- cmd internal api config services Dockerfile Dockerfile.gateway \
  Dockerfile.benchharness hack/billing-e2e-kind.sh hack/billing-e2e-kind hack/lib) || die_early "could not read the tree's state"
[ -z "$dirty" ] || die_early "uncommitted changes under the built or rehearsed paths; the rehearsed code must be a commit:
$dirty"
listed=""
mem_kb=""
if [ "$TARGET" = eks ]; then
  # The context is never guessed: the default one on this host is a dead cluster, and another session's may be live.
  [ -n "$KCTX" ] || die_early "TARGET=eks needs KCTX, the integration cluster's kube context, named explicitly"
  [[ $EKSINT_RUN =~ ^[a-z0-9-]+$ ]] || die_early "TARGET=eks needs EKSINT_RUN, the integration run id the stack is labelled with"
elif [ "$TARGET" = existing ]; then
  [ -n "$KCTX" ] && [ "${CONFIRM_CONTEXT:-}" = "$KCTX" ] || die_early "TARGET=existing needs KCTX and CONFIRM_CONTEXT, both naming the cluster it installs on"
  [ -n "${AFTER_SETUP:-}" ] || die_early "TARGET=existing makes the stack for the script AFTER_SETUP names, and none is named"
  # shellcheck source=/dev/null
  . "${IMAGES_ENV:?TARGET=existing needs IMAGES_ENV}" || die_early "cannot read $IMAGES_ENV"
  [ "${IMAGES_COMMIT:-}" = "$(git rev-parse HEAD)" ] || die_early "the images are of commit '${IMAGES_COMMIT:-}' and not of HEAD"
  for v in CONTROLLER_IMAGE GATEWAY_IMAGE STUB_IMAGE CONTROL_API_IMAGE BILLING_IMAGE; do
    [ -n "${!v:-}" ] || die_early "$IMAGES_ENV names no $v"
  done
else
  for tool in docker kind; do
    command -v "$tool" >/dev/null || die_early "missing $tool"
  done
  mem_kb=$(awk '/^MemAvailable:/{print $2}' /proc/meminfo)
  [[ $mem_kb =~ ^[0-9]+$ ]] || die_early "could not read MemAvailable from /proc/meminfo"
  [ "$mem_kb" -ge $((10#$MIN_AVAIL_GIB * 1024 * 1024)) ] ||
    die_early "MemAvailable is $((mem_kb / 1024 / 1024)) GiB, below MIN_AVAIL_GIB=$MIN_AVAIL_GIB"
  # The list is read whole before grep, because under pipefail grep -q's early exit can SIGPIPE kind and turn a match
  # into a failed pipeline, which would read an existing cluster as absent.
  listed=$(kind get clusters 2>&1) || die_early "could not list the kind clusters: ${listed:0:200}"
  listed=$(grep -v '^No kind clusters found\.$' <<<"$listed")
  if grep -qxF -- "$CLUSTER" <<<"$listed"; then
    die_early "a kind cluster named $CLUSTER already exists; delete it yourself if it is yours"
  fi
  if [ -n "$listed" ] && [ "$ALLOW_OTHER_KIND" != 1 ]; then
    die_early "other kind clusters exist ($(tr '\n' ' ' <<<"$listed")); one at a time on this host, or set ALLOW_OTHER_KIND=1"
  fi
fi

TS=$(date -u +%Y%m%dT%H%M%SZ)
PULL_POLICY=Never
if [ "$TARGET" != existing ]; then
  CONTROLLER_IMAGE=controller:$TAG GATEWAY_IMAGE=gateway:$TAG STUB_IMAGE=benchharness:$TAG
  CONTROL_API_IMAGE=control-api:$TAG BILLING_IMAGE=billing:$TAG
else
  PULL_POLICY=IfNotPresent
fi
if [ "$TARGET" = eks ]; then
  OUT=${OUT:-results/billing-faults-eks/$TS}
else
  OUT=${OUT:-results/billing-e2e-kind/$TS}
fi
mkdir -p "$OUT" || exit 1
LOG=$OUT/log.txt
WORK=$(mktemp -d)
chmod 700 "$WORK"
CREATED=""
# What this run made on a cluster it did not create, deleted at exit, and the adopted Service it must put back.
OWN_NS=""
OWN_SVC=""
USAGE_SVC_SAVED=""
USAGE_SVC_CUT=""
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
# save_usage_service keeps the control API's Service to the gateway ledger, so a cell that cuts it can put back the
# same object, and the exit trap can too.
save_usage_service() {
  k -n "$NS" get service gateway-usage -o json | jq 'del(.metadata.resourceVersion, .metadata.uid,
    .metadata.creationTimestamp, .metadata.managedFields, .spec.clusterIP, .spec.clusterIPs, .status)' \
    >"$WORK/usage-service.json" && USAGE_SVC_SAVED=1
}
# cut_usage_service takes away the control API's path to the gateway's ledger and confirms it is gone.
# A connection the control API pooled before the cut can outlive the Service through conntrack, so the control API is
# restarted, which ends its connections with its process.
# The cut is then confirmed by a probe request whose row the control API does not copy within several pull intervals.
# It runs before a cell's window opens, so the probe's row is outside the window.
cut_usage_service() {
  local before after
  [ -n "$USAGE_SVC_SAVED" ] || return 1
  USAGE_SVC_CUT=1
  k -n "$NS" delete service gateway-usage --wait=true >>"$LOG" 2>&1 || return 1
  k -n "$CNS" rollout restart deploy/control-api >>"$LOG" 2>&1 || return 1
  k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || return 1
  before=$(cpsql "SELECT last_seq FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || return 1
  chat || { log "the probe request through the gateway failed"; return 1; }
  sleep 20
  after=$(cpsql "SELECT last_seq FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || return 1
  if [ "$before" != "$after" ]; then
    log "the control API still copied rows after the cut: cursor $before -> $after"
    return 1
  fi
  log "gateway-usage cut: the control API's cursor stayed at $after across a probe request and 20 s"
}
restore_usage_service() {
  k apply -f "$WORK/usage-service.json" >>"$LOG" 2>&1 && USAGE_SVC_CUT=""
}
ELOG_PID=""
cleanup() {
  [ -z "$ELOG_PID" ] || kill "$ELOG_PID" 2>/dev/null
  if [ -n "$USAGE_SVC_CUT" ]; then
    cp "$WORK/usage-service.json" "$OUT/usage-service.json" 2>/dev/null
    restore_usage_service || log "could not put back $NS/gateway-usage; it is in $OUT/usage-service.json"
  fi
  if [ "$TARGET" = eks ]; then
    [ -z "$OWN_SVC" ] || k -n "$NS" delete service "$OWN_SVC" --ignore-not-found >>"$LOG" 2>&1 || log "could not delete $NS/$OWN_SVC"
    [ -z "$OWN_NS" ] || k delete namespace "$OWN_NS" --wait=false >>"$LOG" 2>&1 || log "could not delete namespace $OWN_NS"
  fi
  rm -rf "$WORK"
  if [ -n "$CREATED" ]; then
    if [ "$KEEP" = 1 ]; then
      log "KEEP=1: cluster $CLUSTER is left running; delete it with kind delete cluster --name $CLUSTER"
    else
      log "deleting kind cluster $CLUSTER"
      ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "kind delete failed; delete $CLUSTER by hand"
    fi
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
die() {
  log "FAILED at: $*"
  if [ -n "$CREATED" ] || [ "$TARGET" != kind ]; then
    { k -n "$NS" logs "deploy/$GW_DEPLOY" --tail=100; k -n "$CNS" logs deploy/control-api --tail=300
      k -n "$BNS" logs -l app=billing-rate --tail=300; k get pods -A -o wide; } >"$OUT/failure-cluster.txt" 2>&1
  fi
  exit 1
}

RUN_ID=$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')
RID_PREFIX=billing-e2e-$RUN_ID
API=http://control-api.$CNS.svc:8080
GW=http://$GW_DEPLOY.$NS.svc:8080/v1/chat/completions
# The harness reads the gateway's ledger through a Service of its own, so cutting gateway-usage, the control API's
# path, leaves the harness able to see what the control API cannot.
# Named by the run, and created rather than applied, so the harness never adopts and later deletes a Service of the
# same name that someone else made.
READ_SVC=ledger-read-$RUN_ID
LEDGER=http://$READ_SVC.$NS.svc:8081
SERVING_NS=$ENGINE_NS
NAME=$ENGINE_DEPLOY

step "0. provenance"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "target=$TARGET run_id=$RUN_ID n=$N c=$C cells=$CELLS"
  echo "engine=$ENGINE_DESC"
  echo "other_kind_clusters=$(tr '\n' ' ' <<<"$listed")"
  echo "mem_available_kib=$mem_kb"
  if [ "$TARGET" = eks ]; then echo "eksint_run=$EKSINT_RUN"; fi
} >"$OUT/provenance.txt"
cat "$OUT/provenance.txt" >>"$LOG"

if [ "$TARGET" != eks ]; then
# Passwords and the issued key are made here and passed only to the cluster; none is written to the record.
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
USAGE_TOKEN=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
USAGE=http://gateway-usage.$NS.svc:8081
CLIENT_NS=billing-e2e-client
if [ "$TARGET" = kind ]; then
step "1. jars and images (tag $TAG)"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "control API bootJar"
(cd services/billing && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "billing bootJar"
# The builds are confined to CPUSET because the host is shared; BuildKit cannot confine a build, the legacy builder can.
. hack/lib/build-stages.sh || die "read hack/lib/build-stages.sh"
drop_old_build_stages >>"$LOG" 2>&1
build() { DOCKER_BUILDKIT=0 run docker build --cpuset-cpus "$CPUSET" --build-arg TARGETARCH=amd64 "$@"; }
build -t controller:$TAG -f Dockerfile . || die "operator image"
build -t gateway:$TAG -f Dockerfile.gateway . || die "gateway image"
build -t benchharness:$TAG -f Dockerfile.benchharness . || die "benchharness image"
build -t control-api:$TAG services/control-api || die "control API image"
build -t billing:$TAG services/billing || die "billing image"

step "2. the kind cluster $CLUSTER"
run ko_create "$CLUSTER" "$KO_MARK" || die "kind create"
CREATED=1
# Everything the cluster runs shares the node container's CPUs, so confining it confines the whole rehearsal.
run docker update --cpuset-cpus "$CPUSET" "$CLUSTER-control-plane" || die "confine the kind node"
for i in controller gateway benchharness control-api billing; do
  run kind load docker-image "$i:$TAG" --name "$CLUSTER" || die "kind load $i"
done
for i in controller gateway benchharness control-api billing; do
  id=$(docker image inspect -f '{{.Id}}' "$i:$TAG") && [ -n "$id" ] || die "read the image ID of $i:$TAG"
  printf '%s:%s\t%s\n' "$i" "$TAG" "$id" >>"$OUT/built-images.tsv"
done
fi

step "3. Kueue, the CRDs and the operator"
for m in kueue-controller crd operator gateway; do
  kubectl kustomize "config/$m" >"$WORK/$m.yaml" 2>>"$LOG" || die "kustomize config/$m"
done
for i in $(seq 30); do
  k apply --server-side -f "$WORK/kueue-controller.yaml" >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "kueue apply"
  sleep 10
done
k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue rollout"
for i in $(seq 30); do
  k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "resourceflavor"
  sleep 10
done
# This commit's definitions must win, because the operator built from it and every object below are written for them.
# A cluster that someone else made can still hold another branch's definitions under another field manager: a paid
# session's Argo CD left its own behind on 2026-12-29, and without the force this apply ended there with a conflict.
# Only the definitions are forced, so any other object that already has an owner still stops the run.
k apply --server-side --force-conflicts -f "$WORK/crd.yaml" >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" >>"$LOG" 2>&1 || die "namespace $NS"
k apply --server-side -f "$WORK/operator.yaml" >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
[ -n "$DEP" ] || die "no operator Deployment"
k -n "$NS" set image "$DEP" manager="$CONTROLLER_IMAGE" >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout"

step "4. the gateway with its usage ledger, and a key Secret that starts empty"
k apply --server-side -f "$WORK/gateway.yaml" >>"$LOG" 2>&1 || die "gateway"
k -n "$NS" create secret generic gateway-api-keys >>"$LOG" 2>&1 || die "api keys"
k -n "$NS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || die "prices"
k -n "$NS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
k -n "$NS" set image deploy/gateway gateway="$GATEWAY_IMAGE" >>"$LOG" 2>&1 || die "gateway image"
k -n "$NS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/args","value":["--admission-mode=off","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]},
  {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"usage","emptyDir":{}},{"name":"prices","configMap":{"name":"usage-prices"}},{"name":"usage-token","secret":{"secretName":"usage-token"}}]},
  {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"usage","mountPath":"/var/lib/usage"},{"name":"prices","mountPath":"/etc/usage","readOnly":true},{"name":"usage-token","mountPath":"/etc/usage-token","readOnly":true}]}
]' >>"$LOG" 2>&1 || die "gateway patch"
k -n "$NS" rollout status deploy/gateway --timeout=180s >>"$LOG" 2>&1 || die "gateway rollout"
# The metrics port is kept off the gateway's Service on purpose; this rehearsal-only Service is how the control API
# and the client reach /usage/records, behind the usage token.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "gateway usage service"
apiVersion: v1
kind: Service
metadata: {name: gateway-usage, namespace: $NS}
spec:
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
EOF
save_usage_service || die "save the gateway-usage Service"

step "5. the tenant's policy and the stub engine"
k create namespace "$SERVING_NS" >>"$LOG" 2>&1 || die "namespace $SERVING_NS"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "policy and stub"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $TENANT-quota}
spec:
  tenant: $TENANT
  targetNamespace: $SERVING_NS
  gpuClass: l40s
  limits: {gpuCount: 4}
  trainingQuota: true
  rateLimit: {requestsPerMinute: 600000, burst: 10000}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $NAME, namespace: $SERVING_NS}
spec:
  model:
    name: $MODEL
    storageUri: "$STUB_URI"
  image: $STUB_IMAGE
  gpuCount: 0
  replicas: 1
  port: 8090
  admission:
    mode: "Off"
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $LONG_DEPLOY, namespace: $SERVING_NS}
spec:
  model:
    name: $LONG_MODEL
    storageUri: "$LONG_URI"
  image: $STUB_IMAGE
  gpuCount: 0
  replicas: 1
  port: 8090
  admission:
    mode: "Off"
EOF
for d in "$NAME" "$LONG_DEPLOY"; do
  for _ in $(seq 1 40); do k -n "$SERVING_NS" get deploy "$d" >/dev/null 2>&1 && break; sleep 3; done
  k -n "$SERVING_NS" rollout status "deploy/$d" --timeout=180s >>"$LOG" 2>&1 || die "stub $d rollout"
done

step "6. the control API and its Postgres, with an admin account and billing's token binding"
k create namespace "$CNS" >>"$LOG" 2>&1 || die "namespace $CNS"
k -n "$CNS" create secret generic control-api-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token copy"
# The control API's gRPC port serves TLS only, and its Pod waits for this Secret.
{ grpc_tls_ca "$WORK" && grpc_tls_cert "$WORK" "control-api.$CNS.svc"; } >>"$LOG" 2>&1 || die "gRPC certificate"
k -n "$CNS" create secret tls control-api-grpc-tls --cert="$WORK/tls.crt" --key="$WORK/tls.key" >>"$LOG" 2>&1 || die "gRPC TLS secret"
# Billing calls with its ServiceAccount's own token, which this cluster's apiserver signs, so the control API gets the
# apiserver's public keys and the one binding that token needs.
ISSUER=$(kube_token_issuer "$WORK" k 2>>"$LOG") || die "read the cluster's token issuer"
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
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" --from-file=jwks.json="$WORK/jwks.json" >>"$LOG" 2>&1 || die "config"
sed -e "s/GATEWAY_NS/$NS/g" -e "s#control-api:TAG#$CONTROL_API_IMAGE#" -e "s/imagePullPolicy: Never/imagePullPolicy: $PULL_POLICY/" services/control-api/deploy/kind.yaml | k apply -f - >>"$LOG" 2>&1 || die "control API manifests"
k -n "$CNS" rollout status deploy/postgres --timeout=180s >>"$LOG" 2>&1 || die "postgres rollout"
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API rollout"
cpsql() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -v ON_ERROR_STOP=1 -tAc "$1"; }

step "7. billing's namespace, Postgres and CronJob, from the shipped manifest"
k create namespace "$BNS" >>"$LOG" 2>&1 || die "namespace $BNS"
k -n "$BNS" create secret generic billing-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || die "billing db secret"
# Billing verifies the control API with this CA; its key stays in the private directory.
k -n "$BNS" create configmap control-api-ca --from-file=ca.crt="$WORK/ca.crt" >>"$LOG" 2>&1 || die "control API CA"
sed -e "s#billing:TAG#$BILLING_IMAGE#" -e "s/imagePullPolicy: Never/imagePullPolicy: $PULL_POLICY/" services/control-api/deploy/billing-kind.yaml | k apply -f - >>"$LOG" 2>&1 || die "billing manifests"
k -n "$BNS" rollout status deploy/billing-postgres --timeout=180s >>"$LOG" 2>&1 || die "billing postgres rollout"
bpsql() { k -n "$BNS" exec deploy/billing-postgres -- psql -U billing -d billing -v ON_ERROR_STOP=1 -tAc "$1"; }
# job_from_cronjob NAME JQ: a Job built from the CronJob's own template, so the run uses the shipped Pod spec.
# backoffLimit 0 makes the first attempt's exit the Job's result, so a retry cannot turn one failure into a pass.
job_from_cronjob() {
  k -n "$BNS" create job "$1" --from=cronjob/billing-rate --dry-run=client -o json |
    jq ".spec.backoffLimit = 0 | $2" | k apply -f - >>"$LOG" 2>&1
}
# wait_job NAME SECONDS: prints succeeded/failed once either is set, or the last reading at the timeout.
wait_job() {
  local end=$(( $(date +%s) + $2 )) s=""
  while [ "$(date +%s)" -lt "$end" ]; do
    s=$(k -n "$BNS" get job "$1" -o jsonpath='{.status.succeeded}/{.status.failed}' 2>>"$LOG") || s=""
    case $s in 1/* | */[1-9]*) break ;; esac
    sleep 3
  done
  echo "$s"
}
# Flyway creates billing's schema when the application starts, so it is started once with rating off; the price and
# rate rows can then be seeded into the tables Flyway made, rather than into a schema written by hand.
job_from_cronjob billing-migrate '(.spec.template.spec.containers[0].env |= map(if .name == "BILLING_RUN_ENABLED" then .value = "false" else . end))' ||
  die "billing migrate Job"
mapfile -t expected_migrations < <(billing_migrations)
migration_versions=$(printf "'%s'," "${expected_migrations[@]}")
migration_versions=${migration_versions%,}
migration_count=${#expected_migrations[@]}
migrated=""
for _ in $(seq 1 60); do
  migrated=$(bpsql "SELECT count(*) FROM flyway_schema_history WHERE success AND version IN ($migration_versions)" 2>>"$LOG") || migrated=""
  [ "$migrated" = "$migration_count" ] && break
  sleep 5
done
[ "$migrated" = "$migration_count" ] || die "billing's Flyway migrations did not all succeed: expected versions ${expected_migrations[*]}"
log "billing schema migrated; the migrate Job ended as $(wait_job billing-migrate 30) (succeeded/failed)"
k -n "$BNS" delete job billing-migrate --wait=true >>"$LOG" 2>&1 || die "delete the migrate Job"
RATE_DATE=$(date -u -d yesterday +%Y-%m-%d)
bpsql "BEGIN;
INSERT INTO token_price_versions (version, description) VALUES ($PRICE_VERSION, 'kind rehearsal price, not a list price');
INSERT INTO token_prices (version, model, input_usd_per_mtok, output_usd_per_mtok) VALUES ($PRICE_VERSION, '$MODEL', $PRICE_IN, $PRICE_OUT);
INSERT INTO token_prices (version, model, input_usd_per_mtok, output_usd_per_mtok) VALUES ($PRICE_VERSION, '$LONG_MODEL', $PRICE_IN, $PRICE_OUT);
INSERT INTO fx_rates (base, quote, rate_date, version, krw_per_usd, source, source_date)
  VALUES ('USD', 'KRW', DATE '$RATE_DATE', 1, $KRW_PER_USD, 'kind rehearsal fixed rate, not a market rate', DATE '$RATE_DATE');
COMMIT;" >>"$LOG" 2>&1 || die "seed the price and the rate"

else
step "1-7. attach to the integration run $EKSINT_RUN on $KCTX"
# The stack must be the named run's, and its binaries must carry what the cells score: the gateway's loss rows and
# creation time, and the control API's gaps; an older stack would score the old behaviour as the new.
# Only the control API's gaps migration is read; it stands for the gateway too, because the integration run builds every
# image from one commit, and the two changes landed together.
for ns in "$NS" "$ENGINE_NS" "$CNS" "$BNS"; do
  got=$(k get namespace "$ns" -o jsonpath='{.metadata.labels.eksint\.lkhun9311\.github\.io/run}' 2>>"$LOG") ||
    die "namespace $ns is not on $KCTX"
  [ "$got" = "$EKSINT_RUN" ] || die "namespace $ns belongs to run '$got', not $EKSINT_RUN"
done
k -n "$NS" get service gateway-usage >/dev/null 2>&1 || die "$NS has no gateway-usage Service; was the run kept with KEEP=1?"
save_usage_service || die "save $NS/gateway-usage"
# The admin account is read from the control API's own config Secret, and the usage token from the gateway's.
acct=$(k -n "$CNS" get secret control-api-config -o jsonpath='{.data.application\.yaml}' | base64 -d |
  python3 -I -c 'import sys, yaml
u = [x for x in yaml.safe_load(sys.stdin)["control-api"]["users"] if x["role"] == "ADMIN"][0]
print(u["name"] + "\t" + u["password"].removeprefix("{noop}"))') || die "read the control API's admin account"
ADMIN=$(cut -f1 <<<"$acct")
ADMIN_PW=$(cut -f2 <<<"$acct")
USAGE_TOKEN=$(k -n "$NS" get secret usage-token -o jsonpath='{.data.token}' | base64 -d) || die "read the usage token"
[ -n "$ADMIN_PW" ] && [ -n "$USAGE_TOKEN" ] || die "the stack's Secrets gave an empty password or token"
# The migration is found by its description, not its version: another branch's control API has its own version 3
# (usage trace id), which a check by number would accept as this one, and a merge may renumber either of them.
gaps=$(k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -tAc \
  "SELECT count(*) FROM flyway_schema_history WHERE success AND description = 'ingest gaps'" 2>>"$LOG") || gaps=""
[ "$gaps" = 1 ] ||
  die "the control API's database has no successful ingest gaps migration, so its image predates the fix and its gaps cannot be scored"
CLIENT_NS=billing-faults-$RUN_ID
k create namespace "$CLIENT_NS" >>"$LOG" 2>&1 || die "namespace $CLIENT_NS"
OWN_NS=$CLIENT_NS
# The run's label lets the integration session's teardown find it too, if this script is killed before its own trap.
k label namespace "$CLIENT_NS" "eksint.lkhun9311.github.io/run=$EKSINT_RUN" >>"$LOG" 2>&1 || die "label $CLIENT_NS"
bpsql() { k -n "$BNS" exec deploy/billing-postgres -- psql -U billing -d billing -v ON_ERROR_STOP=1 -tAc "$1"; }
for m in "$MODEL" "$LONG_MODEL"; do
  [ "$(bpsql "SELECT count(*) FROM token_prices WHERE version = $PRICE_VERSION AND model = '$m'" 2>>"$LOG")" = 1 ] ||
    die "billing has no price for $m at version $PRICE_VERSION"
done
RATE_DATE=$(date -u -d yesterday +%Y-%m-%d)
fi
GW_SEL=$(k -n "$NS" get deploy "$GW_DEPLOY" -o json |
  jq -r '.spec.selector.matchLabels | to_entries | map("\(.key)=\(.value)") | join(",")') && [ -n "$GW_SEL" ] ||
  die "read the gateway's selector"
k create -f - >>"$LOG" 2>&1 <<EOF || die "the harness's ledger Service (create refuses a name that exists)"
apiVersion: v1
kind: Service
metadata: {name: $READ_SVC, namespace: $NS, labels: {eksint.lkhun9311.github.io/run: "${EKSINT_RUN:-kind}"}}
spec:
  selector: $(jq -cn --arg s "$GW_SEL" '$s | split(",") | map(split("=") | {(.[0]): .[1]}) | add')
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
EOF
OWN_SVC=$READ_SVC
ADMIN_B64=$(printf '%s:%s' "$ADMIN" "$ADMIN_PW" | base64 -w0)
cpsql() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -v ON_ERROR_STOP=1 -tAc "$1"; }
bpsql() { k -n "$BNS" exec deploy/billing-postgres -- psql -U billing -d billing -v ON_ERROR_STOP=1 -tAc "$1"; }

step "8. the client Pod, the tenant and its key, issued through the control API"
[ "$TARGET" = eks ] || k create namespace "$CLIENT_NS" >>"$LOG" 2>&1 || die "namespace $CLIENT_NS"
# A bare Pod is refused until the fresh namespace's default ServiceAccount exists.
for _ in $(seq 60); do k -n "$CLIENT_NS" get serviceaccount default >/dev/null 2>&1 && break; sleep 1; done
# The client is a Pod in the cluster, because through a port-forward a client's closed connection does not reach the
# server, and the admin calls go through it too, so no host port is needed.
k -n "$CLIENT_NS" run client --image=busybox:1.37.0 --restart=Never -- sleep 86400 >>"$LOG" 2>&1 || die "client Pod"
k -n "$CLIENT_NS" wait --for=condition=Ready pod/client --timeout=300s >>"$LOG" 2>&1 || die "client Pod not Ready"
cx() { k -n "$CLIENT_NS" exec client -- "$@"; }
# api METHOD PATH [BODY]: the control API as the admin; busybox wget exits non-zero on any status of 400 or more.
api() {
  if [ "$1" = POST ]; then
    cx wget -q -O - -T 30 --header "Authorization: Basic $ADMIN_B64" --header 'Content-Type: application/json' \
      --post-data "${3:-}" "$API$2"
  else
    cx wget -q -O - -T 30 --header "Authorization: Basic $ADMIN_B64" "$API$2"
  fi
}
for _ in $(seq 1 60); do cx wget -q -O /dev/null -T 5 "$API/actuator/health/readiness" 2>>"$LOG" && break; sleep 2; done
# On EKS the integration run made the tenant already.
[ "$TARGET" = eks ] || api POST /api/v1/tenants "{\"id\":\"$TENANT\",\"displayName\":\"Billing e2e\"}" >>"$LOG" || die "tenant $TENANT"
LOAD_KEY=$(api POST "/api/v1/tenants/$TENANT/keys" '{"scopes":["inference"]}' | jq -r .secret) || die "issue the key"
[ -n "$LOAD_KEY" ] && [ "$LOAD_KEY" != null ] || die "the control API returned no key"

step "9. smoke until the gateway serves the key, then open the window"
chat() {
  cx wget -q -O /dev/null -T 10 --header "Authorization: Bearer $LOAD_KEY" --header 'Content-Type: application/json' \
    --post-data "{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" "$GW" 2>>"$LOG"
}
smoke=0
ok=""
for _ in $(seq 1 40); do smoke=$((smoke + 1)); chat && { ok=1; break; }; sleep 3; done
[ -n "$ok" ] || die "the gateway did not serve the issued key after $smoke tries"
log "smoke: served on try $smoke"

# job_from_cronjob NAME JQ: a Job built from the CronJob's own template, so the run uses the shipped Pod spec.
# backoffLimit 0 makes the first attempt's exit the Job's result, so a retry cannot turn one failure into a pass.
job_from_cronjob() {
  k -n "$BNS" create job "$1" --from=cronjob/billing-rate --dry-run=client -o json |
    jq ".spec.backoffLimit = 0 | $2" | k apply -f - >>"$LOG" 2>&1
}
# wait_job NAME SECONDS: prints succeeded/failed once either is set, or the last reading at the timeout.
wait_job() {
  local end=$(( $(date +%s) + $2 )) s=""
  while [ "$(date +%s)" -lt "$end" ]; do
    s=$(k -n "$BNS" get job "$1" -o jsonpath='{.status.succeeded}/{.status.failed}' 2>>"$LOG") || s=""
    case $s in 1/* | */[1-9]*) break ;; esac
    sleep 3
  done
  echo "$s"
}
# selector DEPLOY NS: the Deployment's matchLabels as a label selector, so the harness acts on its Pods and no others.
selector() {
  k -n "$2" get deploy "$1" -o json | jq -r '.spec.selector.matchLabels | to_entries | map("\(.key)=\(.value)") | join(",")'
}

# The load runs inside the client Pod.
# Worker w sends attempts w, w+C, w+2C, ... one after another, so at most C are in flight.
# Each attempt keeps its own files, named by its index, whatever X-Request-Id it carries: with dup set, attempts 2j and
# 2j+1 share the id <prefix>-j and differ in prompt length, so the two can be told apart by their token counts.
# -S puts the status line on stderr for a success and a refusal alike, and the exit code is kept apart, so a
# connection that never got a status is not read as one.
# LOAD_SH is hack/billing-e2e-kind/load.sh, read with the refusals above.

# --- one cell ------------------------------------------------------------------------------------------------------
# cell_open NAME N C MODEL MAXTOK DUP: a fresh window that opens two whole seconds from now, so nothing of the cell
# before ended inside it.
cell_open() {
  CELL=$1 CN=$2 CC=$3 CMODEL=$4 CMAXTOK=$5 CDUP=$6
  CD=$OUT/cells/$CELL
  CPREFIX=$RID_PREFIX-$CELL
  mkdir -p "$CD" || die "make $CD"
  echo '{}' >"$CD/fault.json"
  step "cell $CELL: $CN requests of $CMODEL at concurrency $CC"
  FROM_S=$(( $(date +%s) + 2 ))
  while [ "$(date +%s)" -le "$FROM_S" ]; do sleep 1; done
  FROM=$(date -u -d "@$FROM_S" +%Y-%m-%dT%H:%M:%SZ)
  CAUGHT=false
}
# fact KEY JSON: records one observation of the fault in fault.json.
fact() { jq --arg k "$1" --argjson v "$2" '.[$k] = $v' "$CD/fault.json" >"$CD/fault.tmp" && mv "$CD/fault.tmp" "$CD/fault.json"; }
# load [N C MODEL MAXTOK FIRST]: the cell's own load, or N further attempts of another shape from index FIRST.
load() {
  timeout 900 kubectl --context "$KCTX" -n "$CLIENT_NS" exec client -- sh -c "$LOAD_SH" load "/work/$CELL" "${1:-$CN}" \
    "${2:-$CC}" "$CPREFIX" "$LOAD_KEY" "${3:-$CMODEL}" "$GW" "${4:-$CMAXTOK}" "$CDUP" "${5:-0}" >>"$LOG" 2>&1 ||
    log "the load command exited non-zero; what the client wrote is still scored"
}
# engine_log_start: follows the engine's log into the cell, because the log goes with a Pod the cell deletes.
# It is the engine's own account of what it generated, which expect_class.py reads beside the client's files.
engine_log_start() {
  # kubectl itself and not k, whose subshell would be what ELOG_PID names, and killing that leaves kubectl running.
  kubectl --context "$KCTX" -n "$ENGINE_NS" logs -f "deploy/$LONG_DEPLOY" --since=1s >"$CD/engine.log" 2>>"$LOG" &
  ELOG_PID=$!
}
engine_log_stop() {
  [ -n "$ELOG_PID" ] || return 0
  kill "$ELOG_PID" 2>/dev/null
  wait "$ELOG_PID" 2>/dev/null
  ELOG_PID=""
}
# streams_with_content: how many of the cell's attempts have received at least one content chunk so far.
streams_with_content() {
  cx sh -c "n=0; for f in /work/$CELL/*.body; do grep -q '\"content\":\"[^\"]' \"\$f\" 2>/dev/null && n=\$((n+1)); done; echo \$n" 2>>"$LOG"
}
# wait_content SECONDS: waits until every attempt has content; prints how many had it at the end.
wait_content() {
  local end=$(( $(date +%s) + $1 )) got=0
  while [ "$(date +%s)" -lt "$end" ]; do
    got=$(streams_with_content) || got=0
    [ "${got:-0}" -ge "$CN" ] && break
    sleep 0.5
  done
  echo "${got:-0}"
}
# streams_in_flight: how many of the cell's attempts a fault can still cut, as streams-in-flight.sh counts them.
streams_in_flight() { cx sh -c "$INFLIGHT_SH" in-flight "/work/$CELL" 2>>"$LOG"; }
# streams_growing: how many of the cell's attempts received content within one second, as streams-growing.sh counts them.
streams_growing() { cx sh -c "$GROWING_SH" growing "/work/$CELL" 1 2>>"$LOG"; }
# fault_due: whether the cell's fault may be injected: every one of its CN streams is in flight and received tokens in the
# second before.
# Otherwise the fault would land on finished or silent streams and the cell would read NOT_EXERCISED, which says the chain
# could not be tested when it is the harness that missed; the scorer reports it as a harness error instead.
fault_due() {
  local grew live
  grew=$(streams_growing) || grew=0
  # Read last, so the least time passes between the count of live streams and the fault.
  live=$(streams_in_flight) || live=0
  fact streams_growing_at_fault "${grew:-0}"
  fact streams_in_flight_at_fault "${live:-0}"
  LIVE=${live:-0}
  if [ "${live:-0}" -lt "$CN" ] || [ "${grew:-0}" -lt "$CN" ]; then
    fact harness_error "\"only ${live:-0} of $CN streams were in flight and ${grew:-0} receiving tokens when the fault was due, so it was not injected\""
    log "$CELL: HARNESS ERROR, ${live:-0} of $CN streams in flight, ${grew:-0} receiving tokens; no fault injected"
    return 1
  fi
}
# streams_done: how many of the cell's attempts have received [DONE].
streams_done() {
  cx sh -c "n=0; for f in /work/$CELL/*.body; do grep -q '^data: \[DONE\]' \"\$f\" 2>/dev/null && n=\$((n+1)); done; echo \$n" 2>>"$LOG"
}
# wait_in_flight SECONDS: waits until every attempt is in flight; prints how many were at the end.
# Waiting on content alone also counts streams that have finished, which is how both cut cells missed on EKS.
wait_in_flight() {
  local end=$(( $(date +%s) + $1 )) got=0
  while [ "$(date +%s)" -lt "$end" ]; do
    got=$(streams_in_flight) || got=0
    [ "${got:-0}" -ge "$CN" ] && break
    sleep 0.5
  done
  echo "${got:-0}"
}
ledger_page() {
  cx wget -q -O - -T 10 --header "Authorization: Bearer $USAGE_TOKEN" "$LEDGER/usage/records?after=$1&limit=5000" 2>>"$LOG"
}
# dump_ledger FILE: every row the gateway's current file holds, one per line.
dump_ledger() {
  local after=0 last
  : >"$1"
  while :; do
    ledger_page "$after" >"$WORK/page.json" || return 1
    jq -c '.records[]' "$WORK/page.json" >>"$1" || return 1
    last=$(jq -r '.records[-1].seq // empty' "$WORK/page.json") || return 1
    [ -n "$last" ] || break
    after=$last
  done
  jq -c '{ledgerId, createdAt, losses, maxSeq}' "$WORK/page.json" >"${1%.jsonl}-file.json"
}
cell_close() {
  engine_log_stop
  local prev="" cur settled="" end=$(( $(date +%s) + 120 ))
  cx tar cf - -C "/work/$CELL" . 2>>"$LOG" | { mkdir -p "$CD/client-raw/out" && tar xf - -C "$CD/client-raw/out"; } ||
    die "copy the client's files of $CELL"
  while [ "$(date +%s)" -lt "$end" ]; do
    cur=$(ledger_page 0 | jq -r .maxSeq) || cur=""
    if [ -n "$cur" ] && [ "$cur" = "$prev" ]; then settled=$cur; break; fi
    prev=$cur
    sleep 5
  done
  [ -n "$settled" ] || die "the gateway's ledger did not stop moving within 120s in $CELL"
  TO_S=$(( $(date +%s) + 2 ))
  while [ "$(date +%s)" -le "$TO_S" ]; do sleep 1; done
  TO=$(date -u -d "@$TO_S" +%Y-%m-%dT%H:%M:%SZ)
  log "$CELL: gateway ledger settled at seq $settled; window [$FROM, $TO)"
  dump_ledger "$CD/gateway-records.jsonl" || die "read the gateway's ledger in $CELL"
}
# wait_caught SECONDS: whether the control API's mark passed the window's end within that time.
wait_caught() {
  local end=$(( $(date +%s) + $1 )) mark
  CAUGHT=false
  while [ "$(date +%s)" -lt "$end" ]; do
    mark=$(cpsql "SELECT caught_up_at >= TIMESTAMPTZ '$TO' FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || mark=""
    [ "$mark" = t ] && { CAUGHT=true; break; }
    sleep 2
  done
  log "$CELL: control API caught up through $TO: $CAUGHT"
}
# rate JOB JQ: launches billing's Job for the window with JQ applied, waits for it, and records its state and log.
rate() {
  local job=$1 extra=${2:-.} st
  while [ "$(date +%s)" -le $(( TO_S + 11 )) ]; do sleep 1; done
  job_from_cronjob "$job" "(.spec.template.spec.containers[0].args = [\"--from=$FROM\", \"--to=$TO\", \"--tenant=$TENANT\"])
    | (.spec.template.spec.containers[0].env += [{\"name\": \"BILLING_SETTLE_AFTER\", \"value\": \"$SETTLE_AFTER\"}]) | $extra" ||
    die "billing Job $job"
  [ "${3:-}" = nowait ] && return 0
  st=$(wait_job "$job" 600)
  log "$CELL: rating Job $job: $st (succeeded/failed)"
  job_record "$job" "$st"
}
job_record() {
  k -n "$BNS" logs "job/$1" >"$CD/$1.log" 2>&1 || log "could not read $1's log"
  jq -n --arg s "$2" '($s | split("/")) as $p | {succeeded: (($p[0] // "") | if . == "" then 0 else tonumber end),
    failed: (($p[1] // "") | if . == "" then 0 else tonumber end)}' >"$CD/job.json" || die "record the Job state"
  cp "$CD/job.json" "$CD/$1.json"
}
# archive DIR: the invoice, its lines and reconciliations, both ledgers, the gaps and the batch tables, as they stand.
archive() {
  local d=${1:-$CD} W="tenant_id = '$TENANT' AND window_from = TIMESTAMPTZ '$FROM' AND window_to = TIMESTAMPTZ '$TO'"
  mkdir -p "$d"
  # No invoice is written as null, so that an empty file can only mean that the answer was lost.
  bpsql "SELECT coalesce((SELECT row_to_json(i) FROM invoices i WHERE $W), 'null')" >"$d/invoice.json" 2>>"$LOG" || die "read the invoice"
  bpsql "SELECT coalesce(json_agg(l ORDER BY entry_id), '[]') FROM invoice_lines l WHERE $W" >"$d/invoice-lines.json" 2>>"$LOG" || die "read the lines"
  bpsql "SELECT coalesce(json_agg(r ORDER BY id), '[]') FROM invoice_reconciliations r WHERE $W" >"$d/reconciliations.json" 2>>"$LOG" || die "read the reconciliations"
  bpsql "SELECT coalesce(json_agg(p), '[]') FROM token_prices p" >"$d/prices.json" 2>>"$LOG" || die "read the prices"
  bpsql "SELECT row_to_json(f) FROM fx_rates f WHERE version = 1 AND rate_date = DATE '$RATE_DATE'" >"$d/fx.json" 2>>"$LOG" || die "read the rate"
  bpsql "SELECT coalesce(json_agg(x ORDER BY job_execution_id, step_execution_id), '[]') FROM (
    SELECT e.job_execution_id, e.status AS job_status, e.create_time, s.step_execution_id, s.step_name, s.status,
      s.commit_count, s.read_count, s.write_count, s.rollback_count, s.exit_code
    FROM batch_job_execution e JOIN batch_step_execution s USING (job_execution_id)
    WHERE e.job_execution_id IN (SELECT job_execution_id FROM batch_job_execution_params
                                 WHERE parameter_name = 'windowFrom' AND parameter_value = '$FROM')) x" \
    >"$d/batch.json" 2>>"$LOG" || log "could not read the batch tables"
  cpsql "SELECT coalesce(json_agg(u ORDER BY ended_at), '[]') FROM (SELECT entry_id, request_id, tenant_id, model, outcome,
    cut_short, accuracy, input_tokens, output_tokens, ended_at FROM usage_ledger WHERE tenant_id = '$TENANT') u" >"$d/control-api-ledger.json" 2>>"$LOG" ||
    die "read the control API's ledger"
  cpsql "SELECT row_to_json(c) FROM ingest_cursors c WHERE source = 'gateway'" >"$d/ingest-cursor.json" 2>>"$LOG" || die "read the cursor"
  cpsql "SELECT coalesce(json_agg(g ORDER BY from_at), '[]') FROM ingest_gaps g WHERE source = 'gateway'" >"$d/ingest-gaps.json" 2>>"$LOG" ||
    die "read the gaps"
  jq -n --arg commit "$(git rev-parse HEAD)" --arg tenant "$TENANT" --arg model "$CMODEL" --argjson n "$CN" --argjson c "$CC" \
    --arg from "$FROM" --arg to "$TO" --arg prefix "$CPREFIX" --argjson pv "$PRICE_VERSION" --arg stub "$ENGINE_DESC" \
    --arg settle "$SETTLE_AFTER" --argjson caught "$CAUGHT" --arg accept "$ACCEPT_NOT_CAUGHT_UP" --argjson smoke "$smoke" \
    --arg cell "$CELL" --arg target "$TARGET" --argjson dup "$CDUP" --argjson maxtok "$CMAXTOK" --argjson stub_engine "$ENGINE_STUB" '
    {commit: $commit, clean: true, tenant: $tenant, model: $model, n: $n, c: $c, window_from: $from, window_to: $to,
     request_id_prefix: $prefix, price_version: $pv, stub_uri: $stub, settle_after: $settle, smoke_tries: $smoke,
     caught_up_at_launch: $caught, accept_not_caught_up: ($accept | split(",") | map(select(. != ""))),
     cell: $cell, target: $target, dup_pairs: ($dup == 1), max_tokens: $maxtok,
     engine_is_stub: ($target == "kind" or $stub_engine == 1), abort_outcome: "incomplete"}' >"$d/settings.json" || die "record the settings"
}
# killer_on NODE: a Pod that shares the node's process ids and can end one of them (hack/billing-e2e-kind/kill-process.sh).
killer_on() {
  k -n "$CLIENT_NS" delete pod killer --ignore-not-found --wait=true --timeout=60s >>"$LOG" 2>&1
  jq -n --arg node "$1" '{apiVersion: "v1", kind: "Pod", metadata: {name: "killer"},
    spec: {nodeName: $node, hostPID: true, restartPolicy: "Never", tolerations: [{operator: "Exists"}],
      containers: [{name: "killer", image: "busybox:1.37.0", command: ["sleep", "3600"], securityContext: {privileged: true}}]}}' |
    k -n "$CLIENT_NS" create -f - >>"$LOG" 2>&1 || return 1
  k -n "$CLIENT_NS" wait --for=condition=Ready pod/killer --timeout=120s >>"$LOG" 2>&1
}
# kill_container POD NS: SIGKILL the Pod's first container where the harness has the node (kind) or a killer Pod on it
# (existing), or force-delete the Pod where it has neither (EKS), which the kubelet ends with the shortest grace it allows;
# fault.json says which.
kill_container() {
  local pod=$1 ns=$2 cid
  if [ "$TARGET" = kind ]; then
    cid=$(docker exec "$CLUSTER-control-plane" crictl ps -q --label "io.kubernetes.pod.name=$pod" --label "io.kubernetes.pod.namespace=$ns" | head -1)
    [ -n "$cid" ] || return 1
    docker exec "$CLUSTER-control-plane" crictl stop -t 0 "$cid" >>"$LOG" 2>&1 && echo sigkill
  elif [ "$TARGET" = existing ]; then
    cid=$(k -n "$ns" get pod "$pod" -o jsonpath='{.status.containerStatuses[0].containerID}' 2>>"$LOG")
    k -n "$CLIENT_NS" exec killer -- sh -c "$KILL_SH" kill "${cid##*://}" >>"$LOG" 2>&1 && echo sigkill
  else
    k -n "$ns" delete pod "$pod" --grace-period=0 --force >>"$LOG" 2>&1 && echo force-delete
  fi
}

# AFTER_SETUP names a script that runs here instead of the cells, with this one's stack, functions and cleanup, so another
# rehearsal of the same chain does not repeat the setup (hack/incident-kind.sh).
if [ -n "${AFTER_SETUP:-}" ]; then
  # shellcheck source=/dev/null
  . "$AFTER_SETUP"
  exit $?
fi

step "10. the cells: $CELLS"
mkdir -p "$OUT/cells"
: >"$OUT/cells.txt"
GW_POD_SEL=$GW_SEL
STOPPED=""
LIVE=0
# cursor_state WHEN: where the control API's copy of the gateway's ledger stands, for the cell that delivers it twice.
cursor_state() {
  local c
  c=$(cpsql "SELECT json_build_object('seq', last_seq, 'ledger', ledger_id, 'resets', resets,
    'conflicts', (SELECT count(*) FROM usage_conflicts WHERE source = 'gateway')) FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") && [ -n "$c" ] ||
    die "read the control API's cursor"
  fact "cursor_$1" "$(jq .seq <<<"$c")"
  fact "ledger_$1" "$(jq .ledger <<<"$c")"
  fact "resets_$1" "$(jq .resets <<<"$c")"
  fact "conflicts_$1" "$(jq .conflicts <<<"$c")"
}
for cell in $CELLS; do
  echo "$cell" >>"$OUT/cells.txt"
  case $cell in
  baseline | after-gap)
    n=$N
    [ "$cell" = after-gap ] && n=$(( N < 50 ? N : 50 ))
    cell_open "$cell" "$n" "$C" "$MODEL" 0 0
    load
    cell_close
    wait_caught "$CAUGHT_UP_WAIT"
    rate "br-$RUN_ID-$cell"
    archive
    ;;
  dup-id)
    cell_open dup-id 20 4 "$MODEL" 0 1
    load
    cell_close
    wait_caught "$CAUGHT_UP_WAIT"
    rate br-$RUN_ID-dup-id
    archive
    ;;
  api-restart)
    cell_open api-restart 300 8 "$MODEL" 0 0
    # A cursor that could not be read stays unread: zero would put every later cursor inside this cell's rows.
    start=$(cpsql "SELECT last_seq FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || start=""
    load &
    lp=$!
    at=""
    # The kill waits until the control API has copied some of this cell's rows and the load is still running, so its
    # cursor stops inside them.
    for _ in $(seq 1 600); do
      cur=$(cpsql "SELECT last_seq FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || cur=""
      if [[ $start =~ ^[0-9]+$ && $cur =~ ^[0-9]+$ ]] && [ "$cur" -ge $(( start + 40 )) ] && kill -0 "$lp" 2>/dev/null; then at=$cur; break; fi
      kill -0 "$lp" 2>/dev/null || break
      sleep 0.3
    done
    pod=$(k -n "$CNS" get pods -l app=control-api -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
    how=""
    [ -n "$at" ] && how=$(kill_container "$pod" "$CNS")
    log "api-restart: cursor $start before the load, $at at the kill of $pod ($how)"
    wait "$lp"
    end_seq=$(ledger_page 0 | jq -r .maxSeq)
    fact start_seq "${start:-null}"
    fact cursor_at_kill "${at:-null}"
    fact killed_pod "\"$pod\""
    fact how "\"${how:-none}\""
    fact gateway_max_seq_after_load "${end_seq:-null}"
    k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API back after the kill"
    newpod=$(k -n "$CNS" get pods -l app=control-api -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
    restarts=$(k -n "$CNS" get pods -l app=control-api -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}' 2>>"$LOG")
    fact pod_after "\"$newpod\""
    fact restarts_after "${restarts:-null}"
    cell_close
    wait_caught "$CAUGHT_UP_WAIT"
    rate br-$RUN_ID-api-restart
    archive
    ;;
  ingest-lag)
    cut_usage_service || die "cut gateway-usage"
    cell_open ingest-lag 100 8 "$MODEL" 0 0
    load
    cell_close
    wait_caught 20
    fact caught_at_first_launch "$CAUGHT"
    rate br-$RUN_ID-ingest-lag-1
    mkdir -p "$CD/first"
    cp "$CD/job.json" "$CD/first/job.json"
    archive "$CD/first"
    restore_usage_service || die "put back gateway-usage"
    wait_caught "$CAUGHT_UP_WAIT"
    rate br-$RUN_ID-ingest-lag-2
    archive
    ;;
  redelivery)
    start=$(cpsql "SELECT last_seq FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || start=""
    cell_open redelivery 50 8 "$MODEL" 0 0
    load
    cell_close
    wait_caught "$CAUGHT_UP_WAIT"
    cursor_state before
    fact cursor_put_back_to "${start:-null}"
    # The control API copies a page and moves its cursor in one transaction, so a record comes twice only when the cursor
    # goes back, as it does when its database is restored from a backup.
    # The rows themselves stay, so the second copies meet the first ones.
    if [[ $start =~ ^[0-9]+$ ]]; then
      cpsql "UPDATE ingest_cursors SET last_seq = $start WHERE source = 'gateway'" >>"$LOG" 2>&1 || die "put the cursor back"
      for _ in $(seq 1 60); do
        cur=$(cpsql "SELECT last_seq FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || cur=""
        [[ $cur =~ ^[0-9]+$ ]] && [ "$cur" -ge "$(jq '.cursor_before // 0' "$CD/fault.json")" ] && break
        sleep 1
      done
    fi
    cursor_state after
    log "redelivery: cursor put back to ${start:-none} and now $(jq -c .cursor_after "$CD/fault.json")"
    rate br-$RUN_ID-redelivery
    archive
    ;;
  mixed-late)
    # Every record of the window is held back: the control API's path to the gateway's ledger is cut before it opens.
    cut_usage_service || die "cut gateway-usage"
    cell_open mixed-late 8 8 "$LONG_MODEL" "$LONG_MAX_TOKENS" 0
    engine_log_start
    load &
    lp=$!
    wait_in_flight 300 >/dev/null
    fact cut_streams 8
    fact finished_requests 8
    fact refused_requests 4
    if fault_due; then cx killall wget >>"$LOG" 2>&1 || log "mixed-late: killall wget found nothing"; fi
    wait "$lp"
    load 8 8 "$MODEL" 0 8
    # No backend serves this model, so the gateway answers these itself and there is nothing to charge.
    load 4 4 "$MODEL-not-served" 0 16
    CN=20
    cell_close
    wait_caught 20
    fact caught_at_first_launch "$CAUGHT"
    rate br-$RUN_ID-mixed-late-1
    mkdir -p "$CD/first"
    cp "$CD/job.json" "$CD/first/job.json"
    archive "$CD/first"
    restore_usage_service || die "put back gateway-usage"
    wait_caught "$CAUGHT_UP_WAIT"
    rate br-$RUN_ID-mixed-late-2
    archive
    ;;
  batch-kill)
    cell_open batch-kill 600 8 "$MODEL" 0 0
    load
    cell_close
    wait_caught "$CAUGHT_UP_WAIT"
    # Chunks of one row make the rating step long enough to land in, and the runner's deadline and the stale-after
    # are cut together, keeping stale-after above the deadline as the release of a dead runner's execution requires.
    BK='(.spec.activeDeadlineSeconds = 120) | (.spec.template.spec.activeDeadlineSeconds = 120)
      | (.spec.template.spec.containers[0].env += [{"name": "BILLING_CHUNK_SIZE", "value": "1"},
                                                   {"name": "BILLING_RUN_STALE_AFTER", "value": "150s"}])'
    rate br-$RUN_ID-batch-kill-1 "$BK" nowait
    landed=""
    for _ in $(seq 1 1200); do
      row=$(bpsql "SELECT s.status || ' ' || s.commit_count || ' ' || s.read_count FROM batch_step_execution s
        WHERE s.step_name = 'rateUsage' AND s.job_execution_id = (SELECT max(job_execution_id) FROM batch_job_execution)" 2>>"$LOG") || row=""
      st=$(k -n "$BNS" get job br-$RUN_ID-batch-kill-1 -o jsonpath='{.status.succeeded}/{.status.failed}' 2>>"$LOG")
      case $st in 1/* | */[1-9]*) break ;; esac
      if [ "${row%% *}" = STARTED ] && [ "$(cut -d' ' -f2 <<<"$row")" -ge 1 ]; then
        pod=$(k -n "$BNS" get pods -l job-name=br-$RUN_ID-batch-kill-1 -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
        how=$(kill_container "$pod" "$BNS") && landed=$row
        break
      fi
      sleep 0.2
    done
    log "batch-kill: kill at rateUsage '$landed' (${how:-none})"
    fact killed_at "\"${landed:-none}\""
    fact how "\"${how:-none}\""
    job_record br-$RUN_ID-batch-kill-1 "$(wait_job br-$RUN_ID-batch-kill-1 300)"
    mkdir -p "$CD/first"
    cp "$CD/job.json" "$CD/first/job.json"
    archive "$CD/first"
    # The relaunch waits out the stale-after from the dead execution's creation, so RateLauncher may release it.
    sleep 160
    rate br-$RUN_ID-batch-kill-2 "$BK"
    archive
    ;;
  engine-cut | client-cancel)
    cell_open "$cell" 8 8 "$LONG_MODEL" "$LONG_MAX_TOKENS" 0
    engine_log_start
    load &
    lp=$!
    wait_in_flight 300 >/dev/null
    fact streams_with_content_at_fault "$(streams_with_content || echo 0)"
    cut=""
    if [ "$cell" = engine-cut ]; then
      # The Pod is read before the precheck, so nothing but the fault itself stands between the count and the cut.
      esel=$(selector "$LONG_DEPLOY" "$ENGINE_NS")
      pod=$(k -n "$ENGINE_NS" get pods -l "$esel" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
    fi
    if ! fault_due; then
      :
    elif [ "$cell" = engine-cut ]; then
      # Grace 1 and not a forced delete: the API keeps the Pod, and with it the GPU, until the kubelet has killed it,
      # so the replacement cannot be admitted onto a device the old container still holds.
      # A stream that outlived the grace period would show up below as one that reached [DONE].
      k -n "$ENGINE_NS" delete pod "$pod" --grace-period=1 --wait=false >>"$LOG" 2>&1 || die "delete the engine Pod $pod"
      fact engine_pod "\"$pod\""
      cut=1
    else
      cx killall wget >>"$LOG" 2>&1 || log "client-cancel: killall wget found nothing"
      cut=1
    fi
    log "$cell: fault at $LIVE of $CN streams in flight"
    wait "$lp"
    # Every stream was in flight at the precheck, so any [DONE] now arrived after the fault.
    # It does not say the fault missed: vLLM told to stop sends [DONE] on a stream it gave up, and the scorer reads how each ended.
    [ -n "$cut" ] && fact streams_done_after_fault "$(streams_done || echo null)"
    if [ "$cell" = engine-cut ] && [ -n "$cut" ]; then
      for _ in $(seq 1 30); do k -n "$ENGINE_NS" get pods -l "$esel" -o name 2>/dev/null | grep -qv "$pod" && break; sleep 2; done
      k -n "$ENGINE_NS" rollout status "deploy/$LONG_DEPLOY" --timeout="${ENGINE_ROLLOUT}s" >>"$LOG" 2>&1 || die "engine back after the cut"
      # A wait by selector also names the Pod still terminating and then waits for a Ready it never reports.
      # So the cut Pod must be gone before the selector is read.
      k -n "$ENGINE_NS" wait --for=delete "pod/$pod" --timeout="${ENGINE_ROLLOUT}s" >>"$LOG" 2>&1 || die "cut engine Pod $pod gone"
      k -n "$ENGINE_NS" wait --for=condition=Ready pod -l "$esel" --timeout="${ENGINE_ROLLOUT}s" >>"$LOG" 2>&1 || die "engine Ready after the cut"
    fi
    cell_close
    wait_caught "$CAUGHT_UP_WAIT"
    rate "br-$RUN_ID-$cell"
    archive
    ;;
  gw-replaced)
    cut_usage_service || die "cut gateway-usage"
    cell_open gw-replaced 20 4 "$MODEL" 0 0
    load
    # The witnesses are in the gateway's file and not in the control API's ledger when the file goes.
    dump_ledger "$CD/gateway-records-before.jsonl" || die "read the gateway's ledger before the replacement"
    held=$(jq -r --arg p "$CPREFIX-" 'select(.requestId | startswith($p)) | .requestId' "$CD/gateway-records-before.jsonl" | wc -l)
    copied=$(cpsql "SELECT count(*) FROM usage_ledger WHERE request_id LIKE '$CPREFIX-%'" 2>>"$LOG")
    pod=$(k -n "$NS" get pods -l "$GW_POD_SEL" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
    fact witnesses_in_gateway_file "$held"
    fact witnesses_in_control_api "${copied:-null}"
    fact gateway_pod "\"$pod\""
    fact ledger_before "$(jq -c .ledgerId "$CD/gateway-records-before-file.json")"
    k -n "$NS" delete pod "$pod" --wait=true >>"$LOG" 2>&1 || die "delete the gateway Pod"
    k -n "$NS" rollout status "deploy/$GW_DEPLOY" --timeout=300s >>"$LOG" 2>&1 || die "gateway back after the replacement"
    restore_usage_service || die "put back gateway-usage"
    for _ in $(seq 1 40); do chat && break; sleep 3; done
    cell_close
    fact ledger_after "$(jq -c .ledgerId "$CD/gateway-records-file.json")"
    wait_caught "$CAUGHT_UP_WAIT"
    rate br-$RUN_ID-gw-replaced
    archive
    ;;
  gw-killed)
    cell_open gw-killed 8 8 "$LONG_MODEL" "$LONG_MAX_TOKENS" 0
    dump_ledger "$WORK/gw-before.jsonl" || die "read the gateway's ledger"
    fact ledger_before "$(jq -c .ledgerId "$WORK/gw-before-file.json")"
    pod=$(k -n "$NS" get pods -l "$GW_POD_SEL" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG")
    k -n "$NS" get pod "$pod" -o json >"$WORK/gw-pod.json" 2>>"$LOG" || die "read the gateway Pod"
    before=$(jq -r '.status.containerStatuses[0].restartCount' "$WORK/gw-pod.json")
    cid=$(jq -r '.status.containerStatuses[0].containerID // "" | sub("^[a-z-]+://"; "")' "$WORK/gw-pod.json")
    [ -n "$cid" ] || die "read the gateway's container id"
    # The killer is Ready on the gateway's node before the load starts, so only one exec stands between the count and the kill.
    # It names its node itself, because nothing but that node's processes is of use to it.
    k -n "$CLIENT_NS" delete pod gw-killer --ignore-not-found --wait=true >>"$LOG" 2>&1
    jq -n --arg node "$(jq -r .spec.nodeName "$WORK/gw-pod.json")" '{apiVersion: "v1", kind: "Pod", metadata: {name: "gw-killer"},
      spec: {nodeName: $node, hostPID: true, restartPolicy: "Never", tolerations: [{operator: "Exists"}],
        containers: [{name: "killer", image: "busybox:1.37.0", command: ["sleep", "3600"], securityContext: {privileged: true}}]}}' |
      k -n "$CLIENT_NS" create -f - >>"$LOG" 2>&1 || die "make the Pod that kills the gateway's process"
    k -n "$CLIENT_NS" wait --for=condition=Ready pod/gw-killer --timeout=120s >>"$LOG" 2>&1 || die "the killer Pod is not Ready"
    engine_log_start
    load &
    lp=$!
    wait_in_flight 300 >/dev/null
    got=$(streams_with_content || echo 0)
    fact streams_with_content_at_fault "${got:-0}"
    fact gateway_pod "\"$pod\""
    fact restarts_before "${before:-null}"
    after=$before
    killed=""
    if fault_due; then
      # SIGKILL to the gateway's process inside its container: the Pod and its volume stay, and the process gets no
      # chance to write, count or drain anything.
      pid=$(k -n "$CLIENT_NS" exec gw-killer -- sh -c "$KILL_SH" kill "$cid" 2>>"$LOG") || die "kill the gateway's process"
      killed=1
      log "gw-killed: SIGKILL to pid $pid of $pod with $LIVE of $CN streams in flight"
    fi
    wait "$lp"
    # A container killed again within ten minutes waits out the kubelet's back-off, which starts at 10 s, doubles and stops
    # at 300 s, so the wait is longer than the longest of them.
    for _ in $(seq 1 165); do
      [ -n "$killed" ] || break
      after=$(k -n "$NS" get pod "$pod" -o jsonpath='{.status.containerStatuses[0].restartCount}' 2>>"$LOG")
      ready=$(k -n "$NS" get pod "$pod" -o jsonpath='{.status.containerStatuses[0].ready}' 2>>"$LOG")
      [ "${after:-0}" -gt "${before:-0}" ] && [ "$ready" = true ] && break
      sleep 2
    done
    fact restarts_after "${after:-null}"
    k -n "$CLIENT_NS" delete pod gw-killer --wait=false >>"$LOG" 2>&1
    for _ in $(seq 1 40); do chat && break; sleep 3; done
    cell_close
    fact ledger_after "$(jq -c .ledgerId "$CD/gateway-records-file.json")"
    wait_caught "$CAUGHT_UP_WAIT"
    rate br-$RUN_ID-gw-killed
    archive
    ;;
  esac
  if [ "$STOP_ON_NO_RESULT" = 1 ]; then
    vrc=0
    python3 hack/billing-e2e-kind/score_cells.py --cell "$CD" >>"$LOG" 2>&1 || vrc=$?
    # Both programs that judge a cell have to have answered before more is bought.
    if ! python3 hack/billing-e2e-kind/decide.py --result "$vrc" "$CD/cell-verdict.json" >>"$LOG" 2>&1; then
      STOPPED=$cell
      log "STOPPED: $cell is no result (score_cells.py --cell exited $vrc), so no further cell is run"
      break
    fi
  fi
done

step "11. images and logs"
# Each Pod's image and the digest its node ran, so the record says which image bytes produced the numbers.
k get pods -A -o json | jq -r '.items[] | .metadata as $m | .status.containerStatuses[]? |
  [$m.namespace, $m.name, .name, .image, .imageID] | @tsv' >"$OUT/images.tsv" || die "record the image digests"
k -n "$NS" logs "deploy/$GW_DEPLOY" --tail=300 >"$OUT/gateway.log" 2>&1
k -n "$CNS" logs deploy/control-api --tail=300 >"$OUT/control-api.log" 2>&1

step "12. score"
python3 hack/billing-e2e-kind/score_cells.py "$OUT" | tee -a "$LOG"
rc=${PIPESTATUS[0]}
log "record: $OUT"
[ -z "$STOPPED" ] || exit 3
exit "$rc"
