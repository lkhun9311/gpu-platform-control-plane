#!/usr/bin/env bash
#
# Lint and unit tests for the Python that scores the experiments offline; .github/workflows/python.yml runs exactly this.
#
#   bash hack/python-ci.sh                  every part: ruff, every suite below, the evidence scan and the five mutant suites
#   bash hack/python-ci.sh PART             one part, as a leg of the workflow's matrix runs it
#   bash hack/python-ci.sh --parts          the names of the parts, one per line
#   RUFF="uvx --from ruff==0.14.6 ruff" bash hack/python-ci.sh
#
# The parts exist because the mutant suites ran one after the other behind the unit suites, and two of them take nine minutes each.
# units is everything that is not a mutant suite, and each mutant suite is a part of its own.
# hack/test/check-ci-triggers.sh fails unless the workflow's matrix names every part, so a part cannot be left out of CI.
# Each suite runs under python -I -B: no PYTHON* variables, no user site, no current directory on sys.path and no bytecode,
# so a test cannot pass on something only one machine has.
# A suite that runs no test, or skips one, fails, because neither checks anything.
# The workflow's path filter lists each suite and every directory its tests read; a suite added here needs its paths there.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
PARTS=(units a10g-mutants e2e-mutants wrong-answers-mutants log-loss-mutants-1 log-loss-mutants-2 triton-rollout-mutants)
PART=${1-all}
if [ "$PART" = --parts ]; then
  printf '%s\n' "${PARTS[@]}"
  exit 0
fi
# An unknown part must not run nothing and pass.
known=0
for p in all "${PARTS[@]}"; do
  [ "$PART" = "$p" ] && known=1
done
[ "$known" = 1 ] || { echo "python-ci: no part named '$PART'; the parts are: ${PARTS[*]}" >&2; exit 2; }
[ "$#" -le 1 ] || { echo "python-ci: at most one part" >&2; exit 2; }
want() { [ "$PART" = all ] || [ "$PART" = "$1" ]; }
RUFF=${RUFF:-ruff}
PY=${PY:-python3}
SUITES=(
  experiments/a10g-capacity/test
  experiments/mlops-lineage
  experiments/gateway-replica-limit
  experiments/multi-pod-ddp
  experiments/multi-gpu-throughput
  hack/vllm-plugins
  hack/eks-serve/prefix-route-study
  hack/eks-serve/holdcap-study
  hack/eks-serve/pool-study
  hack/eks-serve/release-study
  hack/gie-epp
  hack/e2e-kind
  hack/incident-kind
  hack/eks-serve/gpu-case
  hack/eks-serve/rollback-case
  hack/prospective-pilot
  hack/python-ci-check
  experiments/pd-719/test
  hack/tenant-boundary
  hack/model-release
  hack/ray-elastic
  hack/serving-failover
  hack/autoscale-late
  hack/silent-node
  hack/wrong-answers
  hack/meter-replicas
  hack/triton-rollout
  hack/log-loss
  hack/platform-metered
)
LOG=$(mktemp -d)
fails=0

if want units; then
# Every committed test file must run somewhere: in a suite above that discovers it, or in a Makefile recipe that runs it.
# Two suites sat outside both until 2026-12-06, so their 138 tests ran nowhere and nothing said so.
"$PY" -I -B hack/python-ci-check/check_tests_run.py "${SUITES[@]}" || fails=$((fails + 1))

# shellcheck disable=SC2086 # RUFF may be a command with arguments.
$RUFF --version
# shellcheck disable=SC2086
if $RUFF check --no-cache experiments/a10g-capacity "${SUITES[@]}"; then
  echo "ok   ruff"
else
  echo "FAIL ruff"
  fails=$((fails + 1))
fi

for s in "${SUITES[@]}"; do
  name=${s//\//_}
  "$PY" -I -B -m unittest discover -s "$s" -t "$s" -p 'test_*.py' > "$LOG/$name.log" 2>&1
  rc=$?
  ran=$(sed -n 's/^Ran \([0-9]*\) tests\? in .*/\1/p' "$LOG/$name.log")
  # A skipped test exits 0 and checks nothing, and none of these suites skips by design.
  skipped=$(sed -n 's/^OK (.*skipped=\([0-9]*\).*/\1/p' "$LOG/$name.log")
  if [ -n "$skipped" ]; then
    echo "FAIL $s: $skipped test(s) skipped"
    fails=$((fails + 1))
  elif [ "$rc" = 0 ] && [ "${ran:-0}" -gt 0 ]; then
    echo "ok   $s: $ran tests"
  else
    echo "FAIL $s: exit $rc, ${ran:-0} tests"
    tail -40 "$LOG/$name.log"
    fails=$((fails + 1))
  fi
done
fi

if want a10g-mutants; then
# Each mutant restores one rule the A10G scorer must hold, and the run fails unless the tests catch every one.
"$PY" -B experiments/a10g-capacity/test/mutate.py > "$LOG/mutants.log" 2>&1
rc=$?
if [ "$rc" = 0 ]; then
  echo "ok   a10g mutants: $(tail -1 "$LOG/mutants.log")"
else
  echo "FAIL a10g mutants (exit $rc)"
  grep -E 'SURVIVED|STALE' "$LOG/mutants.log"
  tail -1 "$LOG/mutants.log"
  fails=$((fails + 1))
fi
fi

if want e2e-mutants; then
# The end-to-end scorer's mutants each remove one fail-closed guard, and the run fails unless the tests catch every one.
"$PY" -B hack/e2e-kind/mutate.py > "$LOG/e2e-mutants.log" 2>&1
rc=$?
if [ "$rc" = 0 ]; then
  echo "ok   e2e mutants: $(tail -1 "$LOG/e2e-mutants.log")"
else
  echo "FAIL e2e mutants (exit $rc)"
  grep -E 'SURVIVED|STALE|INVALID|BROKEN' "$LOG/e2e-mutants.log"
  tail -1 "$LOG/e2e-mutants.log"
  fails=$((fails + 1))
fi
fi

if want wrong-answers-mutants; then
# Each mutant takes one rule of the wrong-answers scorer away, and a survivor is a rule nothing would miss.
"$PY" -B hack/wrong-answers/mutate.py > "$LOG/wrong-mutants.log" 2>&1
rc=$?
if [ "$rc" = 0 ]; then
  echo "ok   wrong-answers mutants: $(tail -1 "$LOG/wrong-mutants.log")"
else
  echo "FAIL wrong-answers mutants (exit $rc)"
  grep -E 'SURVIVED|STALE' "$LOG/wrong-mutants.log"
  tail -1 "$LOG/wrong-mutants.log"
  fails=$((fails + 1))
fi
fi

for shard in 1 2; do
want "log-loss-mutants-$shard" || continue
# Each mutant takes one rule of the lost log line scorer away, so a loss that nobody was told of would pass.
"$PY" -B hack/log-loss/mutate.py "$shard/2" > "$LOG/loss-mutants.log" 2>&1
rc=$?
if [ "$rc" = 0 ]; then
  echo "ok   log-loss mutants $shard/2: $(tail -1 "$LOG/loss-mutants.log")"
else
  echo "FAIL log-loss mutants $shard/2 (exit $rc)"
  grep -E 'SURVIVED|STALE|BROKEN' "$LOG/loss-mutants.log"
  tail -1 "$LOG/loss-mutants.log"
  fails=$((fails + 1))
fi
done

if want triton-rollout-mutants; then
# Each mutant takes one rule of the Triton release judgement away, so evidence that is missing or wrong would pass.
"$PY" -B hack/triton-rollout/mutate.py > "$LOG/triton-mutants.log" 2>&1
rc=$?
if [ "$rc" = 0 ]; then
  echo "ok   triton-rollout mutants: $(tail -1 "$LOG/triton-mutants.log")"
else
  echo "FAIL triton-rollout mutants (exit $rc)"
  grep -E 'SURVIVED|STALE' "$LOG/triton-mutants.log"
  tail -1 "$LOG/triton-mutants.log"
  fails=$((fails + 1))
fi
fi

if want units; then
# The end-to-end run records are committed evidence, so they are scanned with the repository's gitleaks rules, after a
# self-test that shows a planted key is reported; with no docker the check fails rather than being skipped.
if bash hack/e2e-kind/scan-evidence.sh --self-test > "$LOG/e2e-evidence.log" 2>&1 \
  && bash hack/e2e-kind/scan-evidence.sh >> "$LOG/e2e-evidence.log" 2>&1; then
  echo "ok   e2e evidence: $(grep -c '^ok ' "$LOG/e2e-evidence.log") records free of key material"
else
  echo "FAIL e2e evidence gitleaks scan"
  tail -20 "$LOG/e2e-evidence.log"
  fails=$((fails + 1))
fi
fi

echo
if [ "$fails" = 0 ]; then
  echo "python checks passed ($PART)"
  exit 0
fi
echo "$fails python check(s) failed ($PART); logs in $LOG"
exit 1
