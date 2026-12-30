#!/usr/bin/env bash
# Starts vLLM v0.27.1's CPU build with a small model and records every scenario of capture.py.
# Nothing is downloaded: the image and the model must already be on this machine.
# The output directory gets one file per exchange, identity.txt and SHA256SUMS.
#
#   MODEL_DIR=<directory of a small chat model> hack/vllm-wire/capture.sh <output directory>
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
OUT="${1:?usage: capture.sh <output directory>}"
MODEL_DIR="${MODEL_DIR:?MODEL_DIR names the directory of a small chat model}"
IMAGE="${IMAGE:-vllm/vllm-openai-cpu:v0.27.1-x86_64}"
NAME="vllm-wire-capture-$$"
CPU_ARGS=(--cpus 8)
[ -n "${CPUSET:-}" ] && CPU_ARGS=(--cpuset-cpus "$CPUSET")
WORK="$(mktemp -d)"
cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
docker image inspect "$IMAGE" >/dev/null 2>&1 || { echo "FAIL: $IMAGE is not on this machine" >&2; exit 1; }
# A directory that held an earlier capture would mix its files into this one's checksums.
[ -z "$(ls -A "$OUT" 2>/dev/null)" ] || { echo "FAIL: $OUT is not empty" >&2; exit 1; }
mkdir -p "$OUT"
# A model cache keeps its files as links out of the directory, so they are copied to where the container can read them.
cp -rL "$MODEL_DIR" "$WORK/model"
ENGINE_ARGS=(/model --served-model-name wire --max-model-len 1024 --max-num-seqs 4 --gpu-memory-utilization 0.3)
docker run -d --name "$NAME" "${CPU_ARGS[@]}" --memory 6g --shm-size 1g -p 127.0.0.1::8000 \
  -e HF_HUB_OFFLINE=1 -e VLLM_NO_USAGE_STATS=1 -e VLLM_CPU_KVCACHE_SPACE=1 \
  -v "$WORK/model:/model:ro" "$IMAGE" "${ENGINE_ARGS[@]}" >/dev/null
ADDR="$(docker port "$NAME" 8000/tcp | head -1)"
ready=0
for _ in $(seq 1 120); do
  if curl -sf "http://$ADDR/health" >/dev/null; then ready=1; break; fi
  [ -n "$(docker ps -q -f "name=$NAME")" ] || break
  sleep 2
done
[[ $ready == 1 ]] || { docker logs "$NAME" 2>&1 | tail -20 >&2; echo "FAIL: vLLM never became ready" >&2; exit 1; }
{
  echo "captured_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "tool_commit: $(git -C "$HERE" rev-parse HEAD) dirty_files=$(git -C "$HERE" status --porcelain -- . ../triton-wire | wc -l)"
  echo "image: $IMAGE"
  echo "image_digest: $(docker image inspect --format '{{index .RepoDigests 0}}' "$IMAGE")"
  echo "vllm_version: $(curl -sf "http://$ADDR/version")"
  echo "engine_args: ${ENGINE_ARGS[*]}"
  echo "model_config: $(sha256sum <"$WORK/model/config.json" | cut -d' ' -f1)"
  echo "model_weights: $(sha256sum <"$WORK/model/model.safetensors" | cut -d' ' -f1)"
  echo "--- the files that decide what a usage field looks like, as sha256"
  docker exec -i "$NAME" python3 - <<'PY'
import hashlib, importlib.util, pathlib
root = pathlib.Path(importlib.util.find_spec("vllm").origin).parent
for f in ("entrypoints/openai/chat_completion/serving.py", "entrypoints/openai/chat_completion/protocol.py",
          "entrypoints/openai/engine/protocol.py", "entrypoints/serve/utils/api_utils.py"):
    print(hashlib.sha256((root / f).read_bytes()).hexdigest(), "vllm/" + f)
PY
} >"$OUT/identity.txt"
python3 -B "$HERE/capture.py" --port "${ADDR##*:}" --out "$OUT" --kill-cmd "docker kill -s KILL $NAME >/dev/null"
(cd "$OUT" && sha256sum ./*.json identity.txt >SHA256SUMS)
echo "captured $(find "$OUT" -name '*.json' | wc -l) exchanges into $OUT"
