#!/usr/bin/env bash

# The rehearsal can reuse the same client image through a side-loaded tag.
# shellcheck disable=SC2034
CLIENT_IMAGE=${CLIENT_IMAGE:-python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016}
# The CPU preflight pulls the exact vectorAdd image the paid probe will need, to prove a node can fetch it.
# shellcheck disable=SC2034
EKS_PROBE_IMAGE=nvcr.io/nvidia/k8s/cuda-sample:vectoradd-cuda12.5.0@sha256:7c7540bdf1f942d4fb6db97069fd6c289471b54ac29e3c7fcdf914cf77af7d41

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
  # $3 names the run in a label, so the cleanup can tell the objects this run created from any already there.
  local sa=$1 namespace=$2 run=$3
  cat <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: failover-serving-eviction, labels: {failover-run: "$run"}}
rules:
  - {apiGroups: [""], resources: [pods/eviction], verbs: [create]}
  - {apiGroups: [apps], resources: [deployments], verbs: [get, patch]}
  - {apiGroups: [apps], resources: [replicasets], verbs: [get]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: failover-serving-eviction, labels: {failover-run: "$run"}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: failover-serving-eviction}
subjects: [{kind: ServiceAccount, name: $sa, namespace: $namespace}]
EOF
}

operator_flag_probe_args() {
  # Help exits during flag parsing so the probe can verify the flag without starting the manager.
  printf '%s\n' /manager --gpu-fault-evict-serving --help
}
