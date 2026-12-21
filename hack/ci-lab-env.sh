#!/usr/bin/env bash
# Hands a CI job's later Terraform steps the lab's coordinates, from the repository's secrets.
#
#   hack/ci-lab-env.sh            # plan and apply
#   hack/ci-lab-env.sh --destroy  # the nightly destroy: a missing TF_STATE_KMS_KEY warns instead of failing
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
# The destroy may go on without it, since it cannot point the run at another account while allowed_account_ids holds.
set -euo pipefail

destroy=0
case "${1:-}" in
  "") ;;
  --destroy) destroy=1 ;;
  *) echo "::error::unknown argument '$1'; the only one is --destroy" >&2; exit 2 ;;
esac

: "${GITHUB_ENV:?this runs inside a GitHub Actions job}"
readme="infra/aws/bootstrap/README.md, section 'Required repository secrets and variables'"
if [[ ! "${LAB_ACCOUNT_ID:-}" =~ ^[0-9]{12}$ ]]; then
  echo "::error::the LAB_ACCOUNT_ID secret is missing or is not a twelve-digit account; allowed_account_ids has no default. Add it as described in $readme"
  exit 1
fi
if [[ -z "${TF_STATE_KMS_KEY:-}" ]]; then
  if ((!destroy)); then
    echo "::error::the TF_STATE_KMS_KEY secret is missing. Add it as described in $readme"
    exit 1
  fi
  # The destroy handed terraform init an empty key before this script existed, so a missing one is a warning there.
  echo "::warning::the TF_STATE_KMS_KEY secret is missing, so the destroy initialises its backend without kms_key_id. Add it as described in $readme"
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
  printf 'TF_STATE_KMS_KEY=%s\n' "${TF_STATE_KMS_KEY:-}"
} >>"$GITHUB_ENV"
echo "the lab's coordinates are set for the Terraform steps"
