#!/usr/bin/env bash
# Phase (c) of the GPU case on EKS: an unmodified Open WebUI in the cluster, through the gateway, to the two real engines.
#
# Called by run.sh last, after the routing cells and the Triton rounds, because it changes the product: it stops Argo
# CD's automated sync of the root and gateway Applications and adds --diagnostics-requests to the gateway.
# The routing cells' identity checks have finished by then, and the cluster is destroyed after the session.
# The scenarios are the kind rehearsal's (owui_rehearsal.py), run against the real engines.
# HOLD_S keeps everything up afterwards for the operator's screenshots, inside this phase's budget.
#
# Environment: CONTEXT, OUT (this phase's directory), DEADLINE (epoch seconds), EXDIR (the session's directory).
set -uo pipefail
: "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}" "${EXDIR:?}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SYS=gpu-platform-control-plane-system
NS=prefix-route
UI_NS=gpu-case-ui
MODEL=Qwen/Qwen2.5-3B-Instruct
OWUI_IMAGE=ghcr.io/open-webui/open-webui@sha256:d5168bfbc28609eff5bea1b438dd864cf64d185cf6582c02244865e18385b901
HOLD_S="${HOLD_S:-300}"
GW_PORT=18080
METRICS_PORT=18081
OWUI_PORT=13000
mkdir -p "$OUT"
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/owui.log"; }
stop() { log "STOP: $*"; printf '%s\n' "$*" >"$OUT/STOPPED"; exit 1; }
PF=()
trap 'for p in "${PF[@]}"; do kill "$p" 2>/dev/null; done' EXIT
KEY_A="gpucase-a-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
KEY_B="gpucase-b-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
printf 'team-a=%s\nteam-b=%s\n' "$KEY_A" "$KEY_B" >"$EXDIR/gpu-case-ui-keys.txt"

log "Argo: automated sync off for the root and the gateway, so the gateway's added flag is not reverted"
for app in gpu-platform-root gpu-platform-gateway; do
  k -n argocd patch application "$app" --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}' >>"$OUT/owui.log" 2>&1 ||
    stop "could not pause $app"
done
k -n "$SYS" patch deploy gateway --type json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args","value":["--diagnostics-requests=1000"]}]' >>"$OUT/owui.log" 2>&1 ||
  stop "could not add --diagnostics-requests to the gateway"
k -n "$SYS" rollout status deploy/gateway --timeout=300s >>"$OUT/owui.log" 2>&1 || stop "gateway rollout"
k -n "$SYS" get deploy gateway -o jsonpath='{.spec.template.spec.containers[0].image} {.spec.template.spec.containers[0].args}' >"$OUT/gateway-deployed.txt"

log "two tenants and the engines"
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
k apply -f "$EXDIR/prefix-route-study/engines-applied.yaml" >>"$OUT/owui.log" 2>&1 || stop "re-create the engines"
for e in qwen-a qwen-b; do
  k -n "$NS" patch inferencedeployment "$e" --type merge -p '{"spec":{"routing":{"policy":"PrefixAffinity"}}}' >>"$OUT/owui.log" 2>&1 || stop "policy on $e"
done
for _ in $(seq 1 150); do
  n=$(k -n "$NS" get pod -l 'app.kubernetes.io/instance in (qwen-a,qwen-b)' -o json 2>/dev/null | python3 -c '
import json, sys
print(sum(1 for p in json.load(sys.stdin)["items"] if any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))))' 2>/dev/null)
  [[ "$n" == 2 ]] && break
  (($(date +%s) + HOLD_S + 300 < DEADLINE)) || stop "the engines were not Ready in time"
  sleep 10
done
[[ "$n" == 2 ]] || stop "the engines were not Ready"

log "Open WebUI in the cluster"
k create namespace "$UI_NS" >>"$OUT/owui.log" 2>&1
k -n "$UI_NS" apply -f - >>"$OUT/owui.log" 2>&1 <<EOF || stop "Open WebUI"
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
k -n "$UI_NS" wait --for=condition=Ready pod/open-webui --timeout=600s >>"$OUT/owui.log" 2>&1 || stop "Open WebUI not Ready"
k -n "$SYS" port-forward svc/gateway "$GW_PORT:8080" >>"$OUT/owui.log" 2>&1 & PF+=($!)
k -n "$SYS" port-forward deploy/gateway "$METRICS_PORT:8081" >>"$OUT/owui.log" 2>&1 & PF+=($!)
k -n "$UI_NS" port-forward pod/open-webui "$OWUI_PORT:8080" >>"$OUT/owui.log" 2>&1 & PF+=($!)
for _ in $(seq 1 60); do curl -fs -o /dev/null "http://127.0.0.1:$OWUI_PORT/health" && break; sleep 2; done

log "scenarios"
CONTEXT="$CONTEXT" SYS="$SYS" NS="$NS" KEY_A="$KEY_A" KEY_B="$KEY_B" MODEL="$MODEL" \
  KILL_SELECTOR='app.kubernetes.io/instance in (qwen-a,qwen-b)' ENGINE_READY_TIMEOUT=900s \
  python3 -I "$HERE/owui_rehearsal.py" --owui "http://127.0.0.1:$OWUI_PORT" --gateway "http://127.0.0.1:$GW_PORT" \
  --gateway-for-owui "http://gateway.$SYS.svc:8080" --metrics "http://127.0.0.1:$METRICS_PORT" --functions "$HERE/owui" --out "$OUT" \
  >"$OUT/scenarios.txt" 2>&1
rc=$?
log "scenarios exited $rc; holding ${HOLD_S}s for screenshots at http://127.0.0.1:$OWUI_PORT"
sleep "$HOLD_S"
k -n "$SYS" logs deploy/gateway >"$OUT/gateway.log" 2>&1
k -n "$UI_NS" logs open-webui >"$OUT/open-webui.log" 2>&1
exit "$rc"
