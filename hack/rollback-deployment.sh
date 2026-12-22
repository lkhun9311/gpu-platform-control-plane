#!/usr/bin/env bash
# Puts an earlier deployment back on the deploy branch, faster than a revert on main and its build.
#
#   hack/rollback-deployment.sh <deploy commit>
#
# Choose the commit from `git fetch origin deploy && git log --first-parent FETCH_HEAD`.
# This is not `git revert`, because reverting the branch's first deployment leaves main's own tree behind it, and that
# holds placeholder images no node can pull.
# The rollback holds: hack/record-deployment.sh refuses to write over it.
# Naming the deployment that was rolled back ends it, and the main build that was refused can then be re-run.
#
# REMOTE (default origin), SOURCE_BRANCH (default main) and DEPLOY_BRANCH (default deploy) are hack/record-deployment.sh's.
set -euo pipefail

# shellcheck source=hack/lib/deploy-pin.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/deploy-pin.sh"

die() {
  echo "rollback-deployment: $*" >&2
  exit 1
}

[[ $# -eq 1 ]] || die "usage: hack/rollback-deployment.sh <deploy commit>"
cd "$(git rev-parse --show-toplevel)"
REMOTE="${REMOTE:-origin}"
SOURCE_BRANCH="${SOURCE_BRANCH:-main}"
DEPLOY_BRANCH="${DEPLOY_BRANCH:-deploy}"

git fetch -q --no-tags "$REMOTE" "+refs/heads/$DEPLOY_BRANCH:refs/record-deployment/deploy" || die "could not fetch $DEPLOY_BRANCH"
tip="$(git rev-parse refs/record-deployment/deploy)"
target="$(git rev-parse --verify -q "$1^{commit}")" || die "'$1' is not a commit in this repository"
git fetch -q --no-tags "$REMOTE" "+refs/heads/$SOURCE_BRANCH:refs/record-deployment/source" || die "could not fetch $SOURCE_BRANCH"
line="$(deploy_line refs/record-deployment/source "$tip")" || die "could not read $DEPLOY_BRANCH's history"
grep -qx "$target" <<<"$line" || die "$target was never the tip of $DEPLOY_BRANCH"
for file in "$DEPLOY_PIN_OPERATOR_FILE" "$DEPLOY_PIN_GATEWAY_FILE"; do
  git show "$target:$file" | deploy_pin_read >/dev/null ||
    die "$target pins no image in $file, so nodes could not pull it. With no earlier deployment to go back to, revert on main instead"
done
[[ "$(git rev-parse "$target^{tree}")" != "$(git rev-parse "$tip^{tree}")" ]] || die "$DEPLOY_BRANCH already deploys $target's tree"

# Going back to the newest build's tree ends a rollback, and its commit must not read as another one.
subject="$DEPLOY_ROLLBACK_SUBJECT"
newest="$(git log --first-parent -1 --format=%H --grep="^$DEPLOY_RECORD_SUBJECT" "$tip")" || die "could not read $DEPLOY_BRANCH's history"
if [[ -n "$newest" && "$(git rev-parse "$newest^{tree}")" == "$(git rev-parse "$target^{tree}")" ]]; then
  subject="chore: end the rollback and deploy again "
fi
commit="$(git commit-tree "$target^{tree}" -p "$tip" -m "$subject${target:0:12} [skip ci]")" || die "could not write the commit"
git push "$REMOTE" "$commit:refs/heads/$DEPLOY_BRANCH" || die "$DEPLOY_BRANCH was not moved; if a build landed meanwhile, look at it and run this again"
echo "$DEPLOY_BRANCH deploys ${target:0:12}'s manifests and images again. It was at $tip"
