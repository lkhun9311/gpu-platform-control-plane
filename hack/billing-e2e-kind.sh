#!/usr/bin/env bash
#
# The usage-to-invoice chain on kind, once, end to end: streamed requests through the gateway with its usage ledger
# on, the control API pulling that ledger into Postgres, and billing's rating Job reading the control API over gRPC as
# a USAGE_READER account and writing an invoice.
#
#   bash hack/billing-e2e-kind.sh               writes results/billing-e2e-kind/<UTC time>/ and deletes its cluster
#   N=500 C=16 KEEP=1 bash hack/billing-e2e-kind.sh    more load, and the cluster is kept for inspection
#
# Billing's own reconciliation compares its lines with the control API's ledger, which is the very ledger it rated,
# so a row lost before the control API, or a token count wrong at the gateway, passes it.
# This run adds the check that comparison lacks: a client Pod inside the cluster counts its own requests and the
# usage each stream carried, and hack/billing-e2e-kind/score.py joins every request id to its gateway row, the same
# entry id in the control API's ledger, and its invoice line, and recomputes the invoice's money from the client's
# tokens and the seeded price.
# It passes only when the invoice is RECONCILED and final and every one of those equalities holds.
# If the control API is not caught up through the window's end within CAUGHT_UP_WAIT seconds, the Job runs anyway, and
# the invoice must then be non-final and in a state ACCEPT_NOT_CAUGHT_UP names (comma-separated, empty by default).
# The default refuses every such state, because today's code leaves the invoice OPEN and fails the Job; name the
# provisional state there once billing documents one.
#
# The window is cut around the load: it opens after the smoke requests end and closes after the gateway's ledger stops
# moving, so the smoke rows are left out of the invoice by the window itself and the client's count is the whole of it.
# A price row and a USD/KRW rate are seeded into billing's Postgres, and the Job's settle-after is cut from 2h to 10s.
#
# Expected cost on this host, estimated from the parts and not yet measured: 15 to 25 minutes wall time, of which the
# five image builds and two Gradle bootJars take about half on a cold cache, and about 4 GiB of memory at peak (the
# kind node with Kueue, the operator, the gateway, the stub, two Postgres, the control API's JVM and billing's JVM at
# once), plus up to about 2 GiB more while Gradle builds.
# It refuses to start under MIN_AVAIL_GIB (default 8) of MemAvailable, and while another kind cluster exists unless
# ALLOW_OTHER_KIND=1, because two clusters at once on this host have run it out of memory before.
#
# The cluster is its own (billing-e2e, no host ports), created fresh and deleted by the exit trap unless KEEP=1.
# A cluster of that name that already exists is refused, never deleted: it is someone else's.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

CLUSTER=billing-e2e
KCTX=kind-$CLUSTER
KEEP=${KEEP:-0}
N=${N:-200}
C=${C:-8}
MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-8}
ALLOW_OTHER_KIND=${ALLOW_OTHER_KIND:-0}
ACCEPT_NOT_CAUGHT_UP=${ACCEPT_NOT_CAUGHT_UP:-}
CAUGHT_UP_WAIT=${CAUGHT_UP_WAIT:-120}
# The CPUs this rehearsal's builds and cluster may use; the host is shared with other work.
CPUSET=${CPUSET:-16-31}
NS=gpu-platform-control-plane-system
SERVING_NS=load-ns
CNS=control-api
BNS=billing
CLIENT_NS=billing-e2e-client
TAG=billing-e2e
TENANT=load
MODEL=qwen2.5-3b-instruct
NAME=qwen-billing
STUB_URI="stub://profile?tokens=32&ttft-ms=5&itl-ms=2&usage=request"
# A rehearsal price and rate, chosen so a few hundred requests come to whole cents; neither is a list or market figure.
PRICE_VERSION=1
PRICE_IN=3.000000
PRICE_OUT=15.000000
KRW_PER_USD=1400.000000
SETTLE_AFTER=10s
ADMIN=root
READER=billing

die_early() { echo "ABORT: $*" >&2; exit 2; }

# Every refusal below runs before anything is built, created or written.
[[ $N =~ ^[0-9]+$ ]] && [ "$N" -ge 1 ] && [ "$N" -le 5000 ] || die_early "N must be a whole number from 1 to 5000, got '$N'"
[[ $C =~ ^[0-9]+$ ]] && [ "$C" -ge 1 ] && [ "$C" -le "$N" ] || die_early "C must be a whole number from 1 to N, got '$C'"
[[ $MIN_AVAIL_GIB =~ ^[0-9]+$ ]] || die_early "MIN_AVAIL_GIB must be a whole number of GiB, got '$MIN_AVAIL_GIB'"
[[ $CAUGHT_UP_WAIT =~ ^[0-9]+$ ]] || die_early "CAUGHT_UP_WAIT must be a whole number of seconds, got '$CAUGHT_UP_WAIT'"
for tool in docker kind kubectl jq python3 git base64; do
  command -v "$tool" >/dev/null || die_early "missing $tool"
done
# The record names a commit, so what was built must be that commit.
dirty=$(git status --porcelain -- cmd internal api config services Dockerfile Dockerfile.gateway \
  Dockerfile.benchharness hack/billing-e2e-kind.sh hack/billing-e2e-kind hack/lib) || die_early "could not read the tree's state"
[ -z "$dirty" ] || die_early "uncommitted changes under the built or rehearsed paths; the rehearsed code must be a commit:
$dirty"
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

TS=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${OUT:-results/billing-e2e-kind/$TS}
mkdir -p "$OUT" || exit 1
LOG=$OUT/log.txt
WORK=$(mktemp -d)
chmod 700 "$WORK"
CREATED=""
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
step() { echo -e "\n===== $* ($(date -u +%H:%M:%S)) =====" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
cleanup() {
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
  if [ -n "$CREATED" ]; then
    { k -n "$NS" logs deploy/gateway --tail=100; k -n "$CNS" logs deploy/control-api --tail=300
      k -n "$BNS" logs -l app=billing-rate --tail=300; k get pods -A -o wide; } >"$OUT/failure-cluster.txt" 2>&1
  fi
  exit 1
}

# Passwords and the issued key are made here and passed only to the cluster; none is written to the record.
ADMIN_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
READER_PW=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
USAGE_TOKEN=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
ADMIN_B64=$(printf '%s:%s' "$ADMIN" "$ADMIN_PW" | base64 -w0)
RUN_ID=$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')
RID_PREFIX=billing-e2e-$RUN_ID
API=http://control-api.$CNS.svc:8080
GW=http://gateway.$NS.svc:8080/v1/chat/completions
USAGE=http://gateway-usage.$NS.svc:8081

step "0. provenance"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "run_id=$RUN_ID n=$N c=$C"
  echo "stub=$STUB_URI"
  echo "other_kind_clusters=$(tr '\n' ' ' <<<"$listed")"
  echo "mem_available_kib=$mem_kb"
} >"$OUT/provenance.txt"
cat "$OUT/provenance.txt" >>"$LOG"

step "1. jars and images (tag $TAG)"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "control API bootJar"
(cd services/billing && ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "billing bootJar"
# The builds are confined to CPUSET because the host is shared; BuildKit cannot confine a build, the legacy builder can.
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
k apply --server-side -f "$WORK/crd.yaml" >>"$LOG" 2>&1 || die "CRDs"
k create namespace "$NS" >>"$LOG" 2>&1 || die "namespace $NS"
k apply --server-side -f "$WORK/operator.yaml" >>"$LOG" 2>&1 || die "operator"
DEP=$(k -n "$NS" get deploy -o name | grep controller-manager | head -1)
[ -n "$DEP" ] || die "no operator Deployment"
k -n "$NS" set image "$DEP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout"

step "4. the gateway with its usage ledger, and a key Secret that starts empty"
k apply --server-side -f "$WORK/gateway.yaml" >>"$LOG" 2>&1 || die "gateway"
k -n "$NS" create secret generic gateway-api-keys >>"$LOG" 2>&1 || die "api keys"
k -n "$NS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json >>"$LOG" 2>&1 || die "prices"
k -n "$NS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
k -n "$NS" set image deploy/gateway gateway=gateway:$TAG >>"$LOG" 2>&1 || die "gateway image"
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
  image: benchharness:$TAG
  gpuCount: 0
  replicas: 1
  port: 8090
  admission:
    mode: "Off"
EOF
for _ in $(seq 1 40); do k -n "$SERVING_NS" get deploy "$NAME" >/dev/null 2>&1 && break; sleep 3; done
k -n "$SERVING_NS" rollout status "deploy/$NAME" --timeout=180s >>"$LOG" 2>&1 || die "stub rollout"

step "6. the control API and its Postgres, with an admin and a usage-reader account"
k create namespace "$CNS" >>"$LOG" 2>&1 || die "namespace $CNS"
k -n "$CNS" create secret generic control-api-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || die "db secret"
k -n "$CNS" create secret generic usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token copy"
cat >"$WORK/application.yaml" <<EOF
control-api:
  users:
    - {name: $ADMIN, password: "{noop}$ADMIN_PW", role: ADMIN}
    - {name: $READER, password: "{noop}$READER_PW", role: USAGE_READER}
  usage:
    pull-interval: 2s
    sources:
      - {name: gateway, url: "$USAGE", token-file: /etc/usage-token/token}
EOF
k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/application.yaml" >>"$LOG" 2>&1 || die "config"
sed -e "s/GATEWAY_NS/$NS/g" -e "s/control-api:TAG/control-api:$TAG/" services/control-api/deploy/kind.yaml | k apply -f - >>"$LOG" 2>&1 || die "control API manifests"
k -n "$CNS" rollout status deploy/postgres --timeout=180s >>"$LOG" 2>&1 || die "postgres rollout"
k -n "$CNS" rollout status deploy/control-api --timeout=300s >>"$LOG" 2>&1 || die "control API rollout"
cpsql() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -v ON_ERROR_STOP=1 -tAc "$1"; }

step "7. billing's namespace, Postgres and CronJob, from the shipped manifest"
k create namespace "$BNS" >>"$LOG" 2>&1 || die "namespace $BNS"
k -n "$BNS" create secret generic billing-db --from-literal=password="$(head -c 18 /dev/urandom | base64 | tr -d '/+=')" >>"$LOG" 2>&1 || die "billing db secret"
k -n "$BNS" create secret generic billing-control-api --from-literal=user="$READER" --from-literal=password="$READER_PW" >>"$LOG" 2>&1 || die "billing account secret"
sed -e "s/billing:TAG/billing:$TAG/" services/control-api/deploy/billing-kind.yaml | k apply -f - >>"$LOG" 2>&1 || die "billing manifests"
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
migrated=""
for _ in $(seq 1 60); do
  migrated=$(bpsql "SELECT count(*) FROM flyway_schema_history WHERE success AND version IN ('1', '2')" 2>>"$LOG") || migrated=""
  [ "$migrated" = 2 ] && break
  sleep 5
done
[ "$migrated" = 2 ] || die "billing's Flyway migrations V1 and V2 did not both succeed"
log "billing schema migrated; the migrate Job ended as $(wait_job billing-migrate 30) (succeeded/failed)"
k -n "$BNS" delete job billing-migrate --wait=true >>"$LOG" 2>&1 || die "delete the migrate Job"
RATE_DATE=$(date -u -d yesterday +%Y-%m-%d)
bpsql "BEGIN;
INSERT INTO token_price_versions (version, description) VALUES ($PRICE_VERSION, 'kind rehearsal price, not a list price');
INSERT INTO token_prices (version, model, input_usd_per_mtok, output_usd_per_mtok) VALUES ($PRICE_VERSION, '$MODEL', $PRICE_IN, $PRICE_OUT);
INSERT INTO fx_rates (base, quote, rate_date, version, krw_per_usd, source, source_date)
  VALUES ('USD', 'KRW', DATE '$RATE_DATE', 1, $KRW_PER_USD, 'kind rehearsal fixed rate, not a market rate', DATE '$RATE_DATE');
COMMIT;" >>"$LOG" 2>&1 || die "seed the price and the rate"

step "8. the client Pod, the tenant and its key, issued through the control API"
k create namespace "$CLIENT_NS" >>"$LOG" 2>&1 || die "namespace $CLIENT_NS"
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
api POST /api/v1/tenants "{\"id\":\"$TENANT\",\"displayName\":\"Billing e2e\"}" >>"$LOG" || die "tenant $TENANT"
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
# The window opens two whole seconds after the last smoke request ended, so every smoke row ended before it.
FROM_S=$(( $(date +%s) + 2 ))
while [ "$(date +%s)" -le "$FROM_S" ]; do sleep 1; done
FROM=$(date -u -d "@$FROM_S" +%Y-%m-%dT%H:%M:%SZ)

step "10. load: $N streamed requests at concurrency $C from the client Pod"
# Worker w sends requests w, w+C, w+2C, ... one after another, so at most C are in flight.
# Prompt lengths cycle so the token counts differ across requests; each request asks for usage in its own stream.
# -S puts the status line on stderr for a success and a refusal alike, and the exit code is kept apart, so a
# connection that never got a status is not read as one.
LOAD_SH='n=$1 c=$2 prefix=$3 key=$4 model=$5 target=$6
mkdir -p /work/out
w=0
while [ "$w" -lt "$c" ]; do
  (i=$w
  while [ "$i" -lt "$n" ]; do
    case $((i % 4)) in 0) plen=4 ;; 1) plen=64 ;; 2) plen=400 ;; *) plen=1600 ;; esac
    content=$(head -c "$plen" /dev/zero | tr "\0" x)
    body="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$content\"}],\"stream\":true,\"stream_options\":{\"include_usage\":true}}"
    wget -S -T 60 -O "/work/out/$i.body" --header "Authorization: Bearer $key" --header "Content-Type: application/json" \
      --header "X-Request-Id: $prefix-$i" --post-data "$body" "$target" 2>"/work/out/$i.hdr"
    echo "$i $?" >>"/work/out/exit.$w"
    i=$((i + c))
  done) &
  w=$((w + 1))
done
wait
touch /work/out/done'
LOAD_START=$(now)
timeout 900 kubectl --context "$KCTX" -n "$CLIENT_NS" exec client -- sh -c "$LOAD_SH" load "$N" "$C" "$RID_PREFIX" \
  "$LOAD_KEY" "$MODEL" "$GW" >>"$LOG" 2>&1 || log "the load command exited non-zero; what the client wrote is still scored"
log "load from $LOAD_START to $(now)"
mkdir -p "$OUT/client-raw"
cx tar cf - -C /work out | tar xf - -C "$OUT/client-raw" || die "copy the client's files"

step "11. wait for the gateway's ledger to stop moving, then close the window"
records_page() {
  cx wget -q -O - -T 10 --header "Authorization: Bearer $USAGE_TOKEN" "$USAGE/usage/records?after=$1&limit=5000" 2>>"$LOG"
}
prev=""
settled=""
end=$(( $(date +%s) + 120 ))
while [ "$(date +%s)" -lt "$end" ]; do
  cur=$(records_page 0 | jq -r .maxSeq) || cur=""
  if [ -n "$cur" ] && [ "$cur" = "$prev" ]; then settled=$cur; break; fi
  prev=$cur
  sleep 5
done
[ -n "$settled" ] || die "the gateway's ledger did not stop moving within 120s"
TO_S=$(( $(date +%s) + 2 ))
while [ "$(date +%s)" -le "$TO_S" ]; do sleep 1; done
TO=$(date -u -d "@$TO_S" +%Y-%m-%dT%H:%M:%SZ)
log "gateway ledger settled at seq $settled; window [$FROM, $TO)"
after=0
: >"$OUT/gateway-records.jsonl"
while :; do
  records_page "$after" >"$WORK/page.json" || die "read /usage/records after $after"
  jq -c '.records[]' "$WORK/page.json" >>"$OUT/gateway-records.jsonl" || die "parse /usage/records"
  last=$(jq -r '.records[-1].seq // empty' "$WORK/page.json") || die "parse /usage/records"
  [ -n "$last" ] || break
  after=$last
done

step "12. wait for the control API to vouch for the window, then rate it"
caught=false
end=$(( $(date +%s) + CAUGHT_UP_WAIT ))
while [ "$(date +%s)" -lt "$end" ]; do
  mark=$(cpsql "SELECT caught_up_at >= TIMESTAMPTZ '$TO' FROM ingest_cursors WHERE source = 'gateway'" 2>>"$LOG") || mark=""
  [ "$mark" = t ] && { caught=true; break; }
  sleep 2
done
log "control API caught up through $TO before the Job: $caught"
# The Job's validator refuses a window that ended less than settle-after ago.
while [ "$(date +%s)" -le $(( TO_S + 11 )) ]; do sleep 1; done
job_from_cronjob billing-rate-e2e "(.spec.template.spec.containers[0].args = [\"--from=$FROM\", \"--to=$TO\", \"--tenant=$TENANT\"])
  | (.spec.template.spec.containers[0].env += [{\"name\": \"BILLING_SETTLE_AFTER\", \"value\": \"$SETTLE_AFTER\"}])" ||
  die "billing rate Job"
job_state=$(wait_job billing-rate-e2e 600)
log "rating Job: $job_state (succeeded/failed)"
k -n "$BNS" logs job/billing-rate-e2e >"$OUT/billing-job.log" 2>&1 || log "could not read the rating Job's log"
jq -n --arg s "$job_state" '($s | split("/")) as $p | {succeeded: (($p[0] // "") | if . == "" then 0 else tonumber end),
  failed: (($p[1] // "") | if . == "" then 0 else tonumber end)}' >"$OUT/job.json" || die "record the Job state"

step "13. archive the ledgers, the invoice and the images"
W="tenant_id = '$TENANT' AND window_from = TIMESTAMPTZ '$FROM' AND window_to = TIMESTAMPTZ '$TO'"
bpsql "SELECT row_to_json(i) FROM invoices i WHERE $W" >"$OUT/invoice.json" 2>>"$LOG" || die "read the invoice"
bpsql "SELECT coalesce(json_agg(l ORDER BY entry_id), '[]') FROM invoice_lines l WHERE $W" >"$OUT/invoice-lines.json" 2>>"$LOG" || die "read the lines"
bpsql "SELECT coalesce(json_agg(r ORDER BY id), '[]') FROM invoice_reconciliations r WHERE $W" >"$OUT/reconciliations.json" 2>>"$LOG" || die "read the reconciliations"
bpsql "SELECT coalesce(json_agg(p), '[]') FROM token_prices p" >"$OUT/prices.json" 2>>"$LOG" || die "read the prices"
bpsql "SELECT row_to_json(f) FROM fx_rates f WHERE version = 1 AND rate_date = DATE '$RATE_DATE'" >"$OUT/fx.json" 2>>"$LOG" || die "read the rate"
cpsql "SELECT coalesce(json_agg(u ORDER BY ended_at), '[]') FROM (SELECT entry_id, request_id, tenant_id, model, outcome,
  input_tokens, output_tokens, ended_at FROM usage_ledger WHERE tenant_id = '$TENANT') u" >"$OUT/control-api-ledger.json" 2>>"$LOG" ||
  die "read the control API's ledger"
cpsql "SELECT row_to_json(c) FROM ingest_cursors c WHERE source = 'gateway'" >"$OUT/ingest-cursor.json" 2>>"$LOG" || die "read the cursor"
api GET "/api/v1/tenants/$TENANT/usage?from=$FROM&to=$TO" >"$OUT/control-api-usage.json" || die "read the control API's totals"
api GET "/api/v1/usage/reconciliation?source=gateway&from=$FROM&to=$TO" >"$OUT/control-api-reconciliation.json" ||
  die "read the control API's own reconciliation"
# Each Pod's image and the digest its node ran, so the record says which image bytes produced the numbers.
k get pods -A -o json | jq -r '.items[] | .metadata as $m | .status.containerStatuses[]? |
  [$m.namespace, $m.name, .name, .image, .imageID] | @tsv' >"$OUT/images.tsv" || die "record the image digests"
k -n "$NS" logs deploy/gateway --tail=300 >"$OUT/gateway.log" 2>&1
k -n "$CNS" logs deploy/control-api --tail=300 >"$OUT/control-api.log" 2>&1
jq -n --arg commit "$(git rev-parse HEAD)" --arg tenant "$TENANT" --arg model "$MODEL" --argjson n "$N" --argjson c "$C" \
  --arg from "$FROM" --arg to "$TO" --arg prefix "$RID_PREFIX" --argjson pv "$PRICE_VERSION" --arg stub "$STUB_URI" \
  --arg settle "$SETTLE_AFTER" --argjson caught "$caught" --arg accept "$ACCEPT_NOT_CAUGHT_UP" --argjson smoke "$smoke" '
  {commit: $commit, clean: true, tenant: $tenant, model: $model, n: $n, c: $c, window_from: $from, window_to: $to,
   request_id_prefix: $prefix, price_version: $pv, stub_uri: $stub, settle_after: $settle, smoke_tries: $smoke,
   caught_up_at_launch: $caught, accept_not_caught_up: ($accept | split(",") | map(select(. != "")))}' \
  >"$OUT/settings.json" || die "record the settings"

step "14. score"
python3 hack/billing-e2e-kind/score.py "$OUT" | tee -a "$LOG"
rc=${PIPESTATUS[0]}
log "record: $OUT"
exit "$rc"
