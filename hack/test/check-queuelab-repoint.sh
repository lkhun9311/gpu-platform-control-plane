#!/usr/bin/env bash
# Runs the queuelab GPU session's image repointing against the committed operator kustomization, with no cluster.
#
#   KUSTOMIZE=bin/kustomize bash hack/test/check-queuelab-repoint.sh
#
# The bring-up builds the operator on the rented instance and rewrites config/manager/kustomization.yaml to use that build.
# Its sed once matched no line of the file, so the bring-up stopped at its own check after the instance was billing.
# The rehearsal that runs this block needs a kind cluster and is in no gate, so nothing saw the two drift apart.
# The block is read out of the runner here, so the text that runs on the instance is the text tested.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO="$PWD"
KUSTOMIZE="${KUSTOMIZE:-$REPO/bin/kustomize}"
[[ "$KUSTOMIZE" == /* ]] || KUSTOMIZE="$REPO/$KUSTOMIZE"
[[ -x "$KUSTOMIZE" ]] || { echo "FAIL: no kustomize at $KUSTOMIZE; run make kustomize"; exit 1; }
RUNNER="${RUNNER:-$REPO/hack/queuelab-gpu-session.sh}"
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d) && [[ -n "$work" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$work"' EXIT

# From the sed to the end of the check that follows it.
awk '/^sed -i -e .*newName/ { on = 1 } on { print } on && /PREFLIGHT FAILED: could not repoint the operator image/ { exit }' "$RUNNER" >"$work/block.sh"
grep -q 'PREFLIGHT FAILED: could not repoint the operator image' "$work/block.sh" ||
  { echo "FAIL: the repointing block was not found in $RUNNER, so nothing was tested"; exit 1; }

cp -r "$REPO/config" "$work/config"
before=$(cat "$work/config/manager/kustomization.yaml")
out=$(cd "$work" && bash -e block.sh 2>&1); rc=$?
[[ $rc == 0 ]] && ok "the block accepts the committed kustomization" || bad "the block exited $rc on the committed kustomization: $out"
[[ "$(cat "$work/config/manager/kustomization.yaml")" != "$before" ]] && ok "the block changed the file" || bad "the block left the file as it was"

# What the bring-up applies next is this render, so the manager's image is read from it and not from the edited text.
if rendered=$("$KUSTOMIZE" build "$work/config/operator" 2>&1); then
  images=$(grep -E '^\s+image: ' <<<"$rendered" | awk '{print $2}' | sort -u | paste -sd' ')
  [[ "$images" == "controller:latest" ]] && ok "the operator renders with the locally built image" || bad "the operator renders with '$images', not controller:latest"
else
  bad "the edited tree does not render: ${rendered:0:300}"
fi

# The block must refuse a file it did not change, or a later change of the file's shape passes silently.
cp -r "$REPO/config" "$work/other"
mkdir "$work/o" && mv "$work/other" "$work/o/config"
sed -i -e 's/^  newName: /    newName: /' -e 's/^- digest: /  - digest: /' "$work/o/config/manager/kustomization.yaml"
out=$(cd "$work/o" && bash -e ../block.sh 2>&1); rc=$?
[[ $rc != 0 && "$out" == *"PREFLIGHT FAILED"* ]] && ok "the block refuses a kustomization whose lines it does not match" || bad "the block exited $rc on a file it cannot edit: $out"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
