#!/usr/bin/env bash
# Checks that every workflow keeps the limits hack/check-workflow-limits.py names, and that each of those rules can fail.
#
#   bash hack/test/check-workflow-limits.sh
#
# Twelve of 28 jobs had no timeout and one sat 44 minutes in a step that hung, while token scope, checkout credentials and
# action pinning were kept by each file remembering them.
# The checker reads every file under .github/workflows without naming one, so a workflow added later is held to the same rules.
# Each fixture under hack/test/workflow-limits/ breaks one rule and is named for it, rule--case.yml, and must fail for that
# rule and for no other; good--*.yml keeps every rule, in the forms the rules must accept, and must pass.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
CHECK=hack/check-workflow-limits.py
FIXTURES=hack/test/workflow-limits
RULES="timeout permissions checkout pin trigger cancel"
: >"$W/none.allow"

# The workflows as committed.
out=$(python3 "$CHECK" . 2>&1); rc=$?
[[ $rc == 0 ]] && ok "the committed workflows keep every limit ($(grep '^read ' <<<"$out"))" ||
  bad "the committed workflows: $(grep '^FAIL' <<<"$out" | head -5 | tr '\n' ' ')"
grep -q '^allowed: ' <<<"$out" && echo "$out" | grep '^allowed: ' | cut -c1-200

# one FIXTURE: a tree whose only workflow is the fixture; leaves $out and $rc.
one() {
  local root
  root="$W/$(basename "$1" .yml)"
  mkdir -p "$root/.github/workflows" && cp "$1" "$root/.github/workflows/"
  out=$(python3 "$CHECK" "$root" --allow "${2:-$W/none.allow}" 2>&1); rc=$?
}
seen=""
n=0
for f in "$FIXTURES"/*.yml; do
  name=$(basename "$f" .yml)
  rule=${name%%--*}
  n=$((n + 1))
  one "$f"
  if [[ $rule == good ]]; then
    [[ $rc == 0 ]] && ok "$name passes" || bad "$name fails: $(grep '^FAIL' <<<"$out" | tr '\n' ' ')"
    continue
  fi
  seen="$seen $rule"
  others=$(grep '^FAIL: ' <<<"$out" | grep -vc "^FAIL: $rule: ")
  mine=$(grep -c "^FAIL: $rule: " <<<"$out")
  [[ $rc == 1 && $mine -ge 1 && $others == 0 ]] && ok "$name fails for $rule alone: $(grep "^FAIL: $rule: " <<<"$out" | head -1 | cut -c1-150)" ||
    bad "$name: exit $rc, $mine finding(s) of $rule and $others of other rules: $(grep '^FAIL' <<<"$out" | tr '\n' ' ')"
done
((n >= 7)) || bad "only $n fixtures were read"
# Every rule has a fixture, and no fixture is named for a rule the checker does not have.
for rule in $RULES; do
  [[ " $seen " == *" $rule "* ]] || bad "no fixture fails the rule $rule"
done
for rule in $seen; do
  [[ " $RULES " == *" $rule "* ]] || bad "a fixture is named for $rule, which is not a rule"
done
ok "each of the rules $RULES has a fixture that fails it"

# An exception lets exactly the finding it names through, and says so.
f=$FIXTURES/trigger--pull-request-target.yml
printf 'trigger\ttrigger--pull-request-target.yml\t-\tthe fixture of this test\n' >"$W/one.allow"
one "$f" "$W/one.allow"
[[ $rc == 0 ]] && grep -q '^allowed: trigger: .*the fixture of this test' <<<"$out" && ok "a named exception passes and is printed with its reason" ||
  bad "a named exception: exit $rc: $out"
# For another rule, another file or another job it lets nothing through, and an exception that matches nothing fails by itself.
printf 'pin\ttrigger--pull-request-target.yml\t-\twrong rule\n' >"$W/wrong.allow"
one "$f" "$W/wrong.allow"
[[ $rc == 1 ]] && grep -q '^FAIL: trigger: ' <<<"$out" && grep -q 'matches nothing any more' <<<"$out" &&
  ok "an exception for another rule lets nothing through and fails as stale" || bad "a wrong exception: exit $rc: $out"
one "$FIXTURES/good--every-limit-kept.yml" "$W/one.allow"
[[ $rc == 1 ]] && grep -q 'matches nothing any more' <<<"$out" && ok "an exception whose cause is gone fails" || bad "a stale exception: exit $rc: $out"
printf 'trigger\ttrigger--pull-request-target.yml\t-\n' >"$W/short.allow"
one "$f" "$W/short.allow"
[[ $rc == 1 ]] && grep -q 'and a reason' <<<"$out" && ok "an exception without a reason is refused" || bad "an exception without a reason: exit $rc: $out"

# A tree without workflows, and a file that does not parse, are failures and not an empty pass.
mkdir -p "$W/empty/.github/workflows"
out=$(python3 "$CHECK" "$W/empty" 2>&1); rc=$?
[[ $rc == 1 ]] && grep -q 'nothing was checked' <<<"$out" && ok "a tree without workflows fails" || bad "an empty tree: exit $rc: $out"
mkdir -p "$W/broken/.github/workflows" && printf 'on: [push\njobs: {\n' >"$W/broken/.github/workflows/broken.yaml"
out=$(python3 "$CHECK" "$W/broken" 2>&1); rc=$?
[[ $rc == 1 ]] && grep -q 'broken.yaml: does not parse' <<<"$out" && ok "a .yaml file is read too, and one that does not parse fails" ||
  bad "a broken .yaml: exit $rc: $out"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "check-workflow-limits: all checks passed"
