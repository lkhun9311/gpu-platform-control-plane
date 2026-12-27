#!/usr/bin/env bash
# Does the committed collector configuration keep a credential, a prompt and generated text out of the real store, and
# does it keep the lines that explain a request?
#
# It runs the two pinned images of config/incident-logs in Docker, on a network of their own, over container log files
# written here in the kubelet's layout, and reads the store back.
# No cluster is made, so it can run beside a rehearsal; it takes under a minute once the images are pulled.
#
# Usage: hack/incident-logs-store-check.sh   (KUSTOMIZE overrides the tool)
set -euo pipefail
cd "$(dirname "$0")/.."
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}
RUN=incident-logs-check-$$
WORK=$(mktemp -d)
cleanup() {
  docker rm -f "$RUN-store" "$RUN-collector" >/dev/null 2>&1 || true
  docker network rm "$RUN" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

rendered=$("$KUSTOMIZE" build config/incident-logs)
image() { grep -oE "image: $1@sha256:[0-9a-f]{64}" <<<"$rendered" | sed 's/image: //'; }
STORE_IMG=$(image victoriametrics/victoria-logs)
COLLECTOR_IMG=$(image otel/opentelemetry-collector-k8s)

NOW=$(date -u +%Y-%m-%dT%H:%M:%S.000000000Z)
# put DIR LINE...: one container's log file, in the CRI format the kubelet writes.
put() {
  local d="$WORK/pods/$1"
  shift
  mkdir -p "$d"
  printf "$NOW stderr F %s\n" "$@" >"$d/0.log"
}
IDS='"request_id":"r1","entry_id":"e1","trace_id":"0af7651916cd43dd8448eb211c80319c","tenant":"team-a"'
put sys_gateway-1_0a1b2c3d-0000-4000-8000-000000000001/gateway \
  "{\"ts\":\"x\",\"level\":\"info\",\"msg\":\"request accepted\",$IDS}" \
  "{\"ts\":\"x\",\"level\":\"error\",\"msg\":\"failed with Bearer PLANTED-CREDENTIAL\",\"error\":\"key gpk_PLANTED-CREDENTIAL\",\"stacktrace\":\"PLANTED-PROMPT\",\"messages\":[{\"content\":\"PLANTED-PROMPT\"}],$IDS}" \
  "panic: PLANTED-PROMPT" \
  "{\"ts\":\"x\",\"level\":\"info\",\"msg\":\"request finished\",\"status\":200,\"forwarded\":true,\"cut_short\":\"upstream\",\"service\":\"forged\",$IDS}"
put serving_llm-1_0a1b2c3d-0000-4000-8000-000000000001/engine \
  "INFO Received request r1: prompt: 'PLANTED-PROMPT', params: ..." \
  "INFO generated PLANTED-ANSWER" \
  "INFO Shutting down PLANTED-ANSWER"
put sys_other-1_0a1b2c3d-0000-4000-8000-000000000001/other "this container is not collected PLANTED-PROMPT"
# The controls below prove that the check can fail: the planted text is in the files, and the store is asked for all.
grep -rq PLANTED-CREDENTIAL "$WORK/pods" && grep -rq PLANTED-ANSWER "$WORK/pods"

docker network create "$RUN" >/dev/null
docker run -d --name "$RUN-store" --network "$RUN" --network-alias log-store -p 127.0.0.1::9428 "$STORE_IMG" \
  -storageDataPath=/tmp/data -retentionPeriod=7d -retention.maxDiskSpaceUsageBytes=2GiB >/dev/null
docker run -d --name "$RUN-collector" --network "$RUN" --user 0 --tmpfs /state \
  -v "$WORK/pods:/var/log/pods:ro" -v "$PWD/config/incident-logs/collector-config.yaml:/conf/config.yaml:ro" \
  "$COLLECTOR_IMG" --config=/conf/config.yaml >/dev/null
URL=http://$(docker port "$RUN-store" 9428/tcp | head -1)

stored=""
for _ in $(seq 40); do
  stored=$(curl -sS "$URL/select/logsql/query" --data-urlencode 'query=*' 2>/dev/null || true)
  [ "$(grep -c . <<<"$stored")" -ge 7 ] && break
  sleep 1
done
fail() {
  echo "FAIL: $*" >&2
  echo "$stored" >&2
  docker logs --tail 15 "$RUN-collector" >&2
  exit 1
}
[ "$(grep -c . <<<"$stored")" -eq 7 ] || fail "want 7 stored lines"
if grep -q PLANTED <<<"$stored"; then fail "planted text reached the store"; fi
if grep -q forged <<<"$stored"; then fail "a line named its own service"; fi
grep -q 'the process started, stopped or died' <<<"$stored" || fail "the engine's stop was not kept"
[ "$(grep -c '\[masked\]' <<<"$stored")" -eq 1 ] || fail "the masked line is not there"

report=$(go run ./cmd/platformctl incident -request-id r1 -logs-url "$URL")
grep -q 'cut short by: upstream' <<<"$report" || fail "the command did not explain the request: $report"
grep -q '^charged: unknown' <<<"$report" || fail "with no ledger the verdict must be unknown: $report"
echo "ok: 7 lines stored, no planted text among them, and the command explains the request from the store"
