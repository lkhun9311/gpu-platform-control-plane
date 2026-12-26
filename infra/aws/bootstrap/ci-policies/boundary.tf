# The most a role made by the CI apply role can ever do, whatever is attached to it or written into it.
#
# It starts from the eight AWS managed policies in local.attached_policies and the cluster's encryption policy, and holds them
# to this region and to this cluster.
# A prefix such as ec2:Describe* is used where AWS adds reads to those policies over time.
# No IAM write is here except the service-linked role for load balancers, so a role made in CI cannot make or widen another.
#
# A change needs a tag, and often one of several, because the cluster's own controllers tag what they make with the cluster's
# name and not with the project.
# Two condition keys in one statement must both match, so "one of these tags" is written as a Deny on "none of these tags".
# Volume copies, snapshots, interface permissions and Systems Manager associations, patches and inventory are left out.
# Nothing in this cluster uses them.
# IAM holds the document to 6,144 characters, so some writes are named by pattern.
# A pattern in a Deny stays within the writes the first statement allows, because a Deny that reached a read would stop it.
locals {
  cluster_tag = "kubernetes.io/cluster/${var.cluster_name}"

  # The project's own tag, the VPC CNI's, and the one EKS and the cloud controller put on what they make.
  of_this_cluster = {
    "aws:ResourceTag/project"                        = var.project
    "aws:ResourceTag/cluster.k8s.amazonaws.com/name" = var.cluster_name
    "aws:ResourceTag/${local.cluster_tag}"           = "owned"
  }
  # The CSI drivers' tags name no cluster; AWS's managed policies for the drivers rest on them alone.
  ebs_driver = { "aws:ResourceTag/ebs.csi.aws.com/cluster" = "true" }

  boundary = [
    {
      Sid    = "InRegion"
      Effect = "Allow"
      Action = [
        # Reads.
        "autoscaling:DescribeAutoScalingGroups",
        "ec2:Describe*",
        "ec2:GetSecurityGroupsForVpc",
        "elasticfilesystem:Describe*",
        "elasticloadbalancing:Describe*",
        # Image pulls, from this account's repositories and from the ones AWS keeps the add-ons in.
        "ecr:GetAuthorizationToken",
        "ecr:BatchCheckLayerAvailability",
        "ecr:BatchGetImage",
        "ecr:GetDownloadUrlForLayer",
        # The Session Manager agent, for the instance it runs on.
        "ssm:GetDocument",
        "ssmmessages:Create*Channel",
        "ssmmessages:Open*Channel",
        "ec2messages:*Message*",
        "ec2messages:GetEndpoint",
        "ec2messages:SendReply",
        # Changes, each held to a tag by a Deny below.
        "ec2:CreateTags",
        "ec2:DeleteTags",
        "ec2:ModifyInstanceAttribute",
        "ec2:CreateRoute",
        "ec2:DeleteRoute",
        "ec2:CreateSecurityGroup",
        "ec2:DeleteSecurityGroup",
        "ec2:AuthorizeSecurityGroupIngress",
        "ec2:RevokeSecurityGroupIngress",
        "ec2:CreateNetworkInterface",
        "ec2:DeleteNetworkInterface",
        "ec2:*tachNetworkInterface",
        "ec2:ModifyNetworkInterfaceAttribute",
        "ec2:*PrivateIpAddresses",
        "ec2:DeleteVolume",
        "ec2:*tachVolume",
        "ec2:ModifyVolume",
      ]
      Resource  = "*"
      Condition = local.in_region
    },
    {
      # The Session Manager agent registers the node it runs on, which carries the launch template's tags.
      Sid       = "RegisterNode"
      Effect    = "Allow"
      Action    = ["ssm:UpdateInstanceInformation"]
      Resource  = "${local.arn_ec2}:instance/*"
      Condition = local.tagged
    },
    {
      # The cloud controller's load balancers and target groups, and the Auto Scaling groups EKS makes.
      Sid    = "ByClusterTag"
      Effect = "Allow"
      Action = [
        "autoscaling:UpdateAutoScalingGroup",
        "elasticloadbalancing:*LoadBalancer*",
        "elasticloadbalancing:*Listener*",
        "elasticloadbalancing:*Target*",
        "elasticloadbalancing:AddTags",
        "elasticloadbalancing:ConfigureHealthCheck",
      ]
      Resource  = "*"
      Condition = { StringEquals = merge(local.in_region.StringEquals, { "aws:ResourceTag/${local.cluster_tag}" = "owned" }) }
    },
    {
      Sid       = "NewBalancers"
      Effect    = "Allow"
      Action    = ["elasticloadbalancing:CreateLoadBalancer", "elasticloadbalancing:CreateTargetGroup"]
      Resource  = "*"
      Condition = { StringEquals = merge(local.in_region.StringEquals, { "aws:RequestTag/${local.cluster_tag}" = "owned" }) }
    },
    {
      Sid       = "TagNewBalancers"
      Effect    = "Allow"
      Action    = ["elasticloadbalancing:AddTags"]
      Resource  = "arn:aws:elasticloadbalancing:${var.region}:${var.account_id}:*"
      Condition = { StringEquals = { "elasticloadbalancing:CreateAction" = ["CreateLoadBalancer", "CreateTargetGroup"] } }
    },
    {
      # The EFS driver makes access points in the project's file systems, and removes only its own.
      Sid       = "NewAccessPoints"
      Effect    = "Allow"
      Action    = ["elasticfilesystem:CreateAccessPoint"]
      Resource  = "${local.arn_efs}:file-system/*"
      Condition = local.tagged
    },
    {
      Sid       = "TagAccessPoints"
      Effect    = "Allow"
      Action    = ["elasticfilesystem:TagResource"]
      Resource  = "${local.arn_efs}:*/*"
      Condition = { StringEquals = { "elasticfilesystem:CreateAction" = "CreateAccessPoint" } }
    },
    {
      Sid       = "OldAccessPoints"
      Effect    = "Allow"
      Action    = ["elasticfilesystem:DeleteAccessPoint"]
      Resource  = "${local.arn_efs}:access-point/*"
      Condition = { StringEquals = { "aws:ResourceTag/efs.csi.aws.com/cluster" = "true" } }
    },
    {
      # On a volume only, so a volume is never made from a snapshot.
      Sid       = "NewVolumes"
      Effect    = "Allow"
      Action    = ["ec2:CreateVolume"]
      Resource  = "${local.arn_ec2}:volume/*"
      Condition = { StringEquals = { "aws:RequestTag/ebs.csi.aws.com/cluster" = "true" } }
    },
    {
      Sid      = "ThisCluster"
      Effect   = "Allow"
      Action   = ["eks:DescribeCluster", "eks-auth:AssumeRoleForPodIdentity"]
      Resource = "${local.arn_eks}:cluster/${var.cluster_name}"
    },
    {
      # AWS's own parameters, whose ARNs carry no account; none of this account's.
      Sid      = "PublicParameters"
      Effect   = "Allow"
      Action   = ["ssm:GetParameter", "ssm:GetParameters"]
      Resource = "arn:aws:ssm:${var.region}::parameter/aws/*"
    },
    {
      Sid      = "ClusterKey"
      Effect   = "Allow"
      Action   = ["kms:Encrypt", "kms:Decrypt", "kms:ListGrants", "kms:DescribeKey"]
      Resource = var.cluster_key_arn
    },
    {
      Sid       = "BalancerRole"
      Effect    = "Allow"
      Action    = ["iam:CreateServiceLinkedRole"]
      Resource  = "${local.arn_iam}:role/aws-service-role/*"
      Condition = { StringEquals = { "iam:AWSServiceName" = "elasticloadbalancing.amazonaws.com" } }
    },
    {
      # A security group rule carries none of the tags; its group does, and the same call is authorised on both.
      Sid    = "OthersResources"
      Effect = "Deny"
      Action = [
        "ec2:Modify*Attribute",
        "ec2:*Route",
        "ec2:DeleteSecurityGroup",
        "ec2:*SecurityGroupIngress",
        "ec2:*tachNetworkInterface", # Attach and Detach
        "ec2:DeleteNetworkInterface",
        "ec2:*PrivateIpAddresses",
      ]
      NotResource = "${local.arn_ec2}:security-group-rule/*"
      Condition   = { StringNotEquals = local.of_this_cluster }
    },
    {
      # The new resource has no tag yet, so what it is made in is what must be this cluster's.
      Sid       = "OthersNetworks"
      Effect    = "Deny"
      Action    = ["ec2:CreateNetworkInterface", "ec2:CreateSecurityGroup"]
      Resource  = ["${local.arn_ec2}:vpc/*", "${local.arn_ec2}:subnet/*"]
      Condition = { StringNotEquals = local.of_this_cluster }
    },
    {
      Sid       = "OthersGroups"
      Effect    = "Deny"
      Action    = ["ec2:CreateNetworkInterface"]
      Resource  = "${local.arn_ec2}:security-group/*"
      Condition = { StringNotEquals = local.of_this_cluster }
    },
    {
      Sid       = "OthersVolumes"
      Effect    = "Deny"
      Action    = ["ec2:DeleteVolume", "ec2:*tachVolume", "ec2:ModifyVolume", "ec2:DeleteTags"]
      Resource  = "*"
      Condition = { StringNotEquals = merge(local.of_this_cluster, local.ebs_driver) }
    },
    {
      # A tag is written while a create makes the resource, or on what already carries one of the tags.
      Sid      = "OthersTags"
      Effect   = "Deny"
      Action   = ["ec2:CreateTags"]
      Resource = "*"
      Condition = {
        StringNotEquals = merge(local.of_this_cluster, local.ebs_driver, {
          "ec2:CreateAction" = ["CreateVolume", "CreateNetworkInterface", "CreateSecurityGroup"]
        })
      }
    },
  ]
}
