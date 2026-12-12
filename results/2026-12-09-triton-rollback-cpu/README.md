# Triton's model control on CPU: the OpenAI frontend does not serve a newly loaded version, and three other release-and-rollback facts

## What was asked

A release under Triton Inference Server's explicit model control adds a new version beside the serving one and loads it; a rollback removes it and loads again.
Before buying a GPU to time that against a Kubernetes rollout, does the mechanism work as the study needs, and what does it cost?
This page reports a $0 check of that mechanism on a workstation CPU.

## What was run

- **Where:** one Docker container on a workstation CPU, 2026-12-09, started at 14:43:58 UTC ([`identity.txt`](../../hack/eks-serve/rollback-case/runs/20261209T144358Z/identity.txt) line 2), pinned to 16 of the host's 32 CPUs (line 3).
  No GPU, no Kubernetes and no cloud resource was used.
- **Server:** `nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b`, Triton 2.74.0 (`identity.txt` lines 1 and 4), the image the [Triton against vLLM](../2026-12-09-triton-vs-vllm/README.md) comparison ran on a GPU.
  It was started with its OpenAI-compatible frontend, `--model-control-mode explicit` and the KServe frontends enabled ([`triton-control-check.sh`](../../hack/eks-serve/rollback-case/triton-control-check.sh)).
- **Model:** a Python-backend stand-in ([`kind-model/model.py` at `268bd717`](https://github.com/lkhun9311/gpu-platform-control-plane/blob/268bd717/hack/eks-serve/rollback-case/kind-model/model.py), the commit this run used), **not vLLM**.
  The stub on the branch has since been changed to read each prompt inside `execute`, which no answer of this run depends on.
  Version 1 copies the code each prompt asks for and version 2 answers a scrambled code, so every answer says which version produced it.
  Each version records its own `initialize` and `finalize`, with its process id, in [`model-events.jsonl`](../../hack/eks-serve/rollback-case/runs/20261209T144358Z/model-events.jsonl).
- **Check:** [`triton_control_check.py`](../../hack/eks-serve/rollback-case/triton_control_check.py), at commit `268bd717`, gates G1 to G7.
  The release and the rollback are the study's own code (`release_driver.ArmT`): the release copies version 2 into the model directory and calls the repository API's `load`; the rollback moves version 2's directory out of the model directory and calls `load` again.
  Every gate line in [`check.txt`](../../hack/eks-serve/rollback-case/runs/20261209T144358Z/check.txt) carries a label for what decided it: `[triton]` (Triton core did it), `[upstream #9108]`, `[openai-frontend]`, `[no-measurement]` or `[harness]`.

## Result

One run; [`check.txt`](../../hack/eks-serve/rollback-case/runs/20261209T144358Z/check.txt) holds all of it, one gate per line.

| Gate | Verdict | What it shows | Source |
|---|---|---|---|
| G1 explicit model control on the OpenAI frontend | PASS | The frontend's own `load` refused the loaded model with HTTP 400 "Model 'qwen' is already loaded", which only its explicit-mode branch answers | `check.txt` line 1, [`triton.log`](../../hack/eks-serve/rollback-case/runs/20261209T144358Z/triton.log) line 59 |
| G2 repository API beside the OpenAI port | PASS | The KServe repository index answered HTTP 200 with version 1 READY | `check.txt` line 2 |
| G3 a Python-backend model streams through the OpenAI frontend | PASS | A streamed completion was complete and carried version 1's answer | `check.txt` line 3 |
| G4 a loaded version is served, newest READY first | **FAIL**, upstream #9108 | Version 2 loaded (HTTP 200, 7.15 s, READY versions 1 and 2) and Triton's own KServe stream sent 2 of 2 unversioned requests to version 2, but all 3 OpenAI-frontend requests after the load were answered by version 1 | `check.txt` line 4 |
| G5 rollback restores version 1 without initialising it again | PASS | The rollback load answered HTTP 200 and left only version 1 READY; version 1 kept its first instance (process 73); version 2's instance was finalised 5.01 s after the call; 3 of 3 requests on each API were answered by version 1 | `check.txt` line 5, `model-events.jsonl` lines 1, 5 and 6 |
| G6 streams in flight on version 2 at its unload | PASS (recorded) | 4 streams on version 2, each with its first chunk 0.001 s before the rollback call and 4.0 s of the stub's work left, all completed with version 2's whole answer 4.01 s after the call, after the load had returned | `check.txt` line 6 |
| G7 what re-initialises a serving version | PASS (recorded) | Each of two probes, alone between a control load and a cleanup load, made its `load` start a new instance of version 1: processes 396 and 470 | `check.txt` line 7, `model-events.jsonl` lines 7 to 16 |

The run exits non-zero because G4 failed (`check.txt` line 8).
The container did not restart during the check (`identity.txt` lines 2 and 9).

## Finding 1: through the OpenAI frontend, the newly loaded version is never served

After version 2 loaded and both versions were READY, Triton's KServe `generate_stream` sent requests that named no version to version 2, as Triton's version policy says it should (`check.txt` line 4, `after_load_kserve_unversioned`).
The same requests through the OpenAI frontend kept reaching version 1: 3 of 3 complete answers carried version 1's code (`after_load_openai`, `after_load_openai_outcomes`).
While version 2 was still loading, 17 of 17 frontend requests that ended before its `initialize` finished were answered by version 1 (`while_v2_loading_openai`), so version 1 served throughout the load.
This is the defect reported upstream as [triton-inference-server/server#9108](https://github.com/triton-inference-server/server/issues/9108): the OpenAI frontend and the Python API keep the version that answered the first request in a reused model handle.
The [Triton against vLLM](../2026-12-09-triton-vs-vllm/README.md) page reports the same behaviour after a reload on a GPU.

What it does not show: why the handle is kept, or whether a frontend restart would pick up version 2; only that a client of the OpenAI frontend sees no release.

## Finding 2: an unrelated file makes the next load start the serving version again

Triton reloads a READY version, instead of updating it in place, when the newest modification time under its version directory, or of any non-numeric entry of the model directory other than `config.pbtxt`, is newer than at its last load.
That is the rule in Triton core's `ModelLifeCycle::AsyncLoad` and `ModelTimestamp::IsModelVersionModified` (`src/model_repository_manager/` in [triton-inference-server/core](https://github.com/triton-inference-server/core), read on its main branch, not on the release branch of the pinned image).
G7 tested both halves of the rule, one at a time, after the rollback had left version 1 serving on process 73 (`check.txt` line 7).
Each probe was preceded by a control `load` with nothing changed, which started no instance in either probe (`control_load` empty), so the probe's own `load` differed from the one before it by the probe file only.
Each was followed by a cleanup `load` after its file was removed:

- an editor-style swap file, `.config.pbtxt.swp`, next to `config.pbtxt`, then `load`: a new instance of version 1 started, process 396 (`model-events.jsonl` lines 7 and 8); removing the file started none (`cleanup_load` empty);
- a new file, `1/probe.txt`, inside version 1's directory, then `load`: another new instance started, process 470 (lines 11 and 12); removing that file started a third, process 544 (lines 15 and 16).

Neither probe changed the model or its configuration.
That removing a file from the version directory is a trigger too fits the rule, since a removal updates the directory's own modification time, but that reading is inferred, not traced in the source.
In the first probe, process 73 was finalised only after process 396 had finished initialising (`model-events.jsonl` lines 8 to 10), so both instances existed for that time.
On a GPU with the vLLM backend each such instance is a vLLM engine, so a stray file in the model repository would ask the card for a second copy of the serving version's weights and KV cache; that cost is inferred from this mechanism, not measured.

G5 shows the converse: with nothing extra in the model directory at either load (`repository_artefacts_at_load` empty), the release and the rollback left version 1 on its first instance, process 73 (`check.txt` line 5).

What it does not show: whether the vLLM backend writes anything into its version directory on its own, which would make every load restart the serving engine; the stand-in's backend was made not to (see below).

## Finding 3: unloading version 2 did not cut the streams it was serving

The rollback load returned 0.001 s after it was called (`check.txt` line 6, `load_returned_s`), while 4 streams on version 2 were in flight.
The stub had 4.0 s of work left on each after its first chunk (`stub_work_left_after_first_chunk_s`), so each was due to stay open about 4 s past the call, more than the 2 s G6 requires (`--unload-overlap`).
All 4 completed, with version 2's whole answer, 4.01 s after the call, after the load had returned (`stream_end_minus_rollback_call_s`, `streams`, `stream_fates`).
Version 2's instance was finalised 5.01 s after the call (`v2_finalize_end_s`), 1.0 s after the last stream ended, and reported no request in flight when its finalize began (`model-events.jsonl` line 5).
In G7, a replaced instance was finalised 1.0 s after its successor finished initialising (`model-events.jsonl` lines 8 and 9), so the 1.0 s after the streams looks like the unload's own delay.
This matches Triton's [model-management guide](https://github.com/triton-inference-server/server/blob/main/docs/user_guide/model_management.md), which says Triton will allow in-flight requests to complete even if they are using a removed version of the model.

What it does not show: that the unload waits for streams of any length, how long it would wait, or what a vLLM engine does with its own queue when Triton finalises it; this is one run of four short streams on a stub.

## Harness defects found and fixed on the way

Earlier runs of the same check gave wrong answers for reasons in the check itself, fixed before this run:

- **G6 passed on nothing, and then could not see a cut.**
  Its streams went through the OpenAI frontend, which sent them to version 1, and ended before the rollback; it now opens them on version 2 by name and waits for their first chunk.
  It then required each stream to stay open after the load returned, so an unload that cut the streams at once, or a load that waited for them, would have read as `[no-measurement]`.
  It now decides from the stub's remaining work, before reading the outcome, whether a stream was caught, and records each one as cut, drained before the load returned, or finished after it.
  A stream that ended before the rollback call is never counted as caught.
- **G7's second probe was not isolated.**
  Between its two probe loads it both removed the first probe's file and wrote the second's, so the second reload had two candidate causes.
  Each probe now sits between a control load and a cleanup load, and requires version 1 to be serving before it.
- **G4 could blame Triton core for what it never observed.**
  A refused connection to the KServe port read as Triton routing to the wrong version, and a failure seen only through the OpenAI frontend was labelled `[triton]`; the first is now `[no-measurement]` and the second `[openai-frontend]`.
- **Python bytecode counted as a release.**
  The Python backend wrote `__pycache__` into version 1's directory, which by Finding 2's rule made every later load start version 1 again, so G5 counted the harness, not the rollback; the container now runs with `PYTHONDONTWRITEBYTECODE=1`, and G5 fails with `[harness]` if anything but the version files is in the model directory at a load.
- **The rollback parked version 2 inside the model directory**, as a non-numeric entry, which is Finding 2's other trigger; the study's own rollback did the same.
  Both now stage and park in directories of their own in the repository root, outside the model directory.

## What this does not show

- **Nothing about vLLM or a GPU.**
  The model is a Python stub that sleeps 2 s (version 1) and 5 s (version 2) to initialise (`model-events.jsonl` lines 1 to 4), so no time here is a model's load time and nothing here is a memory figure.
- **One run.**
  Every gate is a single observation.
- **The rollback study itself was not run.**
  It would have timed, on one A10G, how long live traffic sees wrong answers after a bad release under Triton's model control against a Kubernetes rollout.
  It is on hold, and the reason is Finding 1: the study's traffic reaches Triton through the OpenAI frontend, which never serves the bad version 2, so in the Triton arm the bad release would never be seen, the detector would never fire, and every trial would be void under its own rules.
  Reaching version 2 through Triton's KServe API instead would put the two arms on different protocols, a design change that has not been approved.

## Reproducing it

`hack/eks-serve/rollback-case/triton-control-check.sh [evidence directory]` needs Docker and the pinned image already pulled, and writes the four files above.
This run set `CPUSET=16-31`; without it the container is not pinned, and no gate depends on which CPUs it has.
The check's judgements are unit-tested in [`test_triton_control_check.py`](../../hack/eks-serve/rollback-case/test_triton_control_check.py), which runs in the repository's Python CI.
