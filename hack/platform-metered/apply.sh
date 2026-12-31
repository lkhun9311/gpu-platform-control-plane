#!/usr/bin/env bash
# Applies a render of config/platform-metered wave by wave, as Argo CD would, on a cluster that has no Argo CD.
#
#   bash hack/platform-metered/apply.sh CONTEXT RENDER WORKDIR
#
# CONTEXT is the kube context, named on purpose.
# RENDER is what kustomize built, and WORKDIR a directory the waves are written to.
# The waves are the objects' own argocd.argoproj.io/sync-wave annotations, lowest first.
# After each wave it waits until every Deployment and StatefulSet of that wave has rolled out, so a database is ready
# before the control API starts, and the control API has migrated and is ready before a gateway replica starts.
# An object without a wave stops it before anything is applied.
# The Secrets of hack/platform-metered/secrets.tsv have to exist first; a Pod that waits for one never rolls out, and the
# wait then fails by its bound and names the workload.
#
#   ROLLOUT_WAIT=300   seconds one workload may take to roll out
#
# Exit 0 when every wave is applied and rolled out, 2 when the render was refused, 1 when a wave failed.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd) || exit 2
KCTX=${1:-}
RENDER=${2:-}
WORK=${3:-}
ROLLOUT_WAIT=${ROLLOUT_WAIT:-300}
refuse() { echo "apply: $*" >&2; exit 2; }
if [ $# != 3 ] || [ -z "$KCTX" ] || [ -z "$RENDER" ] || [ -z "$WORK" ]; then refuse "usage: apply.sh CONTEXT RENDER WORKDIR"; fi
[[ $ROLLOUT_WAIT =~ ^[1-9][0-9]*$ ]] || refuse "ROLLOUT_WAIT must be a whole number of seconds, got '$ROLLOUT_WAIT'"
[ -s "$RENDER" ] || refuse "$RENDER is missing or empty"
for tool in kubectl python3; do
  command -v "$tool" >/dev/null || refuse "missing $tool"
done
k() { kubectl --context "$KCTX" --request-timeout=60s "$@"; }
# The rollout waits carry a --timeout of their own, which a shorter request bound would cut.
kwait() { kubectl --context "$KCTX" "$@"; }

waves=$(python3 -I -B "$HERE/render.py" split "$RENDER" "$WORK") && [ -n "$waves" ] || refuse "the render could not be split into waves, or holds none"
for w in $waves; do
  file=$WORK/wave-$w.yaml
  rolls=$(python3 -I -B "$HERE/render.py" rollouts "$file") || { echo "apply: cannot read the workloads of wave $w" >&2; exit 1; }
  echo "apply: wave $w"
  applied=""
  # A namespace made a moment ago can refuse its first object, so a wave is tried again before it counts as failed.
  for try in 1 2 3 4 5; do
    if k apply --server-side --force-conflicts -f "$file"; then applied=1; break; fi
    echo "apply: wave $w did not apply on try $try" >&2
    sleep 5
  done
  [ -n "$applied" ] || { echo "apply: wave $w was not applied" >&2; exit 1; }
  while IFS=$'\t' read -r kind ns name; do
    [ -n "$kind" ] || continue
    kwait -n "$ns" rollout status "$kind/$name" --timeout="${ROLLOUT_WAIT}s" ||
      { echo "apply: $kind $ns/$name of wave $w did not roll out within ${ROLLOUT_WAIT}s" >&2; exit 1; }
  done <<<"$rolls"
done
echo "apply: every wave is applied and rolled out: $(tr '\n' ' ' <<<"$waves")"
