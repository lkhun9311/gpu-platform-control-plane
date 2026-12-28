#!/usr/bin/env bash
# Runs one boundary suite on a kind cluster of its own with a detector beside it, and scores both, free.
#
#   hack/tenant-boundary/detect/run-kind.sh attacks <out-dir>   # attacks.sh: the real gateway, controller and Kueue
#   hack/tenant-boundary/detect/run-kind.sh lab <out-dir>       # run.sh: the bundle with stand-in Pods
#
#   CPUSET=16-31        confines the kind nodes to those CPUs, as the suites already do
#   MIN_AVAIL_GIB=N     refuses to start with less memory available (default 12)
#   PREFLIGHT_ONLY=1    stops after the refusals, before anything is created
#
# What it does not do:
#   - use a cluster it did not create: the suite refuses a taken name, and detect.sh checks the ownership marker and the
#     node ids again before the first attempt;
#   - use the caller's kubeconfig or its current context: the suites name their context and read a private file;
#   - run the contract suite, whose egress checks connect to a host outside the cluster.
# Every attempt of the two suites aims at a Pod, a Service or the API server of its own cluster.
# The setup itself still downloads the pinned Calico manifest and pulls pinned images.
#
# It exits with score.py's status: 0 every attempt refused and the evidence whole, 1 an attempt got through, 2 NO RESULT.
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
refuse() { echo "refuse: $*" >&2; exit 2; }
[ $# -eq 2 ] || { echo "usage: $0 attacks|lab <out-dir>" >&2; exit 2; }
SUITE=$1 OUT=$2
case "$SUITE" in
  attacks) SCRIPT=$HERE/../attacks.sh CLUSTER=tenant-attack ;;
  lab) SCRIPT=$HERE/../run.sh CLUSTER=tenantlab ;;
  contract) refuse "the contract suite connects to a host outside the cluster" ;;
  *) refuse "'$SUITE' is neither attacks nor lab" ;;
esac
[ "${TB_PLATFORM:-kind}" = kind ] || refuse "this builds its own kind cluster, not TB_PLATFORM=$TB_PLATFORM"
# A kept cluster would leave a run whose end nobody checks, and STOP_AFTER would leave one without an attempt.
[ "${KEEP:-0}" = 0 ] && [ -z "${STOP_AFTER:-}" ] || refuse "KEEP and STOP_AFTER belong to the suites, not to a detection run"
for tool in kind docker kubectl python3 jq; do command -v "$tool" >/dev/null || refuse "missing $tool"; done
[ ! -e "$OUT" ] || [ -z "$(ls -A "$OUT")" ] || refuse "$OUT is not empty"
listed=$(kind get clusters 2>&1) || refuse "could not list the kind clusters: ${listed:0:200}"
grep -qxF "$CLUSTER" <<<"$listed" && refuse "a kind cluster named $CLUSTER already exists and this run did not create it"
avail=$(awk '/^MemAvailable:/ {print int($2 / 1048576)}' /proc/meminfo)
[ "${avail:-0}" -ge "${MIN_AVAIL_GIB:-12}" ] || refuse "only ${avail:-0} GiB of memory is available, less than ${MIN_AVAIL_GIB:-12}"
[ "${PREFLIGHT_ONLY:-0}" != 1 ] || { echo "preflight: ok for $SUITE"; exit 0; }

PRIVATE=$(mktemp -d) || exit 2
trap 'rm -rf "$PRIVATE"' EXIT
rc=0
env -u TB_SUITE TB_DETECT=1 TB_PLATFORM=kind KUBECONFIG="$PRIVATE/kubeconfig" "$SCRIPT" "$OUT" || rc=$?
# The suite's own status is kept beside the score, because a suite that failed can still hold whole evidence.
echo "suite $SUITE exited $rc"
[ -d "$OUT/detect" ] || refuse "the suite stopped before it recorded anything; see $OUT/run.log"
score=0
python3 -I "$HERE/score.py" "$OUT" || score=$?
listed=$(kind get clusters 2>&1) || listed=$CLUSTER
if grep -qxF "$CLUSTER" <<<"$listed"; then
  echo "FAIL the cluster $CLUSTER is still listed after the run" >&2
  exit 2
fi
exit "$score"
