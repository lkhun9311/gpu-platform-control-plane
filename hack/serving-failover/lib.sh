#!/usr/bin/env bash
# What the runner, its CPU preflight, the rehearsal and the EKS session share: the registered timings, the bounds the
# session's deadline is made of, and the manifests.
# shellcheck disable=SC2034 # most of these are read by the scripts that source this file

# The rehearsal can reuse the same client image through a side-loaded tag.
CLIENT_IMAGE=${CLIENT_IMAGE:-python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016}

# ---------------------------------------------------------------------------------------------------------------------
# The registered repetitions and timings; score.py holds the same numbers as its rules, and test_run.py compares them.

# Four blocks of L, E and S, each in another order and no arm twice in a row; H and K open the session and F and G close it.
STUDY_TAGS="H1 K1 L1 E1 S1 E2 L2 S2 L3 S3 E3 S4 L4 E4 F1 G1"
STEADY_S=35
# The window every arm is counted over, from the fault on; one number, so no arm is counted longer than another.
WINDOW_S=600
QUIET_S=120
LOAD_INTERVAL_S=0.5
LOAD_TIMEOUT_S=30

# K and L leave the engine to Kubernetes, L with a liveness probe on it; every other arm runs with the serving recovery on.
arm_recovers() { [[ "$1" != [KL]* ]]; }
arm_liveness() { [[ "$1" == L* ]]; }
# arm_flags: the operator's own flags that make the arm, beside the ones every arm has.
arm_flags() {
  if arm_recovers "$1"; then echo --gpu-fault-evict-serving; fi
  if arm_liveness "$1"; then echo --engine-liveness-probe; fi
}
arm_rollout() { if [[ "$1" == [SG]* ]]; then echo Surge; else echo Recreate; fi; }
arm_signals() { [[ "$1" != H* ]]; }
arm_stalls() { [[ "$1" == [KLES]* ]]; }

# ---------------------------------------------------------------------------------------------------------------------
# The bounds of the waits run.sh makes, each named where it is used there.
# The session's TTL is their sum, so a wait added to run.sh has to be added here.

# One kubectl call never takes longer than this, whatever the API server does.
CALL_S=45
EXPORTER_WAIT_S=600
READ_WAIT_S=120
IDLE_WAIT_S=300
QUOTA_WAIT_S=300
PREPULL_WAIT_S=1200
CLIENT_WAIT_S=300
# A rollout and the lease's handover, which took under a minute together on 2026-12-13.
OPERATOR_WAIT_S=300
ENGINE_CREATE_WAIT_S=60
# The engine's startup probe gives up after 900 s, and its image is on both nodes by then.
ENGINE_START_WAIT_S=1200
CALIBRATE_WAIT_S=300
CLEAR_WAIT_S=60
ROLL_WAIT_S=600
WATCH_WAIT_S=120
STALL_WAIT_S=30
STOP_LOAD_WAIT_S=$((LOAD_TIMEOUT_S + 45))
# The calls that are not waits, for the preparation and for one repetition.
# Each normally answers in under a second, so this is room for a slow API server and not for every call timing out.
PREPARE_CALLS_S=300
REP_CALLS_S=120
# A repetition that changes nothing still reads the operator and the engine back.
SETTLED_WAIT_S=60
# What the cleanup keeps of DEADLINE for itself.
TEARDOWN_RESERVE_S=900

prepare_budget_s() {
  echo $((EXPORTER_WAIT_S + 2 * READ_WAIT_S + IDLE_WAIT_S + QUOTA_WAIT_S + PREPULL_WAIT_S + CLIENT_WAIT_S + OPERATOR_WAIT_S +
    ENGINE_CREATE_WAIT_S + ENGINE_START_WAIT_S + CALIBRATE_WAIT_S + 2 * CLEAR_WAIT_S + 4 * CLEAR_WAIT_S + PREPARE_CALLS_S))
}

# setup_budget_s TAG PREVIOUS: a change of the operator's flags or of the rollout is a restart, and so is the engine that
# replaces one that was frozen, as K, L and the preparation's trial leave one; anything else is a read.
# In E and S the platform has already replaced the frozen engine when the repetition ends.
# The engine a repetition leaves behind is settled by then, or it failed; one that failed is given up to ROLL_WAIT_S from
# the end of the session, and a later repetition that no longer fits is then not run.
setup_budget_s() {
  local s=0 before now
  before=$(arm_flags "${2:-H}") now=$(arm_flags "$1")
  if [[ "$before" == "$now" ]]; then s=$SETTLED_WAIT_S; else s=$OPERATOR_WAIT_S; fi
  if [[ "$(arm_rollout "$1")" == "$(arm_rollout "${2:-H}")" && -n "$2" && "$2" != K* && "$1$2" != *L* ]]; then echo $((s + SETTLED_WAIT_S)); else echo $((s + ROLL_WAIT_S)); fi
}

# measure_budget_s TAG [WINDOW]: one repetition once its setup is done.
measure_budget_s() {
  local s=$((WATCH_WAIT_S + STEADY_S + STOP_LOAD_WAIT_S + REP_CALLS_S))
  case "$1" in
    H*) echo $((s + QUIET_S)) ;;
    *) echo $((s + STALL_WAIT_S + ${2:-$WINDOW_S} + CLEAR_WAIT_S)) ;;
  esac
}

# study_budget_s: from the runner's start to the end of its cleanup when every wait takes its whole bound.
study_budget_s() {
  local tag before="" s
  s=$(($(prepare_budget_s) + TEARDOWN_RESERVE_S))
  for tag in $STUDY_TAGS; do
    s=$((s + $(setup_budget_s "$tag" "$before") + $(measure_budget_s "$tag")))
    before=$tag
  done
  echo "$s"
}

# fault_offset_s: how far ahead of the clock each sample is injected.
# DCGM's own polling overtakes an injected sample once its timestamp passes, which would end the fault mid-measurement,
# so it is longer than the longest repetition.
# It is one number for the whole run: a later injection at the same offset is newer still, so a clear supersedes a fault
# (docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md).
fault_offset_s() { echo $(($(measure_budget_s K1) + 300)); }

# ---------------------------------------------------------------------------------------------------------------------
# Manifests.

eks_engine_spec() {
  local name=$1 model=$2 rollout=$3 namespace=${4:-}
  local -a edits=(-e "s/^  name: release$/  name: $name/" -e "s/name: qwen25-release/name: $model/" -e "s/rollout: Surge/rollout: $rollout/")
  if [[ -n "$namespace" ]]; then
    edits+=(-e "s/^  namespace: serve-a$/  namespace: $namespace/")
  fi
  sed "${edits[@]}" "$REPO/hack/eks-serve/release-study/releases-surge/v1.yaml"
}

operator_move_checks() {
  # The explicit subresource flag keeps kubectl from reading pods/eviction as a Pod named eviction.
  printf '%s\n' 'create pods --subresource=eviction' 'get deployments.apps' 'patch deployments.apps' 'get replicasets.apps'
}

eviction_rbac_manifest() {
  local sa=$1 namespace=$2
  cat <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: failover-serving-eviction}
rules:
  - {apiGroups: [""], resources: [pods/eviction], verbs: [create]}
  - {apiGroups: [apps], resources: [deployments], verbs: [get, patch]}
  - {apiGroups: [apps], resources: [replicasets], verbs: [get]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: failover-serving-eviction}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: failover-serving-eviction}
subjects: [{kind: ServiceAccount, name: $sa, namespace: $namespace}]
EOF
}

# stopper_manifest NAME NAMESPACE NODE USER: the Pod that freezes and thaws an engine from its node's process IDs.
# It runs as the engine's own user and with no capability: that is all a signal needs, and hostPID is what makes PID 1 of
# the engine's container an ordinary process to it.
stopper_manifest() {
  cat <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: $2}
spec:
  hostPID: true
  nodeName: $3
  automountServiceAccountToken: false
  tolerations: [{operator: Exists}]
  containers:
    - name: stopper
      image: $CLIENT_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "infinity"]
      securityContext:
        runAsUser: $4
        privileged: false
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
        seccompProfile: {type: RuntimeDefault}
      volumeMounts: [{name: scripts, mountPath: /scripts}]
  volumes: [{name: scripts, configMap: {name: failover-client}}]
EOF
}

operator_flag_probe_args() {
  # Help exits during flag parsing so the probe can verify the flag without starting the manager.
  printf '%s\n' /manager --gpu-fault-evict-serving --engine-liveness-probe --help
}

# eks_questions: prompts with one right answer each; run.sh keeps those the healthy engine answers right three times.
eks_questions() {
  python3 -I -c 'import json
pairs = [(1, 2), (2, 2), (3, 2), (4, 2), (5, 2), (6, 2), (3, 3), (4, 4), (5, 3), (6, 3), (7, 1), (8, 1)]
print(json.dumps([[f"What is {a} + {b}? Answer with the number only.", str(a + b)] for a, b in pairs]))'
}
# The stub answers every prompt with the same four tokens.
kind_questions() { echo '[["one", "xxxx"], ["two", "xxxx"], ["three", "xxxx"], ["four", "xxxx"]]'; }
MIN_QUESTIONS=4

# A request that asks the engine itself for a token, with no gateway between, as a program for python3 -c.
# It says whether a token came within the limit, and a refusal is told from silence.
DIRECT_PROBE='import json, sys, urllib.request
url, model, limit = sys.argv[1], sys.argv[2], float(sys.argv[3])
body = json.dumps({"model": model, "max_tokens": 1, "stream": True, "messages": [{"role": "user", "content": "Say one word."}]}).encode()
out = {"token": False, "status": None, "error": None}
try:
    req = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=limit) as r:
        out["status"] = r.status
        for line in r:
            line = line.decode().strip()
            if line.startswith("data:") and "[DONE]" not in line and any((c.get("delta") or {}).get("content") for c in json.loads(line[5:]).get("choices") or []):
                out["token"] = True
                break
except Exception as e:
    out["error"] = type(e).__name__ + ": " + str(e)[:200]
print(json.dumps(out))'
