#!/usr/bin/env bash
# Checks, before any GPU is bought, that the pinned Triton image can start its OpenAI-compatible frontend: the file
# triton.sh runs exists, its Python imports resolve, and every model.json key triton.sh sets is a vLLM engine argument.
# It needs no GPU: the frontend's --help parses its arguments before any model or device is touched.
# It exits 0 only when every step passed, so it can stand as a gate before purchase.
#
#   hack/eks-serve/gpu-case/triton-frontend-check.sh > hack/prefix-route/2026-12-04-gpu-case/triton-frontend-runtime.txt
set -uo pipefail
IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
MAIN=/opt/tritonserver/python/openai/openai_frontend/main.py
# This machine is shared, so the check's containers stay on the CPUs it was given.
CPUSET="${CPUSET:-16-31}"
failed=0
step() {
  echo "--- $1"
  shift
  "$@"
  local rc=$?
  echo "exit=$rc"
  [[ $rc == 0 ]] || failed=1
}
echo "image: $IMAGE (the amd64 manifest of 26.10-vllm-python-py3)"
step "the image is present" docker image inspect --format 'size_bytes={{.Size}} entrypoint={{json .Config.Entrypoint}}' "$IMAGE"
# Without the image every docker run below would pull it, about 20 GB, so the check stops here instead.
[[ $failed == 0 ]] || { echo "result: FAIL, pull $IMAGE first"; exit 1; }
step "the frontend's file" docker run --rm --cpuset-cpus "$CPUSET" --entrypoint ls "$IMAGE" -la "$MAIN"
step "the frontend's own --help, which imports its modules and parses its flags" docker run --rm --cpuset-cpus "$CPUSET" --entrypoint python3 "$IMAGE" "$MAIN" --help
step "vLLM as the backend sees it" docker run --rm --cpuset-cpus "$CPUSET" --entrypoint python3 "$IMAGE" -c 'import vllm; print("vllm", vllm.__version__)'
step "every model.json key triton.sh sets is an engine argument" docker run --rm --cpuset-cpus "$CPUSET" --entrypoint python3 "$IMAGE" -c '
import dataclasses, sys
from vllm.engine.arg_utils import AsyncEngineArgs
names = {f.name for f in dataclasses.fields(AsyncEngineArgs)}
want = ["model", "revision", "dtype", "max_model_len", "max_num_seqs", "gpu_memory_utilization", "enable_prefix_caching",
        "max_num_batched_tokens", "async_scheduling", "generation_config"]
unknown = [w for w in want if w not in names]
for w in want:
    print(w, "UNKNOWN" if w in unknown else "known")
sys.exit(1 if unknown else 0)
'
# The frontend refuses unknown request fields (extra="forbid"), so the fields the benchmark client sends to Triton are
# validated against its own request model: temperature 0 is new for the three-sweep session, the others ran on 2026-12-08.
step "the completions request the client sends is accepted, temperature 0 included" docker run --rm --cpuset-cpus "$CPUSET" \
  --entrypoint python3 -w /opt/tritonserver/python/openai "$IMAGE" -c '
from openai_frontend.schemas.openai import CreateCompletionRequest
body = {"model": "qwen", "prompt": "hello", "temperature": 0.0, "max_tokens": 128, "stream": True, "ignore_eos": True}
r = CreateCompletionRequest(**body)
print("accepted", sorted(body), "temperature", r.temperature)
'
echo "result: $([[ $failed == 0 ]] && echo PASS || echo FAIL)"
exit "$failed"
