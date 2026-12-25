#!/usr/bin/env bash
# How long does a device-holder keep its device after it is told to stop?
#
# The reclaim experiment established that a workload ignoring SIGTERM defeats quota reclaim while its
# remaining service fits inside the termination grace period, and is cut off at grace once it does not. That
# gives a model:
#
#     held = min(remaining service, grace period)
#
# and the model matters because grace is set by the tenant being preempted. It is what the admission cap in
# internal/webhook/v1/gpupod_webhook.go is for, so it should be measured rather than assumed.
#
# WHY NOT THROUGH THE QUEUELAB
#
# MLTrainingJob has no grace field, so the lab cannot vary the axis this tests. More to the point, the lab's
# TerminationContractTrace REFUSES any dose whose remaining service does not match the declared regime — it
# encodes grace=30 as an axiom and rejects every configuration that would probe it. This runs plain Jobs so
# the parameter is actually free.
#
# WHAT IS MEASURED
#
# Wall time from the delete call returning to the Pod object being gone. That includes the API round trips at
# both ends, so it is an upper bound on the container's own shutdown; the quantity of interest here is
# seconds and the round trips are milliseconds.
set -uo pipefail

# The cluster is named and checked before anything is asked of it or changed in it.
# shellcheck source=hack/lib/kube-context.sh
. "$(dirname "$0")/lib/kube-context.sh" || exit 2
kc_check || exit 1

NS=${NS:-grace-probe}
REMAINING=${REMAINING:-45}
GRACES=${GRACES:-"10 20 30 60 120"}
IMAGE=${IMAGE:-busybox:1.36}
OUT=${OUT:-./ex/grace-holds.json}

say () { echo "  $*"; }

cleanup () { k delete ns "$NS" --ignore-not-found --wait=false >/dev/null 2>&1; }
trap cleanup EXIT

k create ns "$NS" --dry-run=client -o yaml | k apply -f - >/dev/null 2>&1 \
  || { echo "ABORT: could not create the namespace $NS in $KCTX, so nothing was measured" >&2; exit 1; }

say "=== remaining service ${REMAINING}s, sweeping the grace period ==="
say "the workload is 'sleep' as PID 1, which ignores SIGTERM without a handler — the arm that defeats reclaim"
echo

rows=""
# What kept a grace period from being measured, one line each.
# A record is written only when this is empty: a record with a row missing read as a finished sweep.
unmeasured=""
for G in $GRACES; do
  NAME="hold-$G"
  k -n "$NS" delete pod "$NAME" --ignore-not-found --wait=false >/dev/null 2>&1
  cat <<EOF | k apply -f - >/dev/null 2>&1
apiVersion: v1
kind: Pod
metadata: {name: $NAME, namespace: $NS}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: $G
  containers:
    - {name: c, image: "$IMAGE", command: ["sh","-c","sleep $REMAINING"]}
EOF
  ready=""
  for _ in $(seq 40); do
    [ "$(k -n "$NS" get pod "$NAME" -o jsonpath='{.status.phase}' 2>/dev/null)" = "Running" ] && { ready=1; break; }
    sleep 1
  done
  [ -z "$ready" ] && { say "grace=${G}s: the Pod never ran"; unmeasured="$unmeasured grace=${G}s:never-ran"; continue; }

  # Deleted at a fixed point into its service so every case has the same amount left.
  sleep 2
  t0=$(date +%s%N)
  if ! k -n "$NS" delete pod "$NAME" --wait=false >/dev/null 2>&1; then
    say "grace=${G}s: the delete call failed, so there is no hold to time"
    unmeasured="$unmeasured grace=${G}s:delete-failed"
    continue
  fi
  held=""
  for _ in $(seq 400); do
    # Only a read that succeeded and found nothing says the Pod is gone.
    # A timeout, a refused connection and a context that is no longer there all exit non-zero, some with "not found" in
    # their text, and reading any of them as "gone" recorded the time to the first failed read.
    if seen=$(k -n "$NS" get pod "$NAME" --ignore-not-found -o name 2>/dev/null) && [ -z "$seen" ]; then
      held=$(( ($(date +%s%N) - t0) / 1000000 )); break
    fi
    sleep 0.5
  done
  if [ -z "$held" ]; then
    say "grace=${G}s: the Pod was not seen to go within the polling budget"
    unmeasured="$unmeasured grace=${G}s:not-seen-gone"
    continue
  fi
  remaining_at_delete=$(( REMAINING - 2 ))
  predicted=$(( G < remaining_at_delete ? G : remaining_at_delete ))
  say "grace=${G}s  remaining=${remaining_at_delete}s  ->  held ${held}ms   (min model predicts ${predicted}s)"
  rows="$rows{\"graceSec\":$G,\"remainingSec\":$remaining_at_delete,\"heldMs\":$held,\"predictedSec\":$predicted},"
done

if [ -n "$unmeasured" ] || [ -z "$rows" ]; then
  echo "ABORT: no record is written, since not every grace period was measured:${unmeasured:- none ran}" >&2
  exit 1
fi

mkdir -p "$(dirname "$OUT")"
cat > "$OUT" <<EOF
{
  "experiment": "how long a device-holder keeps its device after being told to stop",
  "workload": "sleep as PID 1, which ignores SIGTERM without a handler",
  "model": "held = min(remaining service, grace period)",
  "remainingServiceSec": $REMAINING,
  "deletedAfterSec": 2,
  "rows": [${rows%,}],
  "measures": "wall time from the delete call returning to the Pod object being gone; includes an API round trip at each end, so it is an upper bound on the container's own shutdown",
  "whyItMatters": "grace is set by the tenant being preempted, so it bounds how long a borrower keeps a device its owner has already reclaimed. internal/webhook/v1 caps it at 120s for device holders."
}
EOF
echo
say "record written to $OUT"
