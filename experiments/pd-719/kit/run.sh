#!/bin/bash
# The #719 P/D kit: vLLM 0.34.0 aggregated engines against NixlConnector prefill/decode on one g5.12xlarge.
# hack/gpu-kit-session.sh runs this unmodified with OUT set, as root; plan.py runs the cells, analysis.py judges them.
# Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md.
#
# Settings (KIT_ENV through the session): STAGE (required: pilot or main), SEED (main: 1, 2 or 3), BUDGET_S (default 3150).
# The main stage reads registration.json beside this script, the pilot's values committed as the design's amendment.
# Every step's exit code goes to $OUT/status.txt; the exit status is plan.py's: 0 complete, 3 stopped with a reason.
set -uo pipefail
for v in VLLM_WHEEL VLLM_WHEEL_URL VLLM_SHA256 NIXL_WHEEL NIXL_WHEEL_URL NIXL_SHA256 MODEL MODEL_REV ROOT; do
  [ -z "${!v+x}" ] || { echo "$v is set in the environment; the kit's pins are fixed" >&2; exit 1; }
done
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/results}
VLLM_WHEEL=vllm-0.34.0-cp38-abi3-manylinux_2_28_x86_64.whl
VLLM_WHEEL_URL=https://files.pythonhosted.org/packages/0b/2c/55f3b76ceadbfc6d515f16b1c17e2e69136c8e54d47be2a94b9f7326f9bb/$VLLM_WHEEL
VLLM_SHA256=79ca4b3cd74aec08c4bf476bdf0cb15735b605ae5368526a2faae1e30f044ca2
# vLLM 0.34.0 pins nixl == 1.5.2 (requirements/kv_connectors.txt) and runs on CUDA 13 (torch 2.14.0, nvidia-cuda-runtime 13),
# so the CUDA 13 build of the same version is pinned; run.sh refuses a torch whose CUDA is not 13.
NIXL_WHEEL=nixl_cu13-1.5.2-cp312-cp312-manylinux_2_28_x86_64.whl
NIXL_SHA256=591eda3f14b72769590cd71b6b46fc5e483ef1b5a90a29a8ff464310c9cf6af2
MODEL=Qwen/Qwen2.5-3B-Instruct
MODEL_REV=aa8e72537993ba99e69dfaafa59ed015b17504d1
BUDGET_S=${BUDGET_S:-3150}
STAGE=${STAGE:-}
SEED=${SEED:-}
ROOT=/opt/pd719
START=$(date +%s)
mkdir -p "$OUT" || exit 1
if [ -n "$(ls -A "$OUT")" ]; then echo "OUT=$OUT is not empty; each run writes a new directory" >&2; exit 1; fi
: > "$OUT/status.txt"

step() {
  local name=$1; shift
  "$@"; local rc=$?
  echo "$name exit=$rc t=$(( $(date +%s) - START ))" | tee -a "$OUT/status.txt"
  return $rc
}
finish() { ( cd "$OUT" && find . -type f ! -name SHA256SUMS | LC_ALL=C sort | xargs -d '\n' sha256sum > SHA256SUMS ); }
stop() { echo "$*" | tee "$OUT/STOPPED" >&2; echo "STOPPED $*" >> "$OUT/status.txt"; finish; exit 1; }

[[ $BUDGET_S =~ ^[0-9]+$ ]] && [ "$BUDGET_S" -le 3250 ] || stop "BUDGET_S=$BUDGET_S: whole seconds, at most 3250"
case "$STAGE" in
  pilot) [ -z "$SEED" ] || stop "the pilot takes no SEED" ;;
  main) [[ $SEED =~ ^[123]$ ]] || stop "SEED='$SEED': the main stage needs SEED=1, 2 or 3"
        [ -f "$HERE/registration.json" ] || stop "registration.json is missing: the main run needs the committed amendment" ;;
  *) stop "STAGE='$STAGE': set STAGE=pilot or STAGE=main" ;;
esac
{
  echo "vllm=$VLLM_WHEEL sha256=$VLLM_SHA256"; echo "nixl=$NIXL_WHEEL sha256=$NIXL_SHA256"; echo "model=$MODEL@$MODEL_REV"
  echo "stage=$STAGE seed=${SEED:-none} budget_s=$BUDGET_S"
  [ "$STAGE" = main ] && echo "registration_sha256=$(sha256sum "$HERE/registration.json" | cut -d' ' -f1)"
} > "$OUT/settings.txt"
[ "${KIT_DRY_RUN:-}" = 1 ] && { echo "dry run: settings accepted"; cat "$OUT/settings.txt"; exit 0; }

step gpu bash -c "nvidia-smi --query-gpu=index,name,memory.total,driver_version --format=csv > '$OUT/gpu.txt' 2>&1" || stop "nvidia-smi failed"
[ "$(tail -n +2 "$OUT/gpu.txt" | grep -c A10G)" -eq 4 ] || stop "the kit needs four A10Gs"
for t in uv taskset curl; do command -v $t > /dev/null || stop "$t is not on PATH"; done
mkdir -p "$ROOT" || stop "cannot create $ROOT"

get_venv() {
  rm -rf "$ROOT/venv" && uv venv -q "$ROOT/venv" --python 3.12 &&
    curl -fsSL -o "$ROOT/$VLLM_WHEEL" "$VLLM_WHEEL_URL" &&
    [ "$(sha256sum "$ROOT/$VLLM_WHEEL" | cut -d' ' -f1)" = "$VLLM_SHA256" ] &&
    curl -fsSL -o "$ROOT/$NIXL_WHEEL" "$(curl -fsSL https://pypi.org/pypi/nixl-cu13/1.5.2/json |
      python3 -c "import json,sys;print([u['url'] for u in json.load(sys.stdin)['urls'] if u['filename']=='$NIXL_WHEEL'][0])")" &&
    [ "$(sha256sum "$ROOT/$NIXL_WHEEL" | cut -d' ' -f1)" = "$NIXL_SHA256" ] &&
    VIRTUAL_ENV=$ROOT/venv uv pip install -q "$ROOT/$VLLM_WHEEL" "$ROOT/$NIXL_WHEEL" &&
    VIRTUAL_ENV=$ROOT/venv uv pip freeze > "$OUT/venv-freeze.txt"
}
step venv get_venv > "$OUT/get-venv.log" 2>&1 || stop "vLLM or NIXL install failed; see get-venv.log"
PY=$ROOT/venv/bin/python
step torch-cuda "$PY" -I -c "import torch,sys; print(torch.__version__, torch.version.cuda); sys.exit(0 if str(torch.version.cuda).startswith('13') else 1)" \
  > "$OUT/torch-cuda.txt" 2>&1 || stop "torch is not a CUDA 13 build; nixl-cu13 would not match"
step nixl-import "$PY" -I -c "import nixl; print(nixl.__file__)" > "$OUT/nixl-import.txt" 2>&1 || stop "nixl does not import"
step model "$PY" -I -c "
from huggingface_hub import snapshot_download
print(snapshot_download('$MODEL', revision='$MODEL_REV', local_dir='$ROOT/model'))" > "$OUT/model.log" 2>&1 || stop "model download failed"
echo "setup_s=$(( $(date +%s) - START ))" | tee -a "$OUT/status.txt"

left=$(( BUDGET_S - ($(date +%s) - START) - 30 ))
[ "$left" -gt 900 ] || stop "only $left s left after setup"
args=(--stage "$STAGE" --out "$OUT" --mode gpu --budget-s "$left" --venv "$ROOT/venv" --model-dir "$ROOT/model")
[ "$STAGE" = main ] && args+=(--seed "$SEED" --registration "$HERE/registration.json")
step plan taskset -c 36-47 "$PY" -I "$HERE/plan.py" "${args[@]}" > "$OUT/plan-stdout.txt" 2>&1
rc=$?
finish
exit $rc
