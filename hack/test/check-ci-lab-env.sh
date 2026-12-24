#!/usr/bin/env bash
# Checks hack/ci-lab-env.sh against a fake aws: every job, the nightly destroy included, refuses without LAB_ACCOUNT_ID,
# TF_STATE_KMS_KEY or TF_STATE_BUCKET.
# The owner chose a red nightly run over a destroy whose account check was taken from the role it checks (2026-12-21).
#
# The fake account is assembled at run time, so this file holds no twelve-digit literal.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A caller's own secret must not leak into the cases, each of which says whether it sets one.
unset LAB_ACCOUNT_ID
acct="1111""22223333"
mkdir -p "$work/bin"
cat >"$work/bin/aws" <<'EOF'
#!/bin/bash
case "$*" in "sts get-caller-identity"*) echo "$FAKE_ACCOUNT" ;; *) exit 1 ;; esac
EOF
chmod +x "$work/bin/aws"

# run ARGS...: runs the script with the fake aws and a fresh GITHUB_ENV, and prints its output, the env file and the status.
run() {
  : >"$work/github.env"
  env -u TF_STATE_BUCKET PATH="$work/bin:$PATH" FAKE_ACCOUNT="$acct" GITHUB_ENV="$work/github.env" \
    TF_STATE_KMS_KEY=key-arn "$@" 2>&1
  echo "rc=$?"
  cat "$work/github.env"
}

out="$(run hack/ci-lab-env.sh)"
[[ "$out" == *"::error::the LAB_ACCOUNT_ID secret is missing"*"Required repository secrets"*"rc=1"* &&
  "$out" != *"allowed_account_ids="* ]] &&
  ok "plan and apply refuse without LAB_ACCOUNT_ID, naming the secret and the README section" || bad "strict, missing: $out"

# The destroy refuses the same way, so the nightly run goes red and its failure notice fires.
# Taking the account from the assumed role would make allowed_account_ids agree with whatever role it was given.
# destroy.yml runs the script exactly as plan and apply do, which the workflow check below pins.
out="$(LAB_ACCOUNT_ID="not-an-account" run hack/ci-lab-env.sh)"
[[ "$out" == *"::error::the LAB_ACCOUNT_ID secret is missing or is not a twelve-digit account"*"rc=1"* &&
  "$out" != *"::add-mask::$acct"* ]] && ok "a malformed LAB_ACCOUNT_ID is refused and the role's account is never taken" ||
  bad "malformed: $out"

out="$(LAB_ACCOUNT_ID="9999""88887777" run TF_STATE_BUCKET=state-bucket hack/ci-lab-env.sh)"
[[ "$out" == *"rc=0"*"TF_VAR_allowed_account_ids=[\"9999""88887777\"]"*"TF_STATE_BUCKET=state-bucket"* && "$out" != *"::warning::"* ]] &&
  ok "the secret's account is passed, so a role in another account is refused by Terraform" || bad "set: $out"

# Bootstrap accepts any state_bucket_name, so a bucket name guessed from the account could point at a bucket that is not
# the state, and a destroy would then find no resources and leave the cluster billing.
# The script refuses instead, and never asks the assumed role for an account to build a name from.
out="$(LAB_ACCOUNT_ID="9999""88887777" run hack/ci-lab-env.sh)"
[[ "$out" == *"::error::the TF_STATE_BUCKET secret is missing"*"Required repository secrets"*"rc=1"* &&
  "$out" != *"TF_STATE_BUCKET="* && "$out" != *"$acct"* ]] &&
  ok "every job, the destroy included, refuses without TF_STATE_BUCKET and derives no name" || bad "no bucket: $out"

# Both backends set encrypt = true, and without kms_key_id Terraform asks S3 for AES256 on the lock file.
# The state bucket's policy denies every write that is not aws:kms, so a destroy without the key could not even lock.
out="$(LAB_ACCOUNT_ID="9999""88887777" run TF_STATE_BUCKET=state-bucket env -u TF_STATE_KMS_KEY hack/ci-lab-env.sh)"
[[ "$out" == *"::error::the TF_STATE_KMS_KEY secret is missing"*"Required repository secrets"*"rc=1"* &&
  "$out" != *"TF_STATE_KMS_KEY="* ]] && ok "every job, the destroy included, refuses without TF_STATE_KMS_KEY" || bad "no key: $out"
command grep -qF 'values   = ["aws:kms"]' infra/aws/bootstrap/s3.tf &&
  ok "the state bucket still denies writes that are not aws:kms, which is why the key is required" ||
  bad "infra/aws/bootstrap/s3.tf no longer pins aws:kms; revisit whether TF_STATE_KMS_KEY must be required"

for flag in --derive-account --destroy; do
  out="$(LAB_ACCOUNT_ID="9999""88887777" run hack/ci-lab-env.sh "$flag")"
  [[ "$out" == *"takes no arguments"*"rc=2"* ]] && ok "the retired $flag is refused rather than ignored" || bad "flag $flag: $out"
done

# Every workflow runs the same strict script, with no flag that could loosen it.
lines=$(command grep -hF 'run: hack/ci-lab-env.sh' .github/workflows/destroy.yml .github/workflows/infra.yml)
[[ -n "$lines" && "$(command grep -c 'run: hack/ci-lab-env.sh$' <<<"$lines")" == "$(wc -l <<<"$lines")" ]] &&
  command grep -qF 'run: hack/ci-lab-env.sh' .github/workflows/destroy.yml &&
  ok "destroy, plan and apply all run hack/ci-lab-env.sh without a flag" || bad "workflows: $lines"

command grep -qF -- '- `LAB_ACCOUNT_ID` (required' infra/aws/bootstrap/README.md &&
  command grep -qF -- '- `TF_STATE_KMS_KEY` (required' infra/aws/bootstrap/README.md &&
  command grep -qF -- '- `TF_STATE_BUCKET` from output `state_bucket` (required' infra/aws/bootstrap/README.md &&
  ok "the bootstrap README lists LAB_ACCOUNT_ID, TF_STATE_KMS_KEY and TF_STATE_BUCKET as required" ||
  bad "the bootstrap README does not list all three as required"

if ((fails)); then
  echo "check-ci-lab-env: $fails check(s) failed"
  exit 1
fi
echo "check-ci-lab-env: all checks passed"
