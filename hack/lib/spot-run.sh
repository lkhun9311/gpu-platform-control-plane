#!/usr/bin/env bash
#
# EC2 Spot lifecycle for a single-instance measurement run.
#
# WHY THIS IS A LIBRARY
#
# hack/m5b-scheduler-microtest.sh uses this today and the price-of-protection runner will need the same
# scaffolding: a results bucket that expires, an instance profile, a GPU AMI, a default public subnet in a
# zone that actually offers the instance type, a Spot launch that survives "no capacity right now",
# completion polling, and teardown. That is about 150 lines, and the alternative to sharing them is a
# second copy written from memory of the first.
#
# This repository has already paid twice for a hand-kept list drifting into copies: one paid run answered
# a quarter of every replay with 401, the next answered its probe tenants with 403. Cost controls, IAM and
# teardown are exactly the invariants that should have one implementation.
#
# WHAT IS NOT HERE
#
# The experiment. User-data construction, what the instance does, which artifacts count as a complete
# result, and the run directory's layout all belong to the caller. A library that reached into those would
# be a second runner wearing a library's name.
#
# RULES THIS FILE FOLLOWS, AND WHY
#
#   * It never calls `set`. Shell options belong to the entrypoint: hack/m5b-scheduler-microtest.sh runs
#     under `set -euo pipefail` and hack/m5b-arms.sh deliberately does not, checking failures explicitly
#     instead. A library that set either would silently change the other's error handling.
#   * It never runs `cd`, and it uses ${BASH_SOURCE[0]} only to locate itself. Inside a sourced file $0 is
#     still the entrypoint, so `cd "$(dirname "$0")/.."` here would move to a valid but wrong directory
#     without saying so.
#   * It installs no traps. Traps do not stack -- the last one for a signal replaces the earlier one -- so a
#     library trap would silently discard the caller's cleanup or be discarded by it. Terminating an
#     instance is offered as a function and armed by whoever owns the instance id.
#   * Every function takes explicit arguments and declares its temporaries `local`. The version of this code
#     that lived inline had a launch helper capturing a mutable global SUBNET, which is a data dependency
#     nothing declares.
#   * No parameter has a default. A default that every caller overrides is dead code that looks like a
#     safety net: changing the library's 20-second IAM propagation wait or its 30-second poll interval
#     moved nothing, and the characterization harness correctly reported no change, which is the worst way
#     to learn a value is not the one in use. Every number is at a call site where it can be read.
#   * stdout carries return data only. Diagnostics go to stderr, because a stray echo inside a function
#     whose output is captured corrupts the value while still passing a non-empty check.
#
# Callers are expected to provide `spot_say` and `spot_fail` or accept the defaults below.

# Defaults, defined only if the caller has not. A caller with its own say/fail keeps them.
if ! declare -F spot_say >/dev/null 2>&1; then
  spot_say() { printf '== %s\n' "$*" >&2; }
fi
if ! declare -F spot_fail >/dev/null 2>&1; then
  spot_fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
fi

# The one Region the termination sweeper watches.
#
# A constant, not a parameter: a value a caller could pass is a value a caller could pass wrong, and it exists to refuse
# exactly that (gpt-6-astra's review of 116092ef, r5 findings 4 and 8).
SPOT_SWEEPER_REGION=ap-northeast-2

# The one account every paid runner launches in is read by spot_account from hack/lib/lab-env.sh.
# It cannot be a constant here because this repository is public.
# It is still never taken from the sts call it is compared with, so a wrong value refuses rather than adopts.
# lab-env.sh is loaded by spot_account when it is first needed, not here.
# Fixtures copy this file alone, and loading it eagerly broke every helper in them, the ones that never read the account included.
# Its directory is kept now, so a caller that changes directory before the first spot_account still finds it.
SPOT_RUN_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SPOT_LAB_ACCOUNT=""

# spot_account echoes the account id of the current credentials, and fails unless it is the lab account.
#
# No --region: the call is global, and adding one would be a change to what the runner does dressed up as
# a refactor. The characterization goldens record the exact argv, which is how that would have been caught.
#
# A profile name is not an account: credentials in the environment take precedence over AWS_PROFILE, so a shell left
# holding another account's keys would launch there, outside the sweeper's reach; those are refused outright.
spot_account() {
  local v acct
  for v in AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN; do
    if [ -n "${!v:-}" ]; then
      printf '%s is set in the environment, and environment credentials take precedence over AWS_PROFILE\n' "$v" >&2
      return 1
    fi
  done
  if ! declare -F lab_env_load >/dev/null; then
    # shellcheck source=hack/lib/lab-env.sh
    . "$SPOT_RUN_LIB_DIR/lab-env.sh" || { printf 'spot_account: could not load hack/lib/lab-env.sh beside spot-run.sh\n' >&2; return 1; }
  fi
  lab_env_load LAB_ACCOUNT || return 1
  SPOT_LAB_ACCOUNT="$LAB_ACCOUNT"
  acct=$(aws sts get-caller-identity --query Account --output text) || return 1
  if [ "$acct" != "$SPOT_LAB_ACCOUNT" ]; then
    printf 'the credentials are for account %s; paid runs launch only in gpu-lab (%s)\n' "$acct" "$SPOT_LAB_ACCOUNT" >&2
    return 1
  fi
  printf '%s' "$acct"
}

# spot_tags_with_deadline TAGS SECONDS: TAGS with a study-deadline SECONDS from now added to its instance tags, or TAGS
# unchanged when it carries one already.
#
# Called once per launch token, beside the token, so the deadline is counted from the launch and not from whatever the
# runner did before it, and every retry under that token sends the same request: a deadline recomputed per retry made
# the retry a different request, which EC2 refuses as IdempotentParameterMismatch (bare codex review of the r5 fixes).
# Runners pass their in-instance backstop plus twenty minutes, so the sweeper is the second line, as it is for the
# runners that set the tag themselves.
spot_tags_with_deadline() {
  local tags="$1" seconds="$2"
  case "$tags" in
    *Key=study-deadline,*) printf '%s' "$tags" ;;
    *']') printf '%s,{Key=study-deadline,Value=%s}]' "${tags%]}" "$(date -u -d "@$(( $(date +%s) + seconds ))" +%Y-%m-%dT%H:%M:%SZ)" ;;
    *) printf '%s' "$tags" ;;
  esac
}

# spot_deadline_refusal REGION TAGS: prints why a launch with these tag specifications would escape the termination
# sweeper and returns 1, or prints nothing.
#
# The sweeper terminates any instance in its Region whose study-deadline tag has passed, and only those; an instance
# launched without the tag, or elsewhere, is reached by nothing once the launcher is gone and its user-data failed
# before arming its own shutdown (gpt-6-astra's review of 116092ef, r5 finding 4).
spot_deadline_refusal() {
  local region="$1" tags="$2" value at
  if [ "$region" != "$SPOT_SWEEPER_REGION" ]; then
    echo "the launch is in $region, and the termination sweeper watches only $SPOT_SWEEPER_REGION"
    return 1
  fi
  value=$(printf '%s' "$tags" | sed -n 's/.*Key=study-deadline,Value=\([^,}]*\).*/\1/p')
  if [ -z "$value" ]; then
    echo "the launch carries no study-deadline tag, so the termination sweeper would never end it"
    return 1
  fi
  # The sweeper reads only a time with a zone, and terminates at once anything else; a deadline already past would
  # end the instance at its first sweep.
  if ! printf '%s' "$value" | grep -qE '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(Z|[+-][0-9]{2}:[0-9]{2})$' ||
    ! at=$(date -u -d "$value" +%s) || [ "$at" -le "$(date +%s)" ]; then
    echo "the launch's study-deadline '$value' is not a zoned ISO-8601 time in the future"
    return 1
  fi
}

# spot_ensure_bucket creates a private, expiring results bucket if it does not exist.
#
# Expiring on purpose: the results are a few kilobytes and interesting for about a week, nothing here is
# worth paying storage for indefinitely, and a bucket that expires cannot become the next thing nobody
# remembers deleting.
#
# The optional fourth argument is the account that must own the bucket; omitted, it is the account of the credentials.
# Every call that can name an expected owner does, so a bucket of the same name in another account is refused by S3
# and is never taken for this run's.
spot_ensure_bucket() {
  local bucket="$1" region="$2" expire_days="$3" owner="${4:-}" caller=""
  if [ -z "$owner" ]; then
    owner=$(aws sts get-caller-identity --query Account --output text) || return 1
    caller=$owner
  fi
  case "$owner" in
    [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]) ;;
    *) printf 'refusing the bucket %s: the account that must own it could not be read\n' "$bucket" >&2; return 1 ;;
  esac
  if aws s3api head-bucket --bucket "$bucket" --expected-bucket-owner "$owner" 2>/dev/null; then
    return 0
  fi
  # A bucket is created in the account of the credentials, whatever owner the caller named.
  # With another account's credentials the create would succeed there, the owner-checked calls after it would fail,
  # and a bucket with no expiry would be left holding the name.
  if [ -z "$caller" ]; then
    caller=$(aws sts get-caller-identity --query Account --output text) || return 1
  fi
  if [ "$caller" != "$owner" ]; then
    printf 'refusing to create the bucket %s: the credentials are for account %s and the bucket must belong to %s\n' "$bucket" "$caller" "$owner" >&2
    return 1
  fi
  spot_say "creating results bucket $bucket"
  # create-bucket takes no expected owner: it fails when the name is held by anyone, which is the refusal wanted here.
  aws s3api create-bucket --bucket "$bucket" --region "$region" \
    --create-bucket-configuration LocationConstraint="$region" >/dev/null || return 1
  aws s3api put-public-access-block --bucket "$bucket" --expected-bucket-owner "$owner" \
    --public-access-block-configuration BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true || return 1
  aws s3api put-bucket-lifecycle-configuration --bucket "$bucket" --expected-bucket-owner "$owner" --lifecycle-configuration \
    "{\"Rules\":[{\"ID\":\"expire\",\"Status\":\"Enabled\",\"Filter\":{\"Prefix\":\"\"},\"Expiration\":{\"Days\":$expire_days}}]}"
}

# spot_credential_minutes_left: the minutes until the credential JSON on stdin expires, as export-credentials prints it.
#
# The JSON comes on stdin and never as an argument, because an argument is readable in the process list.
# On a failure it prints the reason and returns 1, so a caller can refuse with it.
spot_credential_minutes_left() {
  python3 -c '
import datetime, json, sys
try:
    cred = json.load(sys.stdin)
    exp = cred.get("Expiration", "") if isinstance(cred, dict) else None
except ValueError:
    exp = None
if exp is None:
    print("the exported credential is not JSON")
    sys.exit(1)
if not exp:
    print("the exported credential carries no expiry, so it cannot be shown to outlast the session")
    sys.exit(1)
try:
    end = datetime.datetime.fromisoformat(str(exp).replace("Z", "+00:00"))
    left = int((end - datetime.datetime.now(datetime.timezone.utc)).total_seconds() // 60)
except (ValueError, TypeError):
    print("the exported credential carries an expiry that is not a zoned time")
    sys.exit(1)
print(left)'
}

# spot_ensure_profile creates an EC2 instance profile carrying the caller's S3 policy.
#
# The policy is the CALLER'S, because authorization is not shared: the microtest only writes results, while
# a runner that ships a binary to the instance also has to read one back. Passing it in keeps the library
# from having to know which.
spot_ensure_profile() {
  local name="$1" policy="$2" propagation_wait="$3"
  if aws iam get-instance-profile --instance-profile-name "$name" >/dev/null 2>&1; then
    return 0
  fi
  spot_say "creating instance role $name"
  aws iam create-role --role-name "$name" --assume-role-policy-document \
    '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}' >/dev/null || return 1
  aws iam put-role-policy --role-name "$name" --policy-name write-results --policy-document "$policy" || return 1
  aws iam create-instance-profile --instance-profile-name "$name" >/dev/null || return 1
  aws iam add-role-to-instance-profile --instance-profile-name "$name" --role-name "$name" || return 1
  # An instance profile is not usable the moment it is created, and a launch that races it fails with an
  # error naming neither the profile nor the delay.
  spot_say "waiting for the instance profile to propagate"
  sleep "$propagation_wait"
}

# spot_resolve_ami echoes the AMI id an SSM parameter currently points at.
spot_resolve_ami() {
  local region="$1" parameter="$2"
  aws ssm get-parameter --region "$region" --name "$parameter" --query Parameter.Value --output text
}

# spot_zones_offering echoes the availability zones that actually offer an instance type.
#
# Not every zone in a region does, and the first version of this code took Subnets[0], landed in
# ap-northeast-2b, and was refused because g5 is not offered there. AWS will say which zones do, so it is
# asked rather than assumed.
spot_zones_offering() {
  local region="$1" instance_type="$2"
  aws ec2 describe-instance-type-offerings --region "$region" \
    --location-type availability-zone \
    --filters "Name=instance-type,Values=$instance_type" \
    --query 'InstanceTypeOfferings[].Location' --output text
}

# spot_subnet_in_zone echoes the default public subnet of a zone, or nothing.
#
# A DEFAULT subnet, because default subnets assign public IPs and therefore reach the internet through an
# internet gateway rather than a NAT gateway. That is the whole cost argument: inbound is free there, and
# the same 15.6 GB of image and weights crossed a NAT gateway at $0.059/GB in every earlier paid run.
spot_subnet_in_zone() {
  local region="$1" zone="$2" subnet
  subnet=$(aws ec2 describe-subnets --region "$region" \
    --filters Name=default-for-az,Values=true Name=map-public-ip-on-launch,Values=true \
      "Name=availability-zone,Values=$zone" \
    --query 'Subnets[0].SubnetId' --output text 2>/dev/null)
  [ -n "$subnet" ] && [ "$subnet" != "None" ] || return 1
  printf '%s' "$subnet"
}

# spot_launch starts one Spot instance and echoes its id.
#
# Every parameter is explicit rather than read from the caller's environment, because the version of this
# that lived inline captured a mutable SUBNET from its enclosing scope and could therefore launch into a
# zone other than the one its log line named.
# The tenth argument, a client token, is OPTIONAL and the only caller passing one today is
# hack/m5c-gpu-session.sh.
#
# EC2 applies idempotency per client token, and because --subnet-id pins a zone that idempotency is zonal:
# an identical retry in the SAME zone with the SAME token returns the instance that already exists instead
# of launching a second one. That is the protection against the expensive failure -- AWS accepting a launch
# whose response the caller never receives, which is indistinguishable from "nothing was created" and so
# sends the zone loop on to buy a second instance.
#
# Omitted rather than defaulted when absent, because a token this function invented would be a different
# token on every call and would therefore protect nothing, while looking like it did. The three runners that
# do not pass one keep exactly their present behaviour, and their goldens say so.
#
# The optional eleventh argument is a security group id. Omitted, the instance takes the VPC's default group, as every
# runner before hack/slurm-ec2-session.sh did; that session passes its own because its instances talk to each other and
# the default group in gpu-lab admits all TCP from anywhere.
#
# The optional fifteenth argument is the purchase option, "spot" or "on-demand".
# Omitted, it is "spot", so every runner that does not pass it keeps its launch arguments byte for byte.
# "on-demand" sends no market options at all, so max_price is not read; any other value refuses the launch.
spot_launch() {
  local region="$1" ami="$2" instance_type="$3" subnet="$4" profile="$5" \
        max_price="$6" volume_gb="$7" user_data_file="$8" tags="$9" client_token="${10:-}" security_group="${11:-}" \
        cpu_credits="${12:-}" ebs_throughput="${13:-}" ebs_iops="${14:-}" market="${15:-spot}"
  local token_arg=() sg_arg=() credit_arg=() market_arg=() why ebs_extra=""
  # Every runner is meant to refuse without the owner's approval, and five older ones never did.
  # The rule is held here as well, so a runner that forgets its own refusal still cannot reach run-instances.
  if [ "${SESSION_CONFIRM:-}" != yes ]; then
    printf "refusing the launch: SESSION_CONFIRM=yes is required, since only the owner's approval buys an instance\n" >&2
    return 1
  fi
  case "$market" in
    spot) market_arg=(--instance-market-options "{\"MarketType\":\"spot\",\"SpotOptions\":{\"MaxPrice\":\"$max_price\",\"SpotInstanceType\":\"one-time\"}}") ;;
    on-demand) ;;
    *) printf 'refusing the launch: the purchase option is %s, not spot or on-demand\n' "$market" >&2; return 1 ;;
  esac
  # gp3 gives 125 MiB/s and 3,000 IOPS unless more is provisioned, and both are billed by the hour while the volume lives.
  # A caller that provisions more must count it in its own cost cap, so the default stays the free baseline.
  [ -n "$ebs_throughput" ] && ebs_extra="$ebs_extra,\"Throughput\":$ebs_throughput"
  [ -n "$ebs_iops" ] && ebs_extra="$ebs_extra,\"Iops\":$ebs_iops"
  if ! why=$(spot_deadline_refusal "$region" "$tags"); then
    printf 'refusing the launch: %s\n' "$why" >&2
    return 1
  fi
  # The optional twelfth argument sets a burstable instance's credit mode; "standard" keeps a T3 from billing surplus
  # credits beyond its instance price, which Unlimited, T3's default, does.
  [ -n "$cpu_credits" ] && credit_arg=(--credit-specification "CpuCredits=$cpu_credits")
  [ -n "$client_token" ] && token_arg=(--client-token "$client_token")
  [ -n "$security_group" ] && sg_arg=(--security-group-ids "$security_group")
  # ${arr[@]+"${arr[@]}"} rather than "${arr[@]}": callers run under `set -u`, where an empty array is an
  # unbound variable on bash before 4.4. The command stays in one piece rather than being duplicated into a
  # with-token and without-token copy, because a second copy is a second place to forget to fix.
  aws ec2 run-instances --region "$region" \
    --image-id "$ami" --instance-type "$instance_type" --subnet-id "$subnet" \
    --iam-instance-profile "Name=$profile" \
    --instance-initiated-shutdown-behavior terminate \
    --block-device-mappings "[{\"DeviceName\":\"/dev/sda1\",\"Ebs\":{\"VolumeSize\":$volume_gb,\"VolumeType\":\"gp3\"$ebs_extra,\"DeleteOnTermination\":true}}]" \
    ${market_arg[@]+"${market_arg[@]}"} \
    --user-data "file://$user_data_file" \
    --tag-specifications "$tags" \
    ${token_arg[@]+"${token_arg[@]}"} \
    ${sg_arg[@]+"${sg_arg[@]}"} \
    ${credit_arg[@]+"${credit_arg[@]}"} \
    --query 'Instances[0].InstanceId' --output text
}

# spot_terminate ends an instance, and SHOUTS if it could not.
#
# Offered rather than trapped: traps do not stack, so whoever owns the instance id arms this.
#
# It used to end in `>/dev/null 2>&1 || true`, which discarded the reason and swallowed the failure, so a
# termination that did not happen printed "terminating i-..." and returned success. On 2026-09-08 that is
# exactly what it did: credentials expired mid-run, the trap fired, the API call was refused, and the line
# on screen said the instance was being terminated while it went on billing until someone noticed and killed
# it by hand. A cleanup path that cannot tell "did not run" from "passed" is the failure class this
# repository has been bitten by most, and this is the one place where it costs money.
#
# It still returns 0. The caller arms this from an EXIT trap, and a trap that fails would overwrite the
# run's own exit status with the cleanup's -- which is how a successful run would start reporting failure.
# The report is the message, not the status.
# How long to wait for an accepted terminate to show up as terminated, in seconds.
#
# 60 seconds and 12 tries were sized when `shutting-down` ended this wait immediately. It no longer does --
# only `terminated` does -- and a real instance sits in shutting-down for minutes, so the old budget would
# have made the NORMAL paid path print TERMINATION UNCONFIRMED and, through every wrapper's cleanup, exit 1.
# Tightening the definition without moving the budget turns a success into a failure report, and a gate that
# fires on success is the one people learn to ignore.
SPOT_TERMINATE_WAIT="${SPOT_TERMINATE_WAIT:-300}"
# And how many times to ask, so the transcript is the same on a fast machine as on a slow one.
SPOT_TERMINATE_TRIES="${SPOT_TERMINATE_TRIES:-60}"

spot_terminate() {
  local region="$1" instance_id="$2" err state
  [ -n "$instance_id" ] || return 0
  spot_say "terminating $instance_id"
  if ! err=$(aws ec2 terminate-instances --region "$region" --instance-ids "$instance_id" 2>&1 >/dev/null); then
    printf 'TERMINATE FAILED for %s: %s\n' "$instance_id" "$err" >&2
    # An instance that is already gone is not a problem, so ask before raising the alarm. The state call
    # needs credentials too, and "unknown" means it could not be asked -- which is not the same as running,
    # and both are worth saying out loud.
    state=$(spot_instance_state "$region" "$instance_id")
    case "$state" in
      terminated)
        printf 'it is %s anyway, so nothing is still billing\n' "$state" >&2 ;;
      shutting-down)
        # Not the same sentence as terminated, and it used to share one. An instance in shutting-down is
        # still on the bill; this line told the reader they could walk away from it, while the code just
        # below had already stopped accepting that state as done.
        printf 'it is %s: still on the bill until it reaches terminated, so the wait below continues\n' "$state" >&2 ;;
      *)
        printf 'STILL %s AND BILLING. Terminate it by hand:\n  aws ec2 terminate-instances --region %s --instance-ids %s\n' \
          "$state" "$region" "$instance_id" >&2 ;;
    esac
    # Shouting is not enough: the caller has to be able to act on it.
    #
    # This returned 0 whatever happened, so a session whose credentials expired mid-run printed
    # "TERMINATE FAILED ... STILL running AND BILLING" and then exited successfully. A wrapper checking the
    # exit status -- or a human reading only the last line -- learned nothing. An instance that is already
    # terminated or shutting down is not a failure and keeps returning 0; anything else does not.
    # `shutting-down` is on the way, not there.
    #
    # It was accepted as success, and the wrapper then wrote `terminated` into termination.txt for an
    # instance that was still shutting down -- a record that says something the API had not said yet. The
    # state is reported and the caller keeps polling; only `terminated` ends this.
    case "$state" in
      terminated) return 0 ;;
      shutting-down)
        spot_say "$instance_id is shutting-down; waiting for terminated"
        ;;
      *) return 1 ;;
    esac
  fi

  # The call was accepted, which is a request being queued rather than an instance being gone.
  #
  # This returned 0 right here, so "terminate-instances came back fine" was reported as "nothing is billing".
  # The two differ exactly where it matters: an instance still `running` after an accepted call is the case a
  # paid session must not walk away from. So the state is polled, and an unconfirmed termination is a failure
  # -- `unknown` included, because that means the question could not be asked rather than answered.
  # A deadline in seconds, not a count of iterations, and no sleep after the last look.
  #
  # `waited -lt 12` plus `sleep 5` reads as a minute and is not: the queries in between were unbounded,
  # and the twelfth iteration slept five seconds it could not use. SECONDS is the shell's own clock, so
  # a slow API makes this loop end sooner rather than later -- which is the safe direction, because the
  # caller treats an unconfirmed termination as a failure.
  # Bounded by seconds AND by attempts, because only one of the two is a bound everywhere.
  #
  # On a real API the deadline is what ends this loop. Under the characterization stubs `sleep` records
  # its argument and returns at once -- deliberately, so an hour of polling rehearses in milliseconds --
  # and the same sixty seconds then bought TEN THOUSAND queries, a count that moved with the machine's
  # speed and made the transcript non-deterministic: 10,354 one run and 10,314 the next. A golden that
  # cannot be recorded twice is not a golden. The attempt cap makes the transcript the same everywhere
  # without weakening the wall-clock bound that matters when money is running.
  local deadline=$((SECONDS + SPOT_TERMINATE_WAIT)) attempts=0
  while [ "$attempts" -lt "$SPOT_TERMINATE_TRIES" ]; do
    attempts=$((attempts + 1))
    state=$(spot_instance_state "$region" "$instance_id")
    case "$state" in
      terminated)
        spot_say "$instance_id is terminated"
        return 0
        ;;
      shutting-down)
        # Recorded as progress, not as the answer: an instance in this state is still on the bill.
        spot_say "$instance_id is shutting-down"
        ;;
    esac
    [ "$SECONDS" -ge "$deadline" ] && break
    sleep 5
  done
  printf 'TERMINATION UNCONFIRMED for %s: still %s after an accepted terminate call. Check it by hand:\n  aws ec2 describe-instances --region %s --instance-ids %s\n' \
    "$instance_id" "${state:-unknown}" "$region" "$instance_id" >&2
  return 1
}

# spot_instance_state echoes an instance's state, or "unknown".
# spot_reconcile_token asks AWS what a launch whose answer was lost actually created, and terminates it.
#
# This is the one recovery path that can act on an instance the caller never received an id for. It moved here
# from hack/m5c-gpu-session.sh, where it was deliberately kept local while it was unproven; four runners need
# it now, and four copies of termination-sensitive filtering are more dangerous than one implementation. What
# stays with each caller is every policy decision: generating the token, holding the uncertain-token state,
# classifying an error, and arming the traps. This function decides nothing -- it answers one question about
# one token.
#
# THE TOKEN IS THE AUTHORITY, AND NOTHING ELSE IS. A client token names one launch attempt. A tag does not:
# a run nonce is short, is often overridable from the environment, and a nonce-wide sweep can terminate an
# instance belonging to a session still running. So the query filters on the token alone and never falls back
# to tags, to a name, or to an unfiltered describe. A caller that has no token has nothing this function can
# safely act on.
#
# An empty token is therefore a REFUSAL, not a no-op. The version in m5c returned success on one, which is
# the shape this repository has been bitten by most: a guard that cannot answer, passing. With four callers
# the same silence would mean "reconciled" to whichever one forgot to pass the token.
#
# EC2 reads are eventually consistent, so an empty answer is polled rather than believed at once, and an
# answer that is still empty at the end is reported as unresolved -- not as "nothing was created".
#
# Diagnostics go to stderr because stdout is reserved for return data everywhere in this file; this function
# returns none, and a caller capturing it must still get nothing.
spot_reconcile_token() {
  local region="$1" token="$2" subnet="$3" tries="$4" i found="" iid rc=0
  [ -n "$token" ] || {
    printf 'spot_reconcile_token was called with no token, so it cannot say what a lost launch created. Refusing rather than reporting success.\n' >&2
    return 1
  }
  # The subnet is required for the same reason the token is: it is what makes the query zonal.
  #
  # EC2 applies client-token idempotency within the zone the subnet pins, so a token query with no subnet asks
  # a region-wide question and can match an instance in a zone this caller never launched into. An argument
  # that is missing must not widen the search -- it must stop it.
  [ -n "$subnet" ] || {
    printf 'spot_reconcile_token was called with no subnet, so its token query would be region-wide. Refusing rather than searching wider than the launch.\n' >&2
    return 1
  }
  spot_say "reconciling the launch token $token: asking AWS what it actually created"
  for (( i = 1; i <= tries; i++ )); do
    found=$(aws ec2 describe-instances --region "$region" \
      --filters "Name=client-token,Values=$token" \
                "Name=subnet-id,Values=$subnet" \
                "Name=instance-state-name,Values=pending,running,stopping,stopped" \
      --cli-connect-timeout 5 --cli-read-timeout 10 \
      --query 'Reservations[].Instances[].InstanceId' --output text 2>/dev/null) || found=""
    [ -n "$found" ] && [ "$found" != "None" ] && break
    found=""
    sleep $(( i < 4 ? i : 4 ))
  done
  if [ -z "$found" ]; then
    # Not the same sentence as "nothing was created". The read may have failed, and saying otherwise would
    # be the reassurance this whole path exists to refuse.
    printf 'LAUNCH UNRESOLVED for token %s: %d reads found no instance, which is not proof that none exists. Check by hand:\n  aws ec2 describe-instances --region %s --filters "Name=client-token,Values=%s" "Name=subnet-id,Values=%s"\n' \
      "$token" "$tries" "$region" "$token" "$subnet" >&2
    return 1
  fi
  for iid in $found; do
    spot_say "the lost launch created $iid; terminating it"
    spot_terminate "$region" "$iid" || rc=1
  done
  return "$rc"
}

# spot_settle_lost_launch REGION TOKEN SUBNET RECORD: what a runner's cleanup does for a launch whose answer was lost.
#
# It reconciles by the token and appends the outcome to RECORD, the run's termination record.
# One copy, because four runners carried this block and three of them went on to write "no instance was launched"
# over the record of an instance the reconciliation had just found and terminated.
# It returns 1 when the termination could not be confirmed, and the caller must stop on that.
spot_settle_lost_launch() {
  local region="$1" token="$2" subnet="$3" record="$4" said rc=0
  # The reconciliation is not behind a redirection into the record.
  # A record that cannot be opened would fail the redirection first, and the instance would never be looked for.
  # Only the diagnostics are captured; what the reconciliation says to the session goes where it always went.
  { said=$(spot_reconcile_token "$region" "$token" "$subnet" 6 2>&1 >&3) || rc=1; } 3>&1
  [ -z "$said" ] || printf '%s\n' "$said" >&2
  if [ "$rc" = 0 ]; then
    said="${said:+$said
}the launch under token $token lost its answer; every instance under that token was terminated and confirmed"
  else
    said="${said:+$said
}TERMINATION UNCONFIRMED for the launch under token $token"
    echo "TERMINATION UNCONFIRMED for the launch under token $token" >&2
  fi
  printf '%s\n' "$said" >>"$record" || echo "the termination record $record could not be written; what it would have said is above" >&2
  return "$rc"
}

spot_instance_state() {
  local region="$1" instance_id="$2"
  # Per-call timeouts, because a loop deadline does not bound a call that never returns.
  #
  # The polling below was described as a 60-second bound and was not one: twelve iterations of an `aws` call
  # with no timeout is twelve unbounded waits. These two flags are what make the deadline mean seconds.
  aws ec2 describe-instances --region "$region" --instance-ids "$instance_id" \
    --cli-connect-timeout 5 --cli-read-timeout 10 \
    --query 'Reservations[0].Instances[0].State.Name' --output text 2>/dev/null || echo unknown
}

# spot_run_scope OUT: what makes a run's records its own, in one place for every runner.
#
# It refuses an OUT that already holds files and prints a nonce for the run id and the completion marker.
# Three older runners named their S3 prefix after OUT's basename alone and accepted a directory that existed.
# A second run into the same directory found the first run's marker on its opening poll, downloaded the first
# run's results as its own and terminated the instance it had just paid for.
# The reason is on stderr and the status is 1, so the caller stops before any AWS call.
spot_run_scope() {
  local out="$1" nonce held
  # A directory that cannot be listed is not an empty one, since it may hold an earlier run's records.
  if [ -e "$out" ] && ! held=$(ls -A "$out" 2>/dev/null); then
    echo "OUT $out cannot be listed, so it may hold another run's records; name a new OUT" >&2
    return 1
  fi
  if [ -n "${held:-}" ]; then
    echo "OUT $out already holds files, and a run's records must all be its own; name a new OUT" >&2
    return 1
  fi
  # The name is written into the instance's shell and into S3 keys, so it carries only characters that mean nothing there.
  if ! [[ "$(basename "$out")" =~ ^[A-Za-z0-9._-]+$ ]]; then
    echo "OUT's name $(basename "$out") carries characters other than letters, digits, dot, underscore and hyphen" >&2
    return 1
  fi
  # The payload is rendered by replacing placeholders one after another, and a name that holds one would be rewritten
  # by a later replacement, so the instance and the wrapper would use two prefixes.
  if [[ "$(basename "$out")" == *PLACEHOLDER* ]]; then
    echo "OUT's name $(basename "$out") holds the word PLACEHOLDER, which the payload's rendering would rewrite" >&2
    return 1
  fi
  # No default from the environment: a nonce the caller chooses can be the one an earlier run wrote.
  nonce=$(openssl rand -hex 4 2>/dev/null || head -c4 /dev/urandom 2>/dev/null | od -An -tx1 | tr -d ' \n')
  if ! [[ "$nonce" =~ ^[0-9a-f]{8}$ ]]; then
    echo "no source of random bits (openssl and /dev/urandom both refused), so this run's records could not be told from another's" >&2
    return 1
  fi
  # The directory is claimed with a file that only one run can create.
  # Two runs started in the same second share the default name, and both saw an empty directory above.
  if ! mkdir -p "$out" || ! (set -o noclobber; printf '%s\n' "$nonce" >"$out/.run-claim") 2>/dev/null; then
    echo "OUT $out was claimed by another run a moment ago, or cannot be written; name a new OUT" >&2
    return 1
  fi
  printf '%s' "$nonce"
}

# spot_marker_is_ours BUCKET KEY NONCE: reads the completion marker back and compares its body with this run's nonce.
#
# The marker's presence says that some run finished under this key, and only its body says which one.
# A read that fails is a refusal too, because an unread marker has proved nothing.
spot_marker_is_ours() {
  local bucket="$1" key="$2" nonce="$3" says
  if ! says=$(aws s3 cp "s3://$bucket/$key" - 2>/dev/null | tr -d '[:space:]'); then
    echo "the completion marker at s3://$bucket/$key could not be read, so it has not been shown to be this run's" >&2
    return 1
  fi
  if [ -z "$nonce" ] || [ "$says" != "$nonce" ]; then
    echo "the completion marker at s3://$bucket/$key says ${says@Q} and this run's nonce is ${nonce@Q}; that is another run's record" >&2
    return 1
  fi
}

# spot_wait_for_marker polls for a completion key and reports WHY it stopped.
#
# Three endings, three exit statuses, because they need different answers and used to arrive as one
# message. 0 means the marker appeared. 2 means the instance ended before writing one, and its log is worth
# reading. 3 means the poll budget ran out, and the run is probably still going.
#
# The marker key is the caller's, and it should be scoped to the run: a bucket that keeps objects for
# thirty days plus a fixed key at its root means the next run finds the previous run's marker on its
# opening poll, downloads the previous run's results and reports them as its own.
# On exit status 2 the instance's terminal state is echoed, because "terminated" and "shutting-down" are
# different things to read in a log and the caller's refusal quotes it.
#
# Nothing here calls spot_say. A caller may point spot_say at its own stdout logger, and this function's
# stdout is captured by the caller, so a diagnostic written there would be read back as the state.
spot_wait_for_marker() {
  local region="$1" bucket="$2" key="$3" instance_id="$4" attempts="$5" interval="$6"
  local n state
  for n in $(seq 1 "$attempts"); do
    if aws s3api head-object --bucket "$bucket" --key "$key" >/dev/null 2>&1; then
      return 0
    fi
    state=$(spot_instance_state "$region" "$instance_id")
    case "$state" in
      terminated|shutting-down) printf '%s' "$state"; return 2 ;;
    esac
    sleep "$interval"
  done
  return 3
}

# spot_wait_for_marker_until is spot_wait_for_marker against a wall-clock deadline, not a count of attempts.
#
# Every AWS call runs under `timeout` with the seconds left, never fewer than 1: GNU timeout reads 0 as no limit,
# so a timeout "equal to the time remaining" would be unbounded exactly at the deadline. The state probe keeps its
# own per-call CLI timeouts. max_attempts still caps the loop, because under a stubbed sleep no time passes and a
# deadline alone would never be reached. Endings and statuses are spot_wait_for_marker's: 0, 2 with the state,
# and 3 when the deadline or the cap came first.
#
# Two settings a caller may opt into; both are off when unset, so every other session behaves as before.
# SPOT_WAIT_LOG names a file that gets one line per state probe, with the CLI's own error when the state was not read.
# The 2026-12-02 pd-719 seed 2 session waited out its deadline after a Spot reclaim, with this probe's stderr discarded.
# SPOT_WAIT_UNKNOWN_LIMIT ends the wait with status 4 and "unreadable" after that many probes in a row read no state.
spot_wait_for_marker_until() {
  local region="$1" bucket="$2" key="$3" instance_id="$4" deadline="$5" interval="$6" max_attempts="$7"
  local n left state unknown=0 log="${SPOT_WAIT_LOG:-}" limit="${SPOT_WAIT_UNKNOWN_LIMIT:-0}" err=/dev/null
  # The probe's stderr is kept beside the log, one probe at a time, and still discarded when no log is asked for.
  [ -z "$log" ] || err="$log.stderr"
  for n in $(seq 1 "$max_attempts"); do
    left=$(( deadline - $(date +%s) ))
    [ "$left" -gt 0 ] || return 3
    if timeout "$left" aws s3api head-object --bucket "$bucket" --key "$key" >/dev/null 2>&1; then
      return 0
    fi
    # The probe is bounded as a whole by the time left, not only per attempt by the CLI's own timeouts, which a
    # retrying call can repeat past the deadline (review of 9496808).
    left=$(( deadline - $(date +%s) ))
    [ "$left" -gt 0 ] || return 3
    state=$(timeout "$left" aws ec2 describe-instances --region "$region" --instance-ids "$instance_id" \
      --cli-connect-timeout 5 --cli-read-timeout 10 \
      --query 'Reservations[0].Instances[0].State.Name' --output text 2>"$err" || echo unknown)
    if [ -n "$log" ]; then
      printf '%s probe=%s state=%s err=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$n" "$state" \
        "$(tail -n 1 "$err" 2>&1 | tr -d '\r')" >>"$log"
    fi
    case "$state" in
      terminated|shutting-down) printf '%s' "$state"; return 2 ;;
      pending|running) unknown=0 ;;
      *) unknown=$(( unknown + 1 ))
         if [ "$limit" -gt 0 ] && [ "$unknown" -ge "$limit" ]; then printf 'unreadable'; return 4; fi ;;
    esac
    left=$(( deadline - $(date +%s) ))
    [ "$left" -gt 0 ] || return 3
    sleep "$(( interval < left ? interval : left ))"
  done
  return 3
}
