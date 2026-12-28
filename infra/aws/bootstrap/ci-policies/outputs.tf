locals {
  plan_state = [
    local.state_list,
    local.state_key,
    {
      Sid      = "ReadClusterState"
      Effect   = "Allow"
      Action   = ["s3:GetObject"]
      Resource = "${var.state_bucket_arn}/cluster/terraform.tfstate"
    },
    {
      # A plan takes the lock and must not be able to overwrite the state.
      Sid      = "LockClusterState"
      Effect   = "Allow"
      Action   = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"]
      Resource = "${var.state_bucket_arn}/cluster/terraform.tfstate.tflock"
    },
  ]

  apply_state = [
    local.state_list,
    local.state_key,
    {
      Sid    = "WriteState"
      Effect = "Allow"
      Action = ["s3:GetObject", "s3:PutObject"]
      Resource = [
        "${var.state_bucket_arn}/cluster/terraform.tfstate",
        "${var.state_bucket_arn}/argo-bootstrap/terraform.tfstate",
      ]
    },
    {
      Sid    = "LockState"
      Effect = "Allow"
      Action = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"]
      Resource = [
        "${var.state_bucket_arn}/cluster/terraform.tfstate.tflock",
        "${var.state_bucket_arn}/argo-bootstrap/terraform.tfstate.tflock",
      ]
    },
  ]
}

output "boundary" {
  description = "Permissions boundary of every role the CI apply role makes."
  value       = jsonencode({ Version = "2012-10-17", Statement = local.boundary })
}

# Keyed by the suffix of the policy's name, and split because IAM holds a managed policy to 6,144 characters.
output "apply" {
  description = "Managed policies of the CI apply role."
  value = {
    read     = jsonencode({ Version = "2012-10-17", Statement = local.reads })
    state    = jsonencode({ Version = "2012-10-17", Statement = local.apply_state })
    network  = jsonencode({ Version = "2012-10-17", Statement = local.network })
    cluster  = jsonencode({ Version = "2012-10-17", Statement = local.cluster })
    identity = jsonencode({ Version = "2012-10-17", Statement = local.identity })
  }
}

output "plan" {
  description = "Managed policies of the CI plan role."
  value = {
    read  = jsonencode({ Version = "2012-10-17", Statement = local.reads })
    state = jsonencode({ Version = "2012-10-17", Statement = local.plan_state })
  }
}
