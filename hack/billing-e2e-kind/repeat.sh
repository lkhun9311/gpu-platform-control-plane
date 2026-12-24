#!/usr/bin/env bash
# The billing-fault evidence of one EKS session: the full fault set once, then the two cut cells REPS more times, each in
# a record directory of its own, then summarize_reps.py over all of them.
# One run of a cut cell cuts eight streams at one moment, so one run says little about how often the chain gets a cut
# right; the repetitions make the claim about the chain and not about one moment's timing.
# A failed run does not stop the rest, because the summary counts every run and refuses a set that lacks any.
#
#   BASE=<dir> REPS=10 TARGET=eks KCTX=<context> EKSINT_RUN=<run id> bash hack/billing-e2e-kind/repeat.sh
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
BASE=${BASE:?BASE names the directory the runs are written under}
REPS=${REPS:-10}
[[ $REPS =~ ^[0-9]+$ ]] && [ "$REPS" -ge 1 ] || { echo "REPS must be a whole number of at least 1, got '$REPS'" >&2; exit 2; }
# Runs left in BASE by an earlier invocation would be summarized as this one's if every new run failed before scoring.
if [ -d "$BASE" ] && [ -n "$(ls -A "$BASE")" ]; then
  echo "BASE $BASE already holds files; each set of runs needs a directory of its own" >&2
  exit 2
fi
# The full set is every cell the target allows, so an inherited CELLS must not narrow it.
unset CELLS
mkdir -p "$BASE/full" || exit 1
echo "repeat: the full fault set into $BASE/full"
OUT=$BASE/full bash hack/billing-e2e-kind.sh || echo "repeat: the full set exited non-zero; the summary counts it"
for i in $(seq 1 "$REPS"); do
  d=$BASE/cuts-$(printf %02d "$i")
  mkdir -p "$d" || exit 1
  echo "repeat: cut cells, repetition $i of $REPS, into $d"
  OUT=$d CELLS="engine-cut client-cancel" bash hack/billing-e2e-kind.sh ||
    echo "repeat: repetition $i exited non-zero; the summary counts it"
done
python3 hack/billing-e2e-kind/summarize_reps.py "$BASE" "$REPS"
