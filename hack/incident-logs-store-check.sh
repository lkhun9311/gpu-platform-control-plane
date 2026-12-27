#!/usr/bin/env bash
# Do the committed collector configuration and the store's access rules hold?
#   content   no credential, prompt or generated text reaches the store, and the lines that explain a request do
#   origin    only the platform's own Pods can store a request, a tenant or an entry; an engine stores four fixed facts
#   volume    a line repeated within ten seconds is stored once
#   access    the reader's token only reads, the collector's only writes, and no token opens nothing
#   refusal   the init container refuses where egress is open and passes where it is blocked
#
# It runs the three pinned images of config/incident-logs in Docker, on a network of their own, over container log files
# written here in the kubelet's layout, and reads the store back.
# No cluster is made, so it can run beside a rehearsal; it takes about a minute once the images are pulled.
#
# Usage: hack/incident-logs-store-check.sh   (KUSTOMIZE overrides the tool)
set -euo pipefail
cd "$(dirname "$0")/.."
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}
RUN=incident-logs-check-$$
WORK=$(mktemp -d)
cleanup() {
  docker rm -f "$RUN-access" "$RUN-store" "$RUN-collector" >/dev/null 2>&1 || true
  docker network rm "$RUN" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

rendered=$("$KUSTOMIZE" build config/incident-logs)
image() { grep -oE "image: $1@sha256:[0-9a-f]{64}" <<<"$rendered" | sed 's/image: //'; }
STORE_IMG=$(image victoriametrics/victoria-logs)
COLLECTOR_IMG=$(image otel/opentelemetry-collector-k8s)
ACCESS_IMG=$(image victoriametrics/vmauth | sort -u)
grep -A3 'tolerations:' <<<"$rendered" | grep -q 'key: nvidia.com/gpu' || { echo "FAIL: the collector does not tolerate the GPU nodes' taint" >&2; exit 1; }
WRITER=writer-$RANDOM$RANDOM READER=reader-$RANDOM$RANDOM

echo "nameserver 192.0.2.1" >"$WORK/resolv.conf"
NOW=$(date -u +%Y-%m-%dT%H:%M:%S.000000000Z)
# put DIR LINE...: one container's log file, in the CRI format the kubelet writes.
put() {
  local d="$WORK/pods/$1"
  shift
  mkdir -p "$d"
  printf "$NOW stderr F %s\n" "$@" >"$d/0.log"
}
IDS='"request_id":"r1","entry_id":"e1","trace_id":"0af7651916cd43dd8448eb211c80319c","tenant":"team-a"'
U=0a1b2c3d-0000-4000-8000-000000000001
P=gpu-platform-control-plane-system
FINISH="\"msg\":\"request finished\",\"status\":401,\"forwarded\":false"
put ${P}_gateway-1_$U/gateway \
  "{\"ts\":\"x\",\"level\":\"info\",\"msg\":\"request accepted\",$IDS}" \
  "{\"ts\":\"x\",\"level\":\"error\",\"msg\":\"failed with Bearer PLANTED-CREDENTIAL\",\"error\":\"key gpk_PLANTED-CREDENTIAL\",\"stacktrace\":\"PLANTED-PROMPT\",\"messages\":[{\"content\":\"PLANTED-PROMPT\"}],$IDS}" \
  "panic: PLANTED-PROMPT" \
  "{\"ts\":\"x\",\"level\":\"info\",\"msg\":\"request finished\",\"status\":200,\"forwarded\":true,\"cut_short\":\"upstream\",\"service\":\"PLANTED-SERVICE\",$IDS}"
# An engine: plain text, a line in the gateway's own format, JSON with text under msg, and one fact many times.
ENGINE_SAYS=("INFO Received request r1: prompt: 'PLANTED-PROMPT', params: ..." "INFO generated PLANTED-ANSWER"
  "INFO Shutting down PLANTED-ANSWER" "{\"msg\":\"PLANTED-PROMPT\",\"tenant\":\"PLANTED-TENANT\"}"
  "{\"service\":\"gateway\",\"namespace\":\"$P\",\"request_id\":\"r1\",\"entry_id\":\"PLANTED-ENTRY\",$FINISH}")
for _ in $(seq 500); do ENGINE_SAYS+=("CUDA out of memory PLANTED-ANSWER"); done
put serving_llm-1_$U/server "${ENGINE_SAYS[@]}"
# The same engine named like the gateway, once in the gateway's namespace and once with the gateway's container name.
put ${P}_gateway-llm-1_$U/server "${ENGINE_SAYS[@]:3:2}"
put serving_gateway-1_$U/gateway "${ENGINE_SAYS[@]:3:2}"
REFUSED=()
for i in $(seq 200); do REFUSED+=("{\"level\":\"INFO\",\"msg\":\"a REST request was refused: PLANTED-ISSUER-$i\",\"request_id\":\"q$i\"}"); done
put control-api_control-api-1_$U/control-api "${REFUSED[@]}"
put sys_other-1_$U/other "this container is not collected PLANTED-PROMPT"
# The controls below prove that the check can fail: the planted text is in the files, and the store is asked for all.
grep -rq PLANTED-CREDENTIAL "$WORK/pods" && grep -rq PLANTED-ANSWER "$WORK/pods"

docker network create "$RUN" >/dev/null
docker run -d --name "$RUN-access" --network "$RUN" --network-alias log-store -p 127.0.0.1::9428 \
  -e WRITER_TOKEN="$WRITER" -e READER_TOKEN="$READER" -v "$PWD/config/incident-logs/store-access.yaml:/conf/store-access.yaml:ro" \
  "$ACCESS_IMG" -auth.config=/conf/store-access.yaml -httpListenAddr=:9428 -httpInternalListenAddr=127.0.0.1:8427 >/dev/null
# In the network of the container in front, as in the Pod, so the store's loopback address is the same one.
docker run -d --name "$RUN-store" --network "container:$RUN-access" "$STORE_IMG" -storageDataPath=/tmp/data \
  -retentionPeriod=7d -retention.maxDiskSpaceUsageBytes=2GiB -httpListenAddr=127.0.0.1:9429 >/dev/null
docker run -d --name "$RUN-collector" --network "$RUN" --user 0 --tmpfs /state -e LOG_STORE_TOKEN="$WRITER" \
  -v "$WORK/pods:/var/log/pods:ro" -v "$PWD/config/incident-logs/collector-config.yaml:/conf/config.yaml:ro" \
  "$COLLECTOR_IMG" --config=/conf/config.yaml >/dev/null
URL=http://$(docker port "$RUN-access" 9428/tcp | head -1)

# Seven records: four of the gateway, the engine's stop and out of memory, and the refused calls as one.
# A record that is stored twice, by two intervals of the collector, is one here as it is in the command.
WANT=7
read_store() {
  curl -sS -H "Authorization: Bearer $READER" "$URL/select/logsql/query" --data-urlencode 'query=*' 2>/dev/null |
    jq -cS 'del(._stream_id)' 2>/dev/null | sort -u
}
stored=""
for _ in $(seq 60); do
  stored=$(read_store || true)
  [ "$(grep -c . <<<"$stored")" -ge "$WANT" ] && break
  sleep 1
done
# Longer than the collector holds a repeated line, so a record that must not be there has had its time to arrive.
sleep 12
stored=$(read_store)
fail() {
  echo "FAIL: $*" >&2
  echo "$stored" >&2
  docker logs --tail 15 "$RUN-collector" >&2
  exit 1
}
[ "$(grep -c . <<<"$stored")" -eq "$WANT" ] || fail "want $WANT different stored lines"
if grep -q PLANTED <<<"$stored"; then fail "planted text reached the store"; fi
[ "$(jq -r 'select(.request_id or .entry_id or .tenant) | .service + "@" + .namespace' <<<"$stored" | sort -u)" = "gateway@$P" ] ||
  fail "something other than the gateway names a request, an entry or a tenant"
[ "$(jq -r 'select(.service == "engine") | ._msg' <<<"$stored" | sort)" = "the engine's own output says: out of memory
the engine's own output says: stop" ] || fail "an engine's lines are not the two facts it stated"
# The planted engine said one thing 500 times and the control API refused 200 calls, and two intervals can each store one.
total=$(curl -sS -H "Authorization: Bearer $READER" "$URL/select/logsql/query" --data-urlencode 'query=*' | grep -c .)
[ "$total" -le $((WANT + 3)) ] || fail "$total lines are stored for $WANT different ones"
[ "$(grep -c '\[masked\]' <<<"$stored")" -eq 1 ] || fail "the masked line is not there"

# code TOKEN PATH [BODY]: the HTTP status the store's port gives.
code() { curl -sS -o /dev/null -w '%{http_code}' ${1:+-H "Authorization: Bearer $1"} "$URL$2" ${3:+--data-binary "$3"}; }
Q='/select/logsql/query?query=*&limit=1'
OTLP=/insert/opentelemetry/v1/logs
[ "$(code "$READER" "$Q")" = 200 ] || fail "the reader's token does not read"
for c in "|$Q" "wrong|$Q" "$WRITER|$Q" "|$OTLP|x" "$READER|$OTLP|x" "$READER|/insert/jsonline|{}" "$WRITER|/insert/jsonline|{}" \
  "$READER|/delete/run_task?filter=*" "|/metrics" "|/flags"; do
  IFS='|' read -r token path body <<<"$c"
  got=$(code "$token" "$path" "$body")
  [[ $got =~ ^40[0-9]$ ]] || fail "$path answered $got to the token '${token%%-*}'"
done

# refusal NETWORK-ARGS...: what the init container says on that network.
refusal() {
  docker run --rm -e TRIES=4 -v "$PWD/config/incident-logs/require-network-policy.sh:/conf/r.sh:ro" --entrypoint sh "$@" "$ACCESS_IMG" /conf/r.sh 2>&1
}
if out=$(refusal --network "$RUN"); then fail "the init container started where egress is open: $out"; fi
grep -q 'does not enforce NetworkPolicy' <<<"$out" || fail "the refusal does not say why: $out"
out=$(refusal --network none -v "$WORK/resolv.conf:/etc/resolv.conf:ro") || fail "the init container refused where egress is blocked: $out"

printf '%s' "$READER" >"$WORK/reader"
report=$(go run ./cmd/platformctl incident -request-id r1 -logs-url "$URL" -logs-credentials "$WORK/reader")
grep -q 'cut short by: "upstream"' <<<"$report" || fail "the command did not explain the request: $report"
[ "$(grep -c '^handling ' <<<"$report")" -eq 1 ] || fail "want the gateway's one handling: $report"
grep -q '^charged: unknown' <<<"$report" || fail "with no ledger the verdict must be unknown: $report"
echo "ok: $WANT lines stored, no planted text and no request named by an engine among them; each token does its own part only;"
[ -z "${SHOW:-}" ] || echo "$stored"
echo "ok: the store refuses to start where egress is open; and the command explains the request from the store"
