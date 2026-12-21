#!/usr/bin/env bash
# Checks hack/ci-lab-env.sh against a fake aws: every job refuses without LAB_ACCOUNT_ID, the nightly destroy included.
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
out="$(run hack/ci-lab-env.sh --destroy)"
[[ "$out" == *"::error::the LAB_ACCOUNT_ID secret is missing"*"Required repository secrets"*"rc=1"* &&
  "$out" != *"allowed_account_ids="* && "$out" != *"::add-mask::$acct"* ]] &&
  ok "the destroy refuses without LAB_ACCOUNT_ID and never takes the role's account" || bad "destroy, missing: $out"
out="$(LAB_ACCOUNT_ID="not-an-account" run hack/ci-lab-env.sh --destroy)"
[[ "$out" == *"::error::the LAB_ACCOUNT_ID secret is missing or is not a twelve-digit account"*"rc=1"* ]] &&
  ok "the destroy refuses a malformed LAB_ACCOUNT_ID too" || bad "destroy, malformed: $out"

out="$(LAB_ACCOUNT_ID="9999""88887777" run hack/ci-lab-env.sh --destroy)"
[[ "$out" == *"rc=0"*"TF_VAR_allowed_account_ids=[\"9999""88887777\"]"* && "$out" != *"::warning::"* ]] &&
  ok "the destroy passes the secret's account, so a role in another account is refused by Terraform" || bad "destroy, set: $out"

# A missing key cannot point the destroy at another account, since allowed_account_ids still comes from the secret.
# The destroy passed an empty key to terraform init before this script existed, so it warns there rather than stopping.
out="$(LAB_ACCOUNT_ID="9999""88887777" run env -u TF_STATE_KMS_KEY hack/ci-lab-env.sh --destroy)"
[[ "$out" == *"::warning::"*"TF_STATE_KMS_KEY"*"rc=0"*"TF_STATE_KMS_KEY="* ]] &&
  ok "the destroy goes on without TF_STATE_KMS_KEY, and warns" || bad "destroy, no key: $out"
out="$(LAB_ACCOUNT_ID="9999""88887777" run env -u TF_STATE_KMS_KEY hack/ci-lab-env.sh)"
[[ "$out" == *"TF_STATE_KMS_KEY secret is missing"*"rc=1"* ]] && ok "plan and apply still refuse without TF_STATE_KMS_KEY" ||
  bad "strict, no key: $out"
out="$(run hack/ci-lab-env.sh --derive-account)"
[[ "$out" == *"unknown argument"*"rc=2"* ]] && ok "the old --derive-account is refused rather than ignored" || bad "old flag: $out"

# Only the destroy passes --destroy; plan and apply keep the key check too.
destroy_line=$(command grep -F 'run: hack/ci-lab-env.sh' .github/workflows/destroy.yml)
infra_lines=$(command grep -F 'run: hack/ci-lab-env.sh' .github/workflows/infra.yml)
[[ "$destroy_line" == *"hack/ci-lab-env.sh --destroy" && -n "$infra_lines" && "$infra_lines" != *"--destroy"* ]] &&
  ok "only the destroy workflow passes --destroy" || bad "workflows: destroy='$destroy_line' infra='$infra_lines'"

command grep -qF -- '- `LAB_ACCOUNT_ID` (required' infra/aws/bootstrap/README.md &&
  ok "the bootstrap README lists LAB_ACCOUNT_ID as required" || bad "the bootstrap README does not list LAB_ACCOUNT_ID as required"

if ((fails)); then
  echo "check-ci-lab-env: $fails check(s) failed"
  exit 1
fi
echo "check-ci-lab-env: all checks passed"
