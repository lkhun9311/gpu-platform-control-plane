#!/usr/bin/env bash
# Hands a CI job's later Terraform steps the lab's coordinates, from the repository's secrets.
#
#   env: LAB_ACCOUNT_ID, TF_STATE_KMS_KEY, and optionally TF_STATE_BUCKET (all secrets)
#   writes TF_VAR_allowed_account_ids, TF_STATE_BUCKET and TF_STATE_KMS_KEY to $GITHUB_ENV
#
# The stacks' allowed_account_ids has no default, because this repository is public.
# A job without LAB_ACCOUNT_ID fails here, by name, rather than at a Terraform prompt that -input=false turns into a
# vaguer error.
# The nightly destroy fails the same way, so the secret must exist before this reaches main.
#
# The bucket is gpu-platform-tfstate-<account> by this repository's convention, so it is derived from the assumed role
# when TF_STATE_BUCKET is not set.
# allowed_account_ids is never derived that way: it is the check that the assumed role is in the right account.
# The KMS key stays a secret, because the S3 backend documents kms_key_id as a key ARN and not an alias.
set -euo pipefail

: "${GITHUB_ENV:?this runs inside a GitHub Actions job}"
if [[ ! "${LAB_ACCOUNT_ID:-}" =~ ^[0-9]{12}$ ]]; then
  echo "::error::the LAB_ACCOUNT_ID secret is missing or is not a twelve-digit account; allowed_account_ids has no default"
  exit 1
fi
if [[ -z "${TF_STATE_KMS_KEY:-}" ]]; then
  echo "::error::the TF_STATE_KMS_KEY secret is missing"
  exit 1
fi
bucket="${TF_STATE_BUCKET:-}"
if [[ -z "$bucket" ]]; then
  caller="$(aws sts get-caller-identity --query Account --output text)"
  # A derived value is not a secret, so Actions would print it unless it is masked by hand.
  echo "::add-mask::$caller"
  bucket="gpu-platform-tfstate-$caller"
  echo "::add-mask::$bucket"
fi
{
  printf 'TF_VAR_allowed_account_ids=["%s"]\n' "$LAB_ACCOUNT_ID"
  printf 'TF_STATE_BUCKET=%s\n' "$bucket"
  printf 'TF_STATE_KMS_KEY=%s\n' "$TF_STATE_KMS_KEY"
} >>"$GITHUB_ENV"
echo "the lab's coordinates are set for the Terraform steps"
