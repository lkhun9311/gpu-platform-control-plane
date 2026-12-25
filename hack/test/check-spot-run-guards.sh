#!/usr/bin/env bash
# Checks the guards hack/lib/spot-run.sh puts in front of every Spot launch, against a stub aws: the account the
# credentials belong to, credentials in the environment, and the study-deadline tag the termination sweeper reads
# (gpt-6-astra's review of 116092ef, r5 findings 4 and 8).
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$work/bin"
cat >"$work/bin/aws" <<'EOF'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
case "$1 $2" in
  "sts get-caller-identity") echo "${STUB_ACCOUNT:-111122223333}" ;;
  "ec2 run-instances") echo i-0stub ;;
esac
EOF
chmod +x "$work/bin/aws"
export CALLS="$work/calls"
# The lab account is read from outside the repository, so the test names a documented fake one and no lab file.
export LAB_ACCOUNT=111122223333 GPUAAS_LAB_ENV="$work/no-lab.env"
# guard NAME CODE...: runs CODE with the library sourced and the stub first on PATH, the environment's credentials
# removed unless CODE sets them, and prints its output and status.
# The owner's approval is removed the same way, so a launch below goes ahead only where CODE names it.
guard() {
  : >"$CALLS"
  env -u SESSION_CONFIRM -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY -u AWS_SESSION_TOKEN PATH="$work/bin:$PATH" bash -c \
    '. hack/lib/spot-run.sh; '"$1"'; echo "rc=$?"' 2>&1
}
future="$(date -u -d '+2 hours' +%Y-%m-%dT%H:%M:%SZ)"
past="$(date -u -d '-1 minute' +%Y-%m-%dT%H:%M:%SZ)"
tags="ResourceType=instance,Tags=[{Key=Name,Value=x},{Key=purpose,Value=y}]"

out="$(guard 'spot_account')"
[[ "$out" == "111122223333rc=0" ]] && ok "the lab account is accepted" || bad "the lab account: $out"
out="$(LAB_ACCOUNT='' guard 'spot_account')"
[[ "$out" == *"LAB_ACCOUNT is not set"*"rc=1" && "$(cat "$CALLS")" != *sts* ]] &&
  ok "no lab account refuses before the credentials are read" || bad "no lab account: $out"
out="$(STUB_ACCOUNT=123456789012 guard 'spot_account')"
[[ "$out" == *"account 123456789012; paid runs launch only in gpu-lab"*"rc=1" ]] && ok "another account is refused" || bad "another account: $out"
out="$(guard 'AWS_ACCESS_KEY_ID=AKIASTUB spot_account')"
if [[ "$out" == *"AWS_ACCESS_KEY_ID is set in the environment"*"rc=1" ]] && ! grep -q sts "$CALLS"; then
  ok "credentials in the environment are refused before anything is asked"
else
  bad "credentials in the environment: $out"
fi

for c in "ap-northeast-2|$tags|no study-deadline tag" \
  "us-east-1|${tags%]},{Key=study-deadline,Value=$future}]|watches only ap-northeast-2" \
  "ap-northeast-2|${tags%]},{Key=study-deadline,Value=$past}]|not a zoned ISO-8601 time in the future" \
  "ap-northeast-2|${tags%]},{Key=study-deadline,Value=2099-01-01T00:00:00}]|not a zoned ISO-8601 time in the future" \
  "ap-northeast-2|${tags%]},{Key=study-deadline,Value=$future}]|"; do
  IFS='|' read -r region t want <<<"$c"
  out="$(guard "spot_deadline_refusal $region '$t'")"
  if [[ -z "$want" ]]; then
    [[ "$out" == "rc=0" ]] && ok "a future zoned deadline in $region is accepted" || bad "the accepted deadline: $out"
  elif [[ "$out" == *"$want"*"rc=1" ]]; then
    ok "refused: $want"
  else
    bad "wanted '$want': $out"
  fi
done

# The launch itself refuses, and never reaches run-instances, without the tag; with it, it launches.
out="$(guard "SESSION_CONFIRM=yes spot_launch ap-northeast-2 ami-0 g5.xlarge subnet-0 prof 0.8 100 /dev/null '$tags' tok")"
if [[ "$out" == *"refusing the launch: the launch carries no study-deadline tag"*"rc=1" ]] && ! grep -q run-instances "$CALLS"; then
  ok "spot_launch refuses a launch without a study-deadline and asks nothing"
else
  bad "spot_launch without a deadline: $out, calls: $(cat "$CALLS")"
fi
out="$(guard "SESSION_CONFIRM=yes spot_launch ap-northeast-2 ami-0 g5.xlarge subnet-0 prof 0.8 100 /dev/null \"\$(spot_tags_with_deadline '$tags' 3600)\" tok")"
if [[ "$out" == $'i-0stub\nrc=0' ]] && grep -q 'run-instances .*{Key=purpose,Value=y},{Key=study-deadline,Value=20[0-9-]*T[0-9:]*Z}]' "$CALLS"; then
  ok "spot_tags_with_deadline adds a deadline inside the tag list, and the launch goes ahead"
else
  bad "the launch with a deadline: $out, calls: $(cat "$CALLS")"
fi
# The same launch without the owner's approval, and with a value that is not the approval, asks AWS nothing.
for confirm in "" "SESSION_CONFIRM=1" "SESSION_CONFIRM=YES"; do
  out="$(guard "$confirm spot_launch ap-northeast-2 ami-0 g5.xlarge subnet-0 prof 0.8 100 /dev/null \"\$(spot_tags_with_deadline '$tags' 3600)\" tok")"
  if [[ "$out" == *"refusing the launch: SESSION_CONFIRM=yes is required"*"rc=1" && ! -s "$CALLS" ]]; then
    ok "spot_launch refuses and asks nothing with ${confirm:-no SESSION_CONFIRM}"
  else
    bad "spot_launch with ${confirm:-no SESSION_CONFIRM}: $out, calls: $(cat "$CALLS")"
  fi
done
kept="$(guard "spot_tags_with_deadline '${tags%]},{Key=study-deadline,Value=$future}]' 60")"
[[ "$kept" == "${tags%]},{Key=study-deadline,Value=$future}]rc=0" ]] && ok "a deadline the runner set is kept" || bad "the runner's deadline: $kept"

# Every runner that launches through spot_launch passes a deadline, its own or one added at the launch.
for f in $(grep -l 'IID=$(spot_launch' hack/*.sh hack/holdcap-conformance/*.sh oss/*/*/*.sh); do
  if { grep -A1 'IID=$(spot_launch' "$f" | grep -q '"$LAUNCH_TAGS" "$LAUNCH_TOKEN"' &&
    grep -q '^  LAUNCH_TAGS="$(spot_tags_with_deadline "$TAGS" ' "$f"; } || grep -q 'Key=study-deadline,Value=\$' "$f"; then
    ok "$f passes a study-deadline"
  else
    bad "$f launches without a study-deadline"
  fi
done

# Fixtures copy spot-run.sh alone (the vLLM session harnesses, this repository's mutant sessions), so only spot_account
# may need lab-env.sh, and every other helper must load and work without it.
mkdir -p "$work/alone/hack/lib"
cp hack/lib/spot-run.sh "$work/alone/hack/lib/"
alone() {
  : >"$CALLS"
  env -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY -u AWS_SESSION_TOKEN PATH="$work/bin:$PATH" bash -c \
    '. "$1/hack/lib/spot-run.sh"; '"$1"'; echo " rc=$?"' _ "$work/alone" 2>&1
}
out="$(tags="$tags" alone 'spot_tags_with_deadline "$tags" 600')"
[[ "$out" == *"Key=study-deadline,Value="*" rc=0" ]] && ok "spot-run.sh copied without lab-env.sh still loads its other helpers" ||
  bad "alone, helpers: $out"
out="$(alone 'spot_account')"
[[ "$out" == *"lab-env.sh"*" rc=1" && "$(cat "$CALLS")" != *sts* ]] &&
  ok "spot_account without lab-env.sh refuses by naming it, before any AWS call" || bad "alone, account: $out"
# Runners source the library by a relative path, so its directory is fixed when it is sourced, before any cd.
out="$(env -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY -u AWS_SESSION_TOKEN PATH="$work/bin:$PATH" bash -c \
  '. hack/lib/spot-run.sh; cd /; spot_account; echo " rc=$?"' 2>&1)"
[[ "$out" == "$LAB_ACCOUNT rc=0" ]] && ok "spot_account loads lab-env.sh after the caller changes directory" || bad "cd: $out"

if ((fails == 0)); then echo "check-spot-run-guards: all checks passed"; else echo "check-spot-run-guards: $fails check(s) failed"; exit 1; fi
