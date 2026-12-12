# Triton rollback control check, CPU run 2026-12-09T14:43:58Z

This is the evidence of one run of [`triton-control-check.sh`](../../triton-control-check.sh) on a workstation CPU.
No GPU, no vLLM engine and no cloud resource was used.

## What ran

- Image: `nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b`, which reports Triton 2.74.0 ([`identity.txt`](identity.txt) lines 1 and 4).
- Model: `qwen`, a Python-backend stand-in ([`kind-model/model.py` at `268bd717`](https://github.com/lkhun9311/gpu-platform-control-plane/blob/268bd717/hack/eks-serve/rollback-case/kind-model/model.py)), not the vLLM backend.
  Version 1 answers each prompt's code and version 2 a scrambled code, so a response says which revision produced it.
- Harness: commit `268bd717` on `feat/triton-rollback-study`, run from a clean working tree.
- Command: `CPUSET=16-31 hack/eks-serve/rollback-case/triton-control-check.sh <evidence directory>`.
  The container was pinned to CPUs 16 to 31 of a 32-CPU host ([`identity.txt`](identity.txt) line 3); no gate depends on that.

It replaces the run of 13:29:25Z the same day, whose G7 changed two things between its two probe loads (the first probe's file was removed and the second's written), so the second reload could not be attributed to the second probe alone.
In this run each probe sits between a control load, with nothing changed, and a cleanup load after its file was removed.

## Files

| File | What it is |
|---|---|
| [`check.txt`](check.txt) | The check's output: one line per gate, with its verdict, its label and the evidence it read. |
| [`model-events.jsonl`](model-events.jsonl) | Every `initialize` and `finalize` of a model instance, with its version, process id and wall-clock time, written by the model itself. |
| [`triton.log`](triton.log) | The container's log, including Triton's model-lifecycle lines. |
| [`identity.txt`](identity.txt) | The image digest, the CPU affinity, Triton and bundled vLLM versions, and the container's start time and restart count before and after the check. |

The container id file the script also writes was left out; it identifies nothing outside this run.
`model-events.jsonl` ends at the initialise of the last cleanup load's instance, because the check exits before the instance it replaced is finalised.

## Screening before commit

Every file was searched for credentials (`AKIA`, `ASIA`, `secret`, `token`, `password`, private-key headers, Hugging Face tokens), for 12-digit numbers, for user names and home paths, and for IP addresses.
None of the first three was found.
The only addresses are `0.0.0.0` (Triton's listen address) and `172.17.0.1` (Docker's default bridge, a private RFC 1918 address).

## What this run does not show

The stand-in initialises in 2 s (version 1) or 5 s (version 2) of `sleep` ([`model-events.jsonl`](model-events.jsonl) lines 1 to 4), so no time here is an engine's load time, and nothing here is a GPU memory figure.
What each gate shows, and does not, is on the results page, [results/2026-12-09-triton-rollback-cpu](../../../../../results/2026-12-09-triton-rollback-cpu/README.md).
