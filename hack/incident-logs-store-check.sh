#!/usr/bin/env bash
# Do the committed collector configuration and the store's access rules hold?
#   content   no credential, prompt or generated text reaches the store, and the lines that explain a request do
#   origin    only the platform's own Pods can store a request, a tenant or an entry; an engine stores four fixed facts
#   volume    a line repeated within ten seconds is stored once, with how many it stands for
#   question  the command's queries narrow by tenant and by entry in the store itself, and name what was withheld or not shown
#   loss      the counts that platformctl log-check asks for name a hole in a gateway's numbers and an end nobody announced,
#             and nothing of a gateway that lost no line, also when its lines are stored twice
#   access    the reader's token only reads, the collector's only writes, and no token opens nothing
#   refusal   the init container passes only where one address answers and one does not, and the store's front does not
#             start with an empty token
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
  docker rm -f "$RUN-access" "$RUN-store" "$RUN-collector" "$RUN-dns" >/dev/null 2>&1 || true
  docker network rm "$RUN" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

rendered=$("$KUSTOMIZE" build config/incident-logs)
# The ports the store's own policy lets it reach.
egress_ports() { python3 -c 'import sys, yaml
print(*[p["port"] for d in yaml.safe_load_all(sys.stdin) if d["kind"] == "NetworkPolicy" and d["metadata"]["name"] == "log-store"
        for e in d["spec"]["egress"] for p in e["ports"]])' <<<"$rendered"; }
image() { grep -oE "image: $1@sha256:[0-9a-f]{64}" <<<"$rendered" | sed 's/image: //'; }
STORE_IMG=$(image victoriametrics/victoria-logs)
COLLECTOR_IMG=$(image otel/opentelemetry-collector-k8s)
ACCESS_IMG=$(image victoriametrics/vmauth | sort -u)
grep -A3 'tolerations:' <<<"$rendered" | grep -q 'key: nvidia.com/gpu' || { echo "FAIL: the collector does not tolerate the GPU nodes' taint" >&2; exit 1; }
[ "$(egress_ports)" = 9153 ] || { echo "FAIL: the store's policy must allow the one port its init container expects an answer on" >&2; exit 1; }
[ "$(grep -c 'retry_on_failure: {enabled: true, max_elapsed_time: 0s}' config/incident-logs/collector-config.yaml)" -eq 2 ] ||
  { echo "FAIL: a reader drops the lines that the collector's memory limit refused" >&2; exit 1; }
WRITER=writer-$RANDOM$RANDOM READER=reader-$RANDOM$RANDOM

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
  '{"level":"info","msg":"request lines withheld","tenant":"team-a","lines_left_out":7}' \
  "{\"level\":\"info\",\"msg\":\"request accepted\",\"request_id\":\"r1\",\"entry_id\":\"e2\",\"tenant\":\"team-b\"}" \
  "{\"ts\":\"x\",\"level\":\"info\",\"msg\":\"request finished\",\"status\":200,\"forwarded\":true,\"cut_short\":\"upstream\",\"service\":\"PLANTED-SERVICE\",$IDS}"
# More lines beside the request than the command shows.
BESIDE=60
NEXT=()
for i in $(seq $BESIDE); do NEXT+=("{\"level\":\"error\",\"msg\":\"a line beside the request, number $i\"}"); done
put ${P}_gateway-2_$U/gateway "${NEXT[@]}"
# Three gateways with numbered lines: one whole, one without its lines 21 to 27, and one that ends without a word.
# Their times are in the past, because a line is missed only once it is half a minute old.
numbered() {
  python3 -I - "$WORK/pods/${P}_$1_$U/gateway" "$2" "$3" "$4" "$5" <<'PY'
import datetime, json, os, sys
d, last, closed, lost, ends_ago = sys.argv[1], int(sys.argv[2]), sys.argv[3] == "closed", range(*map(int, sys.argv[4].split("-"))), int(sys.argv[5])
os.makedirs(d)
now = datetime.datetime.now(datetime.timezone.utc)
with open(d + "/0.log", "w") as f:
    for n in range(1, last + 1):
        at = now - datetime.timedelta(seconds=ends_ago + (last - n) * 5)
        msg = "request log opened" if n == 1 else "request log closed" if closed and n == last else "request log mark"
        if n not in lost:
            print(at.strftime("%Y-%m-%dT%H:%M:%S.%f000Z"), "stderr F", json.dumps({"level": "info", "msg": msg, "log_writer": d.split("_")[1], "line_no": n}), file=f)
PY
}
numbered gateway-whole 40 closed 0-0 60
# The kubelet rotated this one's file while no collector ran, so the older half has a time after its name.
WHOLE="$WORK/pods/${P}_gateway-whole_$U/gateway"
head -20 "$WHOLE/0.log" >"$WHOLE/0.log.20261229-004124" && sed -i 1,20d "$WHOLE/0.log"
numbered gateway-hole 40 closed 21-28 60
numbered gateway-gone 40 open 0-0 120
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
for i in $(seq 200); do REFUSED+=("{\"level\":\"WARN\",\"msg\":\"a valid token of https://PLANTED-ISSUER for subject PLANTED-$i is bound to no caller\"}"); done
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

# Six records of the gateway beside the ones above, the engine's stop and out of memory, and the control API's refused and
# unbound calls as one each.
# A record that is stored twice, by two intervals of the collector, is one here as it is in the command.
NUMBERED=$((40 + 33 + 40))
WANT=$((BESIDE + 10 + NUMBERED))
read_store() {
  curl -sS -H "Authorization: Bearer $READER" "$URL/select/logsql/query" --data-urlencode 'query=*' 2>/dev/null |
    jq -cS 'del(._stream_id, .log_count)' 2>/dev/null | sort -u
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
# The planted engine said one thing 500 times and the control API wrote 400 lines, and two intervals can each store one.
all=$(curl -sS -H "Authorization: Bearer $READER" "$URL/select/logsql/query" --data-urlencode 'query=*')
total=$(grep -c . <<<"$all")
[ "$total" -le $((WANT + 4)) ] || fail "$total lines are stored for $WANT different ones"
for c in "control-api 400" "engine 501"; do
  [ "$(jq -s --arg s "${c% *}" 'map(select(.service == $s) | .log_count | tonumber) | add' <<<"$all")" = "${c#* }" ] ||
    fail "the lines of ${c% *} do not say that they stand for ${c#* }"
done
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

# The front must not start on a token that is empty, as a Secret made by a command that failed holds.
for t in "|r" "w|" "|" "same|same"; do
  if out=$(timeout 20 docker run --rm -e WRITER_TOKEN="${t%|*}" -e READER_TOKEN="${t#*|}" \
    -v "$PWD/config/incident-logs/store-access.yaml:/c.yaml:ro" "$ACCESS_IMG" -auth.config=/c.yaml 2>&1); then rc=0; else rc=$?; fi
  # 124 is the timeout's own, so a front that kept running is not taken for one that refused.
  [[ $rc != 0 && $rc != 124 ]] || fail "the store's front started with the tokens '$t'"
  grep -q 'cannot load auth config' <<<"$out" || fail "the front did not refuse because of the tokens '$t': $out"
done

# A server that answers on the ports given, in the place of the cluster's DNS server.
dns() {
  docker rm -f "$RUN-dns" >/dev/null 2>&1 || true
  local listen="" p
  for p in "$@"; do listen+="nc -lk -p $p -e true & "; done
  docker run -d --name "$RUN-dns" --network "$RUN" --user 0 --entrypoint sh "$ACCESS_IMG" -c "$listen sleep 600" >/dev/null
  echo "nameserver $(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$RUN-dns")" >"$WORK/resolv.conf"
  sleep 1
}
# init WANT WORDS DOCKER-ARGS...: the init container starts the store or refuses, and says why.
init() {
  local want=$1 words=$2 got=starts out
  shift 2
  out=$(docker run --rm -e TRIES=4 -v "$PWD/config/incident-logs/require-network-policy.sh:/conf/r.sh:ro" \
    -v "$WORK/resolv.conf:/etc/resolv.conf:ro" --entrypoint /bin/sh "$@" "$ACCESS_IMG" /conf/r.sh 2>&1) || got=refuses
  [ "$got" = "$want" ] || fail "the init container $got, want $want: $out"
  grep -q "$words" <<<"$out" || fail "the init container does not say '$words': $out"
}
dns 9153 53
init refuses 'does not enforce NetworkPolicy' --network "$RUN"
dns 9153
init starts 'NetworkPolicy is enforced' --network "$RUN"
init refuses 'does not answer although' --network none
init refuses 'is not in this image' --network "$RUN" -e PATH=/nowhere
dns 53
init refuses 'does not answer although' --network "$RUN"

printf '%s' "$READER" >"$WORK/reader"
go build -o "$WORK/platformctl" ./cmd/platformctl
gaps() { "$WORK/platformctl" log-check -logs-url "$URL" -logs-credentials "$WORK/reader" -gateway-namespace "$P" -window 10m; }
lost_lines() {
  local out
  if out=$(gaps 2>"$WORK/gaps.err"); then fail "the lost lines were not found: $out"; fi
  [ "$(grep -c . <<<"$out")" -eq 2 ] || fail "want two gaps: $out $(cat "$WORK/gaps.err")"
  grep -q '^7 lines that gateway Pod "gateway-hole" wrote between' <<<"$out" || fail "the hole is not named: $out"
  grep -q '^gateway Pod "gateway-gone" has no stored line after' <<<"$out" || fail "the silent gateway is not named: $out"
}
lost_lines
# A new collector with no memory reads every file again, and lines stored twice must not fill a hole or make one.
docker restart "$RUN-collector" >/dev/null
for _ in $(seq 30); do
  twice=$(curl -sS -H "Authorization: Bearer $READER" "$URL/select/logsql/query" --data-urlencode 'query=line_no:* | stats count() n' | jq -r .n)
  [ "$twice" -ge $((2 * NUMBERED)) ] && break
  sleep 1
done
[ "$twice" -eq $((2 * NUMBERED)) ] || fail "$twice numbered lines are stored after the second reading, want each twice"
lost_lines
explain() { "$WORK/platformctl" incident -request-id - -gateway-namespace "$P" -logs-url "$URL" -logs-credentials "$WORK/reader" "$@" <<<r1; }
report=$(explain -tenant team-a)
grep -q 'cut short by: "upstream"' <<<"$report" || fail "the command did not explain the request: $report"
[ "$(grep -c '^handling ' <<<"$report")" -eq 1 ] || fail "want the first tenant's one handling: $report"
grep -q '^charged: unknown' <<<"$report" || fail "with no ledger the verdict must be unknown: $report"
grep -q 'left out .*withheld 7 lines of refused requests of tenant "team-a"' <<<"$report" || fail "the withheld lines are not named: $report"
grep -qE '40 of [0-9]+ lines are shown and [0-9]+ were left out' <<<"$report" || fail "the lines not shown are not counted: $report"
if grep -q team-b <<<"$report"; then fail "one tenant's answer names another: $report"; fi
report=$(explain -tenant team-b)
if grep -q withheld <<<"$report"; then fail "one tenant's answer names what was withheld of another: $report"; fi
[ "$(explain -entry-id e2 | grep -c '^handling "e2"')" -eq 1 ] || fail "one entry is not found by its ID"
report=$(explain)
grep -q '^charged: no verdict' <<<"$report" || fail "two tenants share the ID, so there is no verdict: $report"

echo "ok: $WANT lines stored, no planted text and no request named by an engine among them; each token does its own part only;"
[ -z "${SHOW:-}" ] || echo "$stored"
echo "ok: a hole in a gateway's numbers and a gateway that went silent are named, also with every line stored twice"
echo "ok: the store starts only where one address answers and one is blocked, and never on an empty token; and the command"
echo "    explains the request from the store, and names what was withheld and what is not shown"
