#!/usr/bin/env bash
# The legacy builder leaves each Go build stage behind, and hack/lib/build-stages.sh removes the old ones.
# This checks that every stage can be found by its label, that every script which leaves one also cleans up,
# and that the cleanup asks docker only for old images with that label.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
failed=0
bad() { echo "FAIL: $*"; failed=1; }

files=(Dockerfile Dockerfile.*)
staged=0
for f in "${files[@]}"; do
  # The number of the stage a line belongs to: the label must be in the first and in no later one.
  where=$(awk '/^FROM / { n++ } /^LABEL .*gpuaas\.build-stage/ { printf "%d ", n }' "$f")
  stages=$(grep -c '^FROM ' "$f")
  ((stages > 1)) || continue
  staged=$((staged + 1))
  [[ "$where" == "1 " ]] || bad "$f: the label must be in its build stage and only there, and it is in stage '${where}'"
done
((staged > 0)) || bad "no Dockerfile with a build stage was found, so nothing was checked"

builders=0
while IFS= read -r f; do
  # A build of a service's own directory has one stage and leaves nothing.
  first=$(grep -nE 'DOCKER_BUILDKIT=0' "$f" | grep -vE '^[0-9]+: *#' | grep -v ' services/' | head -n 1 | cut -d: -f1)
  [[ -n "$first" ]] || continue
  builders=$((builders + 1))
  call=$(grep -nE '^[^#]*\bdrop_old_build_stages\b' "$f" | head -n 1 | cut -d: -f1)
  [[ -n "$call" ]] && ((call < first)) || bad "$f builds with the legacy builder and does not call drop_old_build_stages first"
done < <(grep -rl 'DOCKER_BUILDKIT=0' hack --include='*.sh' | grep -v '^hack/test/' | sort)
((builders > 0)) || bad "no script that uses the legacy builder was found, so nothing was checked"

asked=$(docker() { echo "$*"; }; . hack/lib/build-stages.sh && drop_old_build_stages)
[[ "$asked" == "image prune -f --filter label=gpuaas.build-stage --filter until=24h" ]] || bad "the cleanup asked docker for '$asked'"
docker() { return 1; }
. hack/lib/build-stages.sh
drop_old_build_stages 2>/dev/null || bad "a cleanup that failed stopped the script that called it"

((failed == 0)) || exit 1
echo "ok: $staged Dockerfiles label their build stage, and $builders scripts drop the old ones"
