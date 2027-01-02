#!/usr/bin/env bash
# Which gateway log lines are lost in a failure, and is anybody told (issue #1144)?
#
#   bash hack/log-loss/run.sh                  every registered cell REPS times on a kind cluster of its own, no GPU
#   REPS=1 bash hack/log-loss/run.sh           a rehearsal, which score.py calls one
#
# docs/superpowers/specs/2026-12-28-log-loss-registration.md registers the cells, and hack/log-loss/score.py judges them.
# The gateway and its collector are alone on a worker; what must outlive the faults is on the control plane: the store, the
# log check, Prometheus, the stub engines and the client.
# The node cell kills its worker and never brings it back, so every repetition has a worker of its own.
#
#   OUT=dir        where the evidence goes; it must not exist yet, and it does not belong in the repository
#   CELLS="a b"    runs only these; the verdict is then NO RESULT, because the others are missing
#   KEEP=1         leaves the cluster up
#   CLUSTER=name   the kind cluster to create; only a cluster this run created is touched
#   MIN_AVAIL_GIB  refuses to start with less memory available (default 12)
#
# Expected: about ten minutes of setup and six for each cell, and 3 GiB.
# Exit 0 every prediction holds, 1 one is refuted, 2 no result or a setup that failed.
set -uo pipefail
CLUSTER=${CLUSTER:-log-loss-$(date -u +%H%M%S)-$$}
if [ "$CLUSTER" = platform ]; then
  echo "this run kills its nodes, so it never uses the cluster named platform" >&2
  exit 2
fi
cd "$(dirname "$0")/../.." || exit 2
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh || exit 2

REPS=${REPS:-3}
[[ $REPS =~ ^[1-9]$ ]] || { echo "REPS must be a digit from 1 to 9" >&2; exit 2; }
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}
KCTX=kind-$CLUSTER
CP=$CLUSTER-control-plane
KIND_NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
CLIENT_BASE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
PROM_BASE=prom/prometheus@sha256:63805ebb8d2b3920190daf1cb14a60871b16fd38bed42b857a3182bc621f4996
SYS=gpu-platform-control-plane-system
LOGS=incident-logs
CNS=log-loss
OP=deploy/gpu-platform-control-plane-controller-manager
TAG=log-loss
OUT=${OUT:-${TMPDIR:-/tmp}/log-loss-$(date -u +%Y%m%dT%H%M%SZ)}
[ ! -e "$OUT" ] || { echo "$OUT exists" >&2; exit 2; }
mkdir -p "$OUT" || exit 2
LOG=$OUT/log.txt
# The cluster's credentials and the tokens stay out of the evidence.
SECRET=$(mktemp -d) || exit 2
export KUBECONFIG=$SECRET/kubeconfig
OWN_CLUSTER=0
PIDS=()

log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
run() { echo "+ $*" >>"$LOG"; "$@" >>"$LOG" 2>&1; }
k() { kubectl --context "$KCTX" "$@"; }
clock() { date +%s.%N; }
random() { head -c 18 /dev/urandom | base64 | tr -d '/+='; }
# shellcheck disable=SC2317,SC2329 # invoked by the EXIT trap
teardown() {
  local p
  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done
  if [ "$OWN_CLUSTER" = 1 ]; then
    if [ "${KEEP:-0}" = 1 ]; then
      log "KEEP=1: $CLUSTER stays, with its kubeconfig at $KUBECONFIG"
      return
    fi
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
  rm -rf "$SECRET"
}
die() {
  log "SETUP FAILED at: $*"
  if [ "$OWN_CLUSTER" = 1 ]; then
    { k get nodes -o wide; k get pods -A -o wide; k get events -A | tail -40; k -n "$SYS" logs deploy/gateway --tail=40; k -n "$LOGS" logs -l app=log-check --tail=20; } >"$OUT/failure.txt" 2>&1
  fi
  exit 2
}
trap teardown EXIT
trap 'exit 2' INT TERM
wait_for() {
  local what=$1 deadline=$((SECONDS + $2))
  shift 2
  while ((SECONDS < deadline)); do
    "$@" && return 0
    sleep 1
  done
  log "  timed out waiting for $what"
  return 1
}
until_time() { python3 -c 'import sys, time; time.sleep(max(0.0, float(sys.argv[1]) + float(sys.argv[2]) - time.time()))' "$1" "$2"; }

for tool in docker kind kubectl jq python3 go "$KUSTOMIZE"; do
  command -v "$tool" >/dev/null || die "missing tool $tool"
done
avail_kib=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
((avail_kib >= ${MIN_AVAIL_GIB:-12} * 1024 * 1024)) || die "MemAvailable is $((avail_kib / 1024)) MiB, under ${MIN_AVAIL_GIB:-12} GiB"
REGISTERED=$(python3 -B hack/log-loss/cells.py) || die "read the cells"
constant() { python3 -B -c 'import sys; sys.path.insert(0, "hack/log-loss"); import cells; print(getattr(cells, sys.argv[1]))' "$1"; }
BEFORE_S=$(constant BEFORE_S) FAULT_S=$(constant FAULT_S) AFTER_S=$(constant AFTER_S) DRAIN_S=$(constant DRAIN_S)
[ -n "$DRAIN_S" ] || die "read the times"
for c in ${CELLS:-}; do
  grep -q "^$c " <<<"$REGISTERED" || die "no cell is called $c"
done
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_files=$(git status --porcelain -- api internal cmd config hack/log-loss Dockerfile Dockerfile.gateway Dockerfile.platformctl Dockerfile.benchharness | wc -l)"
  echo "node_image=$KIND_NODE_IMAGE reps=$REPS"
} >"$OUT/provenance.txt"
log "cluster $CLUSTER, evidence in $OUT"

log "== images"
run docker build -t "controller:$TAG" -f Dockerfile . || die "operator image"
run docker build -t "gateway:$TAG" -f Dockerfile.gateway . || die "gateway image"
run docker build -t "platformctl:$TAG" -f Dockerfile.platformctl . || die "platformctl image"
run docker build -t "benchharness:$TAG" -f Dockerfile.benchharness . || die "stub image"
# One label more than its base, so kind loads one plain image and not the base's index of many.
printf 'FROM %s\nLABEL log-loss=client\n' "$CLIENT_BASE" | run docker build -t "log-loss-client:$TAG" - || die "client image"
printf 'FROM %s\nLABEL log-loss=prometheus\n' "$PROM_BASE" | run docker build -t "log-loss-prometheus:$TAG" - || die "prometheus image"
CGO_ENABLED=0 run go build -o "$SECRET/platformctl" ./cmd/platformctl || die "platformctl"

log "== cluster"
{
  printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n  - role: control-plane\n'
  for _ in $(seq "$REPS"); do printf '  - role: worker\n'; done
} >"$OUT/kind-config.yaml"
run ko_create "$CLUSTER" "$KO_MARK" --image "$KIND_NODE_IMAGE" --config "$OUT/kind-config.yaml" --kubeconfig "$KUBECONFIG" --wait 180s || die "kind create"
OWN_CLUSTER=1
mapfile -t WORKERS < <(k get nodes -l '!node-role.kubernetes.io/control-plane' -o json | jq -r '.items[].metadata.name' | sort)
[ "${#WORKERS[@]}" = "$REPS" ] || die "a worker for each repetition"
run docker update --memory 5g --memory-swap 5g "$CP" || die "cap the control plane's memory"
run docker update --memory 1536m --memory-swap 1536m "${WORKERS[@]}" || die "cap the workers' memory"
run kind load docker-image "gateway:$TAG" --name "$CLUSTER" || die "load the gateway"
run kind load docker-image "controller:$TAG" "platformctl:$TAG" "benchharness:$TAG" "log-loss-client:$TAG" "log-loss-prometheus:$TAG" --name "$CLUSTER" --nodes "$CP" || die "load the images"
# What must outlive the faults runs here, and the scheduler keeps nothing off it.
run k taint node "$CP" node-role.kubernetes.io/control-plane- || die "let the control plane run Pods"
run k cordon "${WORKERS[@]}" || die "keep the setup off the workers"
ON_CP="{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"$CP\"}}}}}"

for d in kube-system/coredns local-path-storage/local-path-provisioner; do
  run k -n "${d%/*}" patch "deploy/${d#*/}" --type=merge -p "$ON_CP" && run k -n "${d%/*}" rollout status "deploy/${d#*/}" --timeout=120s || die "keep $d on the control plane"
done

log "== operator, stub engines and the gateway"
for d in crd operator gateway; do kubectl kustomize "config/$d" >"$OUT/$d.yaml" || die "render $d"; done
run k apply --server-side -f config/kueue-crds -f "$OUT/crd.yaml" || die "CRDs"
run k wait --for=condition=Established crd --all --timeout=60s || die "CRDs Established"
for n in "$SYS" "$CNS" serve-a serve-b; do run k create namespace "$n" || die "namespace $n"; done
run k apply --server-side -f "$OUT/operator.yaml" || die "operator"
run k -n "$SYS" set image "$OP" "*=controller:$TAG" || die "operator image set"
run k -n "$SYS" patch "$OP" --type=merge -p "$ON_CP" || die "keep the operator on the control plane"
run k -n "$SYS" rollout status "$OP" --timeout=240s || die "operator rollout"
for t in a b; do
  k apply -f - >>"$LOG" 2>&1 <<EOF || die "tenant team-$t"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: team-$t}
spec:
  tenant: team-$t
  targetNamespace: serve-$t
  gpuClass: l40s
  limits: {gpuCount: 1}
  rateLimit: {requestsPerMinute: 600000, burst: 10000}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: stub, namespace: serve-$t}
spec:
  model: {name: stub, storageUri: "stub://profile?tokens=8&ttft-ms=5&itl-ms=2&usage=request"}
  image: benchharness:$TAG
  gpuCount: 0
  replicas: 1
  port: 8090
  admission: {mode: "Off"}
EOF
done
KEY_A=$(random) KEY_B=$(random) USAGE_TOKEN=$(random) WRITER=$(random) READER=$(random)
run k -n "$CNS" create secret generic keys --from-file=team-a=<(printf %s "$KEY_A") --from-file=team-b=<(printf %s "$KEY_B") \
  --from-file=usage-token=<(printf %s "$USAGE_TOKEN") --from-file=reader=<(printf %s "$READER") || die "the client's keys"
printf '{"apiVersion":"v1","kind":"Secret","metadata":{"name":"gateway-api-keys","namespace":"%s"},"stringData":{"%s":"team-a","%s":"team-b"}}' \
  "$SYS" "$KEY_A" "$KEY_B" | k apply -f - >>"$LOG" 2>&1 || die "api keys"
run k -n "$SYS" create secret generic usage-token --from-file=token=<(printf %s "$USAGE_TOKEN") || die "usage token"
run k -n "$SYS" create configmap usage-prices --from-file=usage-prices.json=config/gateway/usage-prices.json || die "prices"
# The gateway runs only on the worker of this repetition.
use_worker() {
  run k label node "$1" log-loss=gateway --overwrite
}
use_worker "${WORKERS[0]}" || die "label the first worker"
run k apply --server-side -f "$OUT/gateway.yaml" || die "gateway"
run k -n "$SYS" patch deploy/gateway --type=json -p '[
  {"op":"add","path":"/spec/template/spec/nodeSelector","value":{"log-loss":"gateway"}},
  {"op":"replace","path":"/spec/template/spec/containers/0/image","value":"gateway:'"$TAG"'"},
  {"op":"add","path":"/spec/template/spec/containers/0/args","value":["--admission-mode=off","--request-log","--zap-devel=false","--usage-ledger-path=/var/lib/usage/usage.db","--usage-prices-path=/etc/usage/usage-prices.json","--usage-bearer-token-file=/etc/usage-token/token"]},
  {"op":"add","path":"/spec/template/spec/volumes","value":[{"name":"usage","emptyDir":{}},{"name":"prices","configMap":{"name":"usage-prices"}},{"name":"usage-token","secret":{"secretName":"usage-token"}}]},
  {"op":"add","path":"/spec/template/spec/containers/0/volumeMounts","value":[{"name":"usage","mountPath":"/var/lib/usage"},{"name":"prices","mountPath":"/etc/usage","readOnly":true},{"name":"usage-token","mountPath":"/etc/usage-token","readOnly":true}]}
]' || die "gateway patch"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "gateway usage service"
apiVersion: v1
kind: Service
metadata: {name: gateway-usage, namespace: $SYS}
spec:
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: metrics, port: 8081, targetPort: 8081}]
EOF

log "== the log store, the collector and the log check"
run k apply -f config/incident-logs/namespace.yaml || die "namespace $LOGS"
run k -n "$LOGS" create secret generic log-store-tokens --from-file=writer=<(printf %s "$WRITER") --from-file=reader=<(printf %s "$READER") || die "the store's tokens"
"$KUSTOMIZE" build config/incident-logs | sed "s/image: platformctl:latest/image: platformctl:$TAG/" >"$OUT/incident-logs.yaml" || die "render incident-logs"
run k apply -f "$OUT/incident-logs.yaml" || die "incident-logs"
run k -n "$LOGS" patch statefulset/log-store --type=merge -p "$ON_CP" || die "keep the store on the control plane"
run k -n "$LOGS" patch deploy/log-check --type=merge -p "$ON_CP" || die "keep the log check on the control plane"
run k -n "$LOGS" rollout status statefulset/log-store --timeout=300s || die "log store"
run k -n "$LOGS" rollout status daemonset/log-collector --timeout=300s || die "log collector"
run k -n "$LOGS" rollout status deploy/log-check --timeout=300s || die "log check"

log "== Prometheus and the client"
python3 - config/prometheus/gateway_rules.yaml "$SECRET/rules.yaml" <<'PY' || die "the alert rules"
import sys, yaml
yaml.safe_dump({"groups": yaml.safe_load(open(sys.argv[1]))["spec"]["groups"]}, open(sys.argv[2], "w"))
PY
# The two scrape jobs do what the PodMonitors of config/prometheus ask of the operator.
cat >"$SECRET/prometheus.yml" <<EOF
global: {scrape_interval: 15s, evaluation_interval: 15s}
rule_files: [/etc/prometheus/rules.yaml]
scrape_configs:
  - job_name: gateway
    kubernetes_sd_configs: [{role: pod, namespaces: {names: [$SYS]}}]
    relabel_configs: &pod
      - {source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics, action: keep}
      - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
      - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
      - {source_labels: [__meta_kubernetes_pod_container_name], target_label: container}
  - job_name: log-check
    honor_labels: true
    kubernetes_sd_configs: [{role: pod, namespaces: {names: [$LOGS]}}]
    relabel_configs: *pod
  # Its own metrics say whether it went on evaluating the rules.
  - job_name: prometheus
    static_configs: [{targets: ["localhost:9090"]}]
EOF
run k -n "$CNS" create configmap prometheus --from-file="$SECRET/prometheus.yml" --from-file="$SECRET/rules.yaml" || die "Prometheus config"
run k -n "$CNS" create configmap client --from-file=hack/log-loss/client.py --from-file=hack/log-loss/cells.py || die "client script"
run k label namespace "$CNS" metrics=enabled incident-logs=reader || die "let the client's namespace read"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "Prometheus and client"
apiVersion: v1
kind: ServiceAccount
metadata: {name: prometheus, namespace: $CNS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: log-loss-prometheus}
rules: [{apiGroups: [""], resources: [pods], verbs: [get, list, watch]}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: log-loss-prometheus}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: log-loss-prometheus}
subjects: [{kind: ServiceAccount, name: prometheus, namespace: $CNS}]
---
apiVersion: v1
kind: Pod
metadata: {name: prometheus, namespace: $CNS}
spec:
  nodeName: $CP
  # Its samples are in the container, so a second start would lose them, and score.py then has no result.
  restartPolicy: Never
  serviceAccountName: prometheus
  containers:
    - name: prometheus
      image: log-loss-prometheus:$TAG
      imagePullPolicy: Never
      args: [--config.file=/etc/prometheus/prometheus.yml, --storage.tsdb.path=/prometheus]
      volumeMounts: [{name: conf, mountPath: /etc/prometheus}]
  volumes: [{name: conf, configMap: {name: prometheus}}]
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $CNS}
spec:
  nodeName: $CP
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  containers:
    - name: client
      image: log-loss-client:$TAG
      imagePullPolicy: Never
      command: [sleep, infinity]
      env: [{name: PYTHONDONTWRITEBYTECODE, value: "1"}]
      volumeMounts:
        - {name: script, mountPath: /script}
        - {name: keys, mountPath: /keys}
        - {name: work, mountPath: /work}
  volumes:
    - {name: script, configMap: {name: client}}
    - {name: keys, secret: {secretName: keys}}
    - {name: work, emptyDir: {}}
EOF
run k -n "$CNS" wait --for=condition=Ready pod/client pod/prometheus --timeout=120s || die "Prometheus and client Ready"
k -n "$CNS" exec -i client -- sh -c 'cat >/work/platformctl && chmod 755 /work/platformctl' <"$SECRET/platformctl" || die "platformctl in the client"
in_client() { k -n "$CNS" exec client -- "$@"; }
# In the client's Pod and not under kubectl, so a broken stream to the API server does not end it.
start_in_client() {
  # shellcheck disable=SC2016 # the Pod's shell expands them
  k -n "$CNS" exec client -- sh -c 'f=$1; shift; nohup python3 /script/client.py "$@" >"$f" 2>&1 &' sh "$@"
}
gateway_url=gateway.$SYS.svc
# shellcheck disable=SC2329 # wait_for calls it
serves() {
  in_client python3 -c '
import json, sys, urllib.request
for t in ("team-a", "team-b"):
    r = urllib.request.Request(f"http://{sys.argv[1]}:8080/v1/chat/completions", json.dumps({"model": "stub", "messages": [{"role": "user", "content": "x"}]}).encode(),
        {"Authorization": "Bearer " + open(f"/keys/{t}").read(), "Content-Type": "application/json", "X-Request-Id": "warm-up"})
    urllib.request.urlopen(r, timeout=5).read()' "$gateway_url" >>"$LOG" 2>&1
}
for t in a b; do
  wait_for "the stub of team-$t" 180 k -n "serve-$t" get deploy/stub -o name >>"$LOG" 2>&1 || die "stub of team-$t"
  run k -n "serve-$t" rollout status deploy/stub --timeout=180s || die "stub of team-$t"
done
# Only the gateway asks for a worker from here on.
run k uncordon "${WORKERS[@]}" || die "give the workers back"

# store_size prints the store's own counters, which it serves on the Pod's loopback only.
store_size() {
  local port=19429 pid out
  k -n "$LOGS" port-forward pod/log-store-0 "$port:9429" >>"$LOG" 2>&1 &
  pid=$!
  sleep 3
  out=$(curl -sS "http://127.0.0.1:$port/metrics" 2>>"$LOG" | python3 -c '
import json, sys
size, rows, seen = 0, 0, set()
for line in sys.stdin:
    if line.startswith(("vl_compressed_data_size_bytes{type=\"storage", "vl_data_size_bytes{type=\"indexdb")):
        size += float(line.split()[-1])
        seen.add("bytes")
    if line.startswith("vl_storage_rows{"):
        rows += float(line.split()[-1])
        seen.add("rows")
# A page that did not come has no counter, which is not a store that holds nothing.
print(json.dumps({"bytes": size, "rows": rows} if len(seen) == 2 else None))')
  kill "$pid" 2>/dev/null
  echo "$out"
}
collector_on() { k -n "$LOGS" get pods -l app=log-collector --field-selector "spec.nodeName=$1" -o json; }
# shellcheck disable=SC2329 # wait_for calls it
collector_gone() { [ "$(collector_on "$1" | jq '.items | length')" = 0 ]; }
collector_restarts() { collector_on "$1" | jq '[.items[].status.containerStatuses[]?.restartCount] | add // 0'; }

# shellcheck disable=SC2329 # wait_for calls it
collector_restarted() { [ "$(collector_restarts "$1")" -gt "$2" ]; }

# The faults; each says when it began and, but for the node, when it was over.
break_it() {
  case $1 in
    -) ;;
    store) run k -n "$LOGS" scale statefulset/log-store --replicas=0 && run k -n "$LOGS" wait --for=delete pod/log-store-0 --timeout=60s ;;
    # A node selector no node has: the DaemonSet's Pod goes and none takes its place.
    collector)
      run k -n "$LOGS" patch daemonset/log-collector --type=merge -p '{"spec":{"template":{"spec":{"nodeSelector":{"log-loss":"nowhere"}}}}}' &&
        wait_for "the collector to go" 60 collector_gone "$2"
      ;;
    collector-kill)
      local id
      # The collector's own process by its container, so no other process of the node is meant.
      id=$(docker exec "$2" crictl ps -q --name '^collector$') && [ -n "$id" ] &&
        id=$(docker exec "$2" crictl inspect -o go-template --template '{{.info.pid}}' "$id") && [[ $id =~ ^[0-9]+$ ]] && run docker exec "$2" kill -9 "$id"
      ;;
    node)
      [[ " ${WORKERS[*]} " == *" $2 "* ]] && run docker kill "$2"
      ;;
  esac
}
mend_it() {
  case $1 in
    store) run k -n "$LOGS" scale statefulset/log-store --replicas=1 && run k -n "$LOGS" rollout status statefulset/log-store --timeout=120s ;;
    collector)
      run k -n "$LOGS" patch daemonset/log-collector --type=json -p '[{"op":"remove","path":"/spec/template/spec/nodeSelector"}]' &&
        run k -n "$LOGS" rollout status daemonset/log-collector --timeout=120s
      ;;
    collector-kill) wait_for "the collector to start again" 60 collector_restarted "$2" "$3" ;;
  esac
}
# watch_rotation prints the names of the gateway's log files every five seconds; the kubelet puts a time in each rotated one.
watch_rotation() {
  while sleep 5; do
    docker exec "$1" sh -c "ls /var/log/pods/${SYS}_$2_*/gateway/" 2>/dev/null
  done
}

# one_cell leaves what evidence there is; score.py decides whether it is enough.
one_cell() {
  local rep=$1 name=$2 rate=$3 flood=$4 fault=$5 node=$6 d=$OUT/$1-$2 w=/work/$1-$2 prefix pod begin at restored end before after_kill length rotate_pid id prom_ip store_started
  mkdir "$d" || return 1
  prefix=r$rep-$name
  length=$((BEFORE_S + FAULT_S + AFTER_S))
  # A gateway of its own, so its log file is new and an alert names the cell by its Pod.
  run k -n "$SYS" rollout restart deploy/gateway && run k -n "$SYS" rollout status deploy/gateway --timeout=180s || return 1
  pod=$(k -n "$SYS" get pods -l app.kubernetes.io/component=gateway --field-selector status.phase=Running -o json |
    jq -r --arg n "$node" '[.items[] | select(.metadata.deletionTimestamp == null and .spec.nodeName == $n)] | if length == 1 then .[0].metadata.name else empty end')
  [ -n "$pod" ] || { log "  no one gateway Pod on $node"; return 1; }
  wait_for "the gateway to serve" 60 serves || return 1
  in_client mkdir -p "$w" || return 1
  start_in_client "$w/ledger.err" ledger --out "$w/ledger.jsonl" --namespace "$SYS" --stop "$w/stop-ledger" || return 1
  start_in_client "$w/watch.err" watch --out "$w/watch.jsonl" --flood "$flood" --cell "$prefix" --stop "$w/stop-watch" || return 1
  watch_rotation "$node" "$pod" >"$d/files.txt" &
  rotate_pid=$!
  PIDS+=("$rotate_pid")
  before=$(collector_restarts "$node")
  begin=$(clock)
  start_in_client "$w/load.err" load --out "$w/load.jsonl" --cell "$prefix" --host "$gateway_url" --rate "$rate" --seconds "$length" --flood "$flood" || return 1
  until_time "$begin" "$BEFORE_S"
  # For the store and the collector the time is taken once they are gone; the kills are over when their command returns.
  [ "$fault" != node ] && [ "$fault" != collector-kill ] || at=$(clock)
  break_it "$fault" "$node" || { log "  the fault of $name could not be made"; return 1; }
  at=${at:-$(clock)}
  # The fault ends when it is taken away and not when Kubernetes reports the Pod ready, since lines can arrive in between.
  # A kill is over at once.
  [ "$fault" = collector-kill ] || until_time "$at" "$FAULT_S"
  restored=$(clock)
  mend_it "$fault" "$node" "$before" || return 1
  [ "$fault" != collector-kill ] || after_kill=$(collector_restarts "$node")
  wait_for "the load to end" $((length + 60)) in_client grep -q '"closed"' "$w/load.jsonl" 2>>"$LOG" || return 1
  # The end of a gateway that stops in good order is part of the healthy cell: it must raise nothing either.
  if [ "$name" = healthy ]; then
    in_client touch "$w/stop-ledger" && wait_for "the ledger's copy" 30 in_client grep -q '"closed"' "$w/ledger.jsonl" || return 1
    run k -n "$SYS" rollout restart deploy/gateway && run k -n "$SYS" rollout status deploy/gateway --timeout=180s || return 1
  fi
  sleep "$DRAIN_S"
  end=$(clock)
  kill "$rotate_pid" 2>/dev/null
  in_client touch "$w/stop-ledger" "$w/stop-watch" || return 1
  wait_for "the records to close" 60 in_client sh -c "tail -qn1 $w/ledger.jsonl $w/watch.jsonl | grep -c closed | grep -qx 2" || return 1
  in_client python3 /script/client.py dump --out "$w/stored.jsonl" --cell "$prefix" >>"$LOG" 2>&1 || return 1
  id=$(in_client python3 /script/client.py pick --load "$w/load.jsonl" --ledger "$w/ledger.jsonl" --stored "$w/stored.jsonl" --at "$at" --killed "$([ "$fault" = node ] && echo "$at" || echo 0)") || return 1
  in_client python3 /script/client.py report --out "$w/report.json" --id "$id" --namespace "$SYS" >>"$LOG" 2>&1 || return 1
  # The last start of the store, taken after its last reader: score.py must know that it kept what it held through all of them.
  store_started=$(k -n "$LOGS" get pod log-store-0 -o json | jq -e '[.status.containerStatuses[].state.running.startedAt | fromdate] | max') || return 1
  k -n "$CNS" exec client -- tar -C "$w" -cf - . | tar -C "$d" -xf - || return 1
  gzip -9 <"$d/stored.jsonl" >"$d/stored.jsonl.gz"
  prom_ip=$(k -n "$CNS" get pod prometheus -o jsonpath='{.status.podIP}')
  : >"$d/samples.parts"
  # A range query repeats the last sample for five minutes, so a scrape that stopped would not show.
  # A range selector gives the samples themselves, each with the time it was taken.
  # The failures are read once more after the end: a counter that is still zero then says that no evaluation before it failed.
  while [ "$(date +%s)" -lt "$((${end%.*} + 20))" ]; do sleep 1; done
  local q until
  for q in 'alerts=ALERTS{alertstate="firing"}' 'written=gpuaas_gateway_request_log_lines_total' 'newest=gpuaas_log_check_newest_line_timestamp_seconds' 'missing=gpuaas_log_check_lines_missing' 'silent=gpuaas_log_check_silent' \
    'evaluated=prometheus_rule_group_last_evaluation_timestamp_seconds{rule_group=~".*;gateway[.]logs"}' 'failed=prometheus_rule_evaluation_failures_total{rule_group=~".*;gateway[.]logs"}' 'checked=gpuaas_log_check_last_success_timestamp_seconds'; do
    until=$end
    [ "${q%%=*}" != failed ] || until=$((${end%.*} + 20))
    k -n "$CNS" exec -i client -- python3 -c '
import json, sys, urllib.parse, urllib.request
name, _, q = sys.argv[1].partition("=")
begin, end = float(sys.argv[3]), float(sys.argv[4])
url = f"http://{sys.argv[2]}:9090/api/v1/query?" + urllib.parse.urlencode({"query": f"{q}[{int(end - begin) + 1}s]", "time": end})
print(json.dumps({name: json.load(urllib.request.urlopen(url, timeout=20))}))' "$q" "$prom_ip" "$begin" "$until" >>"$d/samples.parts" 2>>"$LOG" || return 1
  done
  jq -s add "$d/samples.parts" >"$d/samples.json" && rm "$d/samples.parts" || return 1
  jq -n --arg cell "$name" --argjson rep "$rep" --arg prefix "$prefix" --arg pod "$pod" --argjson begin "$begin" --argjson fault "$at" --argjson restored "$restored" --argjson end "$end" \
    --argjson rotated "$(sed -nE 's/^0\.log\.([0-9]{8}-[0-9]{6})(\.gz)?$/\1/p' "$d/files.txt" | sort -u | jq -R . | jq -sc .)" --argjson restarts "$((${after_kill:-$before} - before))" --argjson store_started "$store_started" \
    '{cell: $cell, rep: $rep, prefix: $prefix, pod: $pod, begin: $begin, fault: $fault, restored: $restored, end: $end, rotated: $rotated, collector_restarts: $restarts, store_started: $store_started}' >"$d/meta.json"
}

BEFORE=$(store_size)
for rep in $(seq "$REPS"); do
  node=${WORKERS[$((rep - 1))]}
  use_worker "$node" || die "label $node"
  while read -r name rate flood fault; do
    [ -z "${CELLS:-}" ] || [[ " $CELLS " == *" $name "* ]] || continue
    log "== repetition $rep, $name"
    # Its own standard input, so nothing in the cell reads the list of cells.
    one_cell "$rep" "$name" "$rate" "$flood" "$fault" "$node" </dev/null || log "  $name left no whole record"
    if [ "$fault" = node ] && [ "$rep" -lt "$REPS" ]; then
      # A lost node keeps its Pod for as long as the object stands, and the next gateway waits for that Pod.
      run k delete node "$node" --wait=false
      run k -n "$SYS" delete pod -l app.kubernetes.io/component=gateway --force --grace-period=0
    fi
  done <<<"$REGISTERED"
done
# The store writes what it holds in memory within seconds.
sleep 10
jq -n --argjson before "${BEFORE:-null}" --argjson after "$(store_size || echo null)" '{before: $before, after: $after}' >"$OUT/cost.json"

log "== verdict"
python3 -B hack/log-loss/score.py "$OUT" --reps "$REPS" | tee "$OUT/score.txt"
exit "${PIPESTATUS[0]}"
