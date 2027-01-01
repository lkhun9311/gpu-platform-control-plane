#!/usr/bin/env bash
# Can the usage of every gateway replica reach one correct invoice while replicas are killed, replaced and rolled (#1145)?
#
#   bash hack/meter-replicas/rehearse-kind.sh
#
# On a kind cluster of its own, made and deleted by hack/billing-e2e-kind.sh, whose setup it reuses, it replaces the
# single gateway by config/gateway-ha-metered and points the control API at its three replicas.
# Then each cell runs one window of load, one fault and one invoice (hack/meter-replicas/cells.sh):
#   steady       no fault
#   kill         one replica's process gets SIGKILL and starts again on its volume
#   replace      one replica's Pod is deleted with a second of grace, and a new Pod gets its name and volume
#   volume-lost  one replica's volume is deleted while it holds rows that nobody has read
#   roll         every replica is rolled while the control API is down
#   scale-down   the StatefulSet goes to two replicas while the third holds rows that nobody has read
#   after        no fault, with two replicas, so a source that holds invoices for good would show
# hack/meter-replicas/score.py registers what each cell must show and compares the client's records, each replica's
# ledger, the control API's copy and the invoice.
#
# The engine is the CPU stub, and all three replicas are on one node, so nothing here says what a lost node costs.
#
#   OUT=dir              where the evidence goes; it must not exist yet
#   CELLS="a b"          runs only these cells; the verdict is then NO RESULT, because the others are missing
#   KEEP=1               leaves the cluster up
#   ALLOW_OTHER_KIND=1   runs beside another session's kind cluster
#
# Exit 0 PASS, 1 FAIL, 2 NO RESULT or a setup that failed.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 2
for tool in docker kind kubectl jq python3; do
  command -v "$tool" >/dev/null || { echo "missing tool $tool" >&2; exit 2; }
done
REGISTERED=$(python3 -B hack/meter-replicas/score.py --cells) || { echo "read the registered cells" >&2; exit 2; }
METER_CELLS=${CELLS:-$REGISTERED}
for c in $METER_CELLS; do
  grep -qx -- "$c" <<<"$(tr ' ' '\n' <<<"$REGISTERED")" || { echo "no cell is called $c" >&2; exit 2; }
done
# The borrowed setup refuses a dirty tree under the paths it builds; the overlay and the cells are part of the claim too.
dirty=$(git status --porcelain -- config hack/meter-replicas) || exit 2
[ -z "$dirty" ] || { printf 'uncommitted changes; what is rehearsed must be a commit:\n%s\n' "$dirty" >&2; exit 2; }
OUT=${OUT:-results/meter-replicas-kind/$(date -u +%Y%m%dT%H%M%SZ)}
[ ! -e "$OUT" ] || { echo "$OUT exists" >&2; exit 2; }
# The borrowed script reads CELLS as its own cells, which the hook replaces.
env -u CELLS OUT="$OUT" METER_CELLS="$METER_CELLS" AFTER_SETUP="$PWD/hack/meter-replicas/cells.sh" bash hack/billing-e2e-kind.sh ||
  echo "the run ended early; the scorer says what is missing" >&2
[ -d "$OUT" ] || exit 2
python3 -B hack/meter-replicas/score.py "$OUT" --json "$OUT/verdict.json" | tee "$OUT/verdict.txt"
exit "${PIPESTATUS[0]}"
