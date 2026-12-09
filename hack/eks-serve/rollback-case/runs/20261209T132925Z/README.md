# Triton rollback control check, CPU run 2026-12-09T13:29:25Z

This is the evidence of one run of [`triton-control-check.sh`](../../triton-control-check.sh) on a workstation CPU.
No GPU, no vLLM engine and no cloud resource was used.

## What ran

- Image: `nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b`, which reports Triton 2.74.0 ([`identity.txt`](identity.txt) lines 1 and 3).
- Model: `qwen`, a Python-backend stand-in ([`kind-model/model.py`](../../kind-model/model.py)), not the vLLM backend.
  Version 1 answers each prompt's code and version 2 a scrambled code, so a response says which revision produced it.
- Harness: the code of commit `b2601cae` on `feat/triton-rollback-study`.
  The run was made from the working tree just before that commit, and no file of the harness differed from it.
- Command: `hack/eks-serve/rollback-case/triton-control-check.sh <evidence directory>`, with the default `CPUSET=16-31`.

## Files

| File | What it is |
|---|---|
| [`check.txt`](check.txt) | The check's output: one line per gate, with its verdict, its label and the evidence it read. |
| [`model-events.jsonl`](model-events.jsonl) | Every `initialize` and `finalize` of a model instance, with its version, process id and wall-clock time, written by the model itself. |
| [`triton.log`](triton.log) | The container's log, including Triton's model-lifecycle lines. |
| [`identity.txt`](identity.txt) | The image digest, Triton and bundled vLLM versions, and the container's start time and restart count before and after the check. |

The container id file the script also writes was left out; it identifies nothing outside this run.

## Screening before commit

Every file was searched for credentials (`AKIA`, `ASIA`, `secret`, `token`, `password`, private-key headers, Hugging Face tokens), for 12-digit numbers, and for IP addresses.
None of the first two was found.
The only addresses are `0.0.0.0` (Triton's listen address) and `172.17.0.1` (Docker's default bridge, a private RFC 1918 address).

## What this run does not show

The stand-in initialises in 2 s (version 1) or 5 s (version 2) of `sleep` ([`model-events.jsonl`](model-events.jsonl) lines 1 to 4), so no time here is an engine's load time, and nothing here is a GPU memory figure.
What each gate shows, and does not, is on the results page, [results/2026-12-09-triton-rollback-cpu](../../../../../results/2026-12-09-triton-rollback-cpu/README.md).
