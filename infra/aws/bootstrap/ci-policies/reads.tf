# The policies are plain jsonencode in a module without a provider, so hack/test/check-ci-policies.sh can render the
# exact documents offline and test them.
#
# What a refresh of infra/aws/cluster reads, by resource type.
# The plan role holds these and nothing else, and the apply role holds them too, because every apply and destroy refreshes first.
locals {
  arn_ec2 = "arn:aws:ec2:${var.region}:${var.account_id}"
  arn_efs = "arn:aws:elasticfilesystem:${var.region}:${var.account_id}"
  arn_eks = "arn:aws:eks:${var.region}:${var.account_id}"
  arn_iam = "arn:aws:iam::${var.account_id}"
  arn_kms = "arn:aws:kms:${var.region}:${var.account_id}"

  in_region = { StringEquals = { "aws:RequestedRegion" = var.region } }
  tagged    = { StringEquals = { "aws:ResourceTag/project" = var.project } }
  tagging   = { StringEquals = { "aws:RequestTag/project" = var.project } }

  # Names, not a shared prefix: "gpu-platform-*" would also match the CI roles, the session reaper and the deadline role.
  # The node group roles take the group's own name, because the module builds them that way (infra/aws/cluster/eks.tf).
  cluster_roles = [
    "${local.arn_iam}:role/${var.cluster_name}-cluster-*",
    "${local.arn_iam}:role/${var.cluster_name}-ebs-csi",
    "${local.arn_iam}:role/${var.cluster_name}-efs-csi",
    "${local.arn_iam}:role/cpu-eks-node-group-*",
    "${local.arn_iam}:role/gpu-eks-node-group-*",
    "${local.arn_iam}:role/gpu_single-eks-node-group-*",
    "${local.arn_iam}:role/gpu_shared-eks-node-group-*",
  ]
  encryption_policy = "${local.arn_iam}:policy/${var.cluster_name}-cluster-ClusterEncryption*"
  oidc_provider     = "${local.arn_iam}:oidc-provider/oidc.eks.${var.region}.amazonaws.com/id/*"

  eks_resources = [
    "${local.arn_eks}:cluster/${var.cluster_name}",
    "${local.arn_eks}:nodegroup/${var.cluster_name}/*/*",
    "${local.arn_eks}:addon/${var.cluster_name}/*/*",
    "${local.arn_eks}:access-entry/${var.cluster_name}/*",
  ]
  log_groups = [
    "arn:aws:logs:${var.region}:${var.account_id}:log-group:/aws/eks/${var.cluster_name}/*",
  ]

  reads = [
    {
      # None of these takes a resource in IAM, so the region is the only limit there is.
      Sid    = "ReadUnscopable"
      Effect = "Allow"
      Action = [
        # aws_vpc, aws_subnet, aws_internet_gateway, aws_nat_gateway, aws_eip, aws_vpc_endpoint
        "ec2:DescribeVpcs",
        "ec2:DescribeVpcAttribute",
        "ec2:DescribeSubnets",
        "ec2:DescribeInternetGateways",
        "ec2:DescribeNatGateways",
        "ec2:DescribeAddresses",
        "ec2:DescribeAddressesAttribute",
        "ec2:DescribeVpcEndpoints",
        "ec2:DescribePrefixLists",
        # aws_route_table, aws_route, aws_route_table_association, aws_default_route_table, aws_default_network_acl
        "ec2:DescribeRouteTables",
        "ec2:DescribeNetworkAcls",
        # aws_security_group, aws_security_group_rule, aws_vpc_security_group_ingress_rule, aws_default_security_group
        "ec2:DescribeSecurityGroups",
        "ec2:DescribeSecurityGroupRules",
        "ec2:DescribeNetworkInterfaces",
        # aws_ec2_tag, aws_launch_template
        "ec2:DescribeTags",
        "ec2:DescribeLaunchTemplates",
        "ec2:DescribeLaunchTemplateVersions",
        # data aws_availability_zones, aws_ec2_instance_type, aws_ec2_instance_type_offerings
        "ec2:DescribeAvailabilityZones",
        "ec2:DescribeInstanceTypes",
        "ec2:DescribeInstanceTypeOfferings",
        # data aws_eks_addon_version
        "eks:DescribeAddonVersions",
        # aws_cloudwatch_log_group, aws_kms_alias
        "logs:DescribeLogGroups",
        "kms:ListAliases",
        # data aws_servicequotas_service_quota
        "servicequotas:GetServiceQuota",
        "servicequotas:GetAWSDefaultServiceQuota",
        "servicequotas:ListServiceQuotas",
        # aws_efs_file_system, aws_efs_mount_target
        "elasticfilesystem:DescribeFileSystems",
        "elasticfilesystem:DescribeMountTargets",
      ]
      Resource  = "*"
      Condition = local.in_region
    },
    {
      # aws_eks_cluster, aws_eks_node_group, aws_eks_addon, aws_eks_access_entry, aws_eks_access_policy_association
      Sid    = "ReadCluster"
      Effect = "Allow"
      Action = [
        "eks:DescribeCluster",
        "eks:DescribeNodegroup",
        "eks:DescribeAddon",
        "eks:DescribeUpdate",
        "eks:DescribeAccessEntry",
        "eks:ListAssociatedAccessPolicies",
        "eks:ListTagsForResource",
      ]
      Resource = local.eks_resources
    },
    {
      # aws_iam_role, aws_iam_role_policy_attachment, aws_iam_policy, aws_iam_openid_connect_provider
      Sid    = "ReadClusterIdentity"
      Effect = "Allow"
      Action = [
        "iam:GetRole",
        "iam:ListRolePolicies",
        "iam:GetRolePolicy", # the cluster role's inline policy, which the EKS module writes
        "iam:ListAttachedRolePolicies",
        "iam:ListInstanceProfilesForRole",
        "iam:GetPolicy",
        "iam:GetPolicyVersion",
        "iam:ListPolicyVersions",
        "iam:GetOpenIDConnectProvider",
      ]
      Resource = concat(local.cluster_roles, [local.encryption_policy, local.oidc_provider])
    },
    {
      # data aws_iam_role.ci_apply, and data aws_iam_session_context, which reads the role the run itself holds.
      # hack/ci-check-rights.sh lists what that role holds before Terraform starts.
      Sid    = "ReadOwnRoles"
      Effect = "Allow"
      Action = ["iam:GetRole", "iam:ListAttachedRolePolicies"]
      Resource = [
        "${local.arn_iam}:role/gpu-platform-ci-apply",
        "${local.arn_iam}:role/gpu-platform-ci-plan",
      ]
    },
    {
      # hack/ci-check-rights.sh, for the boundary the run is about to put on every role.
      Sid      = "ReadBoundary"
      Effect   = "Allow"
      Action   = ["iam:GetPolicy"]
      Resource = local.boundary_arn
    },
    {
      # aws_kms_key, data aws_kms_key
      # Not held to the tag: KMS may apply a new key's tags to authorization minutes late, and a refused read stops the
      # refresh a teardown starts with, while the cluster is still running.
      Sid    = "ReadKeys"
      Effect = "Allow"
      Action = [
        "kms:DescribeKey",
        "kms:GetKeyPolicy",
        "kms:GetKeyRotationStatus",
        "kms:ListResourceTags",
      ]
      Resource = "${local.arn_kms}:key/*"
    },
    {
      # aws_cloudwatch_log_group
      Sid      = "ReadClusterLogGroup"
      Effect   = "Allow"
      Action   = ["logs:ListTagsForResource"]
      Resource = local.log_groups
    },
    {
      # aws_efs_file_system, aws_efs_mount_target
      Sid    = "ReadFileSystems"
      Effect = "Allow"
      Action = [
        "elasticfilesystem:DescribeMountTargetSecurityGroups",
        "elasticfilesystem:DescribeLifecycleConfiguration",
        "elasticfilesystem:ListTagsForResource",
      ]
      Resource = "arn:aws:elasticfilesystem:${var.region}:${var.account_id}:file-system/*"
    },
  ]

  # One state file and its lock per root, so a run cannot read or write the bootstrap root's state.
  # The lock is an object beside the state at <key>.tflock (infra/aws/cluster/backend.tf).
  # A missing state answers 403 rather than "no such key" without ListBucket, and init then fails.
  state_list = {
    Sid      = "ListState"
    Effect   = "Allow"
    Action   = ["s3:ListBucket"]
    Resource = var.state_bucket_arn
  }
  # The bucket policy refuses a write that is not encrypted with this key, and the lock is a write.
  state_key = {
    Sid      = "UseStateKey"
    Effect   = "Allow"
    Action   = ["kms:Decrypt", "kms:GenerateDataKey"]
    Resource = var.state_key_arn
  }
}
