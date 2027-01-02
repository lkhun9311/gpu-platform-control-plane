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

mkdir -p "$work/bin" "$work/repo/hack/lib" "$work/repo/hack/eks-serve/release-study" "$work/repo/hack/serving-failover"
cat >"$work/bin/stub" <<'EOF'
#!/usr/bin/env bash
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >>"${STUB_CALLS:?the stub needs a call log}"
case "$tool $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  "aws configure export-credentials"*)
    life='+1000 minutes'
    if [[ -n "${STUB_CRED_LATER_SECONDS:-}" && -e "$STUB_CALLS.cred" ]]; then life="+$STUB_CRED_LATER_SECONDS seconds"; fi
    : >"$STUB_CALLS.cred"
    printf '{"Version":"1","AccessKeyId":"ASIASTUB","SecretAccessKey":"stub-secret","SessionToken":"stub-token","Expiration":"%s"}\n' \
      "$(date -u -d "$life" +%Y-%m-%dT%H:%M:%SZ)" ;;
  "aws sts get-caller-identity"*) echo 111122223333 ;;
  # The ECR mirror holds every image a session asks for (hack/test/check-node-mirror.sh has the mirror that does not).
  "aws ecr batch-get-image"*) echo '{"layers": []}' ;;
  "aws eks list-clusters"*) echo None ;;
  "aws ecr describe-repositories"*) echo gpu-platform-e2e/controller ;;
  "aws ecr describe-images"*) printf 'sha256:%064d\n' 0 ;;
  "aws ecr get-login-password"*) echo stub-password ;;
  "aws lambda get-function"*) echo Active ;;
  "aws ssm get-parameter"*"/session-reaper/last-ok"*) date -u +%Y-%m-%dT%H:%M:%SZ ;;
  "aws ssm get-parameters-by-path"*) echo None ;;
  "aws ssm get-parameter"*)
    if [[ -f "$STUB_CALLS.lease" ]]; then cat "$STUB_CALLS.lease"; else echo ParameterNotFound >&2; exit 254; fi ;;
  "aws ssm put-parameter"*)
    args=("$@")
    for ((i = 0; i < ${#args[@]}; i++)); do
      [[ "${args[$i]}" != --value ]] || printf '%s' "${args[$((i + 1))]}" >"$STUB_CALLS.lease"
    done
    echo '{"Version":1}' ;;
  "gh api repos/"*"/destroy.yml --jq .state"*) echo disabled_manually ;;
  "gh api --paginate "*) echo 0 ;;
  "docker login"*) cat >/dev/null; exit 0 ;;
  "docker build"*) sleep "${STUB_DOCKER_SLEEP:-0}"; [[ -z "${STUB_DOCKER_FAIL:-}" ]] || { echo "stub docker build failed" >&2; exit 1; } ;;
  "docker push"*) exit 0 ;;
  *) echo "stub $tool refuses $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/stub"
for tool in aws terraform kubectl helm gh docker; do ln -s stub "$work/bin/$tool"; done

cp hack/eks-gitops-session.sh "$work/repo/hack/"
mkdir -p "$work/repo/infra/aws/bootstrap" && cp infra/aws/bootstrap/variables.tf "$work/repo/infra/aws/bootstrap/"
mkdir -p "$work/repo/hack/lib" "$work/repo/config/serving" && cp hack/lib/node-mirror.sh "$work/repo/hack/lib/" && cp config/serving/inferencedeployment.yaml "$work/repo/config/serving/"
cp hack/lib/phase-supervisor.sh hack/lib/session-teardown.sh hack/lib/session-lease.sh hack/lib/claim-volumes.sh \
  hack/lib/restart-session.sh hack/lib/train-session.sh hack/lib/gpu-ttl.sh hack/lib/lab-env.sh hack/lib/deploy-pin.sh \
  "$work/repo/hack/lib/"
cp hack/eks-serve/release-study/lib.sh "$work/repo/hack/eks-serve/release-study/"
cp hack/serving-failover/lib.sh "$work/repo/hack/serving-failover/"
# The refusal copy replaces only cgroup entry because no case is allowed to reach a paid phase.
printf '\nphase_supervisor_enter() { return 0; }\n' >>"$work/repo/hack/lib/phase-supervisor.sh"
git -C "$work/repo" init -q
git -C "$work/repo" add -A
git -C "$work/repo" -c user.name=t -c user.email=t@example.invalid commit -qm init

# The lab's coordinates come from outside the repository, so a run here is given AWS's documentation account and no lab file.
lab=(LAB_ACCOUNT=111122223333 STATE_BUCKET=stub-state STATE_KMS=stub-key GPUAAS_LAB_ENV=/nonexistent
  FAILOVER_STUDY_CONFIRM=yes)

session() {
  local name=$1 want=$2 out rc calls
  shift 2
  calls="$work/$name.calls"
  : >"$calls"
  out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" "${lab[@]}" \
    SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=failover TTL_MINUTES=665 \
    EXDIR="$work/$name" "$@" timeout 30 bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  local watchdog=""
  watchdog="$(cat "$work/$name/ttl.pid" 2>/dev/null || true)"
  if [[ "$watchdog" =~ ^[0-9]+$ ]]; then
    kill -- "-$watchdog" 2>/dev/null || kill "$watchdog" 2>/dev/null || true
  fi
  if [[ -n "$watchdog" ]]; then
    bad "$name armed a watchdog before refusing"
  elif ((rc == 0)); then
    bad "$name exited successfully"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name did not say '$want': $(grep -m1 FATAL <<<"$out")"
  elif grep -Eq '^terraform .*\b(apply|destroy)\b|^aws eks update-nodegroup-config\b|^aws .*\b(create|run-instances)\b' "$calls"; then
    bad "$name reached a buying call: $(grep -E '^terraform .*\b(apply|destroy)\b|^aws eks update-nodegroup-config\b|^aws .*\b(create|run-instances)\b' "$calls" | head -1)"
  else
    ok "$name"
  fi
}

session "without the study's own confirmation" "it needs FAILOVER_STUDY_CONFIRM=yes" FAILOVER_STUDY_CONFIRM=
session "without confirmation" "SESSION_CONFIRM=yes is required" SESSION_CONFIRM=
session "with another word for yes" "it needs FAILOVER_STUDY_CONFIRM=yes" FAILOVER_STUDY_CONFIRM=1
session "short TTL" "STUDY=failover needs TTL_MINUTES of at least 665" TTL_MINUTES=664
session "with KEEP_UP" "STUDY=failover refuses KEEP_UP=yes" KEEP_UP=yes
session "with TRAIN" "STUDY=failover refuses TRAIN=ddp" TRAIN=ddp
session "with On-Demand" "STUDY=failover runs on Spot only" RELEASE_CAPACITY=ON_DEMAND
session "with another instance type" "STUDY=failover is registered on g5.xlarge" SERVE_INSTANCE_TYPE=g5.2xlarge
session "with a higher Spot ceiling" 'STUDY=failover fixes a Spot ceiling of $0.68 an hour' MAX_SPOT_PRICE=0.69

# The budget is added up from the runner's library, so a runner that is not the committed one is not what it prices.
printf 'ENGINE_START_WAIT_S=1\n' >>"$work/repo/hack/serving-failover/lib.sh"
session "with an uncommitted runner" "STUDY=failover needs hack/serving-failover as it is committed"
git -C "$work/repo" checkout -q -- hack/serving-failover
printf 'study_budget_s() { echo none; }\n' >>"$work/repo/hack/serving-failover/lib.sh"
session "with a budget that is not a number" "could not add up the runner's budget"
git -C "$work/repo" checkout -q -- hack/serving-failover

prebuild_case() {
  local name=$1 want=$2 occupied=${3:-} out rc calls dir watchdog="" armed=""
  calls="$work/$name.calls"
  dir="$work/$name"
  mkdir -p "$dir"
  [[ -z "$occupied" ]] || mkdir -p "$dir/serving-failover/$occupied"
  : >"$calls"
  out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" STUB_DOCKER_FAIL=1 "${lab[@]}" \
    SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=failover TTL_MINUTES=665 EXDIR="$dir" \
    timeout 30 bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  watchdog="$(cat "$dir/ttl.pid" 2>/dev/null || true)"
  [[ -z "$watchdog" ]] || armed=1
  if [[ "$watchdog" =~ ^[0-9]+$ ]]; then
    kill -- "-$watchdog" 2>/dev/null || kill "$watchdog" 2>/dev/null || true
  fi
  if ((rc == 0)); then
    bad "$name exited successfully"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name did not say '$want': $(grep -m1 FATAL <<<"$out")"
  elif [[ -n "$armed" || -e "$dir/ttl.pid" ]] || grep -q '^aws ssm put-parameter' "$calls"; then
    bad "$name left a watchdog pid file or armed a session lease"
  else
    ok "$name"
  fi
}

prebuild_case "occupied failover output" "failover: output path already exists at $work/occupied failover output/serving-failover/run" run
prebuild_case "occupied preflight output" "failover: output path already exists at $work/occupied preflight output/serving-failover/preflight" preflight
prebuild_case "docker build failure" "failover: controller image build failed"

# Preparation can consume the pin's remaining margin, so the lease must stay absent when the second lifetime check refuses.
name="credential expires during preparation"
calls="$work/$name.calls"
dir="$work/$name"
mkdir -p "$dir"
: >"$calls"
out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" "${lab[@]}" \
  STUB_CRED_LATER_SECONDS=$(((665 + 40) * 60 + 3)) STUB_DOCKER_SLEEP=4 SESSION_CONFIRM=yes AWS_PROFILE=stub \
  EGRESS_CIDR=stub STUDY=failover TTL_MINUTES=665 EXDIR="$dir" timeout 30 \
  bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
watchdog="$(cat "$dir/ttl.pid" 2>/dev/null || true)"
if [[ "$watchdog" =~ ^[0-9]+$ ]]; then
  kill -- "-$watchdog" 2>/dev/null || kill "$watchdog" 2>/dev/null || true
fi
if [[ "$out" == *"FATAL: the pinned credential would not outlast the session after failover preparation"* ]] &&
  [[ ! -e "$calls.lease" && ! -e "$dir/ttl.pid" ]]; then
  ok "$name leaves no lease or watchdog"
else
  bad "$name left safety state or said: $(grep -m1 FATAL <<<"$out")"
fi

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
  printf 'WINDOW=%s\n' "$WINDOW"
  printf 'PINNED_COMMIT=%s\n' "$PINNED_COMMIT"
  printf 'ARMS=%s\n' "$ARMS"
  printf 'CONFIRM=%s\n' "$FAILOVER_STUDY_CONFIRM"
  printf 'KEEP=%s\n' "$KEEP"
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
ARMS=wrong-order
WINDOW=1
KEEP=1
FAILOVER_STUDY_CONFIRM=yes
export HANDOFF_RECORD ARMS WINDOW KEEP FAILOVER_STUDY_CONFIRM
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
  ! grep -Fxq 'WINDOW=' "$handoff_record" ||
  ! grep -Fxq "PINNED_COMMIT=$(cat "$handoff_dir/serving-failover/tooling-commit.txt")" "$handoff_record" ||
  ! grep -Fxq 'ARMS=' "$handoff_record" ||
  ! grep -Fxq 'CONFIRM=yes' "$handoff_record" ||
  ! grep -Fxq 'KEEP=0' "$handoff_record" ||
  ! grep -Fxq "ARG=$EXDIR/serving-failover/run" "$handoff_record"; then
  bad "hand-off passed the wrong runner contract: $(tr '\n' ' ' <"$handoff_record")"
else
  ok "hand-off"
fi
unset ARMS WINDOW KEEP FAILOVER_STUDY_CONFIRM

prepare_body=$(awk '/^failover_prepare\(\) \{$/ { copying=1 } copying { print } copying && /^}$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$prepare_body" == *'git archive "$head" --'* ]] ||
  [[ "$prepare_body" != *'git archive "$head" | tar -x -C "$source"'* ]]; then
  bad "failover_prepare does not extract exactly the full archived tree"
else
  ok "failover_prepare extracts the full archived tree"
fi
# A clean extraction root prevents files removed from the pinned commit from surviving a reused evidence directory.
if [[ "$prepare_body" == *'rm -rf "$source"'*'mkdir -p "$source"'*'git archive "$head" | tar -x -C "$source"'* ]]; then
  ok "failover_prepare removes a reused source tree before extraction"
else
  bad "failover_prepare can retain files from a reused source tree"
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
ttl_arm() { TTL_SCHEDULE_NAME=stub-ttl; printf '%s\n' "$3" >"$TTL_MINUTES_RECORD"; }
EOF
(
  session_source="$PWD/hack/eks-gitops-session.sh"
  cd "$rebalance_dir" || exit 1
  bash -c '
EXDIR=$1
STUDY=failover RELEASE_CAPACITY=SPOT NODEGROUP=gpu CLUSTER=stub SERVE_CARDS=2
MAX_SPOT_PRICE=0.68 REGION=test-region SERVE_INSTANCE_TYPE=g5.xlarge
KILL_AT=37000 SERVE_BUDGET=100 WAIT_GPU_NODE=0 FAILOVER_SCALE_DOWN_BUDGET=690
date() { if [[ "$*" == "+%s" ]]; then echo 1000; else command date "$@"; fi; }
TTL_ROLE_ARN=stub LEASE_KEY=stub GPU_TTL_FILE=$EXDIR/gpu-ttl TTL_MINUTES_RECORD=$EXDIR/gpu-minutes
log() { :; }
ok() { :; }
bad() { printf "%s\n" "$*" >>"$EXDIR/bad"; }
kc() { return 1; }
ready_names() { :; }
lease_set_gpu() { return 0; }
deploy_recheck() { return 0; }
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
  grep -qx 'after-scale-up eks-gpu-stub-asg CapacityRebalance=False' "$rebalance_dir/ex/capacity-rebalance.txt" &&
  grep -qx '588' "$rebalance_dir/ex/gpu-minutes"; then
  ok "failover turns Capacity Rebalance off before scale-up and reads it back after scale-up"
else
  bad "failover did not turn Capacity Rebalance off around scale-up or reserve 12 minutes for scale-down"
fi

# The failover TTL includes the same supervised scale-down interval that separates its GPU and watchdog deadlines.
if grep -Fq 'FAILOVER_SCALE_DOWN_BUDGET=$((WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA))' hack/eks-gitops-session.sh &&
  grep -Fq 'FAILOVER_POST_CARD_ALLOWANCE=$FAILOVER_SCALE_DOWN_BUDGET' hack/eks-gitops-session.sh; then
  ok "failover TTL includes the supervised scale-down budget"
else
  bad "failover TTL omits the supervised scale-down budget"
fi

failover_flow=$(awk '/^if \[\[ "\$STUDY" == failover \]\]; then$/ { copying=1 } copying && /^if \[\[ "\$SERVE" == yes/ { exit } copying { print }' hack/eks-gitops-session.sh)
preflight_body=$(awk '/^failover_preflight\(\) \{$/{ copying=1 } copying { print } copying && /^}$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$preflight_body" == *'failover_preflight() {'* &&
  "$preflight_body" == *'runner="$EXDIR/serving-failover/source/hack/serving-failover/preflight-cpu.sh"'* &&
  "$preflight_body" == *'PREFLIGHT_GRACE_S=120 ENGINE_NS=serve-a CLIENT_IMAGE=""'* &&
  "$preflight_body" == *'timeout --kill-after=30 "$FAILOVER_PREFLIGHT_BOUND" bash "$runner" "$out"'* ]]; then
  ok "failover_preflight runs the pinned CPU preflight under a timeout"
else
  bad "failover_preflight must run the pinned CPU preflight under a timeout"
fi
# The outer timeout must outlast every check bound and the namespace cleanup, or it would cut the cleanup it relies on.
script_bounds=$(($(sed -n 's/^ *run_check [a-z-]* \([0-9][0-9]*\) .*/\1/p' hack/serving-failover/preflight-cpu.sh | paste -sd+)))
cleanup_bound=$(sed -n 's/^  if ! timeout --signal=KILL \([0-9][0-9]*\) python3.*undo ns.*/\1/p' hack/serving-failover/preflight-cpu.sh)
outer_bound=$(bash -c "$(grep -m1 '^FAILOVER_PREFLIGHT_BOUND=' hack/eks-gitops-session.sh); echo \$FAILOVER_PREFLIGHT_BOUND")
if [[ -n "$script_bounds" && -n "$cleanup_bound" && -n "$outer_bound" ]] && ((outer_bound >= script_bounds + cleanup_bound)); then
  ok "the session's preflight bound $outer_bound s covers the script's $script_bounds s of checks and $cleanup_bound s of cleanup"
else
  bad "the session's preflight bound '${outer_bound}' must cover the script's '${script_bounds}' s of checks and '${cleanup_bound}' s of cleanup"
fi
if grep -q 'for t in jq timeout python3; do' hack/eks-gitops-session.sh && grep -q 'die "STUDY=failover needs \$t"' hack/eks-gitops-session.sh; then
  ok "STUDY=failover refuses a missing jq, timeout or python3 before anything is created"
else
  bad "STUDY=failover must refuse a missing jq, timeout or python3 before anything is created"
fi
if [[ "$failover_flow" == *'serve_step serve-rehearse; then'*'elif ! failover_preflight; then'*'>>"$GPU_INSTANCES_FILE"; then'*'elif gpu_up; then'* ]]; then
  ok "the failover CPU preflight gates the instance record and GPU scale-up after serve-rehearse"
else
  bad "the failover CPU preflight must run after serve-rehearse and before the instance record and GPU scale-up"
fi
flow_dir="$work/failover-flow"
mkdir -p "$flow_dir"
flow_out="$(bash -c '
STUDY=failover failures=0 GPU_INSTANCES_FILE=$1
serve_step() { return 0; }
failover_preflight() { return 0; }
gpu_up() { [[ -e "$GPU_INSTANCES_FILE" ]] && echo record-present || echo record-missing; return 1; }
train_down() { :; }
bad() { :; }
'"$failover_flow" _ "$flow_dir/instances" 2>&1)"
if [[ "$flow_out" == *record-present* ]]; then
  ok "failover creates the instance record before scale-up"
else
  bad "failover called gpu_up before creating the instance record: $flow_out"
fi
flow_out="$(bash -c '
STUDY=failover failures=0 GPU_INSTANCES_FILE=$1
serve_step() { return 0; }
failover_preflight() { return 1; }
gpu_up() { echo gpu-up; }
failover_step() { :; }
train_down() { echo teardown; }
bad() { :; }
'"$failover_flow" _ "$flow_dir/refused-instances" 2>&1)"
if [[ "$flow_out" == *teardown* && "$flow_out" != *gpu-up* && ! -e "$flow_dir/refused-instances" ]]; then
  ok "a failed CPU preflight reaches teardown before any GPU scale-up"
else
  bad "a failed CPU preflight must reach teardown without an instance record or gpu_up: $flow_out"
fi

# The preflight and the paid runner must check and use one client image, whatever the launching shell exported.
handoff_body=$(awk '/^failover_handoff\(\) \{$/{ copying=1 } copying { print } copying && /^}$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$handoff_body" == *'CLIENT_IMAGE="" bash "$runner" "$out"'* && "$preflight_body" == *'CLIENT_IMAGE=""'* ]]; then
  ok "the preflight and the paid runner both take the pinned client image"
else
  bad "the preflight and the paid runner must both clear CLIENT_IMAGE to take the pinned default"
fi
# A refusal or a timeout leaves no FAILED, so the session must still say how the preflight ended.
pf_dir="$work/preflight-exit"
mkdir -p "$pf_dir/serving-failover/source/hack/serving-failover"
printf 'exit 2\n' >"$pf_dir/serving-failover/source/hack/serving-failover/preflight-cpu.sh"
pf_out="$(bash -c '
eval "$1"
EXDIR=$2 CLUSTER=stub FAILOVER_OPERATOR_IMAGE=stub KILL_AT=1 FAILOVER_PREFLIGHT_BOUND=30
bad() { echo "BAD $*"; }
ok() { echo "OK $*"; }
failover_preflight
echo "rc=$?"
' _ "$preflight_body" "$pf_dir" 2>&1)"
if [[ "$pf_out" == *"BAD failover CPU preflight: exit 2 with no recorded check"* && "$pf_out" == *rc=1* ]]; then
  ok "a preflight that exits without FAILED is reported by its exit status"
else
  bad "a preflight that exits without FAILED must be reported by its exit status: $pf_out"
fi

step_function="$work/failover-step.sh"
awk '/^failover_step\(\) \{$/ { copying=1 } copying { print } copying && /^}$/ { exit }' \
  hack/eks-gitops-session.sh >"$step_function"
step_dir="$work/failover-step"
mkdir -p "$step_dir/serving-failover/source/hack/serving-failover"
touch "$step_dir/serving-failover/source/hack/serving-failover/run.sh"
step_deadline="$(bash -c '
source "$1"
EXDIR=$2
GPU_DEADLINE=2000
phase_mono() { echo 4000; }
date() { if [[ "$*" == "+%s" ]]; then echo 1000; else echo stub-time; fi; }
log() { :; }
bad() { :; }
ok() { :; }
DEADLINE_RECORD=$2/deadline
paid_phase() { printf "%s\n" "$2" >"$DEADLINE_RECORD"; return 1; }
failover_step || true
cat "$DEADLINE_RECORD"
' _ "$step_function" "$step_dir" 2>/dev/null)"
if [[ "$step_deadline" == 5000 ]]; then
  ok "failover supervision keeps the paid phase alive until the GPU deadline"
else
  bad "failover paid phase deadline was $step_deadline, not the GPU deadline 5000"
fi

if ((fails > 0)); then
  echo "check-failover-session-refusals: $fails failure(s)"
  exit 1
fi
echo "check-failover-session-refusals: all checks passed"
