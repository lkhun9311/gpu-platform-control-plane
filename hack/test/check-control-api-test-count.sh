#!/usr/bin/env bash
# Checks the README test-count gate against made-up reports, since CI only ever shows it the real suite.
#
#   bash hack/test/check-control-api-test-count.sh
#
# The gate read the report's tests attribute, which counts a skipped test.
# A suite that skipped every test therefore matched the README.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
n=0
# gate README-LINE SUITE...: writes the README and one report per "name tests skipped", runs the gate, sets rc and out.
gate() {
  n=$((n + 1)); local d="$W/$n" readme="$1" s; shift
  mkdir -p "$d/r"
  printf '# x\n\n%s\n' "$readme" >"$d/README.md"
  for s in "$@"; do
    # shellcheck disable=SC2086
    set -- $s
    printf '<testsuite name="%s" tests="%s" skipped="%s" failures="0" errors="0"></testsuite>\n' "$1" "$2" "$3" >"$d/r/TEST-$1.xml"
  done
  out=$(python3 -I hack/check-control-api-test-count.py "$d/README.md" "$d/r" 2>&1); rc=$?
}
gate '5 tests: `AlphaTest` (5).' "pkg.AlphaTest 5 0"
[[ $rc == 0 && "$out" == *"matches the executed suite: 5"* ]] && ok "a suite that ran what the README states passes" || bad "a matching suite: exit $rc: $out"
gate '5 tests: `AlphaTest` (5).' "pkg.AlphaTest 5 5"
[[ $rc == 1 && "$out" == *"pkg.AlphaTest: 5 test(s) were skipped"* ]] && ok "a suite that skipped every test is refused" || bad "all tests skipped: exit $rc: $out"
gate '5 tests: `AlphaTest` (5).' "pkg.AlphaTest 6 1"
[[ $rc == 1 && "$out" == *"1 test(s) were skipped"* ]] && ok "one skipped test is refused even when the rest make up the stated count" || bad "one skipped beside five run: exit $rc: $out"
gate '8 tests: `AlphaTest` (8).' "a.AlphaTest 3 0" "b.AlphaTest 5 0"
[[ $rc == 1 && "$out" == *"2 classes share this name (a.AlphaTest, b.AlphaTest)"* ]] && ok "two classes with one simple name are named, not folded into one" || bad "two classes of one name: exit $rc: $out"
gate '5 tests: `AlphaTest` (5).' "a.AlphaTest 3 0" "b.AlphaTest 5 0"
[[ $rc == 1 && "$out" == *"the suite executed 8"* ]] && ok "the second class of a name still counts towards the total" || bad "the total with two classes of one name: exit $rc: $out"
gate '6 tests: `AlphaTest` (5).' "pkg.AlphaTest 5 0"
[[ $rc == 1 ]] && ok "a README whose breakdown does not sum to its total is refused" || bad "a wrong sum: exit $rc: $out"
# A report with no skipped attribute is what an older runner writes, and it must not crash the gate.
mkdir -p "$W/old/r"; printf '# x\n\n2 tests: `AlphaTest` (2).\n' >"$W/old/README.md"
printf '<testsuite name="pkg.AlphaTest" tests="2"></testsuite>\n' >"$W/old/r/TEST-pkg.AlphaTest.xml"
out=$(python3 -I hack/check-control-api-test-count.py "$W/old/README.md" "$W/old/r" 2>&1); rc=$?
[[ $rc == 0 ]] && ok "a report without the skipped attribute is read as none skipped" || bad "no skipped attribute: exit $rc: $out"
[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
