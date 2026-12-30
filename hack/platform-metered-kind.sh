#!/usr/bin/env bash
#
# Installs the metered platform on an empty kind cluster from what Git holds, and follows requests to a final invoice.
#
#   bash hack/platform-metered-kind.sh
#   ALLOW_OTHER_KIND=1 bash hack/platform-metered-kind.sh     beside another session's kind cluster
#   KEEP=1 bash hack/platform-metered-kind.sh                 leaves the cluster up to look at
#
# What it installs, in this order:
#   1. Kueue, the CRDs and the operator, from config/kueue-controller, config/crd and config/operator;
#      the Argo CD root deploys the first two from the same directories and the operator from config/operator-webhook,
#      so the operator here runs without its admission webhook;
#   2. the Secrets hack/platform-metered/secrets.tsv lists, made by hack/platform-metered/create-secrets.sh;
#   3. config/platform-metered-kind, wave by wave, through hack/platform-metered/apply.sh: both databases and the shared
#      rate-limit store, then the control API, then three metered gateway replicas and billing.
# Then hack/platform-metered/follow-request.sh creates a tenant and a key, sends requests, and the billing rehearsal's own
# scorer must find each of them on a final invoice with the exact amount.
#
# Argo CD is not installed here.
# The waves are applied by kubectl in the order Argo CD would take them, so this shows the overlay and its order, and
# says nothing about a sync, a prune or a revert through Git.
#
# The cluster is its own (platform-metered, no host ports), made fresh and deleted at the end unless KEEP=1.
# A cluster of that name that already exists is refused, never deleted: it is someone else's.
# It refuses to start under MIN_AVAIL_GIB (default 8) of available memory, and while another kind cluster exists unless
# ALLOW_OTHER_KIND=1, because two clusters at once have run this host out of memory before.
# The whole run is ended after MAX_SECONDS (default 3600), and its cluster is then deleted like at any other end.
#
#   OUT=dir            where the record goes; it must not exist yet (default results/platform-metered-kind/<time>)
#   CPUSET=16-31       confines the builds and the node to these CPUs, for a host shared with other work
#   REQUESTS=4         how many requests are followed
#
# Expected cost, estimated from the parts and not measured: 15 to 30 minutes, of which the two jars and five images are
# about 10 on a cold cache, and about 5 GiB of memory at peak.
# The estimate is the billing rehearsal's 4.5 GiB with two more gateway replicas and the store.
#
# Exit 0 PASS, 1 FAIL, 2 no result or a setup that failed, and never 0 when the record lacks a verdict.
set -uo pipefail
MAX_SECONDS=${MAX_SECONDS:-3600}
[[ $MAX_SECONDS =~ ^[1-9][0-9]*$ ]] || { echo "ABORT: MAX_SECONDS must be a whole number of seconds, got '$MAX_SECONDS'" >&2; exit 2; }
# The run starts itself again under a bound, so a step that hangs is ended and the cleanup below still runs.
if [ -z "${PLATFORM_METERED_BOUNDED:-}" ]; then
  PLATFORM_METERED_BOUNDED=1 exec timeout -k 180 "$MAX_SECONDS" bash "$0" "$@"
fi
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2

CLUSTER=platform-metered
KCTX=kind-$CLUSTER
TAG=platform-metered
KEEP=${KEEP:-0}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-8}
ALLOW_OTHER_KIND=${ALLOW_OTHER_KIND:-0}
CPUSET=${CPUSET:-}
NS=gpu-platform-control-plane-system
die_early() { echo "ABORT: $*" >&2; exit 2; }

# Every refusal below runs before anything is built, created or written.
[ $# = 0 ] || die_early "this script takes no argument; its settings are environment variables"
[[ $MIN_AVAIL_GIB =~ ^[0-9]+$ ]] || die_early "MIN_AVAIL_GIB must be a whole number of GiB, got '$MIN_AVAIL_GIB'"
for v in KEEP ALLOW_OTHER_KIND; do
  case ${!v} in 0 | 1) ;; *) die_early "$v must be 0 or 1, got '${!v}'" ;; esac
done
[[ -z $CPUSET || $CPUSET =~ ^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$ ]] || die_early "CPUSET must be a CPU list such as 16-31, got '$CPUSET'"
for tool in docker kind kubectl jq python3 git base64 openssl tar; do
  command -v "$tool" >/dev/null || die_early "missing $tool"
done
# What is installed is named by a commit in the record, so it must be that commit.
dirty=$(git status --porcelain -- cmd internal api config services Dockerfile Dockerfile.gateway Dockerfile.benchharness \
  hack/platform-metered-kind.sh hack/platform-metered hack/billing-e2e-kind hack/lib) || die_early "could not read the tree's state"
[ -z "$dirty" ] || die_early "uncommitted changes under the installed or checked paths; what is installed must be a commit:
$dirty"
mem_kb=$(awk '/^MemAvailable:/{print $2}' /proc/meminfo)
[[ $mem_kb =~ ^[0-9]+$ ]] || die_early "could not read MemAvailable from /proc/meminfo"
[ "$mem_kb" -ge $((10#$MIN_AVAIL_GIB * 1024 * 1024)) ] ||
  die_early "MemAvailable is $((mem_kb / 1024 / 1024)) GiB, below MIN_AVAIL_GIB=$MIN_AVAIL_GIB"
# The list is read whole before grep, because under pipefail grep -q's early exit can end kind with SIGPIPE and turn a
# match into a failed pipeline, which would read an existing cluster as absent.
listed=$(kind get clusters 2>&1) || die_early "could not list the kind clusters: ${listed:0:200}"
listed=$(grep -v '^No kind clusters found\.$' <<<"$listed")
if grep -qxF -- "$CLUSTER" <<<"$listed"; then
  die_early "a kind cluster named $CLUSTER already exists; delete it yourself if it is yours"
fi
if [ -n "$listed" ] && [ "$ALLOW_OTHER_KIND" != 1 ]; then
  die_early "other kind clusters exist ($(tr '\n' ' ' <<<"$listed")); one at a time on this host, or set ALLOW_OTHER_KIND=1"
fi
TS=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${OUT:-results/platform-metered-kind/$TS}
[ ! -e "$OUT" ] || die_early "$OUT exists; a record is never written over another"
WORK=$(mktemp -d) || die_early "no scratch directory"
chmod 700 "$WORK"
# The overlay is rendered and held to its rules before anything is built, so a render that would be refused costs no build.
for d in kueue-controller crd operator platform-metered-kind; do
  kubectl kustomize "config/$d" >"$WORK/$d.yaml" 2>"$WORK/render.err" ||
    { rm -rf "$WORK"; die_early "config/$d does not render: $(tail -3 "$WORK/render.err" 2>/dev/null | tr '\n' ' ')"; }
done
checked=$(python3 -I -B hack/platform-metered/render.py check "$WORK/platform-metered-kind.yaml" --kind 2>&1) ||
  { rm -rf "$WORK"; die_early "the render of config/platform-metered-kind breaks a rule:
$checked"; }
REPLICAS=$(python3 -I -c 'import sys, yaml
got = [d["spec"]["replicas"] for d in yaml.safe_load_all(open(sys.argv[1])) if d and d["kind"] == "StatefulSet" and d["metadata"]["name"] == "gateway"]
print(got[0] if len(got) == 1 else "")' "$WORK/platform-metered-kind.yaml") && [[ $REPLICAS =~ ^[1-9][0-9]*$ ]] ||
  { rm -rf "$WORK"; die_early "the render holds no single gateway StatefulSet with a replica count"; }

# mkdir without -p fails when another run made the directory since it was looked for, so two runs never share one.
mkdir -p "$(dirname "$OUT")" && mkdir "$OUT" || { rm -rf "$WORK"; die_early "cannot create $OUT as a new directory"; }
LOG=$OUT/log.txt
CREATED=""
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
# teardown: removes the cluster this run made; it fails when the cluster is still there afterwards.
teardown() {
  [ -n "$CREATED" ] || return 0
  if [ "$KEEP" = 1 ]; then
    log "KEEP=1: cluster $CLUSTER is left running; delete it with kind delete cluster --name $CLUSTER"
    CREATED=""
    return 0
  fi
  log "deleting kind cluster $CLUSTER"
  if ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; then CREATED=""; return 0; fi
  log "kind delete failed; delete $CLUSTER by hand"
  return 1
}
cleanup() {
  # The private directory holds the generated passwords and the CA's key, and goes whatever the end was.
  rm -rf "$WORK"
  teardown
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# die WHAT: a setup that failed, with what the cluster looked like; it is no result.
die() {
  log "FAILED at: $*"
  if [ -n "$CREATED" ]; then
    { k get pods -A -o wide; k -n "$NS" get events --sort-by=.lastTimestamp | tail -40; k -n control-api logs deploy/control-api --tail=200
      k -n "$NS" logs -l app.kubernetes.io/component=gateway --prefix --tail=60; } >"$OUT/failure-cluster.txt" 2>&1
  fi
  exit 2
}

step "0. provenance"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "cluster=$CLUSTER gateway_replicas=$REPLICAS requests=${REQUESTS:-4}"
  echo "other_kind_clusters=$(tr '\n' ' ' <<<"$listed")"
  echo "mem_available_kib=$mem_kb"
} >"$OUT/provenance.txt"
cat "$OUT/provenance.txt" >>"$LOG"
# What was applied is part of the record; the rules above hold it free of any secret value.
cp "$WORK/platform-metered-kind.yaml" "$OUT/rendered-platform.yaml" || die "keep the render"
printf '%s\n' "$checked" >>"$LOG"

step "1. jars and images (tag $TAG)"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "control API bootJar"
(cd services/billing && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "billing bootJar"
. hack/lib/build-stages.sh || die "read hack/lib/build-stages.sh"
drop_old_build_stages >>"$LOG" 2>&1
# BuildKit cannot confine a build to CPUs and the legacy builder can, so a confined run uses the legacy builder.
build() {
  if [ -n "$CPUSET" ]; then
    DOCKER_BUILDKIT=0 run docker build --cpuset-cpus "$CPUSET" --build-arg TARGETARCH=amd64 "$@"
  else
    run docker build --build-arg TARGETARCH=amd64 "$@"
  fi
}
build -t "controller:$TAG" -f Dockerfile . || die "operator image"
build -t "gateway:$TAG" -f Dockerfile.gateway . || die "gateway image"
build -t "benchharness:$TAG" -f Dockerfile.benchharness . || die "benchharness image"
build -t "control-api:$TAG" services/control-api || die "control API image"
build -t "billing:$TAG" services/billing || die "billing image"

step "2. the kind cluster $CLUSTER"
run ko_create "$CLUSTER" "$KO_MARK" || die "kind create"
CREATED=1
if [ -n "$CPUSET" ]; then
  # Everything the cluster runs shares the node container's CPUs, so confining it confines the whole run.
  run docker update --cpuset-cpus "$CPUSET" "$CLUSTER-control-plane" || die "confine the kind node"
fi
# Images built here have one platform, which kind can load; one pulled from a registry may be an index kind cannot import.
# The databases, the store and the client are therefore left for the node to pull itself.
for i in controller gateway benchharness control-api billing; do
  run kind load docker-image "$i:$TAG" --name "$CLUSTER" || die "kind load $i"
  id=$(docker image inspect -f '{{.Id}}' "$i:$TAG") && [ -n "$id" ] || die "read the image ID of $i:$TAG"
  printf '%s:%s\t%s\n' "$i" "$TAG" "$id" >>"$OUT/built-images.tsv"
done

step "3. Kueue, the CRDs and the operator"
for i in $(seq 30); do
  k apply --server-side -f "$WORK/kueue-controller.yaml" >>"$LOG" 2>&1 && break
  [ "$i" = 30 ] && die "kueue apply"
  sleep 10
done
run k -n kueue-system rollout status deploy/kueue-controller-manager --timeout=300s || die "kueue rollout"
run k apply --server-side -f "$WORK/crd.yaml" || die "CRDs"
run k apply --server-side -f "$WORK/operator.yaml" || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
[ -n "$DEP" ] || die "no operator Deployment"
# The operator's manifest holds a placeholder image, as the gateway's does; the kind form of the overlay names the
# gateway's, and this names the operator's.
run k -n "$NS" set image "$DEP" "manager=controller:$TAG" || die "operator image"
run k -n "$NS" rollout status "$DEP" --timeout=180s || die "operator rollout"

step "4. the Secrets Git does not hold"
REPLICAS=$REPLICAS bash hack/platform-metered/create-secrets.sh "$KCTX" "$WORK/secrets" >>"$LOG" 2>&1 || die "create the Secrets"

step "5. the platform, wave by wave"
mkdir -p "$OUT/waves" || die "make $OUT/waves"
bash hack/platform-metered/apply.sh "$KCTX" "$WORK/platform-metered-kind.yaml" "$OUT/waves" >>"$LOG" 2>&1 || die "apply the platform"
k get pods -A -o wide >"$OUT/pods-after-install.txt" 2>&1
log "installed: $(grep '^apply: every wave' "$LOG" | tail -1)"

step "6. requests followed to their invoice"
FRESH_INSTALL=yes STUB_IMAGE="benchharness:$TAG" bash hack/platform-metered/follow-request.sh "$KCTX" "$OUT/request"
rc=$?
# No verdict in the record is no result, whatever the check's exit says.
verdict=$(jq -er '.verdict' "$OUT/request/verdict.json" 2>>"$LOG") || verdict=""
if [ "$rc" = 0 ] && [ "$verdict" != PASS ]; then
  log "the check exited 0 and the record's verdict is '${verdict:-none}'; that is no result"
  rc=2
fi
{ k get pods,pvc -A -o wide; } >"$OUT/objects.txt" 2>&1
log "record: $OUT (verdict: ${verdict:-none}, exit $rc)"
# A run that passed and could not remove its own cluster does not exit 0.
if ! teardown && [ "$rc" = 0 ]; then rc=1; fi
exit "$rc"
