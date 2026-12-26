"""The AWS calls Terraform's provider makes for each resource type of infra/aws/cluster and its modules.

Read from the provider's source at PROVIDER (internal/service/*), following each resource's create, read, update and delete.
Tagging calls are included where the provider sends tags in a call of their own.
Calls behind an argument this root never sets are left out: IPAM pools, secondary CIDRs, VPN gateways, endpoint acceptance,
EFS replication protection, pod identity associations of an add-on, and a log group's own KMS key.
iam:RemoveRoleFromInstanceProfile is left out too: it is asked only for a profile EKS left behind, and ci-policies/apply.tf says why it is not given.
The provider moving to another version fails the check, because these lists were not read from it.
"""

PROVIDER = "5.100.0"

_SG_RULES = "ec2:AuthorizeSecurityGroupIngress ec2:AuthorizeSecurityGroupEgress ec2:RevokeSecurityGroupIngress ec2:RevokeSecurityGroupEgress"
_LEFTOVERS = "ec2:DetachNetworkInterface ec2:DeleteNetworkInterface"

# type: (calls of a refresh, calls of a create, update or delete)
RESOURCES = {
    "aws_vpc": (
        "ec2:DescribeVpcs ec2:DescribeVpcAttribute ec2:DescribeNetworkAcls ec2:DescribeRouteTables ec2:DescribeSecurityGroups",
        "ec2:CreateVpc ec2:ModifyVpcAttribute ec2:DeleteVpc ec2:CreateTags ec2:DeleteTags",
    ),
    "aws_subnet": ("ec2:DescribeSubnets ec2:DescribeNetworkInterfaces", f"ec2:CreateSubnet ec2:ModifySubnetAttribute ec2:DeleteSubnet {_LEFTOVERS}"),
    "aws_internet_gateway": (
        "ec2:DescribeInternetGateways",
        "ec2:CreateInternetGateway ec2:AttachInternetGateway ec2:DetachInternetGateway ec2:DeleteInternetGateway",
    ),
    "aws_route_table": (
        "ec2:DescribeRouteTables ec2:DescribeNetworkInterfaces",
        "ec2:CreateRouteTable ec2:DisassociateRouteTable ec2:DeleteRouteTable ec2:CreateRoute ec2:ReplaceRoute ec2:DeleteRoute",
    ),
    "aws_route": ("ec2:DescribeRouteTables", "ec2:CreateRoute ec2:ReplaceRoute ec2:DeleteRoute"),
    "aws_route_table_association": (
        "ec2:DescribeRouteTables",
        "ec2:AssociateRouteTable ec2:ReplaceRouteTableAssociation ec2:DisassociateRouteTable",
    ),
    "aws_eip": ("ec2:DescribeAddresses ec2:DescribeAddressesAttribute", "ec2:AllocateAddress ec2:DisassociateAddress ec2:ReleaseAddress"),
    "aws_nat_gateway": ("ec2:DescribeNatGateways", "ec2:CreateNatGateway ec2:DeleteNatGateway"),
    "aws_vpc_endpoint": (
        "ec2:DescribeVpcEndpoints ec2:DescribePrefixLists ec2:DescribeNetworkInterfaces",
        "ec2:CreateVpcEndpoint ec2:ModifyVpcEndpoint ec2:DeleteVpcEndpoints",
    ),
    "aws_security_group": (
        "ec2:DescribeSecurityGroups ec2:DescribeSecurityGroupRules ec2:DescribeNetworkInterfaces",
        f"ec2:CreateSecurityGroup ec2:DeleteSecurityGroup {_SG_RULES} {_LEFTOVERS}",
    ),
    "aws_security_group_rule": (
        "ec2:DescribeSecurityGroups ec2:DescribeSecurityGroupRules",
        f"{_SG_RULES} ec2:UpdateSecurityGroupRuleDescriptionsIngress ec2:UpdateSecurityGroupRuleDescriptionsEgress",
    ),
    "aws_vpc_security_group_ingress_rule": (
        "ec2:DescribeSecurityGroupRules",
        "ec2:AuthorizeSecurityGroupIngress ec2:ModifySecurityGroupRules ec2:RevokeSecurityGroupIngress",
    ),
    "aws_launch_template": (
        "ec2:DescribeLaunchTemplates ec2:DescribeLaunchTemplateVersions ec2:DescribeInstanceTypes",
        "ec2:CreateLaunchTemplate ec2:CreateLaunchTemplateVersion ec2:ModifyLaunchTemplate ec2:DeleteLaunchTemplate",
    ),
    "aws_ec2_tag": ("ec2:DescribeTags", "ec2:CreateTags ec2:DeleteTags"),
    # With CI's variables these three are only refreshed and forgotten: their delete makes no call (vpc.tf).
    "aws_default_route_table": ("ec2:DescribeRouteTables ec2:DescribeNetworkInterfaces", ""),
    "aws_default_network_acl": ("ec2:DescribeNetworkAcls", ""),
    "aws_default_security_group": ("ec2:DescribeSecurityGroups", ""),
    # CI removes a key a laptop session made, and never makes one (var.cluster_key_alias).
    "aws_kms_key": ("kms:DescribeKey kms:GetKeyPolicy kms:GetKeyRotationStatus kms:ListResourceTags", "kms:ScheduleKeyDeletion"),
    "aws_kms_alias": ("kms:ListAliases", "kms:DeleteAlias"),
    "aws_eks_cluster": (
        "eks:DescribeCluster",
        "eks:CreateCluster eks:UpdateClusterConfig eks:UpdateClusterVersion eks:AssociateEncryptionConfig eks:DescribeUpdate"
        " eks:DeleteCluster eks:TagResource eks:UntagResource iam:PassRole kms:CreateGrant",
    ),
    "aws_eks_node_group": (
        "eks:DescribeNodegroup",
        "eks:CreateNodegroup eks:UpdateNodegroupConfig eks:UpdateNodegroupVersion eks:DescribeUpdate eks:DeleteNodegroup"
        " eks:TagResource iam:PassRole ec2:RunInstances",
    ),
    "aws_eks_addon": ("eks:DescribeAddon", "eks:CreateAddon eks:UpdateAddon eks:DescribeUpdate eks:DeleteAddon eks:TagResource iam:PassRole"),
    "aws_eks_access_entry": ("eks:DescribeAccessEntry", "eks:CreateAccessEntry eks:UpdateAccessEntry eks:DeleteAccessEntry eks:TagResource"),
    "aws_eks_access_policy_association": ("eks:ListAssociatedAccessPolicies", "eks:AssociateAccessPolicy eks:DisassociateAccessPolicy"),
    "aws_iam_role": (
        "iam:GetRole iam:ListRolePolicies iam:ListAttachedRolePolicies",
        "iam:CreateRole iam:UpdateRole iam:UpdateRoleDescription iam:UpdateAssumeRolePolicy iam:PutRolePermissionsBoundary"
        " iam:TagRole iam:UntagRole iam:ListInstanceProfilesForRole iam:DetachRolePolicy iam:DeleteRole",
    ),
    "aws_iam_role_policy_attachment": ("iam:ListAttachedRolePolicies", "iam:AttachRolePolicy iam:DetachRolePolicy"),
    "aws_iam_policy": (
        "iam:GetPolicy iam:GetPolicyVersion",
        "iam:CreatePolicy iam:CreatePolicyVersion iam:ListPolicyVersions iam:DeletePolicyVersion iam:DeletePolicy iam:TagPolicy iam:UntagPolicy",
    ),
    "aws_iam_openid_connect_provider": (
        "iam:GetOpenIDConnectProvider",
        "iam:CreateOpenIDConnectProvider iam:AddClientIDToOpenIDConnectProvider iam:RemoveClientIDFromOpenIDConnectProvider"
        " iam:UpdateOpenIDConnectProviderThumbprint iam:DeleteOpenIDConnectProvider iam:TagOpenIDConnectProvider iam:UntagOpenIDConnectProvider",
    ),
    "aws_cloudwatch_log_group": (
        "logs:DescribeLogGroups logs:ListTagsForResource",
        "logs:CreateLogGroup logs:PutRetentionPolicy logs:DeleteRetentionPolicy logs:DeleteLogGroup logs:TagResource logs:UntagResource",
    ),
    "aws_efs_file_system": (
        "elasticfilesystem:DescribeFileSystems elasticfilesystem:DescribeLifecycleConfiguration",
        "elasticfilesystem:CreateFileSystem elasticfilesystem:PutLifecycleConfiguration elasticfilesystem:UpdateFileSystem"
        " elasticfilesystem:DeleteFileSystem elasticfilesystem:TagResource elasticfilesystem:UntagResource",
    ),
    "aws_efs_mount_target": (
        "elasticfilesystem:DescribeMountTargets elasticfilesystem:DescribeMountTargetSecurityGroups ec2:DescribeSubnets",
        "elasticfilesystem:CreateMountTarget elasticfilesystem:ModifyMountTargetSecurityGroups elasticfilesystem:DeleteMountTarget",
    ),
}

# A role with an inline policy, whether written in the role or as a resource beside it, adds these.
INLINE_POLICY = ("iam:GetRolePolicy", "iam:PutRolePolicy iam:DeleteRolePolicy")

DATA = {
    "aws_availability_zones": "ec2:DescribeAvailabilityZones",
    "aws_ec2_instance_type": "ec2:DescribeInstanceTypes",
    "aws_ec2_instance_type_offerings": "ec2:DescribeInstanceTypeOfferings",
    "aws_eks_addon_version": "eks:DescribeAddonVersions",
    "aws_iam_role": "iam:GetRole",
    "aws_iam_session_context": "iam:GetRole",
    "aws_kms_key": "kms:DescribeKey",
    "aws_servicequotas_service_quota": "servicequotas:GetServiceQuota servicequotas:GetAWSDefaultServiceQuota",
    # Answered by the provider itself, or by STS, which asks for no right.
    "aws_caller_identity": "",
    "aws_iam_policy_document": "",
    "aws_partition": "",
    "aws_region": "",
}

# Written in a module but not planned with this root's variables; seen on 2026-12-26 in a plan of the real modules with a
# mocked provider.
# A type in neither list fails the check, so a module upgrade that adds one is read before it is trusted.
NOT_PLANNED = set(
    """
    aws_autoscaling_schedule aws_customer_gateway aws_db_subnet_group aws_default_vpc aws_egress_only_internet_gateway
    aws_eks_identity_provider_config aws_elasticache_subnet_group aws_flow_log aws_iam_role_policy aws_kms_external_key
    aws_kms_grant aws_kms_replica_external_key aws_kms_replica_key aws_network_acl aws_network_acl_rule aws_placement_group
    aws_redshift_subnet_group aws_vpc_dhcp_options aws_vpc_dhcp_options_association aws_vpc_ipv4_cidr_block_association
    aws_vpn_gateway aws_vpn_gateway_attachment aws_vpn_gateway_route_propagation
    data.aws_ssm_parameter data.aws_subnets
    """.split()
)
# Module calls that make nothing here: no Fargate profile and no self-managed group is configured.
UNUSED_MODULES = ("fargate-profile", "self-managed-node-group")
