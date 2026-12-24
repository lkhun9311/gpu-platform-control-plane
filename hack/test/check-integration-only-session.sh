#!/usr/bin/env bash
#
# Checks the integration session's local control flow without reaching a cluster or registry.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

extract_function() {
  awk -v signature="$1() {" '
    $0 == signature { copying = 1 }
    copying { print }
    copying && $0 == "}" { exit }
  ' hack/eks-gitops-session.sh
}

functions=""
for name in integration_run integration_prepare_gate ok bad log; do
  functions+="$(extract_function "$name")"$'\n'
done
eval "$functions"

test_failures=0
test_ok() { printf 'ok: %s\n' "$*"; }
test_bad() { printf 'FAIL: %s\n' "$*"; test_failures=$((test_failures + 1)); }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
repo="$work/repo"
mkdir -p "$repo/hack/eks-integration" "$repo/ex/integration" "$repo/ex/integration/run"

# The stand-in runner writes the two records integration_run consumes after a successful phase run.
apply_runner="$repo/hack/eks-integration/run.sh"
{
  printf '%s\n' '#!/usr/bin/env bash'
  printf '%s\n' 'set -eu'
  printf '%s\n' 'mkdir -p "$1"'
  printf '%s\n' 'printf "%s\\n" "$DEADLINE" >"$1/deadline.txt"'
  printf '%s\n' 'printf "stub-run-id\\n" >"$1/run-id.txt"'
  printf '%s\n' 'printf "stub-phase\\tpassed\\n" >"$1/phases.tsv"'
} >"$apply_runner"
chmod +x "$apply_runner"

integration_prepare() { return "$PREPARE_RC"; }
kubectl() { printf '%s\n' standard; }

EXDIR="$repo/ex"
INTEGRATION_DIR="$EXDIR/integration"
CLUSTER=stub
GPU_DEADLINE=$(($(date +%s) + 3600))
INTEGRATION_BUDGET=60
INTEGRATION_AFTER_BUDGET=30
INTEGRATION_PHASES=stub-phase
failures=0

case_a_output="$work/case-a.out"
INTEGRATION_AFTER=""
(
  set -e
  cd "$repo"
  integration_run
  echo case-a-marker
) >"$case_a_output" 2>&1
case_a_status=$?
if ((case_a_status == 0)) && grep -qx case-a-marker "$case_a_output"; then
  test_ok "integration_run returns zero when INTEGRATION_AFTER is empty"
else
  test_bad "integration_run stopped before the empty-after marker with status $case_a_status"
fi
if grep -qx "$GPU_DEADLINE" "$INTEGRATION_DIR/run/deadline.txt"; then
  test_ok "run.sh receives GPU_DEADLINE when INTEGRATION_AFTER is empty"
else
  test_bad "run.sh received the wrong deadline without INTEGRATION_AFTER"
fi

INTEGRATION_AFTER='echo hook-ran "$EKSINT_RUN"'
if (cd "$repo" && integration_run) && grep -qx 'hook-ran stub-run-id' "$INTEGRATION_DIR/after.log"; then
  test_ok "INTEGRATION_AFTER receives the integration run id"
else
  test_bad "INTEGRATION_AFTER did not record the integration run id"
fi
if grep -qx "$((GPU_DEADLINE - INTEGRATION_AFTER_BUDGET))" "$INTEGRATION_DIR/run/deadline.txt"; then
  test_ok "run.sh leaves INTEGRATION_AFTER_BUDGET before GPU_DEADLINE"
else
  test_bad "run.sh did not leave INTEGRATION_AFTER_BUDGET before GPU_DEADLINE"
fi

run_gate_case() {
  local only=$1 prepare_rc=$2 want=$3 label=$4
  failures=0
  INTEGRATION=yes
  INTEGRATION_ONLY="$only"
  PREPARE_RC="$prepare_rc"
  integration_prepare_gate >"$work/gate-$only-$prepare_rc.out" 2>&1
  if ((failures == want)); then
    test_ok "$label"
  else
    test_bad "$label expected failures=$want, got $failures"
  fi
}

run_gate_case yes 1 1 "integration-only counts a preparation failure"
run_gate_case no 1 0 "a study ignores a preparation failure"
run_gate_case yes 0 0 "successful preparation leaves failures unchanged"

if ((test_failures > 0)); then
  exit 1
fi
