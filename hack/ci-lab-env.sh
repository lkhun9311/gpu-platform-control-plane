#!/usr/bin/env bash
# Hands a CI job's later Terraform steps the lab's coordinates, from the repository's secrets.
#
#   hack/ci-lab-env.sh   # plan, apply and the nightly destroy alike
#
#   env: LAB_ACCOUNT_ID, TF_STATE_KMS_KEY, and optionally TF_STATE_BUCKET (all secrets)
#   writes TF_VAR_allowed_account_ids, TF_STATE_BUCKET and TF_STATE_KMS_KEY to $GITHUB_ENV
#
# The stacks' allowed_account_ids has no default, because this repository is public.
# Every job without LAB_ACCOUNT_ID fails here, by name, the nightly destroy included (owner's decision, 2026-12-21).
# Deriving it from the assumed role would make the account check agree with whatever role the job was given.
# A red nightly run fires its failure notice, which is how a missing secret gets seen before the cluster bills for long.
#
# The bucket is gpu-platform-tfstate-<account> by this repository's convention, so it is derived from the assumed role
# when TF_STATE_BUCKET is not set.
# allowed_account_ids is never derived that way: it is the check that the assumed role is in the right account.
# The KMS key stays a secret, because the S3 backend documents kms_key_id as a key ARN and not an alias.
# Every job needs it, the destroy included: both backends set encrypt = true, so without it Terraform asks for AES256.
# infra/aws/bootstrap/s3.tf denies every state write that is not aws:kms, and the lock file is such a write.
set -euo pipefail

# An argument that loosened a check is what this script had twice, so it refuses any argument rather than ignore one.
if (($#)); then
  echo "::error::hack/ci-lab-env.sh takes no arguments, and got '$1'" >&2
  exit 2
fi

: "${GITHUB_ENV:?this runs inside a GitHub Actions job}"
readme="infra/aws/bootstrap/README.md, section 'Required repository secrets and variables'"
if [[ ! "${LAB_ACCOUNT_ID:-}" =~ ^[0-9]{12}$ ]]; then
  echo "::error::the LAB_ACCOUNT_ID secret is missing or is not a twelve-digit account; allowed_account_ids has no default. Add it as described in $readme"
  exit 1
fi
if [[ -z "${TF_STATE_KMS_KEY:-}" ]]; then
  echo "::error::the TF_STATE_KMS_KEY secret is missing, and the state bucket refuses writes without it. Add it as described in $readme"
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
