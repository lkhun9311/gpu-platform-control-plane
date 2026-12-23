#!/usr/bin/env bash
# Prints the digest ECR holds for one tag of one repository, or nothing when ECR does not hold the tag.
#
#   hack/ci-image-digest.sh REPOSITORY TAG
#
# The image build in .github/workflows/ci.yml asks this before it pushes, because the repositories are IMMUTABLE and a
# second push of a commit's tag is refused.
# The lookup used to be `aws ecr describe-images ... 2>/dev/null || true`, which turned every failure into "no image".
# The push role was never granted ecr:DescribeImages, so the call was refused on every run and nobody saw it.
#
# Exit 0 with a digest: ECR holds the tag.
# Exit 0 with nothing: ECR answered that it does not hold the tag, so the caller builds and pushes.
# Exit 3 with nothing: the role may not ask, so the caller cannot know and says so beside whatever it does next.
# Exit 1: any other failure, where pushing blind would hide the cause behind `tag invalid`.
set -uo pipefail

repository="${1:?usage: ci-image-digest.sh REPOSITORY TAG}"
tag="${2:?usage: ci-image-digest.sh REPOSITORY TAG}"

errfile="$(mktemp)" || { echo "ci-image-digest: no scratch file for the error text" >&2; exit 1; }
trap 'rm -f "$errfile"' EXIT

if out="$(aws ecr describe-images --repository-name "$repository" --image-ids "imageTag=$tag" \
  --query 'imageDetails[0].imageDigest' --output text 2>"$errfile")"; then
  case "$out" in
    sha256:*) printf '%s\n' "$out"; exit 0 ;;
    *)
      # A success without a digest is not an answer about the tag.
      echo "ci-image-digest: ECR answered '$out' for $repository:$tag, which is not a digest" >&2
      exit 1
      ;;
  esac
fi

err="$(cat "$errfile")"
case "$err" in
  *ImageNotFoundException*) exit 0 ;;
  *AccessDenied*)
    echo "ci-image-digest: the role may not call ecr:DescribeImages on $repository, so whether $tag is already there is unknown" >&2
    echo "ci-image-digest: grant it in infra/aws/bootstrap/oidc.tf (ci_image_push) and apply the bootstrap root" >&2
    exit 3
    ;;
esac
echo "ci-image-digest: could not ask ECR about $repository:$tag: $err" >&2
exit 1
