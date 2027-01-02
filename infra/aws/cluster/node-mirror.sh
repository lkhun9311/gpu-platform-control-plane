# shellcheck shell=bash
# Makes the node's containerd ask this account's ECR for a Docker Hub or NGC image before it asks the public registry.
#
# It runs as root from the node's user data, which ends before nodeadm starts containerd and the kubelet.
# node-mirror.tf puts the shebang and MIRROR_REGION in front of it.
# ECR keeps layers in S3, and this VPC reaches S3 through a free gateway endpoint, while the public registries are
# behind the NAT gateway at a price per gigabyte.
#
# Nothing here may stop a node from joining, so every failure leaves containerd with the public registries alone.
#
# The kubelet's credential provider picks a registry's credential by the image's name, which still says docker.io, so
# no credential reaches the mirror through it.
# The token is therefore written as a header, and it is the node role's own: it reads what the node could read anyway.
# ECR honours it for 12 hours.
# After that the mirror refuses, containerd goes on to the public registry, and a pull costs NAT traffic again.
#
# ECR answers a layer with a redirect to S3, which refuses a request that carries a second credential.
# The header does not follow: Go's client drops Authorization when a redirect changes the host
# (hack/test/rehearse-node-mirror.sh shows it on a real containerd).
set -u
umask 077

certs=${MIRROR_CERTS_DIR:-/etc/containerd/certs.d}

mirror_say() { echo "node-mirror: $*"; }

# The role's credentials can take a moment to reach the metadata service of a new instance.
answer=""
for try in 1 2 3; do
  answer="$(timeout 20 aws ecr get-authorization-token --region "$MIRROR_REGION" \
    --query 'authorizationData[0].[authorizationToken,proxyEndpoint]' --output text)" && break
  answer=""
  mirror_say "attempt $try: no ECR token"
  sleep "${MIRROR_RETRY_S:-5}"
done
read -r token endpoint <<<"$answer"
# Checked before they are written, since a broken hosts.toml fails every pull of that registry and not the mirror's alone.
if [[ ! "${token:-}" =~ ^[A-Za-z0-9+/=]+$ || ! "${endpoint:-}" =~ ^https?://[A-Za-z0-9.:-]+$ ]]; then
  mirror_say "no usable ECR token, so this node pulls from the public registries"
  exit 0
fi

# write_hosts REGISTRY SERVER: the mirror first, and SERVER after it.
#
# "pull" without "resolve": an image named by digest is asked of the mirror and checked against that digest, and a tag is
# still resolved by the registry that owns it.
# override_path, because the repositories are named mirror/<registry>/<path> and the API root has to carry that prefix.
write_hosts() {
  local dir="$certs/$1"
  # Written beside its name and moved, so that containerd never reads half a file.
  mkdir -p "$dir" && cat >"$dir/hosts.toml.new" <<EOF && mv "$dir/hosts.toml.new" "$dir/hosts.toml"
server = "$2"

[host."$endpoint/v2/mirror/$1"]
  capabilities = ["pull"]
  override_path = true
  [host."$endpoint/v2/mirror/$1".header]
    Authorization = "Basic $token"
EOF
}

for pair in docker.io=https://registry-1.docker.io nvcr.io=https://nvcr.io; do
  if write_hosts "${pair%%=*}" "${pair#*=}"; then
    mirror_say "${pair%%=*} is asked of ECR first"
  else
    mirror_say "could not write the mirror of ${pair%%=*}; it is pulled from the public registry"
  fi
done
exit 0
