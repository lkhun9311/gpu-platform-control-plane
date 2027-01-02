# What reaches a node's user data, and which zone the NAT gateway is in.
#
# The real modules are planned here because the EKS module is the part that can drop the user data in silence.
# The provider is mocked, so nothing here reaches AWS.

mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
  }
  mock_data "aws_caller_identity" {
    defaults = { arn = "arn:aws:iam::111122223333:role/test", account_id = "111122223333" }
  }
  mock_data "aws_iam_session_context" {
    defaults = { issuer_arn = "arn:aws:iam::111122223333:role/test" }
  }
  mock_data "aws_partition" {
    defaults = { partition = "aws", dns_suffix = "amazonaws.com" }
  }
  mock_data "aws_kms_key" {
    defaults = { arn = "arn:aws:kms:ap-northeast-2:111122223333:key/bootstrap" }
  }
  override_data {
    target = data.aws_ec2_instance_type_offerings.gpu
    values = { locations = ["ap-northeast-2a", "ap-northeast-2b", "ap-northeast-2c"] }
  }
  override_data {
    target = data.aws_ec2_instance_type_offerings.gpu_single
    values = { locations = ["ap-northeast-2a", "ap-northeast-2c", "ap-northeast-2d"] }
  }
  override_data {
    target = data.aws_ec2_instance_type_offerings.gpu_shared
    values = { locations = ["ap-northeast-2a", "ap-northeast-2c", "ap-northeast-2d"] }
  }
  override_data {
    target = data.aws_availability_zones.available
    values = { names = ["ap-northeast-2a", "ap-northeast-2b", "ap-northeast-2c", "ap-northeast-2d"] }
  }
  override_data {
    target = data.aws_servicequotas_service_quota.gpu_on_demand
    values = { value = 52 }
  }
  override_data {
    target = data.aws_servicequotas_service_quota.gpu_spot
    values = { value = 8 }
  }
  override_data {
    target = data.aws_ec2_instance_type.gpu
    values = { default_vcpus = 48 }
  }
  override_data {
    target = data.aws_ec2_instance_type.gpu_single
    values = { default_vcpus = 4 }
  }
  override_data {
    target = data.aws_ec2_instance_type.gpu_shared
    values = { default_vcpus = 8 }
  }
  override_data {
    target = data.aws_iam_policy_document.ebs_csi_assume
    values = { json = "{}" }
  }
  # The provider validates ARN shape at plan even under a mock, and a generated string is not one.
  override_data {
    target = data.aws_iam_role.ci_apply
    values = { arn = "arn:aws:iam::444455556666:role/test-ci-apply" }
  }
}

variables {
  allowed_account_ids = ["111122223333"]
  # Set, because an empty name fails the root's check block, and a failed check fails a test run.
  permissions_boundary_name = "test-boundary"
}

run "every_node_group_asks_the_mirror_first" {
  command = plan

  # The module keeps cloudinit_pre_nodeadm only for a group it takes for AL2023, and says nothing about one it does not.
  assert {
    condition     = length(module.eks.eks_managed_node_groups) == 4 && alltrue([for g in module.eks.eks_managed_node_groups : g.platform == "al2023"])
    error_message = "A node group the module does not take for AL2023 gets no mirror: ${jsonencode({ for k, g in module.eks.eks_managed_node_groups : k => g.platform })}."
  }

  assert {
    condition     = startswith(local.node_mirror_user_data[0].content, "#!/bin/bash\nMIRROR_REGION=ap-northeast-2\n")
    error_message = "cloud-init runs the part only with a shebang first, and the script needs its region."
  }
}

run "a_pinned_zone_holds_the_nat_gateway_too" {
  command = plan

  variables {
    gpu_availability_zone = "ap-northeast-2c"
  }

  # The VPC module puts its single NAT gateway in the first zone it is given.
  assert {
    condition     = tolist(module.vpc.azs) == tolist(["ap-northeast-2c", "ap-northeast-2a", "ap-northeast-2b", "ap-northeast-2d"])
    error_message = "The zone the GPU nodes are pinned to must come first and no zone may be lost, got ${jsonencode(module.vpc.azs)}."
  }
}
