# shellcheck shell=bash
# Sourced by hack/billing-e2e-kind.sh through AFTER_SETUP, with its stack, functions and cleanup.
# The steps and checks of hack/gpu-invoice-kind.sh; read that file's header first.
#
# Every check prints PASS or FAIL with what it read, and the script's exit is non-zero when any check failed or could
# not be made, so a step that did not run cannot be read as a check that passed.

HOLD_SECONDS=${HOLD_SECONDS:-60}
GPU_CLASS=nvidia.com/gpu
# USD per GPU-second, a setting of this rehearsal and not a real price.
GPU_PRICE=0.000277778
METER_INTERVAL_S=15
# The meter's largest list gap is four intervals by default; the operator stays away for longer than that.
AWAY_SECONDS=$(( METER_INTERVAL_S * 4 + 45 ))
FAILS=0
CHECKS=0
check() {
  CHECKS=$(( CHECKS + 1 ))
  if [ "$1" = ok ]; then log "PASS: $2"; else log "FAIL: $2"; FAILS=$(( FAILS + 1 )); fi
}
iso() { date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ; }

step "g1. the GPU simulator"
[ "$TARGET" = kind ] || die "the GPU invoice rehearsal runs on the kind cluster this script makes"
build -t "gpu-simulator:$TAG" -f Dockerfile.gpu-simulator . || die "simulator image"
run kind load docker-image "gpu-simulator:$TAG" --name "$CLUSTER" || die "kind load gpu-simulator"
kubectl kustomize config/device-plugin >"$WORK/device-plugin.yaml" 2>>"$LOG" || die "kustomize config/device-plugin"
k apply -f "$WORK/device-plugin.yaml" >>"$LOG" 2>&1 || die "device plugin"
k -n "$NS" set image ds/gpu-simulator "*=gpu-simulator:$TAG" >>"$LOG" 2>&1 || die "simulator image set"
# The manifest's :latest made the API server default imagePullPolicy to Always, and a changed tag keeps that policy.
k -n "$NS" patch ds/gpu-simulator --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 ||
  die "simulator pull policy"
k -n "$NS" rollout status ds/gpu-simulator --timeout=180s >>"$LOG" 2>&1 || die "simulator rollout"
gpus=""
for _ in $(seq 1 40); do
  gpus=$(k get nodes -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{" "}{end}' 2>>"$LOG")
  [[ "$gpus" =~ [1-9] ]] && break
  sleep 3
done
[[ "$gpus" =~ [1-9] ]] || die "no node advertises $GPU_CLASS (allocatable: '$gpus')"
log "allocatable $GPU_CLASS per node: $gpus"

step "g2. the operator's GPU meter and its export, and billing's way to it"
METER_TOKEN=$(head -c 24 /dev/urandom | base64 | tr -d '/+=')
k -n "$NS" create secret generic gpu-meter-export-token --from-literal=token="$METER_TOKEN" >>"$LOG" 2>&1 || die "meter token"
k -n "$BNS" create secret generic gpu-meter-export-token --from-literal=token="$METER_TOKEN" >>"$LOG" 2>&1 || die "billing's meter token"
kubectl kustomize config/gpu-meter-kind >"$WORK/gpu-meter.yaml" 2>>"$LOG" || die "kustomize config/gpu-meter-kind"
k apply --server-side --force-conflicts -f "$WORK/gpu-meter.yaml" >>"$LOG" 2>&1 || die "operator with the meter"
k -n "$NS" set image "$DEP" manager="$CONTROLLER_IMAGE" >>"$LOG" 2>&1 || die "operator image"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout with the meter"
METER_URL=http://gpu-meter.$NS.svc:8090
bpsql "INSERT INTO gpu_prices (version, gpu_class, usd_per_gpu_second) VALUES ($PRICE_VERSION, '$GPU_CLASS', $GPU_PRICE)" >>"$LOG" 2>&1 ||
  die "seed the GPU price"
# export_page FROM TO: the tenant's page as billing will read it, fetched from inside the cluster.
export_page() {
  cx wget -q -O - --header "Authorization: Bearer $METER_TOKEN" "$METER_URL/gpu-meter/intervals?tenant=$TENANT&from=$1&to=$2" 2>>"$LOG"
}
# The export refuses a call without the token; a 200 here would mean the ledger is open to every Pod.
if cx wget -q -O /dev/null "$METER_URL/gpu-meter/intervals?tenant=$TENANT&from=$(iso 0)&to=$(iso 60)" >>"$LOG" 2>&1; then
  check no "the export answered a call that carried no token"
else
  check ok "the export refuses a call that carries no token"
fi
# wait_covered UNIX_SECONDS: until the meter's coverage reaches past that time, so a window ending there is whole.
wait_covered() {
  local through
  for _ in $(seq 1 60); do
    through=$(export_page "$(iso $(( $1 - 1 )))" "$(iso "$1")" | jq -r '[.coverage[].through] | max // ""' 2>>"$LOG") || through=""
    [ -n "$through" ] && [ "$(date -u -d "$through" +%s)" -gt "$1" ] && return 0
    sleep 5
  done
  return 1
}
# rate_window NAME FROM TO: one rating Job for the tenant's window with the meter configured; prints succeeded/failed.
rate_window() {
  # Billing rates a window only once it has been closed for the settle time.
  while [ "$(date +%s)" -le $(( $(date -u -d "$3" +%s) + 11 )) ]; do sleep 1; done
  job_from_cronjob "$1" "(.spec.template.spec.containers[0].args = [\"--from=$2\", \"--to=$3\", \"--tenant=$TENANT\"])
    | (.spec.template.spec.containers[0].env += [{\"name\": \"BILLING_SETTLE_AFTER\", \"value\": \"$SETTLE_AFTER\"}])
    | (.spec.template.spec.containers[0].env |= map(if .name == \"BILLING_GPU_METER_URL\" then .value = \"$METER_URL\" else . end))" ||
    die "billing Job $1"
  wait_job "$1" 600
}
invoice_rows() {
  bpsql "SELECT md5(string_agg(x::text, '|' ORDER BY x::text)) FROM (
      SELECT i::text AS x FROM invoices i WHERE tenant_id = '$TENANT'
      UNION ALL SELECT g::text FROM invoice_gpu_lines g WHERE tenant_id = '$TENANT'
      UNION ALL SELECT r::text FROM invoice_gpu_ratings r WHERE tenant_id = '$TENANT') t" 2>>"$LOG"
}

step "g3. held: one GPU for $HOLD_SECONDS s"
# The window opens only once the meter has listed, so its coverage can hold the window from its first second.
sleep $(( METER_INTERVAL_S * 2 ))
H_FROM_S=$(date +%s)
wait_covered "$H_FROM_S" || die "the meter's coverage never reached the start of the held window"
k -n "$SERVING_NS" apply -f - >>"$LOG" 2>&1 <<YAML || die "the GPU Pod"
apiVersion: v1
kind: Pod
metadata: {name: gpu-hold}
spec:
  restartPolicy: Never
  containers:
    - name: hold
      image: busybox:1.37.0
      command: [sleep, "$HOLD_SECONDS"]
      resources:
        limits: {$GPU_CLASS: 1}
YAML
phase=""
for _ in $(seq 1 $(( HOLD_SECONDS + 240 ))); do
  phase=$(k -n "$SERVING_NS" get pod gpu-hold -o jsonpath='{.status.phase}' 2>>"$LOG")
  [ "$phase" = Succeeded ] && break
  [ "$phase" = Failed ] && die "the GPU Pod failed"
  sleep 1
done
[ "$phase" = Succeeded ] || die "the GPU Pod did not end (phase '$phase')"
POD_UID=$(k -n "$SERVING_NS" get pod gpu-hold -o jsonpath='{.metadata.uid}')
POD_START=$(k -n "$SERVING_NS" get pod gpu-hold -o jsonpath='{.status.containerStatuses[0].state.terminated.startedAt}')
POD_END=$(k -n "$SERVING_NS" get pod gpu-hold -o jsonpath='{.status.containerStatuses[0].state.terminated.finishedAt}')
[ -n "$POD_START" ] && [ -n "$POD_END" ] || die "the GPU Pod's status carries no start or end"
# The kubelet's own times, whole seconds: what the Pod held by a clock that is not the meter's.
POD_HELD_S=$(( $(date -u -d "$POD_END" +%s) - $(date -u -d "$POD_START" +%s) ))
# The Pod stays until the meter has read its end from its status; a Pod deleted first ends at a list time instead.
sleep $(( METER_INTERVAL_S * 2 ))
H_TO_S=$(date +%s)
wait_covered "$H_TO_S" || die "the meter's coverage never reached the end of the held window"
H_FROM=$(iso "$H_FROM_S"); H_TO=$(iso "$H_TO_S")
export_page "$H_FROM" "$H_TO" >"$OUT/held-page.json" || die "read the held window's page"
st=$(rate_window "gpu-held-$RUN_ID" "$H_FROM" "$H_TO")
log "held: rating Job: $st (succeeded/failed), Pod $POD_UID held $POD_HELD_S s by the kubelet ($POD_START to $POD_END)"
case $st in 1/*) check ok "the held window's rating Job succeeded" ;; *) check no "the held window's rating Job: $st" ;; esac
line=$(bpsql "SELECT json_build_object('n', count(*), 'gpus', max(gpus), 'gpu_nanos', coalesce(sum(gpu_nanos), 0)::text,
    'usd', coalesce(sum(usd), 0)::text, 'evidence', max(evidence), 'uid', max(pod_uid))
  FROM invoice_gpu_lines WHERE tenant_id = '$TENANT' AND window_from = '$H_FROM'" 2>>"$LOG") || die "read the GPU line"
echo "$line" >"$OUT/held-line.json"
inv=$(bpsql "SELECT json_build_object('final', final, 'status', status, 'gpu_nanos', gpu_nanos::text, 'gpu_usd', gpu_usd_exact::text,
    'exact', amount_usd_exact::text, 'total', total_usd::text)
  FROM invoices WHERE tenant_id = '$TENANT' AND window_from = '$H_FROM'" 2>>"$LOG") || die "read the held invoice"
echo "$inv" >"$OUT/held-invoice.json"
# The expectation is recomputed here in integers from the kubelet's times and the price, not read back from billing.
verdict=$(python3 - "$line" "$inv" "$POD_UID" "$POD_HELD_S" "$GPU_PRICE" <<'PY'
import json, sys
from decimal import Decimal
line, inv, uid, held_s, price = json.loads(sys.argv[1]), json.loads(sys.argv[2]), sys.argv[3], int(sys.argv[4]), Decimal(sys.argv[5])
bad = []
if line["n"] != 1 or line["uid"] != uid or line["gpus"] != 1:
    bad.append(f"expected one line of one GPU for {uid}, got {line}")
else:
    nanos = int(line["gpu_nanos"])
    # The kubelet states whole seconds, so the two clocks may differ by less than one second at each end.
    if abs(nanos - held_s * 10**9) >= 2 * 10**9:
        bad.append(f"the line holds {nanos} GPU-nanoseconds and the kubelet says {held_s} s")
    want = (Decimal(nanos) * price).scaleb(-9)
    if Decimal(line["usd"]) != want:
        bad.append(f"the line charges {line['usd']} and its time times the price is {want}")
    if line["evidence"] != "observed":
        bad.append(f"the line's evidence is {line['evidence']}, not observed")
    if not inv or not inv["final"]:
        bad.append(f"the invoice is not final: {inv}")
    elif inv["gpu_nanos"] != line["gpu_nanos"] or Decimal(inv["gpu_usd"]) != Decimal(line["usd"]):
        bad.append(f"the invoice's GPU figures {inv} are not its line's {line}")
    elif Decimal(inv["exact"]) < Decimal(line["usd"]):
        bad.append(f"the invoice's exact amount {inv['exact']} does not hold its GPU line {line['usd']}")
print("; ".join(bad) if bad else "ok")
PY
) || verdict="the comparison did not run"
if [ "$verdict" = ok ]; then check ok "the held Pod has one line of its time times the price on a final invoice"
else check no "held: $verdict"; fi

step "g4. a second run of the held window changes nothing"
before=$(invoice_rows) && [ -n "$before" ] || die "read the invoice rows"
st=$(rate_window "gpu-held-again-$RUN_ID" "$H_FROM" "$H_TO")
after=$(invoice_rows) && [ -n "$after" ] || die "read the invoice rows again"
log "held again: rating Job: $st, rows $before before and $after after"
# Unchanged rows alone would also be what a Job that never reached billing leaves, so the Job must have ended.
# Whether it ends succeeded or failed is not asserted: the repository's tests hold what a second run of a final window does.
case $st in 1/* | */[1-9]*) check ok "the second run's Job ended ($st)" ;; *) check no "the second run's Job did not end: '$st'" ;; esac
if [ "$before" = "$after" ]; then check ok "a second run left every invoice and GPU row as it was"
else check no "a second run changed the invoice or GPU rows"; fi

step "g5. dropped: the meter is away for $AWAY_SECONDS s"
D_FROM_S=$(date +%s)
k -n "$NS" scale "$DEP" --replicas=0 >>"$LOG" 2>&1 || die "stop the operator"
sleep "$AWAY_SECONDS"
k -n "$NS" scale "$DEP" --replicas=1 >>"$LOG" 2>&1 || die "start the operator"
k -n "$NS" rollout status "$DEP" --timeout=180s >>"$LOG" 2>&1 || die "operator rollout after the gap"
sleep $(( METER_INTERVAL_S * 2 ))
D_TO_S=$(date +%s)
wait_covered "$D_TO_S" || die "the meter's coverage never reached the end of the dropped window"
D_FROM=$(iso "$D_FROM_S"); D_TO=$(iso "$D_TO_S")
export_page "$D_FROM" "$D_TO" >"$OUT/dropped-page.json" || die "read the dropped window's page"
st=$(rate_window "gpu-dropped-$RUN_ID" "$D_FROM" "$D_TO")
log "dropped: rating Job: $st (succeeded/failed)"
case $st in */[1-9]*) check ok "the dropped window's rating Job failed" ;; *) check no "the dropped window's rating Job: $st" ;; esac
final=$(bpsql "SELECT final FROM invoices WHERE tenant_id = '$TENANT' AND window_from = '$D_FROM'" 2>>"$LOG") || final=unread
reason=$(bpsql "SELECT reason FROM invoice_reconciliations WHERE tenant_id = '$TENANT' AND window_from = '$D_FROM'
  AND outcome = 'INCOMPLETE' ORDER BY id DESC LIMIT 1" 2>>"$LOG") || reason=""
lines=$(bpsql "SELECT count(*) FROM invoice_gpu_lines WHERE tenant_id = '$TENANT' AND window_from = '$D_FROM'" 2>>"$LOG") || lines=unread
log "dropped: final=$final, GPU lines=$lines, reason: $reason"
if [ "$final" = f ]; then check ok "the dropped window's invoice is not final"; else check no "the dropped window's invoice: final=$final"; fi
if [ "$lines" = 0 ]; then check ok "the dropped window has no GPU line"; else check no "the dropped window has $lines GPU lines"; fi
case $reason in
*"the GPU meter has no record of ["*) check ok "the reason names the span the meter did not record" ;;
*) check no "the reason does not name a span: '$reason'" ;;
esac

jq -n --argjson checks "$CHECKS" --argjson fails "$FAILS" --arg held "$H_FROM/$H_TO" --arg dropped "$D_FROM/$D_TO" \
  '{checks: $checks, fails: $fails, held: $held, dropped: $dropped}' >"$OUT/gpu-invoice-verdict.json"
log "GPU invoice rehearsal: $CHECKS checks, $FAILS failed; output in $OUT"
# The caller exits with this file's last status, and its own trap deletes the cluster.
# Nine checks are written above; any other count means one of them was not reached.
[ "$FAILS" = 0 ] && [ "$CHECKS" = 9 ]
