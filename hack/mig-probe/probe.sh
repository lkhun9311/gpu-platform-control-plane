#!/usr/bin/env bash
#
# The g7e MIG probe: one single-GPU g7e instance, one question, about $1 and at most 45 minutes of billing.
#
#   systemd-run --user --unit=mig-probe --same-dir -p KillMode=process --setenv=PATH="$PATH" \
#     --setenv=AWS_PROFILE=gpu-lab --setenv=SESSION_CONFIRM=yes [--setenv=MIG_MARKET=on-demand] bash hack/mig-probe/probe.sh
#
# MIG_MARKET is spot (the default) or on-demand.
# On-Demand exists because the first approved run, 2026-12-09, found no Spot capacity for any candidate.
#
# Can MIG be enabled on the RTX PRO 6000 Blackwell Server Edition of a g7e.2xlarge, under the driver of the EKS AL2023
# NVIDIA AMI?
# A public report (NVIDIA/mig-parted#368) already describes MIG enabled on a g7e.4xlarge under an AL2023 NVIDIA AMI, so a
# 4xlarge result here reproduces that report, and only a 2xlarge result answers something new.
# That is why both markets try the 2xlarge first, and why the verdict names the type it was measured on.
# hack/mig-probe/README.md is the registration, written before any run: the steps, the verdicts and the costs.
#
# The EC2 lifecycle is hack/lib/spot-run.sh's, and the On-Demand price and quota gates are hack/lib/train-session.sh's.
# This file adds only the probe, the Spot gate and the evidence.
# The instance side is hack/mig-probe/on-instance.sh, rendered into the user-data unchanged.
#
# THREE THINGS END THE INSTANCE, AND NONE NEEDS THE OTHER TWO.
# The instance halts itself 30 minutes after its first boot, and it launches with shutdown behaviour terminate.
# The termination sweeper ends it at its study-deadline tag, 40 minutes after the request, within its 5-minute period.
# This script's EXIT trap terminates it, and the wait below gives up 35 minutes after the request.
# The first two run in AWS, so a laptop that sleeps, loses its shell or its credentials changes none of them.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

REGION=ap-northeast-2
PROFILE_WANT=gpu-lab
# The registered Spot ceiling: every candidate's live Spot price must be at or under it, and it is the launch's MaxPrice,
# so the hourly charge can never exceed it even if the market moves after the gate.
MAX_PRICE_FIXED=3.50
# Ordered by preference: the 2xlarge first, because it is the open question, each type in its cheaper zone first.
# The 4xlarge is tried only when no 2xlarge passes the gate or has capacity.
SPOT_CANDIDATES="g7e.2xlarge:ap-northeast-2b g7e.2xlarge:ap-northeast-2a g7e.4xlarge:ap-northeast-2b g7e.4xlarge:ap-northeast-2a"
# The 4xlarge may still be launched, and it has 16 vCPUs; the G and VT Spot quota is counted in vCPUs.
QUOTA_NEED=16
# The registered On-Demand ceiling, against the list price the Pricing API gives for the region.
# On-Demand has no MaxPrice, so the list price read at the gate is the hourly charge.
ON_DEMAND_CEILING=5.00
# Ordered by preference: the 2xlarge first, because it is the open question, in 2a, where AWS's capacity answer of
# 2026-12-09 said it had some.
ON_DEMAND_CANDIDATES="g7e.2xlarge:ap-northeast-2a g7e.2xlarge:ap-northeast-2b g7e.4xlarge:ap-northeast-2a g7e.4xlarge:ap-northeast-2b"
# Each type's default vCPU, which the On-Demand G and VT quota charges; read with describe-instance-types on 2026-12-09.
declare -A TYPE_VCPU=([g7e.2xlarge]=8 [g7e.4xlarge]=16)
AMI_PARAMETER=/aws/service/eks/optimized-ami/1.35/amazon-linux-2023/x86_64/nvidia/recommended/image_id
AMI_NAME_PATTERN='amazon-eks-node-al2023-x86_64-nvidia-1.35-v*'
STACK=migprobe
PURPOSE=mig-probe
# Seconds: the instance halts itself this long after its first boot.
INSTANCE_DEADLINE_S=1800
# Seconds from the launch request: this script stops waiting, and the sweeper's tag.
WAIT_S=2100
TAG_S=2400
# The credentials must outlast the wait, the termination and the sweeper's tag, with headroom.
CRED_MIN_MINUTES=70
SWEEPER_MIN_RUNS=4
# The AMI's root is 20 GB, which is enough; spot_launch maps /dev/sda1, which on this AMI is a second, unused volume,
# so it is kept at the smallest size worth naming.
VOLUME_GB=20

OUT="${OUT:-hack/mig-probe/runs/$(date -u +%Y%m%dT%H%M%SZ)}"
# The log goes to a file only once this invocation has created its own directory.
# A refusal must not write into a directory an earlier run left, or it would change that run's evidence.
LOG_ON=0
say() { echo "== $*" | { if [ "$LOG_ON" = 1 ]; then tee -a "$OUT/session.log"; else cat; fi; }; }
fail() { echo "PROBE REFUSED: $*" | { if [ "$LOG_ON" = 1 ]; then tee -a "$OUT/session.log"; else cat; fi; } >&2; exit 1; }
spot_say() { say "$@"; }
spot_fail() { fail "$@"; }

# ---------------------------------------------------------------- refusals, before anything is built or bought
for v in INSTANCE_TYPE MAX_SPOT_PRICE ZONE AMI_ID; do
  [ -z "${!v:-}" ] || fail "$v is set, and this probe's value for it is its registration's; unset it"
done
# A probe in a terminal dies with the terminal's scope, and systemd-oomd has killed one before; detached, only the trap
# decides when it ends.
# It comes first so that the detached command can be rehearsed with no confirmation and no AWS call.
[ -n "${INVOCATION_ID:-}" ] || fail "run it detached under systemd-run --user -p KillMode=process (see the header); a terminal's scope can be killed under it"
MARKET="${MIG_MARKET:-spot}"
case "$MARKET" in
  spot) CEILING="$MAX_PRICE_FIXED"; CANDIDATES="$SPOT_CANDIDATES" ;;
  on-demand) CEILING="$ON_DEMAND_CEILING"; CANDIDATES="$ON_DEMAND_CANDIDATES" ;;
  *) fail "MIG_MARKET is '$MARKET'; it is spot or on-demand" ;;
esac
[ "${SESSION_CONFIRM:-}" = yes ] || fail "SESSION_CONFIRM=yes is required: this buys a GPU instance, and only the owner's approval starts one"
[ "${AWS_PROFILE:-}" = "$PROFILE_WANT" ] || fail "AWS_PROFILE is '${AWS_PROFILE:-unset}'; the probe runs only with AWS_PROFILE=$PROFILE_WANT"
for v in AWS_REGION AWS_DEFAULT_REGION; do
  [ -z "${!v:-}" ] || [ "${!v}" = "$REGION" ] || fail "$v is ${!v}; the probe and the termination sweeper are in $REGION"
done
for tool in aws git tar sed awk python3 flock sha256sum; do command -v "$tool" >/dev/null || fail "$tool is not installed"; done
# One probe at a time, whatever its market or unit name: each checks for a live probe instance before it buys, and two
# that check at once both see none.
# The lock is held on an open descriptor until this process exits, so the teardown runs under it too.
LOCK="$HOME/.cache/gpu-platform-mig-probe.lock"
mkdir -p "$(dirname "$LOCK")" && exec 9>>"$LOCK" || fail "cannot open the probe lock $LOCK"
flock -n 9 || fail "another mig probe holds $LOCK; one probe runs at a time, in either market"
# The probe's provenance is a commit, so the files that decide what it does must be that commit's.
# git's own failure is a refusal: outside a repository it prints nothing, and nothing would read as clean.
dirty=$(git status --porcelain -- hack/mig-probe/probe.sh hack/mig-probe/on-instance.sh hack/lib/spot-run.sh hack/lib/lab-env.sh hack/lib/train-session.sh 2>&1) ||
  fail "git could not read the probe's scripts, so their commit cannot be shown: $dirty"
[ -z "$dirty" ] || fail "the probe's scripts differ from the commit; commit them first"
COMMIT=$(git rev-parse --verify HEAD 2>&1) || fail "git could not name the commit: $COMMIT"
[[ "$COMMIT" =~ ^[0-9a-f]{40}$ ]] || fail "git named the commit '$COMMIT'"
[ ! -e "$OUT" ] || fail "$OUT already exists; each probe writes a new directory"
# mkdir without -p on the last component, so two invocations cannot both own one directory.
mkdir -p "$(dirname "$OUT")" && mkdir "$OUT" || fail "cannot create $OUT"
LOG_ON=1

# seal_out replaces identifiers in every file the run directory keeps, then lists the files in SHA256SUMS.
# Every file here may be committed, and an AWS refusal can quote the account in an ARN before any later step runs.
# SHA256SUMS is also what makes hack/check-evidence-identifiers.sh read this directory when it is staged.
# It returns non-zero when any replacement or the manifest fails, and every caller turns that into a failed run.
# The manifest is written even then, so the staged check still reads the directory and refuses what was left.
ACCOUNT=""
seal_out() {
  [ "$LOG_ON" = 1 ] || return 0
  local sums ok=0
  if [ -n "$ACCOUNT" ]; then
    find "$OUT" -type f ! -name SHA256SUMS -exec sed -i -e "s/$ACCOUNT/LAB-ACCOUNT/g" {} + || ok=1
  fi
  # The two patterns that need a boundary on both sides consume the character after a match, so with /g the next id
  # in a tab- or space-separated list would lose its leading boundary.
  # Each is applied once per pass and repeated until it stops matching, so every id gets a fresh boundary.
  find "$OUT" -type f ! -name SHA256SUMS -exec sed -i -E \
    -e 's/arn:aws[a-z-]*:[^[:space:]"'"'"',]*/ARN-REDACTED/g' \
    -e 's/AWSReservedSSO_[A-Za-z0-9_+=,.@-]*/SSO-ROLE-REDACTED/g' \
    -e ':account' -e 's/(^|[^0-9A-Za-z])[0-9]{12}([^0-9A-Za-z]|$)/\1ACCOUNT-REDACTED\2/' -e 't account' \
    -e 's/\b([0-9]{1,3}\.){3}[0-9]{1,3}\b/IPV4-REDACTED/g' \
    -e ':resource' -e 's/(^|[^A-Za-z0-9_-])(i|vpc|subnet|sg|eni|vol|nat|igw|rtb|eipalloc|acl|vpce)-([0-9a-f]{17}|[0-9a-f]{8})([^0-9a-f]|$)/\1\2-redacted\4/' -e 't resource' \
    -e 's#/home/[A-Za-z0-9._-]+#~#g' {} + || ok=1
  if sums=$(set -o pipefail; cd "$OUT" && find . -type f ! -name SHA256SUMS -printf '%P\n' | LC_ALL=C sort | xargs -r -d '\n' sha256sum); then
    printf '%s\n' "$sums" >"$OUT/SHA256SUMS" || ok=1
  else
    ok=1
  fi
  [ "$ok" = 0 ] || echo "EVIDENCE NOT SEALED: a replacement or the manifest failed in $OUT; do not stage it" >&2
  return "$ok"
}
# Until the teardown trap replaces it, an exit still seals what the refusal left, and a failed seal fails the exit.
trap 'seal_out || exit 1' EXIT

# shellcheck source=hack/lib/spot-run.sh
. hack/lib/spot-run.sh
# shellcheck source=hack/lib/train-session.sh
. hack/lib/train-session.sh

# spot_account refuses environment credentials and any account but the lab's.
# A refusal here names the account it saw and the one it wanted; seal_out replaces both before the directory is kept.
ACCOUNT=$(spot_account 2>"$OUT/account-error.txt") || { ACCOUNT=""; fail "the account check refused: $(cat "$OUT/account-error.txt")"; }
say "the g7e MIG probe ($MARKET, ceiling \$$CEILING/h) from $COMMIT into $OUT"

AMI=$(spot_resolve_ami "$REGION" "$AMI_PARAMETER" 2>&1) || fail "could not resolve $AMI_PARAMETER: $AMI"
[[ "$AMI" =~ ^ami-[0-9a-f]{8,17}$ ]] || fail "$AMI_PARAMETER resolved to '$AMI'"
ami_name=$(aws ec2 describe-images --region "$REGION" --image-ids "$AMI" --query 'Images[0].[Name,State]' --output text 2>&1) ||
  fail "could not describe $AMI: $ami_name"
# shellcheck disable=SC2254
case "$ami_name" in
  $AMI_NAME_PATTERN*available) ;;
  *) fail "$AMI is '$ami_name', not an available EKS 1.35 AL2023 NVIDIA AMI" ;;
esac
say "AMI $AMI: $ami_name"

LAUNCHABLE=""
# The Spot gate is left unindented inside this branch, so it stays the lines the first approved run executed.
# The one change since is the type loop, which now walks the types in the order the candidates name them.
if [ "$MARKET" = spot ]; then
# The price gate, per type and zone, in the registered order; a candidate passes only when it is offered and at or
# under the ceiling.
: >"$OUT/spot-prices.txt"
for type in $(for c in $CANDIDATES; do echo "${c%%:*}"; done | awk '!seen[$0]++'); do
  offered=$(spot_zones_offering "$REGION" "$type" 2>&1) || fail "could not read where $type is offered: $offered"
  prices=$(aws ec2 describe-spot-price-history --region "$REGION" --instance-types "$type" \
    --product-descriptions "Linux/UNIX" --start-time "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --query 'SpotPriceHistory[].[AvailabilityZone,SpotPrice]' --output text 2>&1) || fail "could not read the $type Spot price: $prices"
  awk -v t="$type" 'NF == 2 {print t, $1, $2}' <<<"$prices" >>"$OUT/spot-prices.txt"
  for c in $CANDIDATES; do
    [ "${c%%:*}" = "$type" ] || continue
    zone="${c#*:}"
    grep -qw -- "$zone" <<<"$offered" || continue
    awk -v z="$zone" -v cap="$MAX_PRICE_FIXED" '$1 == z && $2 + 0 > 0 && $2 + 0 <= cap + 0 {found = 1} END {exit !found}' <<<"$prices" &&
      LAUNCHABLE="$LAUNCHABLE $c"
  done
done
LAUNCHABLE="${LAUNCHABLE# }"
[ -n "$LAUNCHABLE" ] || fail "no g7e candidate is offered at or under \$$MAX_PRICE_FIXED/h: $(paste -sd';' "$OUT/spot-prices.txt")"
say "under \$$MAX_PRICE_FIXED/h, in order: $LAUNCHABLE ($(paste -sd';' "$OUT/spot-prices.txt"))"

quota=$(aws service-quotas get-service-quota --region "$REGION" --service-code ec2 --quota-code L-3819A6DF \
  --query 'Quota.Value' --output text 2>&1) || fail "could not read the G and VT Spot quota: $quota"
awk -v q="$quota" -v n="$QUOTA_NEED" 'BEGIN {exit !(q + 0 >= n)}' || fail "the G and VT Spot quota is $quota vCPU and a g7e.4xlarge needs $QUOTA_NEED"
else
  # One price and one quota answer per type, because neither varies by zone; a type passes only when both do.
  # The quota is the headroom beside every G and VT On-Demand instance running now, as the training session reads it.
  : >"$OUT/on-demand-gates.txt"
  for type in $(for c in $CANDIDATES; do echo "${c%%:*}"; done | awk '!seen[$0]++'); do
    if ! gate_line=$(train_price_gate "$REGION" "$type" "$CEILING"); then
      printf '%s refused: %s\n' "$type" "$gate_line" >>"$OUT/on-demand-gates.txt"
      continue
    fi
    if ! quota_line=$(train_quota_gate "$REGION" "${TYPE_VCPU[$type]}"); then
      printf '%s refused: %s\n' "$type" "$quota_line" >>"$OUT/on-demand-gates.txt"
      continue
    fi
    printf '%s: %s; %s\n' "$type" "$gate_line" "$quota_line" >>"$OUT/on-demand-gates.txt"
    offered=$(spot_zones_offering "$REGION" "$type" 2>&1) || fail "could not read where $type is offered: $offered"
    for c in $CANDIDATES; do
      if [ "${c%%:*}" = "$type" ] && grep -qw -- "${c#*:}" <<<"$offered"; then LAUNCHABLE="$LAUNCHABLE $c"; fi
    done
  done
  # The types were walked in order, so the candidates are put back in the registered order here.
  ordered=""
  for c in $CANDIDATES; do [[ " $LAUNCHABLE " == *" $c "* ]] && ordered="$ordered $c"; done
  LAUNCHABLE="${ordered# }"
  [ -n "$LAUNCHABLE" ] || fail "no g7e candidate passes the On-Demand gates: $(paste -sd';' "$OUT/on-demand-gates.txt")"
  say "On-Demand under \$$CEILING/h with quota headroom, in order: $LAUNCHABLE ($(paste -sd';' "$OUT/on-demand-gates.txt"))"
fi

# The sweeper is the kill that needs neither the instance nor this laptop, so it is read before anything is bought.
sw_state=$(aws lambda get-function --region "$REGION" --function-name gpu-platform-study-sweeper \
  --query 'Configuration.State' --output text 2>&1) || fail "the termination sweeper could not be read: $sw_state"
[ "$sw_state" = Active ] || fail "the termination sweeper is $sw_state, not Active"
sw_rule=$(aws events describe-rule --region "$REGION" --name gpu-platform-study-sweeper \
  --query '[State,ScheduleExpression]' --output text 2>&1) || fail "the sweeper's rule could not be read: $sw_rule"
[ "$(tr -s '[:space:]' ' ' <<<"$sw_rule" | sed 's/ $//')" = "ENABLED rate(5 minutes)" ] || fail "the sweeper's rule is '$sw_rule', not ENABLED rate(5 minutes)"
sw_metric() {
  aws cloudwatch get-metric-statistics --region "$REGION" --namespace AWS/Lambda --metric-name "$1" \
    --dimensions Name=FunctionName,Value=gpu-platform-study-sweeper \
    --start-time "$(date -u -d '-30 min' +%Y-%m-%dT%H:%M:%SZ)" --end-time "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --period 1800 --statistics Sum --query 'Datapoints[0].Sum' --output text
}
sw_runs=$(sw_metric Invocations 2>&1) || fail "the sweeper's invocations could not be read: $sw_runs"
sw_errors=$(sw_metric Errors 2>&1) || fail "the sweeper's errors could not be read: $sw_errors"
# "None" is no datapoint: for invocations that is a sweeper not seen running, and for errors it is zero.
awk -v r="$sw_runs" -v e="$sw_errors" -v least="$SWEEPER_MIN_RUNS" \
  'BEGIN {exit !(r != "None" && r + 0 >= least && (e == "None" || e + 0 == 0))}' ||
  fail "the sweeper ran $sw_runs time(s) with $sw_errors error(s) in the last 30 minutes; at least $SWEEPER_MIN_RUNS clean runs are required"
say "the termination sweeper: Active, ENABLED rate(5 minutes), $sw_runs run(s) in the last 30 minutes"

cred_exp=$(aws configure export-credentials --format process 2>/dev/null | sed -n 's/.*"Expiration": *"\([^"]*\)".*/\1/p' | head -1)
[ -n "$cred_exp" ] || fail "the CLI could not export the active credential's expiry, so it cannot be shown to outlast the probe"
cred_left=$(( ($(date -u -d "$cred_exp" +%s) - $(date +%s)) / 60 ))
[ "$cred_left" -ge "$CRED_MIN_MINUTES" ] || fail "the credentials expire in $cred_left minutes and the probe needs $CRED_MIN_MINUTES. Re-authenticate first"
say "credentials expire in $cred_left minutes"

live=$(aws ec2 describe-instances --region "$REGION" --filters "Name=tag:purpose,Values=$PURPOSE" \
  "Name=instance-state-name,Values=pending,running,shutting-down,stopping,stopped" \
  --query 'Reservations[].Instances[].InstanceId' --output text 2>&1) || fail "could not list earlier probe instances: $live"
[ -z "$live" ] || fail "an earlier probe instance is still live ($live); end it before probing again"

# ---------------------------------------------------------------- what the instance runs
RUN_NONCE=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
# The S3 prefix is sourced as shell on the instance, so it is built from characters that cannot be code, never from OUT.
RUN_ID="$(date -u +%Y%m%dT%H%M%SZ)-$RUN_NONCE"
[[ "$RUN_ID" =~ ^[0-9A-Za-z-]+$ ]] || fail "the run id '$RUN_ID' is not safe to source on the instance"
# The bucket name carries the account id, so the cleanup replaces it in every file this directory keeps.
BUCKET="$STACK-$ACCOUNT"
UD="$OUT/user-data.sh"
{
  echo '#!/bin/bash'
  echo '# The first backstop, armed before anything else can fail; the probe re-arms it on every boot from the first.'
  echo "shutdown -h +$(( INSTANCE_DEADLINE_S / 60 ))"
  echo 'mkdir -p /var/lib/migprobe /opt/migprobe'
  echo "cat >/var/lib/migprobe/env <<'MIGPROBE_ENV'"
  printf 'BUCKET=%s\nPREFIX=%s\nDEADLINE_SECONDS=%s\n' "$BUCKET" "$RUN_ID" "$INSTANCE_DEADLINE_S"
  echo 'MIGPROBE_ENV'
  echo "cat >/opt/migprobe/run.sh <<'MIGPROBE_SCRIPT'"
  cat hack/mig-probe/on-instance.sh
  echo 'MIGPROBE_SCRIPT'
  echo 'chmod 0755 /opt/migprobe/run.sh'
  # A unit rather than the user-data itself, because cloud-init runs user-data once and the probe may need a reboot.
  cat <<'UNIT'
cat >/etc/systemd/system/migprobe.service <<'MIGPROBE_UNIT'
[Unit]
Description=g7e MIG probe
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStart=/opt/migprobe/run.sh
[Install]
WantedBy=multi-user.target
MIGPROBE_UNIT
systemctl daemon-reload
systemctl enable migprobe.service
systemctl start --no-block migprobe.service
UNIT
} >"$UD"
[ "$(head -c 2 "$UD")" = '#!' ] || fail "the user-data does not begin with a shebang, so cloud-init would not run it"
bash -n "$UD" || fail "the user-data does not parse"
[ "$(wc -c <"$UD")" -lt 16384 ] || fail "the user-data is $(wc -c <"$UD") bytes, over EC2's 16 KB limit"
{
  echo "commit=$COMMIT"
  echo "ami_id=$AMI"
  echo "ami_name=${ami_name%%[[:space:]]*}"
  echo "market=$MARKET"
  echo "ceiling=$CEILING"
  echo "candidates=$LAUNCHABLE"
  echo "run_nonce=$RUN_NONCE"
} >"$OUT/provenance.txt"

# ---------------------------------------------------------------- the purchase
IID=""
SG=""
LAUNCH_UNCERTAIN=""
LAUNCH_UNCERTAIN_SUBNET=""
# The evidence download's directory, removed by the teardown so an interrupted download leaves no raw archive.
FETCH=""
cleanup_ran=0
cleanup() {
  [ "$cleanup_ran" = 1 ] && return 0
  cleanup_ran=1
  local bad=0 state others i rec="" reconciled="" id
  if [ -n "$LAUNCH_UNCERTAIN" ]; then
    # A launch whose answer was lost may have created an instance this script never learned the id of.
    # What the reconciliation found is kept, so the receipt below cannot say nothing was launched when it was.
    rec=$(spot_reconcile_token "$REGION" "$LAUNCH_UNCERTAIN" "$LAUNCH_UNCERTAIN_SUBNET" 6 2>&1) || bad=1
    printf 'reconciling launch token %s: %s\n' "$LAUNCH_UNCERTAIN" "$(tr '\n' ' ' <<<"$rec")" >>"$OUT/termination.txt"
    reconciled=$(grep -oE 'the lost launch created i-[0-9A-Za-z]+' <<<"$rec" | awk '{print $NF}')
  fi
  if [ -n "$IID" ]; then
    spot_terminate "$REGION" "$IID" || bad=1
  fi
  for id in $IID $reconciled; do
    # The termination is believed from a direct query, not from the call that asked for it.
    state=$(aws ec2 describe-instances --region "$REGION" --instance-ids "$id" \
      --query 'Reservations[0].Instances[0].State.Name' --output text 2>&1) || state="unreadable: $state"
    echo "$id state=$state" >>"$OUT/termination.txt"
    [ "$state" = terminated ] || bad=1
  done
  if [ -z "$IID$reconciled" ]; then
    if [ -n "$LAUNCH_UNCERTAIN" ]; then
      echo "the launch under token $LAUNCH_UNCERTAIN is unresolved: no instance was found, which does not show that none exists" >>"$OUT/termination.txt"
      bad=1
    else
      echo "no instance was launched by this probe" >>"$OUT/termination.txt"
    fi
  fi
  others=$(aws ec2 describe-instances --region "$REGION" --filters "Name=tag:purpose,Values=$PURPOSE" \
    "Name=instance-state-name,Values=pending,running,shutting-down,stopping,stopped" \
    --query 'Reservations[].Instances[].InstanceId' --output text 2>&1) || { others="unreadable: $others"; bad=1; }
  echo "live instances tagged purpose=$PURPOSE: ${others:-none}" >>"$OUT/termination.txt"
  [ -z "$others" ] || bad=1
  # The group goes once nothing uses it, and an instance still shutting down holds it for a while.
  if [ -n "$SG" ]; then
    for i in 1 2 3 4 5 6; do
      aws ec2 delete-security-group --region "$REGION" --group-id "$SG" >>"$OUT/cleanup.txt" 2>&1 && { SG=""; break; }
      sleep 10
    done
    [ -z "$SG" ] || echo "the security group $SG could not be deleted; it costs nothing, delete it by hand" >>"$OUT/termination.txt"
  fi
  if [ "$bad" = 0 ]; then
    say "teardown verified: $(paste -sd';' "$OUT/termination.txt")"
  else
    echo "TERMINATION UNCONFIRMED -- check by hand: aws ec2 describe-instances --region $REGION --filters Name=tag:purpose,Values=$PURPOSE" |
      tee -a "$OUT/termination.txt" >&2
  fi
  [ -z "$FETCH" ] || rm -rf "$FETCH"
  # Sealed last, so the lines above are redacted and listed with everything else.
  seal_out || bad=1
  [ "$bad" = 0 ] || exit 1
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

spot_ensure_bucket "$BUCKET" "$REGION" 7 "$ACCOUNT" 2>>"$OUT/setup-errors.txt" || fail "could not prepare the results bucket"
spot_ensure_profile "$STACK" \
  "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Action\":[\"s3:PutObject\"],\"Resource\":\"arn:aws:s3:::$BUCKET/*\"}]}" \
  20 2>>"$OUT/setup-errors.txt" || fail "could not prepare the instance profile $STACK"
# The default group in gpu-lab admits all TCP from anywhere, and the instance has a public IP, so it gets a group that
# admits nothing; it needs only to reach S3 out.
VPC=$(aws ec2 describe-vpcs --region "$REGION" --filters Name=is-default,Values=true --query 'Vpcs[0].VpcId' --output text 2>&1)
[[ "$VPC" =~ ^vpc- ]] || fail "could not find the default VPC: $VPC"
SG=$(aws ec2 create-security-group --region "$REGION" --vpc-id "$VPC" --group-name "$STACK-$RUN_NONCE" \
  --description "g7e mig probe $RUN_NONCE, no ingress" \
  --tag-specifications "ResourceType=security-group,Tags=[{Key=purpose,Value=$PURPOSE},{Key=run,Value=$RUN_NONCE}]" \
  --query GroupId --output text 2>&1) || { SG=""; fail "could not create the probe's security group"; }
[[ "$SG" =~ ^sg- ]] || { SG=""; fail "the security group's id is '$SG'"; }

request_epoch=$(date +%s)
TAGS=$(spot_tags_with_deadline "ResourceType=instance,Tags=[{Key=Name,Value=$STACK},{Key=purpose,Value=$PURPOSE},{Key=run,Value=$RUN_NONCE}]" "$TAG_S")
say "launching $MARKET under \$$CEILING/h, sweeper deadline $(sed -n 's/.*study-deadline,Value=\([^}]*\).*/\1/p' <<<"$TAGS") -- the instance bills from here"
for c in $LAUNCHABLE; do
  type="${c%%:*}"; zone="${c#*:}"
  SUBNET=$(spot_subnet_in_zone "$REGION" "$zone") || continue
  token="migprobe-$RUN_NONCE-$type-$zone"
  LAUNCH_UNCERTAIN="$token"; LAUNCH_UNCERTAIN_SUBNET="$SUBNET"
  IID=$(spot_launch "$REGION" "$AMI" "$type" "$SUBNET" "$STACK" "$MAX_PRICE_FIXED" "$VOLUME_GB" \
    "$UD" "$TAGS" "$token" "$SG" "" "" "" "$MARKET" 2>"$OUT/launch-error.txt") || IID=""
  cat "$OUT/launch-error.txt" >>"$OUT/launch-errors.txt"
  if [ -n "$IID" ] && [ "$IID" != None ]; then LAUNCH_UNCERTAIN=""; break; fi
  IID=""
  # Only a capacity answer moves on; any other refusal is a reason to stop, not to try a dearer candidate.
  # MaxSpotInstanceCountExceeded is the account's Spot quota, not the zone's capacity, so it stops the probe as well.
  if grep -qiE 'InsufficientInstanceCapacity|capacity-not-available' "$OUT/launch-error.txt"; then
    LAUNCH_UNCERTAIN=""; continue
  fi
  # A quota refusal is EC2's answer that nothing was launched, so there is no lost launch to reconcile.
  grep -qi 'MaxSpotInstanceCountExceeded' "$OUT/launch-error.txt" && LAUNCH_UNCERTAIN=""
  fail "the launch of $type in $zone was refused for a reason that is not capacity; see $OUT/launch-errors.txt"
done
rm -f "$OUT/launch-error.txt"
[ -n "$IID" ] || fail "no candidate had capacity; nothing was launched"
echo "$IID $type $zone" >"$OUT/instance.txt"
# The verdict carries the type, because a 2xlarge and a 4xlarge answer different questions.
MEASURED_TYPE="$type"
say "launched $IID ($type in $zone)"

# ---------------------------------------------------------------- the wait, and the end
# Two ways out for the answer: the evidence in S3, or the probe's own lines on the serial console when no upload came.
deadline=$(( request_epoch + WAIT_S ))
ended=""
# read_console adds the probe's own lines from the latest console window to the kept copy, each line once.
# --latest is a window that moves, so one read can hold the verdict and the next only DONE.
# The kept copy is the union of every window, so neither signal is lost when a later window no longer shows it.
read_console() {
  # A serial console ends its lines with CR LF, and a kept CR would make every exact match below miss.
  aws ec2 get-console-output --region "$REGION" --instance-id "$IID" --latest --query Output --output text 2>/dev/null |
    tr -d '\r' | grep -a '^MIGPROBE|' >"$OUT/console.new" || true
  if [ -s "$OUT/console.new" ]; then
    { [ ! -e "$OUT/console-migprobe.txt" ] || cat "$OUT/console-migprobe.txt"; cat "$OUT/console.new"; } |
      awk '!seen[$0]++' >"$OUT/console.merged" &&
      mv "$OUT/console.merged" "$OUT/console-migprobe.txt"
  fi
  rm -f "$OUT/console.new" "$OUT/console.merged"
}
for _ in $(seq 1 200); do
  [ "$(date +%s)" -lt "$deadline" ] || { ended="the wait reached its ${WAIT_S}s deadline"; break; }
  if aws s3api head-object --bucket "$BUCKET" --key "$RUN_ID/DONE" >/dev/null 2>&1; then ended="the marker arrived"; break; fi
  read_console
  if grep -qx 'MIGPROBE|DONE' "$OUT/console-migprobe.txt" 2>/dev/null; then ended="the console says done"; break; fi
  state=$(spot_instance_state "$REGION" "$IID")
  case "$state" in terminated|shutting-down) ended="the instance is $state"; break ;; esac
  sleep 20
done
say "the wait ended: ${ended:-its attempts ran out}"
# The archive is fetched outside the run directory and only its unpacked files are kept.
# seal_out cannot read inside a compressed archive, so a kept one would carry whatever the instance's logs named.
FETCH=$(mktemp -d) || fail "cannot make a directory for the evidence download"
unpacked=0
if aws s3 cp --only-show-errors "s3://$BUCKET/$RUN_ID/evidence.tgz" "$FETCH/evidence.tgz" 2>>"$OUT/download-errors.txt"; then
  if mkdir -p "$OUT/instance" && tar -xzf "$FETCH/evidence.tgz" -C "$OUT/instance" 2>>"$OUT/download-errors.txt"; then
    unpacked=1
  else
    echo "the evidence did not unpack" >>"$OUT/download-errors.txt"
  fi
fi
rm -rf "$FETCH"; FETCH=""
# The upload is the source only when it unpacked whole and its verdict is one of the three.
# A truncated archive can leave a verdict.txt behind before tar reports the failure, and a cut line is not a verdict.
up_verdict=""
[ "$unpacked" = 1 ] && up_verdict=$(sed -n 's/^verdict=//p' "$OUT/instance/evidence/verdict.txt" 2>/dev/null | head -1)
case "$up_verdict" in MIG_OK|MIG_REFUSED|INCONCLUSIVE) ;; *) up_verdict="" ;; esac
# The marker can end the wait before the console was read at all, so with no usable uploaded verdict it is read once more.
[ -n "$up_verdict" ] || read_console

if [ -n "$up_verdict" ]; then
  verdict="$up_verdict"; detail=$(sed -n 's/^detail=//p' "$OUT/instance/evidence/verdict.txt")
  source_of="the uploaded evidence"
elif grep -q '^MIGPROBE|verdict|' "$OUT/console-migprobe.txt" 2>/dev/null; then
  line=$(grep '^MIGPROBE|verdict|' "$OUT/console-migprobe.txt" | tail -1)
  verdict=$(cut -d'|' -f3 <<<"$line"); detail=$(cut -d'|' -f4- <<<"$line")
  source_of="the serial console only"
else
  verdict=INCONCLUSIVE; detail="no verdict came back (${ended:-the wait ran out})"; source_of="this script"
fi
case "$verdict" in MIG_OK|MIG_REFUSED|INCONCLUSIVE) ;; *) detail="unrecognised verdict '$verdict': $detail"; verdict=INCONCLUSIVE ;; esac
printf 'verdict=%s\ninstance_type=%s\ndetail=%s\nsource=%s\n' "$verdict" "$MEASURED_TYPE" "$detail" "$source_of" | tee "$OUT/verdict.txt"
say "the verdict is in $OUT/verdict.txt; the instance's steps are in $OUT/instance/evidence"
