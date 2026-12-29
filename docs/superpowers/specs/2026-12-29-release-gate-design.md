# Release gate: one CI job that releases, verifies and restores through gRPC

Date: 2026-12-29.
Issue: #966, part of #944; one evidence row for #965.
Scope: a client in `services/control-api`'s test source set, a kind run under `hack/model-release/`, one workflow job.
It builds on `2026-12-22-release-safety-design.md` and `2026-12-26-served-revision-check-design.md`; the service and the proto are not changed.

## Question

Can a CI job release a model candidate so that its exit code says exactly what was established, when the candidate is bad, the stream is cut, the API restarts, another release lands, or the job is cancelled?

## What exists

| Piece | State on dev |
|---|---|
| `CreateRelease`, `RollbackRelease` with expected UID and generation and an operation ID | done (#958) |
| `StreamRollout` that is READY only when every replica answers with the release | done (#959) |
| Pipeline tokens pinned to repository id and ref | done (#965) |
| `ReleaseCli`, one write and at most one stream per process, exit 0, 2 or 3 | done; it decides nothing |
| The rehearsal `grpc-rehearse-kind.sh` | calls create and rollback itself and reads the JSON with `jq` |

Missing: the decision.
Nothing turns the stream into a verdict, restores on a failure, or keeps a restored failure from reading as a pass.

## Decision

A client `ReleaseGate.kt` with a main of its own, beside `ReleaseCli`, with the decision in one function a test can drive.
The process holds a gRPC address, a token, a CA and the tenant's key, and nothing of Kubernetes.

1. **Baseline.** Stream generation 0 until READY, within the baseline budget.
   Keep its UID, its generation, and what each replica said it serves: address, revision and image.
   This proves the served check works with this key before anything is written.
2. **Release.** `CreateRelease` with the baseline's UID and generation and the operation ID `<run>-create`.
3. **Verdict.** Follow the answered UID and generation until the gate's own budget ends.
4. **Restore.** Only on FAIL or UNKNOWN: `RollbackRelease` with the release's UID and generation and the operation ID `<run>-rollback`, then follow the answer until READY.
   The restore is verified when that READY message's replicas say what the baseline's replicas said.
   The comparison is with the baseline's own evidence and not with the `previous` a write answered, which an admission webhook can rewrite.

A message counts only when its UID and target generation are the ones followed.
The last state is forgotten whenever a stream breaks, so a state seen before an outage is never the verdict.

| Verdict on the candidate | When |
|---|---|
| PASS | READY for the followed generation |
| FAIL | FAILED; or the budget ends on an open stream whose last state is PENDING, PROGRESSING, NOT_OBSERVED or SERVED_MISMATCH; or the create answered another address, or another image or revision than one that was asked |
| UNKNOWN | the budget ends on UNVERIFIED or with nothing seen since the stream was last opened; the stream ends normally after UNVERIFIED; the stream is refused with a code a retry cannot cure, FAILED_PRECONDITION included, which also means scaled to zero or being deleted |
| SUPERSEDED | the stream ends ABORTED or NOT_FOUND, or a message carries a generation above the one followed |

| Exit | Meaning |
|---|---|
| 0 | the candidate is served by every replica |
| 2 | the client could not run; nothing was sent |
| 3 | refused before the write: the baseline was not READY, or the first create attempt was refused; this job wrote nothing |
| 10 | the candidate FAILED, and the baseline is verified served again |
| 11 | SUPERSEDED: the object is no longer at this job's release; the job wrote nothing further |
| 12 | the candidate did not pass, and it is not established that the baseline is served: the restore was refused, not verified, or the outcome of a write is not known |
| 13 | the candidate's verdict is UNKNOWN, and the baseline is verified served again |
| 14 | cancelled; the last line says what was sent and what was answered |

Only one path returns 0, and it needs a READY message of the followed generation.

## Failure cases

| Case | Behaviour | Exit |
|---|---|---|
| Stream cut or lost (UNAVAILABLE, DEADLINE_EXCEEDED, UNKNOWN, INTERNAL, RESOURCE_EXHAUSTED, or a normal end without a final state) | open it again with the same UID and generation until the budget ends; the stream holds no client state | by verdict |
| API restart during a write | the same request with the same operation ID is sent again while the answer is one of the codes above | by verdict |
| A create that was never answered, after an attempt that may have landed | the outcome is not known, whatever the last refusal says, and the job cannot name the generation to restore | 12 |
| A write that answers ABORTED | sent again up to three times, because a status or label update between the read and the write also ends ABORTED; then the object is taken as moved | 11 |
| Another release between the failure and the rollback | the rollback names the candidate's UID and generation and ends ABORTED each time | 11 |
| Rollback refused otherwise, or its stream not READY in the budget, or its replicas say something else than the baseline's | reported with the code and the last state | 12 |
| Unknown verdict | a guarded restore is still sent, because an unproven candidate must not stay served; the exit says the verdict was unknown and never that it failed | 13 or 12 |
| Cancellation before the create is sent | nothing sent | 14 |
| Cancellation while the create is unanswered | nothing more is sent, because no generation is known to guard a rollback with; the line says the candidate may be written | 14 |
| Cancellation after the create answered and before a verdict | one guarded rollback is sent within 5 s and not followed; the line says whether it was answered | 14 |
| Cancellation during the restore | nothing more is sent | 14 |

The workflow job sets `cancel-in-progress: false`, so only a person cancels a release.

## Rejected alternatives

| Alternative | Why not |
|---|---|
| A shell loop over `ReleaseCli` and `jq` | the decision table would live in shell, where a lost stream and an empty file look the same; the cases above need a unit test each |
| A new server RPC that releases and restores | a job that dies still leaves the decision to someone; and the service was to stay unchanged in this round |
| No restore on UNKNOWN | an unproven candidate would keep serving after a red job |
| Restore without the precondition after ABORTED | it would revert someone else's release |
| Treat a budget that ends on UNVERIFIED, or on a broken stream, as FAIL | the report would claim a failure nobody saw |
| Verify the restore by the `previous` the create answered | the value comes from an annotation that admission can change; the baseline's replicas are independent of it |

## What would refute the claim

A run in which the gate exits 0 without a READY message of the candidate's generation, exits 10 or 13 without a READY message of the rollback's generation whose replicas say what the baseline's said, or sends a rollback after it saw the object superseded.

## Tests

`ReleaseGateTest` drives the gate against an in-process server scripted per case.
Each row of the two tables above has a case, and each guard has one mutation that was run and seen red; both are listed in "Evidence".
The kind run releases a passing candidate (exit 0) and one whose image cannot start (exit 10), from a process started with an empty environment and no kubeconfig.

## Limits

- The gate verifies what `StreamRollout` verifies and no more; it adds no traffic check of its own.
- Fields the create inherits from the deployment are not compared with anything, so admission that changes one of them is not seen by the gate.
- An object with no kept previous release refuses the rollback, and the exit is 12.
- A write refused ABORTED three times is reported as superseded although a busy object could in principle cause it.
- A cancelled job is not followed: exit 14 never says the baseline is served.
- A process killed with SIGKILL sends nothing and leaves the candidate; a later run's baseline step accepts it if it became READY.
- A token that expires ends the job with whichever code the step it interrupts has; an open stream is not cut by the expiry.
- No GitHub-issued token was used; the kind run's caller is a ServiceAccount token, as in the rehearsal.

## Review of this design

An independent reading on 2026-12-29 gave eleven findings, each checked against the code.
All were taken: the restore is compared with the baseline's evidence, ABORTED writes are retried, an unanswered create is exit 12 and not 3, a broken stream forgets the last state, FAILED_PRECONDITION on a stream is UNKNOWN, cancellation during an unanswered create sends nothing, and the limits on first releases, tokens and killed jobs were corrected.

## Evidence

Filled in after the runs.
