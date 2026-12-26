#!/usr/bin/env bash
# Runs the registered plan of docs/superpowers/specs/2026-12-26-billing-real-engine-registration.md on the stack an
# integration run left up, and stops at the first cell that is no result.
#
#   BASE=<new dir> TARGET=eks KCTX=<context> EKSINT_RUN=<run id> bash hack/billing-e2e-kind/real-engine.sh
#
# The first run holds every cell once.
# The later ones cut the engine again, because how vLLM closes a cut stream is not one thing: on 2026-12-13 it dropped 17 of
# 21 sets of streams, ended three with an error event and one with finish_reason "abort".
# The first KILLS runs also kill the gateway; more would wait out the kubelet's restart back-off on a paid card.
#
#   REPS      runs in all, the first included (default 10)
#   KILLS     how many of them kill the gateway (default 3)
#   BUDGET_S  seconds this script may take (default 7000); a run that may not fit in what is left is not started, and the
#             set then says it is short
#   ENGINE_STUB=1   the attached engine is the CPU stub, as in rehearse-eks-path.sh
#
# Exit 0 when every planned run finished, every cell passed and compare_class.py agrees with every invoice.
# Exit 3 when the plan stopped at a cell that is no result, or ran out of time; nothing after it was run.
# Exit 3 also when compare_class.py or a run's own verdict says that the evidence of a finished cell is not there.
# Exit 1 when every planned run finished and a cell or an invoice contradicts the registered claim.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
BASE=${BASE:?BASE names the new directory the runs are written under}
REPS=${REPS:-10}
KILLS=${KILLS:-3}
BUDGET_S=${BUDGET_S:-7000}
# The longest a run is allowed for in the budget: about three times what its cells took on 2026-12-13.
FIRST_S=2400
REP_S=900
for v in REPS KILLS BUDGET_S; do
  [[ ${!v} =~ ^[1-9][0-9]*$ ]] || { echo "$v must be a whole number of at least 1, got '${!v}'" >&2; exit 2; }
done
[ "$KILLS" -le "$REPS" ] || { echo "KILLS=$KILLS is more than REPS=$REPS" >&2; exit 2; }
# Runs left by an earlier invocation would be counted as this one's.
if [ -d "$BASE" ] && [ -n "$(ls -A "$BASE")" ]; then
  echo "BASE $BASE already holds files; each set of runs needs a directory of its own" >&2
  exit 2
fi
mkdir -p "$BASE" || exit 1
end=$(($(date +%s) + BUDGET_S))
FIRST_CELLS="baseline redelivery ingest-lag mixed-late engine-cut gw-killed after-gap"
stop=""
runs=()
for i in $(seq 1 "$REPS"); do
  cells=engine-cut need=$REP_S
  [ "$i" -gt "$KILLS" ] || cells="engine-cut gw-killed"
  [ "$i" != 1 ] || { cells=$FIRST_CELLS need=$FIRST_S; }
  left=$((end - $(date +%s)))
  if [ "$left" -lt "$need" ]; then
    stop="run $i was not started: ${left}s left, and it may take ${need}s"
    break
  fi
  d=$BASE/run-$(printf %02d "$i")
  mkdir -p "$d" || exit 1
  echo "real-engine: run $i of $REPS ($cells) into $d"
  rc=0
  OUT=$d CELLS=$cells STOP_ON_NO_RESULT=1 bash hack/billing-e2e-kind.sh || rc=$?
  runs+=("$d")
  # A run is a result when its verdict is PASS or FAIL; one that died left none, and every other verdict answers nothing.
  if [ "$rc" = 3 ] || ! grep -qE '"verdict": "(PASS|FAIL)"' "$d/verdict.json" 2>>"$BASE/driver.log"; then
    stop="run $i ended at a cell that is no result (exit $rc)"
    break
  fi
done
brc=0
if [ ${#runs[@]} -gt 0 ]; then
  python3 hack/billing-e2e-kind/compare_class.py --json "$BASE/classes.json" "${runs[@]}" >"$BASE/classes.txt" 2>&1 || brc=$?
  cat "$BASE/classes.txt"
  if [ "$brc" = 3 ]; then
    stop=${stop:-"compare_class.py found a cell without its evidence"}
  elif [ "$brc" != 0 ]; then
    brc=1
  fi
fi
for d in "${runs[@]}"; do
  grep -q '"verdict": "PASS"' "$d/verdict.json" 2>/dev/null || brc=1
done
{
  echo "planned=$REPS ran=${#runs[@]} kills=$KILLS"
  echo "stopped=${stop:-no}"
  if [ -n "$stop" ]; then echo "set=NO RESULT"; elif [ "$brc" = 0 ]; then echo "set=PASS"; else echo "set=FAIL"; fi
} | tee "$BASE/set.txt"
[ -z "$stop" ] || exit 3
exit "$brc"
