#!/bin/bash
# Offline check of the #719 kit's NIXL install: run.sh's own install_nixl into a throwaway venv, then the kit's NIXL gate.
# The rehearsal runs plan.py against fake engines and never installs a wheel, so it could not see the first pilot's failure.
# That pilot installed only nixl-cu13 and stopped at "No module named 'nixl'" on a paid instance.
#   bash experiments/pd-719/test/test_nixl_install.sh [WHEEL_CACHE]
# It needs uv and network access to PyPI, and it downloads about 80 MB once into WHEEL_CACHE (default ~/.cache/gpu-kit/pd719-wheels).
# vLLM and torch are not installed here, so the gate runs without --vllm; numpy stands in for vLLM's copy.
# A negative control installs nixl-cu13 alone and must fail the same gate, or the check could not have caught the pilot's failure.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
KIT=$HERE/../kit
CACHE=${1:-$HOME/.cache/gpu-kit/pd719-wheels}
for t in uv curl sha256sum; do command -v $t > /dev/null || { echo "FAIL $t is not on PATH"; exit 1; }; done
mkdir -p "$CACHE" || exit 1
WORK=$(mktemp -d) || exit 1
trap 'rm -rf "$WORK"' EXIT
# shellcheck source=experiments/pd-719/kit/nixl.sh
. "$KIT/nixl.sh" || exit 1
fail=0
check() { if [ "$2" = 0 ]; then echo "ok   $1"; else echo "FAIL $1"; fail=1; fi; }

venv() { uv venv -q "$WORK/$1" --python 3.12 && VIRTUAL_ENV=$WORK/$1 uv pip install -q numpy==2.3.5; }

venv kit > "$WORK/kit.log" 2>&1 && install_nixl "$CACHE" "$WORK/kit" >> "$WORK/kit.log" 2>&1
check "install_nixl installs both pinned wheels" $?
"$WORK/kit/bin/python" -I "$KIT/nixl_check.py" > "$WORK/kit-check.log" 2>&1
rc=$?; check "the kit's gate passes after install_nixl" $rc
[ $rc = 0 ] || cat "$WORK/kit.log" "$WORK/kit-check.log"
grep -q 'backend=nixl_cu13._api' "$WORK/kit-check.log"; check "nixl resolves to the CUDA 13 backend" $?
VIRTUAL_ENV=$WORK/kit uv pip freeze > "$WORK/freeze.txt" 2>> "$WORK/kit.log"
# uv freezes a local wheel as "name @ file:///.../wheel", so the pinned file names are what is matched.
grep -q "^nixl @ .*/$NIXL_META_WHEEL\$" "$WORK/freeze.txt" && grep -q "^nixl-cu13 @ .*/$NIXL_WHEEL\$" "$WORK/freeze.txt" &&
  ! grep -q '^nixl-cu12' "$WORK/freeze.txt"
check "the venv holds the two pinned wheels and no nixl-cu12" $?

venv cu13only > "$WORK/neg.log" 2>&1 && VIRTUAL_ENV=$WORK/cu13only uv pip install -q --no-deps "$CACHE/$NIXL_WHEEL" >> "$WORK/neg.log" 2>&1
neg=$?; check "negative control installs nixl-cu13 alone" $neg
# The control counts only when nixl_cu13 itself imports, so a failed install or a missing numpy cannot pass it.
"$WORK/cu13only/bin/python" -I -c "import nixl_cu13" >> "$WORK/neg.log" 2>&1; check "negative control: nixl_cu13 imports" $?
"$WORK/cu13only/bin/python" -I "$KIT/nixl_check.py" > "$WORK/neg-check.log" 2>&1; rc=$?
[ $neg = 0 ] && [ $rc != 0 ]; check "negative control: the gate fails without the meta wheel" $?
[ $neg = 0 ] && grep -q "No module named 'nixl'" "$WORK/neg-check.log"; check "negative control: it fails the way the pilot did" $?

[ $fail = 0 ] && echo "all checks pass" || echo "some checks FAILED"
exit $fail
