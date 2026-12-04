#!/usr/bin/env bash
# Checks, before any GPU is bought, that the pinned Triton image can start its OpenAI-compatible frontend: the file
# triton.sh runs exists, its Python imports resolve, and its flags are the ones triton.sh passes.
# It needs no GPU: the frontend's --help parses its arguments before any model or device is touched.
#
#   hack/eks-serve/gpu-case/triton-frontend-check.sh > hack/prefix-route/2026-12-04-gpu-case/triton-frontend-check.txt
set -uo pipefail
IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
MAIN=/opt/tritonserver/python/openai/openai_frontend/main.py
echo "image: $IMAGE (the amd64 manifest of 26.10-vllm-python-py3)"
docker image inspect --format 'size_bytes={{.Size}} entrypoint={{json .Config.Entrypoint}} cmd={{json .Config.Cmd}}' "$IMAGE"
echo "--- the frontend's file"
docker run --rm --entrypoint ls "$IMAGE" -la "$MAIN"
echo "exit=$?"
echo "--- the frontend's own --help, which imports its modules and parses its flags"
docker run --rm --entrypoint python3 "$IMAGE" "$MAIN" --help
echo "exit=$?"
echo "--- vLLM as the backend sees it"
docker run --rm --entrypoint python3 "$IMAGE" -c 'import vllm; print("vllm", vllm.__version__)'
echo "exit=$?"
echo "--- the vLLM backend's model.json keys triton.sh sets, checked against the engine's own arguments"
docker run --rm --entrypoint python3 "$IMAGE" -c '
import dataclasses
from vllm.engine.arg_utils import AsyncEngineArgs
names = {f.name for f in dataclasses.fields(AsyncEngineArgs)}
want = ["model", "revision", "dtype", "max_model_len", "max_num_seqs", "gpu_memory_utilization", "enable_prefix_caching",
        "max_num_batched_tokens", "async_scheduling"]
for w in want:
    print(w, "known" if w in names else "UNKNOWN")
'
echo "exit=$?"
