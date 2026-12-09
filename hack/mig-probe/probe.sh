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
# Can MIG be enabled on an RTX PRO 6000 Blackwell Server Edition in a g7e.2xlarge or g7e.4xlarge, under the driver of
# the EKS AL2023 NVIDIA AMI?
# AWS documents MIG only for g7e.48xlarge, so the answer is a measurement, not a lookup.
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
# Ordered by preference: the cheaper 4xlarge zone first, and the 2xlarge only when no 4xlarge passes or has capacity.
SPOT_CANDIDATES="g7e.4xlarge:ap-northeast-2b g7e.4xlarge:ap-northeast-2a g7e.2xlarge:ap-northeast-2b g7e.2xlarge:ap-northeast-2a"
# A g7e.4xlarge has 16 vCPUs, and the G and VT Spot quota is counted in vCPUs.
QUOTA_NEED=16
# The registered On-Demand ceiling, against the list price the Pricing API gives for the region.
# On-Demand has no MaxPrice, so the list price read at the gate is the hourly charge.
ON_DEMAND_CEILING=5.00
# Ordered by preference: the cheaper 2xlarge first, in 2a, where AWS's capacity answer of 2026-12-09 said it had some.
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
say() { echo "== $*" | { if [ -d "$OUT" ]; then tee -a "$OUT/session.log"; else cat; fi; }; }
fail() { echo "PROBE REFUSED: $*" | { if [ -d "$OUT" ]; then tee -a "$OUT/session.log"; else cat; fi; } >&2; exit 1; }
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
for tool in aws git tar sed awk python3; do command -v "$tool" >/dev/null || fail "$tool is not installed"; done
# The probe's provenance is a commit, so the files that decide what it does must be that commit's.
[ -z "$(git status --porcelain -- hack/mig-probe/probe.sh hack/mig-probe/on-instance.sh hack/lib/spot-run.sh hack/lib/train-session.sh)" ] ||
  fail "the probe's scripts differ from the commit; commit them first"
COMMIT=$(git rev-parse HEAD)
[ ! -e "$OUT" ] || fail "$OUT already exists; each probe writes a new directory"
mkdir -p "$OUT" || fail "cannot create $OUT"

# shellcheck source=hack/lib/spot-run.sh
. hack/lib/spot-run.sh
# shellcheck source=hack/lib/train-session.sh
. hack/lib/train-session.sh

# spot_account refuses environment credentials and any account but the lab's.
ACCOUNT=$(spot_account 2>"$OUT/account-error.txt") || fail "the account check refused: $(cat "$OUT/account-error.txt")"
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
# The Spot gate is left unindented inside this branch, so its lines are the ones the first approved run executed.
if [ "$MARKET" = spot ]; then
# The price gate, per type and zone, in the registered order; a candidate passes only when it is offered and at or
# under the ceiling.
: >"$OUT/spot-prices.txt"
for type in g7e.4xlarge g7e.2xlarge; do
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
RUN_ID="$(basename "$OUT")-$RUN_NONCE"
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
cleanup_ran=0
cleanup() {
  [ "$cleanup_ran" = 1 ] && return 0
  cleanup_ran=1
  local bad=0 state others i
  if [ -n "$LAUNCH_UNCERTAIN" ]; then
    spot_reconcile_token "$REGION" "$LAUNCH_UNCERTAIN" "$LAUNCH_UNCERTAIN_SUBNET" 6 || bad=1
  fi
  if [ -n "$IID" ]; then
    spot_terminate "$REGION" "$IID" || bad=1
    # The termination is believed from a direct query, not from the call that asked for it.
    state=$(aws ec2 describe-instances --region "$REGION" --instance-ids "$IID" \
      --query 'Reservations[0].Instances[0].State.Name' --output text 2>&1) || state="unreadable: $state"
    echo "$IID state=$state" >>"$OUT/termination.txt"
    [ "$state" = terminated ] || bad=1
  else
    echo "no instance was launched by this probe" >>"$OUT/termination.txt"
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
  # Every file this directory holds may be committed, so the account id and any IPv4 address are replaced in all of them.
  find "$OUT" -type f ! -name '*.tgz' -exec sed -i -e "s/$ACCOUNT/LAB-ACCOUNT/g" \
    -e 's/\b\([0-9]\{1,3\}\.\)\{3\}[0-9]\{1,3\}\b/IPV4-REDACTED/g' {} + 2>/dev/null
  if [ "$bad" = 0 ]; then
    say "teardown verified: $(paste -sd';' "$OUT/termination.txt")"
  else
    echo "TERMINATION UNCONFIRMED -- check by hand: aws ec2 describe-instances --region $REGION --filters Name=tag:purpose,Values=$PURPOSE" |
      tee -a "$OUT/termination.txt" >&2
    exit 1
  fi
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

spot_ensure_bucket "$BUCKET" "$REGION" 7 2>>"$OUT/setup-errors.txt" || fail "could not prepare the results bucket"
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
  if grep -qiE 'InsufficientInstanceCapacity|capacity-not-available|MaxSpotInstanceCountExceeded' "$OUT/launch-error.txt"; then
    LAUNCH_UNCERTAIN=""; continue
  fi
  fail "the launch of $type in $zone was refused for a reason that is not capacity; see $OUT/launch-errors.txt"
done
rm -f "$OUT/launch-error.txt"
[ -n "$IID" ] || fail "no candidate had capacity; nothing was launched"
echo "$IID $type $zone" >"$OUT/instance.txt"
say "launched $IID ($type in $zone)"

# ---------------------------------------------------------------- the wait, and the end
# Two ways out for the answer: the evidence in S3, or the probe's own lines on the serial console when no upload came.
deadline=$(( request_epoch + WAIT_S ))
ended=""
for _ in $(seq 1 200); do
  [ "$(date +%s)" -lt "$deadline" ] || { ended="the wait reached its ${WAIT_S}s deadline"; break; }
  if aws s3api head-object --bucket "$BUCKET" --key "$RUN_ID/DONE" >/dev/null 2>&1; then ended="the marker arrived"; break; fi
  # A serial console ends its lines with CR LF, and a kept CR would make every exact match below miss.
  aws ec2 get-console-output --region "$REGION" --instance-id "$IID" --latest --query Output --output text 2>/dev/null |
    tr -d '\r' | grep -a '^MIGPROBE|' >"$OUT/console.new" || true
  [ -s "$OUT/console.new" ] && mv "$OUT/console.new" "$OUT/console-migprobe.txt"
  if grep -qx 'MIGPROBE|DONE' "$OUT/console-migprobe.txt" 2>/dev/null; then ended="the console says done"; break; fi
  state=$(spot_instance_state "$REGION" "$IID")
  case "$state" in terminated|shutting-down) ended="the instance is $state"; break ;; esac
  sleep 20
done
rm -f "$OUT/console.new"
say "the wait ended: ${ended:-its attempts ran out}"
if aws s3 cp --only-show-errors "s3://$BUCKET/$RUN_ID/evidence.tgz" "$OUT/evidence.tgz" 2>>"$OUT/download-errors.txt"; then
  mkdir -p "$OUT/instance" && tar -xzf "$OUT/evidence.tgz" -C "$OUT/instance" || echo "the evidence did not unpack" >>"$OUT/download-errors.txt"
fi

if [ -s "$OUT/instance/evidence/verdict.txt" ]; then
  verdict=$(sed -n 's/^verdict=//p' "$OUT/instance/evidence/verdict.txt"); detail=$(sed -n 's/^detail=//p' "$OUT/instance/evidence/verdict.txt")
  source_of="the uploaded evidence"
elif grep -q '^MIGPROBE|verdict|' "$OUT/console-migprobe.txt" 2>/dev/null; then
  line=$(grep '^MIGPROBE|verdict|' "$OUT/console-migprobe.txt" | tail -1)
  verdict=$(cut -d'|' -f3 <<<"$line"); detail=$(cut -d'|' -f4- <<<"$line")
  source_of="the serial console only"
else
  verdict=INCONCLUSIVE; detail="no verdict came back (${ended:-the wait ran out})"; source_of="this script"
fi
case "$verdict" in MIG_OK|MIG_REFUSED|INCONCLUSIVE) ;; *) detail="unrecognised verdict '$verdict': $detail"; verdict=INCONCLUSIVE ;; esac
printf 'verdict=%s\ndetail=%s\nsource=%s\n' "$verdict" "$detail" "$source_of" | tee "$OUT/verdict.txt"
say "the verdict is in $OUT/verdict.txt; the instance's steps are in $OUT/instance/evidence"
