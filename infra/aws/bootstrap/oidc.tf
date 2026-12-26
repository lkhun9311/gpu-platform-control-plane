data "tls_certificate" "github" {
  url = "https://token.actions.githubusercontent.com/.well-known/openid-configuration"
}

resource "aws_iam_openid_connect_provider" "github" {
  url             = "https://token.actions.githubusercontent.com"
  client_id_list  = ["sts.amazonaws.com"]
  thumbprint_list = [data.tls_certificate.github.certificates[0].sha1_fingerprint]
  tags            = var.tags
}

# The plan role is assumed from pull_request contexts and is read-only.
data "aws_iam_policy_document" "ci_plan_trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.github.arn]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }

    # Immutable identity, because `sub` names the repository by a string that can change hands.
    #
    # Every condition here keys off `repo:<owner>/<name>:...`, and both halves of that are mutable: a
    # repository can be renamed or transferred, and GitHub then frees the old owner/name for anyone to claim.
    # Someone who registered `lkhun9311` after a rename, or a repository moved to a new owner, would emit
    # tokens whose `sub` still matches while being a different repository entirely.
    #
    # repository_id and repository_owner_id are the numeric identities GitHub never reuses. They pin the trust
    # to THIS repository under THIS account rather than to a name that happens to look the same. AWS documents
    # both as usable GitHub OIDC context keys.
    #
    # AWS lists job_workflow_ref among those keys too, and no trust here pins it.
    # Each trust pins the event, the branch or the environment through `sub` instead.
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:repository_id"
      values   = [var.github_repository_id]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:repository_owner_id"
      values   = [var.github_repository_owner_id]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:${var.github_repo}:pull_request"]
    }
  }
}

resource "aws_iam_role" "ci_plan" {
  name               = "gpu-platform-ci-plan"
  assume_role_policy = data.aws_iam_policy_document.ci_plan_trust.json
  tags               = var.tags
}

# The CI roles' documents, rendered in a module without a provider so hack/test/check-ci-policies.sh can test them offline.
module "ci_policies" {
  source = "./ci-policies"

  account_id       = data.aws_caller_identity.current.account_id
  region           = var.region
  project          = var.tags["project"]
  state_bucket_arn = aws_s3_bucket.state.arn
  state_key_arn    = aws_kms_key.state.arn
  cluster_key_arn  = aws_kms_key.cluster.arn
}

# What a plan of the cluster root reads, its state and its lock, and nothing else in the account.
# A pull request's own configuration runs inside the plan job, so whatever this role can read, that configuration can read.
resource "aws_iam_policy" "ci_plan" {
  for_each = module.ci_policies.plan

  name        = "gpu-platform-ci-plan-${each.key}"
  description = "CI plan role, ${each.key}: see infra/aws/bootstrap/ci-policies."
  policy      = each.value
  tags        = var.tags
}

resource "aws_iam_role_policy_attachment" "ci_plan" {
  for_each = aws_iam_policy.ci_plan

  role       = aws_iam_role.ci_plan.name
  policy_arn = each.value.arn
}

# The apply role is assumed only from the protected GitHub Environment named infra-apply.
#
# This sub condition denies forked-PR and non-main assumption only when the infra-apply Environment has a deployment branch policy restricting it to main.
#
# That is not a caveat to file away: GitHub CREATES a referenced-but-missing environment, without protection
# rules, the first time a workflow names it. So an unconfigured environment does not fail closed -- it
# silently becomes an environment that permits everything, and this condition then proves only that some job
# wrote `environment: infra-apply` in its YAML.
#
# Configured on 2026-08-28: deployment branch policy `main` only, and deliberately NO required reviewer.
#
# A reviewer was set and removed the same day. destroy.yml deploys to this same environment on a nightly cron,
# so a reviewer gate would have paused the UNATTENDED TEARDOWN waiting for approval while a GPU node billed by
# the hour -- the control against an overnight bill disarmed by the control against an unreviewed apply. With
# one contributor, and GitHub permitting self-review, the reviewer half was a speed bump rather than
# separation of duties. The branch policy is the half that constrains, and it is what this sub condition
# rests on.
#
# That GitHub-side protection rule is a one-time manual setup documented in README.md.
data "aws_iam_policy_document" "ci_apply_trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.github.arn]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }

    # Immutable identity, because `sub` names the repository by a string that can change hands.
    #
    # Every condition here keys off `repo:<owner>/<name>:...`, and both halves of that are mutable: a
    # repository can be renamed or transferred, and GitHub then frees the old owner/name for anyone to claim.
    # Someone who registered `lkhun9311` after a rename, or a repository moved to a new owner, would emit
    # tokens whose `sub` still matches while being a different repository entirely.
    #
    # repository_id and repository_owner_id are the numeric identities GitHub never reuses. They pin the trust
    # to THIS repository under THIS account rather than to a name that happens to look the same. AWS documents
    # both as usable GitHub OIDC context keys.
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:repository_id"
      values   = [var.github_repository_id]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:repository_owner_id"
      values   = [var.github_repository_owner_id]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:${var.github_repo}:environment:infra-apply"]
    }
  }
}

resource "aws_iam_role" "ci_apply" {
  name               = "gpu-platform-ci-apply"
  assume_role_policy = data.aws_iam_policy_document.ci_apply_trust.json
  tags               = var.tags
}

# The apply role holds what the cluster root's resource types need, by action, and no AWS managed policy.
#
# The documents are in ci-policies/apply.tf, each action beside the resource type that needs it.
resource "aws_iam_policy" "ci_apply" {
  for_each = module.ci_policies.apply

  name        = "gpu-platform-ci-apply-${each.key}"
  description = "CI apply role, ${each.key}: see infra/aws/bootstrap/ci-policies."
  policy      = each.value
  tags        = var.tags
}

resource "aws_iam_role_policy_attachment" "ci_apply" {
  for_each = aws_iam_policy.ci_apply

  role       = aws_iam_role.ci_apply.name
  policy_arn = each.value.arn
}

# The ceiling of every role the apply role makes.
#
# The apply role may create a role, trust it, attach a policy to it or write one into it only while the role carries this boundary.
# Whatever those policies say, the role acts in this root's region, and changes only what carries the project's tag, the
# cluster's name or a CSI driver's tag.
# It writes a tag only on such a resource or on one it is creating, and uses no KMS key but the cluster's.
# infra/aws/cluster sets it from var.permissions_boundary_name, which the workflows pass.
resource "aws_iam_policy" "ci_boundary" {
  name        = "gpu-platform-ci-boundary"
  description = "Permissions boundary of every role the CI apply role makes."
  policy      = module.ci_policies.boundary
  tags        = var.tags
}

# The image-push role is assumed from the default branch to push the operator image.
data "aws_iam_policy_document" "ci_image_push_trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.github.arn]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }

    # Immutable identity, because `sub` names the repository by a string that can change hands.
    #
    # Every condition here keys off `repo:<owner>/<name>:...`, and both halves of that are mutable: a
    # repository can be renamed or transferred, and GitHub then frees the old owner/name for anyone to claim.
    # Someone who registered `lkhun9311` after a rename, or a repository moved to a new owner, would emit
    # tokens whose `sub` still matches while being a different repository entirely.
    #
    # repository_id and repository_owner_id are the numeric identities GitHub never reuses. They pin the trust
    # to THIS repository under THIS account rather than to a name that happens to look the same. AWS documents
    # both as usable GitHub OIDC context keys.
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:repository_id"
      values   = [var.github_repository_id]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:repository_owner_id"
      values   = [var.github_repository_owner_id]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:${var.github_repo}:ref:refs/heads/main"]
    }
  }
}

resource "aws_iam_role" "ci_image_push" {
  name               = "gpu-platform-ci-image-push"
  assume_role_policy = data.aws_iam_policy_document.ci_image_push_trust.json
  tags               = var.tags
}

data "aws_iam_policy_document" "ci_image_push" {
  statement {
    effect    = "Allow"
    actions   = ["ecr:GetAuthorizationToken"]
    resources = ["*"]
  }

  statement {
    effect = "Allow"
    actions = [
      "ecr:BatchCheckLayerAvailability",
      "ecr:InitiateLayerUpload",
      "ecr:UploadLayerPart",
      "ecr:CompleteLayerUpload",
      "ecr:PutImage",
      # Read-only, and what lets a re-run find the image it already pushed.
      # The repositories are IMMUTABLE, so without it a re-run pushes the same tag again and is refused.
      "ecr:DescribeImages",
    ]
    # Both repositories, because the gateway is now published by CI too. Scoped to these two rather than
    # ecr:* so the push role cannot write to a repository nobody reviewed.
    resources = [
      aws_ecr_repository.operator.arn,
      aws_ecr_repository.gateway.arn,
    ]
  }
}

resource "aws_iam_role_policy" "ci_image_push" {
  name   = "ecr-push"
  role   = aws_iam_role.ci_image_push.id
  policy = data.aws_iam_policy_document.ci_image_push.json
}
