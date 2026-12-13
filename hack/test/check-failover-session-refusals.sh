#!/usr/bin/env bash
#
# Runs STUDY=failover against stubs to prove its refusals happen before any card can be bought.
#
# Run this test with bash hack/test/check-failover-session-refusals.sh.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin" "$work/repo/hack/lib" "$work/repo/hack/eks-serve/release-study"
cat >"$work/bin/stub" <<'EOF'
#!/usr/bin/env bash
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >>"${STUB_CALLS:?the stub needs a call log}"
case "$tool $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  *) echo "stub $tool refuses $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/stub"
for tool in aws terraform kubectl helm gh docker; do ln -s stub "$work/bin/$tool"; done

cp hack/eks-gitops-session.sh "$work/repo/hack/"
cp hack/lib/phase-supervisor.sh hack/lib/session-teardown.sh hack/lib/session-lease.sh \
  hack/lib/restart-session.sh hack/lib/train-session.sh hack/lib/gpu-ttl.sh \
  "$work/repo/hack/lib/"
cp hack/eks-serve/release-study/lib.sh "$work/repo/hack/eks-serve/release-study/"
# The refusal copy replaces only cgroup entry because no case is allowed to reach a paid phase.
printf '\nphase_supervisor_enter() { return 0; }\n' >>"$work/repo/hack/lib/phase-supervisor.sh"

session() {
  local name=$1 want=$2 out rc calls
  shift 2
  calls="$work/$name.calls"
  : >"$calls"
  out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" \
    SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=failover TTL_MINUTES=470 \
    EXDIR="$work/$name" "$@" timeout 30 bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  if ((rc == 0)); then
    bad "$name exited successfully"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name did not say '$want': $(grep -m1 FATAL <<<"$out")"
  elif grep -Eq '^terraform .*\b(apply|destroy)\b|^aws eks update-nodegroup-config\b|^aws .*\b(create|run-instances)\b' "$calls"; then
    bad "$name reached a buying call: $(grep -E '^terraform .*\b(apply|destroy)\b|^aws eks update-nodegroup-config\b|^aws .*\b(create|run-instances)\b' "$calls" | head -1)"
  else
    ok "$name"
  fi
}

session "without confirmation" "SESSION_CONFIRM=yes is required" SESSION_CONFIRM=
session "short TTL" "STUDY=failover needs TTL_MINUTES of at least 470" TTL_MINUTES=469
session "with KEEP_UP" "STUDY=failover refuses KEEP_UP=yes" KEEP_UP=yes
session "with TRAIN" "STUDY=failover refuses TRAIN=ddp" TRAIN=ddp
session "with On-Demand" "STUDY=failover runs on Spot only" RELEASE_CAPACITY=ON_DEMAND
session "with a higher Spot ceiling" 'STUDY=failover fixes a Spot ceiling of $0.68 an hour' MAX_SPOT_PRICE=0.69

handoff_dir="$work/handoff"
handoff_function="$handoff_dir/failover-handoff.sh"
handoff_record="$handoff_dir/record"
mkdir -p "$handoff_dir/serving-failover/source/hack/serving-failover"
awk '/^failover_handoff\(\) \{$/ { copying=1 } copying { print } copying && /^}$/ { exit }' \
  hack/eks-gitops-session.sh >"$handoff_function"
cat >"$handoff_dir/serving-failover/source/hack/serving-failover/run.sh" <<'EOF'
#!/usr/bin/env bash
{
  printf 'TARGET=%s\n' "$TARGET"
  printf 'CONTEXT=%s\n' "$CONTEXT"
  printf 'CONFIRM_CONTEXT=%s\n' "$CONFIRM_CONTEXT"
  printf 'OPERATOR_IMAGE=%s\n' "$OPERATOR_IMAGE"
  printf 'DEADLINE=%s\n' "$DEADLINE"
  printf 'CTRL_WINDOW=%s\n' "$CTRL_WINDOW"
  printf 'PINNED_COMMIT=%s\n' "$PINNED_COMMIT"
  printf 'ARG=%s\n' "$1"
} >"$HANDOFF_RECORD"
EOF
chmod +x "$handoff_dir/serving-failover/source/hack/serving-failover/run.sh"
printf '%040d\n' 1 >"$handoff_dir/serving-failover/tooling-commit.txt"
EXDIR="$handoff_dir"
# shellcheck disable=SC2034 # read by the sourced failover_handoff
CLUSTER=test-cluster
# shellcheck disable=SC2034 # read by the sourced failover_handoff
FAILOVER_OPERATOR_IMAGE='registry.example/gpu-platform-e2e/controller@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'
GPU_DEADLINE=$(($(date +%s) + 3600))
HANDOFF_RECORD="$handoff_record"
export HANDOFF_RECORD
# The hand-off is sourced from the extracted production function and can reach only the local stub runner.
# shellcheck source=/dev/null # the function is extracted at run time
source "$handoff_function"
if ! failover_handoff; then
  bad "hand-off did not run"
elif ! grep -Fxq 'TARGET=eks' "$handoff_record" ||
  ! grep -Fxq 'CONTEXT=test-cluster' "$handoff_record" ||
  ! grep -Fxq 'CONFIRM_CONTEXT=test-cluster' "$handoff_record" ||
  ! grep -Eq '^OPERATOR_IMAGE=.*@sha256:[[:xdigit:]]{64}$' "$handoff_record" ||
  ! grep -Fxq "DEADLINE=$((GPU_DEADLINE - 600))" "$handoff_record" ||
  ! grep -Fxq 'CTRL_WINDOW=300' "$handoff_record" ||
  ! grep -Fxq "PINNED_COMMIT=$(cat "$handoff_dir/serving-failover/tooling-commit.txt")" "$handoff_record" ||
  ! grep -Fxq "ARG=$EXDIR/serving-failover/run" "$handoff_record"; then
  bad "hand-off passed the wrong runner contract: $(tr '\n' ' ' <"$handoff_record")"
else
  ok "hand-off"
fi

prepare_body=$(awk '/^failover_prepare\(\) \{$/ { copying=1 } copying { print } copying && /^}$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$prepare_body" == *'git archive "$head" --'* ]] ||
  [[ "$prepare_body" != *'git archive "$head" | tar -x -C "$source"'* ]]; then
  bad "failover_prepare does not extract exactly the full archived tree"
else
  ok "failover_prepare extracts the full archived tree"
fi
if [[ "$prepare_body" == *'launched_at=$(date +%s)'* ]] &&
  [[ "$prepare_body" == *'tag="failover-${head:0:12}-${launched_at}"'* ]]; then
  ok "the controller image tag includes the commit prefix and launch timestamp"
else
  bad "the controller image tag does not include a launch timestamp"
fi
prepare_call=$(grep -n '^if \[\[ "$STUDY" == failover \]\] && ! failover_prepare; then$' hack/eks-gitops-session.sh | cut -d: -f1)
cluster_apply=$(grep -n '^log "terraform apply (cluster)' hack/eks-gitops-session.sh | cut -d: -f1)
if [[ -n "$prepare_call" && -n "$cluster_apply" ]] && ((prepare_call < cluster_apply)); then
  ok "the controller image is built and pushed before terraform apply"
else
  bad "the controller image is not built and pushed before terraform apply"
fi

rebalance_dir="$work/rebalance"
mkdir -p "$rebalance_dir/hack/lib" "$rebalance_dir/ex"
cp hack/lib/capacity-rebalance.sh "$rebalance_dir/hack/lib/"
cat >"$rebalance_dir/hack/lib/gpu-ttl.sh" <<'EOF'
ttl_arm() { TTL_SCHEDULE_NAME=stub-ttl; }
EOF
(
  session_source="$PWD/hack/eks-gitops-session.sh"
  cd "$rebalance_dir" || exit 1
  bash -c '
EXDIR=$1
STUDY=failover RELEASE_CAPACITY=SPOT NODEGROUP=gpu CLUSTER=stub SERVE_CARDS=2
MAX_SPOT_PRICE=0.68 REGION=test-region SERVE_INSTANCE_TYPE=g5.xlarge
KILL_AT=$(($(date +%s) + 600 * 60)) SERVE_BUDGET=100 WAIT_GPU_NODE=0
TTL_ROLE_ARN=stub LEASE_KEY=stub GPU_TTL_FILE=$EXDIR/gpu-ttl
log() { :; }
ok() { :; }
bad() { printf "%s\n" "$*" >>"$EXDIR/bad"; }
kc() { return 1; }
ready_names() { :; }
lease_set_gpu() { return 0; }
aws() {
  printf "aws %s\n" "$*" >>"$EXDIR/calls"
  case "$*" in
    "eks list-nodegroups"*) echo gpu ;;
    "eks describe-nodegroup"*desiredSize*) echo 0 ;;
    "eks describe-nodegroup"*autoScalingGroups*) echo eks-gpu-stub-asg ;;
    "ec2 describe-spot-price-history"*) printf "test-zone\t0.50\n" ;;
    "autoscaling describe-auto-scaling-groups"*) echo False ;;
  esac
}
eval "$(awk "/^gpu_up\\(\\)/,/^}/" "$2")"
gpu_up
' _ "$rebalance_dir/ex" "$session_source" >/dev/null 2>&1
)
off=$(grep -n -- 'autoscaling update-auto-scaling-group' "$rebalance_dir/ex/calls" 2>/dev/null | head -1 | cut -d: -f1)
read_at=$(grep -n -- 'autoscaling describe-auto-scaling-groups' "$rebalance_dir/ex/calls" 2>/dev/null | head -1 | cut -d: -f1)
up=$(grep -n -- 'eks update-nodegroup-config' "$rebalance_dir/ex/calls" 2>/dev/null | head -1 | cut -d: -f1)
if [[ -n "$off" && -n "$read_at" && -n "$up" ]] && ((off < read_at && read_at < up)) &&
  grep -qx 'eks-gpu-stub-asg CapacityRebalance=False' "$rebalance_dir/ex/capacity-rebalance.txt" &&
  grep -qx 'after-scale-up eks-gpu-stub-asg CapacityRebalance=False' "$rebalance_dir/ex/capacity-rebalance.txt"; then
  ok "failover turns Capacity Rebalance off before scale-up and reads it back after scale-up"
else
  bad "failover did not turn Capacity Rebalance off around scale-up"
fi

if ((fails > 0)); then
  echo "check-failover-session-refusals: $fails failure(s)"
  exit 1
fi
echo "check-failover-session-refusals: all checks passed"
