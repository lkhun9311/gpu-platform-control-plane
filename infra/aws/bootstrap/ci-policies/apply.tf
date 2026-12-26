# What an apply or destroy of infra/aws/cluster, and a destroy of infra/aws/argo-bootstrap, changes, by resource type.
#
# argo-bootstrap holds one Helm release, so its AWS side is the state file and the cluster's endpoint, both read above.
# aws_iam_role, aws_launch_template and the rest come from the two registry modules as well as from the root's own files.
# The list was checked against the resources a real destroy removed.
locals {
  # Every create sends its tags in the same request, so the created resource is held to the project tag.
  # The parents a create names (a VPC, a subnet, an address) are held to the tag they already carry, further down.
  ec2_creates = [
    "ec2:CreateVpc",             # aws_vpc
    "ec2:CreateSubnet",          # aws_subnet
    "ec2:CreateInternetGateway", # aws_internet_gateway
    "ec2:CreateRouteTable",      # aws_route_table
    "ec2:AllocateAddress",       # aws_eip
    "ec2:CreateNatGateway",      # aws_nat_gateway
    "ec2:CreateVpcEndpoint",     # aws_vpc_endpoint
    "ec2:CreateSecurityGroup",   # aws_security_group
    "ec2:CreateLaunchTemplate",  # aws_launch_template
  ]

  network = [
    {
      Sid       = "CreateTagged"
      Effect    = "Allow"
      Action    = local.ec2_creates
      Resource  = "${local.arn_ec2}:*/*"
      Condition = local.tagging
    },
    {
      Sid    = "ChangeTagged"
      Effect = "Allow"
      Action = [
        # The parents of the creates above.
        "ec2:CreateSubnet",
        "ec2:CreateRouteTable",
        "ec2:CreateNatGateway",
        "ec2:CreateVpcEndpoint",
        "ec2:CreateSecurityGroup",
        # aws_vpc, aws_subnet
        "ec2:ModifyVpcAttribute",
        "ec2:DeleteVpc",
        "ec2:ModifySubnetAttribute",
        "ec2:DeleteSubnet",
        # aws_internet_gateway
        "ec2:AttachInternetGateway",
        "ec2:DetachInternetGateway",
        "ec2:DeleteInternetGateway",
        # aws_route_table, aws_route_table_association
        "ec2:AssociateRouteTable",
        "ec2:DisassociateRouteTable",
        "ec2:ReplaceRouteTableAssociation",
        "ec2:DeleteRouteTable",
        # aws_route
        "ec2:CreateRoute",
        "ec2:ReplaceRoute",
        "ec2:DeleteRoute",
        # aws_eip, aws_nat_gateway
        "ec2:DisassociateAddress",
        "ec2:ReleaseAddress",
        "ec2:DeleteNatGateway",
        # aws_vpc_endpoint
        "ec2:ModifyVpcEndpoint",
        "ec2:DeleteVpcEndpoints",
        # aws_security_group, aws_security_group_rule, aws_vpc_security_group_ingress_rule
        "ec2:DeleteSecurityGroup",
        "ec2:AuthorizeSecurityGroupIngress",
        "ec2:AuthorizeSecurityGroupEgress",
        "ec2:RevokeSecurityGroupIngress",
        "ec2:RevokeSecurityGroupEgress",
        "ec2:ModifySecurityGroupRules",
        "ec2:UpdateSecurityGroupRuleDescriptionsIngress",
        "ec2:UpdateSecurityGroupRuleDescriptionsEgress",
        # Interfaces a node left behind, and the node they are detached from; both carry the launch template's tags.
        "ec2:DetachNetworkInterface",
        "ec2:DeleteNetworkInterface",
        # aws_launch_template
        "ec2:CreateLaunchTemplateVersion",
        "ec2:ModifyLaunchTemplate",
        "ec2:DeleteLaunchTemplateVersions",
        "ec2:DeleteLaunchTemplate",
      ]
      Resource  = "${local.arn_ec2}:*/*"
      Condition = local.tagged
    },
    {
      # A rule has no project tag, and each of these calls is also authorised on the rule's group, which ChangeTagged holds to it.
      Sid    = "RulesOfTaggedGroups"
      Effect = "Allow"
      Action = [
        "ec2:AuthorizeSecurityGroupIngress",
        "ec2:AuthorizeSecurityGroupEgress",
        "ec2:ModifySecurityGroupRules",
      ]
      Resource = "${local.arn_ec2}:security-group-rule/*"
    },
    {
      Sid      = "TagWhatACreateMakes"
      Effect   = "Allow"
      Action   = ["ec2:CreateTags"]
      Resource = "${local.arn_ec2}:*/*"
      Condition = {
        StringEquals = {
          "ec2:CreateAction" = concat(
            [for a in local.ec2_creates : trimprefix(a, "ec2:")],
            ["AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupEgress", "RunInstances", "CreateNetworkInterface"],
          )
        }
      }
    },
    {
      Sid       = "RetagTagged"
      Effect    = "Allow"
      Action    = ["ec2:CreateTags", "ec2:DeleteTags"]
      Resource  = "${local.arn_ec2}:*/*"
      Condition = local.tagged
    },
    {
      # aws_ec2_tag writes one tag per request on the security group EKS made, so neither project condition can hold there.
      # EKS puts this tag on the group itself.
      Sid       = "TagClusterSecurityGroup"
      Effect    = "Allow"
      Action    = ["ec2:CreateTags", "ec2:DeleteTags"]
      Resource  = "${local.arn_ec2}:security-group/*"
      Condition = { StringEquals = { "aws:ResourceTag/kubernetes.io/cluster/${var.cluster_name}" = "owned" } }
    },
    {
      # The provider removes interfaces the VPC CNI left behind before it deletes a subnet or a security group.
      # The CNI tags them with the cluster's name and not with the project.
      Sid       = "DeleteLeftoverInterfaces"
      Effect    = "Allow"
      Action    = ["ec2:DetachNetworkInterface", "ec2:DeleteNetworkInterface"]
      Resource  = "${local.arn_ec2}:network-interface/*"
      Condition = { StringEquals = { "aws:ResourceTag/cluster.k8s.amazonaws.com/name" = var.cluster_name } }
    },
    {
      # aws_efs_mount_target makes and removes its interface through EFS, and never by a direct call.
      # A session tags the interface after its apply, so ChangeTagged covers the removal too; this stays until the call was measured.
      Sid       = "InterfacesThroughAService"
      Effect    = "Allow"
      Action    = ["ec2:CreateNetworkInterface", "ec2:DeleteNetworkInterface"]
      Resource  = "${local.arn_ec2}:*/*"
      Condition = { Bool = { "aws:ViaAWSService" = "true" } }
    },
    {
      # aws_eks_node_group with a launch template: EC2 checks that the caller may launch from it, and refuses the group otherwise.
      # No role can be passed to an instance here, because PassRole below names only the cluster's roles.
      # The template must be this project's, but a launch may still name other parts than its template does.
      # So the statements below hold those parts on their own: the network to the cluster's, and the image to Amazon's.
      Sid       = "LaunchFromProjectTemplates"
      Effect    = "Allow"
      Action    = ["ec2:RunInstances"]
      Resource  = "${local.arn_ec2}:launch-template/*"
      Condition = local.tagged
    },
    {
      Sid       = "LaunchPartsFromATemplate"
      Effect    = "Allow"
      Action    = ["ec2:RunInstances"]
      Resource  = [for t in ["instance", "volume", "network-interface", "key-pair", "placement-group", "capacity-reservation"] : "${local.arn_ec2}:${t}/*"]
      Condition = { ArnLike = { "ec2:LaunchTemplate" = "${local.arn_ec2}:launch-template/*" } }
    },
    {
      # EKS picks the image itself for a node group without one, so it is never the template's own and only its publisher can be asked for.
      # An image and its snapshot belong to the account that published them, so their ARNs carry no account.
      Sid      = "LaunchAmazonsImages"
      Effect   = "Allow"
      Action   = ["ec2:RunInstances"]
      Resource = [for t in ["image", "snapshot"] : "arn:aws:ec2:${var.region}::${t}/*"]
      Condition = {
        ArnLike      = { "ec2:LaunchTemplate" = "${local.arn_ec2}:launch-template/*" }
        StringEquals = { "ec2:Owner" = "amazon" }
      }
    },
    {
      # A launch may name another subnet or group than its template does, so naming the template says nothing about these two.
      # The VPC module tags its subnets "shared", and EKS and its module tag the cluster's groups "owned".
      Sid      = "LaunchIntoTheClustersNetwork"
      Effect   = "Allow"
      Action   = ["ec2:RunInstances"]
      Resource = [for t in ["subnet", "security-group"] : "${local.arn_ec2}:${t}/*"]
      Condition = {
        ArnLike      = { "ec2:LaunchTemplate" = "${local.arn_ec2}:launch-template/*" }
        StringEquals = { "aws:ResourceTag/kubernetes.io/cluster/${var.cluster_name}" = ["owned", "shared"] }
      }
    },
    {
      # The residue check of destroy.yml, beyond what a refresh reads.
      Sid    = "ReadResidue"
      Effect = "Allow"
      Action = [
        "ec2:DescribeInstances",
        "ec2:DescribeVolumes",
        "elasticloadbalancing:DescribeLoadBalancers",
      ]
      Resource  = "*"
      Condition = local.in_region
    },
  ]

  cluster = [
    {
      # aws_eks_cluster and aws_efs_file_system: the resource does not exist yet, so IAM takes no ARN for the create.
      Sid       = "CreateUnscopable"
      Effect    = "Allow"
      Action    = ["eks:CreateCluster", "elasticfilesystem:CreateFileSystem"]
      Resource  = "*"
      Condition = { StringEquals = merge(local.in_region.StringEquals, local.tagging.StringEquals) }
    },
    {
      # aws_eks_cluster, aws_eks_node_group, aws_eks_addon, aws_eks_access_entry, aws_eks_access_policy_association
      Sid    = "ChangeCluster"
      Effect = "Allow"
      Action = [
        "eks:UpdateClusterConfig",
        "eks:UpdateClusterVersion",
        "eks:AssociateEncryptionConfig",
        "eks:DeleteCluster",
        "eks:CreateNodegroup",
        "eks:UpdateNodegroupConfig",
        "eks:UpdateNodegroupVersion",
        "eks:DeleteNodegroup",
        "eks:CreateAddon",
        "eks:UpdateAddon",
        "eks:DeleteAddon",
        "eks:CreateAccessEntry",
        "eks:UpdateAccessEntry",
        "eks:DeleteAccessEntry",
        "eks:AssociateAccessPolicy",
        "eks:DisassociateAccessPolicy",
        "eks:TagResource",
        "eks:UntagResource",
      ]
      Resource = local.eks_resources
    },
    {
      # aws_cloudwatch_log_group
      Sid    = "ChangeClusterLogGroup"
      Effect = "Allow"
      Action = [
        "logs:CreateLogGroup",
        "logs:PutRetentionPolicy",
        "logs:DeleteRetentionPolicy",
        "logs:DeleteLogGroup",
        "logs:TagResource",
        "logs:UntagResource",
        "logs:TagLogGroup",
      ]
      Resource = local.log_groups
    },
    {
      # EKS takes a grant on the key for secrets encryption, with the caller's right to give one.
      # The key is bootstrap's own, so nothing here makes a key, tags one or writes a key's policy.
      # No condition on who asks: EKS's documentation says kms:GrantIsForAWSResource must not be used for CreateCluster.
      # aws:ViaAWSService can be false for the same reason, and the refusal would come after the NAT gateway exists.
      # The limit is the resource instead: this one key, which encrypts nothing but the clusters CI makes.
      Sid      = "GrantClusterKey"
      Effect   = "Allow"
      Action   = ["kms:CreateGrant"]
      Resource = var.cluster_key_arn
    },
    {
      # aws_kms_key and aws_kms_alias of a cluster made from a laptop, which the nightly teardown removes.
      # An alias is authorised on itself as well as on its key.
      Sid       = "RemoveSessionKey"
      Effect    = "Allow"
      Action    = ["kms:DeleteAlias", "kms:ScheduleKeyDeletion"]
      Resource  = "${local.arn_kms}:key/*"
      Condition = local.tagged
    },
    {
      Sid      = "RemoveSessionAlias"
      Effect   = "Allow"
      Action   = ["kms:DeleteAlias"]
      Resource = "${local.arn_kms}:alias/eks/${var.cluster_name}"
    },
    {
      # Bootstrap's two keys carry the project tag too: losing one loses every root's state, the other every cluster's secrets.
      Sid    = "KeepBootstrapKeys"
      Effect = "Deny"
      Action = [
        "kms:PutKeyPolicy",
        "kms:ScheduleKeyDeletion",
        "kms:TagResource",
        "kms:UntagResource",
      ]
      Resource = [var.state_key_arn, var.cluster_key_arn]
    },
    {
      Sid      = "KeepStateKey"
      Effect   = "Deny"
      Action   = ["kms:CreateGrant"]
      Resource = var.state_key_arn
    },
    {
      # aws_efs_file_system, aws_efs_mount_target
      Sid    = "ChangeTaggedFileSystem"
      Effect = "Allow"
      Action = [
        "elasticfilesystem:UpdateFileSystem",
        "elasticfilesystem:PutLifecycleConfiguration",
        "elasticfilesystem:DeleteFileSystem",
        "elasticfilesystem:CreateMountTarget",
        "elasticfilesystem:DeleteMountTarget",
        "elasticfilesystem:ModifyMountTargetSecurityGroups",
        "elasticfilesystem:TagResource",
        "elasticfilesystem:UntagResource",
      ]
      Resource  = "arn:aws:elasticfilesystem:${var.region}:${var.account_id}:file-system/*"
      Condition = local.tagged
    },
    {
      Sid       = "TagNewFileSystem"
      Effect    = "Allow"
      Action    = ["elasticfilesystem:TagResource"]
      Resource  = "arn:aws:elasticfilesystem:${var.region}:${var.account_id}:file-system/*"
      Condition = { StringEquals = merge(local.tagging.StringEquals, { "elasticfilesystem:CreateAction" = "CreateFileSystem" }) }
    },
  ]

  boundary_arn = "${local.arn_iam}:policy/gpu-platform-ci-boundary"
  bounded      = { StringEquals = { "iam:PermissionsBoundary" = local.boundary_arn } }

  identity = [
    {
      # aws_iam_role: a role is made, trusted, given an inline policy and given its boundary only while it carries the boundary.
      # The EKS module writes one inline policy, on the cluster's role.
      # Without the condition a role made here could hold more than this one does.
      Sid    = "ChangeBoundedRoles"
      Effect = "Allow"
      Action = [
        "iam:CreateRole",
        "iam:PutRolePermissionsBoundary",
        "iam:PutRolePolicy",
        "iam:UpdateAssumeRolePolicy",
      ]
      Resource  = local.cluster_roles
      Condition = local.bounded
    },
    {
      # aws_iam_role_policy_attachment: only the policies the cluster root attaches, and only to a bounded role.
      Sid      = "AttachKnownPolicies"
      Effect   = "Allow"
      Action   = ["iam:AttachRolePolicy"]
      Resource = local.cluster_roles
      Condition = merge(local.bounded, {
        ArnLike = {
          "iam:PolicyARN" = concat([for p in local.attached_policies : "arn:aws:iam::aws:policy/${p}"], [local.encryption_policy])
        }
      })
    },
    {
      # Not held to the boundary, so the nightly teardown can also remove roles a session made from a laptop without one.
      # Nothing here adds a right to a role.
      #
      # iam:RemoveRoleFromInstanceProfile is left out: EKS names a node group's profile eks-<id>, which does not say whose it is.
      # EKS removes the profile with its node group, and the provider asks for the removal only when one is left.
      # Such a leftover stops the role's deletion, which costs nothing, and is removed by hand.
      Sid    = "RemoveClusterRoles"
      Effect = "Allow"
      Action = [
        "iam:DetachRolePolicy",
        "iam:DeleteRolePolicy",
        "iam:DeleteRole",
        "iam:UpdateRole",
        "iam:UpdateRoleDescription",
        "iam:TagRole",
        "iam:UntagRole",
      ]
      Resource = local.cluster_roles
    },
    {
      # aws_eks_cluster, aws_eks_node_group and aws_eks_addon each take a role.
      Sid       = "PassClusterRoles"
      Effect    = "Allow"
      Action    = ["iam:PassRole"]
      Resource  = local.cluster_roles
      Condition = { StringEquals = { "iam:PassedToService" = ["eks.amazonaws.com", "ec2.amazonaws.com"] } }
    },
    {
      # aws_iam_policy.cluster_encryption
      Sid    = "ChangeEncryptionPolicy"
      Effect = "Allow"
      Action = [
        "iam:CreatePolicy",
        "iam:CreatePolicyVersion",
        "iam:DeletePolicyVersion",
        "iam:DeletePolicy",
        "iam:TagPolicy",
        "iam:UntagPolicy",
      ]
      Resource = local.encryption_policy
    },
    {
      # aws_iam_openid_connect_provider of the cluster; GitHub's own provider is outside this ARN.
      Sid    = "ChangeClusterOidcProvider"
      Effect = "Allow"
      Action = [
        "iam:CreateOpenIDConnectProvider",
        "iam:DeleteOpenIDConnectProvider",
        "iam:AddClientIDToOpenIDConnectProvider",
        "iam:RemoveClientIDFromOpenIDConnectProvider",
        "iam:UpdateOpenIDConnectProviderThumbprint",
        "iam:TagOpenIDConnectProvider",
        "iam:UntagOpenIDConnectProvider",
      ]
      Resource = local.oidc_provider
    },
    {
      # Each service makes its own role on first use in an account, with the caller's right to do so.
      Sid      = "CreateServiceLinkedRoles"
      Effect   = "Allow"
      Action   = ["iam:CreateServiceLinkedRole"]
      Resource = "${local.arn_iam}:role/aws-service-role/*"
      Condition = {
        StringEquals = {
          "iam:AWSServiceName" = [
            "eks.amazonaws.com",
            "eks-nodegroup.amazonaws.com",
            "autoscaling.amazonaws.com",
            "spot.amazonaws.com",
            "elasticfilesystem.amazonaws.com",
          ]
        }
      }
    },
    {
      # EKS looks its node groups' service role up with the caller's right before it asks for a new one.
      Sid      = "ReadServiceLinkedRoles"
      Effect   = "Allow"
      Action   = ["iam:GetRole"]
      Resource = "${local.arn_iam}:role/aws-service-role/eks*"
    },
    {
      # No role loses its boundary here, and nothing named after the CI roles or the boundary changes, whatever is allowed above.
      Sid      = "KeepBoundaries"
      Effect   = "Deny"
      Action   = ["iam:DeleteRolePermissionsBoundary"]
      Resource = "*"
    },
    {
      Sid    = "KeepCIPolicies"
      Effect = "Deny"
      Action = [
        "iam:AttachRolePolicy",
        "iam:PutRolePolicy",
        "iam:UpdateAssumeRolePolicy",
        "iam:PutRolePermissionsBoundary",
        "iam:PassRole",
        "iam:CreatePolicyVersion",
        "iam:SetDefaultPolicyVersion",
        "iam:DeletePolicy",
      ]
      Resource = [
        "${local.arn_iam}:role/gpu-platform-ci-*",
        "${local.arn_iam}:policy/gpu-platform-ci-*",
      ]
    },
  ]

  # The AWS managed policies the cluster root and its modules attach; a new attachment there belongs here too.
  # hack/test/check-ci-policies.sh compares this list with the attachments written in the cluster root and in its modules.
  attached_policies = [
    "AmazonEKSClusterPolicy",
    "AmazonEKSVPCResourceController",
    "AmazonEKSWorkerNodePolicy",
    "AmazonEKS_CNI_Policy",
    "AmazonEC2ContainerRegistryReadOnly",
    "AmazonSSMManagedInstanceCore",
    "service-role/AmazonEBSCSIDriverPolicy",
    "service-role/AmazonEFSCSIDriverPolicy",
  ]
}
