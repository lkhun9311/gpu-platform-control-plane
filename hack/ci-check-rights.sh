#!/usr/bin/env bash
# Stops a CI plan or apply before Terraform starts when infra/aws/bootstrap has not been applied with this branch's rights.
#
#   hack/ci-check-rights.sh plan|apply
#
#   env: LAB_ACCOUNT_ID, TF_VAR_permissions_boundary_name, TF_VAR_cluster_key_alias, and TF_VAR_cluster_name when it is not the default
#
# An apply that met a missing right halfway would leave a NAT gateway or a control plane behind, billing by the hour.
# So the role's policies, the boundary and the cluster's key are looked for first, with reads alone.
# An apply also stops over a running cluster whose secrets another key encrypts.
# destroy.yml does not run this: a teardown makes nothing, and stopping it would keep the cluster billing.
set -euo pipefail

die() {
  echo "::error::$*. Apply infra/aws/bootstrap first: infra/aws/bootstrap/README.md, section 'Order of a change to the CI rights'"
  exit 1
}

# The keys of the module's two outputs; hack/test/check-ci-policies.sh compares them with what the module renders.
case "${1:-}" in
  plan) want="read state" ;;
  apply) want="cluster identity network read state" ;;
  *)
    echo "usage: hack/ci-check-rights.sh plan|apply" >&2
    exit 2
    ;;
esac
role="gpu-platform-ci-$1"
: "${LAB_ACCOUNT_ID:?hack/ci-lab-env.sh checks it first}"
[[ -n "${TF_VAR_permissions_boundary_name:-}" ]] || die "the workflow names no permissions boundary"
[[ -n "${TF_VAR_cluster_key_alias:-}" ]] || die "the workflow names no key for the cluster"

# A read that fails is not an answer, so its own message is shown and the job stops.
held=$(aws iam list-attached-role-policies --role-name "$role" --query 'AttachedPolicies[].PolicyName' --output text) ||
  die "the policies of $role could not be read"
held=" $(tr -s '[:space:]' ' ' <<<"$held") "
missing=""
for p in $want; do
  [[ "$held" == *" $role-$p "* ]] || missing+=" $role-$p"
done
[[ -z "$missing" ]] || die "$role lacks:$missing"

aws iam get-policy --policy-arn "arn:aws:iam::$LAB_ACCOUNT_ID:policy/$TF_VAR_permissions_boundary_name" >/dev/null ||
  die "the permissions boundary $TF_VAR_permissions_boundary_name could not be read"
key=$(aws kms describe-key --key-id "$TF_VAR_cluster_key_alias" --query 'KeyMetadata.[KeyState,Arn]' --output text) ||
  die "the key $TF_VAR_cluster_key_alias could not be read"
read -r state key_arn <<<"$key"
[[ "$state" == Enabled ]] || die "the key $TF_VAR_cluster_key_alias is $state"
[[ "$key_arn" == arn:*:key/* ]] || die "the key $TF_VAR_cluster_key_alias came back without an ARN"

# EKS cannot change a cluster's key, and the AWS provider neither replaces the cluster nor reports the difference.
# Terraform would still remove the key a laptop session made, because the configuration no longer has it.
# That is the key in use, and a key scheduled for deletion is disabled at once, so the apply must not start.
if [[ "$1" == apply ]]; then
  cluster="${TF_VAR_cluster_name:-gpu-platform}"
  if used=$(aws eks describe-cluster --name "$cluster" --query 'cluster.encryptionConfig[].provider.keyArn' --output text 2>&1); then
    if [[ "$used" != "$key_arn" ]]; then
      echo "::error::the running cluster $cluster encrypts its secrets with '${used:-no key}', not with $TF_VAR_cluster_key_alias." \
        "An apply would schedule the key in use for deletion. Destroy that cluster first, or change it from where it was made"
      exit 1
    fi
  elif [[ "$used" != *ResourceNotFoundException* ]]; then
    # Not knowing whether a cluster runs is not the same as there being none.
    echo "::error::whether the cluster $cluster exists could not be read: $used"
    exit 1
  fi
fi
echo "$role holds its policies, and the boundary and the cluster's key exist"
