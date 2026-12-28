variable "account_id" {
  description = "Account the policies name in their ARNs."
  type        = string
}

variable "region" {
  description = "The one region the CI roles may act in."
  type        = string
}

variable "project" {
  description = "Value of the project tag every resource of the cluster root carries."
  type        = string
}

variable "cluster_name" {
  description = "cluster_name of infra/aws/cluster, which every name prefix below is built from."
  type        = string
  default     = "gpu-platform"
}

variable "state_bucket_arn" {
  description = "ARN of the Terraform state bucket."
  type        = string
}

variable "state_key_arn" {
  description = "ARN of the KMS key that encrypts the Terraform state."
  type        = string
}

variable "cluster_key_arn" {
  description = "ARN of the KMS key a cluster made in CI encrypts its secrets with."
  type        = string
}
