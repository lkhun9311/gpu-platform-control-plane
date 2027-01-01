#!/usr/bin/env bash
# Checks when the workflows start: once per change, and with the two checks main requires on every pull request.
#
#   bash hack/test/check-ci-triggers.sh
#   bash hack/test/check-ci-triggers.sh --root DIR    only the check, on the workflows under DIR
#
# Five workflows started on every push and on every pull request, so a branch with a pull request ran each twice per commit.
# A push now starts a workflow on dev and main only, and this holds every workflow file to that, new ones included.
# Two job names are required checks of main, and GitHub leaves a required check pending when its workflow is filtered away
# and counts a job skipped by a condition as passed: so those two jobs must run, unconditionally, on every pull request.
# The Python workflow runs hack/python-ci.sh as parts, and a part the matrix does not name would run nowhere.
# Each rule is broken once in a copy of the workflows, so a rule that stopped failing is seen here.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

# check ROOT: prints one line per problem and exits 1 when there is any.
check() {
  python3 - "$1" "$(bash hack/python-ci.sh --parts | tr '\n' ' ')" <<'PY'
import glob, os, sys
import yaml

root, parts = sys.argv[1], sys.argv[2].split()
PUSH_BRANCHES = {"dev", "main"}
# The names main's ruleset requires, and the workflow each lives in.
REQUIRED = {"gitleaks over the whole history": "secret-scan.yml", "Reachable Go vulnerabilities": "lint.yml"}
problems, seen = [], {}
files = sorted(glob.glob(os.path.join(root, ".github/workflows/*.yml")) + glob.glob(os.path.join(root, ".github/workflows/*.yaml")))
if not files:
    problems.append("no workflow file was read")
for path in files:
    name = os.path.basename(path)
    wf = yaml.safe_load(open(path, encoding="utf-8")) or {}
    # PyYAML reads the unquoted key on as the boolean true.
    on = wf.get("on", wf.get(True))
    if isinstance(on, str):
        on = {on: None}
    elif isinstance(on, list):
        on = {e: None for e in on}
    elif not isinstance(on, dict):
        problems.append(f"{name}: no trigger could be read")
        continue
    if "push" in on:
        push = on["push"] or {}
        branches = push.get("branches")
        if isinstance(branches, str):
            branches = [branches]
        if not branches or not set(branches) <= PUSH_BRANCHES:
            problems.append(f"{name}: a push starts it on {branches or 'every branch'}; only dev and main may, and a feature branch runs through its pull request")
        for key in ("tags", "branches-ignore"):
            if key in push:
                problems.append(f"{name}: the push trigger sets {key}, which this check does not read")
    for job_id, job in (wf.get("jobs") or {}).items():
        shown = job.get("name", job_id)
        if shown not in REQUIRED:
            continue
        seen.setdefault(shown, []).append(name)
        where = f"{name}: job {shown!r}"
        if name != REQUIRED[shown]:
            problems.append(f"{where} is expected in {REQUIRED[shown]}")
        if "pull_request" not in on:
            problems.append(f"{where} does not run on pull requests")
        elif on["pull_request"]:
            problems.append(f"{where}: the pull_request trigger is narrowed by {sorted(on['pull_request'])}, so some pull requests would wait for it for ever")
        for key in ("if", "needs", "strategy", "continue-on-error", "uses"):
            if key in job:
                problems.append(f"{where} sets {key}, so it could be skipped, renamed or pass without running")
for shown, expected in REQUIRED.items():
    if len(seen.get(shown, [])) != 1:
        problems.append(f"the required check {shown!r} is the name of {len(seen.get(shown, []))} jobs, not of one in {expected}")

py = os.path.join(root, ".github/workflows/python.yml")
job = ((yaml.safe_load(open(py, encoding="utf-8")) or {}).get("jobs") or {}).get("python") or {}
strategy = job.get("strategy") or {}
matrix = strategy.get("matrix") or {}
legs = matrix.get("part") or []
# The legs are compared by name, so nothing may take one away, multiply them or let one fail unseen.
if set(matrix) - {"part"}:
    problems.append(f"python.yml: the matrix sets {sorted(set(matrix) - {'part'})}, and only the list of parts is read")
for key in ("if", "continue-on-error"):
    if key in job:
        problems.append(f"python.yml: the job sets {key}, so a part could be skipped or fail without turning red")
if sorted(legs) != sorted(parts):
    problems.append(f"python.yml runs the parts {sorted(legs)}, and hack/python-ci.sh has {sorted(parts)}")
if strategy.get("fail-fast") is not False:
    problems.append("python.yml: the matrix does not set fail-fast: false, so one failing part cancels the others")
steps = [s for s in job.get("steps") or [] if 'hack/python-ci.sh "$PART"' in s.get("run", "")]
if len(steps) != 1 or (steps[0].get("env") or {}).get("PART") != "${{ matrix.part }}" or {"if", "continue-on-error"} & set(steps[0]):
    problems.append("python.yml: no step runs hack/python-ci.sh with the part of its matrix leg")
for p in problems:
    print(p)
print(f"read {len(files)} workflow files")
sys.exit(1 if problems else 0)
PY
}

# --root DIR: only the check, on another tree's workflows, which is how it was seen to fail on the tree before the change.
if [ "${1:-}" = --root ]; then
  check "${2:?--root needs a directory}"
  exit
fi

out=$(check .); rc=$?
[[ $rc == 0 ]] && ok "every push trigger is dev and main, both required checks run on every pull request, and every Python part has a leg ($(tail -1 <<<"$out"))" ||
  bad "the workflows as committed: $out"
n=$(sed -n 's/^read \([0-9]*\) workflow files$/\1/p' <<<"$out")
((${n:-0} >= 18)) || bad "only ${n:-0} workflow files were read"

# mutant NAME FILE PYTHON PATTERN WHAT: the check must fail on a copy with FILE rewritten, and say PATTERN.
mutant() {
  mkdir -p "$W/$1/.github" && cp -r .github/workflows "$W/$1/.github/"
  python3 - "$W/$1/.github/workflows/$2" "$3" <<'PY' || { bad "$1: the edit of $2 changed nothing"; return; }
import re, sys
s = open(sys.argv[1]).read() if not sys.argv[2].startswith("NEW:") else ""
t = sys.argv[2][4:].encode().decode("unicode_escape") if sys.argv[2].startswith("NEW:") else eval(sys.argv[2])
assert t != s
open(sys.argv[1], "w").write(t)
PY
  local out rc
  out=$(check "$W/$1"); rc=$?
  [[ $rc == 1 ]] && grep -qE "$4" <<<"$out" && ok "$5 fails: $(grep -E "$4" <<<"$out" | head -1 | cut -c1-160)" ||
    bad "$5 passed (exit $rc): $(head -3 <<<"$out" | tr '\n' ' ')"
}
mutant push-all test.yml 's.replace("  push:\n    branches: [dev, main]\n", "  push:\n")' '^test.yml: a push starts it on every branch' "a workflow that starts on every push"
mutant push-feature billing.yml 's.replace("    branches: [dev, main]\n", "    branches: [dev, main, \"feat/**\"]\n")' '^billing.yml: a push starts it on' "a path-filtered workflow that starts on feature branches"
mutant push-tags ci.yml 's.replace("    branches: [dev, main]\n", "    branches: [dev, main]\n    tags: [\"v*\"]\n")' '^ci.yml: the push trigger sets tags' "a push trigger with tags"
mutant new-file jvm.yml 'NEW:name: JVM\non:\n  push:\n  pull_request:\npermissions: {}\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: true\n' '^jvm.yml: a push starts it on every branch' "a new workflow file that starts on every push"
mutant renamed secret-scan.yml 's.replace("name: gitleaks over the whole history", "name: gitleaks over the new commits")' "required check 'gitleaks over the whole history' is the name of 0 jobs" "a renamed secret scan job"
mutant paths secret-scan.yml 's.replace("  pull_request:\n", "  pull_request:\n    paths-ignore: [\"**.md\"]\n")' "pull_request trigger is narrowed by \['paths-ignore'\]" "a secret scan that skips some pull requests"
mutant no-pr secret-scan.yml 's.replace("  pull_request:\n", "")' "gitleaks over the whole history' does not run on pull requests" "a secret scan without a pull_request trigger"
mutant cond secret-scan.yml 's.replace("    runs-on: ubuntu-latest\n", "    runs-on: ubuntu-latest\n    if: github.event_name != '"'"'pull_request'"'"'\n", 1)' "gitleaks over the whole history' sets if" "a secret scan behind a condition"
mutant vuln-renamed lint.yml 's.replace("name: Reachable Go vulnerabilities", "name: govulncheck")' "required check 'Reachable Go vulnerabilities' is the name of 0 jobs" "a renamed vulnerability job"
mutant vuln-needs lint.yml 's.replace("    name: Reachable Go vulnerabilities\n", "    name: Reachable Go vulnerabilities\n    needs: lint\n")' "Reachable Go vulnerabilities' sets needs" "a vulnerability job that waits for another job"
mutant vuln-matrix lint.yml 's.replace("    name: Reachable Go vulnerabilities\n", "    name: Reachable Go vulnerabilities\n    strategy:\n      matrix:\n        go: [a, b]\n")' "Reachable Go vulnerabilities' sets strategy" "a vulnerability job turned into a matrix"
mutant vuln-branches lint.yml 's.replace("  pull_request:\n", "  pull_request:\n    branches: [main]\n")' "pull_request trigger is narrowed by \['branches'\]" "a vulnerability check only for pull requests into main"
mutant part-missing python.yml 's.replace(", triton-rollout-mutants]", "]")' '^python.yml runs the parts' "a Python part with no leg"
mutant part-unknown python.yml 's.replace("part: [units,", "part: [units, extra,")' '^python.yml runs the parts' "a leg for a part the script does not have"
mutant part-excluded python.yml 's.replace("triton-rollout-mutants]\n", "triton-rollout-mutants]\n        exclude:\n          - part: units\n")' "python.yml: the matrix sets \['exclude'\]" "a Python matrix that excludes a part"
mutant part-if python.yml 's.replace("    name: Python (${{ matrix.part }})\n", "    name: Python (${{ matrix.part }})\n    if: matrix.part != '"'"'units'"'"'\n")' 'python.yml: the job sets if' "a Python job that skips a part by a condition"
mutant part-soft python.yml 's.replace("      - name: Run this part of the Python checks\n", "      - name: Run this part of the Python checks\n        continue-on-error: true\n")' 'no step runs hack/python-ci.sh with the part' "a Python step that may fail without failing its leg"
mutant part-all python.yml 's.replace("bash hack/python-ci.sh \"$PART\"", "bash hack/python-ci.sh")' 'no step runs hack/python-ci.sh with the part' "legs that each run every part"

# The script's own side: a name it does not know runs nothing and must not pass.
for p in nope "" "units a10g-mutants"; do
  bash hack/python-ci.sh "$p" >/dev/null 2>&1; rc=$?
  [[ $rc == 2 ]] || bad "hack/python-ci.sh '$p' exited $rc, not 2"
done
ok "hack/python-ci.sh refuses a part it does not have"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "check-ci-triggers: all checks passed"
