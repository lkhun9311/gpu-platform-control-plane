#!/usr/bin/env bash
# Records on the deploy branch that a main commit's images exist, which is what makes Argo CD deploy that commit.
#
#   hack/record-deployment.sh <main commit> <operator image@digest> <gateway image@digest>
#
# Each commit this writes has the main commit's own tree with the two image pins filled in, and nothing else.
# Its parents are the previous deploy commit and the main commit, so every push is a fast-forward and the history says what was deployed.
# The tree is built rather than merged, because a merge would carry whatever the deploy branch held into the next deployment.
# The design is docs/superpowers/specs/2026-12-22-deploy-branch-design.md.
#
# Environment:
#   KUSTOMIZE      kustomize binary                     (default bin/kustomize of the repository it runs in)
#   REMOTE         remote to read and push              (default origin)
#   SOURCE_BRANCH  branch the images are built from     (default main)
#   DEPLOY_BRANCH  branch Argo CD reads                 (default deploy)
set -euo pipefail

# shellcheck source=hack/lib/deploy-pin.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/deploy-pin.sh"

die() {
  echo "::error::$*" >&2
  exit 1
}

[[ $# -eq 3 ]] || die "usage: hack/record-deployment.sh <main commit> <operator image@digest> <gateway image@digest>"
SOURCE="$1" OPERATOR="$2" GATEWAY="$3"
cd "$(git rev-parse --show-toplevel)"
KUSTOMIZE="${KUSTOMIZE:-$PWD/bin/kustomize}"
REMOTE="${REMOTE:-origin}"
SOURCE_BRANCH="${SOURCE_BRANCH:-main}"
DEPLOY_BRANCH="${DEPLOY_BRANCH:-deploy}"
ATTEMPTS=5

[[ "$SOURCE" =~ ^[0-9a-f]{40}$ ]] || die "'$SOURCE' is not a full commit id"
# An empty reference is what a failed build step hands over, and it must not become a commit.
deploy_pin_valid "$OPERATOR" || die "the operator image is not usable as a pin"
deploy_pin_valid "$GATEWAY" || die "the gateway image is not usable as a pin"
[[ -x "$KUSTOMIZE" ]] || die "no kustomize at $KUSTOMIZE; run make kustomize"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# contains OLDER NEWER: NEWER's history holds OLDER.
# git answers "no" with 1 and "could not tell" with anything else, and only the first is an answer.
contains() {
  local rc=0
  git merge-base --is-ancestor "$1" "$2" || rc=$?
  ((rc <= 1)) || die "git could not compare $1 with $2"
  return "$rc"
}

# pinned_tree COMMIT: writes COMMIT's tree with both images pinned and prints its id.
# A private index leaves the checkout alone, and both files change in one tree so the pair can never come from two builds.
pinned_tree() {
  local commit="$1" file ref blob
  export GIT_INDEX_FILE="$work/index"
  rm -f "$GIT_INDEX_FILE"
  git read-tree "$commit" || return 1
  for file in "$DEPLOY_PIN_OPERATOR_FILE" "$DEPLOY_PIN_GATEWAY_FILE"; do
    ref="$OPERATOR"
    [[ "$file" == "$DEPLOY_PIN_OPERATOR_FILE" ]] || ref="$GATEWAY"
    git show "$commit:$file" >"$work/source.yaml" || return 1
    deploy_pin_rewrite "$ref" <"$work/source.yaml" >"$work/pinned.yaml" || {
      echo "$file at $commit does not hold exactly one image pin to fill in" >&2
      return 1
    }
    blob="$(git hash-object -w "$work/pinned.yaml")" || return 1
    git update-index --cacheinfo "100644,$blob,$file" || return 1
  done
  git write-tree
}

# renders_images TREE: the two paths Argo CD builds deploy exactly these images.
# A pin whose name matches no container changes a file and deploys the placeholder, which reading the file back cannot show.
renders_images() {
  local dir="$work/render" path ref
  rm -rf "$dir" && mkdir "$dir" || return 1
  git archive "$1" config | tar -x -C "$dir" || return 1
  for path in config/operator-webhook config/gateway; do
    ref="$OPERATOR"
    [[ "$path" == config/operator-webhook ]] || ref="$GATEWAY"
    "$KUSTOMIZE" build "$dir/$path" >"$work/render.yaml" || return 1
    grep -qE "^ *(- )?image: ${ref//./\\.}\$" "$work/render.yaml" || {
      echo "$path does not deploy the image it was pinned to" >&2
      return 1
    }
    if grep -q '\.invalid/' "$work/render.yaml"; then
      echo "$path still deploys a placeholder image" >&2
      return 1
    fi
  done
}

# untouched_since_recorded MAIN TIP DEPLOYED: TIP's tree is the one this script last wrote, whoever committed TIP.
# The whole tree is compared, pins included, because reverting a rebuild of one main commit changes nothing but the pins.
# A branch seeded by hand has no commit of this script's yet, and its tree must then be DEPLOYED's own.
untouched_since_recorded() {
  local recorded
  recorded="$(git log --first-parent -1 --format=%H --grep="^$DEPLOY_RECORD_SUBJECT" "$1..$2")" || die "git could not read $DEPLOY_BRANCH's history"
  [[ "$(git rev-parse "$2^{tree}")" == "$(git rev-parse "${recorded:-$3}^{tree}")" ]]
}

# try_once: one read of the remote, one decision, and at most one push.
# Returns 1 only when the push was refused, which is the one outcome worth reading the remote again for.
try_once() {
  local main tip="" rc=0 deployed tree commit
  local -a parents
  git fetch -q --no-tags "$REMOTE" "+refs/heads/$SOURCE_BRANCH:refs/record-deployment/source" ||
    die "could not fetch $SOURCE_BRANCH"
  main="$(git rev-parse refs/record-deployment/source)"
  contains "$SOURCE" "$main" || die "$SOURCE is not on $SOURCE_BRANCH, so its images are not deployed"

  # ls-remote answers an absent branch with 2 and an unreachable remote with something else.
  # Reading the second as the first would start a new history over a branch that exists.
  git ls-remote --exit-code "$REMOTE" "refs/heads/$DEPLOY_BRANCH" >/dev/null || rc=$?
  case "$rc" in
    0)
      git fetch -q --no-tags "$REMOTE" "+refs/heads/$DEPLOY_BRANCH:refs/record-deployment/deploy" ||
        die "could not fetch $DEPLOY_BRANCH"
      tip="$(git rev-parse refs/record-deployment/deploy)"
      ;;
    2) echo "$DEPLOY_BRANCH does not exist yet; creating it" ;;
    *) die "could not ask $REMOTE whether $DEPLOY_BRANCH exists" ;;
  esac

  parents=(-p "$SOURCE")
  if [[ -n "$tip" ]]; then
    # Deploy commits never reach main, so what the two histories share ends at the main commit deployed last.
    deployed="$(git merge-base "$tip" "$main")" || die "$DEPLOY_BRANCH shares no history with $SOURCE_BRANCH"
    if [[ "$deployed" != "$SOURCE" ]] && contains "$SOURCE" "$deployed"; then
      echo "::notice::$DEPLOY_BRANCH already deploys ${deployed:0:12}, which is newer than ${SOURCE:0:12}; leaving it alone"
      return 0
    fi
    contains "$deployed" "$SOURCE" || die "$DEPLOY_BRANCH deploys $deployed, which is neither older nor newer than $SOURCE"
    # A change made by hand on the branch is either a hold someone put there or an edit main never got.
    # Writing over it would end the first and lose the second, both without a word.
    untouched_since_recorded "$main" "$tip" "$deployed" ||
      die "$DEPLOY_BRANCH at $tip holds a change made by hand. Put the change in $SOURCE_BRANCH if it should stay, git revert it on $DEPLOY_BRANCH, then re-run this job. If it is a rollback, end it with hack/rollback-deployment.sh"
    parents=(-p "$tip")
    [[ "$deployed" == "$SOURCE" ]] || parents+=(-p "$SOURCE")
  fi

  tree="$(pinned_tree "$SOURCE")" || die "could not pin the images in $SOURCE"
  # Only for the commit already deployed: a new main commit with the same tree still has to enter the history,
  # which is what says whether a cluster is behind main.
  if [[ -n "$tip" && "$deployed" == "$SOURCE" && "$tree" == "$(git rev-parse "$tip^{tree}")" ]]; then
    echo "::notice::$DEPLOY_BRANCH already deploys ${SOURCE:0:12} with these images; nothing to record"
    return 0
  fi
  renders_images "$tree" || die "the pinned manifests of $SOURCE would not deploy the images just built"

  # GITHUB_TOKEN pushes start no workflow, and [skip ci] says the same for any other token this might be run with.
  commit="$(GIT_AUTHOR_NAME=gpu-platform-ci GIT_AUTHOR_EMAIL=ci@users.noreply.github.com \
    GIT_COMMITTER_NAME=gpu-platform-ci GIT_COMMITTER_EMAIL=ci@users.noreply.github.com \
    git commit-tree "$tree" "${parents[@]}" \
    -m "$DEPLOY_RECORD_SUBJECT${SOURCE:0:12} [skip ci]")" || die "could not write the commit"
  git push "$REMOTE" "$commit:refs/heads/$DEPLOY_BRANCH" || return 1
  echo "::notice::$DEPLOY_BRANCH now deploys ${SOURCE:0:12} (operator ${OPERATOR#*@}, gateway ${GATEWAY#*@})"
}

# actions/checkout clones one commit, and a shallow history answers "not an ancestor" for commits that are.
# --unshallow on a complete repository prints a fatal error and still exits 0, so it is asked for only when needed.
if [[ "$(git rev-parse --is-shallow-repository)" == true ]]; then
  git fetch -q --unshallow "$REMOTE" || die "could not fetch the whole history"
fi

for ((attempt = 1; attempt <= ATTEMPTS; attempt++)); do
  # set -e is off inside a function whose status is tested, so every step in try_once names its own failure.
  rc=0
  try_once || rc=$?
  ((rc != 0)) || exit 0
  echo "push $attempt of $ATTEMPTS was refused; reading $DEPLOY_BRANCH again"
done
die "could not record $SOURCE on $DEPLOY_BRANCH after $ATTEMPTS attempts, so Argo CD keeps deploying the previous build"
