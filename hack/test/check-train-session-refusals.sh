#!/usr/bin/env bash
#
# Runs hack/eks-gitops-session.sh with TRAIN=ddp against stub tools, to show that each of its training refusals stops
# the session before anything is created: no Terraform call, no kill switch.
#
#   bash hack/test/check-train-session-refusals.sh
#
# The refusals sit ahead of the kill switch on purpose, so the script can be run up to them for free. A case that
# passes every training refusal is stopped by the stub gh a few lines later, before the kill switch, and is told
# from a refusal by the line train_require_new_cluster prints when it finds no cluster.
set -uo pipefail
self="$(readlink -f "$0")"
cd "$(dirname "$0")/../.." || exit 1
# The session bounds each paid phase by a cgroup it makes, so these run where it can: a delegated scope, entered here
# when not started in one.
# shellcheck source=hack/lib/phase-supervisor.sh
. hack/lib/phase-supervisor.sh
phase_supervisor_enter bash "$self" "$@" || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin"
cat >"$work/bin/stub" <<'EOF'
#!/usr/bin/env bash
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >>"${STUB_CALLS:?the stub was given nowhere to record its calls}" || exit 98
case "$tool $*" in
  "aws eks list-clusters"*)
    if [[ -n "${STUB_OTHER_CLUSTER:-}" ]]; then printf '%s\n' "$STUB_OTHER_CLUSTER"; else echo None; fi ;;
  "aws eks describe-cluster"*)
    if [[ -n "${STUB_CLUSTER_EXISTS:-}" ]]; then echo ACTIVE; exit 0; fi
    echo "An error occurred (ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found" >&2
    exit 254 ;;
  "aws sts get-caller-identity"*) echo "${STUB_ACCOUNT:-111111111111}" ;;
  # The credential's expiry, minutes from now; STUB_CRED_MINUTES sets it, and the default outlives any session here.
  "aws configure export-credentials"*)
    printf '{"Version": 1, "Expiration": "%s"}\n' "$(date -u -d "+${STUB_CRED_MINUTES:-900} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  # The session lease (hack/lib/session-lease.sh): an Active reaper, and a store kept in one file beside the call log.
  "aws lambda get-function"*) echo Active ;;
  "aws ssm get-parameter --region"*"--name /gpu-platform/session-reaper/last-ok"*) date -u +%Y-%m-%dT%H:%M:%SZ ;;
  # Before get-parameter, whose pattern it also matches: the account-wide listing of leases the arm refuses on.
  "aws ssm get-parameters-by-path"*)
    if [[ -f "$STUB_CALLS.lease.name" ]]; then cat "$STUB_CALLS.lease.name"; else echo None; fi ;;
  "aws ssm get-parameter"*)
    if [[ -f "$STUB_CALLS.lease" ]]; then cat "$STUB_CALLS.lease"; exit 0; fi
    echo "An error occurred (ParameterNotFound) when calling the GetParameter operation" >&2
    exit 254 ;;
  "aws ssm put-parameter"*)
    set -- "$@"
    while [[ $# -gt 0 && "$1" != --name ]]; do shift; done
    printf '%s\n' "$2" >"$STUB_CALLS.lease.name"
    while [[ $# -gt 0 && "$1" != --value ]]; do shift; done
    printf '%s' "$2" >"$STUB_CALLS.lease"
    echo '{"Version": 1}' ;;
  "gh "*) echo "stub gh refuses, so a case that passes every refusal stops here" >&2; exit 1 ;;
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo "stub" ;;
  "terraform "*) echo "terraform reached" >&2; exit 1 ;;
  *) exit 0 ;;
esac
EOF
chmod +x "$work/bin/stub"
for t in aws terraform kubectl helm gh; do ln -s stub "$work/bin/$t"; done
sha="$(sha256sum experiments/cpu-ddp/train.py | cut -d' ' -f1)"

# The session runs from a copy holding only what it reads before Terraform, because it puts its own repository's bin/
# ahead of PATH: a checkout with bin/terraform would otherwise answer in the stub's place, and a case that reaches
# the cluster's init would run the real one.
repo="$work/repo"
mkdir -p "$repo/hack/lib" "$repo/experiments/cpu-ddp"
cp hack/eks-gitops-session.sh "$repo/hack/"
# STUDY=gpucase reads the Triton pin from triton.sh and requires its check script to test the same image.
mkdir -p "$repo/hack/eks-serve/gpu-case"
cp hack/eks-serve/gpu-case/triton-frontend-check.sh hack/eks-serve/gpu-case/triton.sh "$repo/hack/eks-serve/gpu-case/"
cp hack/lib/train-session.sh hack/lib/ddp-arms.sh hack/lib/gpu-ttl.sh hack/lib/phase-supervisor.sh hack/lib/session-teardown.sh hack/lib/session-lease.sh hack/lib/restart-session.sh "$repo/hack/lib/"
cp experiments/cpu-ddp/train.py "$repo/experiments/cpu-ddp/"
# STUDY=holdcap reads its repetition count from the study's runner library.
mkdir -p "$repo/hack/eks-serve/holdcap-study"
cp hack/eks-serve/holdcap-study/lib.sh "$repo/hack/eks-serve/holdcap-study/"
# STUDY=release reads its budget from the release gate's library.
mkdir -p "$repo/hack/eks-serve/release-study"
cp hack/eks-serve/release-study/lib.sh "$repo/hack/eks-serve/release-study/"
mkdir -p "$repo/experiments/multi-gpu-throughput"
cp hack/lib/allreduce-arms.sh "$repo/hack/lib/"
cp experiments/multi-gpu-throughput/allreduce_bench.py experiments/multi-gpu-throughput/ddp_step_bench.py "$repo/experiments/multi-gpu-throughput/"
bench_sha="$(sha256sum experiments/multi-gpu-throughput/allreduce_bench.py | cut -d' ' -f1)"
step_sha="$(sha256sum experiments/multi-gpu-throughput/ddp_step_bench.py | cut -d' ' -f1)"
image="registry.example/nccl-tests@sha256:$(printf '%064d' 1)"
[[ ! -e "$repo/bin" ]] || bad "the session's copy has a bin/"

# session NAME WANT_LINE [VAR=VALUE...]: runs the session with TRAIN=ddp and the given environment, and checks that it
# exited non-zero, printed WANT_LINE, never called Terraform and never armed the kill switch.
session() {
  local name="$1" want="$2" out rc
  shift 2
  export STUB_CALLS="$work/$name.calls"
  : >"$STUB_CALLS"
  # HOME is empty, because the session puts ~/.local/bin ahead of PATH and a real aws there would answer instead.
  mkdir -p "$work/home"
  out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=192.0.2.1/32 \
    EXDIR="$work/$name" TRAIN=ddp APPROVED_TRAIN_SHA256="$sha" TTL_MINUTES=300 "$@" \
    timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  # A watchdog is a detached process whose command names its pid file under this run's directory; one left alive would
  # fire at TTL.
  # The case's name is not matched: the watchdog's command quotes it, a space becoming '\ ', and a name with spaces was
  # missed by the restart session's copy of this check.
  local stray
  stray="$(pgrep -f -- "KILL_PIDFILE=$work/" | paste -sd' ')"
  if [[ -n "$stray" ]]; then
    # shellcheck disable=SC2086
    for p in $stray; do kill -- "-$p" 2>/dev/null || kill "$p" 2>/dev/null || true; done
    bad "$name: left a watchdog running (pid $stray), stopped by the test"
    return
  fi
  if ((rc == 0)); then
    bad "$name: the session exited 0"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name: no '$want' in: $(tail -3 <<<"$out")"
  # Judged from the session's own log, not the stub's record: the session puts its repository's bin/ ahead of PATH,
  # and a real terraform found there would leave no line in the stub's.
  elif [[ ! -s "$work/$name/session.log" ]]; then
    bad "$name: the session wrote no log, so nothing shows where it stopped"
  elif grep -q 'terraform init\|TTL kill switch armed' "$work/$name/session.log"; then
    bad "$name: the session went past its refusals: $(grep 'terraform init\|TTL kill switch armed' "$work/$name/session.log" | head -1)"
  else
    ok "$name: $(grep -o "$want.*" <<<"$out" | head -1 | cut -c1-140)"
  fi
}

session "no approved hash" "needs APPROVED_TRAIN_SHA256" APPROVED_TRAIN_SHA256=
session "a short approved hash" "needs APPROVED_TRAIN_SHA256" APPROVED_TRAIN_SHA256=abc
session "a different train.py" "not the approved" APPROVED_TRAIN_SHA256="$(printf '%064d' 0)"
session "an unknown arm" "names warm-up, which is not an arm" TRAIN_ARMS="pass warm-up"
session "no arm" "names no arm" TRAIN_ARMS=" "
session "a deadline too short for the waits" "needs TTL_MINUTES of at least" TTL_MINUTES=120
session "with SERVE" "would buy GPUs in two groups" SERVE=yes
session "with STUDY" "would buy GPUs in two groups" STUDY=holdcap
session "with KEEP_UP" "refuses KEEP_UP=yes" KEEP_UP=yes
session "an existing cluster" "cluster gpu-platform already exists (ACTIVE)" STUB_CLUSTER_EXISTS=1
# Without TRAIN, SERVE or STUDY the nightly-destroy check, where the stub gh stops the cases above, is skipped, so these
# reach the account check that stands before the kill switch (gpt-6-astra's review of 116092ef, r5 finding 8).
session "another account" "paid sessions run only in gpu-lab (007635145730)" TRAIN= STUB_ACCOUNT=123456789012
session "keys in the environment" "AWS_ACCESS_KEY_ID is set in the environment" TRAIN= STUB_ACCOUNT=007635145730 AWS_ACCESS_KEY_ID=AKIASTUB
session "an unknown training mode" "not a training mode" TRAIN=fsdp
session "a zone letter for TRAIN_AZ" "TRAIN_AZ '2a' is not a zone name" TRAIN_AZ=2a
# A pin passes the refusals too, and says so; the line is how it is told from a session that never read TRAIN_AZ.
session "a pinned zone passes every refusal" "does not exist" TRAIN_AZ=ap-northeast-2a
grep -q "TRAIN_AZ: pinned to ap-northeast-2a" "$work/a pinned zone passes every refusal/session.log" &&
  ok "the pinned session logged its zone" ||
  bad "the pinned session did not log its zone: $(grep TRAIN_AZ "$work/a pinned zone passes every refusal/session.log")"
# Every refusal passed: the next stop is the destroy-window check or the stub gh, both before the kill switch.
session "every training refusal passed" "does not exist"
grep -q -- "eks describe-cluster --region ap-northeast-2 --name gpu-platform" "$work/every training refusal passed.calls" &&
  ok "the cluster asked about is the one the session would build" ||
  bad "the cluster asked about was: $(grep describe-cluster "$work/every training refusal passed.calls")"

# --- TRAIN=allreduce, experiment C -------------------------------------------------------------------------------
ar=(TRAIN=allreduce APPROVED_BENCH_SHA256="$bench_sha" APPROVED_STEP_SHA256="$step_sha" NCCLTESTS_IMAGE="$image" TTL_MINUTES=320)
session "C: no bench hash" "needs APPROVED_BENCH_SHA256" "${ar[@]}" APPROVED_BENCH_SHA256=
session "C: a different step bench" "ddp_step_bench.py is $step_sha, not the approved" "${ar[@]}" APPROVED_STEP_SHA256="$(printf '%064d' 0)"
session "C: no nccl-tests image" "needs NCCLTESTS_IMAGE" "${ar[@]}" NCCLTESTS_IMAGE=
session "C: an image by tag" "needs NCCLTESTS_IMAGE" "${ar[@]}" NCCLTESTS_IMAGE=registry.example/nccl-tests:2.13.11
session "C: a deadline too short for thirty jobs" "TRAIN=allreduce needs TTL_MINUTES of at least 310" "${ar[@]}" TTL_MINUTES=300
session "C: with SERVE" "TRAIN=allreduce with SERVE or STUDY" "${ar[@]}" SERVE=yes
session "C: with KEEP_UP" "refuses KEEP_UP=yes" "${ar[@]}" KEEP_UP=yes
session "C: every refusal passed" "does not exist" "${ar[@]}"
grep -q 'TRAIN=allreduce: 1 x g5.12xlarge of 4 GPUs, price ceiling \$6.98, GPU budget 13800s' "$work/C: every refusal passed/session.log" &&
  ok "C: one g5.12xlarge of four GPUs, ceiling \$6.98, 13,800 s of GPU budget" ||
  bad "C: the mode's settings: $(grep 'TRAIN=allreduce:' "$work/C: every refusal passed/session.log")"
session "C: an operator's ceiling" "does not exist" "${ar[@]}" TRAIN_MAX_PRICE=7.20
grep -q 'price ceiling \$7.20' "$work/C: an operator's ceiling/session.log" && ok "C: an operator's ceiling is kept" ||
  bad "C: the operator's ceiling was replaced: $(grep 'TRAIN=allreduce:' "$work/C: an operator's ceiling/session.log")"
# --- STUDY=prefixroute, which buys the same group with the same gates -------------------------------------------
# TRAIN is emptied in each case, so these are the routing study's refusals and not the training mode's.
session "prefixroute: a deadline too short for twelve cells" "STUDY=prefixroute needs TTL_MINUTES of at least" \
  TRAIN= STUDY=prefixroute TTL_MINUTES=300
session "prefixroute: one minute short of the first start and twelve cells" "STUDY=prefixroute needs TTL_MINUTES of at least 440" \
  TRAIN= STUDY=prefixroute TTL_MINUTES=439
session "prefixroute: with SERVE" "STUDY=prefixroute with SERVE or TRAIN would buy GPUs in two groups" \
  TRAIN= STUDY=prefixroute SERVE=yes TTL_MINUTES=440
session "prefixroute: with KEEP_UP" "refuses KEEP_UP=yes" TRAIN= STUDY=prefixroute KEEP_UP=yes TTL_MINUTES=440
session "prefixroute: an existing cluster" "cluster gpu-platform already exists (ACTIVE)" \
  TRAIN= STUDY=prefixroute STUB_CLUSTER_EXISTS=1 TTL_MINUTES=440
session "prefixroute: every refusal passed" "does not exist" TRAIN= STUDY=prefixroute TTL_MINUTES=440
# --- STUDY=gpucase, the same two nodes and gates, a shorter budget -------------------------------------------------
# 370 minutes is the node waits, the first start, four cells, the Triton and Open WebUI phases, the scale-down and an hour.
session "gpucase: one minute short of its budget" "STUDY=gpucase needs TTL_MINUTES of at least 370" \
  TRAIN= STUDY=gpucase TTL_MINUTES=369
# Only the selected phases count: Triton alone with three sweeps a round is 15,600 s of GPU budget, not the full case's.
session "gpucase: Triton alone with three sweeps, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 320" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TRITON_SWEEPS=3 TTL_MINUTES=319
for n in 0 6 -4 x "1 + 100"; do
  session "gpucase: TRITON_SWEEPS=$n" "STUDY=gpucase: TRITON_SWEEPS must be 1 to 5, not '$n'" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TRITON_SWEEPS="$n" TTL_MINUTES=400
done
session "gpucase: a phase the case does not have" "GPUCASE_PHASES names 'tritno', which is not routing, routing2x2, owui or triton" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="triton tritno" TTL_MINUTES=400
# The routing 2x2 alone is the node waits, the first start and eight cells: 16,800 s of GPU budget, so 340 minutes.
session "gpucase: the routing 2x2 alone, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 340" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=routing2x2 TTL_MINUTES=339
# With both routing studies named, run.sh would skip the 2x2 after the cards and the first study were paid for.
session "gpucase: both routing studies" "GPUCASE_PHASES names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing owui routing2x2" TTL_MINUTES=800
session "gpucase: both routing studies side by side" "GPUCASE_PHASES names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing routing2x2" TTL_MINUTES=800
session "gpucase: both routing studies, the 2x2 first" "GPUCASE_PHASES names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing2x2 routing" TTL_MINUTES=800
session "gpucase: with SERVE" "STUDY=gpucase with SERVE or TRAIN would buy GPUs in two groups" \
  TRAIN= STUDY=gpucase SERVE=yes TTL_MINUTES=375
# A record of the Triton runtime check that passed for the pinned image, and two that must not count.
pin="$(grep -o "tritonserver@sha256:[0-9a-f]*" hack/eks-serve/gpu-case/triton.sh | head -1)"
printf 'image: nvcr.io/nvidia/%s\nresult: PASS\n' "$pin" >"$work/triton-pass.txt"
printf 'image: nvcr.io/nvidia/%s\nresult: FAIL\n' "$pin" >"$work/triton-fail.txt"
printf 'image: nvcr.io/nvidia/tritonserver@sha256:%064d\nresult: PASS\n' 0 >"$work/triton-other.txt"
session "gpucase: a credential that dies before the watchdog's destroy" "STUDY=gpucase: the credential expires in" \
  TRAIN= STUDY=gpucase TTL_MINUTES=375 STUB_CRED_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: no Triton runtime check" "STUDY=gpucase needs a passing Triton runtime check" \
  TRAIN= STUDY=gpucase TTL_MINUTES=375 TRITON_CHECK_FILE="$work/no-such-file"
session "gpucase: a failed Triton runtime check" "STUDY=gpucase needs a passing Triton runtime check" \
  TRAIN= STUDY=gpucase TTL_MINUTES=375 TRITON_CHECK_FILE="$work/triton-fail.txt"
session "gpucase: a Triton check of another image" "STUDY=gpucase needs a passing Triton runtime check" \
  TRAIN= STUDY=gpucase TTL_MINUTES=375 TRITON_CHECK_FILE="$work/triton-other.txt"
session "gpucase: with KEEP_UP" "refuses KEEP_UP=yes" TRAIN= STUDY=gpucase KEEP_UP=yes TTL_MINUTES=375 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: an existing cluster" "cluster gpu-platform already exists (ACTIVE)" \
  TRAIN= STUDY=gpucase STUB_CLUSTER_EXISTS=1 TTL_MINUTES=375 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: every refusal passed" "does not exist" TRAIN= STUDY=gpucase TTL_MINUTES=375 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The instance type is chosen from two one-A10G types; a four-card type would pass the price gate and fail qualification
# only after the nodes were billing.
session "gpucase: a type with more than one card" "GPUCASE_INSTANCE_TYPE=g5.12xlarge is not g5.xlarge or g5.2xlarge" \
  TRAIN= STUDY=gpucase TTL_MINUTES=375 GPUCASE_INSTANCE_TYPE=g5.12xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: the default type" "2 x g5.xlarge on Spot" TRAIN= STUDY=gpucase TTL_MINUTES=375 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: g5.2xlarge is taken" "2 x g5.2xlarge on Spot" \
  TRAIN= STUDY=gpucase TTL_MINUTES=375 GPUCASE_INSTANCE_TYPE=g5.2xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
# The hold-cap card's type reaches terraform's gpu_single group, or the price gate would check one type and the group buy
# another.
# Mutation that turns it red: drop -var=gpu_single_node_instance_type from the holdcap terraform variables.
session "holdcap: a type with more than one card" "SERVE_INSTANCE_TYPE=g5.12xlarge is not g5.xlarge or g5.2xlarge" \
  TRAIN= STUDY=holdcap TTL_MINUTES=290 SERVE_INSTANCE_TYPE=g5.12xlarge
session "holdcap: the default type" "-var=cpu_node_count=2 -var=gpu_single_node_instance_type=g5.xlarge" \
  TRAIN= STUDY=holdcap TTL_MINUTES=290
session "holdcap: g5.2xlarge is taken" "-var=cpu_node_count=2 -var=gpu_single_node_instance_type=g5.2xlarge" \
  TRAIN= STUDY=holdcap TTL_MINUTES=290 SERVE_INSTANCE_TYPE=g5.2xlarge
# --- STUDY=release, the release gate on the one gpu_single card ---------------------------------------------------
# Its deadline is the node, the plugin, the gate's prepare and release_budget, and the scale-down, plus the hour every
# SERVE session keeps: 252 minutes with the registered waits.
# Mutation that turns it red: leave release's SERVE_BUDGET at SERVE's default, which needs only 180.
session "release: one minute short of its budget" "SERVE=yes needs TTL_MINUTES of at least 252" \
  TRAIN= STUDY=release TTL_MINUTES=251
session "release: a type with more than one card" "SERVE_INSTANCE_TYPE=g5.12xlarge is not g5.xlarge or g5.2xlarge" \
  TRAIN= STUDY=release TTL_MINUTES=252 SERVE_INSTANCE_TYPE=g5.12xlarge
# The card is held for hours, and the watchdog's destroy runs with this credential, so one that expires first refuses.
# Mutation that turns it red: check the credential for holdcap only.
session "release: a credential that expires before the session" "STUDY=release: the credential expires in" \
  TRAIN= STUDY=release TTL_MINUTES=252 STUB_CRED_MINUTES=200
# The priced type reaches terraform's gpu_single group, and the one CPU node is kept.
# Mutation that turns it red: drop the release branch of the terraform variables.
session "release: the default type" "terraform variables for every apply and destroy: -var=gpu_single_node_instance_type=g5.xlarge" \
  TRAIN= STUDY=release TTL_MINUTES=252
session "release: g5.2xlarge is taken" "terraform variables for every apply and destroy: -var=gpu_single_node_instance_type=g5.2xlarge" \
  TRAIN= STUDY=release TTL_MINUTES=252 SERVE_INSTANCE_TYPE=g5.2xlarge
session "release: with TRAIN" "TRAIN=ddp with SERVE or STUDY would buy GPUs in two groups" STUDY=release TTL_MINUTES=252
# The price gate reads SERVE_INSTANCE_TYPE, so a group named by hand would be bought unpriced (codex review of 1c69cc60).
# Mutation that turns it red: drop the NODEGROUP check from the release study.
session "release: a node group named by hand" "NODEGROUP=gpu would scale a group the price gate did not price" \
  TRAIN= STUDY=release TTL_MINUTES=252 NODEGROUP=gpu
# A rehearsal's settings must never reach a paid run, where they would be caught only after the card was used.
# Mutation that turns it red: drop the rehearsal-settings check from the release study.
session "release: a rehearsal's wait" "STUDY=release refuses REHEARSAL, WAIT_S and CORRUPT_LKG" \
  TRAIN= STUDY=release TTL_MINUTES=252 WAIT_S=120
session "release: a rehearsal flag" "STUDY=release refuses REHEARSAL, WAIT_S and CORRUPT_LKG" \
  TRAIN= STUDY=release TTL_MINUTES=252 REHEARSAL=1
# --- STUDY=release RELEASE_CARDS=2, the two-card surge --------------------------------------------------------------
# Two cards come from the `gpu` group, sized for two, of the priced type and on Spot, or terraform plans another group.
# Mutation that turns it red: leave the two-card terraform variables at the one card's.
session "release: two cards" "terraform variables for every apply and destroy: -var=gpu_node_instance_type=g5.xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT" \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CARDS=2
session "release: two cards of g5.2xlarge" "-var=gpu_node_instance_type=g5.2xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT" \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CARDS=2 SERVE_INSTANCE_TYPE=g5.2xlarge
session "release: two cards one minute short" "SERVE=yes needs TTL_MINUTES of at least 252" \
  TRAIN= STUDY=release TTL_MINUTES=251 RELEASE_CARDS=2
session "release: three cards" "STUDY=release: RELEASE_CARDS must be 1 or 2, not '3'" \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CARDS=3
# Mutation that turns it red: drop the check that RELEASE_CARDS belongs to the release study.
session "release cards without the release study" "RELEASE_CARDS is read only with STUDY=release, not STUDY=holdcap" \
  TRAIN= STUDY=holdcap TTL_MINUTES=290 RELEASE_CARDS=2
session "release: an unknown study" "STUDY=releases is not a study this session runs (holdcap, prefixroute, gpucase, release, e2e)" \
  TRAIN= STUDY=releases TTL_MINUTES=252

# Any cluster in the Region refuses the session before its lease or watchdog: they all share one terraform state.
# Mutation that turns it red: check only a cluster of this session's name.
session "another cluster in the Region" "an EKS cluster already exists in ap-northeast-2 (gpu-other)" \
  STUB_ACCOUNT=007635145730 STUB_OTHER_CLUSTER=gpu-other TRAIN= TTL_MINUTES=300

# --- the kill switch, armed under an absolute EXDIR --------------------------------------------------------------
# Without TRAIN nothing stops the session before its kill switch, so it arms one and then dies at the stub's terraform
# init. The watchdog must have reported its pid where the session reads it; the test then stops it.
name="an armed kill switch"
export STUB_CALLS="$work/$name.calls"
: >"$STUB_CALLS"
out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub STUB_ACCOUNT=007635145730 \
  EGRESS_CIDR=192.0.2.1/32 EXDIR="$work/$name" TTL_MINUTES=300 timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1)"
pid="$(cat "$work/$name/ttl.pid" 2>/dev/null)"
# Found by the pid it wrote, never by its paths: the program quotes them with %q, so a path with a space is not on its
# command line as written, and a search by path found nothing and left the watchdog running past the test.
stray=""
[[ "$pid" =~ ^[0-9]+$ ]] && ps -o pid= -p "$pid" | grep -q . && stray="$pid"
if [[ -n "$pid" && "$stray" == "$pid" && "$out" == *"TTL kill switch armed: PID $pid"* ]]; then
  ok "$name: the watchdog reported pid $pid under an absolute EXDIR, and the session read it"
  grep -q '^terraform -chdir=infra/aws/cluster init' "$STUB_CALLS" && ok "$name: the cluster's init reached the stub, not a real terraform" ||
    bad "$name: the stub saw no init of the cluster root: $(grep '^terraform' "$STUB_CALLS" | head -3)"
  # The lease is written before the first terraform call, holds this cluster, and is named for the session, not the cluster.
  lease_at=$(grep -n '^aws ssm put-parameter' "$STUB_CALLS" | head -1 | cut -d: -f1)
  init_at=$(grep -n '^terraform -chdir=infra/aws/cluster init' "$STUB_CALLS" | head -1 | cut -d: -f1)
  lease_nm="$(cat "$STUB_CALLS.lease.name" 2>&1)"
  if [[ -n "$lease_at" && -n "$init_at" ]] && ((lease_at < init_at)) && grep -q '"cluster": "gpu-platform"' "$STUB_CALLS.lease" &&
    [[ "$lease_nm" == /gpu-platform/session-lease/* && "$lease_nm" != /gpu-platform/session-lease/gpu-platform ]]; then
    ok "$name: the session lease $lease_nm was written before the cluster's init"
  else
    bad "$name: lease $lease_nm written at call '${lease_at}', init at '${init_at}', lease: $(cat "$STUB_CALLS.lease" 2>&1)"
  fi
else
  bad "$name: pid file '${pid:-absent}', processes '${stray:-none}', session said: $(grep -o 'TTL[^,]*\|never reported its pid[^;]*' <<<"$out" | head -1)"
fi
# The watchdog leads its own session (setsid), so its process group is its pid and holds its sleep too.
[[ -n "$stray" ]] && kill -- "-$stray"
sleep 1
# A zombie is not a survivor: it has exited and only waits to be reaped (codex review of a7d10208).
if [[ -n "$stray" ]] && ps -o stat= -g "$stray" | grep -qv '^Z'; then
  bad "$name: a watchdog survived the test: $(ps -o pid=,args= -g "$stray" | head -2)"
else
  ok "$name: the test stopped its watchdog"
fi

# The TTL role read from the bootstrap root's state: its failure is one line in the session log and its error goes to
# terraform.log, where all three paid restart runs printed terraform's whole error block into the session log, and a
# second copy of the read sent it to /dev/null; an ARN that was read is returned as it is.
for row in "fails|1|" "reads|0|arn:aws:iam::007635145730:role/gpu-platform-ttl-scaledown"; do
  IFS='|' read -r what rc arn <<<"$row"
  d="$work/ttl-role-$what"
  mkdir -p "$d/bin"
  if [[ $rc == 1 ]]; then
    printf '#!/bin/sh\necho "Error: Backend initialization required, please run \\"terraform init\\"" >&2\nexit 1\n' >"$d/bin/terraform"
  else
    printf '#!/bin/sh\nprintf %%s %s\n' "$arn" >"$d/bin/terraform"
  fi
  chmod +x "$d/bin/terraform"
  got="$(PATH="$d/bin:/usr/bin:/bin" bash -c 'EXDIR="$1"; log() { printf "%s\n" "$*" | tee -a "$EXDIR/session.log"; }
eval "$(awk "/^ttl_role_from_state\\(\\)/,/^}/" "$2")"
ttl_role_from_state' _ "$d" "$repo/hack/eks-gitops-session.sh" 2>"$d/stderr")"
  if [[ "$got" == "$arn" ]] && if [[ $rc == 1 ]]; then
    [[ "$(grep -c . "$d/session.log")" == 1 ]] && grep -q 'reads the TTL role from IAM' "$d/session.log" &&
      ! grep -q 'Backend initialization' "$d/session.log" && grep -q 'Backend initialization' "$d/terraform.log"
  else
    [[ ! -e "$d/session.log" ]]
  fi; then
    ok "the TTL role's read from state that $what returns '${arn:-nothing}'$([[ $rc == 1 ]] && echo ', and its error is in terraform.log, not the session log')"
  else
    bad "the TTL role's read from state that $what: got '$got', session.log: $(head -c 200 "$d/session.log" 2>&1)"
  fi
done

# The release gate's run launches the runner prepare pinned in the evidence directory, never the checkout's, which could
# have been changed while the card was held (codex review of 46ac462b); prepare, before any card, runs the checkout's.
# Mutation that turns it red: launch hack/eks-serve/release-study/run.sh for run as well.
d="$work/release-step"
for where in "$d/hack/eks-serve/release-study" "$d/ex/release-study/tooling/hack/eks-serve/release-study"; do
  mkdir -p "$where"
done
# shellcheck disable=SC2016 # $1 is the stand-in runner's own argument, so it must not expand here.
printf '#!/bin/sh\necho "checkout $1" >>"%s/ran"\n' "$d" >"$d/hack/eks-serve/release-study/run.sh"
# shellcheck disable=SC2016 # as above.
printf '#!/bin/sh\necho "pinned $1" >>"%s/ran"\n' "$d" >"$d/ex/release-study/tooling/hack/eks-serve/release-study/run.sh"
release_step_ran() {
  (cd "$d" && PATH="/usr/bin:/bin" bash -c 'EXDIR="$1"; CLUSTER=stub KILL_AT=1 GPU_DEADLINE=2 RELEASE_CARDS=1
log() { :; }; ok() { :; }; bad() { printf "%s\n" "$*" >>"$EXDIR/bad"; }
eval "$(awk "/^release_step\\(\\)/,/^}/" "$2")"
release_step prepare; release_step run' _ "$d/ex" "$repo/hack/eks-gitops-session.sh" >/dev/null 2>&1)
  tr '\n' ',' <"$d/ran" 2>/dev/null
}
got="$(release_step_ran)"
if [[ "$got" == "checkout prepare,pinned run," ]]; then
  ok "release_step runs prepare from the checkout and run from the pinned copy"
else
  bad "release_step ran '$got', want prepare from the checkout and run from the pinned copy"
fi
rm -rf "$d/ex/release-study/tooling" "$d/ran"
got="$(release_step_ran)"
if [[ "$got" == "checkout prepare," ]] && grep -q "prepare pinned no runner" "$d/ex/bad"; then
  ok "release_step refuses a run with no pinned runner instead of running the checkout's"
else
  bad "release_step with no pinned runner ran '$got', bad: $(cat "$d/ex/bad" 2>&1)"
fi

# A reused EXDIR holds the last session's ttl.pid, and the session read that pid before its new watchdog wrote its own,
# so it would have disarmed the dead one and left the live one to destroy the cluster at its TTL (gpt-6-astra's defect
# review of #505).
name="a reused EXDIR"
export STUB_CALLS="$work/$name.calls"
: >"$STUB_CALLS"
# Read-only, so the new watchdog cannot overwrite it first and hide the read: the race decided whether the test saw
# the defect, and a mutation removing the fix passed it.
mkdir -p "$work/$name" && echo 999999999 >"$work/$name/ttl.pid" && chmod 444 "$work/$name/ttl.pid"
out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub STUB_ACCOUNT=007635145730 \
  EGRESS_CIDR=192.0.2.1/32 EXDIR="$work/$name" TTL_MINUTES=300 timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1)"
pid="$(cat "$work/$name/ttl.pid" 2>/dev/null)"
stray=""
[[ "$pid" =~ ^[0-9]+$ && "$pid" != 999999999 ]] && ps -o pid= -p "$pid" | grep -q . && stray="$pid"
if [[ -n "$stray" && "$out" == *"TTL kill switch armed: PID $pid,"* && "$out" != *"PID 999999999"* ]]; then
  ok "$name: the session read its own watchdog's pid $pid, not the stale one left in the directory"
else
  bad "$name: pid file '${pid:-absent}', session said: $(grep -o 'TTL kill switch armed: PID [0-9]*\|never reported its pid' <<<"$out" | head -1)"
fi
# Found by its pid file's directory too: when the defect is back the pid file is the stale one, the watchdog's own pid is
# nowhere, and a mutation run left it alive; the pattern skips the space the program quotes in the name.
for p in $(printf "%s\n" $stray $(pgrep -f -- "KILL_PIDFILE=$work/a[^/]*reused") | sort -u); do kill -- "-$p"; done
sleep 1
left="$(pgrep -f -- "KILL_PIDFILE=$work/a[^/]*reused" | paste -sd' ')"
if [[ -n "$left" ]] || { [[ -n "$stray" ]] && ps -o stat= -g "$stray" | grep -qv '^Z'; }; then
  bad "$name: a watchdog survived the test: ${left:-$(ps -o pid=,args= -g "$stray" | head -2)}"
else
  ok "$name: the test stopped its watchdog"
fi

# Every call the session makes to the node gates passes the GPUs per node they require.
# The refusals above stop before any node is bought, so none of them reaches these calls: STUDY=prefixroute kept a
# four-argument train_qualify_nodes after #406 made the fifth required, and only a review found it (codex, c9ddbb42).
calls="$(python3 - hack/eks-gitops-session.sh <<'PY'
import re, shlex, sys
for n, line in enumerate(open(sys.argv[1]), 1):
    m = re.search(r'\$\((train_qualify_nodes|train_qualification_held) (.*?)\)"? *\|\|', line)
    if m:
        args = shlex.split(re.sub(r'\$\(\((.*?)\)\)', 'ARITH', m.group(2)))
        print(n, m.group(1), len(args))
PY
)"
short="$(awk '$3 < 5' <<<"$calls")"
[[ -n "$calls" && -z "$short" ]] && ok "every node-gate call passes its required count ($(wc -l <<<"$calls") calls)" ||
  bad "node-gate calls missing the required count: ${short:-no calls found}"

if [[ $fails -ne 0 ]]; then
  echo "check-train-session-refusals: $fails failure(s)"
  exit 1
fi
echo "check-train-session-refusals: all checks passed"
