# What a CI run and a laptop run plan differently: the boundary, and whose key encrypts the secrets.
#
# Unlike the other two files, this one plans the real modules, so it also shows that they accept both sets of values.
# The provider is still mocked, so nothing here reaches AWS.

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
}

run "a_ci_run_makes_no_key_and_warns_of_nothing" {
  command = plan

  variables {
    permissions_boundary_name = "gpu-platform-ci-boundary"
    cluster_key_alias         = "alias/gpu-platform-cluster"
  }

  assert {
    condition     = module.eks.kms_key_policy == null && length(data.aws_kms_key.cluster) == 1
    error_message = "with cluster_key_alias set, the EKS module still plans a key of its own"
  }

  assert {
    condition     = aws_iam_role.ebs_csi.permissions_boundary == "arn:aws:iam::111122223333:policy/gpu-platform-ci-boundary"
    error_message = "the boundary's name did not reach a role"
  }
}

run "a_laptop_run_makes_its_own_key_and_is_told_it_has_no_boundary" {
  command = plan

  expect_failures = [check.permissions_boundary]

  assert {
    condition     = length(data.aws_kms_key.cluster) == 0
    error_message = "without cluster_key_alias, the root still looks a key up"
  }

  assert {
    condition     = aws_iam_role.ebs_csi.permissions_boundary == null
    error_message = "a run without a boundary name puts one on a role"
  }
}

run "a_key_arn_is_not_an_alias" {
  command = plan

  variables {
    permissions_boundary_name = "gpu-platform-ci-boundary"
    cluster_key_alias         = "arn:aws:kms:ap-northeast-2:111122223333:key/x"
  }

  expect_failures = [var.cluster_key_alias]
}
