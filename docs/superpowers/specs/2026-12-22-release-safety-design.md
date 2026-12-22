# Release safety: intent across calls, ownership, and an audit trail

Date: 2026-12-22.
Issues: #958, #960, #962, all part of #944.
Scope: `ModelReleaseService` in `services/control-api`, and its kind rehearsal under `hack/model-release/`.
It builds on `2026-12-16-grpc-model-release-design.md`; the Go controller and the CRD are not changed.

## Expected release and operation IDs (#958)

**Invariant.**
A write that names the release it was decided on is applied only on that release, and a write that carries an operation
ID is applied at most once, whatever is retried, restarted or run beside it.

**The precondition is the object's UID and generation**, the two values `Release` and every `RolloutStatus` carry.
Every spec write raises the generation, so a release made meanwhile, by this API or by anything else, makes the pair
stale, and the call ends `ABORTED` with nothing written.
`CreateReleaseRequest` gains `expected_uid` and `expected_generation`, both or neither; `RollbackReleaseRequest` already
has `uid` and `generation`, which keep their numbers and their meaning.

**The operation record is an annotation in the same Kubernetes write.**
`platform.lkhun9311.github.io/release-operations` holds the last operations written to the object: the ID, a SHA-256
of the request and its caller, and the result.

| Alternative | Why not |
|---|---|
| A Postgres table, pending row first | a crash between the row and the Kubernetes write leaves a row that says nothing about the object, so a retry still has to read the object to learn whether the first attempt landed; it also stops releases when Postgres is down |
| A Postgres table, row after the write | a crash between the two applies the release and forgets its ID, which is the defect itself |
| The operation ID in the existing release annotation only | the next release overwrites it, so a retry that comes after one gets `ABORTED` and not its first result |

**Crash points.**
There is no point between the record and the write, because they are one update: before it neither exists, after it both
do.
A caller that lost the answer sends the same request again, and the object says which of the two it was.
A control API restart changes nothing, because the process holds no part of the record.

**Two replicas with the same operation ID.**
Both read the object, both send an update conditional on the version read, and the apiserver accepts one.
The other is refused with a conflict, reads the object once more, finds the operation, and returns the first result.

**Retention.**
The last 16 operations are kept, in at most 32 KiB, and in no more than the object's other annotations leave of the
256 KiB the apiserver allows them together.
What does not fit is dropped oldest first, down to nothing: the history is there for the release and never a reason to
refuse one, with an operation ID or without.
There is no clock in it.
Forgetting an ID must not allow a second write, so **an operation ID requires the expected release**: a retry whose ID
was forgotten is then stale by its own precondition and ends `ABORTED`.
The caller learns nothing false from that `ABORTED`: it reads the object, as it would after any lost answer.
When the operation just written is itself dropped, `Release` answers with an empty `operation_id`.
A deleted object takes its record with it, and the UID in the precondition refuses the retry on its successor.

**The same ID with a different request** is `INVALID_ARGUMENT`.
It is not `ALREADY_EXISTS`, which this API answers when the spec already serves the release and which a pipeline may
read as success.
The caller's account is part of the request's hash, so one caller is never given another's result.

**What the record can and cannot hold.**
It is part of the update that makes the generation, so it cannot name that generation.
Admission runs after the record is written, and the apiserver raises the generation only if the spec that comes out
differs from the stored one: a tag resolved to the digest already there changes the annotations and nothing else.
The record therefore holds what is certain, the generation the write was conditional on (N) and the fields it changed.

**A retry is answered with success only from what is seen on the object**, by this table and nothing else:

| The live generation | The fields the operation changed | Answer |
|---|---|---|
| N | any | success at N: the update was accepted and changed no spec |
| N+1 | all hold the value it sent | success at N+1 |
| N+1 | any does not | outcome unknown, `ABORTED` |
| past N+1 | any | outcome unknown, `ABORTED` |
| any, and a later write by this API stored the answer | | the stored answer, which that write took from this table |

The release in the answer is read from the spec at that generation, not from the record, so a success always says what
that generation holds: an image that admission pinned is reported pinned, under the release ID the caller sent.
The first answer is taken from the same table, applied to the object the apiserver returned.
When that says unknown, as for an image-only release that admission rewrote, the caller still gets the returned object,
which is certain, with an empty `operation_id` because a retry will not be answered.

The `ABORTED` message says that the outcome is unknown and names the command that reads the object.
**The rule is strict on purpose:** an outside edit of an unrelated field, such as a replica count, moves the generation
past N+1 and makes the retry unknown, although the release is still there.
Every looser rule tried here gave a success that some edit could make false.

One thing the object cannot show is who made N+1.
If admission turned the release into no change, and somebody then set exactly the values it had sent past admission, the
retry answers N+1 where the first answer was N.
The answer is still true of that generation, which holds the release that was asked for.

**What else a write could be assumed to do, and does not have to.**
A status or annotation write by anyone moves the resourceVersion and not the generation, and changes no answer.
An admission policy that drops the record leaves an empty echo and a retry that ends `ABORTED`.
A release that changed nothing and could not be remembered either is evaluated again on its retry, at the same
generation: the invariant is at most one change of the spec, and the first attempt made none.

| Alternative | Why not |
|---|---|
| Predict N+1 | wrong whenever admission leaves the spec as it was, and the caller then follows a rollout that never comes |
| Correct the record with a second update | another crash point, and an update that admission may rewrite again |
| A dry run first, to see what admission makes of it | a second pass through every webhook, whose answer the real update need not repeat |

**A caller that omits both** gets what it got before: the write is guarded against a change during the call and not
against one before it.
Requiring the fields would break every existing caller on a field it does not know; the audit record of #962 says which
calls carried a precondition.
`Release` echoes `operation_id` when the operation is remembered.
A server that predates the fields ignores them and echoes nothing either, so an empty echo always means "a retry will
not be recognised", and on a server not known to have the fields also "the expected release was not looked at".

### Evidence for #958

The tests ran first against a server that has the new wire fields and ignores them, which is what the base branch does
with a field it does not know: 9 of the 12 `ReleaseIntentTest` cases failed on their assertions.
The three that passed pin what already held: a rollback naming a stale UID and generation is `ABORTED` on the base too,
a release on the expected generation is written, and an operation on a copied object is not replayed.
So the delayed rollback of the issue is an existing behaviour here, shown by its mutation, and the delayed release is
the defect.

| Mutation | Red test |
|---|---|
| `create` skips the expected release | `aDelayedReleaseAfterANewerOneIsAborted` and three more |
| `rollback` skips it | `aDelayedRollbackAfterANewerReleaseIsAborted` |
| the operation is never looked up, or not written with the release | `aRetryAfterARestartWritesOnceAndReturnsTheFirstResult` and more |
| no lookup after a conflict | `theSameOperationOnTwoReplicasAtOnceWritesOnce` |
| a different request under the ID is replayed, or the caller is left out of the hash | `theSameOperationIdWithADifferentRequestIsRefused` |
| an operation ID needs no precondition | `anIncompleteIntentIsInvalid` |
| a copied list is left in place | `anOperationCopiedFromAnotherObjectIsNotReplayed` |
| 15 operations kept | `aRetryWhoseIdWasForgottenIsAbortedAndNotAppliedAgain` |
| no byte bound | `theRememberedOperationsStayBoundedInBytes`, `anOperationTooLongToRememberIsWrittenAndItsRetryIsAborted` |
| the other annotations are not counted, or counted in characters, or one byte too many is allowed | `theHistoryGivesWayToOtherAnnotationsAtTheApiserversLimit` |
| the newest operation is dropped first | `theOldestOperationsGiveWayFirstAndAnyReleaseIsStillWritten` |
| an operation of another object is replayed | `anOperationRestoredOntoASuccessorIsAborted` |
| the first answer is built from the object | `aRetryAnswersAsTheFirstCallDidWhenAdmissionRewroteTheImage` |
| the generation is predicted as N+1, or a no-op is not told from a change | `aReleaseAdmissionTurnedIntoNoChangeAnswersTheGenerationThatStands` |
| an unknown generation is answered as N+1, one matching field is enough, or a generation past N+1 is accepted | `noRetryEverReportsAReleaseTheObjectDidNotHold` |
| the release is answered from the record and not from the spec | `noRetryEverReportsAReleaseTheObjectDidNotHold` |
| a later release does not store the generation | `aReleaseThatChangedNothingKeepsItsGenerationThroughLaterReleases` |
| a missing rollback target reads as none | `aRetryOnAnEditedRecordIsAborted` |

On kind, `hack/model-release/grpc-runs/20261222052636-28273-tenant/`: a release naming a generation the object had left was `ABORTED`; an
operation retried after the API's JVM was killed with SIGKILL returned the first answer byte for byte at the same
generation; the same ID with another storage URI was `INVALID_ARGUMENT`; and one operation sent six times at once to two
API Pods gave six equal answers and one new generation.
In the step that kills the API as soon as the write is seen, the caller had already been answered
(`killed_call_had_been_answered`), so that run does not show a lost answer.
It ran at commit `cbb2adaa4`, before the later review fixes to the replay rules, the annotation budget and the
generation, which the unit tests cover.
