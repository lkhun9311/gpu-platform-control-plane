#!/usr/bin/env bash
# Checks hack/record-deployment.sh and hack/lib/deploy-pin.sh against scratch bare repositories, with no network.
#
#   KUSTOMIZE=bin/kustomize bash hack/test/check-record-deployment.sh
#
# The scratch main holds this checkout's real config/, so a change to the manifests that breaks the pin fails here first.
# A concurrent writer is a git on PATH that lets another build record itself just before this one's push.
# By then this build has read the branch and decided, so its push is stale, and only a push that is not forced finds out.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO="$PWD"
KUSTOMIZE="${KUSTOMIZE:-$REPO/bin/kustomize}"
[[ "$KUSTOMIZE" == /* ]] || KUSTOMIZE="$REPO/$KUSTOMIZE"
export KUSTOMIZE
RECORD="$REPO/hack/record-deployment.sh"
# shellcheck source=hack/lib/deploy-pin.sh
. "$REPO/hack/lib/deploy-pin.sh"
[[ -x "$KUSTOMIZE" ]] || { echo "FAIL: no kustomize at $KUSTOMIZE; run make kustomize"; exit 1; }

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
# An empty path would put the stubs below in the system's own directories.
work=$(mktemp -d) && [[ -n "$work" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$work"' EXIT

# The machine's own git configuration must not decide a case.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.invalid GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.invalid

# image NAME DIGIT: a digest-pinned reference on a registry that is nobody's.
image() { printf 'registry.example.com/%s@sha256:%s' "$1" "$(printf "$2%.0s" {1..64})"; }

# scratch NAME: a bare remote whose main has three commits (M1, M2, M3), and a clone in $clone.
# Each commit changes a manifest, so a deployment of the wrong commit shows in more than the digest.
scratch() {
  dir="$work/$1" bare="$work/$1/remote.git" clone="$work/$1/clone"
  mkdir -p "$dir"
  git init -q --bare -b main "$bare"
  git clone -q "$bare" "$clone" 2>/dev/null
  git -C "$clone" checkout -q -b main 2>/dev/null
  cp -r "$REPO/config" "$clone/config"
  local n
  for n in 1 2 3; do
    echo "# revision $n" >>"$clone/config/crd/kustomization.yaml"
    git -C "$clone" add -A
    git -C "$clone" commit -q -m "m$n"
    declare -g "M$n=$(git -C "$clone" rev-parse HEAD)"
  done
  git -C "$clone" push -q origin main
}
# record COMMIT DIGIT [CLONE]: runs the recorder for COMMIT with images whose digests repeat DIGIT.
record() {
  out="$(cd "${3:-$clone}" && "$RECORD" "$1" "$(image operator "$2")" "$(image gateway "$2")" 2>&1)"
  rc=$?
}
tip() { git -C "$bare" rev-parse -q --verify refs/heads/deploy; }
# deploys COMMIT DIGIT: the deploy tip is COMMIT's tree with only the two pins changed, and both are DIGIT's.
deploys() {
  local t changed
  t="$(tip)" || { echo "no deploy branch"; return 1; }
  changed="$(git -C "$bare" diff --name-only "$1" "$t" | paste -sd' ')"
  [[ "$changed" == "$DEPLOY_PIN_GATEWAY_FILE $DEPLOY_PIN_OPERATOR_FILE" ]] || { echo "changed: $changed"; return 1; }
  [[ "$(git -C "$bare" show "$t:$DEPLOY_PIN_OPERATOR_FILE" | deploy_pin_read)" == "$(image operator "$2")" ]] || { echo "operator pin"; return 1; }
  [[ "$(git -C "$bare" show "$t:$DEPLOY_PIN_GATEWAY_FILE" | deploy_pin_read)" == "$(image gateway "$2")" ]] || { echo "gateway pin"; return 1; }
}
# holds LABEL CONDITION...: one check, printing the recorder's own output when it fails.
holds() {
  local label="$1" why
  shift
  if why="$("$@" 2>&1)"; then ok "$label"; else bad "$label (rc=$rc; $why): $out"; fi
}
is() { [[ "$1" == "$2" ]] || { echo "'$1' is not '$2'"; return 1; }; }
says() { [[ "$out" == *"$1"* ]] || { echo "does not say '$1'"; return 1; }; }

# --- first run, normal run, re-run ------------------------------------------------------------------------------
scratch normal
record "$M1" 1
holds "the first run creates the branch" is "$rc" 0
holds "the first run deploys the commit it built" deploys "$M1" 1
first="$(tip)"
holds "the first commit's parent is the main commit" is "$(git -C "$bare" rev-parse "$first^")" "$M1"
holds "the pin commit asks for no workflow run" is "$(git -C "$bare" log -1 --format=%s "$first")" \
  "chore: pin operator and gateway images built from ${M1:0:12} [skip ci]"
holds "the checkout is left alone" is "$(git -C "$clone" status --porcelain)$(git -C "$clone" rev-parse HEAD)" "$M3"

record "$M2" 2
holds "the next build deploys its own commit, manifests and images together" deploys "$M2" 2
holds "its parents are the previous deployment and the main commit" is \
  "$(git -C "$bare" log -1 --format=%P "$(tip)")" "$first $M2"

before="$(tip)"
record "$M2" 2
holds "a re-run succeeds" is "$rc" 0
holds "a re-run records nothing" is "$(tip)" "$before"
record "$M2" 4
holds "a re-run whose images were rebuilt records the new ones" deploys "$M2" 4
holds "it adds one commit on the last" is "$(git -C "$bare" log -1 --format=%P "$(tip)")" "$before"

# A main commit that changes nothing still has to enter the history, or a cluster on it reads as behind main.
git -C "$clone" commit -q --allow-empty -m "no change"
git -C "$clone" push -q origin main
M4="$(git -C "$clone" rev-parse HEAD)"
record "$M3" 5
record "$M4" 5
holds "a new main commit with the same tree and images is still recorded" git -C "$bare" merge-base --is-ancestor "$M4" "$(tip)"

# --- an older build that finishes after a newer one -------------------------------------------------------------
scratch late
record "$M2" 2
before="$(tip)"
record "$M1" 1
holds "an older build finishing late succeeds" is "$rc" 0
holds "an older build finishing late says why it did nothing" says "newer than ${M1:0:12}"
holds "an older build finishing late leaves the newer one deployed" is "$(tip)" "$before"

# --- a push that loses a race -----------------------------------------------------------------------------------
# racing COMMIT DIGIT: just before the first push of the next record_racing, another clone records COMMIT.
racing() {
  git clone -q "$bare" "$dir/other" 2>/dev/null
  mkdir "$dir/race-bin"
  cat >"$dir/race-bin/git" <<SHIM
#!/usr/bin/env bash
if [[ "\$1" == push ]]; then
  echo run >>"$dir/pushes"
  if [[ ! -e "$dir/raced" ]]; then
    touch "$dir/raced"
    (cd "$dir/other" && PATH="$PATH" "$RECORD" $1 $(image operator "$2") $(image gateway "$2")) >"$dir/other.log" 2>&1
  fi
fi
exec $(command -v git) "\$@"
SHIM
  chmod +x "$dir/race-bin/git"
}
record_racing() { PATH="$dir/race-bin:$PATH" record "$@"; }
scratch race
record "$M1" 1
racing "$M2" 2
record_racing "$M3" 3
holds "a push refused by an older concurrent build is retried" is "$rc $(wc -l <"$dir/pushes")" "0 2"
holds "the retry deploys the newer build" deploys "$M3" 3
holds "the retry keeps the concurrent build in the history" git -C "$bare" merge-base --is-ancestor "$M2" "$(tip)^1"

scratch race-newer
record "$M1" 1
racing "$M3" 3
record_racing "$M2" 2
holds "a push refused by a newer concurrent build gives way" is "$rc $(wc -l <"$dir/pushes")" "0 1"
holds "the newer concurrent build stays deployed" deploys "$M3" 3

scratch race-first
racing "$M1" 1
record_racing "$M2" 2
holds "two first runs at once end with the newer build" deploys "$M2" 2
holds "and neither one's commit is lost" is "$(git -C "$bare" rev-list --count --first-parent "$M1..$(tip)")" 2

scratch refused
record "$M1" 1
before="$(tip)"
printf '#!/bin/sh\necho "GH013: rule violations" >&2\nexit 1\n' >"$bare/hooks/pre-receive"
chmod +x "$bare/hooks/pre-receive"
record "$M2" 2
holds "a push the server always refuses fails" is "$rc" 1
holds "it says the previous build keeps running" says "::error::could not record $M2 on deploy after 5 attempts"
holds "it shows the server's own reason" says "GH013: rule violations"
holds "it moves nothing" is "$(tip)" "$before"

# --- a change on the branch that main does not have ---------------------------------------------------------------
# hand_edit SED FILE: one commit on deploy made by a person.
hand_edit() {
  git -C "$clone" fetch -q origin deploy
  git -C "$clone" checkout -q -B hand FETCH_HEAD
  sed -i "$1" "$clone/$2"
  git -C "$clone" commit -q -am "by hand"
  git -C "$clone" push -q origin hand:deploy
  git -C "$clone" checkout -q main
}
for edit in "config/gateway/deployment.yaml 1i # changed by hand" "$DEPLOY_PIN_GATEWAY_FILE s/sha256:1/sha256:2/"; do
  file="${edit%% *}"
  scratch "hand-$(basename "$file" .yaml)"
  record "$M1" 1
  hand_edit "${edit#* }" "$file"
  before="$(tip)"
  record "$M2" 2
  holds "a change by hand in $file is refused" is "$rc" 1
  holds "the refusal names the branch's commit" says "::error::deploy at $before holds a change"
  holds "the change by hand is still there" is "$(tip)" "$before"
  git -C "$clone" checkout -q hand
  git -C "$clone" revert --no-edit HEAD >/dev/null
  git -C "$clone" push -q origin hand:deploy
  git -C "$clone" checkout -q main
  record "$M2" 2
  holds "reverting it lets the build through" deploys "$M2" 2
done

# rollback COMMIT: runs the rollback script from the clone.
rollback() {
  git -C "$clone" fetch -q origin deploy
  out="$(cd "$clone" && "$REPO/hack/rollback-deployment.sh" "$1" 2>&1)"
  rc=$?
}

# --- rolling back ------------------------------------------------------------------------------------------------
# The first deployment's parent is a main commit, whose images are placeholders.
scratch rollback-first
record "$M1" 1
before="$(tip)"
rollback "$M1"
holds "a rollback past the first deployment is refused" is "$rc $(tip)" "1 $before"
holds "it says what to do instead" says "revert on main instead"

scratch rollback
record "$M1" 1
first="$(tip)"
record "$M2" 2
second="$(tip)"
rollback "$first"
holds "a rollback deploys the earlier manifests and images together" deploys "$M1" 1
holds "it is a fast-forward" is "$(git -C "$bare" rev-parse "$(tip)^")" "$second"
holds "it asks for no workflow run" is "$(git -C "$bare" log -1 --format=%s "$(tip)")" \
  "chore: roll the deployment back to ${first:0:12} [skip ci]"
held="$(tip)"
out="$(cd "$clone" && deploy_pin_holds_main "$M2" "$held" 2>&1)"
rc=$?
holds "a cluster on a rollback is not reported as running main" is "$rc" 1
# A later commit that keeps the older tree is still the rollback, whatever its message says.
follow="$(git -C "$clone" commit-tree "$held^{tree}" -p "$held" -m "note on the rollback")"
git -C "$clone" push -q origin "$follow:refs/heads/follow"
out="$(cd "$clone" && deploy_pin_holds_main "$M2" "$follow" 2>&1)"
rc=$?
holds "nor is one on a commit that follows the rollback" is "$rc" 1
rollback "$first"
holds "rolling back to what is deployed is refused" is "$rc $(tip)" "1 $held"
rollback "$M2"
holds "a main commit that was never deployed as it is, is refused" is "$rc $(tip)" "1 $held"
record "$M3" 3
holds "the next build does not end a rollback silently" is "$rc $(tip)" "1 $held"
rollback "$second"
holds "naming the deployment that was rolled back ends the rollback" deploys "$M2" 2
ended="$(tip)"
out="$(cd "$clone" && deploy_pin_holds_main "$M2" "$ended" 2>&1)"
rc=$?
holds "and a cluster on it is reported as running main again" is "$rc" 0
record "$M3" 3
holds "and the build that was refused then goes through" deploys "$M3" 3

# Two builds of one main commit differ in their pins alone, so a rollback between them is visible nowhere else.
scratch rollback-pins
record "$M1" 1
first="$(tip)"
record "$M1" 2
rollback "$first"
holds "a rebuild of one commit can be rolled back" deploys "$M1" 1
before="$(tip)"
record "$M2" 3
holds "the next build does not end a rollback of the pins alone" is "$rc $(tip)" "1 $before"

# --- seeding the branch from a main commit that still carries real pins --------------------------------------------
scratch seed
deploy_pin_rewrite "$(image operator 7)" <"$clone/$DEPLOY_PIN_OPERATOR_FILE" >"$dir/o" && cp "$dir/o" "$clone/$DEPLOY_PIN_OPERATOR_FILE"
deploy_pin_rewrite "$(image gateway 7)" <"$clone/$DEPLOY_PIN_GATEWAY_FILE" >"$dir/g" && cp "$dir/g" "$clone/$DEPLOY_PIN_GATEWAY_FILE"
git -C "$clone" commit -q -am "main as it was, with its own pins"
older="$(git -C "$clone" rev-parse HEAD)"
git -C "$clone" commit -q --allow-empty -m "the main commit the branch is seeded from"
seed="$(git -C "$clone" rev-parse HEAD)"
git -C "$clone" push -q origin main main:deploy
git -C "$clone" checkout -q "$M3" -- config
git -C "$clone" commit -q -am "placeholders"
git -C "$clone" push -q origin main
M4="$(git -C "$clone" rev-parse HEAD)"
record "$M4" 4
holds "a branch seeded from main takes the first build" deploys "$M4" 4
before="$(tip)"
rollback "$older"
holds "a main commit from before the seed is refused, though its pins are real" is "$rc $(tip)" "1 $before"
rollback "$seed"
holds "the seed itself can be rolled back to" is "$rc $(git -C "$bare" rev-parse "$(tip)^{tree}")" "0 $(git -C "$bare" rev-parse "$seed^{tree}")"

# --- inputs and remotes it must not guess about -------------------------------------------------------------------
scratch refuse
for ref in "" "registry.example.com/operator:latest" "pinned-on-deploy-branch.invalid/operator@sha256:$(printf '0%.0s' {1..64})"; do
  out="$(cd "$clone" && "$RECORD" "$M1" "$ref" "$(image gateway 1)" 2>&1)"
  rc=$?
  holds "'${ref:0:40}' is refused as an image" is "$rc $(tip)" "1 "
done
git -C "$clone" checkout -q --detach "$M1"
echo "# elsewhere" >>"$clone/config/crd/kustomization.yaml"
git -C "$clone" commit -q -am "never merged"
record "$(git -C "$clone" rev-parse HEAD)" 1
holds "a commit that is not on main is refused" is "$rc $(tip)" "1 "

record "$M1" 1
before="$(tip)"
# git finds the branch through this stub's failure, as it would through an outage: neither one says "absent".
mkdir -p "$dir/bin"
printf '#!/usr/bin/env bash\n[[ "$1" == ls-remote ]] && exit 128\nexec %q "$@"\n' "$(command -v git)" >"$dir/bin/git"
chmod +x "$dir/bin/git"
PATH="$dir/bin:$PATH" record "$M2" 2
holds "an unanswered question about the branch is not read as its absence" is "$rc" 1
holds "it says the remote did not answer" says "could not ask origin whether deploy exists"

# The renamed container image is what the render check is for: both files still change, and neither pin applies.
git -C "$clone" checkout -q main
sed -i 's|image: gateway:latest|image: gateway-renamed:latest|' "$clone/config/gateway/deployment.yaml"
git -C "$clone" commit -q -am "rename the image the pin matches"
git -C "$clone" push -q origin main
record "$(git -C "$clone" rev-parse HEAD)" 5
holds "a pin that reaches no container is refused" is "$rc $(tip)" "1 $before"

# --- a clone as shallow as the one actions/checkout makes ----------------------------------------------------------
scratch shallow
record "$M1" 1
git clone -q --depth 1 "file://$bare" "$dir/shallow" 2>/dev/null
record "$M3" 3 "$dir/shallow"
holds "a shallow checkout is deepened before the histories are compared" deploys "$M3" 3

# --- the readers -------------------------------------------------------------------------------------------------
for file in "$DEPLOY_PIN_OPERATOR_FILE" "$DEPLOY_PIN_GATEWAY_FILE"; do
  out="$(deploy_pin_read <"$REPO/$file" 2>&1)"
  rc=$?
  holds "$file in this checkout carries the placeholder, and reading it as a pin is refused" is \
    "$rc $(grep -c '^  newName: pinned-on-deploy-branch\.invalid/' "$REPO/$file")" "1 1"
done
scratch fill
record "$M1" 1
deployed="$(tip)"
git -C "$clone" fetch -q origin deploy
mkdir "$dir/tree" && git -C "$clone" archive "$M3" config | tar -x -C "$dir/tree"
out="$(cd "$clone" && deploy_pin_fill "$dir/tree" "$M3" FETCH_HEAD 2>&1)"
rc=$?
holds "a ref whose images are built from the same source is filled from the deploy branch" is \
  "$rc $(deploy_pin_read <"$dir/tree/$DEPLOY_PIN_GATEWAY_FILE")" "0 $(image gateway 1)"
# Two sources, and a ref of each: the pin must be the one built from the ref's own source, not the newest.
mkdir "$clone/cmd" && echo a >"$clone/cmd/a.go"
git -C "$clone" add -A && git -C "$clone" commit -q -m "new source" && git -C "$clone" push -q origin main
M4="$(git -C "$clone" rev-parse HEAD)"
record "$M4" 4
git -C "$clone" fetch -q origin deploy
rm -rf "$dir/tree" && mkdir "$dir/tree" && git -C "$clone" archive "$M3" config | tar -x -C "$dir/tree"
out="$(cd "$clone" && deploy_pin_fill "$dir/tree" "$M3" FETCH_HEAD 2>&1)"
rc=$?
holds "an older ref gets the images built from its own source" is \
  "$rc $(deploy_pin_read <"$dir/tree/$DEPLOY_PIN_OPERATOR_FILE")" "0 $(image operator 1)"
echo b >"$clone/cmd/a.go" && git -C "$clone" commit -q -am "unpublished source"
rm -rf "$dir/tree" && mkdir "$dir/tree" && git -C "$clone" archive HEAD config | tar -x -C "$dir/tree"
out="$(cd "$clone" && deploy_pin_fill "$dir/tree" HEAD FETCH_HEAD 2>&1)"
rc=$?
holds "a ref whose source CI has not built is refused" is "$rc" 1
holds "and the refusal says no build matches" says "no recorded build"
out="$(cd "$clone" && deploy_pin_holds_main "$M1" "$deployed" 2>&1)"
rc=$?
holds "a deployed build that includes main's commit is reported as including it" is "$rc" 0
out="$(cd "$clone" && deploy_pin_holds_main "$M2" "$deployed" 2>&1)"
rc=$?
holds "a deployed build older than main is reported as older" is "$rc" 1
holds "and the report says an earlier build runs" says "does NOT include main's $M2"
out="$(cd "$clone" && deploy_pin_holds_main "$(printf '0%.0s' {1..40})" "$deployed" 2>&1)"
rc=$?
holds "an unreadable history is not reported as either" is "$rc" 128

if ((fails > 0)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all record-deployment checks passed"
