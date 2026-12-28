#!/usr/bin/env bash
# Runs the late-autoscaling study on a cluster that exists (issue 1125); it buys nothing itself.
# Registration: docs/superpowers/specs/2026-12-26-late-autoscaling-design.md
#
# Usage: CONTEXT=... OUT=... DEADLINE=<epoch second> LATE_NODES=<script> hack/autoscale-late/run.sh prepare|run
#   prepare  what needs no GPU: the operator's weight cache, the quota, the client, and the server's answer to every arm
#   run      the nodes' check, the calibration, the starts, the plan, every cell and the score, stopping at the first that is no result
# LATE_NODES is called as "down NODE" to remove that node, as "up" to bring one node more, as "check" before anything is bought,
# and as "kept" while both nodes are there, to learn that neither was taken back or replaced.
# It stands in for a cluster autoscaler, which this repository does not have, and "up" is called only once a Pod found no room.
# hack/eks-gitops-session.sh STUDY=late calls both on EKS, and hack/autoscale-late/rehearse-kind.sh on a throwaway kind cluster.
# OPERATOR_IMAGE and GATEWAY_IMAGE are the pinned images built from this study's source, and prepare refuses a cluster that runs others.
# LATE_REHEARSAL=1, LATE_ENGINE and LATE_REHEARSAL_REPS belong to the rehearsal, and the session refuses them.
set -euo pipefail
cd "$(dirname "$0")/../.."
: "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}"
HERE=hack/autoscale-late
REHEARSAL=${LATE_REHEARSAL:-0}
ENGINE=${LATE_ENGINE:-$HERE/engine.yaml}
CONTRACT=experiments/gateway-sustained-capacity/contract.json
# The Applications whose automated sync would undo or change what the study measures; the root first, because it would put the others' back.
SYNCED=(gpu-platform-root gpu-platform-operator gpu-platform-gateway gpu-platform-crds)
NS=serve-a NAME=late CLIENT_NS=late-client SYS=gpu-platform-control-plane-system
CACHE_DIR=/var/lib/gpuaas/hf-cache
CLIENT_IMAGE=${LATE_CLIENT_IMAGE:-docker.io/library/python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016}
# A new node takes minutes to join and to pull 9 GB, and nothing else here takes as long.
ENGINE_WAIT_S=${LATE_ENGINE_WAIT_S:-1800}
# Argo CD and the operator make what the study works on, in their own time.
OBJECT_WAIT_S=${LATE_OBJECT_WAIT_S:-300}
SIGNAL_WAIT_S=${LATE_SIGNAL_WAIT_S:-120}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/run.log
MODEL=$(sed -n '/^  model:/,/^  image:/s/^    name: //p' "$ENGINE")
ENGINE_PORT=$(sed -n 's/^  port: //p' "$ENGINE")
export ENGINE_PORT
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
kl() { kubectl --context "$CONTEXT" "$@"; }
in_client() { k -n "$CLIENT_NS" exec client -- "$@"; }
log() { printf '%s  %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG"; }
die() {
  echo "$*" >"$OUT/STOPPED"
  echo "run.sh: $*" >&2
  exit 1
}
wait_until() { # SECONDS COMMAND...
  local end=$(($(date +%s) + $1))
  shift
  until "$@" 2>>"$LOG"; do
    (($(date +%s) < end)) || return 1
    sleep 2
  done
}

# ---- what the cluster holds ----

# The rule for everything this script does not make itself, or that something else must finish first:
# it is read until it is there, for a bounded time, and the study ends naming it when it is not.
# A new object goes into objects() below, and nothing is labelled, patched or read into the study before present() held once.

gpu_nodes() { k get nodes -l platform.lkhun9311.github.io/train=true -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}'; }
# engines: the engine Pods as "NAME READY TERMINATING NODE ADDRESS".
engines() {
  k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o json | python3 -I -c '
import json, sys
for p in json.load(sys.stdin)["items"]:
    ready = any(c["type"] == "Ready" and c["status"] == "True" for c in p["status"].get("conditions", []))
    print(p["metadata"]["name"], int(ready), int("deletionTimestamp" in p["metadata"]), p["spec"].get("nodeName", "-"), p["status"].get("podIP", "-"))'
}
# settled N: exactly N engines, all Ready and none on its way out.
settled() {
  local got
  got=$(engines) || return 1
  [[ $(grep -c . <<<"$got") == "$1" && $(awk '$2 == 1 && $3 == 0' <<<"$got" | grep -c .) == "$1" ]]
}
idle() {
  local -a at
  mapfile -t at < <(engines | awk -v p="$ENGINE_PORT" '{print $5 ":" p}')
  ((${#at[@]} > 0)) || return 1
  in_client python3 -I -c '
import re, sys, urllib.request
for a in sys.argv[1:]:
    t = urllib.request.urlopen(f"http://{a}/metrics", timeout=5).read().decode()
    v = re.findall(r"^vllm:num_requests_(?:running|waiting)(?:\{[^}]*\})?\s+(\S+)$", t, re.M)
    if len(v) != 2 or sum(map(float, v)):
        sys.exit(1)' "${at[@]}"
}
scale() { k -n "$NS" patch inferencedeployment "$NAME" --type merge -p "{\"spec\":{\"autoscaling\":$1}}" >>"$LOG" 2>&1; }
spec() { python3 -B "$HERE/cells.py" spec "$1" "$KV_TARGET"; }
# reach N: N idle engines whatever was there, by the bounds of the fixed arm, which the controller applies at once.
reach() {
  scale "$(spec "fixed-$1")" || die "could not set $1 engine(s)"
  wait_until "$ENGINE_WAIT_S" settled "$1" || die "there were not $1 Ready engine(s) within $ENGINE_WAIT_S s: $(engines | tr '\n' ';')"
  wait_until 120 idle || die "an engine still held requests, and the next load would measure them"
}

# ---- preparation, without a GPU ----

# objects: a condition, or - for being there, and the object; every one prepare and run use and do not make themselves.
# The GitOps baseline leaves serve-a's to serve-sync, and the operator makes the ResourceQuota from the policy.
# Kueue is here because its webhooks answer for the engine's Deployment, whose creation fails without them.
objects() {
  cat <<EOF
Established crd/inferencedeployments.platform.lkhun9311.github.io
Established crd/gpuquotapolicies.platform.lkhun9311.github.io
- namespace/$NS
- gpuquotapolicy/serve-a-quota
- resourcequota/gpuquota-serve-a-quota -n $NS
- secret/gateway-api-keys -n $SYS
Available deploy -l control-plane=controller-manager -n $SYS
Available deploy -l app.kubernetes.io/component=gateway -n $SYS
- svc -l app.kubernetes.io/component=gateway -n $SYS
Available deploy/kueue-controller-manager -n kueue-system
EOF
  [ "$REHEARSAL" = 1 ] || printf -- '- application/%s -n argocd\n' "${SYNCED[@]}"
}
# present: every object is there in its condition, and the Pods run the study's build; what is missing is named in $missing.
present() {
  local want object why
  missing=""
  while read -r want object; do
    # shellcheck disable=SC2086 # the kind, the name and the namespace are words
    why=$(k get $object -o json 2>>"$LOG" </dev/null | python3 -I -c '
import json, sys
text, want = sys.stdin.read(), sys.argv[1]
o = json.loads(text) if text.strip() else {"items": []}
items = o.get("items", [o])
if not items:
    sys.exit("not there, or not readable")
if want != "-" and not all(any(c["type"] == want and c["status"] == "True" for c in i.get("status", {}).get("conditions", [])) for i in items):
    sys.exit("not " + want)' "$want" 2>&1) || missing="$missing $object: $(tail -n 1 <<<"${why:-unreadable}");"
  done < <(objects)
  if [ "$REHEARSAL" != 1 ]; then
    why=$(runs_image control-plane=controller-manager manager "${OPERATOR_IMAGE:-}") || missing="$missing ${why:-the operator Pods could not be read};"
    why=$(runs_image app.kubernetes.io/component=gateway gateway "${GATEWAY_IMAGE:-}") || missing="$missing ${why:-the gateway Pods could not be read};"
  fi
  [ -z "$missing" ]
}
# runs_image SELECTOR CONTAINER REF: every live Pod of SELECTOR runs REF's digest, and there is one.
runs_image() {
  k -n "$SYS" get pods -l "$1" -o json | python3 -I -c '
import json, sys
name, ref = sys.argv[1:]
live = [p for p in json.load(sys.stdin)["items"] if "deletionTimestamp" not in p["metadata"] and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")]
ids = [next((c.get("imageID", "") for c in p.get("status", {}).get("containerStatuses", []) if c["name"] == name), "") for p in live]
if "@sha256:" not in ref or not ids or not all(i.endswith("@" + ref.split("@")[1]) for i in ids):
    sys.exit(f"the {name} runs {ids or None} and not {ref or None}, so it is not the build this study was written against")' "$2" "$3" 2>&1
}
wipe_pod() { # NODE DIR
  cat <<POD
apiVersion: v1
kind: Pod
metadata: {name: wipe, namespace: $CLIENT_NS}
spec:
  restartPolicy: Never
  nodeName: $1
  tolerations: [{operator: Exists}]
  containers:
    - {name: wipe, image: "$CLIENT_IMAGE", imagePullPolicy: IfNotPresent, command: ["sh", "-c", "rm -rf /cache/* && test -z \"\$(ls /cache)\""], volumeMounts: [{name: cache, mountPath: /cache}]}
  volumes: [{name: cache, hostPath: {path: "$2", type: DirectoryOrCreate}}]
POD
}

prepare() {
  local app dep args patch key f want svc arm got why missing=""
  : "${LATE_NODES:?}"
  wait_until "$OBJECT_WAIT_S" present || die "after $OBJECT_WAIT_S s the cluster lacks what this study works on:$missing serve-a's objects come with serve-sync"
  bash "$LATE_NODES" check >>"$LOG" 2>&1 || die "the node group could not be read, and the study takes a node out of it: $(tail -n 1 "$LOG")"
  if [ "$REHEARSAL" != 1 ]; then
    # Argo CD would put the operator's arguments back, so its automated sync is off from here; the cluster ends with the session.
    # The gateway's and the CRDs' too, because a promotion during the run would replace them in the middle of a cell.
    for app in "${SYNCED[@]}"; do
      bash hack/lib/argo-auto.sh save "$CONTEXT" "$app" "$OUT/argo-$app" >>"$LOG" 2>&1 || die "could not turn off $app's automated sync"
    done
  fi
  kl -n "$NS" delete inferencedeployment --all --wait=true --timeout=300s >>"$LOG" 2>&1 || die "could not remove the engine that holds $NS's GPU"
  dep=$(k -n "$SYS" get deploy -l control-plane=controller-manager -o name) || die "could not read the operator"
  [ -n "$dep" ] || die "there is no operator"
  args=$(k -n "$SYS" get "$dep" -o jsonpath='{.spec.template.spec.containers[0].args}') || die "could not read the operator's arguments"
  patch=$(python3 -I -c '
import json, sys
args = [a for a in json.loads(sys.argv[1] or "[]") if not a.startswith("--engine-weight-cache-dir")]
print(json.dumps([{"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": args + ["--engine-weight-cache-dir=" + sys.argv[2]]}]))' "$args" "$CACHE_DIR") || die "the operator's arguments"
  k -n "$SYS" patch "$dep" --type json -p "$patch" >>"$LOG" 2>&1 || die "could not turn the operator's weight cache on"
  kl -n "$SYS" rollout status "$dep" --timeout=300s >>"$LOG" 2>&1 || die "the operator did not come back"
  k label namespace "$NS" platform.lkhun9311.github.io/engine-weight-cache=hostPath --overwrite >>"$LOG" 2>&1 || die "the namespace's consent to a cache on the node"
  k patch gpuquotapolicy serve-a-quota --type merge -p '{"spec":{"limits":{"gpuCount":2}}}' >>"$LOG" 2>&1 || die "could not raise $NS to two GPUs"
  two_gpus() { k -n "$NS" get resourcequota -o json | grep -q '"requests.nvidia.com/gpu": "2"'; }
  wait_until 300 two_gpus || die "$NS's quota did not reach two GPUs"

  # Every arm is shown to the server first, because a refusal after the purchase would be paid for.
  KV_TARGET=5
  k apply -f "$ENGINE" >>"$LOG" 2>&1 || die "the server refused the engine, see run.log"
  for arm in fixed-1 queue queue-kv fixed-2; do scale "$(spec "$arm")" || die "the server refused the arm $arm"; done
  rendered() { k -n "$NS" get deploy "$NAME" -o json >"$OUT/deployment.json"; }
  wait_until 60 rendered || die "the operator rendered no Deployment"
  # The two properties the study rests on are read from what this cluster's operator renders and not from the commit it should have come from.
  why=$(python3 -B "$HERE/cells.py" rendered "$OUT/deployment.json" "$REHEARSAL" 2>&1) || die "${why:-the rendered engine could not be read}"

  k create namespace "$CLIENT_NS" --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "the client's namespace"
  # Without a toleration it stays off the GPU nodes, whose CPU the engines need and one of which goes away.
  # Asked until the server takes it, because a new namespace gets the ServiceAccount every Pod needs a moment after it exists.
  client_pod() {
    k apply -f - >>"$LOG" 2>&1 <<POD
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $CLIENT_NS}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms: [{matchExpressions: [{key: platform.lkhun9311.github.io/train, operator: DoesNotExist}]}]
  tolerations: [{key: node-role.kubernetes.io/control-plane, operator: Exists, effect: NoSchedule}]
  containers:
    - name: client
      image: $CLIENT_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "infinity"]
      resources: {requests: {cpu: 250m, memory: 256Mi}, limits: {cpu: "2", memory: 1Gi}}
      volumeMounts: [{name: work, mountPath: /work}]
  volumes: [{name: work, emptyDir: {}}]
POD
  }
  wait_until 60 client_pod || die "the server took no client Pod within 60 s: $(tail -n 1 "$LOG")"
  kl -n "$CLIENT_NS" wait --for=condition=Ready pod/client --timeout=300s >>"$LOG" 2>&1 || die "the client is not Ready"
  # Without the version stamp, because the session runs this from an archive that is no repository.
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o "$OUT/capacityrun" ./cmd/capacityrun >>"$LOG" 2>&1 || die "could not build the sender"
  key="late-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
  k -n "$SYS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$key\":\"$NS\"}}" >>"$LOG" 2>&1 || die "could not add a gateway key"
  for f in "$OUT/capacityrun" "$CONTRACT" "$HERE/client.py"; do
    want=$(sha256sum "$f" | cut -d' ' -f1)
    # An exec stream has dropped bytes on EKS before, so each copy is read back.
    # shellcheck disable=SC2016,SC2094 # expanded in the client, whose file is another one
    kl -n "$CLIENT_NS" exec -i client -- sh -c 'cat >"$1" && chmod 0700 "$1"' _ "/work/$(basename "$f")" <"$f" >>"$LOG" 2>&1 || die "could not copy $(basename "$f")"
    got=$(in_client sha256sum "/work/$(basename "$f")" | cut -d' ' -f1)
    [ "$got" = "$want" ] || die "$(basename "$f") arrived changed"
  done
  # The key goes to the client only and never through a file here, because this directory is what gets published, also after a setup that failed.
  want=$(printf '%s' "$key" | sha256sum | cut -d' ' -f1)
  # shellcheck disable=SC2016 # expanded in the client
  printf '%s' "$key" | kl -n "$CLIENT_NS" exec -i client -- sh -c 'cat >"$1" && chmod 0600 "$1"' _ /work/key.secret >>"$LOG" 2>&1 || die "could not hand the client its key"
  got=$(in_client sha256sum /work/key.secret | cut -d' ' -f1)
  [ "$got" = "$want" ] || die "the client's key arrived changed"
  # The request the load will send, on the way the load will take: the key, the tenant's policy and the model are found, and only an engine is missing.
  svc=$(k -n "$SYS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}') || die "there is no gateway"
  echo "http://$svc.$SYS.svc:8080" >"$OUT/gateway.txt"
  routed() { in_client python3 -I /work/client.py route "$(cat "$OUT/gateway.txt")" "$MODEL" /work/key.secret "$REHEARSAL" >"$OUT/route.txt"; }
  wait_until 120 routed || die "the gateway does not route $MODEL to this study's engine: $(cat "$OUT/route.txt")"
  # A Pod nobody runs, shown to the server because a refusal of the real one would come after the purchase.
  wipe_pod none "$CACHE_DIR/none" | k apply --dry-run=server -f - >>"$LOG" 2>&1 || die "the server refused the Pod that empties a node's cache"
  rm -f "$OUT/capacityrun"
  {
    echo "commit=${LATE_COMMIT:-$(git rev-parse HEAD)}"
    echo "rehearsal=$REHEARSAL"
    echo "operator=$(k -n "$SYS" get "$dep" -o jsonpath='{.spec.template.spec.containers[0].image}')"
    echo "gateway=$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].spec.template.spec.containers[0].image}')"
    echo "client=$CLIENT_IMAGE"
  } >"$OUT/provenance.txt"
  log "prepared without a GPU"
}

# ---- one recorded load ----

watcher="" scaler=""
stop_watch() { # DIR ID
  [ -n "$watcher" ] || return 0
  touch "$1/stop"
  in_client touch "/work/stop-$2" >>"$LOG" 2>&1 || true
  wait "$watcher" || true
  watcher=""
  sleep 2
  timeout 300 kubectl --context "$CONTEXT" -n "$CLIENT_NS" exec client -- cat "/work/client-$2.jsonl" >"$1/client.jsonl" 2>>"$LOG" || true
}
start_watch() { # DIR ID
  mkdir "$1"
  cp "$CONTRACT" "$1/contract.json"
  # Emptied before the observer starts, which writes the engines of this cell into it.
  # shellcheck disable=SC2016 # expanded in the client
  in_client sh -c ': >/work/engines; nohup python3 -I /work/client.py watch /work/engines "/work/client-$1.jsonl" "/work/stop-$1" "$2" "$3" >"/work/client-$1.err" 2>&1 &' _ "$2" "$MODEL" "$ANSWER" >>"$LOG" 2>&1 ||
    die "$2: the client's watch did not start"
  python3 -B "$HERE/observe.py" "$CONTEXT" "$NS" "$NAME" "$CLIENT_NS" "$1" "$1/stop" >>"$LOG" 2>&1 &
  watcher=$!
}
load() { # DIR ID SEGMENTS SEED
  local rc=0
  # shellcheck disable=SC2016 # expanded in the client
  kl -n "$CLIENT_NS" exec client -- sh -c 'exec /work/capacityrun stage --contract /work/contract.json --segments "$1" --seed "$2" --target "$3" --api-key "$(cat /work/key.secret)" --out "/work/load-$4" --request-id-prefix "$4"' \
    _ "$3" "$4" "$(cat "$OUT/gateway.txt")" "$2" >>"$LOG" 2>&1 || rc=$?
  mkdir -p "$1/load"
  # Megabytes for a long burst, which the 30 s of every other request might cut; the scorer refuses a recording that lost rows.
  timeout 300 kubectl --context "$CONTEXT" -n "$CLIENT_NS" exec client -- tar -C "/work/load-$2" -cf - . 2>>"$LOG" | tar -x -C "$1/load" || rc=1
  # The client's disk is the CPU node's, and a cell's rows are on this side now.
  in_client rm -rf "/work/load-$2" >>"$LOG" 2>&1 || true
  return "$rc"
}
head_json() { # DIR ARM EXTRA_JSON
  python3 -I -c '
import json, sys
d, spec, extra, rehearsal = sys.argv[1:]
json.dump({**json.loads(extra), "spec": json.loads(spec), "rehearsal": rehearsal == "1"}, open(d + "/cell.json", "w"))' "$1" "$(spec "$2")" "$3" "$REHEARSAL"
}
no_result() { die "$1; the study stops at the first no result, see $OUT"; }
time_left() { (($(date +%s) + $1 < DEADLINE)); }

scaling_said() { k -n "$NS" get inferencedeployment "$NAME" -o jsonpath="{.status.conditions[?(@.type==\"ScalingActive\")].$1}"; }
signals_read() { [ "$(scaling_said reason)" = SignalsRead ]; }

calibrate() {
  local d=$OUT/calibration id=calibration segs=base:2:30,burst:7:180,tail:2:20 answers a first=""
  # Both engines are started once first, so each node has the image and the weights, and both give the same first token.
  log "two engines, which puts the image and the weights on both nodes"
  reach 2
  answers=$(for a in $(engines | awk '{print $5}'); do in_client python3 -I /work/client.py answer "$a:$ENGINE_PORT" "$MODEL"; done) || die "an engine did not answer the probe"
  [ "$(sort -u <<<"$answers" | grep -c .)" = 1 ] || no_result "the two engines answer the probe differently: $answers"
  first=$(head -n 1 <<<"$answers")
  ANSWER=$(python3 -I -c 'import json, sys; print(json.loads(sys.argv[1]))' "$first")
  # The right answer is known beforehand, or two engines that are wrong in the same way would agree.
  [ "$REHEARSAL" = 1 ] || [ "${ANSWER// /}" = Paris ] || no_result "the engines answer '$ANSWER' where 'Paris' is right"
  reach 1
  # An operator that cannot read the engine never adds one, and every start and scaled cell would be bought to show that.
  wait_until "$SIGNAL_WAIT_S" signals_read || no_result "the operator does not read the engine's signals: $(scaling_said message)"
  log "one engine at the rate it holds"
  start_watch "$d" "$id"
  load "$d" "$id" "$segs" 11249 || no_result "the calibration's load failed"
  stop_watch "$d" "$id"
  head_json "$d" fixed-1 "{\"id\": \"$id\", \"arm\": \"fixed-1\", \"segments\": \"$segs\", \"seed\": 11249}"
  python3 -B "$HERE/score.py" calibration "$d" "$OUT/calibration.json" | tee -a "$LOG" || no_result "$(tail -n 1 "$LOG")"
}

free_node() {
  local busy
  busy=$(engines | awk '{print $4}')
  gpu_nodes | awk '{print $1}' | grep -vxF "$busy"
}
# A request that failed prints nothing either, so it is no answer.
node_gone() { local left; left=$(k get node "$1" --ignore-not-found -o name) && [ -z "$left" ]; }
unschedulable() { k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o json | grep -q '"reason": "Unschedulable"'; }

# make_start KIND: leaves the second node as that kind of start needs it.
make_start() {
  local node dir
  node=$(free_node) || node=""
  [ "$(grep -c . <<<"$node")" = 1 ] || die "there is not exactly one GPU node without an engine: $node"
  case $1 in
  disk) ;;
  download)
    dir=$CACHE_DIR/$NS-$(k get namespace "$NS" -o jsonpath='{.metadata.uid}')
    wipe_pod "$node" "$dir" | k apply -f - >>"$LOG" 2>&1 || die "the Pod that empties the cache"
    kl -n "$CLIENT_NS" wait --for=jsonpath='{.status.phase}'=Succeeded pod/wipe --timeout=180s >>"$LOG" 2>&1 || die "the weights on $node were not removed"
    kl -n "$CLIENT_NS" delete pod wipe --wait=true --timeout=60s >>"$LOG" 2>&1 || die "the Pod that emptied the cache"
    ;;
  node)
    log "removing $node, so that the next engine needs a new one"
    bash "$LATE_NODES" down "$node" >>"$LOG" 2>&1 || die "$node could not be removed"
    wait_until 600 node_gone "$node" || die "$node is still in the cluster"
    # Asked for only when a Pod found no room, as a cluster autoscaler does, so the launch is part of the measured start.
    (
      # Said at once when it fails, or the study would wait half an hour on two GPUs for a node nobody asked for.
      { wait_until 900 unschedulable && date +%s.%N >"$OUT/node-asked-$2" && bash "$LATE_NODES" up >>"$LOG" 2>&1; } || touch "$OUT/node-up-failed"
    ) &
    scaler=$!
    ;;
  esac
}

starts() {
  local rep kind id d segs seed
  segs=$(python3 -B -c "import sys; sys.path.insert(0, '$HERE'); import cells as c; print(f'base:{c.BASE_RPS}:{c.LEAD_S},burst:{c.BURST_RPS}:{c.START_BURST_S},tail:{c.BASE_RPS}:{c.START_TAIL_S}')")
  mkdir "$OUT/starts"
  while read -r rep kind <&3; do
    id=start-r$rep-$kind d=$OUT/starts/start-r$rep-$kind seed=$((11200 + rep))
    time_left 1800 || no_result "the time ran out before $id"
    nodes_kept "before $id"
    reach 1
    make_start "$kind" "$id"
    scale "$(spec queue)" || die "$id: could not set the scaling"
    log "$id"
    start_watch "$d" "$id"
    load "$d" "$id" "$segs" "$seed" || no_result "$id: the load failed"
    both_kept() { [ -e "$OUT/node-up-failed" ] || [ "$(find "$d" -name 'log-*.txt' | wc -l)" -ge 2 ]; }
    wait_until "$ENGINE_WAIT_S" both_kept || no_result "$id: no second engine became Ready within $ENGINE_WAIT_S s"
    sleep 5
    stop_watch "$d" "$id"
    [ ! -e "$OUT/node-up-failed" ] || die "$id: no node could be added"
    if [ -n "$scaler" ]; then wait "$scaler" || die "$id: no node could be added"; fi
    scaler=""
    head_json "$d" queue "{\"id\": \"$id\", \"rep\": $rep, \"kind\": \"$kind\", \"arm\": \"queue\", \"segments\": \"$segs\", \"seed\": $seed}"
    python3 -B "$HERE/score.py" start "$d" >"$d/score.json" || no_result "$(cat "$d/score.json")"
    cat "$d/score.json" >>"$OUT/starts.jsonl"
    log "$id: able to serve after $(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["start_s"])' "$d/score.json") s"
  done 3< <(python3 -B "$HERE/cells.py" starts)
}

# nodes_kept WHEN: a node that was replaced holds no image and no weights, so what runs on it is another study.
# Asked before each measurement and once after the last, because AWS forgets an ended instance within the hour.
nodes_kept() {
  timeout -k 10 120 bash "$LATE_NODES" kept >>"$LOG" 2>&1 || no_result "$1: the two nodes are not known to be the same ones: $(tail -n 1 "$LOG")"
}

run_cell() { # CELL_JSON
  local id arm segs seed burst d lo
  read -r id arm segs seed burst < <(python3 -I -c 'import json, sys; c = json.loads(sys.argv[1]); print(c["id"], c["arm"], c["segments"], c["seed"], c["burst_s"])' "$1")
  d=$OUT/cells/$id
  time_left $((burst + 900)) || no_result "the time ran out before $id"
  nodes_kept "before $id"
  lo=1
  [ "$arm" != fixed-2 ] || lo=2
  reach "$lo"
  scale "$(spec "$arm")" || die "$id: could not set the arm"
  log "$id"
  start_watch "$d" "$id"
  load "$d" "$id" "$segs" "$seed" || no_result "$id: the load failed"
  if [ "$lo" = 1 ] && [ "$arm" != fixed-1 ]; then
    # The added engine's time is charged until it is gone, so its end is waited for and watched.
    # The runner does not remove it instead: the time it is held and what its removal does are the autoscaler's here, and a removal of the runner's would stand in for both.
    wait_until 240 settled 1 || no_result "$id: the autoscaler did not go back to one engine within 240 s"
    sleep 3
  fi
  stop_watch "$d" "$id"
  head_json "$d" "$arm" "$1"
  python3 -B "$HERE/score.py" cell "$d" "$OUT/plan.json" | tee -a "$LOG" || no_result "$(tail -n 1 "$LOG")"
}

drain_check() {
  local d=$OUT/drain pid
  time_left 900 || no_result "the time ran out before the drain check"
  reach 2
  start_watch "$d" drain
  # Four short streams, four that take about as long as the drain, and four that outlast the drain and the engine's own shutdown.
  kl -n "$CLIENT_NS" exec client -- python3 -I /work/client.py long "$(cat "$OUT/gateway.txt")" "$MODEL" /work/key.secret /work/long.json \
    1500 4000 12000 1500 4000 12000 1500 4000 12000 1500 4000 12000 >>"$LOG" 2>&1 &
  pid=$!
  sleep 10
  scale "$(spec fixed-1)" || die "the drain check could not remove an engine"
  wait "$pid" || no_result "the drain check's streams could not be sent"
  wait_until 240 settled 1 || die "the drained engine did not go away"
  stop_watch "$d" drain
  in_client cat /work/long.json >"$d/long.json" 2>>"$LOG" || die "the drain check's rows"
  head_json "$d" fixed-1 '{"id": "drain", "bound_s": 85}'
}

run() {
  local nodes="" cell rc=0
  : "${LATE_NODES:?}"
  [ ! -e "$OUT/calibration" ] || die "$OUT already holds a run"
  # A rate, a target or a length from an earlier attempt would be one chosen after its cells.
  [ ! -e "$OUT/plan.json" ] || die "$OUT already holds a plan"
  trap '[ -z "$watcher$scaler" ] || kill $watcher $scaler 2>/dev/null || true' EXIT
  two_nodes() { nodes=$(gpu_nodes) && [[ "$(awk '$2 == 1' <<<"$nodes" | grep -c .)" == 2 && "$(grep -c . <<<"$nodes")" == 2 ]]; }
  wait_until "$OBJECT_WAIT_S" two_nodes || die "S0: want two nodes with one GPU each, and after $OBJECT_WAIT_S s there are: ${nodes:-none that could be read}"
  KV_TARGET=100
  calibrate
  starts
  python3 -B "$HERE/cells.py" plan "$OUT/calibration.json" "$OUT/starts.jsonl" "$OUT/plan.json" || die "the plan could not be made"
  sha256sum "$OUT/plan.json" | cut -d' ' -f1 >"$OUT/plan.sha256"
  KV_TARGET=$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["kv_target"])' "$OUT/plan.json")
  log "plan $(cat "$OUT/plan.sha256"): $(python3 -I -c 'import json, sys; p = json.load(open(sys.argv[1])); print(p["start_s"], p["burst_s"], p["kv_target"])' "$OUT/plan.json")"
  mkdir "$OUT/cells"
  while :; do
    cell=$(python3 -B "$HERE/cells.py" next "$OUT/plan.json" "$OUT/cells") || die "the next cell could not be chosen"
    [ "$cell" != '{"done": true}' ] || break
    run_cell "$cell"
  done
  nodes_kept "before the drain check"
  drain_check
  nodes_kept "after the last measurement"
  [ "$(sha256sum "$OUT/plan.json" | cut -d' ' -f1)" = "$(cat "$OUT/plan.sha256")" ] || no_result "the plan changed after the cells began"
  python3 -B "$HERE/score.py" study "$OUT" >"$OUT/verdict.txt" 2>&1 || rc=$?
  cat "$OUT/verdict.txt"
  # A refuted prediction is a result; 2 says that there is none, and so does a scorer that did not reach its end.
  [ "$rc" -gt 1 ] || grep -qx 'scored to the end' "$OUT/verdict.txt" || die "the scorer crashed: $(tail -n 1 "$OUT/verdict.txt")"
  [ "$rc" -le 1 ] || die "the scorer found no result: $(grep -m1 'no result' "$OUT/verdict.txt" || echo "exit $rc")"
}

case ${1:-} in prepare) prepare ;; run) run ;; *) echo "usage: run.sh prepare|run" >&2; exit 2 ;; esac
