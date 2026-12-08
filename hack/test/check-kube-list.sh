#!/usr/bin/env bash
# Checks hack/lib/kube-list.sh: a kubectl that fails is never read as an empty listing.
# Mutations that turn this red: drop `|| return 2` from kl_empty or from kl_count.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
# shellcheck source=hack/lib/kube-list.sh
. "$REPO/hack/lib/kube-list.sh"
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

empty() { :; }
two() { printf 'pod/a\npod/b\n'; }
broken() { echo "error: the server could not be reached" >&2; return 1; }

rc=0; kl_empty empty || rc=$?
[ "$rc" = 0 ] && ok "an empty listing is empty" || bad "kl_empty on an empty listing returned $rc, want 0"
rc=0; kl_empty two || rc=$?
[ "$rc" = 1 ] && ok "a listing with lines is not empty" || bad "kl_empty on two lines returned $rc, want 1"
rc=0; kl_empty broken 2>/dev/null || rc=$?
[ "$rc" = 2 ] && ok "a failed kubectl is not an empty listing" || bad "kl_empty on a failed command returned $rc, want 2"

n=$(kl_count empty); rc=$?
[ "$rc" = 0 ] && [ "$n" = 0 ] && ok "an empty listing counts 0" || bad "kl_count on an empty listing: rc $rc, count '$n'"
n=$(kl_count two); rc=$?
[ "$rc" = 0 ] && [ "$n" = 2 ] && ok "two lines count 2" || bad "kl_count on two lines: rc $rc, count '$n'"
n=$(kl_count broken 2>/dev/null); rc=$?
[ "$rc" = 2 ] && [ -z "$n" ] && ok "a failed kubectl has no count" || bad "kl_count on a failed command: rc $rc, count '$n'"

# The drill's taint wait reads a failed kubectl as "taint still there", never as cleared.
# Mutation that turns this red: drop `|| return 1` from no_gpu_fault_taint in hack/drill/lib.sh.
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/bin"
printf '%s\n' '#!/usr/bin/env bash' 'case "${KUBECTL_MODE:-}" in' \
  '  fail) echo "error: the server could not be reached" >&2; exit 1 ;;' \
  '  tainted) echo "platform.lkhun9311.github.io/gpu-fault" ;;' \
  'esac' 'exit 0' >"$TMP/bin/kubectl"
chmod +x "$TMP/bin/kubectl"
taint() {
  (cd "$REPO" && PATH="$TMP/bin:$PATH" KUBECTL_MODE=$1 DRILL_STATE="$TMP/state" bash -c '. hack/drill/lib.sh; no_gpu_fault_taint n1' 2>/dev/null)
}
rc=0; taint clean || rc=$?
[ "$rc" = 0 ] && ok "a node without the taint is clear" || bad "no_gpu_fault_taint on a clean node returned $rc, want 0"
rc=0; taint tainted || rc=$?
[ "$rc" = 1 ] && ok "a tainted node is not clear" || bad "no_gpu_fault_taint on a tainted node returned $rc, want 1"
rc=0; taint fail || rc=$?
[ "$rc" = 1 ] && ok "a failed kubectl does not clear the taint" || bad "no_gpu_fault_taint with kubectl failing returned $rc, want 1"

# The call sites use the helpers: a listing tested for emptiness, or counted with wc -l, reads a failure as empty.
# Mutation that turns this red: restore any one of the old expressions at its site.
sites=(hack/control-api-kind.sh hack/drill/scenarios/s1-pending.sh hack/drill/scenarios/s2-gpufault.sh
  hack/drill/scenarios/s3-node-lost.sh)
old=$(cd "$REPO" && grep -nE -e '-z \\"\\\$\(kubectl' -e 'get pods[^|]*\| *wc -l' -e '! kubectl[^|]*\| *grep -q' "${sites[@]}")
[ -z "$old" ] && ok "no call site reads a kubectl listing directly" || bad "call sites still read kubectl directly: $old"
for s in "${sites[@]}"; do
  grep -qE 'kl_empty|kl_count|no_gpu_fault_taint' "$REPO/$s" && ok "$s uses the helpers" || bad "$s does not use the helpers"
done

if [ "$fail" != 0 ]; then echo "check-kube-list: FAILED"; exit 1; fi
echo "check-kube-list: all cases passed"
