#!/usr/bin/env bash
# Builds the images the integration phases run, from this commit, and writes the env file run.sh reads them from.
#
#   TARGET=kind KIND_CLUSTER=name hack/eks-integration/images.sh <images.env>
#       builds with a local tag and loads each image into the named kind cluster.
#   TARGET=eks IMAGE_PREFIX=<registry>/gpu-platform-e2e hack/eks-integration/images.sh <images.env>
#       builds and pushes to the end-to-end harness's ECR repositories, which infra/aws/bootstrap/ecr.tf already holds.
#
# Billing has no repository of its own there, so its image is pushed to the control API's repository under a tag that
# starts with billing-; adding gpu-platform-e2e/billing to e2e_repositories would give it its own, and is not done here
# because this preparation creates no AWS resource.
# It is meant to run before a paid session buys its card, so no GPU minute waits on a build.
# Expected: 5 to 10 minutes on a warm Go and Gradle cache, about 3 GiB of memory at the Gradle step.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
ENV_OUT=${1:?usage: images.sh <images.env>}
TARGET=${TARGET:?TARGET must be kind or eks}
die() { echo "images.sh: $*" >&2; exit 1; }

dirty=$(git status --porcelain --untracked-files=no -- cmd internal api services Dockerfile Dockerfile.gateway \
  Dockerfile.benchharness experiments/gateway-ha hack/eks-integration) || die "could not read the tree's state"
[ -z "$dirty" ] || die "uncommitted changes under the built paths; the images must be a commit's:
$dirty"
COMMIT=$(git rev-parse HEAD)
TAG=eksint-${COMMIT:0:12}
# The registry's tags are immutable, so a second preparation of the same commit gets a tag of its own rather than a
# refused push; the commit stays in the tag and in the env file either way.
[ "$TARGET" = eks ] && TAG=$TAG-$(date -u +%Y%m%dT%H%M%SZ)

case "$TARGET" in
  kind)
    [ -n "${KIND_CLUSTER:-}" ] || die "TARGET=kind needs KIND_CLUSTER"
    GATEWAY_IMAGE=gateway:$TAG
    STUB_IMAGE=benchharness:$TAG
    CONTROL_API_IMAGE=control-api:$TAG
    BILLING_IMAGE=billing:$TAG
    ;;
  eks)
    [ -n "${IMAGE_PREFIX:-}" ] || die "TARGET=eks needs IMAGE_PREFIX"
    GATEWAY_IMAGE=$IMAGE_PREFIX/gateway:$TAG
    STUB_IMAGE=$IMAGE_PREFIX/benchharness:$TAG
    CONTROL_API_IMAGE=$IMAGE_PREFIX/control-api:$TAG
    BILLING_IMAGE=$IMAGE_PREFIX/control-api:billing-$TAG
    ;;
  *) die "TARGET must be kind or eks, not '$TARGET'" ;;
esac

make docker-build-gateway GATEWAY_IMG="$GATEWAY_IMAGE" || die "gateway image"
make docker-build-benchharness BENCHHARNESS_IMG="$STUB_IMAGE" || die "stub image"
(cd services/control-api && ./gradlew bootJar --max-workers=4 --console=plain) || die "control API bootJar"
(cd services/billing && ./gradlew bootJar --max-workers=4 --console=plain) || die "billing bootJar"
DOCKER_BUILDKIT=0 docker build -t "$CONTROL_API_IMAGE" services/control-api || die "control API image"
DOCKER_BUILDKIT=0 docker build -t "$BILLING_IMAGE" services/billing || die "billing image"

if [ "$TARGET" = kind ]; then
  for img in "$GATEWAY_IMAGE" "$STUB_IMAGE" "$CONTROL_API_IMAGE" "$BILLING_IMAGE"; do
    kind load docker-image "$img" --name "$KIND_CLUSTER" || die "kind load $img"
  done
  PULL=Never
else
  for img in "$GATEWAY_IMAGE" "$STUB_IMAGE" "$CONTROL_API_IMAGE" "$BILLING_IMAGE"; do
    docker push "$img" || die "push $img"
  done
  PULL=IfNotPresent
fi
{
  echo "IMAGES_COMMIT=$COMMIT"
  echo "GATEWAY_IMAGE=$GATEWAY_IMAGE"
  echo "STUB_IMAGE=$STUB_IMAGE"
  echo "CONTROL_API_IMAGE=$CONTROL_API_IMAGE"
  echo "BILLING_IMAGE=$BILLING_IMAGE"
  echo "IMAGE_PULL=$PULL"
} >"$ENV_OUT" || die "write $ENV_OUT"
echo "images.sh: wrote $ENV_OUT for $COMMIT"
