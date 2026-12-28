# SIGKILLs the one process of container $1 from a Pod that shares its node's process ids, and prints that process's id.
# Run by hack/billing-e2e-kind.sh in a privileged hostPID Pod on the gateway's node, so a kind node and an EKS node are
# handled by the same commands and neither needs a shell of its own.
# The container's id is looked up in each process's cgroup, which names it under both cgroup drivers.
# More or fewer than one process is refused, because killing a guess could end something this run does not own.
cid=$1
[ "${#cid}" -ge 32 ] || { echo "container id '$cid' is too short to name one container" >&2; exit 2; }
pids=""
for p in "${PROC:-/proc}"/[0-9]*; do
  grep -q "$cid" "$p/cgroup" 2>/dev/null && pids="$pids ${p##*/}"
done
set -- $pids
[ $# = 1 ] || { echo "container $cid has $# processes ($pids), not one" >&2; exit 1; }
kill -9 "$1" && echo "$1"
