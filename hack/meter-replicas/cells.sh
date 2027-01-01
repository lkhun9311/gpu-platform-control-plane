# shellcheck shell=bash disable=SC2153,SC2154,SC2034
# The cells of hack/meter-replicas/rehearse-kind.sh, and on EKS those of hack/meter-replicas/run-eks.sh.
# hack/billing-e2e-kind.sh sources it once its stack serves, so k, cx, api, cell_open, dump_ledger, rate, die and the
# cleanup are that script's.
# It judges nothing: hack/meter-replicas/score.py reads what it leaves.
STS=gateway
HEADLESS=gateway-replicas
METER_C=8
BEFORE_S=15
AFTER_S=15
# How long a replica may take to come back on another node.
# Kubernetes takes a volume from a node that did not unmount it only after six minutes, so a shorter wait could end before
# the cluster has done all it does by itself.
MOVE_WAIT_S=600
WATCH_PID=""
CELL_PID=""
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
    ($c.items | map({key: .metadata.name, value: {claim: .metadata.uid, volume: .spec.volumeName}}) | from_entries) as $held |
    [$p.items[] | {name: .metadata.name, uid: .metadata.uid, node: .spec.nodeName} + ($held["usage-" + .metadata.name] // {}) + {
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
    "$LONG_MODEL" "$GW" "$(($(date +%s) + CELL_LIMIT))" >>"$LOG" 2>&1 &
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
  # Every line of the tenant whatever its time, so a row that a second invoice bills under another time shows.
  # The scorer takes those of this cell's rows.
  bpsql "SELECT coalesce(json_agg(l), '[]') FROM (SELECT entry_id, window_from, window_to FROM invoice_lines WHERE tenant_id = '$TENANT') l" >"$d/all-lines.json" 2>>"$LOG" || log "could not read every line"
  cpsql "SELECT coalesce(json_agg(u ORDER BY ended_at), '[]') FROM (SELECT source, entry_id, request_id, outcome, accuracy, input_tokens, output_tokens,
    ended_at FROM usage_ledger WHERE tenant_id = '$TENANT' AND ended_at >= TIMESTAMPTZ '$FROM' AND ended_at < TIMESTAMPTZ '$TO') u" >"$d/copy.json" 2>>"$LOG" ||
    log "could not read the control API's copy"
  # Every copied row of the tenant whatever its time, so a request whose row fell outside the window is not taken for one that was lost.
  cpsql "SELECT coalesce(json_agg(u), '[]') FROM (SELECT entry_id, request_id FROM usage_ledger WHERE tenant_id = '$TENANT') u" >"$d/all-copy.json" 2>>"$LOG" ||
    log "could not read every copied row"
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
# fault_end [REPLICAS]: the end of a fault, with the replicas as they are now or as a look has already shown them.
fault_end() { fact end "$(clock)"; fact after "${1:-$(replicas)}"; }
delete_with_a_second() { run k -n "$NS" delete pod "$1" --grace-period=1 --wait=true --timeout=60s; }

fault_steady() { fault_begin; sleep 10; fault_end; }
fault_after() { fault_steady; }
fault_kill() {
  local n
  fact target '"gateway-1"'
  # Where the harness has no node of its own, the Pod that sends the signal is ready before the fault begins.
  [ "$TARGET" = kind ] || killer_on "$(node_of gateway-1)" || return 1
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
node_of() { k -n "$NS" get pod "$1" -o jsonpath='{.spec.nodeName}' 2>>"$LOG"; }
# moved_look UID: says yes when three replicas are ready and gateway-1 is a new Pod, no when gateway-1 is not back, and others when only another replica is missing.
# It fails when the cluster could not be read, because that is not the same as a replica that is not there.
# What it saw is kept in look.json, so what follows is about the same replicas and not about those of a later read.
# The first look that saw the new Pod ready is kept in back.json, because the Pod may be unready again at the deadline.
moved_look() {
  local now
  now=$(replicas) && [ -n "$now" ] && printf '%s\n' "$now" >"$CD/look.json" || return 1
  [ -e "$CD/back.json" ] || ! jq -e --arg u "$1" 'any(.[]; .name == "gateway-1" and .uid != $u and .ready)' <<<"$now" >/dev/null 2>>"$LOG" ||
    printf '%s\n' "$now" >"$CD/back.json" || return 1
  jq -er --arg u "$1" 'if any(.[]; .name == "gateway-1" and .uid != $u and .ready) | not then "no"
    elif length == 3 and all(.[]; .ready) then "yes" else "others" end' <<<"$now" 2>>"$LOG"
}
# other_node_ready NODE: prints whether a node that is not NODE is Ready and takes Pods, and fails when the nodes could not be read.
other_node_ready() {
  local nodes
  nodes=$(k get nodes -o json 2>>"$LOG") && [ -n "$nodes" ] || return 1
  jq -r --arg n "$1" 'any(.items[]; .metadata.name != $n and (.spec.unschedulable | not) and
    any(.status.conditions[]; .type == "Ready" and .status == "True"))' <<<"$nodes" 2>>"$LOG"
}
# only_the_volume_held POD UID VOLUME SEEN CLOSED: prints whether nothing but its VOLUME kept the new POD, which the last look saw as SEEN, from a node other than CLOSED.
# That is so when the scheduler placed it and the volume is not attached to its node, because no container starts before that.
# With the volume attached something else kept it, such as its image or its probe.
# So did it when a container of it has started or was being set up, because the volume was there then, whatever its attachment says now.
# A Pod that was given the closed node was not sent to the other one at all.
# It is so too when every node the scheduler names was closed or refused for the volume and at least one for the volume.
# Any other reason, such as a full node, a taint or a spread rule, is not the move failing.
# It fails when nothing says so: the Pod could not be read, it is not SEEN, it is still the one with UID, or the scheduler has not decided on it.
# The Pod is read after the attachments, so it was there for the whole time between the look and them.
only_the_volume_held() {
  local pod held
  held=$(k get volumeattachments -o json 2>>"$LOG") || return 1
  pod=$(k -n "$NS" get pod "$1" --ignore-not-found -o json 2>>"$LOG") || return 1
  [ -n "$pod" ] && [ -n "$held" ] && [ -n "$3" ] && [ -n "$4" ] && [ -n "$5" ] || return 1
  jq -er --arg u "$2" --arg v "$3" --arg seen "$4" --arg closed "$5" --argjson held "$held" '
    def started: any(.status.initContainerStatuses[]?, .status.containerStatuses[]?;
      (.restartCount // 0) > 0 or any(.state, .lastState; .running != null or .terminated != null) or
      (.state.waiting.reason // "ContainerCreating" | . != "ContainerCreating" and . != "PodInitializing")) or
      any(.status.conditions[]?; .type == "PodReadyToStartContainers" and .status == "True");
    def reasons: (.message // "") | (capture("nodes are available: (?<r>[^.]*)").r // "") | split(", ");
    .spec.nodeName as $on | started as $ran | if .metadata.uid == $u or .metadata.uid != $seen then error("not the Pod that was seen") else [.status.conditions[]? | select(.type == "PodScheduled")] end |
    if length == 0 then error("not decided on") else .[0] end |
    (if $ran then false elif .status == "True" then $on | . != null and . != $closed and (. as $n | any($held.items[]; .spec.source.persistentVolumeName == $v and .spec.nodeName == $n and .status.attached == true) | not)
      else reasons | any(.[]; test("volume"; "i")) and
      all(.[]; test("^[0-9]+ node\\(s\\) (were unschedulable|had volume node affinity conflict|didn.t match PersistentVolume.s node affinity)$")) end) |
    tostring' <<<"$pod" 2>>"$LOG"
}
# up_cs: hundredths of a second since the machine started, which no clock change moves.
up_cs() {
  local up
  read -r up _ </proc/uptime
  echo "${up/./}"
}
# The closed node is written down before it is closed, so whatever ends the cell the runner can open it again.
reopen_node() {
  [ -s "$OUT/closed-node" ] || return 0
  run k uncordon "$(cat "$OUT/closed-node")" && rm -f "$OUT/closed-node"
}
# fault_move is `replace` with the replica's own node closed, so the new Pod and its volume have to go to the other one.
fault_move() {
  local node uid volume look other held asked waited seen began
  fact target '"gateway-1"'
  node=$(node_of gateway-1) && [ -n "$node" ] || return 1
  printf '%s\n' "$node" >"$OUT/closed-node"
  run k cordon "$node" || return 1
  fact closed "\"$node\""
  fault_begin
  # Without the old Pod's own UID any gateway-1 would look like the new one, so nothing is deleted.
  uid=$(jq -er '.before[] | select(.name == "gateway-1") | .uid' "$CD/fault.json" 2>>"$LOG") && [ -n "$uid" ] ||
    { log "gateway-1 could not be read before its deletion"; return 1; }
  volume=$(jq -r '.before[] | select(.name == "gateway-1") | .volume // ""' "$CD/fault.json" 2>>"$LOG")
  # Not waited for here, because a Pod that does not go is one of the ways in which a replica does not come back.
  run k -n "$NS" delete pod gateway-1 --grace-period=1 --wait=false || return 1
  fact deletion_asked "$(clock)"
  asked=$(up_cs)
  while :; do
    # The time is taken before the look, so the last look is one that began at the deadline or after it.
    look=late
    began=$(clock)
    waited=$(($(up_cs) - asked))
    [ "$waited" -ge $((MOVE_WAIT_S * 100)) ] || look=early
    case $look:$(moved_look "$uid" || echo unread) in
      *:yes) look=yes && break ;;
      late:no) look=no && [ ! -e "$CD/back.json" ] || look=again
        break ;;
      late:others) look=others && break ;;
      late:*) look=unread && break ;;
    esac
    sleep 1
  done
  if [ "$look" != yes ]; then
    log "gateway-1 on another node after $MOVE_WAIT_S s: $look"
    # Only a look that worked may say that the replica was not there; without one the cell has no result.
    # A replica that came back while another one is missing did move, so what it showed is kept although the cell has no result.
    if [ "$look" = no ]; then
      fact last_look "$began"
      fact waited_s "$((waited / 100)).$(printf %02d $((waited % 100)))"
      other=$(other_node_ready "$node") && fact other_ready "$other"
      seen=$(jq -r '.[] | select(.name == "gateway-1") | .uid' "$CD/look.json" 2>>"$LOG")
      held=$(only_the_volume_held gateway-1 "$uid" "$volume" "$seen" "$node") && fact only_volume_held "$held"
      fact returned false
    elif [ "$look" = others ]; then
      fault_end "$(cat "$CD/look.json")"
    elif [ "$look" = again ]; then
      # It was ready within the time and is not any more, so neither "came back" nor "never came back" is what happened to the cell.
      fault_end "$(cat "$CD/back.json")"
    fi
    k -n "$NS" describe pod gateway-1 >"$CD/not-back.txt" 2>&1
    k get volumeattachments,pvc,events -A -o wide >>"$CD/not-back.txt" 2>&1
    return 1
  fi
  fault_end "$(cat "$CD/look.json")"
  fact returned true
  reopen_node
}
fault_move_1() { fault_move; }
fault_move_2() { fault_move; }
fault_move_3() { fault_move; }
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

# clocks END: how far the cluster's clock may be from this machine's, for the cell's open or close.
clocks() {
  local got
  [ "$TARGET" = kind ] && return 0
  got=$(python3 -I hack/meter-replicas/clock.py kubectl --context "$KCTX" -n "$CNS" exec -i deploy/postgres -- \
    psql -U control_api -d control_api -tAX 2>>"$LOG") || return 1
  [ -s "$CD/clock.json" ] || echo '{}' >"$CD/clock.json"
  jq --arg k "$1" --argjson v "$got" '.[$k] = $v' "$CD/clock.json" >"$CD/clock.tmp" && mv "$CD/clock.tmp" "$CD/clock.json"
}
watch_open() { [ "$(jq -rs '[.[] | select(.kind != "gap") | .kind] | unique | length' "$CD/watch.ndjson" 2>>"$LOG")" = 2 ]; }
watch_start() {
  [ "$TARGET" = kind ] && return 0
  python3 -I hack/meter-replicas/watch.py "$CD/watch.ndjson" "$NS" "$GW_SEL" kubectl --context "$KCTX" 2>>"$LOG" &
  WATCH_PID=$!
  # The cell goes on without its reader: its times are then no result, and its invoice is judged all the same.
  until_true "the reader to see the Pods and the volumes" 30 watch_open || true
}
watch_stop() {
  [ -n "$WATCH_PID" ] || return 0
  kill "$WATCH_PID" 2>/dev/null
  wait "$WATCH_PID" 2>/dev/null
  WATCH_PID=""
}

one_cell() {
  local name=$1 n=3 i
  cell_open "$name" 0 "$METER_C" "$LONG_MODEL" 0 0
  clocks open || { log "$name: the clocks could not be compared"; return 1; }
  watch_start
  load_start || return 1
  sleep "$BEFORE_S"
  "fault_${name//-/_}" || {
    log "$name: the fault did not complete"
    # A replica that did not come back is an answer, and it needs the same proof of the clocks as any other.
    clocks close || log "$name: the clocks could not be compared at the close"
    return 1
  }
  sleep "$AFTER_S"
  load_stop
  watch_stop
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
  clocks close || log "$name: the clocks could not be compared at the close"
}

# cell_kill: ends the cell that runs, with every process it started.
cell_kill() {
  [ -n "$CELL_PID" ] || return 0
  kill -TERM -- "-$CELL_PID" 2>/dev/null
  sleep 1
  kill -KILL -- "-$CELL_PID" 2>/dev/null
  CELL_PID=""
}
# note_volumes: the EBS volumes behind this stack's claims so far, each with its PersistentVolume.
# The session deletes a volume that was left only when it is on such a record.
note_volumes() {
  local pvs
  if ! pvs=$(k get pv -o json --request-timeout=15s 2>>"$LOG") ||
    ! jq -r '.items[] | select(.spec.csi.driver == "ebs.csi.aws.com") | [.spec.csi.volumeHandle, .metadata.name] | @tsv' <<<"$pvs" >>"$OUT/volumes.tsv" 2>>"$LOG"; then
    log "could not read the volumes"
  fi
}
# note_nodes FILE: every node, whether it takes Pods, and since when it is Ready.
# A Spot node can be taken away, and one that came or went while a cell ran is not what the cell asks about.
note_nodes() {
  k get nodes -o json --request-timeout=15s 2>>"$LOG" | jq '[.items[] | {name: .metadata.name, uid: .metadata.uid, open: (.spec.unschedulable != true),
    ready_since: ([.status.conditions[] | select(.type == "Ready" and .status == "True") | .lastTransitionTime][0])}] | sort_by(.name)' >"$1" 2>>"$LOG" ||
    log "could not record the nodes in $1"
}
# bounded_cell NAME: the cell in a process group of its own, ended at its registered limit, and its files kept either way.
bounded_cell() {
  local name=$1 rc=limit began sums
  # Before the clock starts, so a slow answer takes nothing from the cell and the deadline is asked after it.
  [ "$TARGET" = kind ] || note_nodes "$OUT/nodes-open.json"
  began=$(date +%s)
  CELL_LIMIT=$(awk -v c="$name" '$1 == c { print $2 }' <<<"$METER_LIMITS")
  [ -n "$CELL_LIMIT" ] || { log "$name has no registered limit"; return 1; }
  if [ -n "${DEADLINE:-}" ] && [ $((began + CELL_LIMIT)) -gt "$DEADLINE" ]; then
    log "$name is not started: it may take $CELL_LIMIT s and $((DEADLINE - began)) s are left"
    return 1
  fi
  # Job control gives the cell its own group, so what it leaves running can be ended without knowing what that is.
  set -m
  (one_cell "$name") &
  CELL_PID=$!
  set +m
  while [ $(($(date +%s) - began)) -lt "$CELL_LIMIT" ]; do
    if ! kill -0 "$CELL_PID" 2>/dev/null; then
      wait "$CELL_PID"
      rc=$?
      break
    fi
    sleep 1
  done
  cell_kill
  if [ "$rc" != 0 ]; then
    log "$name ended early ($rc)"
    # What the client had written is still in its Pod, and nothing reads it once the cluster is gone.
    timeout 30 kubectl --context "$KCTX" -n "$CLIENT_NS" exec client -- sh -c "touch /work/$name/stop; cat /work/$name/worker.*" \
      >"$OUT/cells/$name/client-partial.jsonl" 2>>"$LOG" || log "could not keep the client's partial record of $name"
  fi
  reopen_node || log "could not open $(cat "$OUT/closed-node") again"
  if [ "$TARGET" != kind ]; then
    note_volumes
    # After the node of a move is open again, so both looks see the same nodes unless one was taken away.
    mv "$OUT/nodes-open.json" "$OUT/cells/$name/" 2>>"$LOG"
    note_nodes "$OUT/cells/$name/nodes-close.json"
  fi
  # Sealed at once, so a later cell or a stop cannot change what this one left without it showing.
  # A cell without its whole seal has not ended well, or what it left could change unseen.
  if ! sums=$(set -o pipefail; cd "$OUT/cells/$name" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum) ||
    ! printf '%s\n' "$sums" >"$OUT/cells/$name/SHA256SUMS"; then
    log "could not seal $name"
    [ "$rc" != 0 ] || rc=unsealed
  fi
  printf '%s\t%s\t%s\t%s\n' "$name" "$began" "$(date +%s)" "$rc" >>"$OUT/cells.tsv"
  [ "$rc" = 0 ]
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
sed -i "s#image: pinned-on-deploy-branch\\.invalid/gpu-platform-gateway@.*#image: $GATEWAY_IMAGE#" "$WORK/metered.yaml"
grep -qF "image: $GATEWAY_IMAGE" "$WORK/metered.yaml" || die "name the built gateway image"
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
if [ "$TARGET" != kind ]; then
  note_volumes
  # What the cells may say about a move depends on where the volumes can go, so it is part of the record.
  { k get nodes -o json && k get pv -o json; } 2>>"$LOG" | jq -s '{
    nodes: [.[0].items[] | {name: .metadata.name, zone: .metadata.labels["topology.kubernetes.io/zone"], type: .metadata.labels["node.kubernetes.io/instance-type"]}],
    volumes: [.[1].items[] | {volume: .metadata.name, claim: .spec.claimRef.name,
      zones: [.spec.nodeAffinity.required.nodeSelectorTerms[]?.matchExpressions[]? | select(.key | endswith("zone")) | .values[]]}]}' >"$OUT/placement.json" ||
    die "record where the volumes are"
fi
METER_LIMITS=$(python3 -B hack/meter-replicas/score.py --limits --target "$([ "$TARGET" = kind ] && echo kind || echo eks)") || die "read the cells' limits"
trap 'cell_kill; reopen_node; cleanup' EXIT

step "m2. the cells: $METER_CELLS"
mkdir -p "$OUT/cells"
for cell in $METER_CELLS; do
  # What a broken cell left is still scored, and the cells after it would run on a stack nobody vouches for.
  bounded_cell "$cell" || { log "no cell runs after $cell"; break; }
done
k -n "$NS" logs -l "$GW_SEL" --prefix --tail=200 >"$OUT/gateway.log" 2>&1
k -n "$CNS" logs deploy/control-api --tail=400 >"$OUT/control-api.log" 2>&1
k get pods,pvc -A -o wide >"$OUT/objects.txt" 2>&1
k get pods -A -o json 2>>"$LOG" | jq -r '.items[] | .metadata as $m | .status.containerStatuses[]? | [$m.namespace, $m.name, .image, .imageID] | @tsv' >"$OUT/images.tsv" ||
  log "could not record the images"
log "record: $OUT"
