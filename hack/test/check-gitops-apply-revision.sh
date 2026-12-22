#!/usr/bin/env bash
# Checks which revisions hack/eks-gitops-runbook.sh apply compares, with kubectl a stub and origin a scratch repository.
#
#   bash hack/test/check-gitops-apply-revision.sh
#
# On a cluster that already runs, every Application can be Synced and Healthy on the revision before the one just promoted.
# The stub answers the root's revision as OLD until the table that judges convergence has been read, as a live root does
# when Argo CD refreshes it while the runbook waits.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
# An empty path would put the stubs below in the system's own directories.
work=$(mktemp -d) && [[ -n "$work" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$work"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.invalid GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.invalid

# A main of two commits, and a deploy commit built from each.
repo="$work/repo"
git init -q --bare -b main "$work/remote.git"
git clone -q "$work/remote.git" "$repo" 2>/dev/null
git -C "$repo" checkout -q -b main 2>/dev/null
mkdir -p "$repo/config" && cp -r config/argocd "$repo/config/argocd"
git -C "$repo" add -A && git -C "$repo" commit -q -m old
OLD="$(git -C "$repo" rev-parse HEAD)"
git -C "$repo" commit -q --allow-empty -m new
NEW="$(git -C "$repo" rev-parse HEAD)"
DEPLOY_OLD="$(git -C "$repo" commit-tree "$OLD^{tree}" -p "$OLD" -m deploy-old)"
DEPLOY_NEW="$(git -C "$repo" commit-tree "$NEW^{tree}" -p "$DEPLOY_OLD" -p "$NEW" -m deploy-new)"
git -C "$repo" push -q origin main "$DEPLOY_NEW:refs/heads/deploy"

python3 - "$repo" >"$work/apps.json" <<'PY'
import glob, json, re, sys
names = {m for f in glob.glob(sys.argv[1] + "/config/argocd/*.yaml") for m in re.findall(r"^  name: (\S+)", open(f).read(), re.M)}
print(json.dumps({"items": [{"metadata": {"name": n}, "spec": {"syncPolicy": {"automated": {}}},
                             "status": {"sync": {"status": "Synced"}, "health": {"status": "Healthy"}}} for n in sorted(names)]}))
PY
mkdir "$work/bin"
cat >"$work/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
# answer REVISION QUERY: the revision, after the sync and health states when the query asks for those too.
answer() { if [[ "$2" == *sync.status* ]]; then printf '%s Healthy %s' "${STUB_SYNC:-Synced}" "$1"; else printf %s "$1"; fi; }
case "$*" in
  "config get-contexts -o name") echo stub-ctx ;;
  *"apply -f"*) ;;
  *"get applications.argoproj.io -o json"*) echo read >>"$STUB_DIR/tables"; cat "$STUB_APPS" ;;
  *"get application gpu-platform-root "*)
    # The baseline and the wait for the children read the table once each; the third read is the convergence check.
    if (($(wc -l <"$STUB_DIR/tables") >= 3)); then answer "$ROOT_AFTER" "$*"; else answer "$ROOT_BEFORE" "$*"; fi ;;
  *"get application gpu-platform-operator "*) answer "$OPERATOR" "$*" ;;
  *"get application gpu-platform-gateway "*) answer "$GATEWAY" "$*" ;;
  *) echo "stub: no answer for: $*" >&2; exit 97 ;;
esac
STUB
chmod +x "$work/bin/kubectl"

# apply_with NAME ROOT_BEFORE ROOT_AFTER OPERATOR GATEWAY: runs apply, leaving its output in $out.
apply_with() {
  dir="$work/$1"
  mkdir "$dir"
  out="$(PATH="$work/bin:$PATH" STUB_DIR="$dir" STUB_APPS="$work/apps.json" ROOT_BEFORE="$2" ROOT_AFTER="$3" OPERATOR="$4" GATEWAY="$5" \
    CONTEXT=stub-ctx REPO="$repo" EXDIR="$dir/ex" WAIT_CHILDREN=5 WAIT_SYNC=5 hack/eks-gitops-runbook.sh apply 2>&1)"
}
warns() { grep -q "WARNING: gpu-platform-$1 " <<<"$out"; }

apply_with current "$OLD" "$NEW" "$DEPLOY_NEW" "$DEPLOY_NEW"
! grep -q WARNING <<<"$out" && grep -q "gpu-platform-gateway deploys $DEPLOY_NEW" <<<"$out" &&
  ok "a cluster on main's newest build gets no warning" || bad "current: $out"
[[ "$(cat "$dir/ex/resolved-revision.txt")" == "$NEW" ]] &&
  ok "the root's recorded revision is the one it converged on" || bad "recorded root: $(cat "$dir/ex/resolved-revision.txt")"

apply_with refreshed "$OLD" "$NEW" "$DEPLOY_OLD" "$DEPLOY_OLD"
warns operator && warns gateway &&
  ok "an old operator and gateway are named when the root moved during the wait" || bad "refreshed: $out"

# Every Application agreeing with every other says nothing when all of them are behind.
apply_with stale "$OLD" "$OLD" "$DEPLOY_OLD" "$DEPLOY_OLD"
warns root && warns operator && warns gateway &&
  ok "a cluster that is behind as a whole is named, the root included" || bad "stale: $out"

apply_with split "$NEW" "$NEW" "$DEPLOY_NEW" "$DEPLOY_OLD"
warns gateway && ! warns operator &&
  ok "one old Application is named by itself" || bad "split: $out"

# sync.revision is what Argo CD compared with last, and an Application that is not Synced does not run it yet.
STUB_SYNC=OutOfSync apply_with unsynced "$NEW" "$NEW" "$DEPLOY_NEW" "$DEPLOY_NEW"
warns operator && ! grep -q "gpu-platform-operator deploys" <<<"$out" &&
  ok "a revision Argo has only compared with is not reported as deployed" || bad "unsynced: $out"

git -C "$repo" remote set-url origin "$work/absent.git"
apply_with unreachable "$NEW" "$NEW" "$DEPLOY_NEW" "$DEPLOY_NEW"
warns operator && grep -q "could not tell" <<<"$out" &&
  ok "an unreachable origin is reported as unknown, not as current" || bad "unreachable: $out"

if ((fails > 0)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all gitops-apply-revision checks passed"
