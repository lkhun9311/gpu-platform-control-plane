# Prove the revision a Triton replica was given

Date: 2026-12-28.
Issue: #1136, part of #1081.
It extends `2026-12-26-served-revision-check-design.md`, whose rules hold here unless this page says otherwise.

## Problem

`StreamRollout` answers `READY` only when every replica proves the released model and revision.
A Triton replica could be found wrong by its image or address and could never be found right.
Its revision was no part of a release either, so a release that named one failed and a rollback was refused.

## What a Triton replica exposes

| Witness | What it says |
|---|---|
| `/v1/models` of Triton's OpenAI frontend, read in the pinned image | the served name, a creation time and an owner; no address and no revision |
| the command line | the model repository's directory and the tokenizer's address; no revision |
| `model.json` in that repository | the address and the revision, which the vLLM backend passes to its engine as arguments |

`model.json` is an annotation of the Pod, mounted as one file by the downward API.
So the Pod's own object holds the exact bytes the engine was given, as a vLLM Pod's object holds its command line.
One thing differs: a command line cannot change on a living Pod, and an annotation can.
The mounted file does not follow such an edit, so an edited annotation shows something the engine never read.

## Decision

1. A release carries `spec.engine.triton.modelRevision` in the field it already has, `ReleaseSpec.model_revision`.
   No message, column or CRD field is added.
   `release-owned-fields` holds the field for the release API, as it holds vLLM's.
2. The control API reads the serving container's mounts and the annotations that are mounted as single files (`KubernetesEnginePods`).
   It needs no right it does not have.
3. An annotation counts only when the apiserver's note of its last writer (`metadata.managedFields`) is no younger than the Pod and is the creator's, which is the one note that holds the Pod's containers. Both times are whole seconds, so the time alone would miss an edit in the second of the creation.
4. `TritonRepository` reads the container by exactly the shape the operator renders and leaves everything else unread.
5. The comparison with the release is the one vLLM goes through, for a release and for a rollback alike.

`ServedEvidenceTest` has one case or more for each row and fails when a row has no case.

| Row | What is found | Result |
|---|---|---|
| T1 | `model.json` as the Pod was created with it, naming the released address and commit | match |
| T2 | `model.json` names another revision | mismatch |
| T3 | `model.json` names another address | mismatch |
| T4 | the container runs another image | mismatch |
| T5 | the model's directory, which is the served name, has another name | mismatch |
| T6 | the annotation behind `model.json` was written after the Pod was created, or nothing says when | `UNVERIFIED` |
| T7 | the file mounted as `model.json` is not an annotation of the Pod | `UNVERIFIED` |
| T8 | `model.json` names no revision | `UNVERIFIED` |
| T9 | `model.json` has a key the operator does not render, or one twice | `UNVERIFIED` |
| T10 | something else is mounted in the repository, such as a second version of the model | `UNVERIFIED` |
| T11 | the container runs another command or flag | `UNVERIFIED` |
| T12 | the engine does not list the model name, or does not answer | `UNVERIFIED` |
| T13 | the Pod is gone or was replaced | `UNVERIFIED` |

The answer names the replica and what is missing, for example `its model.json names no revision`.
A replica that only cannot prove itself has `differs` false, so nothing takes it out of the Service as a wrong one.

The operator's golden `internal/controller/testdata/triton-pod-template.golden.json` is what the control API's tests build their Pods from.
A change to the rendering therefore fails there and not first on a cluster.

## What it proves and what it does not

It proves that this Pod answers for the tenant's model name and that its engine was started from a file that names the released commit.

It does not prove:

- What is in the GPU's memory. vLLM has the same limit: a revision is what the process was told to load.
- That the hub or its cache gave the files of that commit. The backend resolves the commit and no digest of the weights is compared.
- The revision of the tokenizer. The frontend takes an address and no revision, and `model.json` pins none, so the chat template is the one the hub serves under the repository's default branch.
- Anything against somebody who may rewrite Pod objects. The check reads what the apiserver recorded and is no attestation.

A controller that later changes another part of the Pod's metadata under the creator's name moves the note's time, and the replica is then `UNVERIFIED` until it is replaced.
That errs to the safe side.

## Records already stored

Before this change a release on Triton recorded an empty revision and kept the engine's own in the recorded runtime.
No release could change it, so the runtime's revision is the one of the release and of the kept release beside it.
A record in that form is read so: a rollback works, a retry gets its answer and a revision changed since still refuses the rollback.
Nothing rewrites the record until the next release does.
An older control API next to a new one reads a new record as an outside edit and refuses the rollback.

## Rejected

**The desired spec, or the Deployment's template, as the witness.**
Either says what a Pod should be given and is right for a stale replica too.

**The annotation without asking when it was written.**
One `kubectl annotate` on an old Pod would make it prove the new release.

**The revision in the command line, an environment variable or the mount's path.**
All three cannot change on a living Pod.
Triton reads none of them, so each would repeat the operator's word beside the file that counts, and the changed template would restart every Triton engine at the upgrade.

**Asking the engine.**
Triton's model list has no such field, and a patched frontend would no longer be the measured image.

**Reading the file by `exec`, or a log line of the engine.**
`exec` is a right to run anything in a tenant's Pod.
A log can be rotated away and its wording is no interface.

**A sidecar that hashes the loaded files.**
It would prove more, and it reads the whole model again for every replica and changes every Pod.

## Rehearsal

`hack/triton-rollout-kind.sh` runs the cases with the real operator, gateway, control API and kubelet and a stub under Triton's image name:

| Check | Passes when |
|---|---|
| `release_ready` | the release's stream ends `READY` and every replica reports the released revision |
| `release_mismatch` | one replica was given another revision, and the stream says `SERVED_MISMATCH` and names it alone |
| `release_unverified` | an annotation was edited on a living Pod, and the stream says `UNVERIFIED` with that reason and never `READY` |
| `rollback` | the rollback's stream is held out by the wrong replica in the same way and is `READY` without it, on the first revision |

`hack/triton-rollout/judge.py` decides each from the recorded stream.
A stream that is missing, empty, cut short or without the replicas it should have is `no result`, which is never a pass: the run then exits 3, and 1 when a check failed.

It shows nothing about Triton, a model or a GPU, because the stub is not Triton.
A run with the real engine is a separate step with its own price and approval.

## Evidence

Red on the base (`origin/dev` at `0221c2413`): a release that named a Triton revision answered `INTERNAL`, and a Triton replica was never told from a wrong one by its revision.

Each rule was then taken away by hand, one at a time, and a test went red for each:

| Suite | Rules taken away |
|---|---|
| `TritonReleaseTest` | the revision written into the Triton block; read from it; an old record's release, kept release, operation, kept release in the history and standing name read with their revision; the revision compared; a missing revision refused |
| `KubernetesAdaptersTest` | an annotation edited after the Pod was created, in the same second by somebody else, or with no known writer, refused; only a file mounted by itself read |
| `TritonRepositoryTest` and `ServedEvidenceTest` | Triton's own reading; a doubtful file refused; the command, the program and every flag known; nothing else in or above the repository; every key known and given once; no second value; `config.pbtxt`, the tokenizer and the served name compared |
| `internal/webhook/v1`, release owned fields | the admission rule on `spec.engine.triton.modelRevision` |
| `hack/triton-rollout/mutate.py` | 25 rules of the judgement, run by `hack/python-ci.sh` |

A test in `internal/controller` asks a real apiserver for the order of the two times that rule 3 rests on.
The kind rehearsal ran once on 2026-12-28 at 2f700c1da and passed all four checks, beside the six of the rollout that were there before.
The wrong replica and the edited one were each named alone, and the rollback was `READY` on the first revision once the wrong replica was gone.
A run before it, at 5177056a5, stopped at the wrong replica because the script gave that Pod a drain longer than its grace, so it says nothing about the check.
The rule for an edit in the second of the creation came after the run and is covered by the control API's tests only.
