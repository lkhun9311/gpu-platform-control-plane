#!/usr/bin/env bash
# Checks hack/ci-lab-env.sh against a fake aws: plan and apply refuse without LAB_ACCOUNT_ID, and the nightly destroy
# does not, because a teardown that stops on a missing secret leaves the cluster billing.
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
[[ "$out" == *"LAB_ACCOUNT_ID secret is missing"*"rc=1"* && "$out" != *"allowed_account_ids="* ]] &&
  ok "plan and apply refuse without LAB_ACCOUNT_ID, since allowed_account_ids is their account check" ||
  bad "strict, missing: $out"

out="$(run hack/ci-lab-env.sh --derive-account)"
[[ "$out" == *"::warning::"*"LAB_ACCOUNT_ID"*"rc=0"*"TF_VAR_allowed_account_ids=[\"$acct\"]"* &&
  "$out" == *"::add-mask::$acct"$'\n'* && "$out" == *"TF_STATE_BUCKET=gpu-platform-tfstate-$acct"* ]] &&
  ok "the destroy takes the assumed role's account without the secret, masks it and warns" || bad "derive, missing: $out"

out="$(LAB_ACCOUNT_ID="9999""88887777" run hack/ci-lab-env.sh --derive-account)"
[[ "$out" == *"rc=0"*"TF_VAR_allowed_account_ids=[\"9999""88887777\"]"* && "$out" != *"::warning::"* ]] &&
  ok "a set LAB_ACCOUNT_ID still wins in the destroy, so a wrong role is refused by Terraform" || bad "derive, set: $out"

# The destroy passed an empty key to terraform init before this script existed, so a missing one still does not stop it.
out="$(TF_STATE_KMS_KEY= run env -u TF_STATE_KMS_KEY hack/ci-lab-env.sh --derive-account)"
[[ "$out" == *"::warning::"*"TF_STATE_KMS_KEY"*"rc=0"*"TF_STATE_KMS_KEY="* ]] &&
  ok "the destroy goes on without TF_STATE_KMS_KEY, and warns" || bad "derive, no key: $out"
out="$(run env -u TF_STATE_KMS_KEY hack/ci-lab-env.sh)"
[[ "$out" == *"TF_STATE_KMS_KEY secret is missing"*"rc=1"* ]] && ok "plan and apply still refuse without TF_STATE_KMS_KEY" ||
  bad "strict, no key: $out"

# The fallback is for the destroy only; plan and apply keep the account check.
destroy_line=$(command grep -F 'run: hack/ci-lab-env.sh' .github/workflows/destroy.yml)
infra_lines=$(command grep -F 'run: hack/ci-lab-env.sh' .github/workflows/infra.yml)
[[ "$destroy_line" == *"--derive-account"* && -n "$infra_lines" && "$infra_lines" != *"--derive-account"* ]] &&
  ok "only the destroy workflow passes --derive-account" || bad "workflows: destroy='$destroy_line' infra='$infra_lines'"

command grep -qF '`LAB_ACCOUNT_ID`' infra/aws/bootstrap/README.md &&
  ok "the bootstrap README names the LAB_ACCOUNT_ID secret" || bad "the bootstrap README does not name LAB_ACCOUNT_ID"

if ((fails)); then
  echo "check-ci-lab-env: $fails check(s) failed"
  exit 1
fi
echo "check-ci-lab-env: all checks passed"
