#!/usr/bin/env bash
# Runs the hold-cap product transfer study's six cells on a cluster whose serving bundle is already in force.
#
# The registration is docs/superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md; score.py reads what
# this writes. It is called by hack/eks-gitops-session.sh with STUDY=holdcap, inside the armed lifecycle and after
# serve-ready, and by rehearse-kind.sh against a stub.
#
# Environment:
#   CONTEXT          kube context (required; never guessed)
#   EXDIR            the session's evidence directory (required); the study writes under $EXDIR/holdcap-study
#   STUDY_DEADLINE   epoch seconds by which the session must begin its teardown (required)
#   SERVE_NS         default serve-a;  SERVE_INFD default qwen25-3b-holdcap;  GW_NS default gpu-platform-control-plane-system
#   WAIT_ENGINE      seconds for a fresh engine to come up in its mode (default 1200)
#   STUDY_REHEARSAL  set to 1 only by rehearse-kind.sh: the mode is switched by that script against a stub engine
#   TEARDOWN_RESERVE seconds kept free before STUDY_DEADLINE (default 2400; the session passes 600)
#   STUDY_ID         which registered run this is (default the bound-Off run, holdcap-product-transfer-bound-off-2026-10-21);
#                    every row is stamped with it and score.py reads it back from study-id.txt.
#                    gpu-hours-saved-2026-12-12 runs the GPU-hours-saved study instead
#                    (docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md): per block a Shared cell (HoldCap,
#                    the full trace) and two dedicated cells (Off, one tenant's rows each), scored by score_saved.py.
#                    holdcap-capacity-2026-12-12 runs the capacity study
#                    (docs/superpowers/specs/2026-12-12-holdcap-capacity-registration.md): per block those three cells,
#                    the shared card in Off, and the shared cells and the contender alone again at 1.5 times the load,
#                    scored by score_capacity.py
#                    holdcap-reproduce-2026-12-13 runs the reproduction study
#                    (docs/superpowers/specs/2026-12-13-holdcap-reproduce-registration.md): per block the shared card
#                    under HoldCap and under Off at 1x only, scored by score_reproduce.py
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}" "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
SERVE_NS="${SERVE_NS:-serve-a}"
SERVE_INFD="${SERVE_INFD:-qwen25-3b-holdcap}"
GW_NS="${GW_NS:-gpu-platform-control-plane-system}"
WAIT_ENGINE="${WAIT_ENGINE:-1200}"
STUDY_REHEARSAL="${STUDY_REHEARSAL:-}"
COLLECTOR_NS=holdcap-study
COLLECTOR_IMAGE="busybox@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"
SEEDS=(851 852 853)
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-2400}"
STUDY_ID="${STUDY_ID:-holdcap-product-transfer-bound-off-2026-10-21}"
OUT="$EXDIR/holdcap-study"
RUN_NONCE="$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"
# shellcheck source=hack/eks-serve/holdcap-study/lib.sh
. "$HERE/lib.sh"
REPEATS="$(holdcap_repeats "$STUDY_ID")" || { echo "STUDY_ID $STUDY_ID is not a registered run of this study" >&2; exit 1; }
# The arms of each block, and the registration's per-cell budget; a cell is not started unless it and the teardown
# reserve still fit.
ARMS="$(holdcap_arms "$STUDY_ID")"
CELL_BUDGET="$(holdcap_cell_budget "$STUDY_ID")"
BLOCK_CELLS="$(wc -w <<<"$ARMS")"
# The whole study directory must be empty, so neither layout can write over the other's cells or study records.
mkdir -p "$OUT"
refuse_used_output "$OUT" || exit 1
for ((rep = 1; rep <= REPEATS; rep++)); do
  mkdir -p "$(repetition_dir "$OUT" "$rep" "$REPEATS")/cells"
done
printf '%s\n' "$STUDY_ID" >"$OUT/study-id.txt"

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" "$*" | tee -a "$OUT/run.log"; }
# A stop ends the study; the cells already written are kept and score.py reads the rest as missing.
stop() {
  log "STOP: $*"
  printf '%s\n' "$*" >"$OUT/STOPPED"
  exit 1
}
# Every exec is bounded by what its phase has left (lib.sh, bounded), since a stalled stream outlives --request-timeout.
in_collector() { bounded kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" exec collector -- "$@"; }

# SAMPLER_FAULT makes the sampler fail every n-th call of each read, and only a kind rehearsal may ask for it; a run
# that is not a rehearsal never passes the flag, whatever its environment holds.
SAMPLER_FAULT=""
if [[ "${STUDY_REHEARSAL:-}" == 1 && "${STUDY_INJECT_SAMPLER_EVERY:-}" =~ ^[1-9][0-9]*$ ]]; then
  SAMPLER_FAULT="--fail-every $STUDY_INJECT_SAMPLER_EVERY"
fi

# engine_image prints the live engine Pod's image digest as the manifest records it, and fails when it cannot be read.
engine_image() {
  local id
  id="$(engine_pods_json | python3 -c 'import json,sys; p=[p for p in json.load(sys.stdin)["items"] if not p["metadata"].get("deletionTimestamp")][0]; print(p["status"]["containerStatuses"][0]["imageID"].split("://")[-1])')" || return 1
  rehearsal_ref "$id" engine
}

# The arm order the registration fixes: sha256("<seed>/<arm>") ascending.
order() {
  local seed=$1
  for arm in $ARMS; do printf '%s %s\n' "$(printf '%s/%s' "$seed" "$arm" | sha256sum | cut -d' ' -f1)" "$arm"; done |
    sort | cut -d' ' -f2
}

engine_pods_json() { k -n "$SERVE_NS" get pod -l "app.kubernetes.io/instance=$SERVE_INFD" -o json; }
gateway_pods_json() { k -n "$GW_NS" get pod -l app.kubernetes.io/component=gateway -o json; }

# live_one prints "<name> <uid> <ip> <restarts> <ready> <node>" for the one live Pod in a list on stdin, or fails.
live_one() {
  python3 -c '
import json, sys
items = [p for p in json.load(sys.stdin)["items"]
         if not p["metadata"].get("deletionTimestamp") and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")]
if len(items) != 1:
    sys.exit(1)
p = items[0]
cs = (p.get("status", {}).get("containerStatuses") or [{}])[0]
ready = any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions") or [])
print(p["metadata"]["name"], p["metadata"]["uid"], p.get("status", {}).get("podIP", "-"), cs.get("restartCount", 0),
      "ready" if ready else "notready", p.get("spec", {}).get("nodeName", "-"))
'
}

# metrics_of reads a /metrics page through the collector; an optional second argument bounds the whole read,
# kubectl exec included, in seconds (default 10).
metrics_of() {
  local secs="${2:-10}"
  timeout "$((secs + 1))" kubectl --context "$CONTEXT" -n "$COLLECTOR_NS" exec collector -- \
    wget -qO- -T "$secs" "http://$1/metrics"
}

# rehearsal_ref returns an image reference unchanged, except that on kind a side-loaded image can report a bare
# sha256 ID with no repository; a rehearsal names it as local/<role> so the manifest's digest check still applies.
# On EKS every image is pulled by digest and the reference is never rewritten.
rehearsal_ref() {
  local ref=$1 role=$2
  if [[ -n "$STUDY_REHEARSAL" && "$ref" == sha256:* ]]; then
    printf 'local/%s@%s\n' "$role" "$ref"
  else
    printf '%s\n' "$ref"
  fi
}

# backend_modes prints "<backend mode> <process mode>" read from the gateway's own metrics; an optional second
# argument bounds the read in seconds.
backend_modes() {
  local gw_ip=$1
  metrics_of "$gw_ip:8081" "${2:-10}" | python3 -c '
import re, sys
ns, name = sys.argv[1], sys.argv[2]
backend = process = "-"
for line in sys.stdin:
    m = re.match(r"gpuaas_gateway_backend_admission_mode\{([^}]*)\}\s+1(\.0)?\s*$", line)
    if m:
        labels = dict(kv.split("=", 1) for kv in m.group(1).split(","))
        labels = {k: v.strip("\"") for k, v in labels.items()}
        if labels.get("namespace") == ns and labels.get("name") == name:
            backend = labels.get("mode", "-")
    m = re.match(r"gpuaas_gateway_admission_mode_active\{mode=\"([^\"]+)\"\}\s+1(\.0)?\s*$", line)
    if m:
        process = m.group(1)
print(backend, process)
' "$SERVE_NS" "$SERVE_INFD"
}

# engine_idle succeeds when the engine has reported nothing running or waiting for ten consecutive seconds.
engine_idle() {
  local ip=$1 limit=$2 quiet=0 t0=$SECONDS
  while ((SECONDS - t0 < limit)); do
    if metrics_of "$ip:8000" | python3 -c '
import sys
total = 0.0
seen = set()
for line in sys.stdin:
    for s in ("vllm:num_requests_running", "vllm:num_requests_waiting"):
        if line.startswith(s + "{") or line.startswith(s + " "):
            seen.add(s)
            total += float(line.split()[-1])
sys.exit(0 if len(seen) == 2 and total == 0 else 1)
'; then
      quiet=$((quiet + 1))
      ((quiet >= 10)) && return 0
    else
      quiet=0
    fi
    sleep 1
  done
  return 1
}

# identity writes what the registration freezes: Argo revisions, operator and gateway images, Pods and restarts,
# the gateway's arguments, and the node the engine runs on.
identity() {
  local node=$1
  {
    k -n argocd get applications.argoproj.io -o json 2>/dev/null || echo '{"items":[]}'
    printf '\n---\n'
    k -n "$GW_NS" get pod -o json
    printf '\n---\n'
    k get node "$node" -o json
  } | python3 -c '
import json, sys
apps, pods, node = sys.stdin.read().split("\n---\n")
out = {"argo": {a["metadata"]["name"]: (a.get("status", {}).get("sync") or {}).get("revision") for a in json.loads(apps)["items"]},
       "pods": {}, "node": json.loads(node)["spec"].get("providerID") or json.loads(node)["metadata"]["name"]}
for p in json.loads(pods)["items"]:
    if p["metadata"].get("deletionTimestamp"):
        continue
    comp = p["metadata"].get("labels", {}).get("app.kubernetes.io/component") or p["metadata"]["name"]
    cs = (p.get("status", {}).get("containerStatuses") or [{}])
    out["pods"][comp] = {"uid": p["metadata"]["uid"], "images": sorted(c.get("imageID", "") for c in cs),
                         "restarts": sum(c.get("restartCount", 0) for c in cs),
                         "args": [c.get("command", []) + c.get("args", []) for c in p["spec"]["containers"]]}
json.dump(out, sys.stdout, sort_keys=True, indent=1)
'
}

# ---------------------------------------------------------------------------------------------------------------
log "study $STUDY_ID, run nonce $RUN_NONCE, $REPEATS repetition(s) of $((BLOCK_CELLS * ${#SEEDS[@]})) cells, on $CONTEXT; tooling at $(git -C "$REPO" rev-parse HEAD), dirty files $(git -C "$REPO" status --porcelain | wc -l)"
git -C "$REPO" rev-parse HEAD >"$OUT/tooling-commit.txt"

# The frozen load, checked before anything is applied.
(cd "$HERE/diagnostic" && sha256sum -c --quiet SHA256SUMS) || stop "the diagnostic traces do not match their SHA256SUMS"
for i in 1 2 3; do
  want="$(python3 -c 'import yaml,sys; print(yaml.safe_load(open(sys.argv[1]))["traceChecksum"])' "$HERE/diagnostic/manifest-off-$i.yaml")"
  [[ "$(sha256sum "$HERE/diagnostic/trace-off-$i.jsonl" | cut -d' ' -f1)" == "$want" ]] || stop "trace-off-$i does not match its manifest"
done
# The dedicated arms' traces are each block's trace cut to one tenant, derived here and checked against the sums the
# registration froze, so a dedicated cell cannot replay a trace nobody registered.
TRACES=("$HERE"/diagnostic/trace-off-{1,2,3}.jsonl)
if [[ "$STUDY_ID" == "$SAVED_STUDY_ID" || "$STUDY_ID" == "$CAPACITY_STUDY_ID" ]]; then
  python3 "$HERE/derive_traces.py" "$HERE/diagnostic" "$OUT/traces" >>"$OUT/run.log" 2>&1 ||
    stop "the dedicated arms' traces do not derive to the sums in saved/derived-traces.sha256"
  TRACES+=("$OUT"/traces/trace-{premium,contender}-{1,2,3}.jsonl)
fi
# The capacity study's 1.5x arms replay each trace with its offsets divided by 1.5, derived and checked the same way.
if [[ "$STUDY_ID" == "$CAPACITY_STUDY_ID" ]]; then
  python3 "$HERE/scale_traces.py" "$HERE/diagnostic" "$OUT/traces" >>"$OUT/run.log" 2>&1 ||
    stop "the 1.5x traces do not derive to the sums in capacity/scaled-traces.sha256"
  TRACES+=("$OUT"/traces/trace-{off,contender}-{1,2,3}-x150.jsonl)
fi
for seed in "${SEEDS[@]}"; do log "block $seed order: $(order "$seed" | tr '\n' ' ')"; done
[[ "$(order 851 | tr '\n' ' ')$(order 852 | tr '\n' ' ')$(order 853 | tr '\n' ' ')" == "$(holdcap_registered_order "$STUDY_ID")" ]] ||
  stop "the computed order differs from the one the registration states"

log "building the harness"
(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$OUT/benchharness" ./cmd/benchharness) || stop "harness build"
sha256sum "$OUT/benchharness" | cut -d' ' -f1 >"$OUT/benchharness.sha256"
for chars in 200 40000; do
  "$OUT/benchharness" print-prompt --chars "$chars" >"$OUT/.prompt-$chars.txt" || stop "print-prompt $chars"
done
python3 - "$OUT" <<'PY'
import json, sys
out = sys.argv[1]
for name, chars, tokens in (("premium", 200, 64), ("contender", 40000, 16)):
    prompt = open(f"{out}/.prompt-{chars}.txt").read().rstrip("\n")
    body = {"model": "Qwen/Qwen2.5-3B-Instruct", "stream": True, "max_tokens": tokens, "min_tokens": tokens,
            "stream_options": {"include_usage": True}, "messages": [{"role": "user", "content": prompt}]}
    json.dump(body, open(f"{out}/warmup-{name}.json", "w"))
PY

log "tenants"
k apply -f "$HERE/tenants.yaml" >>"$OUT/run.log" 2>&1 || stop "apply tenants"
k get gpuquotapolicy study-premium-1 study-standard-noisy -o yaml >"$OUT/tenants-applied.yaml" || stop "read tenants"
PREMIUM_KEY="study-p-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
CONTENDER_KEY="study-s-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
printf 'premium-1=%s\nstandard-noisy=%s\n' "$PREMIUM_KEY" "$CONTENDER_KEY" >"$EXDIR/study-keys.txt"
k -n "$GW_NS" patch secret gateway-api-keys --type merge \
  -p "{\"stringData\":{\"$PREMIUM_KEY\":\"premium-1\",\"$CONTENDER_KEY\":\"standard-noisy\"}}" >>"$OUT/run.log" 2>&1 ||
  stop "add study keys to gateway-api-keys"
for _ in $(seq 1 60); do
  n="$(k -n "$SERVE_NS" get resourcequota -o json | python3 -c 'import json,sys; print(sum(1 for q in json.load(sys.stdin)["items"] if "requests.nvidia.com/gpu" in (q.get("status",{}).get("hard") or {})))')"
  [[ "$n" -ge 3 ]] && break
  sleep 5
done
[[ "$n" -ge 3 ]] || stop "the study's two ResourceQuotas did not appear in $SERVE_NS beside serve-a's ($n with a GPU limit)"
k -n "$SERVE_NS" get resourcequota -o yaml >"$OUT/resourcequotas.yaml"

log "collector"
# The collector is the study's own Pod, so the study removes it on every exit, a stop included, rather than leaving a
# whole CPU taken on the node for whatever runs after it; finish_study also scores what a stopped run completed.
# It carries this run's label, because another study may own a Pod of this name, and that one is not ours to delete.
COLLECTOR_RUN="$(head -c 6 /dev/urandom | od -An -tx1 | tr -d ' \n')"
# Looked for before the exit trap is set, since that trap also removes the sampler's grants, which the other study still uses.
# A Pod an interrupted study left behind stops this one too, so its files are read before someone deletes it.
found="$(k -n "$COLLECTOR_NS" get pod collector --ignore-not-found -o name 2>>"$OUT/run.log")" || stop "look for an earlier collector Pod"
[[ -z "$found" ]] || stop "a collector Pod is already in $COLLECTOR_NS; delete it if no study is using it"
trap 'finish_study $?' EXIT
k create namespace "$COLLECTOR_NS" --dry-run=client -o yaml | k apply -f - >>"$OUT/run.log" 2>&1
# The collector now holds an account that can read the serving namespace, so it and its namespace run restricted.
k label namespace "$COLLECTOR_NS" --overwrite pod-security.kubernetes.io/enforce=restricted >>"$OUT/run.log" 2>&1 ||
  stop "label $COLLECTOR_NS restricted"
# The sampler runs in the collector and reads the cell's state itself, so its account may only read what a sample
# holds: the engine Pod and the InferenceDeployment in the serving namespace, and the gateway Pod in its own.
# Created under this run's label like the collector, so two studies that start together cannot share or remove a grant.
cat <<EOF | k create -f - >>"$OUT/run.log" 2>&1 || stop "sampler account (one of that name may belong to another study)"
apiVersion: v1
kind: ServiceAccount
metadata:
  name: holdcap-sampler
  namespace: $COLLECTOR_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: holdcap-sampler
  namespace: $SERVE_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [list]
  - apiGroups: [platform.lkhun9311.github.io]
    resources: [inferencedeployments]
    resourceNames: [$SERVE_INFD]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: holdcap-sampler
  namespace: $SERVE_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: holdcap-sampler}
subjects: [{kind: ServiceAccount, name: holdcap-sampler, namespace: $COLLECTOR_NS}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: holdcap-sampler
  namespace: $GW_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: holdcap-sampler
  namespace: $GW_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: holdcap-sampler}
subjects: [{kind: ServiceAccount, name: holdcap-sampler, namespace: $COLLECTOR_NS}]
EOF
# Created and not applied: apply would take over a collector that is already there.
cat <<EOF | k create -f - >>"$OUT/run.log" 2>&1 || stop "collector Pod (one of that name may belong to another study)"
apiVersion: v1
kind: Pod
metadata:
  name: collector
  namespace: $COLLECTOR_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
spec:
  serviceAccountName: holdcap-sampler
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    runAsGroup: 65534
    seccompProfile: {type: RuntimeDefault}
  volumes:
    - name: study
      emptyDir: {}
  containers:
    - name: collector
      image: $COLLECTOR_IMAGE
      command: ["sleep", "86400"]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities: {drop: [ALL]}
      volumeMounts:
        - {name: study, mountPath: /study}
      resources:
        requests: {cpu: "1", memory: 1Gi}
        limits: {cpu: "1", memory: 1Gi}
EOF
if ! k -n "$COLLECTOR_NS" wait --for=condition=Ready pod/collector --timeout=300s >>"$OUT/run.log" 2>&1; then
  # The teardown deletes the cluster, so the cause is kept here or not at all; on 2026-12-07 the stop named none.
  # Each capture may fail on its own, and under set -e a failure would exit before stop records why the study ended.
  k -n "$COLLECTOR_NS" describe pod collector >"$OUT/collector-describe.txt" 2>&1 || true
  k get events -A --sort-by=.lastTimestamp >"$OUT/events.txt" 2>&1 || true
  k describe nodes >"$OUT/nodes-describe.txt" 2>&1 || true
  stop "collector not Ready (diagnostics attempted: collector-describe.txt, events.txt, nodes-describe.txt)"
fi
k -n "$COLLECTOR_NS" get pod collector -o json >"$OUT/collector-pod.json"
in_collector mkdir -p /study
bounded kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" cp "$OUT/benchharness" collector:/study/benchharness >>"$OUT/run.log" 2>&1 || stop "copy harness"
for f in "${TRACES[@]}" "$OUT"/warmup-{premium,contender}.json; do
  bounded kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" cp "$f" "collector:/study/$(basename "$f")" >>"$OUT/run.log" 2>&1 || stop "copy $(basename "$f")"
done
in_collector chmod +x /study/benchharness
[[ "$(in_collector sha256sum /study/benchharness | cut -d' ' -f1)" == "$(cat "$OUT/benchharness.sha256")" ]] || stop "the harness in the collector is not the one built"
for f in "${TRACES[@]}"; do
  [[ "$(in_collector sha256sum "/study/$(basename "$f")" | cut -d' ' -f1)" == "$(sha256sum "$f" | cut -d' ' -f1)" ]] ||
    stop "$(basename "$f") in the collector is not the one checked against its registered sum"
done

read -r GW_POD GW_UID GW_IP _ _ _ <<<"$(gateway_pods_json | live_one)" || stop "not exactly one live gateway Pod"
GW_SVC="$(k -n "$GW_NS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')"
[[ -n "$GW_SVC" ]] || stop "no gateway Service"
GW_URL="http://$GW_SVC.$GW_NS.svc:8080"
log "gateway $GW_POD at $GW_IP; replay target $GW_URL"

read -r E_POD _ _ _ _ E_NODE <<<"$(engine_pods_json | live_one)" || stop "not exactly one live engine Pod at the start"
identity "$E_NODE" >"$OUT/identity-start.json" || stop "identity"
# The node every cell's engine must run on, because the identity just frozen names it.
STUDY_NODE="$E_NODE"
# The gateway's revision is the one its Argo Application synced, by the name config/argocd/gateway.yaml gives it.
# A cluster with Argo but no such Application is refused; only a cluster with no Argo at all (the kind rehearsal)
# falls back to the tooling's commit, so a wrong name cannot hide behind the fallback.
GATEWAY_APP=gpu-platform-gateway
GATEWAY_SHA="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["argo"].get(sys.argv[2]) or "")' "$OUT/identity-start.json" "$GATEWAY_APP")"
ARGO_APPS="$(python3 -c 'import json,sys; print(len(json.load(open(sys.argv[1]))["argo"]))' "$OUT/identity-start.json")"
if [[ "$ARGO_APPS" != 0 && -z "$GATEWAY_SHA" ]]; then
  stop "Argo runs $ARGO_APPS Application(s) but none named $GATEWAY_APP reports a synced revision"
fi
GATEWAY_IMAGE="$(python3 -c 'import json,sys; i=json.load(open(sys.argv[1]))["pods"]["gateway"]["images"]; print(i[0].split("://")[-1] if len(i)==1 else "")' "$OUT/identity-start.json")"
[[ -n "$STUDY_REHEARSAL" && "$ARGO_APPS" == 0 ]] && GATEWAY_SHA="${GATEWAY_SHA:-$(git -C "$REPO" rev-parse HEAD)}"
GATEWAY_IMAGE="$(rehearsal_ref "$GATEWAY_IMAGE" gateway)"
[[ "$GATEWAY_SHA" =~ ^[0-9a-f]{40}$ && "$GATEWAY_IMAGE" == *@sha256:* ]] || stop "cannot name the gateway build (sha '$GATEWAY_SHA', image '$GATEWAY_IMAGE')"

# set_arm brings a fresh engine up in the arm's mode: a mode change Recreates it, the same mode deletes its Pod.
set_arm() {
  local arm=$1 before_uid=$2 current
  # Cleared first, so a failure before the wait is not reported as a wait that ran out.
  ENGINE_WAIT=""
  ENGINE_READY_AT=""
  ENGINE_MOVED=""
  if [[ -n "$STUDY_REHEARSAL" ]]; then
    "$HERE/rehearse-kind.sh" set-arm "$arm" >>"$OUT/run.log" 2>&1 || return 1
  else
    current="$(k -n "$SERVE_NS" get inferencedeployment "$SERVE_INFD" -o jsonpath='{.spec.admission.mode}')"
    if [[ "$current" == "$arm" ]]; then
      k -n "$SERVE_NS" delete pod -l "app.kubernetes.io/instance=$SERVE_INFD" --wait=false >>"$OUT/run.log" 2>&1 || return 1
    elif [[ "$arm" == HoldCap ]]; then
      k -n "$SERVE_NS" patch inferencedeployment "$SERVE_INFD" --type merge \
        -p '{"spec":{"admission":{"mode":"HoldCap","maxHold":"25s"}}}' >>"$OUT/run.log" 2>&1 || return 1
    else
      k -n "$SERVE_NS" patch inferencedeployment "$SERVE_INFD" --type merge \
        -p '{"spec":{"admission":{"mode":"Off","maxHold":null}}}' >>"$OUT/run.log" 2>&1 || return 1
    fi
  fi
  # The engine may take what the cell's budget leaves after the 420 s replay, the idle and drain waits and the
  # export (about 800 s together), and never more than WAIT_ENGINE: a slow start fails the cell instead of eating
  # the margin before the card's deadline.
  local budget=$((CELL_END - $(date +%s) - 800))
  ((budget > WAIT_ENGINE)) && budget=$WAIT_ENGINE
  # The stop quotes this wait budget, not WAIT_ENGINE: on 2026-12-07 852-Off's was about 700 s and its stop said 1200 s.
  # It is the budget, not the time spent: the poll's sleep and API calls can run a little past it.
  ENGINE_WAIT=$((budget > 0 ? budget : 0))
  ((budget > 0)) || return 1
  local deadline=$((SECONDS + budget)) line st
  while ((SECONDS < deadline)); do
    sleep 10
    # The node is read before the mode and EngineInForce gates, because a replacement Pod still pulling its image on a
    # new card holds those gates closed for minutes, and that wait is what the check exists to cut short.
    if line="$(engine_pods_json | live_one)"; then
      read -r _ _ _ _ _ node <<<"$line"
      if engine_node_moved "${STUDY_NODE:-}" "$node"; then
        ENGINE_MOVED="$node"
        return 1
      fi
    fi
    st="$(k -n "$SERVE_NS" get inferencedeployment "$SERVE_INFD" -o jsonpath='{.status.admission.mode} {.status.admission.observedGeneration} {.metadata.generation}' 2>/dev/null)" || continue
    read -r m og g <<<"$st"
    [[ "$m" == "$arm" && "$og" == "$g" ]] || continue
    # The gateway binds a tier in Off only once the controller reports the rendered engine in force for this generation
    # (#365); a cell started before that would replay against an Off that binds nothing.
    ec="$(k -n "$SERVE_NS" get inferencedeployment "$SERVE_INFD" \
      -o jsonpath='{.status.conditions[?(@.type=="EngineInForce")].status} {.status.conditions[?(@.type=="EngineInForce")].observedGeneration}' 2>>"$OUT/run.log")" || continue
    [[ "$ec" == "True $g" ]] || continue
    line="$(engine_pods_json | live_one)" || continue
    read -r _ uid _ _ ready node <<<"$line"
    if engine_node_moved "${STUDY_NODE:-}" "$node"; then
      ENGINE_MOVED="$node"
      return 1
    fi
    if [[ "$ready" == ready && "$uid" != "$before_uid" ]]; then
      # When the poll first saw it, so each cell's run.log line shows how long the engine took to load.
      ENGINE_READY_AT=$(date +%s)
      return 0
    fi
  done
  return 1
}

# Each repetition is a run directory score.py reads on its own, carrying the study-wide records it needs; with one
# repetition that directory is the study's own, laid out as every earlier run was.
for ((rep = 1; rep <= REPEATS; rep++)); do
  RD="$(repetition_dir "$OUT" "$rep" "$REPEATS")"
  [[ "$RD" == "$OUT" ]] || cp "$OUT/study-id.txt" "$OUT/identity-start.json" "$OUT/benchharness.sha256" "$RD/"
done

PREV_ENGINE_UID="$(engine_pods_json | live_one | cut -d' ' -f2)"
CELL_NO=0
for ((rep = 1; rep <= REPEATS; rep++)); do
RD="$(repetition_dir "$OUT" "$rep" "$REPEATS")"
for seed in "${SEEDS[@]}"; do
  for arm in $(order "$seed"); do
    CELL_NO=$((CELL_NO + 1))
    name="$seed-$arm"
    # The engine's admission mode; for the hold-cap study's runs it is the arm itself.
    mode="$(arm_mode "$arm")"
    CN="$(collector_name "$name" "$rep" "$REPEATS")"
    D="$RD/cells/$name"
    if (($(date +%s) + CELL_BUDGET + TEARDOWN_RESERVE > STUDY_DEADLINE)); then
      stop "cell $name would not finish before the teardown reserve; the remaining cells are not started"
    fi
    mkdir -p "$D"
    CELL_END=$(($(date +%s) + CELL_BUDGET))
    log "== cell $CELL_NO: repetition $rep of $REPEATS, $name, to end by $(date -u -d "@$CELL_END" +%H:%M:%SZ)"
    meta() { python3 -c 'import json,sys; d=json.loads(sys.argv[1]); json.dump(d, open(sys.argv[2],"w"), indent=1, sort_keys=True)' "$1" "$D/cell.json"; }
    # Set once the replay is launched, from when the collector may hold rows a failure must not lose.
    REPLAY_STARTED=0
    # Recovery copies share the cell's own end, which the start rule already fits before the teardown reserve.
    cell_failed() { fail_cell "$name" "$D" "$REPLAY_STARTED" "$CELL_END" "$1" "$CN"; }

    if ! set_arm "$mode" "$PREV_ENGINE_UID"; then
      if [[ -n "$ENGINE_MOVED" ]]; then
        cell_failed "the GPU node changed: the study's engine ran on $STUDY_NODE and the new engine Pod is on $ENGINE_MOVED, a card the frozen identity does not name"
      fi
      if [[ -n "$ENGINE_WAIT" ]]; then
        cell_failed "no fresh engine in mode $mode within its wait budget of ${ENGINE_WAIT}s (what this cell's budget left, capped at WAIT_ENGINE=${WAIT_ENGINE}s)"
      fi
      cell_failed "could not ask for a fresh engine in mode $mode"
    fi
    read -r E_POD E_UID E_IP E_RESTARTS _ E_NODE <<<"$(engine_pods_json | live_one)"
    # Engine load time varied widely between the cells of 2026-12-07, and nothing recorded it per cell.
    log "cell $name: engine $E_POD ready on $E_NODE $((ENGINE_READY_AT - (CELL_END - CELL_BUDGET)))s after the cell start (when the readiness poll first saw it)"
    PREV_ENGINE_UID="$E_UID"
    # An instance ID does not name the physical card, so the card's own UUID is recorded where the engine container can
    # read it; a stub engine cannot, and its cell goes on without it.
    if bounded kubectl --context "$CONTEXT" --request-timeout=30s -n "$SERVE_NS" exec "$E_POD" -- \
      nvidia-smi --query-gpu=uuid,name,driver_version --format=csv,noheader >"$D/gpu.txt" 2>>"$OUT/run.log"; then
      log "cell $name: card $(tr '\n' ' ' <"$D/gpu.txt")"
    else
      log "cell $name: the card's UUID could not be read from the engine container"
    fi
    modes=""
    for _ in $(seq 1 30); do
      # One failed read is retried by this loop; under set -e an unguarded one would end the run with no stop.
      modes="$(backend_modes "$GW_IP")" || modes=""
      [[ "$modes" == "$([[ $mode == HoldCap ]] && echo hold-cap || echo gateway) off" ]] && break
      sleep 2
    done
    [[ "$modes" == "$([[ $mode == HoldCap ]] && echo hold-cap || echo gateway) off" ]] || cell_failed "the gateway reports '$modes' for the backend"
    args="$(k -n "$SERVE_NS" logs "$E_POD" 2>/dev/null | grep -m1 'non-default args' || true)"
    [[ -n "$args" ]] || cell_failed "the engine logged no non-default args"
    # Each cell's engine is the one measured, not only the first engine serve-ready checked and the runner discarded:
    # HoldCap with the 384 cap and Off with none, every other argument as measured.
    # A stub engine prints no vLLM arguments, so a rehearsal records the line and skips the comparison.
    printf '%s\n' "$args" >"$D/engine-args.txt"
    if [[ -z "${STUDY_REHEARSAL:-}" ]] && ! python3 "$REPO/hack/holdcap-conformance/check-engine-args.py" "$D/engine-args.txt" \
      "$([[ $mode == HoldCap ]] && echo 384 || echo 0)" Qwen/Qwen2.5-3B-Instruct >"$D/engine-args-check.txt" 2>&1; then
      cell_failed "the engine's arguments are not the measured set: $(tr '\n' ' ' <"$D/engine-args-check.txt")"
    fi
    [[ "$(k get gpuquotapolicy -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
t = {}
for p in items:
    t.setdefault(p["spec"]["tenant"], []).append((p.get("metadata", {}).get("annotations") or {}).get("platform.lkhun9311.github.io/tier", ""))
print(t.get("premium-1") == ["premium"] and t.get("standard-noisy") == [""])')" == True ]] || cell_failed "the study tenants do not resolve to one policy each with the registered tiers"
    [[ "$(k -n "$SERVE_NS" get endpointslices -l "kubernetes.io/service-name=$SERVE_INFD" -o json | python3 -c '
import json, sys
uids = {e.get("targetRef", {}).get("uid") for s in json.load(sys.stdin)["items"] for e in s.get("endpoints") or []}
print(uids == {sys.argv[1]})' "$E_UID")" == True ]] || cell_failed "the Service does not resolve to exactly the cell's engine Pod"

    for w in premium contender; do
      key="$([[ $w == premium ]] && echo "$PREMIUM_KEY" || echo "$CONTENDER_KEY")"
      want="$([[ $w == premium ]] && echo 64 || echo 16)"
      in_collector wget -qO "/study/warmup-$CN-$w.out" -T 60 --header "Authorization: Bearer $key" \
        --header "Content-Type: application/json" --post-file "/study/warmup-$w.json" "$GW_URL/v1/chat/completions" ||
        cell_failed "the $w warm-up request failed"
      # The engine's usage count decides, as in the scorer; counting content events refused whole answers whose tokens
      # the stream had merged.
      why="$(in_collector cat "/study/warmup-$CN-$w.out" | warmup_served "$want")" ||
        cell_failed "the $w warm-up did not complete in full ($why)"
    done
    engine_idle "$E_IP" 120 || cell_failed "the engine was not idle before the replay"
    metrics_whole "$E_IP:8000" "$D/metrics-engine-before.prom" || cell_failed "engine metrics before"
    metrics_whole "$GW_IP:8081" "$D/metrics-gateway-before.prom" || cell_failed "gateway metrics before"

    case "$seed" in 851) i=1 ;; 852) i=2 ;; 853) i=3 ;; esac
    archived="$HERE/diagnostic/manifest-$([[ $mode == HoldCap ]] && echo hold-cap || echo off)-$i.yaml"
    # Only a trace other than the block's full one is named to the manifest, so every hold-cap run's manifest is
    # derived exactly as before.
    trace_args=()
    trace="$(arm_trace "$arm" "$i")"
    [[ "$trace" == "trace-off-$i.jsonl" ]] || trace_args=(--trace "$OUT/traces/$trace")
    E_IMAGE="$(engine_image)" || cell_failed "read the engine image"
    python3 "$HERE/derive_manifest.py" "$archived" "$D/manifest.json" --arm "$mode" --gateway-url "$GW_URL" \
      --gateway-sha "$GATEWAY_SHA" --gateway-image "$GATEWAY_IMAGE" --engine-image "$E_IMAGE" --study "$STUDY_ID" \
      "${trace_args[@]}" ||
      cell_failed "derive manifest"
    bounded kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" cp "$D/manifest.json" "collector:/study/manifest-$CN.json" >>"$OUT/run.log" 2>&1 || cell_failed "copy manifest"


    # The sampler's four reads are made once from the collector before the replay, so a grant or route it lacks fails
    # the cell here rather than voiding it after the replay was bought; an exec that does not reach it is retried.
    ready=""
    for attempt in 1 2 3; do
      if ready_why="$(in_collector sh -c "cd /study && ./benchharness holdcap-sample --check --serve-ns $SERVE_NS \
        --deployment $SERVE_INFD --gateway-ns $GW_NS --gateway-metrics http://$GW_IP:8081/metrics" 2>&1)"; then
        ready=1
        break
      fi
      log "cell $name: sampler readiness, attempt $attempt: $ready_why"
      sleep 2
    done
    # The reason goes into cell.json as written, so the API server's quotes and the error's lines are taken out of it.
    ready_why="$(tr '\n"\\' '   ' <<<"$ready_why")"
    [[ -n "$ready" ]] || cell_failed "the sampler cannot make its reads: $ready_why"
    meta "{\"cell\":\"$name\",\"outcome\":\"running\",\"startedUnixNanos\":$(date +%s%N),\"enginePodUID\":\"$E_UID\",\"engineNode\":\"$E_NODE\",\"engineNonDefaultArgs\":$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$args")}"
    REPLAY_STARTED=1
    # The sampler starts in the same exec as the replay and runs inside the collector, so no read of the cell's state
    # crosses the API server from this machine; it ends by itself after the replay's exit file appears, or at the time
    # the replay must have ended by, and its files are copied off once with the rows (export_replay_files).
    # A reset can end the exec before or after the collector ran it, so the start is made safe to repeat.
    # The first attempt that reaches the collector makes this run's marker and launches.
    # A retry in this run finds it, while a marker left by another run has a different nonce.
    launched=""
    for attempt in 1 2 3; do
      if in_collector sh -c "cd /study && { mkdir started-$CN-$RUN_NONCE 2>/dev/null || exit 0; } && \
        rm -f replay-$CN.rc samples-$CN.jsonl sampler-reads-$CN.tsv sampler-$CN.done && \
        (nohup ./benchharness holdcap-sample --serve-ns $SERVE_NS --deployment $SERVE_INFD --gateway-ns $GW_NS \
        --gateway-metrics http://$GW_IP:8081/metrics --out samples-$CN.jsonl --reads sampler-reads-$CN.tsv \
        --stop-file replay-$CN.rc --done sampler-$CN.done --until $((CELL_END - 300)) $SAMPLER_FAULT >sampler-$CN.err 2>&1 &) && \
        (nohup ./benchharness replay --manifest manifest-$CN.json --require-provenance \
        --request-id-prefix study-$CN --target $GW_URL --api-keys premium-1=$PREMIUM_KEY,standard-noisy=$CONTENDER_KEY \
        --raw-out raw-$CN.jsonl >replay-$CN.log 2>&1; echo \$? >replay-$CN.rc) >/dev/null 2>&1 &"; then
        launched=1
        break
      fi
      log "cell $name: starting the replay, attempt $attempt failed"
      sleep 2
    done
    [[ -n "$launched" ]] || cell_failed "could not start the replay"
    # The replay may run until 300 s before the cell's end, which leaves the drain and the export their time.
    rc=""
    while (($(date +%s) < CELL_END - 300)); do
      sleep 10
      rc="$(in_collector cat "/study/replay-$CN.rc" 2>/dev/null || true)"
      [[ -n "$rc" ]] && break
    done
    # The sampler takes one more tick after the replay's exit file appears, so its done file follows within seconds.
    # A failed poll is retried, since each one is an exec through the API server, and only a sampler that never
    # finishes fails the cell: its samples would still be growing while they were copied.
    sampled=""
    for _ in $(seq 1 15); do
      if in_collector test -e "/study/sampler-$CN.done" 2>/dev/null; then
        sampled=1
        break
      fi
      sleep 2
    done
    [[ "$rc" == 0 ]] || cell_failed "the replay exited '${rc:-without finishing}'"
    [[ -n "$sampled" ]] || cell_failed "the in-cluster sampler did not finish after the replay"
    engine_idle "$E_IP" 120 || log "cell $name: the engine was not idle 120 s after the replay; the after metrics are read anyway"
    metrics_whole "$E_IP:8000" "$D/metrics-engine-after.prom" || cell_failed "engine metrics after"
    metrics_whole "$GW_IP:8081" "$D/metrics-gateway-after.prom" || cell_failed "gateway metrics after"
    export_replay_files "$CN" "$D" "$CELL_END" || cell_failed "copy the replay files off the collector"
    identity "$E_NODE" >"$D/identity-after.json" || cell_failed "identity after"
    python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["outcome"]="complete"; d["endedUnixNanos"]=int(sys.argv[2]); json.dump(d, open(sys.argv[1],"w"), indent=1, sort_keys=True)' "$D/cell.json" "$(date +%s%N)"
    (cd "$D" && sha256sum raw.jsonl raw.jsonl.sender.json raw.jsonl.status.json samples.jsonl sampler-reads.tsv metrics-*.prom manifest.json identity-after.json cell.json >SHA256SUMS)
    log "cell $name complete: $(wc -l <"$D/raw.jsonl") rows, $(wc -l <"$D/samples.jsonl") samples"
    if ! same_identity "$OUT/identity-start.json" "$D/identity-after.json"; then
      stop "the frozen identity changed after cell $name"
    fi
    # A cell its study's own checks void cannot count, so the run stops here rather than buying the cells after it; a
    # valid cell that misses a registered line is an outcome and goes on.
    if ! why="$(python3 "$HERE/cell_check.py" "$RD" "$name" 2>&1)"; then
      stop "cell $name is invalid by its study's own checks: $(tr '\n' ';' <<<"$why")"
    fi
  done
done
done

log "all $CELL_NO cells complete; scoring each repetition on its own"
# score.py exits 0 for "observed on these traces" and 1 for "not met" or "inconclusive": both are verdicts, and the
# run that produced them succeeded. Anything else, or no verdict line, means the evidence could not be scored.
# score_saved.py and score_capacity.py keep the same contract with their own verdicts, and the contender report belongs to
# the hold-cap study only.
SCORER="$(holdcap_scorer "$STUDY_ID")"
# Each repetition gets its own verdict and report; verdicts.txt lists them side by side and never combines them.
: >"$OUT/verdicts.txt"
for ((rep = 1; rep <= REPEATS; rep++)); do
  RD="$(repetition_dir "$OUT" "$rep" "$REPEATS")"
  set +e
  python3 "$HERE/$SCORER" "$RD" >"$RD/verdict.txt" 2>"$RD/score.err"
  rc=$?
  set -e
  tee -a "$OUT/run.log" <"$RD/verdict.txt"
  if [[ "$rc" != 0 && "$rc" != 1 ]] || ! head -1 "$RD/verdict.txt" | grep -q '^verdict: '; then
    stop "the scorer exited $rc without a verdict for repetition $rep; see $RD/score.err"
  fi
  printf 'repetition %s: %s\n' "$rep" "$(head -1 "$RD/verdict.txt")" >>"$OUT/verdicts.txt"
  if [[ "$SCORER" == score.py ]]; then
    python3 "$HERE/report.py" "$RD" >"$RD/report.txt" 2>>"$RD/score.err" || log "repetition $rep: the contender report failed; see score.err"
  fi
done
exit 0
