#!/usr/bin/env bash
#
# Lint and unit tests for the Python that scores the experiments offline; .github/workflows/python.yml runs exactly this.
#
#   bash hack/python-ci.sh                  ruff, every suite below, and the A10G scorer's mutants
#   RUFF="uvx --from ruff==0.14.6 ruff" bash hack/python-ci.sh
#
# Each suite runs under python -I -B: no PYTHON* variables, no user site, no current directory on sys.path and no bytecode,
# so a test cannot pass on something only one machine has.
# A suite that runs no test, or skips one, fails, because neither checks anything.
# The workflow's path filter lists each suite and every directory its tests read; a suite added here needs its paths there.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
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
  hack/gie-epp
  hack/e2e-kind
  hack/eks-serve/gpu-case
  hack/prospective-pilot
)
LOG=$(mktemp -d)
fails=0

# Every committed test file must run somewhere: in a suite above, or in a Makefile target that names its file or directory.
# Two suites sat outside both until 2026-12-06, so their 138 tests ran nowhere and nothing said so.
# Upstream contribution kits under docs/oss/ and oss/ are run by their own kit scripts, not here.
unrun=()
# An empty listing would pass this check without reading a file, so a failed or empty git ls-files fails it.
if ! tests=$(git ls-files ':(glob)**/test_*.py') || [ -z "$tests" ]; then
  unrun+=("(git ls-files listed no test file)")
fi
# Only Makefile recipe lines that run unittest count, never a comment that happens to name a path.
recipes=$(grep -P '^\t(?!@?#).*unittest' Makefile)
# discovered reports whether unittest discover started in suite $1 reaches file $2: every directory between them
# must be a package, because discover does not descend into a directory without __init__.py.
discovered() {
  local d
  d=$(dirname "$2")
  while [ "$d" != "$1" ]; do
    [ -f "$d/__init__.py" ] || return 1
    d=$(dirname "$d")
  done
}
while IFS= read -r f; do
  [ -n "$f" ] || continue
  covered=0
  for s in "${SUITES[@]}"; do
    case $f in "$s"/*) discovered "$s" "$f" && covered=1 ;; esac
  done
  mod=$(basename "$f" .py)
  if [ "$covered" = 0 ] && ! grep -qF -- "$f" <<<"$recipes" \
    && ! grep -qE -- "cd $(dirname "$f") && .*unittest( .*)? $mod( |$)" <<<"$recipes"; then
    unrun+=("$f")
  fi
done < <(grep -vE '^(docs/oss|oss)/' <<<"$tests")
if [ "${#unrun[@]}" = 0 ]; then
  echo "ok   every committed test file is in a suite or a make target"
else
  echo "FAIL test files that nothing runs: ${unrun[*]}"
  fails=$((fails + 1))
fi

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

echo
if [ "$fails" = 0 ]; then
  echo "python checks passed"
  exit 0
fi
echo "$fails python check(s) failed; logs in $LOG"
exit 1
