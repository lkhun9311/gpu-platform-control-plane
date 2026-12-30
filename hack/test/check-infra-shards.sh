#!/usr/bin/env bash
# Checks that the CI shards of make infra-validate are together the whole of it, and that this check can fail.
#
#   bash hack/test/check-infra-shards.sh
#
# The CI job ran one serial make infra-validate and now runs it as legs of a matrix, from hack/infra-shards.tsv.
# A check that no leg runs stays green for ever, so the comparison is made on every change, and each way it can go wrong is
# made once in a copy of the files it reads: a check taken out of a shard, a check in two shards, a harness share named twice,
# a runner that drops or repeats a script, a leg missing from the workflow, and a new check nobody gave to a shard.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
# The static shard runs this, and one case below starts make infra-shard.
# If that make were given the shard's own name, it would run the static shard, and this file, again without end.
# make hands a command-line variable down twice, in its flags and in the environment, so both are cleared, and a second
# start of this file inside the first one stops here.
[[ -z "${INFRA_SHARDS_CHECK:-}" ]] || { echo "FAIL: check-infra-shards.sh was started by itself"; exit 1; }
export INFRA_SHARDS_CHECK=1
unset MAKEFLAGS MFLAGS MAKELEVEL MAKEOVERRIDES INFRA_SHARD SHARD LIST
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
FILES=(Makefile hack/infra-shards.py hack/infra-shards.tsv hack/harness-weights.tsv .github/workflows/ci.yml)

# The tree as committed.
out=$(python3 hack/infra-shards.py check 2>&1); rc=$?
echo "$out" | sed 's/^/   /'
[[ $rc == 0 ]] && grep -q 'is run by exactly one shard' <<<"$out" && ok "the shards run every command and harness of infra-validate once" ||
  bad "the shards are not the whole of infra-validate"
# The comparison must have had something to compare: an empty list on both sides also agrees.
n=$(sed -n 's/^infra-validate: \([0-9]*\) command lines, \([0-9]*\) harness scripts$/\1 \2/p' <<<"$out")
read -r cmds scripts <<<"${n:-0 0}"
((cmds > 100 && scripts > 50)) && ok "the comparison covered $cmds command lines and $scripts harness scripts" ||
  bad "the comparison covered only ${cmds:-0} command lines and ${scripts:-0} harness scripts"

# copy NAME: a copy of what the check reads, to break one thing in.
copy() {
  mkdir -p "$W/$1/hack" "$W/$1/.github/workflows"
  for f in "${FILES[@]}"; do cp "$f" "$W/$1/$f"; done
}
# edit NAME FILE PYTHON: rewrites FILE of the copy with a Python expression over its text s, and fails when nothing changed.
edit() {
  python3 - "$W/$1/$2" "$3" <<'PY' || bad "$1: the edit of $2 changed nothing, so the case would test nothing"
import re, sys
s = open(sys.argv[1]).read()
t = eval(sys.argv[2])
assert t != s
open(sys.argv[1], "w").write(t)
PY
}
# expect NAME PATTERN WHAT: the check must exit 1 on the copy and say PATTERN.
expect() {
  local out rc
  out=$(python3 "$W/$1/hack/infra-shards.py" check "$W/$1" 2>&1); rc=$?
  if [[ $rc == 1 ]] && grep -qE "$2" <<<"$out"; then
    ok "$3 fails the check: $(grep -E "$2" <<<"$out" | head -1 | cut -c1-150)"
  else
    bad "$3 did not fail the check as expected (exit $rc): $(tail -n 3 <<<"$out" | tr '\n' ' ' | cut -c1-300)"
  fi
}

copy clean
out=$(python3 "$W/clean/hack/infra-shards.py" check "$W/clean" 2>&1) && ok "an unchanged copy passes, so a failure below is the edit's" ||
  bad "an unchanged copy fails: $(tail -n 3 <<<"$out" | tr '\n' ' ')"

copy removed
edit removed hack/infra-shards.tsv 's.replace("scorers\tsweeper-tests\n", "")'
expect removed '^FAIL: missing: no shard runs this command .*test_sweeper' "a check taken out of its shard"

copy doubled
edit doubled hack/infra-shards.tsv 's + "scorers\tdocs-check\n"'
expect doubled '^FAIL: doubled: shards .*run this command 2 times against 1' "a check given to two shards"

copy share
edit share hack/infra-shards.tsv 's.replace("SHARD=3/4", "SHARD=2/4")'
expect share '^FAIL: missing: no shard runs this harness' "a harness share that no shard runs"
expect share '^FAIL: doubled: shards harness-2, harness-3 run this harness 2 times against 1' "a harness share that two shards run"

# The harness names come from the runner itself, so a runner that loses or repeats a script is seen, not only a wrong table.
copy drops
edit drops hack/infra-shards.py 's.replace("        mine = [s for s, k in zip(scripts, share) if k == spec[0] - 1]\n", "        mine = [s for s, k in zip(scripts, share) if k == spec[0] - 1][1:]\n")'
expect drops '^FAIL: missing: no shard runs this harness' "a runner that drops one script of each share"
copy repeats
edit repeats hack/infra-shards.py 's.replace("        mine = [s for s, k in zip(scripts, share) if k == spec[0] - 1]\n", "        mine = [s for s, k in zip(scripts, share) if k == spec[0] - 1] + scripts[:1]\n")'
expect repeats '^FAIL: doubled: shards .*run this harness' "a runner that adds one script to every share"

copy leg
edit leg .github/workflows/ci.yml 's.replace(", harness-4]", "]")'
expect leg 'the matrix does not run shard harness-4' "a workflow that does not run one of the shards"
copy failfast
edit failfast .github/workflows/ci.yml 're.sub(r"\n      fail-fast: false\n", "\n", s, count=1)'
expect failfast 'does not set fail-fast: false' "a matrix that cancels its other legs on a failure"
copy entry
edit entry .github/workflows/ci.yml 's.replace("make infra-shard INFRA_SHARD=", "make infra-validate #")'
expect entry 'no step of job infra-validate runs make infra-shard' "a job that does not run its shard"
copy exclude
edit exclude .github/workflows/ci.yml 's.replace("harness-3, harness-4]\n", "harness-3, harness-4]\n        exclude:\n          - shard: harness-4\n")'
expect exclude "the matrix of job infra-validate sets \['exclude'\]" "a matrix that excludes one of its legs"
copy second
edit second .github/workflows/ci.yml 's.replace("harness-3, harness-4]\n", "harness-3, harness-4]\n        os: [a, b]\n")'
expect second "the matrix of job infra-validate sets \['os'\]" "a matrix with a second dimension"
copy jobif
edit jobif .github/workflows/ci.yml 's.replace("    name: Infra validate (${{ matrix.shard }})\n", "    name: Infra validate (${{ matrix.shard }})\n    if: matrix.shard != '"'"'harness-4'"'"'\n")'
expect jobif 'job infra-validate sets if' "a job that skips a leg by a condition"
copy stepif
edit stepif .github/workflows/ci.yml 's.replace("      - name: Run this shard of make infra-validate\n", "      - name: Run this shard of make infra-validate\n        continue-on-error: true\n")'
expect stepif 'runs make infra-shard with the shard of its own matrix leg' "a shard step that may fail without failing the leg"
copy onename
edit onename .github/workflows/ci.yml 's.replace("LEG: ${{ matrix.shard }}", "LEG: static")'
expect onename 'runs make infra-shard with the shard of its own matrix leg' "a job whose every leg runs the same shard"
copy literal
edit literal .github/workflows/ci.yml 's.replace("make infra-shard INFRA_SHARD=\"$LEG\"", "make infra-shard INFRA_SHARD=static")'
expect literal 'runs make infra-shard with the shard of its own matrix leg' "a job that names one shard in its command"

copy newcheck
printf '\ninfra-validate: a-new-check\n.PHONY: a-new-check\na-new-check:\n\tbash hack/test/a-new-check.sh\n' >>"$W/newcheck/Makefile"
expect newcheck '^FAIL: missing: no shard runs this command .*a-new-check\.sh' "a new prerequisite of infra-validate that no shard was given"

copy weights
edit weights hack/harness-weights.tsv 's + s.splitlines()[-1] + "\n"'
expect weights 'names .* more than once' "a script with two weights"
# A script without a weight is placed, not dropped: the split is by the list, and the weights only balance it.
copy noweight
edit noweight hack/harness-weights.tsv '"\n".join(l for l in s.splitlines() if "check-slurm-ec2-session" not in l) + "\n"'
out=$(python3 "$W/noweight/hack/infra-shards.py" check "$W/noweight" 2>&1); rc=$?
[[ $rc == 0 ]] && grep -q '^note: hack/test/check-slurm-ec2-session.sh has no line' <<<"$out" &&
  ok "a harness without a weight still runs in exactly one shard, and is named" || bad "a harness without a weight: exit $rc: $(tail -n 2 <<<"$out" | tr '\n' ' ')"

# A shard name the table does not have must stop, and must not reach make without a target.
out=$(make --no-print-directory infra-shard INFRA_SHARD=no-such-shard 2>&1); rc=$?
[[ $rc != 0 ]] && grep -q "no shard named 'no-such-shard'" <<<"$out" && ok "an unknown shard is refused" || bad "an unknown shard: exit $rc: $out"
out=$(make --no-print-directory infra-shard 2>&1); rc=$?
[[ $rc != 0 ]] && grep -q "no shard named ''" <<<"$out" && ok "a shard run without a name is refused" || bad "no shard name: exit $rc: $out"
# The name is read from the command line only, so a name left in the environment starts nothing.
out=$(INFRA_SHARD=no-such-shard make --no-print-directory infra-shard 2>&1); rc=$?
[[ $rc != 0 ]] && grep -q "no shard named ''" <<<"$out" && ok "a shard name in the environment is not used" || bad "a shard name in the environment: exit $rc: $out"

# The runner itself, on stand-in scripts: it must run every script of its share, time each, and fail when any failed.
mkdir -p "$W/run"
for s in a b c d; do printf '#!/usr/bin/env bash\necho "ran %s"\n' "$s" >"$W/run/$s.sh"; done
printf '#!/usr/bin/env bash\necho "ran bad"\nexit 3\n' >"$W/run/bad.sh"
LIST=("$W/run/a.sh" "$W/run/bad.sh" "$W/run/b.sh" "$W/run/c.sh" "$W/run/d.sh")
out=$(HARNESS_SHARD='' HARNESS_LIST='' python3 hack/infra-shards.py harness "${LIST[@]}" 2>&1); rc=$?
[[ $rc == 1 ]] && [[ $(grep -c '^ran ' <<<"$out") == 5 ]] && grep -q "bad.sh failed" <<<"$out" &&
  ok "a failing script fails the run, and the scripts after it still run" || bad "a failing script: exit $rc: $out"
[[ $(grep -cE '^harness-check: +[0-9.]+ s  (ok    |FAILED)  ' <<<"$out") == 5 ]] && ok "every script's wall time is printed" ||
  bad "the wall times are not printed for all five: $out"
red=0; ran=0
for i in 1 2; do
  out=$(HARNESS_SHARD="$i/2" HARNESS_LIST='' python3 hack/infra-shards.py harness "${LIST[@]}" 2>&1); rc=$?
  ran=$((ran + $(grep -c '^ran ' <<<"$out")))
  [[ $rc == 0 ]] || red=$((red + 1))
done
[[ $red == 1 && $ran == 5 ]] && ok "of two shards only the one holding the failing script is red, and the five scripts ran once in all" ||
  bad "two shards: $red red, $ran scripts ran"
for spec in 0/2 3/2 2 a/b 1/0; do
  out=$(HARNESS_SHARD="$spec" HARNESS_LIST='' python3 hack/infra-shards.py harness "${LIST[@]}" 2>&1); rc=$?
  [[ $rc == 2 ]] && ! grep -q '^ran ' <<<"$out" || bad "SHARD=$spec was not refused: exit $rc: $out"
done
ok "a share that cannot be read is refused and runs nothing"
out=$(HARNESS_SHARD='' HARNESS_LIST='' python3 hack/infra-shards.py harness 2>&1); rc=$?
[[ $rc == 1 ]] && ok "an empty list fails, because it checks nothing" || bad "an empty list: exit $rc: $out"
# A SHARD in the environment is not a SHARD on the command line: make must still name the whole list.
all=$(SHARD=1/4 make -s --no-print-directory -o terraform -o kustomize harness-check LIST=1 | wc -l)
[[ $all == "$scripts" ]] && ok "a SHARD left in the environment does not shrink the run ($all scripts)" ||
  bad "with SHARD in the environment make lists $all scripts, not $scripts"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "check-infra-shards: all checks passed"
