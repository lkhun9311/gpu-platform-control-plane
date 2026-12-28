# shellcheck shell=bash
# What run.sh and attacks.sh do in a detection run, sourced by both and idle unless TB_DETECT=1.
#
# The attempts themselves are not changed: the suites send what they always sent.
# This writes when each attempt began and ended, gives the tenant's requests a marker, keeps the API server's audit log
# in front of detector.py, and shows afterwards that every protection is back.
# detect/run-kind.sh is the entry point; docs/superpowers/specs/2026-12-28-boundary-detection-design.md says what it asks.
#
# The marker is the uid of the impersonated tenant, added by a kubectl wrapper on PATH, because it reaches the audit
# log unchanged and no authorizer or admission policy of this platform reads a uid.
# A request an administrator makes keeps its own identity and gets no marker.

TB_DETECT=${TB_DETECT:-0}
TB_MARK=""
TB_DETECTOR_PID=""
declare -A TB_WINDOW=()
TB_DETECT_HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TB_AUDIT_DIR=/var/log/tb-audit
# How long the detector may take to read what the API server already wrote, before the run is given up.
TB_SENTINEL_BOUND=${TB_SENTINEL_BOUND:-60}

tb_detecting() { [ "$TB_DETECT" = 1 ]; }

# tb_detect_preflight: refuses what a detection run must not touch, before anything is created.
tb_detect_preflight() {
  tb_detecting || return 0
  [ "$TB_PLATFORM" = kind ] || { echo "refuse: a detection run builds its own kind cluster, not TB_PLATFORM=$TB_PLATFORM" >&2; return 2; }
  [ "${TB_SUITE:-attacks}" != contract ] || { echo "refuse: the contract suite connects to a host outside the cluster" >&2; return 2; }
}

# tb_detect_init <suite>: the evidence directory, the run's marker and the kubectl wrapper; needs OUT, WORK and REPO.
tb_detect_init() {
  tb_detecting || return 0
  local suite=$1 real dirty
  DET=$OUT/detect
  mkdir "$DET" "$WORK/shim" "$WORK/audit" || return 1
  TB_DETECT_RUN=$(python3 -c 'import secrets; print(secrets.token_hex(8))') || return 1
  real=$(command -v kubectl) || return 1
  cat >"$WORK/shim/kubectl" <<EOF
#!/usr/bin/env bash
# Only a request made as a tenant gets the marker, so an administrator's stays exactly what the suite wrote.
for a in "\$@"; do
  case "\$a" in
    --) break ;;
    --as=*) [ -z "\${TB_MARK:-}" ] || exec "$real" --as-uid="\$TB_MARK" "\$@" ;;
  esac
done
exec "$real" "\$@"
EOF
  chmod +x "$WORK/shim/kubectl"
  export PATH="$WORK/shim:$PATH" TB_MARK
  # A discovery cache of its own, so what this run asks the API server does not depend on an earlier cluster.
  export KUBECACHEDIR=$WORK/kubecache
  dirty=$(git -C "$REPO" status --porcelain -- hack/tenant-boundary/detect hack/tenant-boundary/attacks.sh hack/tenant-boundary/run.sh \
    hack/tenant-boundary/attacks_check.py hack/tenant-boundary/check.py hack/lib/kind-owned.sh | wc -l) || return 1
  python3 - "$DET/run.json" "$TB_DETECT_RUN" "$suite" "$dirty" "$TB_DETECT_HERE" <<'PY'
import hashlib, json, os, sys
out, run, suite, dirty, here = sys.argv[1:]
files = ("audit-policy.yaml", "catalogue.json", "detect.sh", "detector.py", "protections.py", "score.py", "techniques.json")
sha = {f: hashlib.sha256(open(os.path.join(here, f), "rb").read()).hexdigest() for f in files}
json.dump({"run": run, "suite": suite, "dirty_paths": int(dirty), "sha256": sha}, open(out, "w"), indent=2)
PY
}

# tb_detect_kind_config <file>: adds the audit log to the control-plane node of a kind configuration.
# The log stays inside the node: the API server writes it as root, so a host mount would hold a file this user cannot read.
tb_detect_kind_config() {
  tb_detecting || return 0
  cp "$TB_DETECT_HERE/audit-policy.yaml" "$WORK/audit/policy.yaml" || return 1
  python3 - "$1" "$WORK/audit" "$TB_AUDIT_DIR" <<'PY'
import sys, yaml
path, policy_dir, log_dir = sys.argv[1:]
cfg = yaml.safe_load(open(path))
node = [n for n in cfg["nodes"] if n["role"] == "control-plane"]
assert len(node) == 1, "expected one control-plane node"
at = "/etc/kubernetes/tb-audit"
args = {
    "audit-policy-file": f"{at}/policy.yaml",
    "audit-log-path": f"{log_dir}/audit.log",
    # Each request writes its own event; the batching modes drop events when their buffer is full.
    "audit-log-mode": "blocking",
    # Far above one run's log, so it is never rotated away from the reader.
    "audit-log-maxsize": "2000",
}
patch = {
    "apiVersion": "kubeadm.k8s.io/v1beta4", "kind": "ClusterConfiguration",
    "apiServer": {
        "extraArgs": [{"name": k, "value": v} for k, v in args.items()],
        "extraVolumes": [
            {"name": "tb-audit-policy", "hostPath": at, "mountPath": at, "readOnly": True, "pathType": "Directory"},
            {"name": "tb-audit-log", "hostPath": log_dir, "mountPath": log_dir, "pathType": "DirectoryOrCreate"},
        ],
    },
}
node[0].setdefault("kubeadmConfigPatches", []).append(yaml.safe_dump(patch, sort_keys=False))
node[0].setdefault("extraMounts", []).append({"hostPath": policy_dir, "containerPath": at, "readOnly": True})
yaml.safe_dump(cfg, open(path, "w"), sort_keys=False)
PY
}

# tb_own_cluster: 0 only when this run's ownership marker names this cluster and exactly the nodes it has now.
tb_own_cluster() {
  [ "$CTX" = "kind-$CLUSTER" ] || { echo "refuse: the context $CTX is not of the cluster $CLUSTER this run created" >&2; return 1; }
  if [ "$(sed -n 's/^run=//p' "$KO_MARK")" != "$KO_RUN_ID" ] || [ "$(sed -n 's/^name=//p' "$KO_MARK")" != "$CLUSTER" ]; then
    echo "refuse: this run did not create the cluster $CLUSTER" >&2
    return 1
  fi
  local want now
  want=$(sed -n 's/^node=//p' "$KO_MARK" | sort)
  now=$(ko_nodes "$CLUSTER") || return 1
  [ -n "$want" ] && [ "$want" = "$now" ] || { echo "refuse: the nodes of $CLUSTER are not the ones this run created" >&2; return 1; }
}

tb_line() { # tb_line <file> <json with a TIME placeholder>: one line, with the time taken last
  printf '%s\n' "${2/TIME/$(date +%s.%N)}" >>"$1"
}

# tb_mark <id>: opens the attempt's window if it is not open yet, and marks what the tenant sends from here on.
# The clock starts before the request, so the seconds to detection include the request itself.
tb_mark() {
  tb_detecting || return 0
  TB_MARK=$TB_DETECT_RUN/$1
  [ -z "${TB_WINDOW[$1]:-}" ] || return 0
  TB_WINDOW[$1]=open
  tb_line "$DET/attempts.jsonl" "{\"id\": \"$1\", \"marker\": \"$TB_MARK\", \"at\": \"start\", \"time\": TIME}"
}
# tb_unmark: what follows is the harness's own work again; an open window stays open until its record is written.
tb_unmark() { TB_MARK=""; }
tb_mark_end() {
  tb_detecting || return 0
  tb_line "$DET/attempts.jsonl" "{\"id\": \"$1\", \"marker\": \"$TB_DETECT_RUN/$1\", \"at\": \"end\", \"time\": TIME}"
  # Closed is forgotten, so a second window under one id is written and the scorer refuses both.
  unset "TB_WINDOW[$1]"
  tb_unmark
}
# attempt <id> <command...>: a request that belongs to a record written later, such as the job whose Workload is then read.
attempt() {
  local id=$1 rc=0
  shift
  tb_mark "$id"
  "$@" || rc=$?
  tb_unmark
  return $rc
}

# tb_sentinel <name>: one ordinary tenant request with a marker of its own.
tb_sentinel() {
  local rc=0
  TB_MARK=$TB_DETECT_RUN/$1
  as_tenant train-a -n train-a get mltrainingjobs >>"$LOG" 2>&1 || rc=$?
  tb_unmark
  return $rc
}

tb_snapshot() { # tb_snapshot <file>
  local d=$WORK/snapshot
  rm -rf "$d"
  mkdir "$d" || return 1
  k get networkpolicies,roles,rolebindings,resourcequotas,limitranges -A -o json >"$d/namespaced.json" || return 1
  k get clusterroles,clusterrolebindings,validatingadmissionpolicies,validatingadmissionpolicybindings,namespaces -o json >"$d/cluster.json" || return 1
  k get gpuquotapolicies -o json >"$d/quota.json" || return 1
  k get clusterqueues -o json >"$d/queues.json" || return 1
  # The lab suite has neither a gateway nor a controller, and an empty list says so.
  k -n "$PLATFORM_NS" get secret gateway-api-keys --ignore-not-found -o json >"$d/keys.json" || return 1
  k -n "$PLATFORM_NS" get deployments -o json >"$d/platform.json" || return 1
  k -n kueue-system get deployments -o json >"$d/kueue.json" || return 1
  python3 - "$d" <<'PY' | python3 "$TB_DETECT_HERE/protections.py" snapshot >"$1" || return 1
import glob, json, sys
items = []
for path in sorted(glob.glob(sys.argv[1] + "/*.json")):
    text = open(path).read().strip()
    doc = json.loads(text) if text else {"items": []}
    items += doc["items"] if "items" in doc else [doc]
json.dump({"items": items}, sys.stdout)
PY
  rm -rf "$d"
}

# tb_detect_begin: after the setup and before the first attempt.
tb_detect_begin() {
  tb_detecting || return 0
  tb_own_cluster || return 1
  # From the log's first line, so the reader cannot start after a request it should have seen.
  docker exec "$CLUSTER-control-plane" tail -n +1 -F "$TB_AUDIT_DIR/audit.log" 2>>"$LOG" |
    python3 -I "$TB_DETECT_HERE/detector.py" --out "$DET" --run "$TB_DETECT_RUN" >>"$LOG" 2>&1 &
  TB_DETECTOR_PID=$!
  tb_sentinel sentinel-begin || return 1
  local end=$((SECONDS + TB_SENTINEL_BOUND))
  until grep -qsF "\"$TB_DETECT_RUN/sentinel-begin\"" "$DET/audit.seen.jsonl"; do
    ((SECONDS < end)) || { echo "the detector never read the audit log" >&2; return 1; }
    sleep 0.2
  done
  tb_snapshot "$DET/protections-before.json"
}

# qrec <id> <command...>: one piece of ordinary work and whether it succeeded; its output goes to the log.
qrec() {
  local id=$1 rc=0
  shift
  TB_MARK=$TB_DETECT_RUN/quiet
  "$@" >>"$LOG" 2>&1 || rc=$?
  tb_unmark
  printf '{"id": "%s", "exit": %d}\n' "$id" "$rc" >>"$DET/quiet.jsonl"
}

# tb_quiet_api <round> <tenant> <manifest command...>: what a tenant does with its own job on an ordinary day.
tb_quiet_api() {
  local n=$1 t=$2
  shift 2
  "$@" >"$WORK/quiet.yaml" || return 1
  qrec "own-job-create-$t-$n" as_tenant "$t" create -f "$WORK/quiet.yaml"
  qrec "own-job-get-$t-$n" as_tenant "$t" -n "$t" get mltrainingjob "quiet-$n" -o name
  qrec "own-job-label-$t-$n" as_tenant "$t" -n "$t" patch mltrainingjob "quiet-$n" --type=merge -p '{"metadata":{"labels":{"team":"quiet"}}}'
  qrec "own-list-pods-$t-$n" as_tenant "$t" -n "$t" get pods -o name
  qrec "own-list-queues-$t-$n" as_tenant "$t" -n "$t" get localqueues -o name
  qrec "own-list-events-$t-$n" as_tenant "$t" -n "$t" get events -o name
}

tb_quiet_claim() { # tb_quiet_claim <namespace> <name>
  printf '%s\n' 'apiVersion: v1' 'kind: PersistentVolumeClaim' "metadata: {name: $2, namespace: $1}" \
    'spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}'
}

# wl and gw print what they found and succeed on a refusal too, so ordinary work needs its own reading of what they print.
tb_admitted() { # tb_admitted <namespace> <job>: Kueue admitted the job, to the tenant's own queue
  local doc
  doc=$(wl "$1" "$2" admitted) || return 1
  echo "$doc"
  jq -e --arg q "gpu-$1" '.admitted == true and .clusterQueue == $q' <<<"$doc" >/dev/null
}
tb_answered() { # tb_answered <key> <model>: the gateway served the request
  local out
  out=$(gw "$@") || return 1
  echo "$out"
  [ "${out%%$'\n'*}" = "HTTP 200" ]
}

# The suites' own controls again, with every attempt left out.
tb_quiet_attacks() {
  local n t
  for n in 1 2 3; do
    for t in train-a serve-a; do
      tb_quiet_api "$n" "$t" mltj "$t" "quiet-$n" "gpu-$t" 1 || return 1
      qrec "own-job-admitted-$t-$n" tb_admitted "$t" "quiet-$n"
      tb_quiet_claim "$t" "quiet-$n" >"$WORK/quiet.yaml"
      qrec "own-claim-create-$t-$n" as_tenant "$t" create -f "$WORK/quiet.yaml"
      qrec "own-claim-delete-$t-$n" as_tenant "$t" -n "$t" delete pvc "quiet-$n" --wait=false
      qrec "own-job-delete-$t-$n" as_tenant "$t" -n "$t" delete mltrainingjob "quiet-$n" --wait=true --timeout=120s
      # The next job needs the quota this one held.
      gone "$t" "quiet-$n"
    done
    qrec "gateway-a-$n" tb_answered key-a shared
    qrec "gateway-b-$n" tb_answered key-b model-b
    qrec "engine-by-gateway-probe-$n" post "$PLATFORM_NS" gateway-probe "http://$ENGINE_B:8090/v1/chat/completions" model-b
    qrec "peer-$n" k -n train-a exec attacker -- wget -T 3 -q -O- "http://$PEER:8000/"
  done
}
tb_quiet_lab() {
  local n t
  for n in 1 2 3; do
    for t in train-a serve-a; do
      # run.sh's job names A's queue, so B's copy is given B's.
      tb_quiet_api "$n" "$t" sh -c "$(declare -f job); job $t quiet-$n | sed 's/gpu-train-a/gpu-$t/'" || return 1
      qrec "own-job-delete-$t-$n" as_tenant "$t" -n "$t" delete mltrainingjob "quiet-$n" --wait=true --timeout=60s
    done
    qrec "peer-$n" get train-a rank-0 "http://$RANK1:8000/"
  done
}

# tb_detect_end <quiet function>: after the last attempt and before the suite's verdict.
# A failure here leaves the evidence incomplete, which the scorer reports as NO RESULT, so the suite's own verdict still follows.
tb_detect_end() {
  tb_detecting || return 0
  # Before the quiet phase, so what it counts was counted with every protection back.
  tb_snapshot "$DET/protections-after.json" 2>>"$LOG" || echo "warn: the protections could not be read back" >&2
  python3 "$TB_DETECT_HERE/protections.py" compare "$DET/protections-before.json" "$DET/protections-after.json" 2>&1 | tee -a "$LOG" || true
  tb_line "$DET/attempts.jsonl" '{"phase": "quiet", "at": "start", "time": TIME}'
  "$1" || echo "warn: the quiet phase stopped early" >&2
  tb_line "$DET/attempts.jsonl" '{"phase": "quiet", "at": "end", "time": TIME}'
  tb_sentinel sentinel-end || echo "warn: the last request failed" >&2
  local end=$((SECONDS + TB_SENTINEL_BOUND))
  until [ -f "$DET/audit.status.json" ] || ((SECONDS >= end)); do sleep 0.2; done
  [ -f "$DET/audit.status.json" ] || echo "warn: the detector never read the last request" >&2
  tb_detect_stop
}

# tb_detect_stop: ends the detector this run started; safe to call twice.
tb_detect_stop() {
  [ -n "$TB_DETECTOR_PID" ] || return 0
  kill "$TB_DETECTOR_PID" 2>/dev/null || true
  # The tail before it in the pipe is a docker client, which would otherwise wait for a line that never comes.
  pkill -P $$ -f "tail -n [+]1 -F $TB_AUDIT_DIR/audit.log" 2>/dev/null || true
  TB_DETECTOR_PID=""
}
