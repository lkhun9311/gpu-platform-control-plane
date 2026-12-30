#!/usr/bin/env bash
# Follows requests from an API key to a final invoice on a kind cluster that runs config/platform-metered.
# It refuses any other cluster, because the price and the rate it seeds would bill the real tenants of a shared one.
#
#   bash hack/platform-metered/follow-request.sh CONTEXT OUT
#
# CONTEXT is the kube context, named on purpose, and OUT is a directory that must not exist yet.
# Through the control API it creates a tenant and issues a key, sends REQUESTS streamed chat completions with that key
# through the gateway's Service, waits until the control API has read every replica's ledger past the window's end, runs
# billing once for that window, and writes what each hop holds into OUT.
# hack/billing-e2e-kind/score.py then judges OUT: every request the client sent must have one ledger row on a replica,
# the same entry in the control API's copy and one invoice line with the client's own token counts, and the invoice
# must be final with exactly the amount those tokens cost at the seeded price.
# The scorer and the client's load are the billing rehearsal's own files, so the two cannot judge differently.
#
# Whatever is missing is a failure: no invoice, an invoice that is not final, a replica that was not read, a file that
# could not be written.
# Exit 0 only when the scorer says PASS and verdict.json says so too, 1 when the chain was followed and is wrong, and 2
# when the check could not be made, which is no result and never a pass.
#
# What it puts on the cluster besides the tenant and the key:
#   - the namespace load-ns with a GPUQuotaPolicy and a CPU stub engine, which stand in for a tenant's own objects.
#     They carry the label of $OWN, and it applies nothing when an object of these names is there without it;
#   - a price version and an exchange rate in billing's database, when it has none, marked as a rehearsal's;
#   - a client namespace of its own, which it deletes when it ends.
#
#   REQUESTS=4 CONCURRENCY=2   the load; each request has its own id and prompt length
#   STUB_IMAGE=...             the engine image, which the kind script builds as benchharness:platform-metered
#   SETTLE_AFTER_S=10          how long billing waits after the window before it treats it as settled
#   CAUGHT_UP_WAIT=180         how long the control API may take to read every replica
#   LEDGER_WAIT=120            how long the replicas' ledgers may take to stop moving after the load
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd) || exit 2
REPO=$(cd "$HERE/../.." && pwd) || exit 2

KCTX=${1:-}
OUT=${2:-}
REQUESTS=${REQUESTS:-4}
CONCURRENCY=${CONCURRENCY:-2}
STUB_IMAGE=${STUB_IMAGE:-benchharness:platform-metered}
SETTLE_AFTER_S=${SETTLE_AFTER_S:-10}
CAUGHT_UP_WAIT=${CAUGHT_UP_WAIT:-180}
READY_WAIT=${READY_WAIT:-300}
LEDGER_WAIT=${LEDGER_WAIT:-120}
LEDGER_POLL=${LEDGER_POLL:-5}
NS=gpu-platform-control-plane-system
CNS=control-api
BNS=billing
SERVING_NS=load-ns
TENANT=load
TENANT_NAME="Platform check"
# The label of the objects this check applies, so that a second run knows its own and never replaces a tenant's.
OWN=platform.lkhun9311.github.io/stand-in
MODEL=qwen2.5-3b-instruct
STUB_URI="stub://profile?tokens=32&ttft-ms=5&itl-ms=2&usage=request"
# A rehearsal price and rate, chosen so a few requests come to an amount above zero; neither is a list or market figure.
PRICE_VERSION=1
PRICE_IN=3.000000
PRICE_OUT=15.000000
KRW_PER_USD=1400.000000

refuse() { echo "follow-request: $*" >&2; exit 2; }
[ $# = 2 ] && [ -n "$KCTX" ] && [ -n "$OUT" ] || refuse "usage: follow-request.sh CONTEXT OUT"
[[ $REQUESTS =~ ^[0-9]+$ ]] && [ "$REQUESTS" -ge 1 ] && [ "$REQUESTS" -le 1000 ] || refuse "REQUESTS must be a whole number from 1 to 1000, got '$REQUESTS'"
[[ $CONCURRENCY =~ ^[0-9]+$ ]] && [ "$CONCURRENCY" -ge 1 ] && [ "$CONCURRENCY" -le "$REQUESTS" ] ||
  refuse "CONCURRENCY must be a whole number from 1 to REQUESTS, got '$CONCURRENCY'"
for v in SETTLE_AFTER_S CAUGHT_UP_WAIT READY_WAIT LEDGER_WAIT LEDGER_POLL; do
  [[ ${!v} =~ ^[0-9]+$ ]] || refuse "$v must be a whole number of seconds, got '${!v}'"
done
for tool in kubectl jq python3 base64 tar git; do
  command -v "$tool" >/dev/null || refuse "missing $tool"
done
[ ! -e "$OUT" ] || refuse "$OUT exists; a record is never written over another"
LOAD_SH=$(cat "$REPO/hack/billing-e2e-kind/load.sh") && [ -n "$LOAD_SH" ] || refuse "cannot read hack/billing-e2e-kind/load.sh, the client's load"
[ -f "$REPO/hack/billing-e2e-kind/score.py" ] || refuse "hack/billing-e2e-kind/score.py, the judge, is missing"
# The record holds the tenant's usage, so nobody else on this host reads it.
umask 077
mkdir -p "$OUT" || refuse "cannot create $OUT"
OUT=$(cd "$OUT" && pwd) || exit 2
LOG=$OUT/log.txt
WORK=$(mktemp -d) || refuse "no scratch directory"
chmod 700 "$WORK"
RUN_ID=$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')
CLIENT_NS=platform-check-$RUN_ID
PREFIX=platform-check-$RUN_ID
OWN_NS=""

now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
step() { echo "== $* ($(date -u +%H:%M:%S))" | tee -a "$LOG"; }
# Every call to the cluster names its context and gives up after a bound, so a dead API cannot hold the check.
k() { kubectl --context "$KCTX" --request-timeout=60s "$@"; }
# kwait is for the calls that wait with a --timeout of their own, which a shorter request bound would cut.
kwait() { kubectl --context "$KCTX" "$@"; }
cleanup() {
  rm -rf "$WORK"
  if [ -n "$OWN_NS" ]; then
    k delete namespace "$OWN_NS" --wait=false >>"$LOG" 2>&1 || log "could not delete namespace $OWN_NS; delete it by hand"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# no_result WHAT: the check could not be made.
# It writes the reason where a reader of the record looks first, and what the cluster looked like.
no_result() {
  log "NO RESULT: $*"
  printf '%s\n' "$*" >"$OUT/no-result.txt"
  { k get pods -A -o wide; k -n "$CNS" logs deploy/control-api --tail=200; k -n "$BNS" logs -l app=billing-rate --tail=200; } >"$OUT/failure-cluster.txt" 2>&1
  exit 2
}
# until_true SECONDS COMMAND...: whether the command succeeded within that time.
until_true() {
  local end=$((SECONDS + $1))
  shift
  while ((SECONDS < end)); do
    "$@" && return 0
    sleep 2
  done
  return 1
}

step "1. what the cluster runs"
{
  echo "commit=$(git -C "$REPO" rev-parse HEAD 2>/dev/null)"
  echo "context=$KCTX run_id=$RUN_ID requests=$REQUESTS concurrency=$CONCURRENCY"
  echo "engine=CPU stub ($STUB_URI), no GPU"
} >"$OUT/provenance.txt"
# kind writes each node's providerID as kind://, whatever the context is called.
nodes=$(k get nodes -o json 2>>"$LOG" | jq -r '[.items[].spec.providerID // "" | startswith("kind://")] | if length > 0 and all then "kind" else "other" end' 2>>"$LOG") ||
  no_result "cannot list the nodes, so what kind of cluster this is is unknown"
[ "$nodes" = kind ] || no_result "the cluster is not a kind cluster; this check seeds a made-up price and rate, so nothing was applied"
REPLICAS=$(k -n "$NS" get statefulset gateway -o jsonpath='{.spec.replicas}' 2>>"$LOG") && [[ $REPLICAS =~ ^[1-9][0-9]*$ ]] ||
  no_result "the cluster has no gateway StatefulSet with replicas in $NS, so it does not run the metered platform"
# The usage token and the administrator are read from the Secrets the install made, and never written to the record.
USAGE_TOKEN=$(k -n "$NS" get secret gateway-usage-token -o jsonpath='{.data.token}' 2>>"$LOG" | base64 -d 2>>"$LOG") && [ -n "$USAGE_TOKEN" ] ||
  no_result "cannot read the usage token from $NS/gateway-usage-token"
acct=$(k -n "$CNS" get secret control-api-config -o jsonpath='{.data.application\.yaml}' 2>>"$LOG" | base64 -d 2>>"$LOG" |
  python3 -I -c 'import sys, yaml
u = [x for x in yaml.safe_load(sys.stdin)["control-api"]["users"] if x["role"] == "ADMIN"][0]
print(u["name"] + "\t" + u["password"].removeprefix("{noop}"))' 2>>"$LOG") || no_result "cannot read the administrator from $CNS/control-api-config"
ADMIN=$(cut -f1 <<<"$acct")
ADMIN_PW=$(cut -f2 <<<"$acct")
[ -n "$ADMIN" ] && [ -n "$ADMIN_PW" ] || no_result "the control API's configuration names no administrator with a password"
ADMIN_B64=$(printf '%s:%s' "$ADMIN" "$ADMIN_PW" | base64 -w0)
API=http://control-api.$CNS.svc:8080
GW=http://gateway.$NS.svc:8080/v1/chat/completions
SOURCES=""
for ((i = 0; i < REPLICAS; i++)); do SOURCES+="${SOURCES:+,}'gateway-$i'"; done
replica_host() { echo "gateway-$1.gateway-replicas.$NS.svc"; }
log "the gateway runs $REPLICAS replicas"

step "2. the client Pod"
k create namespace "$CLIENT_NS" >>"$LOG" 2>&1 || no_result "could not create the client namespace $CLIENT_NS"
OWN_NS=$CLIENT_NS
# A bare Pod is refused until the fresh namespace's default ServiceAccount exists.
sa_exists() { k -n "$CLIENT_NS" get serviceaccount default >/dev/null 2>&1; }
until_true 60 sa_exists || no_result "the client namespace got no default ServiceAccount"
# The client is a Pod in the cluster, so no port of the platform has to be opened to the host.
k -n "$CLIENT_NS" run client --image=busybox:1.37.0 --restart=Never -- sleep 86400 >>"$LOG" 2>&1 || no_result "could not start the client Pod"
kwait -n "$CLIENT_NS" wait --for=condition=Ready pod/client --timeout="${READY_WAIT}s" >>"$LOG" 2>&1 || no_result "the client Pod did not get ready"
cx() { k -n "$CLIENT_NS" exec client -- "$@"; }
# wget_as AUTHORIZATION WGET-ARGS...: wget in the client Pod with that Authorization header.
# The header goes in on stdin: an argument of kubectl exec is in this host's process list and in the request URL, which an audit log keeps.
wget_as() {
  local auth=$1
  shift
  # shellcheck disable=SC2016 # expanded in the Pod
  printf 'Authorization: %s\n' "$auth" | k -n "$CLIENT_NS" exec -i client -- sh -c 'IFS= read -r h && exec wget --header "$h" "$@"' wget "$@"
}
# api METHOD PATH [BODY]: the control API as the administrator; busybox wget exits non-zero on a status of 400 or more.
api() {
  if [ "$1" = POST ]; then
    wget_as "Basic $ADMIN_B64" -q -O - -T 30 --header 'Content-Type: application/json' --post-data "${3:-}" "$API$2"
  else
    wget_as "Basic $ADMIN_B64" -q -O - -T 30 "$API$2"
  fi
}
cpsql() { k -n "$CNS" exec deploy/postgres -- psql -U control_api -d control_api -v ON_ERROR_STOP=1 -tAc "$1"; }
bpsql() { k -n "$BNS" exec deploy/billing-postgres -- psql -U billing -d billing -v ON_ERROR_STOP=1 -tAc "$1"; }
api_ready() { cx wget -q -O /dev/null -T 5 "$API/actuator/health/readiness" 2>>"$LOG"; }
until_true 120 api_ready || no_result "the control API does not answer its readiness path"

step "3. the tenant, through the control API"
tenant_exists() { api GET "/api/v1/tenants/$TENANT" >/dev/null 2>>"$LOG"; }
if ! tenant_exists; then
  api POST /api/v1/tenants "{\"id\":\"$TENANT\",\"displayName\":\"$TENANT_NAME\"}" >>"$LOG" 2>&1 || no_result "the control API did not create the tenant $TENANT"
  tenant_exists || no_result "the tenant $TENANT cannot be read back after it was created"
fi
# A tenant of that name that this check did not create gets no key from it.
[ "$(api GET "/api/v1/tenants/$TENANT" 2>>"$LOG" | jq -r '.displayName' 2>>"$LOG")" = "$TENANT_NAME" ] ||
  no_result "the control API's tenant $TENANT is not the one this check creates; no key was issued"
step "4. the tenant's policy and a stub engine"
# foreign FILTER: the listed objects that FILTER selects and this check did not make.
foreign() {
  jq -r --arg own "$OWN" --arg ns "$SERVING_NS" --arg t "$TENANT" \
    '.items[] | select('"$1"') | select(.metadata.labels[$own] != "platform-check") | .kind + "/" + .metadata.name'
}
taken=$(k get namespaces,gpuquotapolicies.platform.lkhun9311.github.io -o json 2>>"$LOG" |
  foreign '(.kind == "Namespace" and .metadata.name == $ns) or
    (.kind == "GPUQuotaPolicy" and (.metadata.name == $t + "-quota" or .spec.tenant == $t or .spec.targetNamespace == $ns))' 2>>"$LOG") ||
  no_result "cannot list the namespaces and policies, so what is already there is unknown"
engines=$(k -n "$SERVING_NS" get inferencedeployments.platform.lkhun9311.github.io -o json 2>>"$LOG" | foreign '.metadata.name == "qwen-billing"' 2>>"$LOG") ||
  no_result "cannot list the engines of $SERVING_NS, so what is already there is unknown"
[ -z "$taken$engines" ] || no_result "the cluster already has $(tr '\n' ' ' <<<"$taken $engines")and this check did not make it; nothing was applied"
k apply -f - >>"$LOG" 2>&1 <<EOF || no_result "could not apply the tenant's namespace, policy and engine"
apiVersion: v1
kind: Namespace
metadata: {name: $SERVING_NS, labels: {$OWN: platform-check}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $TENANT-quota, labels: {$OWN: platform-check}}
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
metadata: {name: qwen-billing, namespace: $SERVING_NS, labels: {$OWN: platform-check}}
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
EOF
engine_exists() { k -n "$SERVING_NS" get deploy qwen-billing >/dev/null 2>&1; }
until_true 120 engine_exists || no_result "the operator made no Deployment for the stub engine"
kwait -n "$SERVING_NS" rollout status deploy/qwen-billing --timeout="${READY_WAIT}s" >>"$LOG" 2>&1 || no_result "the stub engine did not get ready"

# The key is issued last, when the tenant it is for is known to be the check's own.
KEY=$(api POST "/api/v1/tenants/$TENANT/keys" '{"scopes":["inference"]}' 2>>"$LOG" | jq -r '.secret // empty' 2>>"$LOG") && [ -n "$KEY" ] ||
  no_result "the control API issued no key for $TENANT"

step "5. billing's schema, a price and a rate"
# job_from_cronjob NAME JQ: a Job built from the CronJob's own template, so the run uses the Pod spec Git holds.
# backoffLimit 0 makes the first attempt's exit the Job's result, so a retry cannot turn one failure into a pass.
job_from_cronjob() {
  k -n "$BNS" create job "$1" --from=cronjob/billing-rate --dry-run=client -o json 2>>"$LOG" |
    jq ".spec.backoffLimit = 0 | $2" 2>>"$LOG" | k apply -f - >>"$LOG" 2>&1
}
# wait_job NAME SECONDS: prints succeeded/failed once either is set, or the last reading at the timeout.
wait_job() {
  local end=$((SECONDS + $2)) s=""
  while ((SECONDS < end)); do
    s=$(k -n "$BNS" get job "$1" -o jsonpath='{.status.succeeded}/{.status.failed}' 2>>"$LOG") || s=""
    case $s in 1/* | */[1-9]*) break ;; esac
    sleep 3
  done
  echo "$s"
}
# Billing migrates its schema when it starts, so one start with rating off makes the tables the price goes into.
mapfile -t migrations < <(for m in "$REPO"/services/billing/src/main/resources/db/migration/V*__*.sql; do
  [ -e "$m" ] || continue
  v=${m##*/V}
  printf '%s\n' "${v%%__*}"
done)
[ "${#migrations[@]}" -gt 0 ] || no_result "the tree holds no billing migration to wait for"
versions=$(printf "'%s'," "${migrations[@]}")
migrated() { [ "$(bpsql "SELECT count(*) FROM flyway_schema_history WHERE success AND version IN (${versions%,})" 2>>"$LOG")" = "${#migrations[@]}" ]; }
if ! migrated; then
  job_from_cronjob "migrate-$RUN_ID" '(.spec.template.spec.containers[0].env |= map(if .name == "BILLING_RUN_ENABLED" then .value = "false" else . end))' ||
    no_result "could not start billing once to migrate its schema"
  until_true "$READY_WAIT" migrated || no_result "billing's migrations did not all succeed: expected versions ${migrations[*]}"
  log "billing's schema is migrated; the Job ended as $(wait_job "migrate-$RUN_ID" 60) (succeeded/failed)"
fi
RATE_DATE=$(date -u -d yesterday +%Y-%m-%d)
priced=$(bpsql "SELECT count(*) FROM token_prices WHERE version = $PRICE_VERSION AND model = '$MODEL'" 2>>"$LOG") || no_result "cannot read billing's prices"
if [ "$priced" = 0 ]; then
  bpsql "BEGIN;
INSERT INTO token_price_versions (version, description) VALUES ($PRICE_VERSION, 'platform check price, not a list price') ON CONFLICT DO NOTHING;
INSERT INTO token_prices (version, model, input_usd_per_mtok, output_usd_per_mtok) VALUES ($PRICE_VERSION, '$MODEL', $PRICE_IN, $PRICE_OUT);
COMMIT;" >>"$LOG" 2>&1 || no_result "could not seed the price"
elif [ "$priced" != 1 ]; then
  no_result "billing answered '$priced' for the price of $MODEL at version $PRICE_VERSION"
fi
rated=$(bpsql "SELECT count(*) FROM fx_rates WHERE version = 1 AND rate_date = DATE '$RATE_DATE'" 2>>"$LOG") || no_result "cannot read billing's rates"
if [ "$rated" = 0 ]; then
  bpsql "INSERT INTO fx_rates (base, quote, rate_date, version, krw_per_usd, source, source_date)
  VALUES ('USD', 'KRW', DATE '$RATE_DATE', 1, $KRW_PER_USD, 'platform check fixed rate, not a market rate', DATE '$RATE_DATE')" >>"$LOG" 2>&1 ||
    no_result "could not seed the exchange rate"
elif [ "$rated" != 1 ]; then
  no_result "billing answered '$rated' for the rate of $RATE_DATE"
fi

step "6. every replica serves the key"
# chat URL: one streamed request; it is outside the window, so it is on no invoice of this check.
chat() {
  wget_as "Bearer $KEY" -q -O /dev/null -T 10 --header 'Content-Type: application/json' \
    --post-data "{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" "$1" 2>>"$LOG"
}
# Each replica reads the key Secret by itself, so one that serves says nothing about the next.
for ((i = 0; i < REPLICAS; i++)); do
  until_true 120 chat "http://$(replica_host "$i"):8080/v1/chat/completions" || no_result "the replica gateway-$i did not serve the issued key"
done
until_true 60 chat "$GW" || no_result "the gateway's Service did not serve the issued key"

step "7. the window: $REQUESTS requests at concurrency $CONCURRENCY"
# The window opens two whole seconds from now, so nothing sent before it ended inside it.
FROM_S=$(($(date +%s) + 2))
while [ "$(date +%s)" -le "$FROM_S" ]; do sleep 1; done
FROM=$(date -u -d "@$FROM_S" +%Y-%m-%dT%H:%M:%SZ)
# load.sh takes the key as its fifth argument, which the Pod's shell puts there from stdin.
# shellcheck disable=SC2016 # expanded in the Pod
printf '%s\n' "$KEY" | timeout 900 kubectl --context "$KCTX" -n "$CLIENT_NS" exec -i client -- sh -c \
  'IFS= read -r key; s=$1 out=$2 n=$3 c=$4 prefix=$5; shift 5; exec sh -c "$s" load "$out" "$n" "$c" "$prefix" "$key" "$@"' \
  with-key "$LOAD_SH" /work/check "$REQUESTS" "$CONCURRENCY" "$PREFIX" "$MODEL" "$GW" 0 0 0 >>"$LOG" 2>&1 || log "the load command exited non-zero; what the client wrote is still scored"
mkdir -p "$OUT/client-raw/out" || no_result "cannot create the client's directory"
cx tar cf - -C /work/check . 2>>"$LOG" | tar xf - -C "$OUT/client-raw/out" 2>>"$LOG"
case "${PIPESTATUS[*]}" in "0 0") ;; *) no_result "could not copy the client's files out of its Pod" ;; esac
# ledger_page REPLICA AFTER: one page of that replica's ledger, read at the replica's own address.
ledger_page() {
  wget_as "Bearer $USAGE_TOKEN" -q -O - -T 10 "http://$(replica_host "$1"):8081/usage/records?after=$2&limit=5000" 2>>"$LOG"
}
# ledger_marks: the highest sequence of every replica, in order; it fails when any replica does not answer.
ledger_marks() {
  local i m all=""
  for ((i = 0; i < REPLICAS; i++)); do
    m=$(ledger_page "$i" 0 | jq -er '.maxSeq') || return 1
    all+="$m "
  done
  echo "$all"
}
settled=""
prev=""
end=$((SECONDS + LEDGER_WAIT))
while ((SECONDS < end)); do
  cur=$(ledger_marks) || cur=""
  if [ -n "$cur" ] && [ "$cur" = "$prev" ]; then settled=$cur; break; fi
  prev=$cur
  sleep "$LEDGER_POLL"
done
[ -n "$settled" ] || no_result "the replicas' ledgers did not all answer and stop moving within ${LEDGER_WAIT}s"
TO_S=$(($(date +%s) + 2))
while [ "$(date +%s)" -le "$TO_S" ]; do sleep 1; done
TO=$(date -u -d "@$TO_S" +%Y-%m-%dT%H:%M:%SZ)
log "the ledgers settled at sequences $settled; window [$FROM, $TO)"
# Every row of every replica, one per line, with the replica it was read from.
: >"$OUT/gateway-records.jsonl"
for ((i = 0; i < REPLICAS; i++)); do
  after=0
  while :; do
    ledger_page "$i" "$after" >"$WORK/page.json" || no_result "could not read the ledger of gateway-$i"
    jq -c --arg r "gateway-$i" --arg t "$TENANT" '.records[] | select(.tenant == $t) | . + {replica: $r}' "$WORK/page.json" >>"$OUT/gateway-records.jsonl" || no_result "the ledger page of gateway-$i is not what a gateway writes"
    last=$(jq -r '.records[-1].seq // empty' "$WORK/page.json") || no_result "the ledger page of gateway-$i has no sequence"
    [ -n "$last" ] || break
    after=$last
  done
done

step "8. the control API reads every replica past the window's end"
CAUGHT=false
caught() { [ "$(cpsql "SELECT count(*) FROM ingest_cursors WHERE source IN ($SOURCES) AND caught_up_at >= TIMESTAMPTZ '$TO'" 2>>"$LOG")" = "$REPLICAS" ]; }
until_true "$CAUGHT_UP_WAIT" caught && CAUGHT=true
log "the control API is caught up on all $REPLICAS replicas through $TO: $CAUGHT"

step "9. billing rates the window"
while [ "$(date +%s)" -le $((TO_S + SETTLE_AFTER_S + 1)) ]; do sleep 1; done
JOB=rate-$RUN_ID
job_from_cronjob "$JOB" "(.spec.template.spec.containers[0].args = [\"--from=$FROM\", \"--to=$TO\", \"--tenant=$TENANT\"])
  | (.spec.template.spec.containers[0].env += [{\"name\": \"BILLING_SETTLE_AFTER\", \"value\": \"${SETTLE_AFTER_S}s\"}])" ||
  no_result "could not start billing's Job for the window"
st=$(wait_job "$JOB" 600)
log "the rating Job ended as $st (succeeded/failed)"
k -n "$BNS" logs "job/$JOB" >"$OUT/$JOB.log" 2>&1 || log "could not read the rating Job's log"
jq -n --arg s "$st" '($s | split("/")) as $p | {succeeded: (($p[0] // "") | if . == "" then 0 else tonumber end),
  failed: (($p[1] // "") | if . == "" then 0 else tonumber end)}' >"$OUT/job.json" || no_result "could not record the Job's state"

step "10. what each hop holds"
W="tenant_id = '$TENANT' AND window_from = TIMESTAMPTZ '$FROM' AND window_to = TIMESTAMPTZ '$TO'"
# keep FILE COMMAND...: one answer into the record; a query that fails leaves no file, and the scorer fails on that.
keep() {
  local file=$OUT/$1
  shift
  "$@" >"$file.part" 2>>"$LOG" && mv "$file.part" "$file" || { rm -f "$file.part"; log "could not read $(basename "$file")"; }
}
# No invoice is written as null, so that an empty file can only mean that the answer was lost.
keep invoice.json bpsql "SELECT coalesce((SELECT row_to_json(i) FROM invoices i WHERE $W), 'null')"
keep invoice-lines.json bpsql "SELECT coalesce(json_agg(l ORDER BY entry_id), '[]') FROM invoice_lines l WHERE $W"
keep reconciliations.json bpsql "SELECT coalesce(json_agg(r ORDER BY id), '[]') FROM invoice_reconciliations r WHERE $W"
keep prices.json bpsql "SELECT coalesce(json_agg(p), '[]') FROM token_prices p"
keep fx.json bpsql "SELECT row_to_json(f) FROM fx_rates f WHERE version = 1 AND rate_date = DATE '$RATE_DATE'"
keep control-api-ledger.json cpsql "SELECT coalesce(json_agg(u ORDER BY ended_at), '[]') FROM (SELECT source, entry_id, request_id, tenant_id, model,
  outcome, cut_short, accuracy, input_tokens, output_tokens, ended_at FROM usage_ledger WHERE tenant_id = '$TENANT') u"
keep ingest-cursors.json cpsql "SELECT coalesce(json_agg(c ORDER BY source), '[]') FROM ingest_cursors c"
keep ingest-gaps.json cpsql "SELECT coalesce(json_agg(g ORDER BY source, from_at), '[]') FROM ingest_gaps g"
k get pods -A -o json 2>>"$LOG" | jq -r '.items[] | .metadata as $m | .status.containerStatuses[]? | [$m.namespace, $m.name, .image, .imageID] | @tsv' \
  >"$OUT/images.tsv" 2>>"$LOG" || log "could not record the images"
dirty=$(git -C "$REPO" status --porcelain -- cmd internal api config services hack/platform-metered hack/billing-e2e-kind 2>>"$LOG") || dirty=unknown
jq -n --arg commit "$(git -C "$REPO" rev-parse HEAD 2>/dev/null)" --argjson clean "$([ -z "$dirty" ] && echo true || echo false)" \
  --arg tenant "$TENANT" --arg model "$MODEL" --argjson n "$REQUESTS" --argjson c "$CONCURRENCY" --arg from "$FROM" --arg to "$TO" \
  --arg prefix "$PREFIX" --argjson pv "$PRICE_VERSION" --arg stub "CPU stub ($STUB_URI), no GPU" --arg settle "${SETTLE_AFTER_S}s" \
  --argjson caught "$CAUGHT" --argjson replicas "$REPLICAS" --arg context "$KCTX" '
  {commit: $commit, clean: $clean, tenant: $tenant, model: $model, n: $n, c: $c, window_from: $from, window_to: $to,
   request_id_prefix: $prefix, price_version: $pv, stub_uri: $stub, settle_after: $settle, caught_up_at_launch: $caught,
   accept_not_caught_up: [], cell: "baseline", target: "kind", replicas: $replicas,
   setup_line: ("- The metered platform of config/platform-metered on " + $context + ", " + ($replicas | tostring)
     + " gateway replicas with a ledger each; engine: " + $stub + "."),
   not_shown_line: "- A GPU engine, a real tokenizer, more than one tenant, model, window or price version, or Argo CD doing the install."}' \
  >"$OUT/settings.json" || no_result "could not record the settings"

step "11. the verdict"
python3 -I -B "$REPO/hack/billing-e2e-kind/score.py" "$OUT" | tee -a "$LOG"
rc=${PIPESTATUS[0]}
# The scorer's exit is not taken alone: a verdict that was not written, or is anything but PASS, is not a pass.
verdict=$(jq -er '.verdict' "$OUT/verdict.json" 2>>"$LOG") || verdict=""
invoice_final=$(jq -er 'if type == "object" then (.final == true and .status == "RECONCILED") else false end' "$OUT/invoice.json" 2>>"$LOG") || invoice_final=false
if [ "$rc" = 0 ] && [ "$verdict" = PASS ] && [ "$invoice_final" = true ]; then
  log "PASS: $REQUESTS requests of $TENANT are on a final invoice with the exact amount; record: $OUT"
  exit 0
fi
log "FAIL: the scorer exited $rc with the verdict '${verdict:-none}', and the invoice is final and reconciled: $invoice_final; record: $OUT"
exit 1
