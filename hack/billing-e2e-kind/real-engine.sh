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
# The set's verdict and the exit code are decide.py's, over every planned run and compare_class.py's comparison of them all.
# Exit 0 is PASS, and 1 is FAIL: every planned run is a result, and a cell or an invoice contradicts the registered claim.
# Exit 3 is NO RESULT: the plan stopped at a cell that is none or ran out of time, or evidence of a finished cell is not there.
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
verdicts=()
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
  # A run is stopped at its allowance, because a slow engine alone can outlast it and the budget is only looked at before a run.
  OUT=$d CELLS=$cells STOP_ON_NO_RESULT=1 timeout -k 60 "$need" bash hack/billing-e2e-kind.sh || rc=$?
  runs+=("$d")
  # 124 is timeout's own, and 137 the kill of one that did not go.
  if [ "$rc" = 124 ] || [ "$rc" = 137 ]; then
    stop="run $i was stopped after its ${need}s"
    break
  fi
  if ! python3 hack/billing-e2e-kind/decide.py --result "$rc" "$d/verdict.json" 2>>"$BASE/driver.log"; then
    stop="run $i ended at a cell that is no result (exit $rc)"
    break
  fi
  verdicts+=("$d/verdict.json")
done
if [ ${#runs[@]} -gt 0 ]; then
  # Its exit code is not read, because it writes its verdict into classes.json, and one that died wrote none.
  python3 hack/billing-e2e-kind/compare_class.py --json "$BASE/classes.json" "${runs[@]}" >"$BASE/classes.txt" 2>&1
  cat "$BASE/classes.txt"
fi
src=0
word=$(python3 hack/billing-e2e-kind/decide.py --all $((REPS + 1)) "$BASE/classes.json" "${verdicts[@]}" 2>>"$BASE/driver.log") || src=$?
# A rule that did not answer leaves no word, and its own exit code could be read as FAIL.
[ -n "$word" ] || { word=NO_RESULT src=3; }
[ "$src" != 3 ] || stop=${stop:-"the evidence of a finished cell is not there; classes.txt names it"}
{
  echo "planned=$REPS ran=${#runs[@]} kills=$KILLS"
  echo "stopped=${stop:-no}"
  echo "set=${word/_/ }"
} | tee "$BASE/set.txt"
exit "$src"
