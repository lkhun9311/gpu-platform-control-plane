#!/usr/bin/env bash
# Starts Triton's OpenAI frontend on CPU with the stand-in engine and records every scenario of capture.py.
# The image comes from build-image.sh.
# The output directory gets one file per exchange, identity.txt, the server's log and SHA256SUMS.
#
#   hack/triton-wire/capture.sh <output directory>
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
OUT="${1:?usage: capture.sh <output directory>}"
IMAGE=triton-wire-capture:2.74.0
NAME="triton-wire-capture-$$"
# CPUSET keeps the container on the CPUs named, for a shared host; without it Docker decides.
CPU_ARGS=()
[ -n "${CPUSET:-}" ] && CPU_ARGS=(--cpuset-cpus "$CPUSET")
WORK="$(mktemp -d)"
cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
docker image inspect "$IMAGE" >/dev/null 2>&1 || { echo "FAIL: run build-image.sh first" >&2; exit 1; }
# A directory that held an earlier capture would mix its files into this one's checksums.
[ -z "$(ls -A "$OUT" 2>/dev/null)" ] || { echo "FAIL: $OUT is not empty" >&2; exit 1; }
mkdir -p "$OUT" "$WORK/models/qwen/1"
cp "$HERE/model/config.pbtxt" "$WORK/models/qwen/"
cp "$HERE/model/model.py" "$WORK/models/qwen/1/"
chmod -R a+rX "$WORK"
docker run -d --name "$NAME" --user "$(id -u):$(id -g)" "${CPU_ARGS[@]}" --shm-size 1g -p 127.0.0.1::9000 \
  -e HOME=/tmp -v "$WORK/models:/models:ro" "$IMAGE" \
  --model-repository /models --tokenizer /opt/tokenizer --openai-port 9000 >/dev/null
ADDR="$(docker port "$NAME" 9000/tcp | head -1)"
ready=0
for _ in $(seq 1 60); do
  if curl -sf "http://$ADDR/health/ready" >/dev/null; then ready=1; break; fi
  sleep 2
done
[[ $ready == 1 ]] || { docker logs "$NAME" 2>&1 | tail -20 >&2; echo "FAIL: the frontend never became ready" >&2; exit 1; }
{
  echo "captured_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "tool_commit: $(git -C "$HERE" rev-parse HEAD) dirty_files=$(git -C "$HERE" status --porcelain -- . | wc -l)"
  # Written into the image by build-image.sh from the manifest it checked, so it is this image's own record.
  docker exec "$NAME" cat /opt/triton-wire-source.txt
  echo "capture_image_id: $(docker image inspect --format '{{.Id}}' "$IMAGE")"
  docker exec "$NAME" sh -c 'echo "triton_version: $(cat /opt/tritonserver/TRITON_VERSION)"; echo "python: $(python3 -V 2>&1)"'
  docker exec "$NAME" sh -c 'cd /opt/tritonserver && sha256sum lib/libtritonserver.so backends/python/libtriton_python.so python/openai/openai_frontend/engine/triton_engine.py python/openai/openai_frontend/frontend/fastapi_frontend.py python/openai/openai_frontend/schemas/openai.py'
  echo "frontend_command: main.py --model-repository /models --tokenizer /opt/tokenizer --openai-port 9000"
  echo "model: $(sha256sum "$HERE/model/model.py" "$HERE/model/config.pbtxt" | awk '{print $1}' | tr '\n' ' ')"
  echo "--- pip freeze"
  docker exec "$NAME" pip3 freeze 2>/dev/null
} >"$OUT/identity.txt"
python3 -B "$HERE/capture.py" --port "${ADDR##*:}" --out "$OUT" --kill-cmd "docker kill -s KILL $NAME >/dev/null"
# The log says why a stream ended.
# Its addresses are Docker's bridge and the listen address, and they are replaced because they say nothing about the wire.
docker logs "$NAME" 2>&1 | sed -E 's/[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+(:[0-9]+)?/<address>/g' >"$OUT/server.log" || true
(cd "$OUT" && sha256sum ./*.json identity.txt server.log >SHA256SUMS)
echo "captured $(find "$OUT" -name '*.json' | wc -l) exchanges into $OUT"
