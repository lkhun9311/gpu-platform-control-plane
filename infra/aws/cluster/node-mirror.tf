# The user data that makes every node try the account's ECR mirror first (node-mirror.sh says how and why).
#
# The studies and the manifests keep the public names, so one place decides where the bytes come from.
# bootstrap's ecr.tf makes the repositories and hack/mirror-public-images.sh fills them.
locals {
  # cloud-init runs a part of this type only when it starts with a shebang.
  node_mirror_user_data = [{
    content_type = "text/x-shellscript"
    content      = "#!/bin/bash\nMIRROR_REGION=${var.region}\n${file("${path.module}/node-mirror.sh")}"
  }]
}
