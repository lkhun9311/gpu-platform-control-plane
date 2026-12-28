#!/usr/bin/env bash
# Installs what lets a release take a wrong replica out (config/release-containment), the limit before the right.
#
# Usage: hack/model-release/install-containment.sh CONTEXT NAMESPACE POD
#   NAMESPACE POD  any running Pod, which is asked about in a dry run and never changed
#
# The right to patch Pods is given only once the API server was seen to refuse by both policies.
# Applying the two together would not do, because the server enforces a policy only a moment after it stored it.
set -euo pipefail
cd "$(dirname "$0")/../.."
[ $# = 3 ] || { echo "usage: install-containment.sh CONTEXT NAMESPACE POD" >&2; exit 2; }
context=$1 namespace=$2 pod=$3
WAIT_S=${CONTAINMENT_WAIT_S:-60}
AS=system:serviceaccount:control-api:release-containment
k() { timeout -k 5 45 kubectl --context "$context" --request-timeout=30s "$@"; }

# Asked with an administrator's rights under the identity's name, because the identity has none yet.
# Anything but the policy's own refusal counts as not in force, a refusal by RBAC included.
held() {
  local said
  if said=$(k -n "$namespace" patch pod "$pod" --dry-run=server --as="$AS" --as-group=system:masters --type=merge \
    -p '{"metadata":{"labels":{"platform.lkhun9311.github.io/containment-probe":"refused"}}}' 2>&1); then
    why="a forbidden change to a Pod was allowed"
  elif [[ "$said" != *"ValidatingAdmissionPolicy 'release-containment'"* ]]; then
    why="a forbidden change to a Pod was not refused by the policy: $said"
  elif said=$(k -n control-api create token release-containment --duration=1h 2>&1 >/dev/null); then
    why="a token for an hour was given"
  elif [[ "$said" != *"ValidatingAdmissionPolicy 'release-containment-tokens'"* ]]; then
    why="a token for an hour was not refused by the policy: $said"
  else
    return 0
  fi
  return 1
}

k apply -k config/release-containment/policy
end=$((SECONDS + WAIT_S)) why=""
until held; do
  ((SECONDS < end)) || { echo "install-containment.sh: no right is given: $why" >&2; exit 1; }
  sleep 1
done
k apply -k config/release-containment/rights
