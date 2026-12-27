#!/usr/bin/env bash
# The loan that Kueue v0.18.3 does not give back, on that release and on a patched build of it, with the same workload (issue 1011).
# It is a comparison of its own: a policy that meets a defect is not a policy that lost, so none of this enters the policy comparison.
#
# Usage: OUT=<new directory> KUEUE_PATCHED_IMAGE=<local image built from v0.18.3 with the fix> hack/sched-policy/defect.sh
# It needs no GPU, because which jobs to end is decided from quotas and node labels: three throwaway kind clusters with each controller, in turn.
set -euo pipefail
cd "$(dirname "$0")/../.."
: "${OUT:?set OUT to a new directory for the evidence}" "${KUEUE_PATCHED_IMAGE:?name the patched controller image}"
[ ! -e "$OUT" ] || { echo "defect.sh: $OUT exists" >&2; exit 2; }
docker image inspect "$KUEUE_PATCHED_IMAGE" >/dev/null
mkdir -p "$OUT"
for rep in 1 2 3; do
  order="release patched"
  [ "$rep" = 2 ] && order="patched release"
  for build in $order; do
    image=
    [ "$build" = patched ] && image=$KUEUE_PATCHED_IMAGE
    # The same policy, segment and placement rule each time, so the controller's image is all that differs.
    KUEUE_IMAGE=$image SEGMENTS=give-back-singles OUT=$OUT/$build-$rep hack/sched-policy/run.sh topology
  done
done
python3 hack/sched-policy/defect.py "$OUT"
