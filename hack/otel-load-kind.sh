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
# Functions reached only through trap and wait_for look unused to shellcheck.
# shellcheck disable=SC2329
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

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
OUT=${OUT:-hack/otel-load-kind-$(date -u +%Y%m%dT%H%M%SZ)}
SYS=gpu-platform-control-plane-system
OTLP=http://otel-collector.tracing.svc:4317
USAGE_TOKEN=otel-load-usage-token
# Two tenants, each with its own namespace and model, so the comparison is per tenant and model and not only a total.
TENANTS="otel-a otel-b"
RUN_ID=$(python3 -c 'import secrets; print(secrets.token_hex(4))')
LOAD_TIMEOUT=${LOAD_TIMEOUT:-900}
JAEGER_WAIT=${JAEGER_WAIT:-120}

for tool in kind kubectl docker python3; do
  command -v "$tool" >/dev/null || { echo "ABORT: $tool not found" >&2; exit 1; }
done
python3 -c 'import yaml' 2>/dev/null || { echo "ABORT: python3 has no yaml module" >&2; exit 1; }
[ -x "$KUSTOMIZE" ] || { echo "ABORT: kustomize not found at $KUSTOMIZE; set KUSTOMIZE" >&2; exit 1; }
case "$N$C" in *[!0-9]*) echo "ABORT: N and C must be positive integers" >&2; exit 1 ;; esac
[ "$N" -ge 1 ] && [ "$C" -ge 1 ] || { echo "ABORT: N and C must be positive integers" >&2; exit 1; }
# The list is read whole before grep, because under pipefail grep -q's early exit can SIGPIPE kind and turn a match
# into a failed pipeline, which would read an existing cluster as absent.
if grep -qxF -- "$CLUSTER" <<<"$(kind get clusters)"; then
  echo "ABORT: a kind cluster named $CLUSTER exists; this run creates its own and will not reuse one" >&2
  exit 1
fi

mkdir -p "$OUT"
LOG=$OUT/run.log
WORK=$(mktemp -d)
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
log() { echo "$(now) $*" | tee -a "$LOG"; }
die() { log "ABORT: $*"; exit 1; }
k() { kubectl --context "$CTX" "$@"; }
CREATED=0
cleanup() {
  rm -rf "$WORK"
  if [ "$CREATED" = 1 ] && [ "$KEEP" != 1 ]; then
    log "deleting kind cluster $CLUSTER"
    ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "kind delete failed; delete $CLUSTER by hand"
  fi
}
trap cleanup EXIT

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
import sys, yaml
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
        spec["containers"].append({"name": "reader", "image": "busybox:1.37.0", "imagePullPolicy": "IfNotPresent",
            "command": ["sleep", "86400"], "volumeMounts": [{"name": "otel-out", "mountPath": "/otel-out"}]})
print(yaml.safe_dump_all(docs))' "$WORK/collector-config.yaml" "$WORK/collector-image"
}

{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_tracked_files=$(git status --porcelain --untracked-files=no -- cmd internal config hack/otel-load-kind.sh | wc -l)"
  echo "run_id=$RUN_ID"
  echo "n=$N c=$C export_interval_ms=$EXPORT_INTERVAL_MS"
  echo "stub=$STUB_URI"
  echo "tenants=$TENANTS"
} >"$OUT/provenance.txt"
cat "$OUT/provenance.txt" >>"$LOG"

log "== collector overlay, validated before any cluster exists"
"$KUSTOMIZE" build config/tracing-kind | collector_overlay >"$WORK/tracing.yaml" || die "collector overlay"
cp "$WORK/collector-config.yaml" "$OUT/collector-config.yaml"
# A config the collector rejects would otherwise surface only as a crash-looping Pod after the cluster is up.
docker run --rm -v "$WORK/collector-config.yaml:/conf/config.yaml:ro" "$(cat "$WORK/collector-image")" \
  validate --config=/conf/config.yaml >>"$LOG" 2>&1 || die "the collector refused the overlaid config"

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
  k create namespace "serving-$t" >>"$LOG" 2>&1 || die "namespace serving-$t"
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
done
for t in $TENANTS; do
  wait_for "the backend Deployment of $t" 120 k -n "serving-$t" get deploy "model-$t" >/dev/null ||
    die "the operator made no Deployment for $t"
  k -n "serving-$t" rollout status "deploy/model-$t" --timeout=300s >>"$LOG" 2>&1 || die "backend rollout for $t"
done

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
python3 - "$N" "$RUN_ID" "$TENANTS" >"$OUT/plan.tsv" <<'PY' || die "plan"
import secrets, sys
n, run, tenants = int(sys.argv[1]), sys.argv[2], sys.argv[3].split()
lengths = [4, 64, 400, 1600]
for i in range(n):
    t = tenants[i % len(tenants)]
    print("\t".join([str(i), secrets.token_hex(16), secrets.token_hex(8), t, "model-" + t,
                     "otel-load-%s-%d" % (run, i), str(lengths[(i // len(tenants)) % len(lengths)])]))
PY
# Each worker takes every C-th line and sends them one after another, so at most C requests are in flight.
# busybox wget is the client because the image is already in this run; -S puts the status line on stderr for both a
# success and a refusal, and its exit code is kept apart so a connection that never got a status is not read as one.
cat >"$WORK/run.sh" <<'SH'
#!/bin/sh
n_workers=$1
target=$2
mkdir -p /work/out
w=0
while [ "$w" -lt "$n_workers" ]; do
  awk -v w="$w" -v c="$n_workers" 'NR % c == w' /work/plan.tsv | while IFS="$(printf '\t')" read -r idx tid pid tenant model rid plen; do
    content=$(head -c "$plen" /dev/zero | tr '\0' x)
    body="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$content\"}],\"stream\":true,\"stream_options\":{\"include_usage\":true}}"
    wget -S -T 60 -O "/work/out/$idx.body" \
      --header "Authorization: Bearer $tenant-key" --header 'Content-Type: application/json' \
      --header "X-Request-Id: $rid" --header "traceparent: 00-$tid-$pid-01" \
      --post-data "$body" "$target" 2>"/work/out/$idx.hdr"
    echo "$idx $?" >>"/work/out/exit.$w"
  done &
  w=$((w + 1))
done
wait
touch /work/out/done
SH
k -n tracing exec -i loadclient -- sh -c 'mkdir -p /work && cat >/work/plan.tsv' <"$OUT/plan.tsv" || die "push the plan"
k -n tracing exec -i loadclient -- sh -c 'cat >/work/run.sh' <"$WORK/run.sh" || die "push the client"

log "== load: $N requests at concurrency $C from the client Pod"
LOAD_START=$(now)
timeout "$LOAD_TIMEOUT" kubectl --context "$CTX" -n tracing exec loadclient -- \
  sh /work/run.sh "$C" "http://gateway.$SYS.svc:8080/v1/chat/completions" >>"$LOG" 2>&1 ||
  log "the load command exited non-zero; what the client wrote is still read"
LOAD_END=$(now)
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
k -n tracing exec -i deploy/probe -- sh -c 'mkdir -p /jq && cat >/jq/ids' <"$WORK/ids" || die "push the trace ids"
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
k -n tracing exec -i deploy/probe -- sh -c 'cat >/jq/fetch.sh' <"$WORK/fetch.sh" || die "push the fetcher"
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
for idx, tid, pid, tenant, model, rid, plen in plan:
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
exit "$rc"
