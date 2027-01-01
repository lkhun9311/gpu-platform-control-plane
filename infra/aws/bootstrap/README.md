# infra/aws/bootstrap

Creates the Terraform state backend (S3, locking on a state-adjacent object), the GitHub OIDC provider,
the CI IAM roles, the KMS key of clusters made in CI, and the ECR repository. This root is the chicken-and-egg base:
it begins on local state, then migrates into the bucket it just created.

This root **is applied**, and is the one piece of AWS that stays applied between sessions: the state bucket,
its KMS key, the CI clusters' KMS key, the GitHub OIDC provider, the three CI roles, the ECR repositories and the budget. Everything
else in `infra/aws/` is built ephemeral and torn down. The procedure below is how it was created and how it
would be recreated, not a description of something that has yet to happen.

## One-time bootstrap

```bash
cd infra/aws/bootstrap

# 1. Create the backend on local state.
terraform init
terraform apply \
  -var 'state_bucket_name=<globally-unique-name>' \
  -var 'github_repo=<owner>/<name>' \
  -var "github_repository_id=$(gh api repos/<owner>/<name> --jq .id)" \
  -var "github_repository_owner_id=$(gh api repos/<owner>/<name> --jq .owner.id)" \
  -var 'allowed_account_ids=["<gpu-lab-account>"]' \
  -var 'budget_notification_emails=["you@example.com"]'

# ALWAYS pass budget_notification_emails, on every apply and not only the first.
#
# The budget's notifications are dynamic blocks gated on that list, and it defaults to empty. Omitting it
# does not leave the existing alerts alone: Terraform sees a budget with no notifications configured and
# deletes the ones the account has. The command above without that last line removes every cost alert on
# this account as a side effect of whatever else the apply was for.
#
# This nearly happened on 2026-09-04. A plan for three unrelated ECR repositories showed all three
# notifications queued for deletion, including the 10 percent one that had, the day before, delivered the
# alert revealing the month at 14.56 dollars against a running estimate of about 8.

# 2. Migrate the local state into the bucket just created.
#
# Done for this account on 2026-08-29. backend.tf is committed; bucket and kms_key_id are deliberately
# absent from it, because they are account coordinates and this repository is public. Supply them here.
terraform init -migrate-state \
  -backend-config="bucket=$(terraform output -raw state_bucket)" \
  -backend-config="kms_key_id=$(terraform output -raw state_kms_key_arn)"

# 3. Remove the emptied local state. terraform leaves terraform.tfstate.backup; keep it until the S3 state
#    has been read by a real plan, then delete it. A stale local state is the one way this migration can be
#    undone by accident.
rm -f terraform.tfstate
```

After migration, `bootstrap` is applied only to rotate identity or the registry,
never on routine cluster work.

## Required GitHub Environment protection (one-time, manual)

The apply role's OIDC trust condition pins the sub to
`repo:<owner/name>:environment:infra-apply`. That condition denies applies from
forked PRs and non-main branches only when the GitHub Environment enforces it.
In the repository settings, create an Environment named `infra-apply` with:

- a deployment branch policy restricting deployments to the `main` branch, and
- at least one required reviewer.

Without this Environment protection, the sub condition alone does not prevent a
workflow edited in a fork from assuming the apply role.

## What the CI roles may do

`ci-policies/` renders the policies of the plan and apply roles, each action beside the resource type that needs it.
The plan role reads the cluster root's resource types, that root's state and its lock.
The apply role adds the changes those types need, limited by region, by name and by the `project` tag.

An IAM role made in CI must carry the `gpu-platform-ci-boundary` permissions boundary.
Whatever is attached to such a role or written into it, the role acts in this region alone.
It changes only what carries the project's tag, the cluster's name or a CSI driver's tag, and uses no KMS key but the cluster's.
`infra.yml` and `destroy.yml` pass the boundary's name as `permissions_boundary_name`.
A run from a laptop passes none, plans the roles it always did, and prints a warning that says so.

The CI apply role makes no KMS key.
A cluster made in CI encrypts its secrets with this root's `alias/gpu-platform-cluster` key, and a cluster made from a laptop still makes its own.
EKS cannot change a cluster's key, so do not run a CI apply over a cluster a laptop made.
Terraform would leave the cluster as it is and schedule its own key for deletion, which disables the key while the cluster still needs it.
`hack/ci-check-rights.sh apply` stops when the running cluster's key is not `alias/gpu-platform-cluster`; destroy that cluster first.

Tags are written on a resource while it is created, or on one that already carries the project tag.
The group EKS makes for the cluster is the one other case, and it is held to the tag EKS puts on it.
So a CI run leaves the VPC's default route table, network ACL and security group as AWS made them.

These rights are wider than one resource, because the service gives nothing narrower to name:

- the `Describe*`, `List*` and quota reads, which take no resource, are limited to the region;
- the reads of a KMS key's metadata cover every key of the region, because KMS may apply a new key's tags to authorization minutes late and a refused read stops a teardown;
- `eks:CreateCluster` and `elasticfilesystem:CreateFileSystem` name a resource that does not exist yet, so they are limited to the region and to requests that carry the project tag;
- `ec2:RunInstances` is limited to launches from this project's launch templates, which is what EC2 checks when EKS makes a node group from one.

A new resource type in the cluster root needs its actions added there, or the CI apply stops at it with `AccessDenied`.
`bash hack/test/check-ci-policies.sh` checks the rendered documents without AWS.
It compares them with the calls the AWS provider makes for each resource type of the cluster root and its modules, and it downloads those modules.

### Order of a change to the CI rights

Apply this root first, and merge the workflow or cluster change that needs it second.

1. Apply the policies, the boundary and the key from the branch, adding them beside what the roles already hold.
2. Merge the branch. `infra.yml` runs `hack/ci-check-rights.sh` before Terraform, so a plan or an apply stops, with nothing created, while the role lacks one of its policies or the boundary or the key does not exist.
3. Take away what the roles no longer need, only when a plan has passed.

In the other order the plan and apply jobs stay red until this root is applied.
`destroy.yml` does not run the check, because stopping a teardown would keep the cluster billing.
The check looks for the policies by name; a change inside one is not seen by it, so apply this root for that too before merging.

## Unattended teardown note

`destroy.yml` runs on a nightly schedule but uses the `infra-apply` environment
so its OIDC token can assume the apply role. If `infra-apply` requires a
reviewer, the scheduled teardown will pause for manual approval. For fully
unattended teardown, provision a separate `infra-destroy` environment and a
dedicated destroy role whose trust pins `sub` to that environment, without a
reviewer gate.

## Required repository secrets and variables (one-time, manual)

After `terraform apply` of this bootstrap root, set these in the GitHub repo so
the workflows can assume the roles and complete the cluster backend:

Secrets:
- `CI_PLAN_ROLE_ARN` from output `ci_plan_role_arn`
- `CI_APPLY_ROLE_ARN` from output `ci_apply_role_arn`
- `CI_IMAGE_PUSH_ROLE_ARN` from output `ci_image_push_role_arn`
- `LAB_ACCOUNT_ID` (required by every job, the nightly destroy included), the twelve-digit account this bootstrap was applied in
- `TF_STATE_KMS_KEY` (required by every job, the nightly destroy included) from output `state_kms_key_arn`
- `TF_STATE_BUCKET` from output `state_bucket` (required: `hack/ci-lab-env.sh` refuses every job without it, because `state_bucket_name` can be any name and is not derived)

The workflows read all of these as secrets, the state bucket and key included.
`LAB_ACCOUNT_ID` fills the stacks' `allowed_account_ids`, which has no default because this repository is public.
Every job fails without it, by name, before Terraform runs, and the nightly destroy is no exception.
Set it before enabling `DESTROY_ENABLED`: until it exists the nightly run goes red and destroys nothing.
The account is never taken from the assumed role, because that would make the account check agree with any role.
Every job also fails without `TF_STATE_KMS_KEY`.
The state bucket's policy in `s3.tf` denies any write that is not `aws:kms`, and Terraform's lock file is a write.
Without the key the backend asks for AES256, so even the destroy could not take its lock.

### When the destroy stops at a role that still has an instance profile

EKS makes an instance profile for each node group and normally removes it with the group.
The CI apply role may not empty such a profile, so if one is left the destroy stops at the node role.
The cluster, the nodes and the NAT gateway are gone by then, and what remains costs nothing: the role, the private subnets and the VPC.
The nightly destroy stays red until the profile is removed by hand:

1. `aws iam list-instance-profiles-for-role --role-name ROLE` names the profile, with the role from the job's error.
2. `aws iam remove-role-from-instance-profile --instance-profile-name PROFILE --role-name ROLE`
3. `aws iam delete-instance-profile --instance-profile-name PROFILE`
4. Run the destroy again.
