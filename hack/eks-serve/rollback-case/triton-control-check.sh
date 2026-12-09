#!/usr/bin/env bash
# Starts the pinned Triton image on CPU with the rollback study's Python-backend model and runs triton_control_check.py,
# which settles, before any GPU is bought, the capabilities arm T depends on (its docstring lists the seven gates).
#
#   [CPUSET=16-31] hack/eks-serve/rollback-case/triton-control-check.sh [evidence directory]
#
# CPUSET pins the container to those CPUs; it is unset by default, because no gate needs particular CPUs and Docker
# refuses a set the machine does not have.
# identity.txt records the affinity the run had either way.
#
# It needs no GPU: the Python backend runs on CPU, and the frontend, the repository API and model control are the
# product's own code, not a stub's.
# It exits 0 only when every gate passed, so it can stand as a gate before purchase.
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/eks-serve/rollback-case/pins.sh
. "$HERE/pins.sh"
EX="${1:-$HERE/rehearsal-$(date -u +%Y%m%d)/triton-control}"
CPUSET="${CPUSET:-}"
CPU_ARGS=()
[ -n "$CPUSET" ] && CPU_ARGS=(--cpuset-cpus "$CPUSET")
NAME="rollback-triton-check-$$"
mkdir -p "$EX"
WORK="$(mktemp -d)"
# shellcheck disable=SC2317  # called through the EXIT trap
cleanup() {
  docker rm -f "$NAME" >/dev/null 2>&1
  rm -rf "$WORK"
}
trap cleanup EXIT

docker image inspect "$TRITON_IMAGE" >/dev/null 2>&1 || { echo "FAIL: pull $TRITON_IMAGE first" | tee "$EX/result.txt"; exit 1; }
mkdir -p "$WORK/models/qwen/1" "$WORK/events"
cp "$HERE/kind-model/config.pbtxt" "$WORK/models/qwen/"
cp "$HERE/kind-model/model.py" "$WORK/models/qwen/1/"
echo '{"revision": "good", "load_delay_s": 2, "chunk_delay_s": 0.05}' >"$WORK/models/qwen/1/revision.json"
# The container runs as this user, so every file it writes in the shared directories can be removed by the cleanup.
# PYTHONDONTWRITEBYTECODE keeps the Python backend from writing __pycache__ into the version directory it imports
# model.py from.
# Triton dates a served version by the newest file under its directory, so that cache alone made every later load
# initialise version 1 again, and G5 counted the harness instead of the release.
docker run -d --name "$NAME" --user "$(id -u):$(id -g)" "${CPU_ARGS[@]}" --shm-size 1g \
  -p 127.0.0.1::9000 -p 127.0.0.1::8000 -e HOME=/tmp -e ROLLBACK_EVENTS_FILE=/events/events.jsonl \
  -e PYTHONDONTWRITEBYTECODE=1 \
  -v "$WORK/models:/models" -v "$WORK/events:/events" --entrypoint python3 "$TRITON_IMAGE" \
  "$TRITON_FRONTEND" --model-repository /models --model-control-mode explicit --load-model qwen \
  --enable-kserve-frontends --openai-port 9000 --kserve-http-port 8000 --kserve-grpc-port 8001 >"$EX/container-id.txt" ||
  { echo "FAIL: docker run" | tee "$EX/result.txt"; exit 1; }
OPENAI="http://$(docker port "$NAME" 9000/tcp | head -1)"
KSERVE="http://$(docker port "$NAME" 8000/tcp | head -1)"
for _ in $(seq 1 90); do
  curl -sf "$OPENAI/health/ready" >/dev/null && break
  sleep 2
done
{
  echo "image: $TRITON_IMAGE"
  docker inspect --format 'started={{.State.StartedAt}} restarts={{.RestartCount}}' "$NAME"
  docker inspect --format 'cpuset={{.HostConfig.CpusetCpus}} nproc_host='"$(nproc)" "$NAME"
  docker exec "$NAME" sh -c 'echo triton $(cat /opt/tritonserver/TRITON_VERSION); python3 -c "import vllm; print(\"vllm\", vllm.__version__)"'
} >"$EX/identity.txt" 2>&1
python3 -B "$HERE/triton_control_check.py" --openai "$OPENAI" --kserve "$KSERVE" --repo "$WORK/models" \
  --events "$WORK/events/events.jsonl" --model-src "$HERE/kind-model" >"$EX/check.txt" 2>&1
rc=$?
# The frontend must still be the process that started, or G4's "without a restart" would be the container's doing.
docker inspect --format 'after: started={{.State.StartedAt}} restarts={{.RestartCount}}' "$NAME" >>"$EX/identity.txt"
cp "$WORK/events/events.jsonl" "$EX/model-events.jsonl" 2>/dev/null
docker logs "$NAME" >"$EX/triton.log" 2>&1
cat "$EX/check.txt"
exit "$rc"
