# The key a cluster made in CI encrypts its secrets with.
#
# It lives here so the CI apply role makes no key: it names this one, by ARN, in every right it has on it.
# A session run from a laptop does not use it, and still makes its own key, which its teardown or the session reaper removes.
# Moving those sessions here too would make each of them need this root applied first.
# It would also have to wait until no cluster runs, because EKS cannot change a cluster's key.
resource "aws_kms_key" "cluster" {
  # Not the EKS module's "<cluster> cluster encryption key", which is how the session reaper finds a session's own key.
  description             = "Secrets encryption of the clusters CI makes, kept between them."
  enable_key_rotation     = true
  deletion_window_in_days = 7
  tags                    = var.tags

  lifecycle {
    prevent_destroy = true
  }
}

# infra/aws/cluster looks the key up by this name (var.cluster_key_alias), so no ARN is carried from one root to the other.
resource "aws_kms_alias" "cluster" {
  name          = "alias/gpu-platform-cluster"
  target_key_id = aws_kms_key.cluster.key_id
}
