#!/usr/bin/env bash
# Checks that the self-test of each evidence verifier passes only when a checksum was compared and refused.
#
#   bash hack/test/check-evidence-self-tests.sh
#
# The self-tests handed the verifier an altered asset and passed on any non-zero exit.
# A verifier that stopped earlier, with no checksum list, gave the same exit and the self-test reported a refusal.
# No release is downloaded: --self-test reads only the tree.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
command -v sha256sum >/dev/null || { echo "FAIL: sha256sum is not installed"; exit 1; }

for s in verify-admission-evidence.sh verify-c3-evidence.sh verify-c3-main-evidence.sh; do
  out=$(bash "hack/$s" --self-test 2>&1); rc=$?
  [[ $rc == 0 && "$out" == *"refused by"*"checksum"* ]] && ok "$s --self-test passes in the tree and says a checksum refused the asset" || bad "$s --self-test in the tree: exit $rc: $(tail -n 1 <<<"$out")"
  # The script alone, with no checksum list beside it.
  mkdir -p "$W/$s/alone/hack"; cp "hack/$s" "$W/$s/alone/hack/"
  out=$(cd "$W/$s/alone" && bash "hack/$s" --self-test 2>&1); rc=$?
  [[ $rc != 0 && "$out" == *"checksum list"*"is missing"* ]] && ok "$s --self-test fails without the checksum list and names it" || bad "$s --self-test without the list: exit $rc: $(tail -n 1 <<<"$out")"
  # The tree as it is, and a sha256sum that fails before it compares anything.
  mkdir -p "$W/$s/bin"
  printf '#!/usr/bin/env bash\necho "sha256sum: cannot read the list" >&2\nexit 2\n' >"$W/$s/bin/sha256sum"
  chmod +x "$W/$s/bin/sha256sum"
  out=$(PATH="$W/$s/bin:$PATH" bash "hack/$s" --self-test 2>&1); rc=$?
  [[ $rc != 0 && "$out" == *"does not accept a file that matches"* ]] && ok "$s --self-test fails when sha256sum fails on every input" || bad "$s --self-test with a sha256sum that fails outright: exit $rc: $(tail -n 1 <<<"$out")"
  # A sha256sum that accepts everything: the altered asset passes, and the self-test must say so.
  printf '#!/usr/bin/env bash\nexit 0\n' >"$W/$s/bin/sha256sum"
  out=$(PATH="$W/$s/bin:$PATH" bash "hack/$s" --self-test 2>&1); rc=$?
  # The altered asset then fails further on, at its unpacking, so the exit status alone would not show that the self-test noticed.
  [[ $rc != 0 && ( "$out" == *"passed the checksum check"* || "$out" == *"refused for another reason"* ) ]] && ok "$s --self-test fails when the altered asset is accepted, and says the checksum did not refuse it" || bad "$s --self-test with a comparison that accepts everything: exit $rc: $(tail -n 1 <<<"$out")"
  # A checksum list that is there and cannot be read as one: nothing is compared, and the verifier's refusal reads the same.
  list=$(sed -n 's/^SUMS=//p' "hack/$s")
  mkdir -p "$W/$s/garbled/hack" "$W/$s/garbled/$(dirname "$list")"; cp "hack/$s" "$W/$s/garbled/hack/"
  echo "this is not a checksum list" >"$W/$s/garbled/$list"
  out=$(cd "$W/$s/garbled" && bash "hack/$s" --self-test 2>&1); rc=$?
  # The third verifier reads the list's names before it compares, and refuses a garbled one there.
  [[ $rc != 0 && ( "$out" == *"no asset was compared"* || "$out" == *"refused for another reason"* ) ]] && ok "$s --self-test fails on a checksum list that holds no checksum" || bad "$s --self-test with a garbled list: exit $rc: $(tail -n 1 <<<"$out")"
done
[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
