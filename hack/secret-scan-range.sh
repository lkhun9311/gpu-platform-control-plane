#!/usr/bin/env bash
#
# Chooses the git log options the secret scan reads: a pull request's own commits, or the whole history.
#
#   EVENT_NAME=pull_request BASE_REF=dev HEAD_SHA=<40 hex> MERGE_SHA=<40 hex> hack/secret-scan-range.sh
#
# Prints mode=range or mode=full, the reason, and log_opts=..., and appends mode and log_opts to $GITHUB_OUTPUT when it is set.
# .github/workflows/secret-scan.yml passes log_opts to gitleaks, and hack/test/check-secret-scan-range.sh runs every case below.
#
# The whole history took a median of 23 minutes on every pull request, almost all of it commits that main already holds.
# On a pull request the scan therefore reads the commits of the head that the branches below do not hold:
#   - main, always. main only takes pull requests and requires this scan on each, so what main holds was read on its way in.
#   - dev too, unless the pull request is into main. dev requires no check, so a pull request into main does not rely on it:
#     it reads everything dev brings, including commits that reached dev unread.
# The base of the pull request is not what is left out, so a branch stacked on another branch is read down to dev and main.
# GitHub's own merge of the head into the base is read too: two edits that merge cleanly can form a key that neither side holds.
# -m is kept from the whole-history scan: a key written while resolving a merge exists only in the merge commit's diffs.
#
# Every doubt reads the whole history instead: another event, a shallow clone, a head or a branch that does not resolve,
# a merge commit that is not of this head, an empty range, a git error, and a merge whose scan rules differ from those of a branch it leaves out.
# The rules are the merge's and not the head's, because the scan runs in the checked-out merge: a base can change them where the head did not.
# The last is because a ranged scan cannot see a finding that a changed rule or a removed exception newly reports in old commits.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
REMOTE=${REMOTE:-origin}
# What decides a finding: the rules, the accepted fingerprints, the workflow that runs the scan, and this script.
POLICY=(.gitleaks.toml .gitleaksignore .github/workflows/secret-scan.yml hack/secret-scan-range.sh)
FULL="--all --full-history -m"

emit() { # MODE LOG_OPTS REASON
  echo "mode=$1"
  echo "reason: $3"
  echo "log_opts=$2"
  if [ -n "${GITHUB_OUTPUT:-}" ]; then
    printf 'mode=%s\nlog_opts=%s\n' "$1" "$2" >>"$GITHUB_OUTPUT"
  fi
  exit 0
}
full() { emit full "$FULL" "$1"; }

[ "${EVENT_NAME:-}" = pull_request ] || full "the event is ${EVENT_NAME:-not given}, not a pull request"
head=${HEAD_SHA:-}
[[ $head =~ ^[0-9a-f]{40}$ ]] || full "the head of the pull request is not a full commit id"
shallow=$(git rev-parse --is-shallow-repository 2>&1) || full "git could not say whether the clone is shallow: $shallow"
[ "$shallow" = false ] || full "the clone is shallow, so the range cannot be trusted"
git cat-file -e "$head^{commit}" 2>/dev/null || full "the head commit $head is not in the clone"
merge=${MERGE_SHA:-}
[[ $merge =~ ^[0-9a-f]{40}$ ]] || full "the merge commit of the pull request is not a full commit id"
# The head is the merge's second parent, or this merge belongs to another push of the branch.
[ "$(git rev-parse --verify --quiet "$merge^2")" = "$head" ] || full "the merge commit $merge is not in the clone or does not merge the head"

if [ "${BASE_REF:-}" = main ]; then held=(main); else held=(main dev); fi
tips=()
for b in "${held[@]}"; do
  tip=$(git rev-parse --verify --quiet "refs/remotes/$REMOTE/$b^{commit}") || full "the branch $b of $REMOTE does not resolve"
  git diff --quiet "$tip" "$merge" -- "${POLICY[@]}"
  case $? in
    0) ;;
    1) full "the scan's rules at the merge differ from those of $b" ;;
    *) full "git could not compare the scan's rules with those of $b" ;;
  esac
  tips+=("$tip")
done
count=$(git rev-list --count "$head" --not "${tips[@]}" 2>/dev/null) || full "git could not count the commits of the range"
[[ $count =~ ^[0-9]+$ ]] && [ "$count" -gt 0 ] || full "the head holds no commit that ${held[*]} lack"
emit range "-m $merge --not ${tips[*]}" "the merge commit and $count commit(s) of the head are not on ${held[*]}"
