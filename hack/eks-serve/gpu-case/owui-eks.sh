#!/usr/bin/env bash
# Phase (c) of the GPU case on EKS: an unmodified Open WebUI in the cluster, through the gateway, to the two real engines.
#
#   owui-eks.sh prestart   creates the tenant keys and the Open WebUI Pod, before the routing cells, and returns at once
#   owui-eks.sh            runs the scenarios on the routing cells' engines, after those cells
#
# Run after the routing cells because it changes the product: it stops Argo CD's automated sync of the root and gateway
# Applications and adds --diagnostics-requests to the gateway, and the cells' identity checks must not see that.
# The scenarios are the kind rehearsal's (owui_rehearsal.py), run against the real engines.
# Every wait is bounded by DEADLINE, the hold for screenshots included, so the phase cannot outlive the cards.
# Sign-in is off: the Pod has no Service and is reached only through this machine's port-forward.
#
# Environment: CONTEXT, OUT (this phase's directory); without prestart also DEADLINE (epoch seconds) and EXDIR.
set -uo pipefail
: "${CONTEXT:?}" "${OUT:?}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SYS=gpu-platform-control-plane-system
NS=prefix-route
UI_NS=gpu-case-ui
MODEL=Qwen/Qwen2.5-3B-Instruct
OWUI_IMAGE=ghcr.io/open-webui/open-webui@sha256:d5168bfbc28609eff5bea1b438dd864cf64d185cf6582c02244865e18385b901
HOLD_S="${HOLD_S:-180}"
GW_PORT=18080
METRICS_PORT=18081
OWUI_PORT=13000
mkdir -p "$OUT"
# CALL_END is the wall-clock second no cluster call may run past, and K_CAP the longest one call may take.
# kubectl's --request-timeout bounds one request, not a stalled exec, cp or watch stream, so k kills the call itself.
# The phase's calls end by DEADLINE; the prestart, which runs before any phase without one, gets 120 s.
CALL_END=${DEADLINE:-$(($(date +%s) + 120))}
K_CAP=300
export CALL_END K_CAP
k() {
  local b=$((CALL_END - $(date +%s)))
  ((b > K_CAP)) && b=$K_CAP
  if ((b <= 0)); then
    echo "k: no time left before $CALL_END for: $*" >&2
    return 124
  fi
  # The one timeout that owns kubectl: in the caller's process group, and killed 3 s after a TERM it ignores.
  # --request-timeout, measured with kubectl v1.36.3 on kind at 5 s: it does not cut an exec, busy or silent, or a
  # port-forward, and wait --for=condition and --for=delete keep their own --timeout, but logs -f is cut at it.
  # So nothing follows logs through k, and check-bounded-calls.sh refuses a call that would.
  timeout --foreground -k 3 "$b" kubectl --context "$CONTEXT" --request-timeout=30s "$@"
}
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/owui.log"; }
stop() { log "STOP: $*"; printf '%s\n' "$*" >"$OUT/STOPPED"; exit 1; }
# The keys live outside the evidence directory's committed files and are made once, at prestart.
KEYS="$OUT/.tenant-keys"

if [[ "${1:-}" == prestart ]]; then
  printf 'KEY_A=gpucase-a-%s\nKEY_B=gpucase-b-%s\n' "$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')" \
    "$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')" >"$KEYS" || exit 1
  # shellcheck disable=SC1090
  . "$KEYS"
  k create namespace "$UI_NS" >>"$OUT/owui.log" 2>&1
  k -n "$UI_NS" apply -f - >>"$OUT/owui.log" 2>&1 <<EOF || exit 1
apiVersion: v1
kind: Pod
metadata: {name: open-webui, labels: {app: open-webui}}
spec:
  containers:
  - name: ui
    image: $OWUI_IMAGE
    ports: [{containerPort: 8080}]
    resources: {requests: {cpu: 250m, memory: 1Gi}, limits: {memory: 3Gi}}
    env:
    - {name: WEBUI_AUTH, value: "False"}
    - {name: ENABLE_OLLAMA_API, value: "False"}
    - {name: OPENAI_API_BASE_URLS, value: "http://gateway.$SYS.svc:8080/v1;http://gateway.$SYS.svc:8080/v1"}
    - {name: OPENAI_API_KEYS, value: "$KEY_A;$KEY_B"}
    - {name: WEBUI_NAME, value: "Inference platform demo"}
    - {name: DEFAULT_LOCALE, value: en-US}
    - {name: ANONYMIZED_TELEMETRY, value: "False"}
    - {name: BYPASS_EMBEDDING_AND_RETRIEVAL, value: "True"}
    - {name: ENABLE_TITLE_GENERATION, value: "False"}
    - {name: ENABLE_FOLLOW_UP_GENERATION, value: "False"}
    - {name: ENABLE_TAGS_GENERATION, value: "False"}
    - {name: ENABLE_AUTOCOMPLETE_GENERATION, value: "False"}
EOF
  exit 0
fi

: "${DEADLINE:?}" "${EXDIR:?}"
left() { echo $((DEADLINE - $(date +%s))); }
PF=()
trap 'for p in "${PF[@]}"; do kill "$p" 2>/dev/null; done' EXIT
[[ -f "$KEYS" ]] || bash "$0" prestart || stop "could not create the Open WebUI Pod"
# shellcheck disable=SC1090
. "$KEYS"

log "Argo: automated sync off for the root and the gateway, so the gateway's added flag is not reverted"
for app in gpu-platform-root gpu-platform-gateway; do
  k -n argocd patch application "$app" --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}' >>"$OUT/owui.log" 2>&1 ||
    stop "could not pause $app"
done
k -n "$SYS" patch deploy gateway --type json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args","value":["--diagnostics-requests=1000"]}]' >>"$OUT/owui.log" 2>&1 ||
  stop "could not add --diagnostics-requests to the gateway"
K_CAP=330 k -n "$SYS" rollout status deploy/gateway --timeout=300s >>"$OUT/owui.log" 2>&1 || stop "gateway rollout"
k -n "$SYS" get deploy gateway -o jsonpath='{.spec.template.spec.containers[0].image} {.spec.template.spec.containers[0].args}' >"$OUT/gateway-deployed.txt"

log "two tenants on the routing cells' engines"
k -n "$SYS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$KEY_A\":\"team-a\",\"$KEY_B\":\"team-b\"}}" >>"$OUT/owui.log" 2>&1 ||
  stop "add the tenant keys"
k apply -f - >>"$OUT/owui.log" 2>&1 <<EOF || stop "tenant policies"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: gpucase-team-a}
spec: {tenant: team-a, targetNamespace: $NS, gpuClass: a10g, limits: {gpuCount: 2}, rateLimit: {requestsPerMinute: 600, burst: 50}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: gpucase-team-b}
spec: {tenant: team-b, targetNamespace: $NS, gpuClass: a10g, limits: {gpuCount: 2}, rateLimit: {requestsPerMinute: 1, burst: 2}}
EOF
for e in qwen-a qwen-b; do
  k -n "$NS" patch inferencedeployment "$e" --type merge -p '{"spec":{"routing":{"policy":"PrefixAffinity"}}}' >>"$OUT/owui.log" 2>&1 || stop "policy on $e"
done
# The engines are warm only when the routing cells ran; on 2026-12-07 routing stopped under 30 s after creating them, and a
# 300 s wait ended this phase during their first start.
# On the run before, that first start took about 685 s from creating the engines to both Ready (09:50:20Z to 10:01:45Z).
# So the wait allows a first start, up to the routing runner's own 1,500 s, and leaves what follows it when it can:
# 300 s for Open WebUI, 900 s for the killed engines to come back and the 180 s hold, 1,380 s in all.
# With fewer than 1,680 s left, the 300 s floor eats into that 1,380 s rather than give up on engines that may be close.
# DEADLINE already excludes the phases after this one, so a longer wait here takes nothing from them.
# engine_wait LEFT: seconds to wait for the engines, given LEFT seconds to the deadline.
engine_wait() {
  local w=$(($1 - 1380))
  ((w > 1500)) && w=1500
  ((w < 300)) && w=300
  echo "$w"
}
ENGINES='app.kubernetes.io/instance in (qwen-a,qwen-b)'
wait_s=$(engine_wait "$(left)")
wait_end=$(($(date +%s) + wait_s))
log "waiting up to ${wait_s}s for the routing cells' engines"
# `kubectl wait -l` fails at once when no Pod matches yet, so both engines' Pods are waited for first, within the same time.
while (($(k -n "$NS" get pod -l "$ENGINES" -o name 2>>"$OUT/owui.log" | wc -l) < 2 && $(date +%s) < wait_end)); do
  sleep 10
done
engines_ready() {
  local rest=$((wait_end - $(date +%s)))
  ((rest > 0)) || return 1
  K_CAP=$((rest + 30)) k -n "$NS" wait --for=condition=Ready pod -l "$ENGINES" --timeout="${rest}s" >>"$OUT/owui.log" 2>&1
}
if ! engines_ready; then
  # Each capture keeps its own error, and none may skip the stop.
  k -n "$NS" get pod -o wide >"$OUT/engines-pods.txt" 2>&1 || true
  k -n "$NS" describe pod >"$OUT/engines-describe.txt" 2>&1 || true
  k -n "$NS" get events -o json >"$OUT/engines-events.json" 2>&1 || true
  stop "the routing cells' engines are not Ready within ${wait_s}s"
fi
K_CAP=330 k -n "$UI_NS" wait --for=condition=Ready pod/open-webui --timeout="$(($(left) > 660 ? 300 : 60))s" >>"$OUT/owui.log" 2>&1 || stop "Open WebUI not Ready"
# The port-forwards serve the whole phase, so each may last until DEADLINE but not past it.
K_CAP=$(left) k -n "$SYS" port-forward svc/gateway "$GW_PORT:8080" >>"$OUT/owui.log" 2>&1 & PF+=($!)
K_CAP=$(left) k -n "$SYS" port-forward deploy/gateway "$METRICS_PORT:8081" >>"$OUT/owui.log" 2>&1 & PF+=($!)
K_CAP=$(left) k -n "$UI_NS" port-forward pod/open-webui "$OWUI_PORT:8080" >>"$OUT/owui.log" 2>&1 & PF+=($!)
# Open WebUI answers its health check within 120 s of its forward or not at all, and each check waits at most 5 s.
health_end=$(($(date +%s) + 120))
while (($(date +%s) < health_end)); do
  timeout 6 curl -fs -m 5 -o /dev/null "http://127.0.0.1:$OWUI_PORT/health" && break
  sleep 2
done

log "scenarios"
# The killed engines are given what is left of the phase, less the hold and a minute, never more than 900 s.
ready_s=$(($(left) - HOLD_S - 240))
((ready_s > 900)) && ready_s=900
((ready_s > 60)) || stop "too little time left for the scenarios"
CONTEXT="$CONTEXT" SYS="$SYS" NS="$NS" KEY_A="$KEY_A" KEY_B="$KEY_B" MODEL="$MODEL" \
  KILL_SELECTOR='app.kubernetes.io/instance in (qwen-a,qwen-b)' ENGINE_READY_TIMEOUT="${ready_s}s" \
  timeout "$(($(left) - HOLD_S - 30))" python3 -I "$HERE/owui_rehearsal.py" --owui "http://127.0.0.1:$OWUI_PORT" \
  --gateway "http://127.0.0.1:$GW_PORT" --gateway-for-owui "http://gateway.$SYS.svc:8080" --metrics "http://127.0.0.1:$METRICS_PORT" \
  --functions "$HERE/owui" --out "$OUT" >"$OUT/scenarios.txt" 2>&1
rc=$?
hold=$(($(left) - 30))
((hold > HOLD_S)) && hold=$HOLD_S
((hold < 0)) && hold=0
log "scenarios exited $rc; holding ${hold}s for screenshots at http://127.0.0.1:$OWUI_PORT"
sleep "$hold"
k -n "$SYS" logs deploy/gateway >"$OUT/gateway.log" 2>&1
k -n "$UI_NS" logs open-webui >"$OUT/open-webui.log" 2>&1
exit "$rc"
