# shellcheck shell=bash disable=SC2153,SC2154,SC2034
# The cells of hack/meter-replicas/rehearse-kind.sh.
# hack/billing-e2e-kind.sh sources it once its stack serves, so k, cx, api, cell_open, dump_ledger, rate, die and the
# cleanup are that script's.
# It judges nothing: hack/meter-replicas/score.py reads what it leaves.
STS=gateway
HEADLESS=gateway-replicas
METER_C=8
BEFORE_S=15
AFTER_S=15
# How long the load may run at most, so a cell that hangs ends.
MOST_S=600
METER_LOAD=$(cat hack/meter-replicas/load.sh) || die "read hack/meter-replicas/load.sh"
LOAD_PID=""

# until_true WHAT SECONDS COMMAND...: whether the command succeeded in time.
until_true() {
  local what=$1 end=$((SECONDS + $2))
  shift 2
  while ((SECONDS < end)); do
    "$@" && return 0
    sleep 1
  done
  log "timed out waiting for $what"
  return 1
}
clock() { date +%s.%N; }
sources() { api GET /api/v1/usage/sources; }
# control_api_reads REPLICAS: points the control API at that many replicas and restarts it.
control_api_reads() {
  python3 -I - "$WORK/application.yaml" "$WORK/replicated.yaml" "$1" "http://{replica}.$HEADLESS.$NS.svc:8081" <<'PY' || return 1
import sys
import yaml
src, out, replicas, url = sys.argv[1:]
c = yaml.safe_load(open(src, encoding="utf-8"))
usage = c["control-api"]["usage"]
usage.pop("sources", None)
usage["replicated-sources"] = [{"name": "gateway", "replicas": int(replicas), "url": url, "token-file": "/etc/usage-token/token"}]
yaml.safe_dump(c, open(out, "w", encoding="utf-8"))
PY
  k -n "$CNS" create secret generic control-api-config --from-file=application.yaml="$WORK/replicated.yaml" \
    --from-file=jwks.json="$WORK/jwks.json" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || return 1
  run k -n "$CNS" rollout restart deploy/control-api && run k -n "$CNS" rollout status deploy/control-api --timeout=300s || return 1
  # The rollout is over while the old Pod still stops, and a request sent to it then is refused.
  until_true "the old control API to go" 120 control_api_pods 1
}
control_api_pods() { [ "$(k -n "$CNS" get pods -l app=control-api -o json 2>>"$LOG" | jq '.items | length')" = "$1" ]; }
control_api_answers() { sources >/dev/null 2>>"$LOG"; }
marks() { cpsql "SELECT coalesce(json_object_agg(source, caught_up_at), '{}') FROM ingest_cursors" 2>>"$LOG"; }
# control_api_down and control_api_up record the marks at both ends, which shows that nothing was read in between.
control_api_down() {
  run k -n "$CNS" scale deploy/control-api --replicas=0 || return 1
  until_true "the control API to stop" 120 control_api_pods 0 || return 1
  fact down_at "$(clock)"
  fact marks_down "$(marks)"
}
control_api_up() {
  fact marks_up "$(marks)"
  fact up_at "$(clock)"
  run k -n "$CNS" scale deploy/control-api --replicas=1 || return 1
  run k -n "$CNS" rollout status deploy/control-api --timeout=300s && until_true "the control API to answer" 60 control_api_answers
}
# replicas: each gateway Pod with what tells a restarted, a replaced and a re-volumed one apart.
replicas() {
  local pods claims
  pods=$(k -n "$NS" get pods -l "$GW_SEL" -o json 2>>"$LOG") && claims=$(k -n "$NS" get pvc -o json 2>>"$LOG") || return 1
  jq -cn --argjson p "$pods" --argjson c "$claims" '
    ($c.items | map({key: .metadata.name, value: .metadata.uid}) | from_entries) as $claim |
    [$p.items[] | {name: .metadata.name, uid: .metadata.uid, claim: $claim["usage-" + .metadata.name],
      restarts: (.status.containerStatuses[0].restartCount // 0), ready: (.status.containerStatuses[0].ready // false)}] | sort_by(.name)'
}
# all_ready N: exactly N replicas run, and each answers its readiness probe.
all_ready() { replicas | jq -e --argjson n "$1" 'length == $n and all(.[]; .ready)' >/dev/null; }
restarted() { replicas | jq -e --arg p "$1" --argjson n "$2" 'any(.[]; .name == $p and .ready and .restarts > $n)' >/dev/null; }
claim_uid() { k -n "$NS" get pvc "usage-$1" -o jsonpath='{.metadata.uid}' --ignore-not-found 2>>"$LOG"; }
claim_replaced() { [ "$(claim_uid "$1")" != "$2" ]; }

load_lines() { cx sh -c "cat /work/$CELL/worker.* 2>/dev/null | wc -l"; }
load_runs() { [ "$(load_lines 2>>"$LOG")" -ge $((METER_C * 2)) ]; }
load_start() {
  kubectl --context "$KCTX" -n "$CLIENT_NS" exec client -- sh -c "$METER_LOAD" load "/work/$CELL" "$METER_C" "$CPREFIX" "$LOAD_KEY" \
    "$LONG_MODEL" "$GW" "$(($(date +%s) + MOST_S))" >>"$LOG" 2>&1 &
  LOAD_PID=$!
  until_true "the load" 60 load_runs
}
load_stop() {
  cx touch "/work/$CELL/stop" 2>>"$LOG" || log "could not stop the load"
  wait "$LOAD_PID" || log "the load ended with an error"
  LOAD_PID=""
  cx sh -c "cat /work/$CELL/worker.* /work/$CELL/done" >"$CD/client.jsonl" 2>>"$LOG" || log "could not read the client's records"
}
caught_up() { sources 2>>"$LOG" | jq -e --argjson to "$TO_S" '
  [.[] | select(.holdsInvoices)] | length > 0 and all(.[]; .caughtUp != null and ((.caughtUp | sub("\\.[0-9]+"; "") | sub("\\+00:00$"; "Z") | fromdateiso8601) >= $to))' >/dev/null; }
query() { echo "from=$(jq -rn --arg t "$1" '$t | @uri')&to=$(jq -rn --arg t "$2" '$t | @uri')"; }
# keep DIR: the invoice, its lines and decisions, the control API's copy and its gaps, as they stand.
keep() {
  local d=$CD/$1 W="tenant_id = '$TENANT' AND window_from = TIMESTAMPTZ '$FROM' AND window_to = TIMESTAMPTZ '$TO'"
  mkdir -p "$d"
  bpsql "SELECT coalesce((SELECT row_to_json(i) FROM invoices i WHERE $W), 'null')" >"$d/invoice.json" 2>>"$LOG" || log "could not read the invoice"
  bpsql "SELECT coalesce(json_agg(l ORDER BY entry_id), '[]') FROM invoice_lines l WHERE $W" >"$d/lines.json" 2>>"$LOG" || log "could not read the lines"
  # Every invoice of the tenant that has a line of this window's rows, so a row on two invoices shows.
  bpsql "SELECT coalesce(json_agg(l), '[]') FROM (SELECT entry_id, window_from, window_to FROM invoice_lines WHERE tenant_id = '$TENANT'
    AND ended_at >= TIMESTAMPTZ '$FROM' AND ended_at < TIMESTAMPTZ '$TO') l" >"$d/all-lines.json" 2>>"$LOG" || log "could not read every line"
  cpsql "SELECT coalesce(json_agg(u ORDER BY ended_at), '[]') FROM (SELECT source, entry_id, request_id, outcome, accuracy, input_tokens, output_tokens,
    ended_at FROM usage_ledger WHERE tenant_id = '$TENANT' AND ended_at >= TIMESTAMPTZ '$FROM' AND ended_at < TIMESTAMPTZ '$TO') u" >"$d/copy.json" 2>>"$LOG" ||
    log "could not read the control API's copy"
  api GET "/api/v1/tenants/$TENANT/usage/gaps?$(query "$FROM" "$TO")" >"$d/gaps.json" 2>>"$LOG" || log "could not read the gaps"
  sources >"$d/sources.json" 2>>"$LOG" || log "could not read the sources"
}
# settle: an administrator accepts every gap of the window as it is, which adds nothing to the invoice.
settle() {
  local g body
  while read -r g; do
    body=$(jq -c --arg from "$FROM" --arg to "$TO" '{source, gapKey: .key, from: $from, to: $to, adjustment: "0", unit: "USD", reason: "rehearsal: accepted as recorded"}' <<<"$g")
    api POST "/api/v1/tenants/$TENANT/usage/settlements" "$body" >>"$LOG" 2>&1 || log "could not settle $g"
  done < <(api GET "/api/v1/tenants/$TENANT/usage/gaps?$(query "$FROM" "$TO")" 2>>"$LOG" | jq -c '.[]')
}

fault_begin() { fact before "$(replicas)"; fact begin "$(clock)"; }
fault_end() { fact end "$(clock)"; fact after "$(replicas)"; }
delete_with_a_second() { run k -n "$NS" delete pod "$1" --grace-period=1 --wait=true --timeout=60s; }

fault_steady() { fault_begin; sleep 10; fault_end; }
fault_after() { fault_steady; }
fault_kill() {
  local n
  fact target '"gateway-1"'
  fault_begin
  n=$(jq '.before[] | select(.name == "gateway-1") | .restarts' "$CD/fault.json")
  kill_container gateway-1 "$NS" >>"$LOG" || return 1
  until_true "gateway-1 to come back" 330 restarted gateway-1 "$n" || return 1
  fault_end
}
fault_replace() {
  fact target '"gateway-1"'
  fault_begin
  delete_with_a_second gateway-1 && until_true "three replicas" 240 all_ready 3 || return 1
  fault_end
}
fault_volume_lost() {
  local claim
  fact target '"gateway-2"'
  control_api_down || return 1
  # Long enough that the replica records requests which the control API cannot have read.
  sleep 10
  fault_begin
  claim=$(claim_uid gateway-2)
  # The claim stays until no Pod uses it, and a Pod made before it is gone would wait for it for good.
  run k -n "$NS" delete pvc usage-gateway-2 --wait=false || return 1
  delete_with_a_second gateway-2
  until_true "the old volume to go" 120 claim_replaced gateway-2 "$claim" || return 1
  [ -n "$(claim_uid gateway-2)" ] || run k -n "$NS" delete pod gateway-2 --ignore-not-found --wait=false
  until_true "three replicas" 300 all_ready 3 || return 1
  fault_end
  control_api_up
}
fault_roll() {
  control_api_down || return 1
  fault_begin
  run k -n "$NS" rollout restart "sts/$STS" && run k -n "$NS" rollout status "sts/$STS" --timeout=600s &&
    until_true "three replicas" 120 all_ready 3 || return 1
  fault_end
  sleep "$AFTER_S"
  control_api_up
}
fault_scale_down() {
  fact target '"gateway-2"'
  # The configuration is lowered while the third replica still serves, so the control API has to find it by its name.
  control_api_reads 2 || return 1
  fact lowered_at "$(clock)"
  sleep 15
  fact sources_lowered "$(sources)"
  control_api_down || return 1
  sleep 10
  fault_begin
  run k -n "$NS" scale "sts/$STS" --replicas=2 && until_true "two replicas" 240 all_ready 2 || return 1
  fault_end
  STOPPED_AT=$(date -u +%Y-%m-%dT%H:%M:%SZ -d '+1 second')
  control_api_up
}

one_cell() {
  local name=$1 n=3 i
  cell_open "$name" 0 "$METER_C" "$LONG_MODEL" 0 0
  load_start || return 1
  sleep "$BEFORE_S"
  "fault_${name//-/_}" || { log "$name: the fault did not complete"; return 1; }
  sleep "$AFTER_S"
  load_stop
  case $name in scale-down | after) n=2 ;; esac
  # The rows of the last requests are written a moment after their answers.
  sleep 3
  TO_S=$(($(date +%s) + 2))
  while [ "$(date +%s)" -le "$TO_S" ]; do sleep 1; done
  TO=$(date -u -d "@$TO_S" +%Y-%m-%dT%H:%M:%SZ)
  jq -n --arg cell "$name" --arg from "$FROM" --arg to "$TO" --arg prefix "$CPREFIX" --argjson n "$n" --argjson c "$METER_C" \
    '{cell: $cell, from: $from, to: $to, prefix: $prefix, replicas: [range($n) | "gateway-\(.)"], workers: $c}' >"$CD/rep.json"
  for ((i = 0; i < n; i++)); do
    LEDGER=http://$STS-$i.$HEADLESS.$NS.svc:8081
    dump_ledger "$CD/ledger-$STS-$i.jsonl" || log "could not read the ledger of $STS-$i"
  done
  # A removed replica never catches up, and that is what its cell is about.
  [ "$name" = scale-down ] || until_true "every replica to be read past the window" 180 caught_up
  rate "mr-$RUN_ID-$name-1"
  keep first
  if [ "$name" = scale-down ]; then
    while [ "$(date +%s)" -le "$(date -d "$STOPPED_AT" +%s)" ]; do sleep 1; done
    api POST /api/v1/usage/sources/gateway-2/retire "{\"stoppedAt\":\"$STOPPED_AT\",\"reason\":\"rehearsal: scaled to two\"}" >>"$LOG" 2>&1 ||
      log "could not retire gateway-2"
    until_true "the remaining replicas to be read past the window" 180 caught_up
  fi
  # A lost volume's invoice is left open, because that is what its cell has to show.
  if [ "$name" != volume-lost ] && [ "$(jq '.final // false' "$CD/first/invoice.json" 2>>"$LOG")" != true ]; then
    settle
    rate "mr-$RUN_ID-$name-2"
  fi
  keep last
}

step "m1. Redis, the metered replicas, and the control API pointed at each of them"
# The gateway refuses to start on a Redis that saves to disk, because one that restores old data can lose reservations.
k -n "$NS" create deployment gateway-redis --image=redis:7.4.7-alpine --port=6379 -- redis-server --save "" --appendonly no >>"$LOG" 2>&1 || die "redis"
run k -n "$NS" expose deployment gateway-redis --port=6379 || die "redis service"
run k -n "$NS" rollout status deploy/gateway-redis --timeout=240s || die "redis rollout"
k -n "$NS" create secret generic gateway-usage-token --from-literal=token="$USAGE_TOKEN" >>"$LOG" 2>&1 || die "usage token"
# The single gateway goes first: its Pods carry the replicas' labels, so they would take requests behind the same Service.
run k -n "$NS" delete deployment gateway --wait=true --timeout=120s || die "delete the single gateway"
until_true "the single gateway to stop" 120 all_ready 0 || die "the single gateway did not stop"
SINGLE_STOPPED=$(date -u +%Y-%m-%dT%H:%M:%SZ -d '+1 second')
run k -n "$NS" delete service gateway-usage "$READ_SVC" || die "delete the single gateway's usage Services"
kubectl kustomize config/gateway-ha-metered >"$WORK/metered.yaml" 2>>"$LOG" || die "render the metered profile"
sed -i "s#image: pinned-on-deploy-branch\\.invalid/gpu-platform-gateway@.*#image: gateway:$TAG#" "$WORK/metered.yaml"
grep -q "image: gateway:$TAG\$" "$WORK/metered.yaml" || die "name the built gateway image"
run k apply --server-side --force-conflicts -f "$WORK/metered.yaml" || die "metered profile"
until_true "three replicas" 300 all_ready 3 || {
  # die records the single gateway's log, which is gone by now.
  k -n "$NS" logs -l app.kubernetes.io/name=gateway --prefix --tail=20 >>"$LOG" 2>&1
  die "the metered replicas did not get ready"
}
control_api_reads 3 || die "point the control API at the replicas"
until_true "the control API to answer" 60 control_api_answers || die "the control API does not answer"
# The single gateway is a source the configuration no longer names, so it holds every invoice until it is retired.
api POST /api/v1/usage/sources/gateway/retire "{\"stoppedAt\":\"$SINGLE_STOPPED\",\"reason\":\"replaced by the replicas\"}" >>"$LOG" 2>&1 ||
  die "retire the single gateway"
TO_S=$(date +%s)
until_true "each replica to be read once" 120 caught_up || die "the control API did not read every replica"
until_true "the metered gateway to serve" 60 chat || die "the metered gateway does not serve"

step "m2. the cells: $METER_CELLS"
mkdir -p "$OUT/cells"
for cell in $METER_CELLS; do
  # What a broken cell left is still scored, and the cells after it would run on a stack nobody vouches for.
  one_cell "$cell" || { log "$cell ended early, so no further cell runs"; break; }
done
if [ -n "$LOAD_PID" ]; then
  kill "$LOAD_PID" 2>/dev/null
fi
k -n "$NS" logs -l "$GW_SEL" --prefix --tail=200 >"$OUT/gateway.log" 2>&1
k -n "$CNS" logs deploy/control-api --tail=400 >"$OUT/control-api.log" 2>&1
k get pods,pvc -A -o wide >"$OUT/objects.txt" 2>&1
log "record: $OUT"
