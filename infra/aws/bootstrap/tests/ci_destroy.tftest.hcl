# The destroy role's trust and grants, checked at plan time without AWS.
#
# Every provider is mocked, so the assertions read the policy documents' configured statements rather than rendered JSON.
# What is pinned is what makes the role worth separating from the apply role: who may assume it, and that it cannot grant itself more.

mock_provider "aws" {
  # Role and key resources validate their policy as JSON at plan, and a generated string is not JSON.
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
  }

  # The provider validates ARN shape at plan even under a mock, and a generated string is not one.
  override_data {
    target = data.aws_caller_identity.current
    values = { account_id = "000000000000" }
  }

  # The state statements' resources are these ARNs, and a value unknown at plan would leave the resource assertions unevaluable.
  override_resource {
    target          = aws_s3_bucket.state
    override_during = plan
    values          = { arn = "arn:aws:s3:::test-state" }
  }
  override_resource {
    target          = aws_kms_key.state
    override_during = plan
    values          = { arn = "arn:aws:kms:ap-northeast-2:000000000000:key/test" }
  }
}

mock_provider "tls" {
  # oidc.tf indexes certificates[0], and a mocked empty list would fail the plan before any assertion runs.
  override_data {
    target = data.tls_certificate.github
    values = { certificates = [{ sha1_fingerprint = "0000000000000000000000000000000000000000" }] }
  }
}

mock_provider "archive" {}

variables {
  state_bucket_name          = "test-state"
  github_repo                = "lkhun9311/gpu-platform-control-plane"
  github_repository_id       = "1"
  github_repository_owner_id = "2"
  budget_notification_emails = ["test@example.com"]
}

run "destroy_trust_is_the_infra_destroy_environment_only" {
  command = plan

  assert {
    condition = flatten([
      for s in data.aws_iam_policy_document.ci_destroy_trust.statement : [
        for c in s.condition : c.values if c.variable == "token.actions.githubusercontent.com:sub"
      ]
    ]) == ["repo:lkhun9311/gpu-platform-control-plane:environment:infra-destroy"]
    error_message = "The destroy role's sub must be exactly the infra-destroy environment."
  }

  # A second statement would be a second way in, whatever its sub says.
  assert {
    condition     = length(data.aws_iam_policy_document.ci_destroy_trust.statement) == 1
    error_message = "The destroy role's trust must have exactly one statement."
  }

  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.ci_destroy_trust.statement : alltrue([
        for c in s.condition : alltrue([
          for v in c.values : !strcontains(v, "pull_request") && !strcontains(v, ":ref:")
        ])
      ])
    ])
    error_message = "The destroy role's trust must not admit a pull_request or branch sub."
  }

  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.ci_destroy_trust.statement : alltrue([
        for c in s.condition : c.test == "StringEquals"
      ])
    ])
    error_message = "Every trust condition must be StringEquals; a StringLike would let a wildcard sub in."
  }

  assert {
    condition = flatten([
      for s in data.aws_iam_policy_document.ci_destroy_trust.statement : [
        for c in s.condition : c.values if c.variable == "token.actions.githubusercontent.com:aud"
      ]
    ]) == ["sts.amazonaws.com"]
    error_message = "The destroy role's audience must be sts.amazonaws.com, as on the other CI roles."
  }

  assert {
    condition = alltrue([
      for k, v in { repository_id = "1", repository_owner_id = "2" } : flatten([
        for s in data.aws_iam_policy_document.ci_destroy_trust.statement : [
          for c in s.condition : c.values if c.variable == "token.actions.githubusercontent.com:${k}"
        ]
      ]) == [v]
    ])
    error_message = "The destroy role's trust must pin the numeric repository and owner IDs."
  }
}

run "destroy_grants_no_wildcard_and_no_escalation" {
  command = plan

  # An Allow on "*" or on a whole service ("iam:*", "ec2:*") is the grant this role exists to avoid.
  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.ci_destroy.statement : alltrue([
        for a in s.actions : a != "*" && !endswith(a, ":*")
      ]) if s.effect != "Deny"
    ])
    error_message = "No Allow statement in the destroy policy may grant \"*\" or a whole-service wildcard such as \"iam:*\"."
  }

  # not_actions inverts the list into everything-but, which is a wildcard by another name.
  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.ci_destroy.statement : s.not_actions == null || length(s.not_actions) == 0
    ])
    error_message = "The destroy policy must not use not_actions."
  }

  # A teardown credential that could create or attach IAM could mint itself a broader one.
  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.ci_destroy.statement : alltrue([
        for a in s.actions : length(regexall("^iam:(Create|Put|Attach|Update|PassRole|Tag|Add|Set|Upload)", a)) == 0
      ]) if s.effect != "Deny"
    ])
    error_message = "The destroy policy must not grant any IAM create, put, attach, update, tag or PassRole action."
  }

  # The role's own and the other bootstrap roles' names start with gpu-platform-ci-, and a role pattern that matched them would let teardown delete its own identity.
  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.ci_destroy.statement : alltrue([
        for r in s.resources : !strcontains(r, ":role/gpu-platform-ci") && !endswith(r, ":role/*") && !endswith(r, ":role/gpu-platform-*")
      ])
    ])
    error_message = "No destroy-policy resource may match the bootstrap CI roles."
  }
}
