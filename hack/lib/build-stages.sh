# shellcheck shell=bash
# The legacy builder keeps the build stage of a two-stage Dockerfile as an untagged image of about 2.5 GB.
# Every commit that is rehearsed leaves one per image, and they filled the disk once.

# drop_old_build_stages: removes the untagged images of this repository's build stages that are older than a day.
# A younger one stays, because the next build of the same commit finds its cache there.
# The label is what tells them from another project's images, which are never touched.
# Failing to clean up is said and stops nothing, because the build does not depend on it.
drop_old_build_stages() {
  docker image prune -f --filter label=gpuaas.build-stage --filter until=24h ||
    echo "the old build stages were not removed" >&2
}
