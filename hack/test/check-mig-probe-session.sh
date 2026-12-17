#!/usr/bin/env bash
#
# Runs hack/mig-probe/probe.sh against a stub aws, without credentials, a card or money.
#
#   bash hack/test/check-mig-probe-session.sh
#
# What it pins, because each is a way the probe could buy the wrong thing, keep what must not be committed, or report
# an answer it does not have:
# - every pre-purchase refusal stops before run-instances: no confirmation, another profile, another region, another
#   account, credentials in the environment, a shell that is not detached, a caller's instance type, a price over the
#   ceiling everywhere, an AMI that is not the EKS NVIDIA one, a sweeper not running, credentials that expire too soon,
#   an earlier probe still live, and an output directory that exists;
# - the launch is the preferred candidate at the $3.50 MaxPrice, in a security group of its own, with the sweeper's
#   deadline tag; the 2xlarge comes before the 4xlarge in both markets, and the verdict names the type it was measured
#   on; 2a is tried only when it passes the gate, and only after a capacity answer or a price refusal in 2b;
# - the verdict comes from the uploaded evidence, or from the console when no upload came, or is INCONCLUSIVE;
# - the teardown is confirmed by a direct describe-instances query, and an instance still running fails the probe;
# - no file the probe keeps holds the account id or an IPv4 address, a refusal included, and no compressed archive is
#   kept where the redaction cannot read;
# - a run directory carries SHA256SUMS, so the staged identifier check reads it, and that check finds nothing;
# - one probe at a time in either market, a copy outside git is refused, the S3 prefix cannot be code on the
#   instance, a Spot quota refusal is not a capacity answer, a lost launch that reconciliation finds is recorded, and a
#   refused output directory is left as it was;
# - adjacent ids in one line are all redacted, a failed seal fails the run, the upload is the verdict's source only
#   when it unpacked whole with a known verdict, a console verdict already seen is kept, a quota refusal is not a lost
#   launch, and an interrupted download leaves no raw archive behind.
#
# The probe runs from a throwaway commit holding only its own scripts and spot-run.sh, because it refuses scripts that
# differ from a commit.
# Every check is `condition && ok || bad`, and ok only echoes, so bad runs exactly when the condition fails.
# shellcheck disable=SC2015
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
# A case makes a directory unwritable on purpose, so write access is given back before the removal.
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

mkdir -p "$work/repo/hack/lib" "$work/repo/hack/mig-probe"
cp hack/lib/spot-run.sh hack/lib/lab-env.sh hack/lib/train-session.sh "$work/repo/hack/lib/"
cp hack/mig-probe/probe.sh hack/mig-probe/on-instance.sh "$work/repo/hack/mig-probe/"
cp hack/check-evidence-identifiers.sh "$work/repo/hack/"
(cd "$work/repo" && git init -q && git add -A && git -c user.email=t@t -c user.name=t commit -qm test) || { echo "could not commit the copy"; exit 1; }
REPO="$work/repo"
# The lab account comes from outside the repository, so the test names a documented fake one and no lab file.
# The probe must keep it out of its files, so the checks search for it.
LAB=111122223333
export LAB_ACCOUNT="$LAB" GPUAAS_LAB_ENV="$work/no-lab.env"

mkdir -p "$work/bin"
# Rules are a glob over the arguments, answer files taken in turn on repeated calls, and an exit code.
# An answer file ending in .err is written to stderr, which is where the CLI puts a refusal.
cat >"$work/bin/aws" <<'EOF'
#!/usr/bin/env python3
import fnmatch, os, shutil, signal, sys
stub = os.environ["STUB"]
args = sys.argv[1:]
line = " ".join(args)
with open(os.path.join(stub, "calls.log"), "a") as f:
    f.write(line + "\n")
if args[:2] == ["s3", "cp"]:
    paths = [a for a in args[2:] if not a.startswith("--")]
    if len(paths) == 2 and paths[0].startswith("s3://") and not paths[1].startswith("s3://"):
        fx = os.path.join(stub, "fixtures", os.path.basename(paths[0]))
        if os.path.exists(fx):
            shutil.copy(fx, paths[1])
            # A case can stop the probe as the download lands, as a TERM from systemd would.
            if os.path.exists(os.path.join(stub, "term-on-download")):
                open(os.path.join(stub, "fetch-path"), "w").write(paths[1])
                os.kill(os.getppid(), signal.SIGTERM)
                sys.exit(1)
            sys.exit(0)
        sys.stderr.write("fatal error: An error occurred (404) when calling the HeadObject operation\n")
        sys.exit(1)
for i, rule in enumerate(open(os.path.join(stub, "rules")).read().splitlines()):
    if not rule:
        continue
    glob, files, rc = rule.split("\t")
    if fnmatch.fnmatchcase(line, glob):
        counter = os.path.join(stub, f"count.{i}")
        n = int(open(counter).read()) if os.path.exists(counter) else 0
        open(counter, "w").write(str(n + 1))
        seq = files.split("|")
        name = seq[min(n, len(seq) - 1)]
        if name != "-":
            # Bytes, not text: text mode would turn a fixture's CR LF into LF and hide what the console really sends.
            (sys.stderr if name.endswith(".err") else sys.stdout).buffer.write(open(os.path.join(stub, name), "rb").read())
        sys.exit(int(rc))
sys.exit(0)
EOF
chmod +x "$work/bin/aws"
printf '#!/bin/sh\nexit 0\n' >"$work/bin/sleep"
chmod +x "$work/bin/sleep"

case_n=0
put() { printf '%s\n' "$2" >"$STUB/$1"; }
# od_price TYPE USD: a Pricing API answer holding one product with one hourly On-Demand price.
od_price() {
  python3 -c 'import json, sys
product = {"terms": {"OnDemand": {"t": {"priceDimensions": {"d": {"unit": "Hrs", "pricePerUnit": {"USD": sys.argv[1]}}}}}}}
print(json.dumps({"PriceList": [json.dumps(product)]}))' "$2" >"$STUB/od-$1"
}
# od_rules: the On-Demand answers, ahead of the base rules; a case changes one by writing its file first.
od_rules() {
  rule "pricing get-products*instanceType,Value=g7e.2xlarge*" od-g7e.2xlarge
  rule "pricing get-products*instanceType,Value=g7e.4xlarge*" od-g7e.4xlarge
}
rule() { printf '%s\t%s\t%s\n' "$1" "$2" "${3:-0}" >>"$STUB/rules"; }
scene() {
  case_n=$((case_n + 1))
  STUB="$work/s$case_n"
  export STUB
  mkdir -p "$STUB/fixtures"
  : >"$STUB/rules"
  : >"$STUB/calls.log"
  put account "$LAB"
  put ami "ami-0e5a1b2c3d4e5f607"
  put aminame "amazon-eks-node-al2023-x86_64-nvidia-1.35-v20261204	available"
  put offered "ap-northeast-2a	ap-northeast-2b"
  put p4 $'ap-northeast-2b\t2.679900\nap-northeast-2a\t2.989200'
  put p2 $'ap-northeast-2a\t3.721300\nap-northeast-2b\t2.447500'
  put quota "64.0"
  put active "Active"; put enabled $'ENABLED\trate(5 minutes)'
  put runs "6.0"; put errors "None"
  put creds "{\"Version\": 1, \"Expiration\": \"$(date -u -d '+3 hours' +%Y-%m-%dT%H:%M:%SZ)\"}"
  put none ""
  put emptylist "[]"
  # The Pricing API's answer: each product is a JSON document inside a string, as the real API returns it.
  od_price g7e.2xlarge 4.1347800000; od_price g7e.4xlarge 4.9155300000
  put vpc "vpc-0default"; put sg "sg-0probe"
  put subnet "subnet-0b"
  put iid "i-0migprobe"
  put terminated "terminated"
  # The console carries cloud-init's network table as well as the probe's lines; only the probe's may be kept.
  put console $'ci-info: | ens5 | True | 192.0.2.10 | 255.255.240.0 |\nMIGPROBE|boot|1|backstop in 1790s\nMIGPROBE|verdict|MIG_OK|MIG enabled on boot 1; 2 MIG device(s) with 2g.48gb; cuda=pass\nMIGPROBE|DONE'
}
base_rules() {
  rule "sts get-caller-identity*" account
  rule "ssm get-parameter*" ami
  rule "ec2 describe-images*" aminame
  rule "ec2 describe-instance-type-offerings*" offered
  rule "ec2 describe-spot-price-history*g7e.4xlarge*" p4
  rule "ec2 describe-spot-price-history*g7e.2xlarge*" p2
  rule "service-quotas get-service-quota*" quota
  rule "lambda get-function*" active
  rule "events describe-rule*" enabled
  rule "cloudwatch get-metric-statistics*Invocations*" runs
  rule "cloudwatch get-metric-statistics*Errors*" errors
  rule "configure export-credentials*" creds
  rule "ec2 describe-instances*tag:purpose*" none
  rule "ec2 describe-instances*InstanceLifecycle*" emptylist
  rule "ec2 describe-vpcs*" vpc
  rule "ec2 create-security-group*" sg
  rule "ec2 describe-subnets*" subnet
  rule "ec2 run-instances*" iid
  rule "s3api head-object*" none 255
  rule "s3api head-bucket*" none 255
  rule "iam get-instance-profile*" none 255
  rule "ec2 get-console-output*" console
  rule "ec2 describe-instances*State.Name*" terminated
}
# Evidence as the instance would upload it, with the verdict the console also carries.
evidence() {
  mkdir -p "$STUB/ev/evidence"
  printf 'verdict=MIG_OK\ndetail=MIG enabled on boot 1; 2 MIG device(s) with 2g.48gb; cuda=pass\n' >"$STUB/ev/evidence/verdict.txt"
  printf 'b1-enable\t0\tnvidia-smi -i 0 -mig 1\n' >"$STUB/ev/evidence/steps.tsv"
  tar -czf "$STUB/fixtures/evidence.tgz" -C "$STUB/ev" evidence
}
# HOME is the case's own, so the probe's lock is never the operator's.
mkdir -p "$work/home"
session() { session_in "$REPO" "$@"; }
session_in() {
  local dir="$1"
  shift
  out="$(cd "$dir" && env -i HOME="$work/home" LAB_ACCOUNT="$LAB" GPUAAS_LAB_ENV="$work/no-lab.env" TMPDIR="${TMPDIR:-/tmp}" PATH="$work/bin:$PATH" STUB="$STUB" AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes \
    INVOCATION_ID=rehearsal OUT="$STUB/out" SPOT_TERMINATE_WAIT=0 SPOT_TERMINATE_TRIES=2 "$@" timeout 120 bash hack/mig-probe/probe.sh 2>&1)"
  rc=$?
  printf '%s\n' "$out" >"$STUB/session.out"
}
launched() { grep -q '^ec2 run-instances' "$STUB/calls.log"; }
refused() { # NAME NEEDLE [VAR=VALUE...]
  local name="$1" needle="$2"
  shift 2
  session "$@"
  if [ "$rc" = 0 ]; then bad "$name: the probe exited 0"
  elif launched; then bad "$name: the probe launched before refusing"
  elif [[ "$out" != *"$needle"* ]]; then bad "$name: no '$needle' in: $(tail -2 <<<"$out")"
  else ok "$name: refused before any launch"; fi
}
# kept_clean: no file the probe kept names the lab account or an IPv4 address.
kept_clean() {
  if grep -rlq -- "$LAB" "$STUB/out" 2>/dev/null; then bad "$1: the account id is in $(grep -rl -- "$LAB" "$STUB/out" | paste -sd' ')"
  elif grep -rIlqE '\b([0-9]{1,3}\.){3}[0-9]{1,3}\b' --exclude='*.tgz' "$STUB/out"; then bad "$1: an IPv4 address is in $(grep -rIlE '\b([0-9]{1,3}\.){3}[0-9]{1,3}\b' "$STUB/out" | paste -sd' ')"
  else ok "$1: no kept file holds the account id or an IPv4 address"; fi
}

# --- the refusals ------------------------------------------------------------------------------------------------
scene; base_rules; refused "no confirmation" "SESSION_CONFIRM=yes is required" SESSION_CONFIRM=
scene; base_rules; refused "another profile" "only with AWS_PROFILE=gpu-lab" AWS_PROFILE=default
scene; base_rules; refused "another region" "AWS_REGION is us-east-1" AWS_REGION=us-east-1
scene; base_rules; refused "another default region" "AWS_DEFAULT_REGION is us-west-2" AWS_DEFAULT_REGION=us-west-2
scene; put acct2 "123456789012"; rule "sts get-caller-identity*" acct2; base_rules; refused "another account" "paid runs launch only in gpu-lab"
scene; base_rules; refused "credentials in the environment" "AWS_ACCESS_KEY_ID is set in the environment" AWS_ACCESS_KEY_ID=AKIAEXAMPLE
scene; base_rules; refused "not detached" "run it detached under systemd-run" INVOCATION_ID=
scene; base_rules; refused "a caller's instance type" "INSTANCE_TYPE is set" INSTANCE_TYPE=g7e.48xlarge
scene; put dear4 $'ap-northeast-2b\t3.600000\nap-northeast-2a\t3.900000'; put dear2 $'ap-northeast-2a\t3.721300\nap-northeast-2b\t3.510000'
rule "ec2 describe-spot-price-history*g7e.4xlarge*" dear4; rule "ec2 describe-spot-price-history*g7e.2xlarge*" dear2; base_rules
refused "a price over the ceiling everywhere" "at or under \$3.50/h"
scene; put ami2 "al2023-ami-2023.9.20261201.0-kernel-6.12-x86_64	available"; rule "ec2 describe-images*" ami2; base_rules
refused "an AMI that is not the EKS NVIDIA one" "not an available EKS 1.35 AL2023 NVIDIA AMI"
scene; put inactive "Pending"; rule "lambda get-function*" inactive; base_rules; refused "a sweeper not Active" "is Pending, not Active"
scene; put silent "None"; rule "cloudwatch get-metric-statistics*Invocations*" silent; base_rules; refused "a sweeper with no runs" "ran None time(s)"
scene; put soon "{\"Expiration\": \"$(date -u -d '+30 min' +%Y-%m-%dT%H:%M:%SZ)\"}"; rule "configure export-credentials*" soon; base_rules
refused "credentials that expire too soon" "Re-authenticate"
scene; put earlier "i-0earlier"; rule "ec2 describe-instances*tag:purpose*" earlier; base_rules; refused "an earlier probe still live" "still live (i-0earlier)"
scene; base_rules; mkdir -p "$STUB/out"; echo "an earlier run's line" >"$STUB/out/session.log"
refused "an output directory that exists" "already exists"
[ "$(cat "$STUB/out/session.log")" = "an earlier run's line" ] && [ "$(find "$STUB/out" -type f | wc -l)" = 1 ] &&
  ok "the refusal leaves the earlier run's directory as it was" || bad "the earlier run's directory now holds: $(find "$STUB/out" -type f | paste -sd' '); session.log: $(paste -sd';' "$STUB/out/session.log")"
scene; put acct2 "123456789012"; rule "sts get-caller-identity*" acct2; base_rules; refused "another account, kept clean" "paid runs launch only in gpu-lab"
if grep -rlqE -- "123456789012|$LAB" "$STUB/out"; then bad "an account refusal kept an account id in $(grep -rlE -- "123456789012|$LAB" "$STUB/out" | paste -sd' ')"
else ok "an account refusal keeps neither account id"; fi
scene; base_rules
mkdir -p "$work/home/.cache"
# The holder is the sleeping process itself, so killing it is what releases the lock.
(exec 8>>"$work/home/.cache/gpu-platform-mig-probe.lock"; flock 8; exec /bin/sleep 60) &
holder=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do flock -n "$work/home/.cache/gpu-platform-mig-probe.lock" true || break; /bin/sleep 0.2; done
refused "another probe running, in the other market" "another mig probe holds" MIG_MARKET=on-demand
kill "$holder" 2>/dev/null; wait "$holder" 2>/dev/null
scene; base_rules
rm -rf "$work/nogit"; mkdir -p "$work/nogit"; cp -r "$REPO/hack" "$work/nogit/"
session_in "$work/nogit" GIT_CEILING_DIRECTORIES="$work"
if [ "$rc" = 0 ] || launched; then bad "a copy outside git: rc $rc, launched=$(launched && echo yes || echo no)"
elif [[ "$out" != *"git could not read the probe's scripts"* ]]; then bad "a copy outside git: no git refusal in: $(tail -2 <<<"$out")"
else ok "a copy outside git: refused before any launch"; fi

# --- the whole probe ---------------------------------------------------------------------------------------------
scene; rule "s3api head-object*" none; base_rules; evidence
t0=$(date +%s)
session
[ "$rc" = 0 ] && ok "a whole probe exited 0" || bad "a whole probe exited $rc: $(tail -4 "$STUB/session.out")"
grep -qx 'verdict=MIG_OK' "$STUB/out/verdict.txt" && grep -qx 'source=the uploaded evidence' "$STUB/out/verdict.txt" &&
  ok "the verdict is read from the uploaded evidence" || bad "the verdict file: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
grep -qx 'instance_type=g7e.2xlarge' "$STUB/out/verdict.txt" &&
  ok "the verdict names the type it was measured on" || bad "the verdict file: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
launch=$(grep '^ec2 run-instances' "$STUB/calls.log")
[ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 1 ] && [[ "$launch" == *"--image-id ami-0e5a1b2c3d4e5f607 --instance-type g7e.2xlarge --subnet-id subnet-0b"* ]] &&
  [[ "$launch" == *'"MaxPrice":"3.50"'* ]] && [[ "$launch" == *"--instance-initiated-shutdown-behavior terminate"* ]] &&
  [[ "$launch" == *"--security-group-ids sg-0probe"* ]] && [[ "$launch" == *"--client-token migprobe-"*"-g7e.2xlarge-ap-northeast-2b"* ]] &&
  ok "one launch: g7e.2xlarge in 2b, MaxPrice 3.50, terminate on shutdown, its own group, a token" || bad "the launch was: ${launch:0:400}"
grep -q '^ec2 describe-subnets.*availability-zone,Values=ap-northeast-2b' "$STUB/calls.log" && ok "the subnet asked for is 2b's" || bad "the subnet query was not 2b's"
tag=$(grep -o 'Key=study-deadline,Value=[0-9TZ:-]*' <<<"$launch" | sed 's/.*Value=//')
got=$(date -u -d "$tag" +%s 2>/dev/null || echo 0)
(( got >= t0 + 2400 && got <= t0 + 2460 )) && ok "the sweeper's deadline is the request plus 2,400 s ($tag)" || bad "the sweeper's deadline is '$tag'"
grep -q '^ec2 create-security-group' "$STUB/calls.log" && ! grep -q 'authorize-security-group-ingress' "$STUB/calls.log" &&
  grep -q '^ec2 delete-security-group .*sg-0probe' "$STUB/calls.log" && ok "the group admits nothing and is deleted at the end" || bad "the security group's calls are wrong"
grep -q '^ec2 terminate-instances .*i-0migprobe' "$STUB/calls.log" && grep -q 'i-0migprobe state=terminated' "$STUB/out/termination.txt" &&
  grep -q 'live instances tagged purpose=mig-probe: none' "$STUB/out/termination.txt" && ok "the termination is confirmed by direct queries" || bad "termination.txt: $(paste -sd';' "$STUB/out/termination.txt")"
grep -q '^iam put-role-policy .*"Action":\["s3:PutObject"\]' "$STUB/calls.log" && ok "the instance role may only write" || bad "the role policy is not write-only"
grep -q '^s3api put-bucket-lifecycle-configuration .*"Days":7' "$STUB/calls.log" && ok "the results bucket expires in seven days" || bad "the bucket's lifecycle is not seven days"
grep -q 'the marker arrived' "$STUB/session.out" && ok "the wait ends on the S3 marker" || bad "the wait ended: $(grep 'the wait ended' "$STUB/session.out")"
ud="$STUB/out/user-data.sh"
bash -n "$ud" && ok "the kept user-data parses" || bad "the kept user-data does not parse"
grep -qx 'shutdown -h +30' "$ud" && grep -q '^DEADLINE_SECONDS=1800$' "$ud" && ok "the user-data arms the 30-minute backstop before anything else" || bad "the backstop is not in the user-data"
sed -n "/^cat >\/opt\/migprobe\/run.sh <<'MIGPROBE_SCRIPT'$/,/^MIGPROBE_SCRIPT$/p" "$ud" | sed '1d;$d' | diff -q - "$REPO/hack/mig-probe/on-instance.sh" >/dev/null &&
  ok "the user-data carries on-instance.sh unchanged" || bad "the user-data's probe differs from on-instance.sh"
kept_clean "a whole probe"
[ -z "$(find "$STUB/out" -name '*.tgz')" ] && ok "no compressed archive is kept beside the unpacked evidence" || bad "kept archives: $(find "$STUB/out" -name '*.tgz' | paste -sd' ')"

# --- what a committed run directory carries ---------------------------------------------------------------------
# Real-shaped identifiers this time, in the answers and in the uploaded evidence, so the redaction and the staged check
# are tried against what AWS and the instance would actually print.
scene; put iid "i-0123456789abcdef0"; put sg "sg-0123456789abcdef0"; put subnet "subnet-0123456789abcdef0"; put vpc "vpc-0123456789abcdef0"
put terminated "terminated"; rule "s3api head-object*" none; base_rules; evidence
printf 'upload failed: s3://migprobe-%s/x AccessDenied for arn:aws:sts::%s:assumed-role/AWSReservedSSO_lab_abc/someone at 10.1.2.3\n' "$LAB" "$LAB" >"$STUB/ev/evidence/probe.log"
# Adjacent ids, one separator apart, as --output text prints a list.
printf 'ids i-0123456789abcdef0\ti-0123456789abcdef1 sg-0123456789abcdef0 sg-0123456789abcdef1\naccounts 111111111111\t222222222222\n' >>"$STUB/ev/evidence/probe.log"
tar -czf "$STUB/fixtures/evidence.tgz" -C "$STUB/ev" evidence
session
[ "$rc" = 0 ] && ok "a probe with real-shaped ids exited 0" || bad "a probe with real-shaped ids exited $rc: $(tail -3 "$STUB/session.out")"
grep -q 'AccessDenied' "$STUB/out/instance/evidence/probe.log" && ok "the instance's log is kept, unpacked" || bad "the instance's log was not unpacked"
kept_clean "real-shaped ids"
if grep -rqE '111111111111|222222222222|i-0123456789abcdef1|sg-0123456789abcdef1' "$STUB/out"; then bad "the second of two adjacent ids survived: $(grep -rhE '111111111111|222222222222|abcdef1' "$STUB/out" | head -2 | paste -sd';')"
else ok "every id in a line of adjacent ids is redacted"; fi
[ -s "$STUB/out/SHA256SUMS" ] && (cd "$STUB/out" && sha256sum -c --quiet SHA256SUMS) && ok "the run directory lists every kept file in SHA256SUMS, and they match" || bad "SHA256SUMS: $(head -3 "$STUB/out/SHA256SUMS" 2>/dev/null)"
rm -rf "$REPO/hack/mig-probe/runs"; mkdir -p "$REPO/hack/mig-probe/runs"; cp -r "$STUB/out" "$REPO/hack/mig-probe/runs/real-ids"
check=$(cd "$REPO" && git add -A hack/mig-probe/runs && bash hack/check-evidence-identifiers.sh --staged 2>&1); check_rc=$?
(cd "$REPO" && git reset -q && rm -rf hack/mig-probe/runs)
[ "$check_rc" = 0 ] && [[ "$check" == *"1 evidence archive(s) checked, nothing found"* ]] &&
  ok "the staged identifier check reads the run directory and finds nothing" || bad "the staged check (rc $check_rc): $(tail -4 <<<"$check")"

# A seal that cannot write fails the run, though the teardown itself was clean.
# The failure is a sed that refuses the seal's in-place pass, so it does not depend on who runs the rehearsal.
scene; rule "s3api head-object*" none; base_rules; evidence
mkdir -p "$STUB/sealfail"
printf '#!/bin/sh\ncase " $* " in *" -i -E "*) echo "sed: cannot rename: Permission denied" >&2; exit 4 ;; esac\nexec %s "$@"\n' "$(command -v sed)" >"$STUB/sealfail/sed"
chmod +x "$STUB/sealfail/sed"
session PATH="$STUB/sealfail:$work/bin:$PATH"
[ "$rc" != 0 ] && [[ "$out" == *"EVIDENCE NOT SEALED"* ]] && grep -q 'teardown verified' "$STUB/session.out" &&
  ok "a seal that fails fails the run, even after a verified teardown" || bad "a failed seal: rc $rc, $(grep -c 'EVIDENCE NOT SEALED' <<<"$out") warning(s)"

# --- the candidates ----------------------------------------------------------------------------------------------
# The default answers put the 2xlarge's 2a over the ceiling, so the zone cases give it a price under it.
scene; put cheap2 $'ap-northeast-2b\t3.600000\nap-northeast-2a\t3.200000'; rule "ec2 describe-spot-price-history*g7e.2xlarge*" cheap2
put subnet_a "subnet-0a"; rule "ec2 describe-subnets*ap-northeast-2a*" subnet_a; base_rules; evidence
session
[[ "$(grep '^ec2 run-instances' "$STUB/calls.log")" == *"--instance-type g7e.2xlarge --subnet-id subnet-0a"* ]] && [ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 1 ] &&
  ok "2b over the ceiling: the one launch is the 2xlarge in 2a" || bad "with 2b over the ceiling the launches were: $(grep '^ec2 run-instances' "$STUB/calls.log" | cut -c1-120 | paste -sd';')"
scene; put cap.err "An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation: no capacity"
put cheap2 $'ap-northeast-2b\t2.447500\nap-northeast-2a\t3.200000'; rule "ec2 describe-spot-price-history*g7e.2xlarge*" cheap2
rule "ec2 run-instances*g7e.2xlarge*migprobe-*-g7e.2xlarge-ap-northeast-2b*" "cap.err" 254
put subnet_a "subnet-0a"; rule "ec2 describe-subnets*ap-northeast-2a*" subnet_a; base_rules; evidence
session
[ "$rc" = 0 ] && [ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 2 ] && grep -q 'i-0migprobe g7e.2xlarge ap-northeast-2a' "$STUB/out/instance.txt" &&
  ok "no capacity in 2b: the second launch is the 2xlarge in 2a" || bad "after a capacity answer: rc $rc, $(cat "$STUB/out/instance.txt" 2>/dev/null)"
scene; put cap.err "An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation: no capacity"
put cheap2 $'ap-northeast-2b\t2.447500\nap-northeast-2a\t3.200000'; rule "ec2 describe-spot-price-history*g7e.2xlarge*" cheap2
rule "ec2 run-instances*g7e.2xlarge*" "cap.err" 254; base_rules; evidence
session
launches=$(grep '^ec2 run-instances' "$STUB/calls.log" | grep -o 'client-token migprobe-[^ ]*' | sed 's/.*-g7e/g7e/' | paste -sd' ')
[ "$rc" = 0 ] && [ "$launches" = "g7e.2xlarge-ap-northeast-2b g7e.2xlarge-ap-northeast-2a g7e.4xlarge-ap-northeast-2b" ] &&
  grep -q 'i-0migprobe g7e.4xlarge ap-northeast-2b' "$STUB/out/instance.txt" && grep -qx 'instance_type=g7e.4xlarge' "$STUB/out/verdict.txt" &&
  ok "no 2xlarge capacity in either zone: the 4xlarge in 2b, and the verdict says 4xlarge" || bad "with no 2xlarge capacity: rc $rc, launches '$launches', $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
scene; put denied.err "An error occurred (UnauthorizedOperation) when calling the RunInstances operation"
rule "ec2 run-instances*" "denied.err" 254; base_rules; evidence
session
[ "$rc" != 0 ] && [ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 1 ] && [[ "$out" == *"not capacity"* ]] &&
  ok "a refusal that is not capacity stops at the first candidate" || bad "after a non-capacity refusal: rc $rc, $(grep -c '^ec2 run-instances' "$STUB/calls.log") launch(es)"
kept_clean "a refused launch"
scene; put quota.err "An error occurred (MaxSpotInstanceCountExceeded) when calling the RunInstances operation: Max spot instance count exceeded"
rule "ec2 run-instances*" "quota.err" 254; base_rules; evidence
session
[ "$rc" != 0 ] && [ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 1 ] && [[ "$out" == *"not capacity"* ]] &&
  ok "a Spot quota refusal stops at the first candidate" || bad "after a Spot quota refusal: rc $rc, $(grep -c '^ec2 run-instances' "$STUB/calls.log") launch(es)"
grep -q 'no instance was launched' "$STUB/out/termination.txt" && ! grep -qE 'unresolved|TERMINATION UNCONFIRMED' "$STUB/out/termination.txt" &&
  ! grep -q '^ec2 describe-instances.*client-token' "$STUB/calls.log" &&
  ok "a Spot quota refusal is not a lost launch: no reconciliation, and nothing was launched" || bad "after a Spot quota refusal, termination.txt: $(paste -sd';' "$STUB/out/termination.txt")"
scene; put lost.err "An error occurred (RequestLimitExceeded) when calling the RunInstances operation: the answer was lost"
rule "ec2 run-instances*" "lost.err" 254; put lostid "i-0lost"; rule "ec2 describe-instances*client-token*" lostid; base_rules; evidence
session
grep -q 'i-0lost state=terminated' "$STUB/out/termination.txt" && ! grep -q 'no instance was launched' "$STUB/out/termination.txt" &&
  grep -q '^ec2 terminate-instances .*i-0lost' "$STUB/calls.log" &&
  ok "a lost launch that reconciliation finds is recorded, terminated and confirmed" || bad "after a reconciled launch, termination.txt: $(paste -sd';' "$STUB/out/termination.txt")"
scene; rule "ec2 run-instances*" "lost.err" 254; put lost.err "An error occurred (RequestLimitExceeded) when calling the RunInstances operation"; base_rules
session
[ "$rc" != 0 ] && grep -q 'is unresolved' "$STUB/out/termination.txt" && ! grep -q 'no instance was launched' "$STUB/out/termination.txt" &&
  ok "a lost launch that reconciliation cannot find is unresolved, not none" || bad "an unresolved launch: rc $rc, $(paste -sd';' "$STUB/out/termination.txt")"

# --- the On-Demand market ---------------------------------------------------------------------------------------
scene; base_rules; refused "an unknown market" "MIG_MARKET is 'reserved'; it is spot or on-demand" MIG_MARKET=reserved
scene; od_price g7e.2xlarge 5.2000000000; od_price g7e.4xlarge 5.5000000000; od_rules; base_rules
refused "On-Demand above the \$5.00 ceiling" "above the ceiling of \$5.00" MIG_MARKET=on-demand
scene; put odquota "4.0"; rule "service-quotas get-service-quota*L-DB2E81BA*" odquota; od_rules; base_rules
refused "too little On-Demand G and VT quota" "plus 8 is above the quota of 4.0" MIG_MARKET=on-demand
scene; od_rules; base_rules; evidence
session MIG_MARKET=on-demand
launch=$(grep '^ec2 run-instances' "$STUB/calls.log")
[ "$rc" = 0 ] && [ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 1 ] && [[ "$launch" == *"--instance-type g7e.2xlarge --subnet-id subnet-0b"* ]] &&
  [[ "$(grep -m1 '^ec2 describe-subnets' "$STUB/calls.log")" == *"availability-zone,Values=ap-northeast-2a"* ]] &&
  ok "On-Demand: one launch, g7e.2xlarge in 2a first" || bad "the On-Demand launch was: rc $rc, ${launch:0:200}"
grep -qx 'instance_type=g7e.2xlarge' "$STUB/out/verdict.txt" && ok "On-Demand: the verdict names the 2xlarge" || bad "the On-Demand verdict: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
[[ "$launch" != *"--instance-market-options"* ]] && [[ "$launch" == *"Key=study-deadline,Value="* ]] && [[ "$launch" == *"--security-group-ids sg-0probe"* ]] &&
  ok "On-Demand: no market options, and the same deadline tag and group" || bad "the On-Demand launch carries: ${launch:0:600}"
grep -q '^pricing get-products --region us-east-1 --service-code AmazonEC2 .*regionCode,Value=ap-northeast-2.*operatingSystem,Value=Linux.*tenancy,Value=Shared.*preInstalledSw,Value=NA.*capacitystatus,Value=Used' "$STUB/calls.log" &&
  ok "On-Demand: the price is read from the Pricing API in us-east-1 for Seoul, Linux, Shared, NA, Used" || bad "the pricing query was: $(grep '^pricing' "$STUB/calls.log" | head -1)"
grep -q '^service-quotas get-service-quota .*L-DB2E81BA' "$STUB/calls.log" && ! grep -q 'describe-spot-price-history' "$STUB/calls.log" &&
  ok "On-Demand: the On-Demand quota is read and no Spot price is" || bad "the On-Demand gates read the wrong things"
grep -qx 'market=on-demand' "$STUB/out/provenance.txt" && grep -qx 'ceiling=5.00' "$STUB/out/provenance.txt" &&
  ok "On-Demand: the market and ceiling are in the provenance" || bad "provenance: $(paste -sd';' "$STUB/out/provenance.txt")"
grep -q 'i-0migprobe state=terminated' "$STUB/out/termination.txt" && ok "On-Demand: the teardown is confirmed the same way" || bad "On-Demand termination: $(paste -sd';' "$STUB/out/termination.txt")"
kept_clean "an On-Demand probe"
scene; od_price g7e.2xlarge 5.0100000000; od_rules; put subnet_a "subnet-0a"; rule "ec2 describe-subnets*ap-northeast-2a*" subnet_a; base_rules; evidence
session MIG_MARKET=on-demand
[[ "$(grep '^ec2 run-instances' "$STUB/calls.log")" == *"--instance-type g7e.4xlarge --subnet-id subnet-0a"* ]] && [ "$(grep -c '^ec2 run-instances' "$STUB/calls.log")" = 1 ] &&
  grep -qx 'instance_type=g7e.4xlarge' "$STUB/out/verdict.txt" &&
  ok "On-Demand with the 2xlarge over the ceiling: the one launch is the 4xlarge in 2a, and the verdict says so" || bad "the launches were: $(grep '^ec2 run-instances' "$STUB/calls.log" | cut -c1-120 | paste -sd';')"

# --- the ways the end can go wrong -------------------------------------------------------------------------------
# The console fixture ends its lines with CR LF, as a serial console does.
scene; put refusedconsole $'ci-info: | ens5 | True | 192.0.2.10 | 255.255.240.0 |\r\nMIGPROBE|verdict|MIG_REFUSED|nvidia-smi -i 0 -mig 1 exited 3: Not Supported\r\nMIGPROBE|DONE\r'
rule "ec2 get-console-output*" refusedconsole; base_rules
session
grep -qx 'verdict=MIG_REFUSED' "$STUB/out/verdict.txt" && grep -qx 'source=the serial console only' "$STUB/out/verdict.txt" &&
  ok "no upload: the verdict comes from the console and says so" || bad "the console-only verdict: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
grep -q 'the wait ended: the console says done' "$STUB/session.out" && ok "the console's DONE ends the wait, CR and all" || bad "the wait ended: $(grep 'the wait ended' "$STUB/session.out")"
grep -q '^MIGPROBE|' "$STUB/out/console-migprobe.txt" && ! grep -qv '^MIGPROBE|' "$STUB/out/console-migprobe.txt" &&
  ok "only the probe's own console lines are kept" || bad "the kept console: $(paste -sd';' "$STUB/out/console-migprobe.txt" 2>/dev/null)"
kept_clean "a console-only probe"
scene; rule "s3api head-object*" none; base_rules
session
grep -qx 'verdict=MIG_OK' "$STUB/out/verdict.txt" && grep -qx 'source=the serial console only' "$STUB/out/verdict.txt" &&
  ok "the marker arrived and the evidence did not: the console is read and its verdict kept" || bad "a marker with no evidence: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
# A truncated archive whose verdict.txt unpacks before tar fails: the console's verdict is the one kept.
scene; rule "s3api head-object*" none; base_rules
mkdir -p "$STUB/ev/evidence"; printf 'verdict=MIG_REFUSED\ndetail=from a broken archive\n' >"$STUB/ev/evidence/verdict.txt"
head -c 400000 /dev/urandom >"$STUB/ev/evidence/zz-big.bin"
tar -czf "$STUB/whole.tgz" -C "$STUB/ev" evidence/verdict.txt evidence/zz-big.bin
head -c "$(( $(stat -c %s "$STUB/whole.tgz") / 2 ))" "$STUB/whole.tgz" >"$STUB/fixtures/evidence.tgz"
session
grep -qx 'verdict=MIG_OK' "$STUB/out/verdict.txt" && grep -qx 'source=the serial console only' "$STUB/out/verdict.txt" &&
  ok "a truncated upload is not the source; the console's verdict is" || bad "a truncated upload: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
scene; rule "s3api head-object*" none; base_rules
mkdir -p "$STUB/ev/evidence"; printf 'verdict=MIG_O' >"$STUB/ev/evidence/verdict.txt"; tar -czf "$STUB/fixtures/evidence.tgz" -C "$STUB/ev" evidence
session
grep -qx 'verdict=MIG_OK' "$STUB/out/verdict.txt" && grep -qx 'source=the serial console only' "$STUB/out/verdict.txt" &&
  ok "a cut verdict line in the upload is not the source; the console's verdict is" || bad "a cut upload verdict: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
scene; put doneonly 'MIGPROBE|DONE'; rule "ec2 get-console-output*" "console|doneonly"; base_rules
session
grep -qx 'verdict=MIG_OK' "$STUB/out/verdict.txt" && grep -qx 'source=the serial console only' "$STUB/out/verdict.txt" &&
  ok "a later console window with only DONE does not erase the verdict already seen" || bad "a console verdict then DONE only: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
# One window shows the verdict and the next only DONE, with no marker and the instance still running: DONE ends the wait.
scene; put verdictonly 'MIGPROBE|verdict|MIG_OK|MIG enabled on boot 1; 2 MIG device(s) with 2g.48gb; cuda=pass'
put doneonly 'MIGPROBE|DONE'; put running "running"
rule "ec2 get-console-output*" "verdictonly|doneonly"; rule "ec2 describe-instances*State.Name*" "running|terminated"; base_rules
session
grep -q 'the wait ended: the console says done' "$STUB/session.out" && grep -qx 'verdict=MIG_OK' "$STUB/out/verdict.txt" &&
  ok "a verdict in one console window and DONE in the next: the wait ends on DONE and the verdict is kept" || bad "verdict then DONE: $(grep 'the wait ended' "$STUB/session.out"); $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
scene; rule "s3api head-object*" none; base_rules; evidence; : >"$STUB/term-on-download"
session
fetched=$(cat "$STUB/fetch-path" 2>/dev/null)
[ "$rc" = 143 ] && [ -n "$fetched" ] && [ ! -e "$(dirname "$fetched")" ] &&
  ok "a TERM as the download lands: the teardown removes the raw archive's directory" || bad "a TERM during the download: rc $rc, $fetched $( [ -e "$fetched" ] && echo still there)"
scene; base_rules; evidence
session OUT="$STUB/out x;y"
envblock=$(sed -n "/^cat >\/var\/lib\/migprobe\/env <<'MIGPROBE_ENV'$/,/^MIGPROBE_ENV$/p" "$STUB/out x;y/user-data.sh" | sed '1d;$d')
mkdir -p "$STUB/src"
prefix=$(cd "$STUB/src" && printf '%s\n' "$envblock" >env && env -i PATH=/usr/bin:/bin bash -c '. ./env 2>/dev/null; printf %s "$PREFIX"')
[ "$rc" = 0 ] && [[ "$prefix" =~ ^[0-9A-Za-z-]+$ ]] && [ -z "$(ls -A "$STUB/src" | grep -vx env)" ] &&
  ok "an output directory named with a space and a ';': the instance sources a whole, inert prefix ($prefix)" || bad "with OUT='out x;y': rc $rc, the instance would read PREFIX='$prefix'"
scene; put quiet "ci-info: nothing from the probe"; rule "ec2 get-console-output*" quiet; base_rules
session
grep -qx 'verdict=INCONCLUSIVE' "$STUB/out/verdict.txt" && ok "nothing came back: INCONCLUSIVE" || bad "with nothing back: $(paste -sd';' "$STUB/out/verdict.txt" 2>/dev/null)"
scene; put running "running"; rule "ec2 describe-instances*State.Name*" running; base_rules; evidence
session
[ "$rc" != 0 ] && grep -q 'TERMINATION UNCONFIRMED' "$STUB/out/termination.txt" && ok "an instance still running fails the probe" || bad "an instance still running exited $rc"
scene; put leftover "i-0other"; rule "ec2 describe-instances*tag:purpose*" "none|leftover"; base_rules; evidence
session
[ "$rc" != 0 ] && grep -q 'purpose=mig-probe: i-0other' "$STUB/out/termination.txt" && ok "another live probe instance at the end fails the probe" || bad "a leftover instance exited $rc"

if [[ $fails -ne 0 ]]; then
  echo "check-mig-probe-session: $fails failure(s)"
  exit 1
fi
echo "check-mig-probe-session: all checks passed"
