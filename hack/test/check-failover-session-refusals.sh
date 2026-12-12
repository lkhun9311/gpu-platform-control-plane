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
    SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=failover TTL_MINUTES=310 \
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
session "short TTL" "STUDY=failover needs TTL_MINUTES of at least 310" TTL_MINUTES=309
session "with KEEP_UP" "STUDY=failover refuses KEEP_UP=yes" KEEP_UP=yes
session "with TRAIN" "STUDY=failover refuses TRAIN=ddp" TRAIN=ddp
session "with On-Demand" "STUDY=failover runs on Spot only" RELEASE_CAPACITY=ON_DEMAND

handoff_dir="$work/handoff"
handoff_function="$handoff_dir/failover-handoff.sh"
handoff_record="$handoff_dir/record"
mkdir -p "$handoff_dir/serving-failover/tooling/hack/serving-failover"
awk '/^failover_handoff\(\) \{$/ { copying=1 } copying { print } copying && /^}$/ { exit }' \
  hack/eks-gitops-session.sh >"$handoff_function"
cat >"$handoff_dir/serving-failover/tooling/hack/serving-failover/run.sh" <<'EOF'
#!/usr/bin/env bash
{
  printf 'TARGET=%s\n' "$TARGET"
  printf 'CONTEXT=%s\n' "$CONTEXT"
  printf 'CONFIRM_CONTEXT=%s\n' "$CONFIRM_CONTEXT"
  printf 'OPERATOR_IMAGE=%s\n' "$OPERATOR_IMAGE"
  printf 'DEADLINE=%s\n' "$DEADLINE"
  printf 'CTRL_WINDOW=%s\n' "$CTRL_WINDOW"
  printf 'ARG=%s\n' "$1"
} >"$HANDOFF_RECORD"
EOF
chmod +x "$handoff_dir/serving-failover/tooling/hack/serving-failover/run.sh"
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
  ! grep -Fxq "ARG=$EXDIR/serving-failover/run" "$handoff_record"; then
  bad "hand-off passed the wrong runner contract: $(tr '\n' ' ' <"$handoff_record")"
else
  ok "hand-off"
fi

if ((fails > 0)); then
  echo "check-failover-session-refusals: $fails failure(s)"
  exit 1
fi
echo "check-failover-session-refusals: all checks passed"
