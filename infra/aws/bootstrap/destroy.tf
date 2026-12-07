# The destroy role is assumed only from the GitHub Environment named infra-destroy.
#
# It exists so destroy.yml stops borrowing the apply role and its infra-apply environment.
# While the nightly teardown shared infra-apply, a required reviewer on that environment would have paused the unattended teardown while a GPU node billed by the hour.
# With teardown on its own environment and role, infra-apply can take a reviewer without disarming the cost backstop.
#
# The sub condition is the same kind of promise the apply role's is: it holds only while the infra-destroy environment has a deployment branch policy restricting it to main.
# GitHub creates a referenced-but-missing environment without protection rules, so the environment must be configured before this role is trusted to mean anything.
data "aws_iam_policy_document" "ci_destroy_trust" {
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

    # Numeric identities, for the reason given on the apply role's trust: owner/name can be renamed and reclaimed.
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

    # One sub and only one: no branch ref and no pull_request, so the only job that can assume this role is one that deployed to infra-destroy.
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:${var.github_repo}:environment:infra-destroy"]
    }
  }
}

resource "aws_iam_role" "ci_destroy" {
  name               = "gpu-platform-ci-destroy"
  assume_role_policy = data.aws_iam_policy_document.ci_destroy_trust.json
  tags               = var.tags
}

locals {
  destroy_account = data.aws_caller_identity.current.account_id
  destroy_iam     = "arn:aws:iam::${local.destroy_account}"
}

# What destroy.yml does with this role, and nothing it does not.
#
# The workflow reads the cluster, deletes the Argo applications and the argo-bootstrap state through the Kubernetes API, runs `terraform destroy` on infra/aws/cluster, and inventories residue.
# `terraform destroy` first refreshes every resource in the state and evaluates every data source in the configuration, so the role needs the reads of an apply and the deletes of a teardown, but none of the creates, puts, attaches or modifies.
#
# The deliberate absence is what makes this role worth having over the apply role's PowerUserAccess plus IAMFullAccess.
# Apart from writing two state objects and their locks, it only reads and deletes, so it cannot mint another credential: no iam:Create*, iam:Put*, iam:Attach*, iam:PassRole or iam:UpdateAssumeRolePolicy is granted anywhere below, and tests/ci_destroy.tftest.hcl pins that.
#
# Reads use verb wildcards (Describe*, Get*, List*) rather than an enumerated list.
# The refresh path calls whatever the AWS provider's read functions call for each resource type, and a read missing at 03:00 KST fails the teardown and leaves a NAT gateway billing, so this is the one place breadth is chosen over enumeration.
#
# EC2 deletes are not narrowed by resource or tag.
# Not every EC2 delete API honours aws:ResourceTag, and aws_ec2_tag removes the project tag from the cluster security group partway through the destroy, so a tag condition would refuse the deletes that follow it.
data "aws_iam_policy_document" "ci_destroy" {
  # The cluster and argo-bootstrap states only, because those are the two roots destroy.yml destroys.
  # bootstrap's own state is not readable, so this role cannot learn or rewrite the identity it runs as.
  statement {
    sid    = "StateObjects"
    effect = "Allow"
    actions = [
      "s3:GetObject",
      "s3:PutObject",
    ]
    resources = [
      "${aws_s3_bucket.state.arn}/cluster/terraform.tfstate",
      "${aws_s3_bucket.state.arn}/argo-bootstrap/terraform.tfstate",
    ]
  }

  # The S3 backend's lock is an object at <key>.tflock, taken with a conditional put and removed on release.
  statement {
    sid    = "StateLocks"
    effect = "Allow"
    actions = [
      "s3:GetObject",
      "s3:PutObject",
      "s3:DeleteObject",
    ]
    resources = [
      "${aws_s3_bucket.state.arn}/cluster/terraform.tfstate.tflock",
      "${aws_s3_bucket.state.arn}/argo-bootstrap/terraform.tfstate.tflock",
    ]
  }

  # The backend lists the bucket during init; ListBucket exposes key names, not contents.
  statement {
    sid       = "StateList"
    effect    = "Allow"
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.state.arn]
  }

  # GetObject on an SSE-KMS object needs Decrypt and PutObject needs GenerateDataKey, both on the state key and nothing else.
  statement {
    sid    = "StateKey"
    effect = "Allow"
    actions = [
      "kms:Decrypt",
      "kms:GenerateDataKey",
    ]
    resources = [aws_kms_key.state.arn]
  }

  # Refresh, data sources, the workflow's describe-cluster probe and the residue check.
  statement {
    sid    = "Read"
    effect = "Allow"
    actions = [
      "ec2:Describe*",
      "eks:Describe*",
      "eks:List*",
      "iam:Get*",
      "iam:List*",
      "logs:Describe*",
      "logs:List*",
      "kms:Describe*",
      "kms:Get*",
      "kms:List*",
      "elasticfilesystem:Describe*",
      "elasticfilesystem:List*",
      "servicequotas:Get*",
      "elasticloadbalancing:DescribeLoadBalancers",
    ]
    resources = ["*"]
  }

  # The node group module reads the EKS AMI release from a public SSM parameter when asked to, and that path is a read of AWS-owned data.
  statement {
    sid       = "EksAmiParameters"
    effect    = "Allow"
    actions   = ["ssm:GetParameter"]
    resources = ["arn:aws:ssm:${var.region}::parameter/aws/service/eks/*"]
  }

  # Node groups go first, then add-ons and access entries, then the cluster; EKS terminates the instances itself through its service-linked role.
  statement {
    sid    = "EksDelete"
    effect = "Allow"
    actions = [
      "eks:DeleteCluster",
      "eks:DeleteNodegroup",
      "eks:DeleteAddon",
      "eks:DeleteAccessEntry",
      "eks:DisassociateAccessPolicy",
    ]
    resources = [
      "arn:aws:eks:${var.region}:${local.destroy_account}:cluster/${var.cluster_name}",
      "arn:aws:eks:${var.region}:${local.destroy_account}:nodegroup/${var.cluster_name}/*",
      "arn:aws:eks:${var.region}:${local.destroy_account}:addon/${var.cluster_name}/*",
      "arn:aws:eks:${var.region}:${local.destroy_account}:access-entry/${var.cluster_name}/*",
    ]
  }

  # The VPC module's network, the cluster and node security groups and their rules, the launch templates, the S3 endpoint, and the EFS security group.
  # DeleteNetworkInterface is here because EFS DeleteMountTarget requires it of the caller, and the provider deletes lingering ENIs before a security group or subnet.
  statement {
    sid    = "Ec2Delete"
    effect = "Allow"
    actions = [
      "ec2:DeleteLaunchTemplate",
      "ec2:DeleteSecurityGroup",
      "ec2:RevokeSecurityGroupIngress",
      "ec2:RevokeSecurityGroupEgress",
      "ec2:DeleteTags",
      "ec2:DeleteVpcEndpoints",
      "ec2:DeleteNatGateway",
      "ec2:DisassociateAddress",
      "ec2:ReleaseAddress",
      "ec2:DetachInternetGateway",
      "ec2:DeleteInternetGateway",
      "ec2:DeleteRoute",
      "ec2:DisassociateRouteTable",
      "ec2:DeleteRouteTable",
      "ec2:DeleteSubnet",
      "ec2:DeleteVpc",
      "ec2:DetachNetworkInterface",
      "ec2:DeleteNetworkInterface",
    ]
    resources = ["*"]
  }

  # The restart session's shared file system, present only when the cluster was applied with efs_enabled.
  statement {
    sid    = "EfsDelete"
    effect = "Allow"
    actions = [
      "elasticfilesystem:DeleteMountTarget",
      "elasticfilesystem:DeleteFileSystem",
    ]
    resources = ["arn:aws:elasticfilesystem:${var.region}:${local.destroy_account}:file-system/*"]
  }

  # The EKS module's control-plane log group.
  statement {
    sid     = "LogsDelete"
    effect  = "Allow"
    actions = ["logs:DeleteLogGroup"]
    resources = [
      "arn:aws:logs:${var.region}:${local.destroy_account}:log-group:/aws/eks/${var.cluster_name}/cluster",
      "arn:aws:logs:${var.region}:${local.destroy_account}:log-group:/aws/eks/${var.cluster_name}/cluster:*",
    ]
  }

  # The EKS module's secrets-encryption key, matched by the tag that module stamps on it.
  # The state key carries the project tag but not this one, so the role cannot schedule the deletion of the key its own state is encrypted with.
  statement {
    sid       = "KmsKeyDelete"
    effect    = "Allow"
    actions   = ["kms:ScheduleKeyDeletion"]
    resources = ["arn:aws:kms:${var.region}:${local.destroy_account}:key/*"]

    condition {
      test     = "StringEquals"
      variable = "aws:ResourceTag/terraform-aws-modules"
      values   = ["eks"]
    }
  }

  # DeleteAlias is authorised against both the alias and its key, and the alias ARN is what narrows this to the cluster's one alias.
  statement {
    sid     = "KmsAliasDelete"
    effect  = "Allow"
    actions = ["kms:DeleteAlias"]
    resources = [
      "arn:aws:kms:${var.region}:${local.destroy_account}:alias/eks/${var.cluster_name}",
      "arn:aws:kms:${var.region}:${local.destroy_account}:key/*",
    ]
  }

  # The roles the cluster root creates, by the names the EKS module and iam.tf/efs.tf give them.
  # The cluster role is "<cluster>-cluster-<suffix>", each node group's is "<group>-eks-node-group-<suffix>", and the CSI roles are fixed names.
  # None of these patterns matches a bootstrap role (gpu-platform-ci-*, -ttl-scaledown, -session-reaper, -study-sweeper), so the role cannot delete itself or the roles that recreate the cluster.
  statement {
    sid    = "IamRoleDelete"
    effect = "Allow"
    actions = [
      "iam:DeleteRole",
      "iam:DetachRolePolicy",
      "iam:DeleteRolePolicy",
    ]
    resources = [
      "${local.destroy_iam}:role/${var.cluster_name}-cluster-*",
      "${local.destroy_iam}:role/*-eks-node-group-*",
      "${local.destroy_iam}:role/${var.cluster_name}-ebs-csi",
      "${local.destroy_iam}:role/${var.cluster_name}-efs-csi",
    ]
  }

  # The provider removes a role from any instance profile before deleting it; EKS names the managed node group profiles eks-<uuid>.
  statement {
    sid       = "IamInstanceProfileDetach"
    effect    = "Allow"
    actions   = ["iam:RemoveRoleFromInstanceProfile"]
    resources = ["${local.destroy_iam}:instance-profile/eks-*"]
  }

  # The EKS module's cluster-encryption policy; the provider deletes non-default versions before the policy.
  statement {
    sid    = "IamPolicyDelete"
    effect = "Allow"
    actions = [
      "iam:DeletePolicy",
      "iam:DeletePolicyVersion",
    ]
    resources = ["${local.destroy_iam}:policy/${var.cluster_name}-cluster-ClusterEncryption*"]
  }

  # The cluster's IRSA provider only; the GitHub provider this role is federated through lives at a different path.
  statement {
    sid       = "IamOidcDelete"
    effect    = "Allow"
    actions   = ["iam:DeleteOpenIDConnectProvider"]
    resources = ["${local.destroy_iam}:oidc-provider/oidc.eks.${var.region}.amazonaws.com/id/*"]
  }
}

resource "aws_iam_role_policy" "ci_destroy" {
  name   = "cluster-teardown"
  role   = aws_iam_role.ci_destroy.id
  policy = data.aws_iam_policy_document.ci_destroy.json
}
