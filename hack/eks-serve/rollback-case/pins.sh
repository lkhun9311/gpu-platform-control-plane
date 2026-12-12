# The rollback study's pins, sourced by its scripts.
# The images and the model are the 2026-12-09 Triton comparison's (hack/eks-serve/gpu-case/triton.sh), so both
# studies run the same bits; test_pins.py holds these lines equal to that file's.
# shellcheck shell=bash
# shellcheck disable=SC2034 # every name here is read by the scripts that source this file.
MODEL=Qwen/Qwen2.5-3B-Instruct
REVISION=aa8e72537993ba99e69dfaafa59ed015b17504d1
VLLM_IMAGE=vllm/vllm-openai@sha256:c1c9f6fd5c109ba7f0546a59f5b2f15fb87f64c77782e90a27b648b42a8e67c3
TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
TRITON_FRONTEND=/opt/tritonserver/python/openai/openai_frontend/main.py
# The rehearsal's client, driver and CPU engine stub run in this image, the one rehearse-triton-kind.sh already uses.
STUB_IMAGE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
