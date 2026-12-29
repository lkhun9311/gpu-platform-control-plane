#!/usr/bin/env bash
# Checks which commits the secret scan reads on a pull request, on scratch repositories with a planted key.
#
#   bash hack/test/check-secret-scan-range.sh
#
# hack/secret-scan-range.sh narrows the scan from the whole history to the commits a pull request adds.
# A narrower scan that misses a commit is worse than a slow one, so each claim of that script is run here:
# the range holds every commit dev and main lack, merge commits included, also when the base is another feature branch;
# a pull request into main does not rely on dev having been read; and every doubt reads the whole history.
# The scans run gitleaks in the image the workflow pins, with this repository's rules, and docker is needed for it:
# without docker the check fails, because a range nobody scanned proves nothing.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO=$PWD
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
WF=.github/workflows/secret-scan.yml
IMAGE=$(grep -oE 'ghcr\.io/gitleaks/gitleaks:v[0-9.]+@sha256:[0-9a-f]{64}' "$WF" | head -1)
[[ -n "$IMAGE" ]] || { echo "FAIL: $WF pins no gitleaks image by digest"; exit 1; }
command -v docker >/dev/null || { echo "FAIL: docker is needed to run gitleaks"; exit 1; }
# The shared workstation keeps scans on CPUs 16-31, as hack/e2e-kind/scan-evidence.sh does; a CI runner has fewer and runs unconfined.
if [ -z "${CPUSET+x}" ]; then
  if [ "$(nproc)" -ge 32 ]; then CPUSET=16-31; else CPUSET=""; fi
fi
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
FULL="--all --full-history -m"
# A token in the shape gitleaks' generic rule looks for, joined here so that no key-shaped literal is committed; it opens nothing.
TOK=$(printf %s Zq7Xk2Vj 9Wb4Hr6T d3Ng8Pf5 Lc0Ym1Rw)

g() { git -C "$W/r" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false "$@"; }
# commit FILE TEXT MESSAGE: one commit that writes FILE.
commit() {
  mkdir -p "$W/r/$(dirname "$1")"
  printf '%s\n' "$2" >"$W/r/$1"
  g add -- "$1" && g commit -q -m "$3"
}
plant() { commit "$1" "{ \"api_key\": \"$TOK\" }" "$2"; }
# publish: what a runner's clone holds after its fetch: every branch of the remote, at its tip.
publish() { g push -q origin --all && g fetch -q origin; }
# merged BASE HEAD: the merge commit GitHub makes of a pull request, or nothing when one side does not resolve.
merged() {
  local tree
  tree=$(g merge-tree --write-tree "origin/$1" "$2" 2>/dev/null) && g commit-tree "$tree" -p "origin/$1" -p "$2" -m "merge $2 into $1"
}
# choose EVENT BASE HEAD [MERGE]: runs the range script of the scratch repository; leaves $mode, $opts, $merge and $why.
choose() {
  local out
  merge=${4-$(merged "$2" "$3")}
  out=$(cd "$W/r" && EVENT_NAME="$1" BASE_REF="$2" HEAD_SHA="$3" MERGE_SHA="$merge" GITHUB_OUTPUT="$W/github-output" bash hack/secret-scan-range.sh 2>&1)
  rc=$?
  mode=$(sed -n 's/^mode=//p' <<<"$out")
  opts=$(sed -n 's/^log_opts=//p' <<<"$out")
  why=$(sed -n 's/^reason: //p' <<<"$out")
}
# scan LOG_OPTS: gitleaks as the workflow runs it; leaves $leaks (the number found, or empty) and $scanned (commits read).
scan() {
  local out
  # shellcheck disable=SC2086 # CPUSET is one option and its value, or nothing.
  out=$(docker run --rm ${CPUSET:+--cpuset-cpus "$CPUSET"} -v "$W/r:/repo" "$IMAGE" \
    git /repo --config /repo/.gitleaks.toml --redact --no-banner --verbose --log-opts="$1" 2>&1)
  scan_rc=$?
  out=$(sed 's/\x1b\[[0-9;]*m//g' <<<"$out")
  leaks=$(sed -n 's/.*leaks found: \([0-9]*\).*/\1/p' <<<"$out" | tail -1)
  scanned=$(sed -n 's/.* \([0-9]*\) commits scanned.*/\1/p' <<<"$out" | tail -1)
  [[ $scan_rc == 0 || $scan_rc == 1 ]] || bad "gitleaks did not run (exit $scan_rc): $(tail -n 2 <<<"$out" | tr '\n' ' ')"
}
# in_range SHA: whether the chosen options name the commit.
in_range() {
  # shellcheck disable=SC2086 # The options are words, as gitleaks passes them to git log.
  g rev-list $opts | grep -qx "$1"
}

# The scratch repository: main, and dev one commit ahead, both holding the scan's own files as this tree has them.
git init -q -b main "$W/r" && git init -q --bare "$W/origin.git" && g remote add origin "$W/origin.git" ||
  { echo "FAIL: could not make the scratch repository"; exit 1; }
for f in .gitleaks.toml .gitleaksignore "$WF" hack/secret-scan-range.sh; do
  mkdir -p "$W/r/$(dirname "$f")" && cp "$REPO/$f" "$W/r/$f"
done
g add -A && g commit -q -m "the scan's files" || { echo "FAIL: could not commit the scan's files"; exit 1; }
commit base.txt base "base"
g checkout -q -b dev && commit dev1.txt one "dev 1"
publish
MAIN=$(g rev-parse main)

# 1. A clean feature branch: the range is its own commits, and the scan reads exactly those.
g checkout -q -b clean dev && commit c1.txt one "clean 1" && commit c2.txt two "clean 2"
publish
choose pull_request dev "$(g rev-parse clean)"
[[ $mode == range && $opts == "-m $merge --not $MAIN $(g rev-parse origin/dev)" ]] &&
  ok "a pull request into dev reads the head's commits that main and dev lack: $why" || bad "clean branch: mode=$mode opts=$opts ($why)"
grep -qx "mode=range" "$W/github-output" && grep -qx "log_opts=$opts" "$W/github-output" &&
  ok "the choice reaches the workflow's next step through GITHUB_OUTPUT" || bad "GITHUB_OUTPUT holds: $(tr '\n' ' ' <"$W/github-output")"
scan "$opts"
[[ $scan_rc == 0 && $scanned == 3 ]] && ok "the ranged scan of a clean branch passes and read its 2 commits and the merge" ||
  bad "clean branch: gitleaks exit $scan_rc, $scanned commits scanned, $leaks leaks"

# 2. A key that exists only in a merge commit: written while merging dev into the branch, in no parent.
g checkout -q dev && commit dev2.txt two "dev 2"
g checkout -q -b merged clean && g merge -q --no-ff --no-commit dev >/dev/null 2>&1
printf '{ "api_key": "%s" }\n' "$TOK" >"$W/r/resolved.json"
g add resolved.json && g commit -q -m "merge dev" || bad "could not make the merge commit"
MERGE=$(g rev-parse merged)
[[ $(g rev-list --parents -n 1 "$MERGE" | wc -w) == 3 ]] || bad "the planted commit is not a merge"
publish
choose pull_request dev "$MERGE"
[[ $mode == range ]] && in_range "$MERGE" && ok "the merge commit is in the range" || bad "merge: mode=$mode opts=$opts ($why)"
scan "$opts"
# Three findings for one key: -m shows the branch's merge against each parent, and GitHub's merge against the base.
[[ $scan_rc == 1 && $leaks == 3 ]] && ok "a key added in a merge commit fails the ranged scan" ||
  bad "the key in the merge commit was not reported: exit $scan_rc, leaks=$leaks"
# What -m is for: the same range without it reads no diff of the merge, and passes.
scan "${opts#-m }"
[[ $scan_rc == 0 ]] && ok "the same range without -m passes, so -m is what reads the merge" ||
  bad "the range without -m still reported the key, so this case does not show what -m adds (exit $scan_rc)"

# A key that only GitHub's merge holds: both sides are clean, and the scan reads the merge itself.
g checkout -q -b evil dev && commit evil.txt x "clean side" && EVIL=$(g rev-parse evil)
publish
blob=$(printf '{ "api_key": "%s" }\n' "$TOK" | g hash-object -w --stdin)
tree=$({ g ls-tree evil; printf '100644 blob %s\tformed.json\n' "$blob"; } | g mktree)
choose pull_request dev "$EVIL" "$(g commit-tree "$tree" -p origin/dev -p "$EVIL" -m "merge")"
scan "$opts"
[[ $mode == range && $scan_rc == 1 && $leaks == 2 ]] && ok "a key only the merge commit holds fails the ranged scan" ||
  bad "a key formed by the merge: mode=$mode exit $scan_rc leaks=$leaks ($why)"

# 3. A key added and then removed inside the branch is still in its history.
g checkout -q -b removed dev && plant gone.json "add a key" && g rm -q gone.json && g commit -q -m "remove it" && commit after.txt x "after"
publish
choose pull_request dev "$(g rev-parse removed)"
scan "$opts"
[[ $mode == range && $scan_rc == 1 && $leaks == 1 ]] && ok "a key removed by a later commit of the branch fails the ranged scan" ||
  bad "removed key: mode=$mode exit $scan_rc leaks=$leaks"

# 4. A pull request between two feature branches: the base holds the key, and neither dev nor main does.
g checkout -q -b lower dev && plant lower.json "lower adds a key"
g checkout -q -b upper lower && commit upper.txt x "upper"
publish
choose pull_request lower "$(g rev-parse upper)"
[[ $mode == range ]] && in_range "$(g rev-parse lower)" && ok "a pull request into a feature branch still reads that branch's commits" ||
  bad "stacked: mode=$mode opts=$opts ($why)"
scan "$opts"
[[ $scan_rc == 1 && $leaks == 1 ]] && ok "a key on the base feature branch fails the scan of the branch stacked on it" ||
  bad "stacked: exit $scan_rc leaks=$leaks"

# 5. dev is not trusted on the way into main: a key that reached dev with no pull request is read by dev's pull request into main.
g checkout -q dev && plant direct.json "pushed to dev directly"
publish
DEV=$(g rev-parse dev)
choose pull_request main "$DEV"
[[ $mode == range && $opts == "-m $merge --not $MAIN" ]] && ok "a pull request into main leaves out only what main holds: $why" ||
  bad "dev into main: mode=$mode opts=$opts ($why)"
scan "$opts"
# Once in the commit that added it and once in the merge.
[[ $scan_rc == 1 && $leaks == 2 ]] && ok "a key that is already on dev fails the scan of the pull request into main" ||
  bad "dev into main: exit $scan_rc leaks=$leaks"
# The whole history, as a push to dev scans it, reports every planted key of every branch.
scan "$FULL"
[[ $scan_rc == 1 && $leaks == 5 ]] && ok "the whole-history options report all 4 planted keys, the merge's against both parents" ||
  bad "whole history: exit $scan_rc leaks=$leaks"
g checkout -q dev && g reset -q --hard HEAD~1 && g push -q -f origin dev && g fetch -q origin
DEV=$(g rev-parse dev)

# 6. Every doubt reads the whole history.
expect_full() { # WHAT PATTERN
  [[ $rc == 0 && $mode == full && $opts == "$FULL" ]] && grep -qE "$2" <<<"$why" && ok "$1 reads the whole history: $why" ||
    bad "$1: rc=$rc mode=$mode opts=$opts ($why)"
}
CLEAN=$(g rev-parse clean)
for ev in push schedule workflow_dispatch ""; do
  choose "$ev" dev "$CLEAN"; expect_full "the event '${ev}'" 'not a pull request'
done
choose pull_request dev ""; expect_full "a pull request with no head" 'not a full commit id'
choose pull_request dev "${CLEAN:0:12}"; expect_full "a short head" 'not a full commit id'
choose pull_request dev "clean"; expect_full "a branch name in place of the head" 'not a full commit id'
choose pull_request dev "$(printf '%040d' 0)"; expect_full "a head that is not in the clone" 'is not in the clone'
choose pull_request dev "$DEV" "$(g commit-tree dev^{tree} -p origin/main -p "$DEV" -m "merge")"; expect_full "a head with nothing new" 'holds no commit'
choose pull_request dev "$CLEAN" ""; expect_full "a pull request with no merge commit" 'merge commit of the pull request is not a full commit id'
choose pull_request dev "$CLEAN" "$(merged dev "$EVIL")"; expect_full "a merge commit of another head" 'does not merge the head'
# The rules: each file that decides a finding, changed on the branch.
for f in .gitleaks.toml .gitleaksignore "$WF" hack/secret-scan-range.sh; do
  g checkout -q -b "policy-$(basename "$f")" dev && printf '# changed\n' >>"$W/r/$f" && g add -- "$f" && g commit -q -m "change $f"
  choose pull_request dev "$(g rev-parse HEAD)"; expect_full "a branch that changes $f" 'rules at the merge differ'
done
# A branch stacked on one that changed the rules: its head holds dev's rules, and the merge that is scanned does not.
g checkout -q -b stacked-base dev && printf '# changed below\n' >>"$W/r/.gitleaks.toml" && g add .gitleaks.toml && g commit -q -m "the base changes the rules" && g push -q origin stacked-base
choose pull_request stacked-base "$CLEAN" "$(merged stacked-base "$CLEAN")"; expect_full "a branch whose base changes the rules" 'rules at the merge differ'
# The rules changed on dev after the branch was cut: the branch does not hold what dev's commits were read with.
g checkout -q dev && printf '# newer\n' >>"$W/r/.gitleaks.toml" && g add .gitleaks.toml && g commit -q -m "dev changes the rules"
publish
choose pull_request dev "$CLEAN"; expect_full "a branch behind a rule change on dev" 'differ from those of main'
g checkout -q dev && g reset -q --hard "$DEV" && g push -q -f origin dev && g fetch -q origin
# A branch the clone does not hold.
MERGED=$(merged dev "$CLEAN")
g update-ref -d refs/remotes/origin/dev
choose pull_request dev "$CLEAN" "$MERGED"; expect_full "a clone without dev" 'dev of origin does not resolve'
g fetch -q origin
g update-ref -d refs/remotes/origin/main
choose pull_request main "$CLEAN" "$MERGED"; expect_full "a clone without main" 'main of origin does not resolve'
g fetch -q origin
# A shallow clone, which is what the checkout makes without fetch-depth: 0.
git clone -q --depth 1 --branch clean "file://$W/origin.git" "$W/shallow" 2>/dev/null && git -C "$W/shallow" fetch -q --depth 1 origin main dev 2>/dev/null
mv "$W/r" "$W/r.full" && mv "$W/shallow" "$W/r"
choose pull_request dev "$CLEAN"; expect_full "a shallow clone" 'shallow'
mv "$W/r" "$W/shallow" && mv "$W/r.full" "$W/r"
# And after all of that the first case still chooses a range, so the fallbacks above were not a broken scratch repository.
choose pull_request dev "$CLEAN"
[[ $mode == range ]] && ok "the clean branch is still ranged after the fallback cases" || bad "the scratch repository broke: mode=$mode ($why)"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "check-secret-scan-range: all checks passed"
