#!/usr/bin/env bash
# Checks how long the GPU case's Open WebUI phase (hack/eks-serve/gpu-case/owui-eks.sh) waits for the routing engines.
#
# WHY THIS EXISTS
#
# On 2026-12-07 the routing phase stopped under 30 s after creating its engines, so Open WebUI met engines still on
# their first start, and its fixed 300 s wait stopped the phase; the first start had taken 468 s on the run before.
#
# WHAT IT REFUSES
#
#   - a wait that cannot cover a first start when the deadline allows one
#   - a wait that eats the 1,380 s the phase needs after the engines are Ready
#   - a wait shorter than the 300 s it used to be
#   - an owui-eks.sh that does not use the computed wait, or that stops without saving the engines' Pods and events
#
# WHAT IT DOES NOT ESTABLISH
#
# That a first start fits in 1,500 s on a given night; that is the routing runner's own limit, reused here.
set -uo pipefail

cd "$(dirname "$0")/../.."

failures=0
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

SRC=${SRC:-hack/eks-serve/gpu-case/owui-eks.sh}
fn="$(awk '/^engine_wait\(\) \{/ { inside = 1 } inside { print } inside && /^\}/ { exit }' "$SRC")"
[[ "$fn" == "engine_wait() {"* ]] || { echo "engine_wait was not found in $SRC; nothing is tested" >&2; exit 1; }
eval "$fn"

# LEFT EXPECTED: seconds to the deadline, and the wait that must follow.
for c in "5000 1500" "2880 1500" "2000 620" "1680 300" "1500 300" "100 300"; do
	read -r left want <<<"$c"
	got=$(engine_wait "$left")
	[[ "$got" == "$want" ]] && ok "with ${left}s left it waits ${got}s" || bad "with ${left}s left it waits ${got}s, not ${want}s"
done

grep -q 'wait_s=$(engine_wait "$(left)")' "$SRC" && ok "the wait is computed from the time left" ||
	bad "owui-eks.sh does not compute its wait with engine_wait"
grep -qF -- "-l 'app.kubernetes.io/instance in (qwen-a,qwen-b)' --timeout=\"\${wait_s}s\"" "$SRC" &&
	ok "the engines' wait uses it" || bad "the engines' wait does not use wait_s"
for f in engines-pods.txt engines-describe.txt engines-events.json; do
	grep -q "\"\$OUT/$f\"" "$SRC" && ok "a timed-out wait saves $f" || bad "a timed-out wait does not save $f"
done

echo
if ((failures)); then
	echo "check-gpucase-owui-wait: $failures failure(s)" >&2
	exit 1
fi
echo "check-gpucase-owui-wait: every check passed"
