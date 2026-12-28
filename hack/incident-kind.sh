#!/usr/bin/env bash
# Can a failed request be explained, and its charge stated, after the Pods that handled it are deleted (issue #1132)?
#
# On a kind cluster of its own, made and deleted by hack/billing-e2e-kind.sh, whose setup it reuses, it adds
# config/incident-logs, config/tracing-kind, Prometheus with an Alertmanager whose only receiver is a webhook, and
# billing's web service, and then runs four windows of the same length:
#   control   none
#   engine    the engine Pod of long streams is force-deleted
#   ingest    the control API loses its path to the gateway's usage ledger, and gets it back
#   gateway   the gateway's process is SIGKILLed with streams in flight
# Then others use two of the killed gateway's request IDs: an engine that prints lines in the gateway's format, a call
# without a valid key, and a second tenant that is billed for its own call.
# None of them may change what is said of the first tenant's request.
# It also tries the log store from a namespace without the readers' label, and each token on the other's path.
# Then it deletes the gateway and engine Pods and asks platformctl incident for one request of each window.
# hack/incident-kind/score.py compares every verdict with billing's own tables, and every alert with the receiver.
#
# It refuses to start where hack/billing-e2e-kind.sh does: under 8 GiB of available memory, or beside another kind cluster.
# Expected: about 50 minutes and 6 GiB; the run before the steps above took 45, and they are estimated.
#
# Usage: hack/incident-kind.sh   (KEEP=1 leaves the cluster up; KUSTOMIZE, HELM, CHART override tools)
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
export KUSTOMIZE=${KUSTOMIZE:-bin/kustomize} HELM=${HELM:-helm}
export CHART=${CHART:-$HOME/.cache/helm/repository/kube-prometheus-stack-88.3.0.tgz}
# Refused before a cluster exists, so a missing tool costs nothing.
for tool in "$HELM" "$KUSTOMIZE" kubectl jq go python3; do
  command -v "$tool" >/dev/null || { echo "ABORT: $tool not found" >&2; exit 1; }
done
[ -f "$CHART" ] || { echo "ABORT: chart $CHART not found; set CHART" >&2; exit 1; }
AFTER_SETUP=$PWD/hack/incident-kind/windows.sh exec bash hack/billing-e2e-kind.sh "$@"
