#!/usr/bin/env bash
#
# Runs STUDY=sched against stubs: its refusals come before anything is created, and its purchase follows its gates.
#
# Run this test with bash hack/test/check-sched-session.sh.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin" "$work/repo/hack" "$work/repo/config" "$work/ex"
cat >"$work/bin/stub" <<'EOF2'
#!/usr/bin/env bash
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >>"${STUB_CALLS:?the stub needs a call log}"
case "$tool $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  "aws configure export-credentials"*)
    printf '{"Version":"1","AccessKeyId":"ASIASTUB","SecretAccessKey":"stub-secret","SessionToken":"stub-token","Expiration":"%s"}\n' \
      "$(date -u -d "+${STUB_CRED_MINUTES:-1000} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  "aws sts get-caller-identity"*) echo 111122223333 ;;
  # The ECR mirror holds every image a session asks for (hack/test/check-node-mirror.sh has the mirror that does not).
  "aws ecr batch-get-image"*) echo '{"layers": []}' ;;
  "aws eks describe-cluster"*) echo "ResourceNotFoundException" >&2; exit 254 ;;
  "aws ec2 describe-spot-price-history"*) printf '[["zone-a","%s"],["zone-b","0.33"]]\n' "${STUB_SPOT:-0.35}" ;;
  "aws ec2 describe-instance-types"*g4dn.12xlarge*) echo 48 ;;
  "aws ec2 describe-instance-types"*) echo 4 ;;
  "aws ec2 describe-instances"*) echo '[]' ;;
  "aws service-quotas get-service-quota"*) echo "${STUB_QUOTA:-64.0}" ;;
  "aws pricing get-products"*)
    printf '%s\n' '{"PriceList":["{\"terms\":{\"OnDemand\":{\"a\":{\"priceDimensions\":{\"b\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"4.812\"}}}}}}}"]}' ;;
  "gh api repos/"*"/destroy.yml --jq .state"*) echo disabled_manually ;;
  "gh api --paginate "*) echo 0 ;;
  *) echo "stub $tool refuses $*" >&2; exit 1 ;;
esac
EOF2
chmod +x "$work/bin/stub"
for tool in aws terraform kubectl helm gh; do ln -s stub "$work/bin/$tool"; done

cp hack/eks-gitops-session.sh "$work/repo/hack/"
mkdir -p "$work/repo/infra/aws/bootstrap" && cp infra/aws/bootstrap/variables.tf "$work/repo/infra/aws/bootstrap/"
cp -R hack/lib "$work/repo/hack/"
mkdir -p "$work/repo/hack/sched-policy"
cp -R hack/sched-policy/gpu hack/sched-policy/*.py "$work/repo/hack/sched-policy/"
cp -R config/dcgm-exporter config/kueue-controller "$work/repo/config/"
rm -rf "$work/repo/hack/sched-policy/gpu/__pycache__"
# Only the cgroup entry is replaced, because no case here is allowed to reach a paid phase.
printf '\nphase_supervisor_enter() { return 0; }\n' >>"$work/repo/hack/lib/phase-supervisor.sh"
git -C "$work/repo" init -q
git -C "$work/repo" add -A
git -C "$work/repo" -c user.name=t -c user.email=t@example.invalid commit -qm init

# session NAME WANT [VAR=VALUE...]: the session refuses with WANT, creates nothing and arms nothing.
session() {
  local name=$1 want=$2 out rc calls watchdog
  shift 2
  calls="$work/calls"
  : >"$calls"
  rm -rf "$work/ex/run"
  out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" LAB_ACCOUNT=111122223333 STATE_BUCKET=stub-state STATE_KMS=stub-key \
    GPUAAS_LAB_ENV=/nonexistent SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=sched SCHED_CONFIRM=2x1 TTL_MINUTES=441 EXDIR="$work/ex/run" "$@" \
    timeout 60 bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  watchdog="$(cat "$work/ex/run/ttl.pid" 2>/dev/null || true)"
  if [[ "$watchdog" =~ ^[0-9]+$ ]]; then kill -- "-$watchdog" 2>/dev/null || kill "$watchdog" 2>/dev/null || true; fi
  if [[ -n "$watchdog" ]]; then
    bad "$name: armed a watchdog before refusing"
  elif ((rc == 0)); then
    bad "$name: exited successfully"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name: did not say '$want': $(grep -m1 FATAL <<<"$out")"
  elif grep -Eq '^terraform .*\b(init|apply|destroy)\b|^aws eks update-nodegroup-config\b|^aws ssm put-parameter\b|^kubectl .*\b(apply|create)\b' "$calls"; then
    bad "$name: reached a call that creates something: $(grep -E 'init|apply|destroy|update-nodegroup|put-parameter|create' "$calls" | head -1)"
  else
    ok "$name"
  fi
}

session "without the session's confirmation" "SESSION_CONFIRM=yes is required" SESSION_CONFIRM=
session "without the study's confirmation" "STUDY=sched needs SCHED_CONFIRM=2x1" SCHED_CONFIRM=
session "with a yes that names no shape" "STUDY=sched needs SCHED_CONFIRM=2x1" SCHED_CONFIRM=yes
session "with the small shape confirmed for the large one" "STUDY=sched needs SCHED_CONFIRM=2x4" SCHED_SHAPE=2x4 TTL_MINUTES=492
session "with a shape nobody sells" "SCHED_SHAPE must be 2x1 or 2x4" SCHED_SHAPE=2x2 SCHED_CONFIRM=2x2
session "with a short TTL" "needs TTL_MINUTES of at least 441" TTL_MINUTES=440
session "with KEEP_UP" "refuses KEEP_UP=yes" KEEP_UP=yes
session "with SERVE" "would buy GPUs twice" SERVE=yes TTL_MINUTES=600
session "with a higher price ceiling" "is not a lower price" SCHED_MAX_PRICE=0.46
session "with a price that is no number" "is not a lower price" SCHED_MAX_PRICE=0.4x
session "with a higher cost cap" "is not a lower one" SCHED_COST_CAP=11
session "with a cap the deadlines exceed" "above the cap of" SCHED_COST_CAP=5
session "with a TTL that costs more than the cap" "above the cap of" TTL_MINUTES=700
session "with another mode's price setting" "does not read MAX_SPOT_PRICE" MAX_SPOT_PRICE=0.4
for v in SCHED_REHEARSAL=1 SCHED_IMAGE=x SCHED_HUB_IMAGE=x SCHED_MODEL=cpu SCHED_WORK_S=80 SCHED_ARMS=any-off TRAIN_CPU_IMAGE=x FAKE_CARDS=1 CALIBRATE_S=1 HUB_LOCAL=x; do
  session "with the rehearsal's ${v%%=*}" "refuses ${v%%=*}: it belongs to the kind rehearsal" "$v"
done
session "with a Spot price above the ceiling in one zone" "over the ceiling" STUB_SPOT=0.46
session "with a Spot quota that does not hold two nodes" "more are needed" STUB_QUOTA=7.0
session "with an On-Demand quota that does not hold two large nodes" "is above the quota" SCHED_SHAPE=2x4 SCHED_CONFIRM=2x4 TTL_MINUTES=492 STUB_QUOTA=95.0
session "with a credential that ends first" "the credential expires in" STUB_CRED_MINUTES=400
echo x >"$work/repo/dirty"
session "with uncommitted changes" "the working tree has uncommitted changes"
rm "$work/repo/dirty"
# The control: with every gate passed the session goes on, and the first call after them that the stub refuses is what ends it.
session "with everything in order, up to the account's clusters (2x1)" "could not"
grep -q 'could not .*kill\|kill switch watchdog' "$work/ex/run/session.log" && bad "the control met another session's watchdog on this machine and shows nothing"
if grep -q '^aws ec2 describe-spot-price-history' "$work/calls" && grep -q '^aws eks list-clusters' "$work/calls" && [[ -s "$work/ex/run/sched-price.txt" ]] &&
  [[ -f "$work/ex/run/sched-source/hack/sched-policy/gpu/run.sh" ]] && grep -q 'gpu_node_instance_type=g4dn.xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT' "$work/ex/run/session.log"; then
  ok "the gates passed: the price was read, the source pinned and two g4dn.xlarge on Spot planned"
else
  bad "the control did not pass the gates: $(grep FATAL "$work/ex/run/session.log")"
fi
session "with everything in order, up to the account's clusters (2x4)" "could not" SCHED_SHAPE=2x4 SCHED_CONFIRM=2x4 TTL_MINUTES=492 STUB_QUOTA=128.0
if grep -q '^aws eks list-clusters' "$work/calls" && grep -q 'gpu_node_instance_type=g4dn.12xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=ON_DEMAND' "$work/ex/run/session.log" &&
  ! grep -q 'describe-spot-price-history' "$work/calls"; then
  ok "the large shape is priced and planned On-Demand"
else
  bad "the large shape did not pass its gates: $(grep FATAL "$work/ex/run/session.log")"
fi

# purchase NAME [VAR=VALUE...]: sched_run with everything around it replaced, its calls in order in $work/order.
purchase() {
  rm -rf "$work/p"
  mkdir -p "$work/p/hack/lib"
  printf 'rebalance_off() { echo rebalance-off >>"$ORDER"; [[ -z "${NO_REBALANCE:-}" ]] || { echo "still on"; return 1; }; echo off; }\n' >"$work/p/hack/lib/capacity-rebalance.sh"
  printf 'ttl_arm() { echo "arm $3" >>"$ORDER"; TTL_SCHEDULE_NAME=t; [[ -z "${NO_TTL:-}" ]]; }\n' >"$work/p/hack/lib/gpu-ttl.sh"
  : >"$work/order"
  env SESSION_CONFIRM=yes ORDER="$work/order" LIB="$PWD/hack/lib/sched-session.sh" EXDIR="$work/p" "$@" bash -uc '
cd "$EXDIR"
. "$LIB"
CLUSTER=c REGION=r TRAIN_GROUP=gpu SCHED_SHAPE=2x1 SCHED_TYPE=g4dn.xlarge SCHED_CAPACITY=SPOT SCHED_GPUS=1 SCHED_COMMIT=h SCHED_MAX_PRICE=0.45
SCHED_GPU_MIN=371 SCHED_RUN_BUDGET=1000 WAIT_GPU_NODE=1 WAIT_GPU_PLUGIN=1 SESSION_CALL=1 LEASE_KEY=l GPU_TTL_FILE=$EXDIR/ttl GPU_INSTANCES_FILE=$EXDIR/instances
KILL_AT=$(($(date +%s) + ${LEFT_MIN:-400} * 60)) TTL_ROLE_ARN=x SCALED_UP="" GPU_ARMED=""
log() { :; }; ok() { echo "ok $*" >>"$EXDIR/said"; }; bad() { echo "bad $*" >>"$EXDIR/said"; }
sched_money() { echo money >>"$ORDER"; echo "price"; [[ -z "${NO_MONEY:-}" ]]; }
sched_runner() { echo "runner $1" >>"$ORDER"; mkdir -p "$EXDIR/sched"; echo "prediction 1: holds: x" >"$EXDIR/sched/verdict.txt"; [[ "${FAIL_AT:-}" != "$1" ]]; }
phase_supervisor_ready() { [[ -z "${NO_CGROUP:-}" ]]; }
phase_mono() { echo 1; }
paid_phase() { echo "phase $1" >>"$ORDER"; shift 2; "$@"; }
with_kubectl_by() { shift; "$@"; }
lease_set_gpu() { echo lease >>"$ORDER"; [[ -z "${NO_LEASE:-}" ]]; }
train_qualify_nodes() { echo "qualify $3 nodes of $5" >>"$ORDER"; [[ -z "${NO_GPUS:-}" ]] || { echo "allocatable nvidia.com/gpu None"; return 1; }; echo "n1 i-1"; echo "n2 i-2"; }
aws() { case "$1 $2" in "eks update-nodegroup-config") echo buy >>"$ORDER" ;; "ec2 describe-instances") echo spot >>"$ORDER" ;; esac; }
sched_run
echo "returned $? scaled=$SCALED_UP armed=$GPU_ARMED" >>"$ORDER"'
}
order() { paste -sd' ' "$work/order"; }
expect() {
  if [[ "$(order)" == "$2" ]]; then ok "$1"; else bad "$1: want '$2', got '$(order)'"; fi
}
before="runner prepare money rebalance-off arm 371 lease phase scale-up buy phase s0 qualify 2 nodes of 1"
purchase
expect "the purchase comes after the preparation, the price, the deadline and the lease, and every later call is bounded" "$before phase sched runner run phase spot-check spot returned 0 scaled=1 armed=1"
purchase NO_GPUS=1
expect "nodes that do not report their GPUs end the run before anything is measured" "$before returned 1 scaled=1 armed=1"
grep -q '^bad S0: .*released now' "$work/p/said" && ok "and the session says that it releases them" || bad "S0 did not say that the nodes are released"
purchase SESSION_CONFIRM=
expect "the library refuses on its own when the session's confirmation is missing" "returned 1 scaled= armed="
purchase FAIL_AT=prepare
expect "a cluster that cannot be prepared buys nothing" "runner prepare returned 1 scaled= armed="
purchase NO_MONEY=1
expect "a price or a quota that moved buys nothing" "runner prepare money returned 1 scaled= armed="
purchase NO_CGROUP=1
expect "a machine that cannot bound a phase buys nothing" "runner prepare money returned 1 scaled= armed="
purchase LEFT_MIN=380
expect "too little time before the watchdog buys nothing" "runner prepare money returned 1 scaled= armed="
purchase NO_REBALANCE=1
expect "a group that may replace its nodes buys nothing" "runner prepare money rebalance-off returned 1 scaled= armed="
purchase NO_TTL=1
expect "a deadline that was not registered buys nothing" "runner prepare money rebalance-off arm 371 returned 1 scaled= armed="
purchase NO_LEASE=1
expect "a lease that was not written buys nothing and leaves its deadline to be removed" "runner prepare money rebalance-off arm 371 lease returned 1 scaled= armed=1"
purchase FAIL_AT=run
grep -q '^bad sched stopped' "$work/p/said" && ok "a study that stopped is reported as stopped" || bad "a study that stopped was not reported"

# Whatever sched_run returns, the nodes are released: train_down follows it and is the exit trap before it.
block=$(awk '/^# --- STUDY=sched: the scheduling policy study on two GPU nodes/ { on=1 } on { print } on && /^fi$/ { exit }' hack/eks-gitops-session.sh)
if [[ "$block" == *"trap 'train_down' EXIT"*"sched_run || true"*$'\n  train_down\nfi' ]]; then ok "the nodes are released on every path"; else bad "the session's block does not release the nodes on every path"; fi

((fails == 0)) || { echo "$fails failed"; exit 1; }
echo "every check passed"
