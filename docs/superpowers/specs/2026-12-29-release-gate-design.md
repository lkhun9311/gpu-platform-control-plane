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
   The restore is verified when that READY message's replicas say what the baseline's replicas said, and the release the rollback answered is the `previous` the create answered.
   The first comparison is with the baseline's own evidence, because an admission webhook can rewrite the kept release.
   The second covers an engine that does not report its address, for which the first compares only revision and image.

A message counts only when its UID and target generation are the ones followed.
The end of a budget is judged by one read made at that moment, bounded by the call deadline, and never by what an earlier stream showed.
So a state seen before an outage is never the verdict, and a release that is READY at that last read passes although the budget has just ended.

| Verdict on the candidate | When |
|---|---|
| PASS | READY for the followed generation |
| FAIL | FAILED; or the read at the end of the budget says PENDING, PROGRESSING, NOT_OBSERVED or SERVED_MISMATCH; or the create answered another address, or another image or revision than one that was asked |
| UNKNOWN | the read at the end of the budget says UNVERIFIED or gets no answer; the stream ends normally after UNVERIFIED; the stream is refused with a code a retry cannot cure, FAILED_PRECONDITION included, which also means scaled to zero or being deleted |
| SUPERSEDED | the stream ends ABORTED or NOT_FOUND, or a message carries a generation above the one followed |

| Exit | Meaning |
|---|---|
| 0 | the candidate is served by every replica |
| 2 | the client could not run: a missing setting, an unreadable CA file, a budget outside 1 s to 24 h, or a run name whose rollback operation ID the service would refuse; nothing was sent |
| 3 | this job wrote nothing: the baseline was not READY, the first create attempt was refused, or the create was answered at the baseline's own generation, which the service does when admission turned the release back into what was served; nothing is rolled back, because a rollback there would revert the release from before the job |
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
| Cancellation before the create is sent | nothing sent; the gate asks for the cancellation once more right before the create, where nothing else would wait for it | 14 |
| Cancellation after the create was sent and before it answered a release | nothing more is sent, because no generation is known to guard a rollback with; the line says the candidate may be written, also when the last answer was a refusal | 14 |
| Cancellation after the create answered and before a verdict | one guarded rollback is sent within 5 s and not followed; the line says written, refused, or not answered, and not answered does not say it was not written | 14 |
| Cancellation during the restore | nothing more is sent | 14 |
| Cancellation that arrives as the gate reaches its end | the gate's own outcome stands, so a superseded object gets no rollback | by outcome |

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
- A verdict can come up to one call deadline after the budget, because the last read is made when the budget ends.
- For an engine that does not report its address, a kept release rewritten by admission before the create answered, with the same revision and image, would be restored and reported as the baseline.
- Fields the create inherits from the deployment are not compared with anything, so admission that changes one of them is not seen by the gate.
- An object with no kept previous release refuses the rollback, and the exit is 12.
- A write refused ABORTED three times is reported as superseded although a busy object could in principle cause it.
- A cancelled job is not followed: exit 14 never says the baseline is served.
- The gate prints as it goes, so a reader of its output that stops reading stops the gate, and no budget ends that wait.
- A baseline stream that is still open when its budget ends is read once more without the UID it had pinned, so an object created anew and READY at that moment is taken as the baseline.
- A process killed with SIGKILL sends nothing and leaves the candidate; a later run's baseline step accepts it if it became READY.
- A token that expires ends the job with whichever code the step it interrupts has; an open stream is not cut by the expiry.
- No GitHub-issued token was used; the kind run's caller is a ServiceAccount token, as in the rehearsal.

## Review of this design

An independent reading on 2026-12-29 gave eleven findings, each checked against the code.
All were taken: the restore is compared with the baseline's evidence, ABORTED writes are retried, an unanswered create is exit 12 and not 3, a broken stream forgets the last state, FAILED_PRECONDITION on a stream is UNKNOWN, cancellation during an unanswered create sends nothing, and the limits on first releases, tokens and killed jobs were corrected.

A second independent reading, of the committed code, gave fifteen findings.
Taken: the run name's length, a cancellation that arrives as the gate ends, the wording of an unanswered cancellation rollback, the second restore comparison, start-up errors that are now exit 2, and seven faults in the kind checks, among them a field-manager read that could never pass and a gate left running when the run is interrupted.
Not taken: judging the end of a budget by the last message of an open stream instead of a fresh read, because a connection that stays open and delivers nothing would then decide the verdict; the rule and its cost are now written above.
One finding is about a line of the rehearsal that this change did not write and is left as it is.

A third reading, of the corrected code and of this section against the recorded files, gave thirteen findings.
Taken: a create that wrote nothing is no longer rolled back, the cancellation is asked for right before the create, the kind checks now need a failure message from the candidate's own stream and equal replica evidence before and after, the workflow uploads only its own run's record, and the claims below were narrowed to what the files show.
Not taken, and written under "Limits": a blocked reader of the output, and the baseline's last read.
Left for later: the rehearsal's shared cluster reads have no request timeout, and teardown stops the port-forward before it signals a gate that is still running.

## Evidence

All of it was produced on 2026-12-29.

### Unit tests

`./gradlew test --tests '*ReleaseGateTest'` in `services/control-api`: 39 tests, 0 failed, 0 skipped.
Against a gate that returned a fixed outcome, the first 27 of them all failed on their assertions.
The twelve added after the two readings of the code were written with their fix, so each is shown red by its mutation below and not by a run before the fix.
The test reports and the mutation logs are not committed; the counts here were read from them.

| Row of the tables above | Test |
|---|---|
| PASS, with the guarded create and the followed UID | `aCandidateEveryReplicaServesPasses` |
| FAILED, restored, exit 10 | `aFailedCandidateIsRestoredAndStillFailsTheJob` |
| Not served at the end of the budget | `aReplicaThatStillServesSomethingElseAtTheBudgetFailsTheCandidate` |
| READY at the last read | `aCandidateServedAtTheLastReadPasses` |
| UNKNOWN: UNVERIFIED at the budget, UNVERIFIED end, FAILED_PRECONDITION | `aCandidateNothingCouldVerifyIsUnknownAndNeverFailedOrPassed`, `aStreamThatEndsUnverifiedIsUnknownAtOnce`, `aStreamRefusedAsFailedPreconditionIsUnknown` |
| A cut stream, and a state from before an outage | `aCutStreamIsOpenedAgainForTheSameRelease`, `aStateSeenBeforeAnOutageIsNotTheVerdict`, `aMismatchTheLastReadCannotConfirmIsUnknown` |
| A write retried after a restart, and one never answered | `aCreateWhoseAnswerWasLostIsSentAgainUnderTheSameOperation`, `aCreateThatMayHaveLandedAndIsThenRefusedIsNotReportedAsUnwritten` |
| Nothing written | `aCreateRefusedOutrightWroteNothing`, `aBaselineThatCannotBeVerifiedWritesNothing`, `aCreateThatWroteNothingIsNeverRolledBack`, `aRunNameWhoseRollbackWouldBeRefusedIsRefusedBeforeAnythingIsSent` |
| The exit codes as numbers | `theExitCodesAreTheDocumentedNumbers` |
| SUPERSEDED on the stream and on either write | `aReleaseSomeoneElseMadeMeanwhileIsNeverRolledBack`, `aMessageOfANewerGenerationIsSupersededAndNotRolledBack`, `anObjectThatIsGoneIsSuperseded`, `aCreateAbortedEveryTimeIsSuperseded`, `aRollbackTheObjectHasMovedPastIsSuperseded`, `aRollbackAbortedOnceIsSentAgain` |
| Restore not verified | `aRefusedRollbackIsNotARestore`, `aRestoreThatIsNotServedInItsBudgetIsNotARestore`, `aRestoreToSomethingTheBaselineDidNotServeIsNotARestore`, `aRestoreToAKeptReleaseThatWasRewrittenIsNotARestore`, `aRollbackThatWroteAnotherReleaseThanTheCreateKeptIsNotARestore`, `aRestoreOnAnotherImageIsNotARestore` |
| A message of another generation or object, and another answered address | `aReadyOfAnotherGenerationOrObjectDoesNotPass`, `aCreateThatAnswersAnotherAddressFailsTheCandidate` |
| Cancellation | `cancelledBeforeTheCreateSendsNothing`, `cancelledAsTheCreateIsAboutToBeSentSendsNothing`, `cancelledWhileTheCreateIsUnansweredSendsNoRollback`, `cancelledWhileFollowingSendsOneGuardedRollback`, `cancelledDuringTheRestoreSendsNothingMore`, `cancelledAsTheObjectIsSupersededSendsNoRollback`, `aCancellationRollbackThatIsNotAnsweredIsNotCalledRefused`, `aTerminatedProcessExitsAsCancelled` (a real process and a real signal) |

No test covers a create that answers another image or revision than the one asked, or a rollback whose answer was lost and sent again.
The budget cases show which answer decides and not at what moment the last read is made.

### Mutations

Each was applied alone to `ReleaseGate.kt`, the tests of that version were run, and the file was restored.
The first eleven were run on the first version of the gate, the next six on the second and the last two on the final one; the lines they change are the same in the final one.
Nineteen guards were mutated, which is not every line of the gate.

| Mutation | Tests that turned red |
|---|---|
| A restored failure exits 0 (the issue's mutation) | 5, among them `aFailedCandidateIsRestoredAndStillFailsTheJob` |
| The restore is not compared with the baseline's replicas | `aRestoreToSomethingTheBaselineDidNotServeIsNotARestore` |
| A message of another generation or object counts | `aReadyOfAnotherGenerationOrObjectDoesNotPass` |
| A superseded release is rolled back | `aMessageOfANewerGenerationIsSupersededAndNotRolledBack`, `aReleaseSomeoneElseMadeMeanwhileIsNeverRolledBack` |
| UNVERIFIED at the budget is a failure | `aCandidateNothingCouldVerifyIsUnknownAndNeverFailedOrPassed` |
| An unanswered create is reported as unwritten | `aCreateThatMayHaveLandedAndIsThenRefusedIsNotReportedAsUnwritten` |
| An ABORTED write is not sent again | 3, among them `aRollbackAbortedOnceIsSentAgain` |
| Cancellation forgets that the create was sent | `cancelledWhileTheCreateIsUnansweredSendsNoRollback` |
| FAILED_PRECONDITION on a stream is superseded | `aStreamRefusedAsFailedPreconditionIsUnknown` |
| The answered address is not compared | `aCreateThatAnswersAnotherAddressFailsTheCandidate` |
| The signal hook does not set the exit code | `aTerminatedProcessExitsAsCancelled` |
| The run name is not checked | `aRunNameWhoseRollbackWouldBeRefusedIsRefusedBeforeAnythingIsSent` |
| The rollback's answer is not compared with the kept release | `aRollbackThatWroteAnotherReleaseThanTheCreateKeptIsNotARestore` |
| A cancellation overrides a gate that had finished | `cancelledAsTheObjectIsSupersededSendsNoRollback` |
| An unanswered cancellation rollback is called refused | `aCancellationRollbackThatIsNotAnsweredIsNotCalledRefused` |
| The image is left out of the compared evidence | `aRestoreOnAnotherImageIsNotARestore` |
| An unanswered last read is a failure | `aMismatchTheLastReadCannotConfirmIsUnknown`, `aStateSeenBeforeAnOutageIsNotTheVerdict` |
| A create that wrote nothing is rolled back | `aCreateThatWroteNothingIsNeverRolledBack` |
| The create is sent after a cancellation | `cancelledAsTheCreateIsAboutToBeSentSendsNothing` |

The row for #965 is in `2026-12-23-grpc-identity-design.md`.

### Kind run

`STEPS=gate REHEARSE_CLUSTER=relci bash hack/model-release/grpc-rehearse-kind.sh`, on a cluster of its own that was deleted at the end.
The record is `hack/model-release/grpc-runs/20261229113523-14554-gate/`, of commit `31caaefd4`, which has the final gate and the final checks.

| Leg | Result | Raw |
|---|---|---|
| Candidate r2, served by both replicas | exit 0; READY at generation 2 after 8 messages; no rollback | `gate-pass.jsonl` |
| Candidate r3 on an image that cannot be pulled | exit 10; one NOT_OBSERVED and two PROGRESSING messages and no READY, with the gate's own line that it was PROGRESSING when the 90 s budget ended; rollback of generation 3 written as generation 4; READY there with both replicas naming r2 with the image and image ID they had at the baseline | `gate-fail.jsonl` |
| The failure seen without the gate | one Pod of the candidate in `ErrImagePull` | `gate-fail-candidate-pods.json` |
| The server's own record | three applied writes by the caller `t-admin`, each under its operation ID and expected generation 1, 2 and 3; the file leaves out the caller's full identity and the expected UID | `gate-audit.jsonl` |
| Field managers | the two kubectl field managers are dated before the gate started, and the API's client after; this is who owns fields at the end and not a history of writes | `gate-managed-fields.json` |

That the gate cannot write with kubectl rests on how it is started, with an empty environment, as `commands.txt` shows.

`images.json` has the image IDs of the API, the operator and the gateway, and each READY message has the image ID of every engine Pod.
The model is a stub profile, so nothing here is a claim about a GPU or a real engine.

Two earlier runs are kept beside it.
`20261229105248-7665-gate`, of commit `ad5d29202`, passed both legs and then failed at its last check, which read the field managers with a command that leaves them out; its dump of the cluster's state is not kept.
`20261229110037-1289-gate`, of commit `378919481`, passed with the same exit codes and generations, before the last two guards and the stricter checks were added.
The workflow job `grpc-gate` in `model-release.yml` runs the same script with the default cluster name and a lower memory floor, and has not been run on a hosted runner.
