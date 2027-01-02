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
  # The credential and its expiry, minutes from now; STUB_CRED_MINUTES sets it, and the default outlives any session here.
  # STUB_CRED_LATER_MINUTES, when set, is the expiry of every export after the first, as when the CLI re-issues the
  # credential between two reads; the key ID then changes too, so what is exported can be told from what was checked.
  "aws configure export-credentials"*)
    minutes="${STUB_CRED_MINUTES:-900}" key=ASIASTUBCHECKED
    if [[ -n "${STUB_CRED_LATER_MINUTES:-}" && -e "$STUB_CALLS.cred" ]]; then minutes="$STUB_CRED_LATER_MINUTES" key=ASIASTUBREISSUED; fi
    : >"$STUB_CALLS.cred"
    # STUB_CRED_SECONDS, when set, is the expiry in seconds from now, for a credential that passes a check by less than a minute.
    life="+$minutes minutes"; [[ -z "${STUB_CRED_SECONDS:-}" ]] || life="+$STUB_CRED_SECONDS seconds"
    printf '{"Version": 1, "AccessKeyId": "%s", "SecretAccessKey": "stub-secret", "SessionToken": "stub-token", "Expiration": "%s"}\n' \
      "$key" "$(date -u -d "$life" +%Y-%m-%dT%H:%M:%SZ)" ;;
  # The session lease (hack/lib/session-lease.sh): an Active reaper, and a store kept in one file beside the call log.
  # STUB_LEASE_SLEEP stands for the calls between the pin and the kill switch taking that many seconds.
  "aws lambda get-function"*) sleep "${STUB_LEASE_SLEEP:-0}"; echo Active ;;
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
  # The On-Demand gates of STUDY=release RELEASE_CAPACITY=ON_DEMAND: one product at STUB_OD_PRICE an hour, a g5.xlarge of
  # four vCPU, a quota of 128 and nothing running.
  "aws pricing get-products"*)
    STUB_OD_PRICE="${STUB_OD_PRICE:-1.2370000000}" python3 -c '
import json, os
p = {"terms": {"OnDemand": {"x": {"priceDimensions": {"y": {"unit": "Hrs", "pricePerUnit": {"USD": os.environ["STUB_OD_PRICE"]}}}}}}}
print(json.dumps({"PriceList": [json.dumps(p)]}))' ;;
  "aws ec2 describe-instance-types"*) echo 4 ;;
  "aws service-quotas get-service-quota"*) echo 128.0 ;;
  "aws ec2 describe-instances"*) echo "[]" ;;
  # STUB_GH_OK answers the nightly destroy check as passed (the workflow disabled, no run pending), so a case can reach
  # the account check, the kill switch and the cluster's init.
  "gh api repos/"*"/destroy.yml --jq .state"*) [[ -n "${STUB_GH_OK:-}" ]] && { echo disabled_manually; exit 0; }
    echo "stub gh refuses, so a case that passes every refusal stops here" >&2; exit 1 ;;
  "gh api --paginate "*) [[ -n "${STUB_GH_OK:-}" ]] && { echo 0; exit 0; }
    echo "stub gh refuses, so a case that passes every refusal stops here" >&2; exit 1 ;;
  "gh "*) echo "stub gh refuses, so a case that passes every refusal stops here" >&2; exit 1 ;;
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo "stub" ;;
  # The harness build of STUDY=prefixroute and gpucase: it writes the file it is told to, or fails under STUB_GO_FAIL.
  "go build"*)
    [[ -z "${STUB_GO_FAIL:-}" ]] || { echo "stub go: the build failed" >&2; exit 1; }
    while [[ $# -gt 0 && "$1" != -o ]]; do shift; done
    printf '#!/bin/sh\n' >"$2" && chmod +x "$2" ;;
  # The environment terraform was run in, one file per call, so a check can see the credential and profile it was handed.
  "terraform "*)
    [[ -n "${STUB_TF_ENV:-}" ]] && env >"$STUB_TF_ENV.$(wc -l <"$STUB_CALLS")"
    echo "terraform reached" >&2; exit 1 ;;
  *) exit 0 ;;
esac
EOF
chmod +x "$work/bin/stub"
# kustomize, docker, jq and make are what TENANT_BOUNDARY=yes needs before anything is built.
for t in aws terraform kubectl helm gh kustomize docker jq make go; do ln -s stub "$work/bin/$t"; done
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
# STUDY=prefixroute and gpucase build the studies' harness through the runners' own helper before anything is bought.
cp hack/eks-serve/harness-bin.sh "$repo/hack/eks-serve/"
# STUDY=gpucase with the pool phase runs the pool runner's two cluster-free checks before anything is bought.
mkdir -p "$repo/hack/eks-serve/pool-study" "$repo/hack/eks-serve/prefix-route-study" "$repo/hack/eks-serve/holdcap-study"
cp hack/eks-serve/pool-study/run.sh "$repo/hack/eks-serve/pool-study/"
cp hack/eks-serve/prefix-route-study/collector.env "$repo/hack/eks-serve/prefix-route-study/"
cp -r hack/eks-serve/holdcap-study/diagnostic "$repo/hack/eks-serve/holdcap-study/"
cp hack/lib/deploy-pin.sh hack/lib/train-session.sh hack/lib/ddp-arms.sh hack/lib/gpu-ttl.sh hack/lib/phase-supervisor.sh hack/lib/lab-env.sh hack/lib/session-teardown.sh hack/lib/session-lease.sh hack/lib/claim-volumes.sh hack/lib/restart-session.sh hack/lib/boundary-gates.sh hack/lib/node-mirror.sh "$repo/hack/lib/"
# The lab's coordinates come from outside the repository, so the session's HOME holds a lab file of documented fakes.
mkdir -p "$work/home/.config/gpuaas" &&
  printf '%s\n' LAB_ACCOUNT=111122223333 STATE_BUCKET=gpu-platform-tfstate-111122223333 \
    STATE_KMS=arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000000 >"$work/home/.config/gpuaas/lab.env" &&
  chmod 600 "$work/home/.config/gpuaas/lab.env" || exit 1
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
# STUDY=prefixroute and gpucase read origin's deploy branch before they buy anything, so the copy is a repository whose
# origin holds main and a deploy branch with one recorded build of it, its two pins and the CRD the gate reads included.
mkdir -p "$repo/config/crd/bases"
cp config/crd/bases/platform.lkhun9311.github.io_inferencedeployments.yaml "$repo/config/crd/bases/"
gt() { git -c user.name=t -c user.email=t@example.test -c init.defaultBranch=main "$@"; }
gt -C "$repo" init -q && gt -C "$repo" add -A && gt -C "$repo" commit -qm copy &&
  gt clone -q --bare "$repo" "$work/origin.git" && gt -C "$repo" remote add origin "$work/origin.git" &&
  gt -C "$repo" checkout -q -b deploy &&
  mkdir -p "$repo/config/manager" "$repo/config/gateway" &&
  for c in manager:operator gateway:gateway; do
    printf 'images:\n- digest: sha256:%064d\n  name: x\n  newName: registry.example/gpu-platform-%s\n' 1 "${c#*:}" \
      >"$repo/config/${c%%:*}/kustomization.yaml"
  done &&
  gt -C "$repo" add -A && gt -C "$repo" commit -qm "chore: pin operator and gateway images built from $(git -C "$repo" rev-parse main)" &&
  gt -C "$repo" push -q origin deploy && gt -C "$repo" checkout -q main || exit 1

# session NAME WANT_LINE [VAR=VALUE...]: runs the session with TRAIN=ddp and the given environment, and checks that it
# exited non-zero, printed WANT_LINE, never called Terraform and never armed the kill switch.
session() {
  local name="$1" want="$2" out rc
  shift 2
  export STUB_CALLS="$work/$name.calls"
  : >"$STUB_CALLS"
  # HOME is empty, because the session puts ~/.local/bin ahead of PATH and a real aws there would answer instead.
  mkdir -p "$work/home"
  out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=192.0.2.1/32 IMAGE_MIRROR_WAIVED="the stub account holds no image" \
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
# Bash arithmetic evaluates an expression where awk reads its leading number, so the TTL is whole minutes or nothing.
# Mutation that turns it red: drop the session's check of TTL_MINUTES.
# Bash reads 08 as an octal number it cannot parse, which would end the session after its cluster is built.
# Mutation that turns it red: accept a leading zero.
session "a sync wait with a leading zero" "DEPLOY_SYNC_WAIT and DEPLOY_SYNC_POLL are whole seconds, not '08' and '15'" DEPLOY_SYNC_WAIT=08
session "a TTL written as an expression" "TTL_MINUTES must be a whole number of minutes, not '400-100'" TTL_MINUTES=400-100
session "with SERVE" "would buy GPUs in two groups" SERVE=yes
session "with STUDY" "would buy GPUs in two groups" STUDY=holdcap
session "with KEEP_UP" "refuses KEEP_UP=yes" KEEP_UP=yes
session "an existing cluster" "cluster gpu-platform already exists (ACTIVE)" STUB_CLUSTER_EXISTS=1
# Without TRAIN, SERVE or STUDY the nightly-destroy check, where the stub gh stops the cases above, is skipped, so these
# reach the account check that stands before the kill switch (gpt-6-astra's review of 116092ef, r5 finding 8).
session "another account" "paid sessions run only in gpu-lab (111122223333)" TRAIN= STUB_ACCOUNT=123456789012
session "keys in the environment" "AWS_ACCESS_KEY_ID is set in the environment" TRAIN= STUB_ACCOUNT=111122223333 AWS_ACCESS_KEY_ID=AKIASTUB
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
# The prefix study registered an On-Demand ceiling of $1.40 an hour, so a higher setting is refused before any purchase.
# Mutation that turns it red: drop the ceiling's check.
session "prefixroute: a price ceiling above the registration" "STUDY=prefixroute registered an On-Demand ceiling of at most 1.40" \
  TRAIN= STUDY=prefixroute TTL_MINUTES=440 PREFIX_MAX_PRICE=1.60
session "prefixroute: a lower price ceiling" "does not exist" TRAIN= STUDY=prefixroute TTL_MINUTES=440 PREFIX_MAX_PRICE=1.30
# --- STUDY=gpucase, the same two nodes and gates, a shorter budget -------------------------------------------------
# Every phase also keeps run.sh's 60 s guard of the cards and its own 600 s reserve for a stop, 660 s each.
# 673 minutes is the node waits, the first start, four cells, the routing collector's 150 s deletion, four Triton rounds
# of one sweep, Open WebUI, three phases' 660 s, the scale-down and an hour.
session "gpucase: one minute short of its budget" "STUDY=gpucase needs TTL_MINUTES of at least 673" \
  TRAIN= STUDY=gpucase TTL_MINUTES=672
# Only the selected phases count: Triton alone, four rounds of one sweep, is 26,260 s of GPU budget, so 498 minutes.
session "gpucase: Triton alone, the registered four rounds, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 498" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TTL_MINUTES=497
# Two rounds of three sweeps is 31,260 s, so the rounds and the sweeps both reach the budget.
session "gpucase: Triton alone, two rounds of three sweeps, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 581" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TRITON_ROUNDS=2 TRITON_SWEEPS=3 TTL_MINUTES=580
for n in 0 6 -4 x "1 + 100"; do
  session "gpucase: TRITON_SWEEPS=$n" "STUDY=gpucase: TRITON_SWEEPS must be 1 to 5, not '$n'" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TRITON_SWEEPS="$n" TTL_MINUTES=700
done
# An odd count leaves one node assignment with an extra round, so the node effect would not cancel.
for n in 1 3 8 x; do
  session "gpucase: TRITON_ROUNDS=$n" "STUDY=gpucase: TRITON_ROUNDS must be 2, 4 or 6, not '$n'" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TRITON_ROUNDS="$n" TTL_MINUTES=700
done
session "gpucase: a phase the case does not have" "GPUCASE_PHASES names 'tritno', which is not routing, routing2x2, owui, triton or pool" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="triton tritno" TTL_MINUTES=400
# The routing 2x2 alone is the node waits, the first start, eight cells, its collector's 150 s deletion and its 660 s:
# 17,610 s of GPU budget, so 354 minutes.
session "gpucase: the routing 2x2 alone, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 354" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=routing2x2 TTL_MINUTES=353
# The pool study alone is the node waits, the cards' release, its first start, six cells of 1,200 s, the cards' release
# after it, its collector's 150 s deletion and its 660 s: 13,410 s of GPU budget, so 284 minutes with the hour.
session "gpucase: the pool study alone, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 284" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=283
# The pool study then the routing study adds the routing study's 7,500 s, its collector's 150 s and its 660 s: 21,720 s
# of GPU budget, so 422 minutes.
session "gpucase: the pool study then routing, one minute short" "STUDY=gpucase needs TTL_MINUTES of at least 422" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="pool routing" TTL_MINUTES=421
# A phase named twice buys a second study that refuses its own nonempty output after the first was paid for, and run.sh
# finds each phase's later budget by name, so the second copy's deadline is the first's.
# Mutation that turns them red: drop the repeated-phase refusal.
session "gpucase: the pool study twice" "GPUCASE_PHASES names pool twice" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="pool pool" TTL_MINUTES=900
session "gpucase: Triton twice, apart" "GPUCASE_PHASES names triton twice" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="triton routing triton" TTL_MINUTES=1400
# With both routing studies named, run.sh would skip the 2x2 after the cards and the first study were paid for.
session "gpucase: both routing studies" "GPUCASE_PHASES names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing owui routing2x2" TTL_MINUTES=800
session "gpucase: both routing studies side by side" "GPUCASE_PHASES names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing routing2x2" TTL_MINUTES=800
session "gpucase: both routing studies, the 2x2 first" "GPUCASE_PHASES names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing2x2 routing" TTL_MINUTES=800
# Pool and Triton both delete the routing engines Open WebUI runs on, so owui after either would fail on paid cards.
session "gpucase: Open WebUI after the pool study" "GPUCASE_PHASES runs owui after pool" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing pool owui" TTL_MINUTES=900
session "gpucase: Open WebUI after Triton" "GPUCASE_PHASES runs owui after triton" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing triton owui" TTL_MINUTES=900
# A routing phase in between starts the engines again on its own budget, so the order is refused for its time alone.
# Mutation that turns these red: drop the reset of cleared after a routing phase.
session "gpucase: Open WebUI after the pool study and a routing study" "STUDY=gpucase needs TTL_MINUTES of at least 458" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="pool routing owui" TTL_MINUTES=457
session "gpucase: Open WebUI after Triton and a routing study" "STUDY=gpucase needs TTL_MINUTES of at least" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="triton routing owui" TTL_MINUTES=300
session "gpucase: Open WebUI after a routing study and then Triton again" "GPUCASE_PHASES runs owui after triton" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="pool routing triton owui" TTL_MINUTES=900
session "gpucase: with SERVE" "STUDY=gpucase with SERVE or TRAIN would buy GPUs in two groups" \
  TRAIN= STUDY=gpucase SERVE=yes TTL_MINUTES=673
# A record of the Triton runtime check that passed for the pinned image, and two that must not count.
pin="$(grep -o "tritonserver@sha256:[0-9a-f]*" hack/eks-serve/gpu-case/triton.sh | head -1)"
printf 'image: nvcr.io/nvidia/%s\nresult: PASS\n' "$pin" >"$work/triton-pass.txt"
printf 'image: nvcr.io/nvidia/%s\nresult: FAIL\n' "$pin" >"$work/triton-fail.txt"
printf 'image: nvcr.io/nvidia/tritonserver@sha256:%064d\nresult: PASS\n' 0 >"$work/triton-other.txt"
session "gpucase: a credential that dies before the watchdog's destroy" "STUDY=gpucase: the credential expires in" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 STUB_CRED_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: no Triton runtime check" "STUDY=gpucase needs a passing Triton runtime check" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 TRITON_CHECK_FILE="$work/no-such-file"
session "gpucase: a failed Triton runtime check" "STUDY=gpucase needs a passing Triton runtime check" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 TRITON_CHECK_FILE="$work/triton-fail.txt"
session "gpucase: a Triton check of another image" "STUDY=gpucase needs a passing Triton runtime check" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 TRITON_CHECK_FILE="$work/triton-other.txt"
session "gpucase: with KEEP_UP" "refuses KEEP_UP=yes" TRAIN= STUDY=gpucase KEEP_UP=yes TTL_MINUTES=673 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: an existing cluster" "cluster gpu-platform already exists (ACTIVE)" \
  TRAIN= STUDY=gpucase STUB_CLUSTER_EXISTS=1 TTL_MINUTES=673 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The pool study alone, because the default phases at four Triton rounds are past the case's cost cap.
session "gpucase: every refusal passed" "within the case's cap of \$25" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The studies replay with benchharness, which their runners used to build after the nodes were billing, unbounded.
# It is built here instead, before the nightly-destroy check and anything after it, and a failed build buys nothing.
# Mutation that turns them red: build it in the runners again and not in the session.
for study in prefixroute:440 gpucase:300; do
  name="$study: the harness is built before anything is bought"
  session "$name" "does not exist" TRAIN= STUDY="${study%:*}" GPUCASE_PHASES=pool TTL_MINUTES="${study#*:}" TRITON_CHECK_FILE="$work/triton-pass.txt"
  built="$(grep -n "^go build .*-o $work/$name/benchharness " "$work/$name.calls" | head -1 | cut -d: -f1)"
  gh_at="$(grep -n '^gh ' "$work/$name.calls" | head -1 | cut -d: -f1)"
  if [[ -n "$built" && -n "$gh_at" ]] && ((built < gh_at)) && [[ -x "$work/$name/benchharness" ]]; then
    ok "$name: built at call $built, the destroy check at call $gh_at"
  else
    bad "$name: no build before the destroy check (build at '${built:-none}', gh at '${gh_at:-none}')"
  fi
  name="$study: a harness that does not build"
  session "$name" "the harness did not build, and nothing is bought: stub go: the build failed" \
    TRAIN= STUDY="${study%:*}" GPUCASE_PHASES=pool TTL_MINUTES="${study#*:}" TRITON_CHECK_FILE="$work/triton-pass.txt" STUB_GO_FAIL=1
  ! grep -q '^gh ' "$work/$name.calls" && ok "$name: the session stopped before the destroy check" ||
    bad "$name: the session went on to the destroy check after the build failed"
done
# Argo CD deploys the operator, gateway and CRDs from origin's deploy branch, so without one the cluster would run
# nothing this checkout holds; the gate's other refusals are check-deploy-launch-gate.sh's.
# Mutation that turns them red: drop the session's call of deploy_launch_gate.
git -C "$work/origin.git" update-ref -d refs/heads/deploy || exit 1
for study in prefixroute:440 gpucase:300; do
  name="$study: no deploy branch"
  session "$name" "origin has no deploy branch" \
    TRAIN= STUDY="${study%:*}" GPUCASE_PHASES=pool TTL_MINUTES="${study#*:}" TRITON_CHECK_FILE="$work/triton-pass.txt"
  ! grep -q '^gh ' "$work/$name.calls" && ok "$name: the session stopped before the destroy check" ||
    bad "$name: the session went on to the destroy check without a deploy branch"
done
git -C "$repo" push -q origin deploy || exit 1
# The instance type is chosen from two one-A10G types; a four-card type would pass the price gate and fail qualification
# only after the nodes were billing.
session "gpucase: a type with more than one card" "GPUCASE_INSTANCE_TYPE=g5.12xlarge is not g5.xlarge or g5.2xlarge" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 GPUCASE_INSTANCE_TYPE=g5.12xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: the default type" "2 x g5.xlarge on Spot" TRAIN= STUDY=gpucase TTL_MINUTES=673 TRITON_CHECK_FILE="$work/triton-pass.txt"
# g5.2xlarge is registered for the Triton phase alone (gpu case plan, sections 9 and 11, and the 2026-12-13 isolate).
session "gpucase: g5.2xlarge is taken for Triton" "2 x g5.2xlarge on Spot" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TTL_MINUTES=673 GPUCASE_INSTANCE_TYPE=g5.2xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
# The routing studies and Open WebUI registered g5.xlarge; the 2x2's own registration makes g5.2xlarge the owner's
# decision before a purchase, not a setting.
# Mutation that turns them red: hold only the pool phase to g5.xlarge.
session "gpucase: the default phases on g5.2xlarge" "the routing, routing2x2, owui and pool phases registered g5.xlarge" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 GPUCASE_INSTANCE_TYPE=g5.2xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: the routing 2x2 on g5.2xlarge" "the routing, routing2x2, owui and pool phases registered g5.xlarge" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=routing2x2 TTL_MINUTES=400 GPUCASE_INSTANCE_TYPE=g5.2xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
# Every registration of the case's phases names the same $0.80 Spot gate, Triton's included.
# Mutation that turns it red: hold only the pool phase to the gate.
session "gpucase: Triton over the Spot gate" "the gpu case registered a Spot gate of at most 0.80" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TTL_MINUTES=673 GPUCASE_MAX_SPOT=0.95 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The pool study registered two g5.xlarge at a Spot gate of at most $0.80 (its registration, section 8, gate 6), so the
# case's wider type and price settings are refused when the pool phase is named, before anything is bought.
# Mutation that turns them red: drop the pool's own check of the type or of the price.
session "gpucase: the pool study on g5.2xlarge" "the routing, routing2x2, owui and pool phases registered g5.xlarge" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 GPUCASE_INSTANCE_TYPE=g5.2xlarge TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: the pool study over its Spot gate" "the gpu case registered a Spot gate of at most 0.80" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing pool" TTL_MINUTES=600 GPUCASE_MAX_SPOT=0.81 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: the pool study at its registered limits" "does not exist" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 GPUCASE_MAX_SPOT=0.80 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: a cheaper Spot gate for the pool study" "does not exist" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 GPUCASE_MAX_SPOT=0.65 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The case's owner cap is $25 in all (hack/prefix-route/2026-12-04-gpu-case/README.md, sections 3 and 7), and every
# phase added to a session lengthens the cards' deadline and the TTL, so the deadline-bound total of the named phases is
# refused above it before anything is bought.
# Four phases at the $0.80 gate: the cards alone are 2 x 886 min, $23.63, and the cluster and NAT data take it past $25.
# Mutation that turns them red: drop the session's comparison of that total with the cap.
session "gpucase: four phases past the case's cap" "for 886 min at the \$0.80 gate \$23.63, the cluster for 985 min \$5.98, NAT data 321.3 GB \$18.96 is above the case's cap of \$25" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="routing2x2 owui triton pool" TTL_MINUTES=945 STUB_CRED_MINUTES=1200 TRITON_CHECK_FILE="$work/triton-pass.txt"
# Every term is pinned, so a dropped price, phase or download shows here rather than only past the cap.
session "gpucase: the default phases at four Triton rounds" "the deadline-bound total \$31.71 for routing owui triton: 2 cards for 618 min at the \$0.80 gate \$16.48, the cluster for 713 min \$4.33, NAT data 184.9 GB \$10.91 is above the case's cap of \$25" \
  TRAIN= STUDY=gpucase TTL_MINUTES=673 TRITON_CHECK_FILE="$work/triton-pass.txt"
# A phase run alone is held to the ceiling its own registration set for that session: the routing 2x2's $18
# (hack/prefix-route/2026-12-09-routing-2x2/README.md, section 6) and the Triton rerun's $15 (the gpu case plan,
# section 11).
# Mutation that turns them red: hold every phase to the case's $25.
session "gpucase: the routing 2x2 past its own ceiling" "is above the registered cap of \$18 for routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=routing2x2 TTL_MINUTES=400 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: Triton alone past its own ceiling" "is above the registered cap of \$15 for triton" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TTL_MINUTES=500 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: Triton alone at two rounds, inside its ceiling" "deadline-bound total \$14.12 for triton: 2 cards for 260 min at the \$0.80 gate \$6.93, the cluster for 540 min \$3.28, NAT data 66.2 GB \$3.91, within the registered cap of \$15 for triton" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=triton TRITON_ROUNDS=2 TTL_MINUTES=500 TRITON_CHECK_FILE="$work/triton-pass.txt"
# At its minimum TTL the 2x2's bound is past its own ceiling as the code now budgets it, so it is refused too.
session "gpucase: the routing 2x2 at its minimum TTL" "deadline-bound total \$18.28 for routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=routing2x2 TTL_MINUTES=354 TRITON_CHECK_FILE="$work/triton-pass.txt"
# Combined with another phase, Triton is under the case's $25, as sections 7 and 9 approved it, not the rerun's $15.
# Mutation that turns it red: apply a phase's own ceiling whatever else is named.
session "gpucase: Triton beside the pool study" "within the case's cap of \$25" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES="pool triton" TRITON_ROUNDS=2 TTL_MINUTES=490 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The runners refuse an EXDIR that holds an earlier attempt, but only after both cards are bought, and the session
# appends to gpu-instances.txt, so an old file would carry old instance IDs into the scale-down wait.
# They are refused here, before the nightly-destroy check and the session lease that follows it.
# Mutation that turns them red: drop the session's check of the EXDIR.
for old in gpu-case/run.log prefix-route-study/run.log pool-study/run.log gpu-instances.txt; do
  name="gpucase: an EXDIR that already holds ${old%%/*}"
  mkdir -p "$work/$name/$(dirname "$old")" && echo earlier >"$work/$name/$old"
  session "$name" "STUDY=gpucase needs an EXDIR without an earlier attempt: $work/$name/${old%%/*} exists" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
  # The stub's gh refuses the nightly-destroy check, which comes before the lease, so reaching it means the refusal came
  # too late.
  ! grep -q '^gh ' "$work/$name.calls" && ok "$name: refused before the destroy check and the session lease" ||
    bad "$name: the session went on to the destroy check before refusing the EXDIR"
done
# The pool runner checks its traces' digests and its arm order without a cluster, so both run before the purchase.
# Mutation that turns it red: drop the session's call of the pool runner's preflight.
trace="$repo/hack/eks-serve/holdcap-study/diagnostic/trace-off-1.jsonl"
cp "$trace" "$work/trace.bak" && echo '{}' >>"$trace"
session "gpucase: a pool trace that does not match its digest" "the diagnostic traces do not match their SHA256SUMS" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The runner splits GPUCASE_PHASES on any whitespace, so every check before the purchase must read the same words.
# A newline, a tab or a doubled space around a phase once hid it from the preflight and from the single-phase ceiling,
# which matched it between single spaces or read the first line only, while the runner still ran it.
# Mutation that turns them red: read the list with `read -r -a`, or match pool between spaces, in any one place.
for sep in nl tab sp; do
  case "$sep" in
    nl) list=$'\npool\n' ;;
    tab) list=$'\tpool\t' ;;
    sp) list='  pool  ' ;;
  esac
  session "gpucase: the pool study written with $sep around it, a trace off its digest" \
    "the diagnostic traces do not match their SHA256SUMS" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES="$list" TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
done
cp "$work/trace.bak" "$trace"
for sep in nl tab sp; do
  case "$sep" in
    nl) list=$'\ntriton' ;;
    tab) list=$'\t\ttriton' ;;
    sp) list='  triton  ' ;;
  esac
  session "gpucase: Triton alone written with $sep around it" "is above the registered cap of \$15 for triton" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES="$list" TTL_MINUTES=500 TRITON_CHECK_FILE="$work/triton-pass.txt"
  # The minutes, the NAT data and the total are the plain list's, to the cent.
  name="gpucase: the pool study written with $sep around it"
  session "$name" "does not exist" \
    TRAIN= STUDY=gpucase GPUCASE_PHASES="${list//triton/pool}" TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
  grep -qF "STUDY=gpucase: deadline-bound total \$14.62 for pool: 2 cards for 229 min at the \$0.80 gate \$6.11, the cluster for 340 min \$2.06, NAT data 109.3 GB \$6.45, within the case's cap of \$25" "$work/$name/session.log" &&
    ok "$name: the plain list's total" ||
    bad "$name: not the plain list's total: $(grep -i 'deadline-bound' "$work/$name/session.log" | head -1)"
done
# Two phases on two lines are both counted, and a list of nothing but whitespace buys cards for no phase.
session "gpucase: routing and routing2x2 on two lines" "names both routing and routing2x2" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=$'routing\nrouting2x2' TTL_MINUTES=700 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: a list of whitespace" "GPUCASE_PHASES names no phase" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=$' \n\t ' TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The list is parsed once, and the runner gets those words, so nothing after the parse reads the raw value.
reads="$(grep -c '\${GPUCASE_PHASES' "$repo/hack/eks-gitops-session.sh")"
((reads == 1)) && ok "the session reads GPUCASE_PHASES once" || bad "the session reads GPUCASE_PHASES $reads times, not once"
grep -q '^ *export GPUCASE_PHASES="\${GPUCASE_PHASE_LIST\[\*\]}"' "$repo/hack/eks-gitops-session.sh" &&
  ok "the runner gets the parsed words" || bad "the session does not hand the runner the parsed words"
# A lower cap may be set for one session, a higher one is the owner's to register.
session "gpucase: a cap above the case's" "GPUCASE_COST_CAP may lower the case's \$25, not raise it" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 GPUCASE_COST_CAP=30 TRITON_CHECK_FILE="$work/triton-pass.txt"
session "gpucase: the pool study under a lower cap" "is above the session's cap of \$14" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 GPUCASE_COST_CAP=14 TRITON_CHECK_FILE="$work/triton-pass.txt"
# The pool study's own registered bound, section 6 of its registration, is inside the cap and passes.
name="gpucase: the pool study's deadline-bound total"
session "$name" "does not exist" \
  TRAIN= STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 TRITON_CHECK_FILE="$work/triton-pass.txt"
grep -qF "STUDY=gpucase: deadline-bound total \$14.62 for pool: 2 cards for 229 min at the \$0.80 gate \$6.11, the cluster for 340 min \$2.06, NAT data 109.3 GB \$6.45, within the case's cap of \$25" "$work/$name/session.log" &&
  ok "$name: $(grep -o 'deadline-bound total .*' "$work/$name/session.log" | head -1)" ||
  bad "$name: no total for the pool study in its log: $(grep -i 'deadline-bound' "$work/$name/session.log" | head -1)"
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
# The price gate reads SERVE_INSTANCE_TYPE, so a group named by hand would be bought unpriced.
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
# --- STUDY=release RELEASE_CAPACITY=ON_DEMAND, the amendment before attempt 3 --------------------------------------
# On-Demand cards come from the `gpu` group for one card or two, sized for the count and bought On-Demand.
# Mutation that turns these red: leave gpu_capacity_type=SPOT in the release's terraform variables.
session "release: two on-demand cards" "terraform variables for every apply and destroy: -var=gpu_node_instance_type=g5.xlarge -var=gpu_max_nodes=2 -var=gpu_capacity_type=ON_DEMAND" \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CARDS=2 RELEASE_CAPACITY=ON_DEMAND
session "release: one on-demand card" "terraform variables for every apply and destroy: -var=gpu_node_instance_type=g5.xlarge -var=gpu_max_nodes=1 -var=gpu_capacity_type=ON_DEMAND" \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CAPACITY=ON_DEMAND
# The price is the list price, read before anything is built, and recorded; no Spot price is read or written.
# Mutation that turns it red: price the On-Demand release from the Spot price history.
od="$work/release: two on-demand cards"
if grep -q 'STUDY=release RELEASE_CAPACITY=ON_DEMAND: g5.xlarge On-Demand in ap-northeast-2 at \$1.2370000000 an hour, ceiling \$1.40; G and VT On-Demand vCPU in use 0 (none) plus 8 fits the quota of 128.0' "$od/session.log" &&
  grep -qx 'before-build: g5.xlarge On-Demand in ap-northeast-2 at \$1.2370000000 an hour, ceiling \$1.40' "$od/on-demand-price.txt" &&
  [[ ! -e "$od/spot-price.txt" ]] && ! grep -q 'describe-spot-price-history' "$od.calls"; then
  ok "release: two on-demand cards are priced from the list price and the On-Demand quota before anything is built, and recorded"
else
  bad "release: two on-demand cards' price: log=[$(grep -m1 'RELEASE_CAPACITY=ON_DEMAND' "$od/session.log")] evidence=[$(cat "$od/on-demand-price.txt" 2>&1)]"
fi
# Mutation that turns it red: drop the On-Demand gates from before the build.
session "release: an on-demand price above the ceiling" 'the g5.xlarge On-Demand price in ap-northeast-2 is $1.5000000000 an hour, above the ceiling of $1.40' \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CARDS=2 RELEASE_CAPACITY=ON_DEMAND STUB_OD_PRICE=1.5000000000
# Mutation that turns these red: drop the RELEASE_CAPACITY checks.
session "release: a capacity that is not one" "STUDY=release: RELEASE_CAPACITY must be SPOT or ON_DEMAND, not 'on-demand'" \
  TRAIN= STUDY=release TTL_MINUTES=252 RELEASE_CAPACITY=on-demand
session "release capacity without the release study" "RELEASE_CAPACITY is read only with STUDY=release, not STUDY=holdcap" \
  TRAIN= STUDY=holdcap TTL_MINUTES=290 RELEASE_CAPACITY=ON_DEMAND
# Mutation that turns it red: drop the check that RELEASE_CARDS belongs to the release study.
session "release cards without the release study" "RELEASE_CARDS is read only with STUDY=release, not STUDY=holdcap" \
  TRAIN= STUDY=holdcap TTL_MINUTES=290 RELEASE_CARDS=2
session "release: an unknown study" "STUDY=releases is not a study this session runs (holdcap, prefixroute, gpucase, release, failover, observe, e2e, sched, late, wronganswers, kindstudies)" \
  TRAIN= STUDY=releases TTL_MINUTES=252

# Any cluster in the Region refuses the session before its lease or watchdog: they all share one terraform state.
# Mutation that turns it red: check only a cluster of this session's name.
session "another cluster in the Region" "an EKS cluster already exists in ap-northeast-2 (gpu-other)" \
  STUB_ACCOUNT=111122223333 STUB_OTHER_CLUSTER=gpu-other TRAIN= TTL_MINUTES=300

# --- TENANT_BOUNDARY=yes, the tenant boundary suite after STUDY=e2e ------------------------------------------------
# It adds a second CPU node and a strict-mode switch to a session that buys no GPU, so what it must refuse is running
# without the harness it follows, a budget that is not a number, and a TTL that does not cover both suites.
# Mutations that turn these red: drop the STUDY=e2e check, or leave BOUNDARY_TOTAL out of STUDY=e2e's TTL check.
tb=(TRAIN= STUDY=e2e TENANT_BOUNDARY=yes)
session "boundary: without STUDY=e2e" "TENANT_BOUNDARY=yes runs after the end-to-end harness, so it needs STUDY=e2e" \
  TRAIN= TENANT_BOUNDARY=yes TTL_MINUTES=300
session "boundary: beside TRAIN" "TENANT_BOUNDARY=yes runs after the end-to-end harness, so it needs STUDY=e2e" \
  TENANT_BOUNDARY=yes TTL_MINUTES=300
session "boundary: a value other than yes" "TENANT_BOUNDARY must be yes or unset; it is 'true'" \
  TRAIN= STUDY=e2e TENANT_BOUNDARY=true TTL_MINUTES=300
session "boundary: a lab budget that is not a number" "BOUNDARY_LAB_BUDGET must be a whole number of seconds" \
  "${tb[@]}" BOUNDARY_LAB_BUDGET=soon TTL_MINUTES=300
session "boundary: an attack budget of zero" "BOUNDARY_ATTACK_BUDGET must be a whole number of seconds" \
  "${tb[@]}" BOUNDARY_ATTACK_BUDGET=0 TTL_MINUTES=300
# 2,100 s of harness, 1,200 s of lab, 4,200 s of attacks, 3,000 s of the session's waits, and the suite's bounded phases:
# clearing 1,180, plan 600, apply 900, rollout 600, two restarts of 300, three namespace waits of 300, two kill graces of
# 120, the volumes' release 420 and 300 of calls, 5,740 s in all.
session "boundary: one minute short of both suites" "STUDY=e2e needs TTL_MINUTES of at least 271" "${tb[@]}" TTL_MINUTES=270
session "boundary: a larger attack budget raises the TTL" "STUDY=e2e needs TTL_MINUTES of at least 288" \
  "${tb[@]}" BOUNDARY_ATTACK_BUDGET=5200 TTL_MINUTES=271
session "boundary: with KEEP_UP" "STUDY=e2e refuses KEEP_UP=yes" "${tb[@]}" KEEP_UP=yes TTL_MINUTES=271
# The attacks and the contract each install the platform and refuse a cluster that holds it, so one session runs one.
# Mutations that turn these red: accept "attacks contract", or leave the contract's budget out of BOUNDARY_TOTAL.
session "boundary: the attacks and the contract together" "BOUNDARY_SUITES must be lab, then attacks or contract" \
  "${tb[@]}" BOUNDARY_SUITES="lab attacks contract" TTL_MINUTES=400
session "boundary: an unknown suite" "BOUNDARY_SUITES must be lab, then attacks or contract" \
  "${tb[@]}" BOUNDARY_SUITES="lab probes" TTL_MINUTES=400
session "boundary: a contract budget that is not a number" "BOUNDARY_CONTRACT_BUDGET must be a whole number of seconds" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" BOUNDARY_GPU=yes BOUNDARY_CONTRACT_BUDGET=1h TTL_MINUTES=400
# 2,100 s of harness, 1,200 of lab, 5,400 of contract with its own namespace wait of 300 and kill grace of 120, 3,000 of
# the session's waits and the 5,740 of the suite's bounded phases: 17,860 s, 298 minutes.
session "boundary: the contract without its card" "needs BOUNDARY_GPU=yes, because the EKS contract requires" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" TTL_MINUTES=400
# 338 minutes with the default 5,400 s below, so 1,800 s less of contract is 30 minutes less.
session "boundary: the contract's budget counts toward the TTL" "STUDY=e2e needs TTL_MINUTES of at least 308" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" BOUNDARY_GPU=yes BOUNDARY_CONTRACT_BUDGET=3600 TTL_MINUTES=307
# The card is for the contract's real engine, and the strict-mode apply may change only the add-on, so only the default type.
# Mutations that turn these red: drop the suite check, drop the type check, or leave the card's waits out of BOUNDARY_TOTAL.
session "boundary: a card without the contract" "BOUNDARY_GPU=yes is for the contract's real engine" \
  "${tb[@]}" BOUNDARY_SUITES="lab attacks" BOUNDARY_GPU=yes TTL_MINUTES=400
session "boundary: a card of another type" "BOUNDARY_GPU=yes buys gpu_single's default g5.xlarge only" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" BOUNDARY_GPU=yes SERVE_INSTANCE_TYPE=g5.2xlarge TTL_MINUTES=400
session "boundary: a card in another group" "BOUNDARY_GPU=yes buys in gpu_single only" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" BOUNDARY_GPU=yes NODEGROUP=gpu TTL_MINUTES=400
session "boundary: an unknown card setting" "BOUNDARY_GPU must be yes or unset" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" BOUNDARY_GPU=1 TTL_MINUTES=400
# 298 minutes as above, and the card's 900 s node, 600 s plugin, 600 s scale-down and 300 s of calls: 20,260 s.
session "boundary: the card's waits count toward the TTL" "STUDY=e2e needs TTL_MINUTES of at least 338" \
  "${tb[@]}" BOUNDARY_SUITES="lab contract" BOUNDARY_GPU=yes TTL_MINUTES=337
# The price gate reads one worker type in Seoul, so the session buys nothing else: no other Region, and no Terraform
# variable from the environment that could change the worker beside the pinned -var arguments.
# Mutations that turn these red: drop the Region check or the TF_VAR_ check.
session "boundary: outside Seoul" "TENANT_BOUNDARY=yes runs only in ap-northeast-2" "${tb[@]}" REGION=us-east-1 TTL_MINUTES=271
session "boundary: a worker type from the environment" "TENANT_BOUNDARY=yes refuses Terraform variables from the environment (TF_VAR_node_instance_type)" \
  "${tb[@]}" TF_VAR_node_instance_type=m5.2xlarge TTL_MINUTES=271
session "boundary: Terraform arguments from the environment" "refuses Terraform variables from the environment (TF_CLI_ARGS_apply)" \
  "${tb[@]}" TF_CLI_ARGS_apply=-var=efs_enabled=true TTL_MINUTES=271
# Terraform loads these from the root unasked, and .gitignore keeps them out of the clean-tree check.
# Mutation that turns it red: drop the variable-file check.
mkdir -p "$repo/infra/aws/cluster"
: >"$repo/infra/aws/cluster/restart.auto.tfvars"
session "boundary: an auto-loaded variable file" "refuses variable files Terraform would load unasked (infra/aws/cluster/restart.auto.tfvars)" \
  "${tb[@]}" TTL_MINUTES=271
rm -f "$repo/infra/aws/cluster/restart.auto.tfvars"
# Terraform loads a dot-prefixed one too (measured on 1.16.0), and a glob skips dotfiles unless dotglob is set.
# Mutation that turns it red: drop the shopt -s dotglob before the enumeration.
: >"$repo/infra/aws/cluster/.restart.auto.tfvars"
session "boundary: a hidden auto-loaded variable file" "refuses variable files Terraform would load unasked (infra/aws/cluster/.restart.auto.tfvars)" \
  "${tb[@]}" TTL_MINUTES=271
rm -f "$repo/infra/aws/cluster/.restart.auto.tfvars"
# Both scripts refuse a non-empty output directory, so a reused EXDIR with an earlier boundary run is refused here.
mkdir -p "$work/boundary: an occupied output directory/boundary"
: >"$work/boundary: an occupied output directory/boundary/prices-t3-large.json"
session "boundary: an occupied output directory" "needs an empty $work/boundary: an occupied output directory/boundary" \
  "${tb[@]}" TTL_MINUTES=271
# A python3 without PyYAML gets through every tool check otherwise, and neither script could run after the harness.
mkdir -p "$work/noyaml"
cat >"$work/noyaml/python3" <<'EOF'
#!/bin/sh
[ "$*" != "-c import yaml" ] || { echo "ModuleNotFoundError: No module named 'yaml'" >&2; exit 1; }
exec /usr/bin/python3 "$@"
EOF
chmod +x "$work/noyaml/python3"
session "boundary: no PyYAML" "TENANT_BOUNDARY=yes needs PyYAML for python3: ModuleNotFoundError" \
  "${tb[@]}" PATH="$work/noyaml:$work/bin:/usr/bin:/bin" TTL_MINUTES=271
# At 271 minutes every boundary refusal passes, and the session logs the variables its applies and destroy will plan
# with before e2e's ECR check stops it, because the stub account holds none of the e2e repositories.
session "boundary: every refusal passed" \
  "TENANT_BOUNDARY=yes: terraform variables for every apply and destroy: -var=cpu_node_count=2 -var=node_instance_type=t3.large -var=network_policy_enabled=true -var=network_policy_strict=false" \
  "${tb[@]}" TTL_MINUTES=271
if grep -q "STUDY=e2e: ECR repository gpu-platform-e2e/controller is missing" "$work/boundary: every refusal passed/session.log"; then
  ok "boundary: past its refusals, the session stopped at e2e's ECR check, before anything is built"
else
  bad "boundary: past its refusals, the session stopped elsewhere: $(grep FATAL "$work/boundary: every refusal passed/session.log" | head -1)"
fi

# --- TENANT_BOUNDARY=yes: the registered price and schema gates (hack/lib/boundary-gates.sh) -------------------------
# The session reaches them only past e2e's tree check, which this copy of the repository fails, so they are run here on
# their own against a stub aws that answers from GATE_PRICE, GATE_PRODUCTS and GATE_SCHEMA, or fails when told to.
# Mutations that turn these red: drop the price bar, accept more than one product, or skip either schema key.
mkdir -p "$work/gatebin" "$work/gate"
cat >"$work/gatebin/aws" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "pricing get-products"*)
    [[ -z "${GATE_FAIL:-}" ]] || { echo "An error occurred (ExpiredToken)" >&2; exit 255; }
    python3 -c '
import json, os
p = {"terms": {"OnDemand": {"x": {"priceDimensions": {"y": {"pricePerUnit": {"USD": os.environ["GATE_PRICE"]}}}}}}}
print(json.dumps({"PriceList": [json.dumps(p)] * int(os.environ.get("GATE_PRODUCTS", "1"))}))' ;;
  "eks describe-addon-configuration"*)
    [[ -z "${GATE_FAIL:-}" ]] || { echo "An error occurred (ExpiredToken)" >&2; exit 255; }
    # The answer is AWS's own for the pinned build, recorded 2026-12-09, because a schema written by hand had a flat
    # shape the real one does not, and the gate passed on it while refusing the real answer.
    python3 -c '
import json, os, sys
answer = json.load(open(sys.argv[1]))
schema = json.loads(answer["configurationSchema"])
if os.environ.get("GATE_SCHEMA") == "no-env":
    del schema["definitions"]["Env"]["properties"]["NETWORK_POLICY_ENFORCING_MODE"]
if os.environ.get("GATE_SCHEMA") == "no-policy":
    del schema["definitions"]["VpcCni"]["properties"]["enableNetworkPolicy"]
answer["configurationSchema"] = json.dumps(schema)
print(json.dumps(answer))' "$GATE_FIXTURE" ;;
  *) echo "unexpected aws $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/gatebin/aws"
# gate NAME WANT FUNCTION [VAR=VALUE...]: runs one gate with the stub aws; WANT is "pass" or a phrase its refusal prints.
gate() {
  local name="$1" want="$2" fn="$3" out rc
  shift 3
  # shellcheck disable=SC2016 # $1 is the inner shell's argument, expanded there
  out="$(env "$@" GATE_FIXTURE="$PWD/hack/test/fixtures/vpc-cni-v1.23.4-eksbuild.3-configuration.json" PATH="$work/gatebin:$PATH" bash -c '. hack/lib/boundary-gates.sh && '"$fn"' "$1" ap-northeast-2' _ "$work/gate" 2>&1)"
  rc=$?
  if [[ "$want" == pass ]] && ((rc == 0)); then
    ok "gate: $name: $out"
  elif [[ "$want" == pass ]]; then
    bad "gate: $name refused: $out"
  elif ((rc == 0)); then
    bad "gate: $name passed: $out"
  elif [[ "$out" == *"$want"* ]]; then
    ok "gate: $name: $out"
  else
    bad "gate: $name refused for another reason: $out"
  fi
}
gate "the 2026-08-27 price" pass boundary_price_gate GATE_PRICE=0.1040000000
# shellcheck disable=SC2016 # a literal dollar sign in the refusal
gate "a price above the bar" 'above the registered $0.15/h' boundary_price_gate GATE_PRICE=0.1600000000
gate "two products" "expected one product" boundary_price_gate GATE_PRICE=0.1040000000 GATE_PRODUCTS=2
gate "no product" "expected one product" boundary_price_gate GATE_PRICE=0.1040000000 GATE_PRODUCTS=0
gate "an expired credential on pricing" "could not read the t3.large price" boundary_price_gate GATE_PRICE=0.1 GATE_FAIL=1
# The registered ceiling is a maximum: an override may tighten it, and one that raises it or is not a price is refused.
# Mutation that turns these red: take BOUNDARY_MAX_T3_LARGE as the bar without bounding it.
# shellcheck disable=SC2016 # a literal dollar sign in the refusal
gate "a tightened ceiling below the price" 'above the registered $0.1/h' boundary_price_gate GATE_PRICE=0.1040000000 BOUNDARY_MAX_T3_LARGE=0.1
gate "a raised ceiling" "it may only tighten the registered ceiling" boundary_price_gate GATE_PRICE=0.1600000000 BOUNDARY_MAX_T3_LARGE=0.2
gate "a ceiling of nan" "it may only tighten the registered ceiling" boundary_price_gate GATE_PRICE=0.1600000000 BOUNDARY_MAX_T3_LARGE=nan
gate "a ceiling that is not a number" "it may only tighten the registered ceiling" boundary_price_gate GATE_PRICE=0.1040000000 BOUNDARY_MAX_T3_LARGE=cheap
gate "a price of nan" "above the registered" boundary_price_gate GATE_PRICE=NaN
gate "a schema with both keys" pass boundary_schema_gate
gate "a schema without the env key" "does not declare env.NETWORK_POLICY_ENFORCING_MODE" boundary_schema_gate GATE_SCHEMA=no-env
gate "a schema without enableNetworkPolicy" "does not declare enableNetworkPolicy" boundary_schema_gate GATE_SCHEMA=no-policy
gate "an expired credential on the schema" "could not read the vpc-cni" boundary_schema_gate GATE_FAIL=1
# The record is committed, so a public IPv4 address anywhere in it is refused, and private, link-local and loopback ones
# are not.
# Mutations that turn these red: allow every address, or pass a file the scan could not read.
ips() {
  local name="$1" want="$2" hidden="$3" out rc
  shift 3
  rm -rf "$work/ips" && mkdir -p "$work/ips/lab"
  printf '%s\n' "$@" >"$work/ips/lab/run.log"
  out="$(bash -c '. hack/lib/boundary-gates.sh && boundary_public_ips "$1"' _ "$work/ips" 2>&1)"
  rc=$?
  if [[ "$want" == clean ]] && ((rc == 0)); then
    ok "ips: $name passes"
  elif [[ "$want" != clean ]] && ((rc != 0)) && [[ "$out" == *"$want"* ]] && [[ "$out" != *"$hidden"* ]]; then
    ok "ips: $name is refused: $out"
  else
    bad "ips: $name: exit $rc, $out"
  fi
}
ips "private, link-local and loopback addresses" clean - "pod 10.244.1.7 node 172.18.0.3 192.168.1.1 169.254.172.2 127.0.0.1 0.0.0.0" \
  'except: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "100.64.0.0/10"]' \
  "image v1.22.4-eksbuild.3 kueue 0.14.1"
# The refusal masks the address, so the session log that prints it does not carry it either.
ips "an operator's /32" "lab/run.log:2: 203.x.x.x" 203.0.113.9 "fine 10.0.0.1" "publicAccessCidrs 203.0.113.9/32"
ips "an address inside a word" "lab/run.log:1: 8.x.x.x" 8.8.8.8 "dns=8.8.8.8,"
ips "an address just outside shared space" "lab/run.log:1: 100.x.x.x" 100.128.0.1 "100.128.0.1"
chmod 000 "$work/ips/lab/run.log" 2>/dev/null
if [[ "$(id -u)" != 0 ]]; then
  if out="$(bash -c '. hack/lib/boundary-gates.sh && boundary_public_ips "$1"' _ "$work/ips" 2>&1)"; then
    bad "ips: an unreadable file passed as clean"
  else
    ok "ips: an unreadable file is refused: $out"
  fi
fi
chmod 600 "$work/ips/lab/run.log"
# A directory the scan cannot list would otherwise be skipped by os.walk, and its records with it.
# The readable file is clean here, so the refusal can only come from the directory.
echo "pod 10.244.1.7" >"$work/ips/lab/run.log"
mkdir -p "$work/ips/attacks" && chmod 000 "$work/ips/attacks"
if [[ "$(id -u)" != 0 ]]; then
  if out="$(bash -c '. hack/lib/boundary-gates.sh && boundary_public_ips "$1"' _ "$work/ips" 2>&1)"; then
    bad "ips: an unreadable directory passed as clean"
  else
    ok "ips: an unreadable directory is refused: $out"
  fi
fi
chmod 700 "$work/ips/attacks"

# The gate asks for the schema of the build the cluster root pins, and the scorer scopes the claim to that build.
pin="$(sed -n '/vpc_cni_addon = merge(/{n;p}' infra/aws/cluster/eks.tf | grep -o 'v[0-9][^"]*')"
gate_pin="$(bash -c '. hack/lib/boundary-gates.sh && echo "$BOUNDARY_VPC_CNI_VERSION"')"
scorer_pin="$(python3 -I -c 'import importlib.util as u, sys; s = u.spec_from_file_location("p", sys.argv[1]); m = u.module_from_spec(s); s.loader.exec_module(m); print(m.REGISTERED_VPC_CNI)' hack/tenant-boundary/provenance.py)"
# The worker type is priced by the gate, pinned in the session's apply and required of each worker by the scorer.
gate_type="$(bash -c '. hack/lib/boundary-gates.sh && echo "$BOUNDARY_INSTANCE_TYPE"')"
scorer_type="$(python3 -I -c 'import importlib.util as u, sys; s = u.spec_from_file_location("p", sys.argv[1]); m = u.module_from_spec(s); s.loader.exec_module(m); print(m.REGISTERED_INSTANCE_TYPE)' hack/tenant-boundary/provenance.py)"
if [[ "$gate_type" == t3.large && "$gate_type" == "$scorer_type" ]]; then
  ok "gate: the gate and the scorer both bind the worker to $gate_type"
else
  bad "gate: the worker types differ: gate '$gate_type', scorer '$scorer_type'"
fi
if [[ -n "$pin" && "$pin" == "$gate_pin" && "$pin" == "$scorer_pin" ]]; then
  ok "gate: eks.tf, the gate and the scorer all pin vpc-cni $pin"
else
  bad "gate: the vpc-cni pins differ: eks.tf '$pin', gate '$gate_pin', scorer '$scorer_pin'"
fi

# --- the kill switch, armed under an absolute EXDIR --------------------------------------------------------------
# Without TRAIN nothing stops the session before its kill switch, so it arms one and then dies at the stub's terraform
# init. The watchdog must have reported its pid where the session reads it; the test then stops it.
name="an armed kill switch"
export STUB_CALLS="$work/$name.calls"
: >"$STUB_CALLS"
out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub STUB_ACCOUNT=111122223333 IMAGE_MIRROR_WAIVED="the stub account holds no image" \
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
# A zombie is not a survivor: it has exited and only waits to be reaped.
if [[ -n "$stray" ]] && ps -o stat= -g "$stray" | grep -qv '^Z'; then
  bad "$name: a watchdog survived the test: $(ps -o pid=,args= -g "$stray" | head -2)"
else
  ok "$name: the test stopped its watchdog"
fi

# The TTL role read from the bootstrap root's state: its failure is one line in the session log and its error goes to
# terraform.log, where all three paid restart runs printed terraform's whole error block into the session log, and a
# second copy of the read sent it to /dev/null; an ARN that was read is returned as it is.
for row in "fails|1|" "reads|0|arn:aws:iam::111122223333:role/gpu-platform-ttl-scaledown"; do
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
# have been changed while the card was held; prepare, before any card, runs the checkout's.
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
out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub STUB_ACCOUNT=111122223333 IMAGE_MIRROR_WAIVED="the stub account holds no image" \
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

# --- The credential the gate checked is the one terraform and the kill switch run on ---------------------------------
# On 2026-12-10 the release gate's credential check passed on a role credential the CLI held in its cache, and both
# terraform destroys then failed at once: given the sso_session profile, terraform's SDK refreshed the SSO token itself
# and never read what had been checked, and the kill switch runs the same terraform.
# The session now exports the checked credential and drops the profile, so this case runs STUDY=release up to the
# cluster's init and reads the environment the stub terraform and the armed watchdog were given.
# Mutation that turns it red: remove the restart_credential_pin call, and terraform runs with AWS_PROFILE=stub and no key.
# pinned_session NAME [VAR=VALUE...]: runs the two-card release gate with every refusal passed, up to the cluster's init;
# prints what it said and leaves the watchdog's pid, if one was armed, in $work/NAME.watchdog.
pinned_session() {
  local name="$1"
  shift
  export STUB_CALLS="$work/$name.calls"
  : >"$STUB_CALLS"
  rm -f "$STUB_CALLS.cred"
  env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$STUB_CALLS" SESSION_CONFIRM=yes AWS_PROFILE=stub IMAGE_MIRROR_WAIVED="the stub account holds no image" \
    STUB_ACCOUNT=111122223333 STUB_GH_OK=1 STUB_TF_ENV="$work/$name.tfenv" EGRESS_CIDR=192.0.2.1/32 EXDIR="$work/$name" \
    STUDY=release RELEASE_CARDS=2 TTL_MINUTES=252 "$@" timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1
  pgrep -f -- "KILL_PIDFILE=$work/[^/]*pinned" | head -1 >"$work/$name.watchdog"
}
# stop_watchdogs NAME: stops every watchdog the case armed, which would otherwise fire at its TTL.
stop_watchdogs() {
  local p
  for p in $(pgrep -f -- "KILL_PIDFILE=$work/[^/]*pinned"); do kill -- "-$p" 2>/dev/null || kill "$p" 2>/dev/null; done
  sleep 1
  [[ -z "$(pgrep -f -- "KILL_PIDFILE=$work/[^/]*pinned")" ]] || bad "$1: a watchdog survived the test"
}
name="release pinned"
out="$(pinned_session "$name")"
tfenv="$(find "$work" -maxdepth 1 -name "$name.tfenv.*" | sort -V | head -1)"
if [[ "$out" == *"FATAL: cluster init"* && -n "$tfenv" ]] && grep -qx 'AWS_ACCESS_KEY_ID=ASIASTUBCHECKED' "$tfenv" &&
  grep -qx 'AWS_SECRET_ACCESS_KEY=stub-secret' "$tfenv" && grep -qx 'AWS_SESSION_TOKEN=stub-token' "$tfenv" &&
  ! grep -q '^AWS_PROFILE=' "$tfenv"; then
  ok "$name: terraform runs on the credential the gate checked, with no profile beside it"
else
  bad "$name: terraform's credential: $(grep -o '^AWS_[A-Z_]*=' "${tfenv:-/dev/null}" | paste -sd' ') profile=[$(grep '^AWS_PROFILE=' "${tfenv:-/dev/null}")], said: $(grep -m1 FATAL <<<"$out")"
fi
if grep -q "that credential is now the session's" "$work/$name/session.log" 2>/dev/null; then
  ok "$name: the session log says the checked credential was pinned"
else
  bad "$name: the session log does not record the pin"
fi
# The watchdog inherits the session's environment when it is armed, and that is what its destroy runs with.
wd="$(cat "$work/$name.watchdog" 2>/dev/null)"
if [[ "$wd" =~ ^[0-9]+$ ]] && tr '\0' '\n' <"/proc/$wd/environ" | grep -qx 'AWS_ACCESS_KEY_ID=ASIASTUBCHECKED' &&
  ! tr '\0' '\n' <"/proc/$wd/environ" | grep -q '^AWS_PROFILE=' && tr '\0' '\n' <"/proc/$wd/cmdline" | grep -q "^PROFILE=''$"; then
  ok "$name: the watchdog was armed holding the checked credential and no profile"
else
  bad "$name: the watchdog ${wd:-was never armed}: $(tr '\0' '\n' <"/proc/${wd:-0}/environ" 2>&1 | grep -o '^AWS_[A-Z_]*=' | paste -sd' ')"
fi
stop_watchdogs "$name"
# The credential is measured again when it is pinned, and a credential re-issued in between with too short a life is
# refused rather than exported: what is exported is always what that second measure read.
# Mutation that turns it red: export without measuring, and the re-issued key reaches terraform.
name="release pinned reissued"
out="$(pinned_session "$name" STUB_CRED_LATER_MINUTES=100)"
if [[ "$out" == *"FATAL: the credential to pin: the credential expires in"* ]] &&
  [[ -z "$(find "$work" -maxdepth 1 -name "$name.tfenv.*")" ]] && ! grep -q 'TTL kill switch armed' "$work/$name/session.log"; then
  ok "$name: a credential re-issued with too short a life is refused at the pin, before the kill switch and terraform"
else
  bad "$name: said: $(grep -m1 FATAL <<<"$out")"
fi
stop_watchdogs "$name"
# The watchdog's TTL starts when it is armed, so a credential that outlived the need at the pin by less than the calls in
# between must be refused when the watchdog is armed, before anything is created.
# The credential here passes the pin with 20 seconds to spare, and the lease's calls then take 25.
# Mutation that turns it red: drop the expiry check before the kill switch, and the watchdog is armed.
name="release pinned arm late"
out="$(pinned_session "$name" STUB_CRED_SECONDS=$(((252 + 40) * 60 + 20)) STUB_LEASE_SLEEP=25)"
if [[ "$out" == *"FATAL: the pinned credential would not outlast the kill switch armed now"* ]] &&
  ! grep -q 'TTL kill switch armed' "$work/$name/session.log" && [[ -z "$(find "$work" -maxdepth 1 -name "$name.tfenv.*")" ]]; then
  ok "$name: a pinned credential that the calls before the kill switch leave too short is refused before it is armed"
else
  bad "$name: said: $(grep -m1 FATAL <<<"$out")"
fi
# A watchdog armed when the check is missing would fire at its TTL and refuse every later case here, as one left by a
# mutation run did.
stop_watchdogs "$name"

# --- Capacity Rebalance is off before the release gate buys Spot cards, and only then -------------------------------
# gpu_up is run as the session defines it, read from the session at run time, with aws a function answering from rules,
# from a directory whose hack/lib holds the real capacity-rebalance.sh and train-session.sh and a stand-in deadline
# library.
# gpu_up_run REBALANCE STUDY CAPACITY NODEGROUP: REBALANCE is what the group reads back after the opt-out, and the On-Demand
# list price is GPU_UP_OD_PRICE.
d="$work/gpu-up"
mkdir -p "$d/hack/lib" "$d/ex"
cp hack/lib/capacity-rebalance.sh hack/lib/train-session.sh "$d/hack/lib/"
cat >"$d/hack/lib/gpu-ttl.sh" <<'EOF'
ttl_arm() { echo "ttl_arm $*" >>"$EXDIR/calls"; TTL_SCHEDULE_NAME=stub-ttl; }
EOF
gpu_up_run() {
  rm -f "$d/ex/"*
  (cd "$d" && PATH="/usr/bin:/bin" STUB_REBALANCE="$1" GPU_UP_OD_PRICE="${GPU_UP_OD_PRICE:-1.2370000000}" bash -c 'EXDIR="$1"
STUDY="$3" RELEASE_CAPACITY="$4" NODEGROUP="$5"
CLUSTER=stub SERVE_CARDS=2 MAX_SPOT_PRICE=1.00 REGION=ap-northeast-2 SERVE_INSTANCE_TYPE=g5.xlarge RELEASE_OD_MAX_PRICE=1.40
KILL_AT=$(($(date +%s) + 600 * 60)) SERVE_BUDGET=100 WAIT_GPU_NODE=0 TTL_ROLE_ARN=stub LEASE_KEY=stub
GPU_TTL_FILE="$EXDIR/gpu-ttl" SCALED_UP="" GPU_ARMED=""
log() { :; }; ok() { printf "%s\n" "$*" >>"$EXDIR/ok"; }; bad() { printf "%s\n" "$*" >>"$EXDIR/bad"; }
kc() { return 1; }
ready_names() { :; }
lease_set_gpu() { echo "lease_set_gpu $*" >>"$EXDIR/calls"; }
ttl_role_from_state() { :; }
aws() {
  echo "aws $*" >>"$EXDIR/calls"
  case "$*" in
    "eks list-nodegroups"*) echo "$NODEGROUP" ;;
    "eks describe-nodegroup"*desiredSize*) echo 0 ;;
    "eks describe-nodegroup"*autoScalingGroups*) echo eks-gpu-stub-asg ;;
    "ec2 describe-spot-price-history"*) printf "ap-northeast-2a\t0.50\n" ;;
    "autoscaling describe-auto-scaling-groups"*) echo "$STUB_REBALANCE" ;;
    "pricing get-products"*) python3 -c "
import json, os
p = {\"terms\": {\"OnDemand\": {\"x\": {\"priceDimensions\": {\"y\": {\"unit\": \"Hrs\", \"pricePerUnit\": {\"USD\": os.environ[\"GPU_UP_OD_PRICE\"]}}}}}}}
print(json.dumps({\"PriceList\": [json.dumps(p)]}))" ;;
    "ec2 describe-instance-types"*) echo 4 ;;
    "service-quotas get-service-quota"*) echo 128.0 ;;
    "ec2 describe-instances"*) echo "[]" ;;
    *) : ;;
  esac
}
. hack/lib/train-session.sh
eval "$(awk "/^release_on_demand_gates\\(\\)/,/^}/" "$2")"
eval "$(awk "/^deploy_recheck\\(\\)/,/^}/" "$2")"
eval "$(awk "/^gpu_up\\(\\)/,/^}/" "$2")"
gpu_up; echo "rc=$?" >>"$EXDIR/calls"' _ "$d/ex" "$repo/hack/eks-gitops-session.sh" "$2" "$3" "$4" >/dev/null 2>&1)
}
# Mutation that turns it red: drop the read-back's refusal in rebalance_off, and the group is scaled up with it on.
gpu_up_run True release SPOT gpu
if grep -q 'reads back CapacityRebalance=True after it was turned off' "$d/ex/bad" 2>/dev/null &&
  ! grep -q 'update-nodegroup-config\|^ttl_arm\|^lease_set_gpu' "$d/ex/calls" && grep -qx 'rc=1' "$d/ex/calls" &&
  grep -qx 'eks-gpu-stub-asg CapacityRebalance=True' "$d/ex/capacity-rebalance.txt"; then
  ok "a group that reads back CapacityRebalance=True refuses before any deadline or scale-up, and the evidence says so"
else
  bad "with CapacityRebalance=True read back: bad=[$(cat "$d/ex/bad" 2>&1)] calls=[$(grep -o 'update-nodegroup-config\|^ttl_arm\|rc=[0-9]*' "$d/ex/calls" | paste -sd' ')]"
fi
# Mutation that turns it red: move the opt-out after the scale-up, or drop it.
gpu_up_run False release SPOT gpu
off="$(grep -n -- 'autoscaling update-auto-scaling-group --auto-scaling-group-name eks-gpu-stub-asg --no-capacity-rebalance' "$d/ex/calls" | head -1 | cut -d: -f1)"
read_at="$(grep -n -- 'autoscaling describe-auto-scaling-groups' "$d/ex/calls" | head -1 | cut -d: -f1)"
up="$(grep -n -- 'eks update-nodegroup-config --cluster-name stub --nodegroup-name gpu' "$d/ex/calls" | head -1 | cut -d: -f1)"
if [[ -n "$off" && -n "$read_at" && -n "$up" ]] && ((off < read_at && read_at < up)) &&
  grep -qx 'eks-gpu-stub-asg CapacityRebalance=False' "$d/ex/capacity-rebalance.txt" &&
  grep -qx 'after-scale-up eks-gpu-stub-asg CapacityRebalance=False' "$d/ex/capacity-rebalance.txt"; then
  ok "release on Spot: Capacity Rebalance is turned off and read back (calls $off, $read_at) before the scale-up (call $up), and recorded before and after it"
else
  bad "release on Spot, the opt-out's order: off=${off:-never} read=${read_at:-never} scale-up=${up:-never}; evidence: $(paste -sd';' "$d/ex/capacity-rebalance.txt" 2>&1)"
fi
# AWS documents Capacity Rebalance as what lets a managed node group drain a Spot node, so no other purchase touches it.
# Mutation that turns these red: run the opt-out for every study again.
for c in "holdcap||gpu_single" "||gpu_single" "release|ON_DEMAND|gpu"; do
  IFS='|' read -r st cap ng <<<"$c"
  gpu_up_run True "$st" "$cap" "$ng"
  if ! grep -q 'autoscaling' "$d/ex/calls" && [[ ! -e "$d/ex/capacity-rebalance.txt" ]] &&
    grep -q "eks update-nodegroup-config --cluster-name stub --nodegroup-name $ng" "$d/ex/calls"; then
    ok "STUDY=${st:-none} ${cap:-}: no Auto Scaling group is touched, and the scale-up goes ahead"
  else
    bad "STUDY=${st:-none} ${cap:-}: autoscaling calls [$(grep -c autoscaling "$d/ex/calls")], bad=[$(cat "$d/ex/bad" 2>&1)]"
  fi
done
# An On-Demand card is priced from the list price, and the evidence never shows a Spot price for it.
# Mutation that turns it red: let the release on On-Demand read the Spot price as before.
gpu_up_run True release ON_DEMAND gpu
if grep -q '^purchase: g5.xlarge On-Demand in ap-northeast-2 at \$1.2370000000 an hour, ceiling \$1.40$' "$d/ex/on-demand-price.txt" 2>/dev/null &&
  [[ ! -e "$d/ex/spot-price.txt" ]] && ! grep -q 'describe-spot-price-history' "$d/ex/calls" &&
  grep -q "service-quotas get-service-quota --region ap-northeast-2 --service-code ec2 --quota-code L-DB2E81BA" "$d/ex/calls"; then
  ok "release on On-Demand: priced from the list price with the On-Demand quota, recorded in on-demand-price.txt, no spot-price.txt"
else
  bad "release on On-Demand: on-demand-price=[$(cat "$d/ex/on-demand-price.txt" 2>&1)] spot-price.txt=$([[ -e "$d/ex/spot-price.txt" ]] && echo present || echo absent) bad=[$(cat "$d/ex/bad" 2>&1)]"
fi
# A list price above the ceiling at the purchase buys nothing.
GPU_UP_OD_PRICE=1.5000000000 gpu_up_run True release ON_DEMAND gpu
if grep -q 'above the ceiling of \$1.40; nothing is bought' "$d/ex/bad" 2>/dev/null &&
  ! grep -q 'update-nodegroup-config\|^ttl_arm' "$d/ex/calls"; then
  ok "release on On-Demand: a list price above \$1.40 at the purchase refuses before any deadline or scale-up"
else
  bad "release on On-Demand above the ceiling: bad=[$(cat "$d/ex/bad" 2>&1)]"
fi
# The GPU case buys from prefix_run, which keeps the setting EKS gave its group.
# Mutation that turns it red: put the GPU case's opt-out back.
if ! awk '/^prefix_run\(\)/,/^}/' "$repo/hack/eks-gitops-session.sh" | grep -q 'rebalance_'; then
  ok "the GPU case does not touch Capacity Rebalance"
else
  bad "prefix_run still calls a rebalance function"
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
