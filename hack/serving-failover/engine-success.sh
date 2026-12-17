#!/usr/bin/env bash
# Prints the engine's vllm:request_success_total, summed over its label sets, read inside the engine's own container.
#
#   engine-success.sh CONTEXT NAMESPACE POD PORT
#
# It reads through kubectl exec and not the API server's Pod proxy, because an EKS control plane may reach only the
# ports its security group opens to the nodes, and the engine's port is not one of them.
# A read that fails, or that carries no counter line, exits 1 and prints nothing, so a missing counter is never read as 0.
set -uo pipefail
ctx=${1:?context} ns=${2:?namespace} pod=${3:?pod} port=${4:?port}
body=$(kubectl --context "$ctx" --request-timeout=30s -n "$ns" exec "$pod" -- \
  python3 -c "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:$port/metrics', timeout=10).read().decode())") || exit 1
awk '/^vllm:request_success_total/ {s += $NF; n++} END {if (!n) exit 1; print s}' <<<"$body"
