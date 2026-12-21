#!/usr/bin/env bash
# Hands a CI job's later Terraform steps the lab's coordinates, from the repository's secrets.
#
#   hack/ci-lab-env.sh                    # plan and apply: LAB_ACCOUNT_ID is required
#   hack/ci-lab-env.sh --derive-account   # the nightly destroy: without it, the assumed role's account is used
#
#   env: LAB_ACCOUNT_ID, TF_STATE_KMS_KEY, and optionally TF_STATE_BUCKET (all secrets)
#   writes TF_VAR_allowed_account_ids, TF_STATE_BUCKET and TF_STATE_KMS_KEY to $GITHUB_ENV
#
# The stacks' allowed_account_ids has no default, because this repository is public.
# A plan or apply without LAB_ACCOUNT_ID fails here, by name, rather than at a Terraform prompt that -input=false turns
# into a vaguer error.
# The destroy does not fail that way, because a teardown that stops on a missing secret leaves the cluster billing.
# It falls back to the account of the role it assumed and warns, since destroying in that role's own account is all it can do.
# A LAB_ACCOUNT_ID that is set still wins there, so a role in the wrong account is refused by Terraform as before.
#
# The bucket is gpu-platform-tfstate-<account> by this repository's convention, so it is derived from the assumed role
# when TF_STATE_BUCKET is not set.
# For plan and apply, allowed_account_ids is never derived that way: it is the check that the assumed role is in the right account.
# The KMS key stays a secret, because the S3 backend documents kms_key_id as a key ARN and not an alias.
set -euo pipefail

derive=0
case "${1:-}" in
  "") ;;
  --derive-account) derive=1 ;;
  *) echo "::error::unknown argument '$1'; the only one is --derive-account" >&2; exit 2 ;;
esac

: "${GITHUB_ENV:?this runs inside a GitHub Actions job}"
if [[ -z "${TF_STATE_KMS_KEY:-}" ]]; then
  if ((!derive)); then
    echo "::error::the TF_STATE_KMS_KEY secret is missing"
    exit 1
  fi
  # The destroy handed terraform init an empty key before this script existed, so a missing one is a warning there.
  echo "::warning::the TF_STATE_KMS_KEY secret is missing, so the destroy initialises its backend without kms_key_id; add the secret (infra/aws/bootstrap/README.md)"
fi
caller=""
# load_caller: sets caller to the assumed role's account, read once and masked.
# A derived value is not a secret, so Actions would print it unless it is masked by hand.
load_caller() {
  if [[ -z "$caller" ]]; then
    caller="$(aws sts get-caller-identity --query Account --output text)"
    echo "::add-mask::$caller"
  fi
}
account="${LAB_ACCOUNT_ID:-}"
if [[ ! "$account" =~ ^[0-9]{12}$ ]]; then
  if ((!derive)); then
    echo "::error::the LAB_ACCOUNT_ID secret is missing or is not a twelve-digit account; allowed_account_ids has no default"
    exit 1
  fi
  load_caller
  account="$caller"
  echo "::warning::the LAB_ACCOUNT_ID secret is missing or malformed, so the destroy runs in the assumed role's own account; add the secret (infra/aws/bootstrap/README.md)"
fi
bucket="${TF_STATE_BUCKET:-}"
if [[ -z "$bucket" ]]; then
  load_caller
  bucket="gpu-platform-tfstate-$caller"
  echo "::add-mask::$bucket"
fi
{
  printf 'TF_VAR_allowed_account_ids=["%s"]\n' "$account"
  printf 'TF_STATE_BUCKET=%s\n' "$bucket"
  printf 'TF_STATE_KMS_KEY=%s\n' "${TF_STATE_KMS_KEY:-}"
} >>"$GITHUB_ENV"
echo "the lab's coordinates are set for the Terraform steps"
