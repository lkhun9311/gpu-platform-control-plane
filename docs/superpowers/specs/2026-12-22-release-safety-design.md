# Release safety: intent across calls, ownership, and an audit trail

Date: 2026-12-22.
Issues: #958, #960, #961, #962, all part of #944.
Scope: `ModelReleaseService` in `services/control-api`, and its kind rehearsal under `hack/model-release/`.
It builds on `2026-12-16-grpc-model-release-design.md`; the Go controller and the CRD are not changed.

## Expected release and operation IDs (#958)

**Invariant.**
A write that names the release it was decided on is applied only on that release, and a write that carries an operation
ID is applied at most once, whatever is retried, restarted or run beside it, as long as nobody takes its record off the
object.

**The precondition is the object's UID and generation**, the two values `Release` and every `RolloutStatus` carry.
Every spec write raises the generation, so a release made meanwhile, by this API or by anything else, makes the pair
stale, and the call ends `ABORTED` with nothing written.
`CreateReleaseRequest` gains `expected_uid` and `expected_generation`, both or neither; `RollbackReleaseRequest` already
has `uid` and `generation`, which keep their numbers and their meaning.

**The operation record is an annotation in the same Kubernetes write.**
`platform.lkhun9311.github.io/release-operations` holds the operations written to the object: the ID, a SHA-256 of the
request and its caller, and the result.
It carries the object's UID itself, so a copied object does not replay the original's operations, and a webhook that
takes one of the other annotations away does not take the memory with it.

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

**Retention: a caller that sends an operation ID asked for at most once, so for it that wins over availability.**
A retry carries the generation N its operation was decided on.
Once the object is past N the precondition refuses the retry without any record.
While the object is still at N only the record stands in the way, because admission can turn a release into no change
and let the same release through later.

| An operation decided at | May be forgotten | Because |
|---|---|---|
| a generation below the live one | yes, the oldest first | its retry is stale and ends `ABORTED` |
| the live generation | never | its retry would pass the precondition and be written again |

At most 16 operations are kept, in at most 32 KiB, and in what the object's other annotations leave of the 256 KiB the
apiserver allows them together, less 16 KiB kept free for what admission adds afterwards.
When the needed ones do not fit, they keep their ID and lose their result, so a retry ends `ABORTED` as unknown.
There is no clock in it.

**A request whose operation cannot be remembered is refused with nothing written**, `FAILED_PRECONDITION`: before the
update is sent, or by the apiserver when admission then added more than the 16 KiB.
It is not `RESOURCE_EXHAUSTED`, which clients retry after a pause: waiting frees nothing here, and only a state change
does, a generation that moves or annotations that are removed.
Sixteen operations that admission all turned into no change bring an object there; a release without an ID, or any edit
of the spec, ends it.

**A request without an operation ID is not refused for the history.**
It drops whatever is not needed, and when admission added more than the 16 KiB and the apiserver refused the update for
its annotations, it is sent once more with the IDs of the needed operations alone.
That refusal is definite, so sending again cannot apply it twice.
What stays, at most 16 IDs in less than 6 KiB, is refused by the apiserver only where other annotations already leave less
than that, and there the earlier promise is kept over the new release, which ends `FAILED_PRECONDITION`.

**The one limit: a webhook that strips the record removes the guarantee.**
If it also undid the spec change, the object is what it was before the call, and a retry is evaluated anew.
The first answer is the only place that can see it, and says so with an empty `operation_id`; a caller that lost that
answer cannot know.
Nothing on the object can prove it, and a dry run before the write would only show what admission did that time.
The same holds for anybody else who edits the annotation.

A deleted object takes its record with it, and the UID in the precondition refuses the retry on its successor.

**The same ID with a different request** is `INVALID_ARGUMENT`.
It is not `ALREADY_EXISTS`, which this API answers when the spec already serves the release and which a pipeline may
read as success.
The caller's account is part of the request's hash, so one caller is never given another's result.

**What the record can and cannot hold.**
It is part of the update that makes the generation, so it cannot name that generation.
Admission runs after the record is written, and the apiserver raises the generation only if the spec that comes out
differs from the stored one: a tag resolved to the digest already there changes the annotations and nothing else.
The record therefore holds what is certain, the generation the write was conditional on (N) and a SHA-256 of the whole
spec it sent.

**A retry is answered with success only where the object proves it**, by this table and nothing else:

| The live generation | The live spec | Answer | Why |
|---|---|---|---|
| N | any | success at N, naming the release that was serving before | the update was accepted and changed no spec, and nothing changed it since, or the generation would have moved |
| N+1 | the whole spec that was sent, and the object records it under the name that was sent | success at N+1 | the generation holds what the operation asked for, whoever stored it |
| N+1 | anything else | outcome unknown, `ABORTED` | admission or a later edit made the difference, and the object does not say which |
| past N+1 | any | outcome unknown, `ABORTED` | the generation this write could have made is gone |
| N or N+1, and another rollback target is kept than the one written | any | outcome unknown, `ABORTED` | the answer would name a rollback that is refused |
| any, and a later write by this API stored the answer | any | the stored answer | that write took it from this table, and a generation's content does not change |

The release in the answer is read from the live object, not from the record.
A release that changed nothing did not rename what serves, so a model goes on under the name it was released by.
For that the `release` annotation also notes the generation the call found and a digest of the release that served
there, and repeats its name only where the rollback target does not hold it already.
A name is used only when the digest matches it and the live spec, and the model is never read from an annotation.
The note is about a hundred bytes and is for the answers alone, so it is left out where a release or the history needs
the room.
The first answer is taken from the same table, applied to the object the apiserver returned.
When that says unknown, the caller still gets the returned object, which is certain, with an empty `operation_id`
because a retry will not be answered.
**Where a webhook changes what this API sends, such as a pinned image, that is every release**: each is answered once,
and its retry is `ABORTED`.

The second row has one case in which this write did not make the generation: admission turned it into no change, and
somebody then stored exactly the spec it had sent, every field of it.
It is undecidable, because the two histories leave the same object, and it is harmless: the generation holds precisely
the deployment that was asked for, so a caller that follows it follows its own request.
The first answer said N and the retry says N+1, and each was true when it was given.

An unknown outcome is refused by the record itself and not only by the precondition, which at generation N still matches
and would let the operation be written a second time.
The `ABORTED` message says that the outcome is unknown and names the command that reads the object.
**The rule is strict on purpose:** an outside edit of an unrelated field, such as a replica count, makes the retry
unknown, although the release is still there.
Comparing only the fields the operation changed was tried, and an edit that contained them and changed the model as well
was reported as the release.

**What else a write could be assumed to do, and does not have to.**
A status or annotation write by anyone moves the resourceVersion and not the generation, and changes no answer.
An admission policy that drops the record of a release that changed the spec leaves an empty echo and a retry that ends
`ABORTED`; the limit under retention is the case where it changed nothing.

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

**What a webhook can do to one write** is enumerated once, in `everyAnswerDescribesTheObjectWhateverAdmissionDidToTheWrite`:
each of the three annotations kept, dropped, or rewritten in its name or its models, with the spec kept, put back or changed, for a release and a
rollback, with and without an ID.
Every answer names the release, model and generation the object holds, and no operation is written twice unless its own
record was dropped or rewritten.

### Evidence for #958

The tests ran first against a server that has the new wire fields and ignores them, which is what the base branch does
with a field it does not know.
That run held 14 tests, the 12 `ReleaseIntentTest` cases of that time and 2 contract tests, and 9 failed, all of them
`ReleaseIntentTest` cases.
Six got a success or a result that the test does not accept.
In the other three (a retry after a restart, a retried rollback, and one operation on two replicas) the server refused a
call with a status, and the test failed because it expects that call to succeed.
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
| no byte bound | `theRememberedOperationsStayBoundedInBytes`, `anOperationTooLongToRememberIsRefusedAndTheReleaseWithoutAnIdIsNot` |
| an operation at the live generation is forgotten, or a request that cannot be remembered is written | `anOperationAtTheLiveGenerationIsNeverForgotten`, `noOperationIsEverWrittenTwice` |
| a needed operation is dropped where its result does not fit | `anOperationAtTheLiveGenerationIsKnownWhenItsResultNoLongerFits` |
| no room is left for admission, or the update is not sent again without the history | `aReleaseIsNotRefusedForTheHistoryWhenAWebhookAddsAnAnnotation` |
| the second update is sent without the namespace check, or without the needed operations | `anUpdateIsNotSentAgainForATenantThatLostTheNamespace`, `anUpdateSentAgainKeepsTheOperationsThatAreStillNeeded` |
| the other annotations are not counted, or counted in characters, or one byte too many is allowed | `anOperationIsWrittenOnlyWhereItsRecordFitsBesideOtherAnnotations` |
| the newest operation is dropped first | `theOldestOperationsGiveWayFirstAndAnyReleaseIsStillWritten` |
| an operation of another object is replayed | `anOperationRestoredOntoASuccessorIsAborted` |
| the first answer never comes from the record, or ignores that a retry will not be answered | `aRetryAfterARestartWritesOnceAndReturnsTheFirstResult`, `aReleaseAdmissionRewroteInPartIsAnsweredOnceAndItsRetryIsAborted` |
| the generation is predicted as N+1, or a no-op is not told from a change | `aReleaseAdmissionTurnedIntoNoChangeAnswersTheGenerationThatStands` |
| N+1 is answered whatever it holds, or for the release fields alone, or a generation past N+1 is | `noRetryEverReportsAReleaseTheObjectDidNotHold`, `aRetryDoesNotReportAnEditThatAlsoChangedAnotherField` |
| the release is answered from the record and not from the spec | `noRetryEverReportsAReleaseTheObjectDidNotHold` |
| a rollback target that admission dropped is reported | `aRollbackTargetAdmissionDroppedIsNotReported` |
| the history is read only beside the `release` annotation, or without its own UID | `everyAnswerDescribesTheObjectWhateverAdmissionDidToTheWrite`, `anOperationRestoredOntoASuccessorIsAborted` |
| a release that changed nothing is named as it was sent, or the object's own name for it is not compared | `everyAnswerDescribesTheObjectWhateverAdmissionDidToTheWrite` |
| the note of what served repeats a name, or is kept where there is no room | `aReleaseWithoutAnIdFitsWhereItsTwoRecordsFit`, `whatThisApiAddsForItselfNeverRefusesARelease`, `aNameOutsideAsciiIsMeasuredInBytes` |
| the note is trusted without its digest | `aModelIsNeverTakenFromTheAnnotation`, `everyAnswerDescribesTheObjectWhateverAdmissionDidToTheWrite` |
| an unknown outcome is left to the precondition | `aRetryOfAnUnknownOutcomeAtTheExpectedGenerationWritesNothing` |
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

## Ownership of the object (#960)

**Invariant.**
The API writes only an object whose owner has said, on the object itself, that the release API owns its releases.

**The marker is the label `platform.lkhun9311.github.io/release-owner: control-api`.**
It names an owner and not a yes or no, so an object handed to something else can say to what, and the refusal repeats
it.

| Alternative | Why not |
|---|---|
| Keep inferring it: refuse what carries another tool's marker | each new tool is one more marker to know, and an object applied by hand carries none |
| Take the API's own `release` annotation as the marker | it says that the API wrote once, not that it may write now, and a manifest exported from such an object carries it into another pipeline |
| An annotation | a label can be selected, so `kubectl get inferencedeployments -A -l platform.lkhun9311.github.io/release-owner=control-api` lists what the API may write |
| A spec field | it needs a CRD change, and a spec write raises the generation, which starts a rollout check for a change that serves nothing |

**Who may set it.**
Whoever may update the object in Kubernetes: the tenant's own admins through the tenant bundle's role, or a platform
operator.
Where the admission policy of #961 is installed, an object that already carries release annotations is marked by a
platform operator, and only an operator takes the label off.
The API never sets it, and its refusal says how to.
An API that marked what it was asked to write would turn the opt-in into a side effect of the first call.
The label is not copied to the Deployment or its Pods, so setting it starts no rollout and moves no generation.

**An object made before the marker existed** is unmarked and therefore refused, also when this API released it before.
Its kept rollback target stays on it, and works again once the object is marked.
Accepting the old objects by their `release` annotation would keep the inference this issue removes, for exactly the
objects nobody has looked at.
The cost is one `kubectl label` per object before the upgrade, and a rollback refused until then on an object that was
missed; the refusal carries the command's label.

**Two owners.**
A marked object that Argo CD tracks is refused as a conflict that names both, because Argo CD puts it back at its next
sync whatever the label says.
The Argo CD check runs first, so a tracked object without the marker is not told to add one.

**Where it is checked.**
After the expected release, on the read the write is conditional on, so a marker removed in between ends the call
`ABORTED`.
A retry of a finished operation is answered without it, because it writes nothing.
Reads and streams do not look at it.

### Evidence for #960

Run against the branch before the check, 4 of the 6 `ReleaseOwnershipTest` cases failed on their assertions: an unmarked
object was written, one marked for another owner was written, an object released before the marker existed was rolled
back without it, and the refusal of a marked object under Argo CD did not name two owners.
The other two pin what must stay: a marked object is read and written, and a finished operation is answered whoever owns
the object now.

| Mutation | Red test |
|---|---|
| skip the owner check | `anUnmarkedObjectIsReadAndNotWritten` and two more |
| accept any owner | `anObjectMarkedForAnotherOwnerIsRefusedByItsName` |
| no conflict between the marker and Argo CD | `aMarkedObjectArgoCdTracksIsReadAndNotWritten` |
| check the owner before the finished operation | `aFinishedOperationIsAnsweredAfterTheObjectChangedOwner` |

On kind (`hack/model-release/grpc-runs/20261222062413-26512-tenant/`) the tenant admin's release was `FAILED_PRECONDITION` and named the label while the same object could be streamed;
`kubectl label` moved no generation; and every release after it was the rehearsal's own.
It ran at `2fc08951f`, a commit this branch was later rebased from, before the last review fix to the replay table;
the owner check it exercised is unchanged.

## The release fields at admission (#961)

**Invariant.**
In every namespace, what a marked object serves and the record its rollback reads are changed by the release API
only.

**The fields** are the ones the API writes: `spec.model.storageUri`, `spec.image`, `spec.engine.vllm.modelRevision` (or `spec.engine.triton.modelRevision`), and
the annotations `release`, `previous-release` and `release-operations`.
`spec.model.manifestSHA256` is held with them although the API does not write it: it pins the files the address stands
for.
The annotations `traffic-weight` and `release-steps` are held with them too.
They are the weight and the record of a release in steps (`docs/superpowers/specs/2026-12-29-weighted-release-steps-design.md`), and the same identity writes them through `platformctl release-steps`.
No object is created with them or handed over while it carries them, whoever asks.
A release that changes the address of a pinned model is refused before anything is written, because the old digest would
fail the new model after the old engine was gone.
Everything else on the object stays its owner's: labels, replicas, the engine's other settings.

**A ValidatingAdmissionPolicy, `config/policy/release-owned-fields.yaml`, and not the webhook.**

| Alternative | Why not |
|---|---|
| The operator's validating webhook | it has no InferenceDeployment handler today; one with `failurePolicy: Fail` would refuse every edit of these objects while the operator is down, and one with `Ignore` would stop protecting them then |
| Taking `update` on InferenceDeployments from the tenant role | RBAC has no fields, so the tenant would lose its replicas and labels too |
| A deny on users in a `tenant:` group | it stops applying, without a word, when people sign in another way |

**Who is held to it: everyone but the release API.**
The policy reads neither the namespace's tenant label nor the caller's groups, so it does not depend on how a request signed in.
Its first version held only in tenants' namespaces; a platform administrator can release in one that is no tenant's, so that limit was removed on 2026-12-25.
A platform administrator and a GitOps controller are held to it as well, because their direct edit skips the same
precondition and leaves the same hole in the audit trail.

**Who the release API is: the subjects of the ClusterRoleBinding `inferencedeployment-release-writer`.**
The policy takes that binding as its parameter, so a cluster that runs the API under another ServiceAccount patches one
object and no rule.
Its role is empty; it names an identity and grants nothing.

| Alternative | Why not |
|---|---|
| The user name written in the rule | another namespace means another copy of the policy |
| A ConfigMap | whoever may edit ConfigMaps in its namespace could name themselves |
| A verb of its own, asked of RBAC | every role with all verbs holds it, so administrators and GitOps controllers would be exempt without being named |

A missing binding refuses creating or updating a marked object, and leaves unmarked ones alone, because the policy's object
selector never matches those.

**What each request meets.**

| Request | On a marked object |
|---|---|
| update, any patch, server-side apply | the same check; admission sees the object that would be stored, whatever made it |
| taking the label off or changing it | a platform operator only |
| setting the label | the owner, as before; a platform operator only when the object already carries release annotations, because nothing says who wrote them |
| create with the label | allowed without release annotations: the first version is its owner's, as #960 has it |
| delete | allowed, because a tenant must be able to stop what it pays for |
| create again under the same name | a new object with a new UID and no history; a release that names the old UID is `ABORTED` |
| `status` | not judged; the apiserver drops everything but the status from such a write |
| `scale` | the kind has no such subresource, and replicas are not a release field |

**A platform operator is whoever RBAC allows the verb `handover` on `inferencedeployments`.**
Nothing serves that verb.
A role with every verb holds it, such as `cluster-admin` and `inferencedeployment-admin-role`, and the tenant role lists
its verbs without it.

**In an incident**, when the release API cannot make the change:

1. take the label off: `kubectl label inferencedeployment <name> platform.lkhun9311.github.io/release-owner-`
2. make the change
3. set the label again

The first two are two requests on purpose, so the apiserver's audit log shows the releases being taken back.
While the label is off the object is its owner's again, so before step 3 the operator checks the release annotations or
removes all three.
A change to the spec raises the generation, so the API answers a rollback across it with a refusal.

**What it does not do.**
It does not say which images or models may be released; that is #1096.
Other spec fields shape how a release runs, such as the engine profile, and stay with the owner; the API compares them
before a rollback.

### Evidence for #961

`internal/webhook/v1/release_owned_fields_e2e_test.go` asks a real apiserver (envtest) that holds the shipped tenant
bundle and everything in `config/policy`, as each writer by impersonation.
The release it sends is the one the control API sends: `KubernetesAdaptersTest` holds the adapter to
`release-write.json`, and the Go test sends that file.

Without the policy, 11 of the 14 cases of `TestReleaseOwnedFields` fail on what was admitted or could not be handed over;
the three that pass pin what must stay: the owner's other fields, objects that are not the release API's, and the
controller's status writes.

| Mutation | Red case of `TestReleaseOwnedFields` |
|---|---|
| drop the requester match; exempt every caller | only the release API changes what it owns |
| exempt by the name alone, by the namespace alone, or operators as well | the same |
| judge only `tenant:` groups, or skip ServiceAccounts | the same |
| write the identity into the rule; admit when the binding is missing; drop the object selector | the binding alone says who the release API is |
| drop the check of the model, the image, the revision or the record; leave one of the three annotations out | only the release API changes what it owns |
| let the tenant or the release API take the label off, or refuse it to an operator | the label is taken off by an operator only |
| let a tenant mark an object that carries a release record; match `UPDATE` only | a tenant hands over an object with no release record |
| match `CREATE` only, or the status subresource; audit instead of deny | only the release API changes what it owns |
| match tenants' namespaces only | a marked object outside a tenant's namespace is held as well |
| drop the check of the digest | the digest of a downloaded model is held as its address is |
| treat any value of the label as this API | an object that is not the release API's keeps its behaviour |

## The audit trail (#962)

**Invariant.**
Every `CreateRelease` and `RollbackRelease` that reaches the service ends as exactly one completed record, and no
write is sent to Kubernetes that the log did not announce first.

**Three rows in the existing append-only `audit_log`**, joined by an attempt ID the server makes for each call:

- `release.intent`, committed before the update is sent: who, which object and UID, from which release at which
  generation, to which release.
- `release.outcome`, the completed record: all of that again, the status code the caller got, and the effect,
  `APPLIED`, `NOT_APPLIED`, `REPLAYED` or `UNDECIDABLE`.
  A call refused before any write has only this row.
- `release.unsettled`, when the update was sent and its answer never came: the code the caller got, for the
  reconciler to copy.

A partial unique index on the attempt lets one `release.outcome` in, so the call and the reconcilers of any number of
replicas may all try to write it.

| Alternative | Why not |
|---|---|
| A table of attempts whose row is updated | a second history beside the audit log, and one that can be rewritten, which the log's triggers exist to prevent |
| The outcome only, after the write | a crash between the two leaves no trace, which is the defect |
| An outbox or a two-phase commit | Kubernetes takes no part in one; the object already says what was written |

**What the target in a record means.**
On an intent it is the release that was decided on.
On an `APPLIED` outcome it is the release as the apiserver stored it, because admission may have changed what was sent.
For a release that changed nothing that is the one that was serving, under its own name.
A record settled later takes it from the object, and names the generation it was seen at in `seenAtGeneration`, apart
from the target's own `generation`: the object shows what a generation holds and not who made it.
Where the object no longer shows the release that was applied, the target is null; `requested` always holds what was
decided on.

**When the log cannot be written.**
An intent is given what is left of the call, enforced by Postgres, because the driver ignores an interrupt.
An intent that cannot be committed refuses the release `UNAVAILABLE`, or `DEADLINE_EXCEEDED` when time ran out, with
nothing sent: a release nobody can account for is worse than one that waits, and `kubectl` remains for an emergency.
An outcome is normally written before the answer, which waits for it at most a second and at most half of the time the
call has left; a slower one is written after the answer.
A server that stops waits for such records, as long as a call may last, before its database is closed.
An outcome that cannot be written does not change the answer, because the write already happened; the intent stays open
and the reconciler closes it.
A refusal that cannot be written keeps its own code and is logged as an error, and one whose process is killed while its
record is still waiting is not recorded: it has no intent for the reconciler to find.

**The evidence on the object.**
Each write puts its attempt ID into the entry it adds to `release-operations`, so from here on every write adds one,
with or without an operation ID, and the 16 kept entries count writes.
An entry without an operation ID is evidence and no promise, so it is forgotten before any operation a retry could
repeat, the newest one included; a lost outcome is then settled by the generation alone or is undecidable.
The update is conditional on the version read, so a write decided at generation N lands as generation N+1, or changes no
spec, or never lands.

**The reconciler** runs on every replica, on a thread of its own because the usage pull and the key snapshot share
Spring's one scheduling thread, and looks at intents with no outcome that are older than `settle-after`
(2 minutes).
That bound is what lets it say "never": a call lasts at most `max-call-duration`, the adapter sends nothing after it,
and the apiserver drops a request after 60 seconds, so the setting may not be shorter than the two together.

| What the object says | Effect recorded |
|---|---|
| its history or its release record carries the attempt | `APPLIED` |
| it is still at N, with the release record the call read | `NOT_APPLIED` |
| it carries another attempt decided on that same record | `NOT_APPLIED` |
| it is still at N, and its release record is another one | `UNDECIDABLE` |
| the generation moved and nothing on the object says who wrote N+1 | `UNDECIDABLE` |
| it is gone, or has another UID | `UNDECIDABLE` |
| the apiserver cannot be read | nothing; the next pass looks again |

**The generation alone proves no refusal.**
Admission can put the spec back, and the write is then accepted at N; where the object had no room for its entry, it
looks as if nothing had happened.
Every accepted write replaces the `release` annotation, though, so the intent keeps a short digest of the one it read,
the record mark, and each entry keeps the mark its write was decided on.
Two writes decided on one mark cannot both be accepted.
**The limit is the one of the operation record:** a webhook that puts the spec back and also takes the `release`
annotation off leaves the object as it was read, and that accepted write is recorded as `NOT_APPLIED`.
The same holds for an edit that restores the old annotations.

The undecidable states are real ones.
The write may have landed and its evidence been removed with the object, by an edit that replaced the annotations, or
for lack of room; it may as well never have landed, and an outside edit made generation N+1.
The record says so and gives the reason, instead of the likelier of the two.

**A refusal the caller sees as a fault is still a refusal.**
When the apiserver answers the update with a 4xx this API has no name for, such as a right it lacks or a webhook's
denial, the caller gets `INTERNAL` and the outcome is `NOT_APPLIED` at once.
A 408, a 429 and every 5xx leave the call open for the reconciler, because the request may have been worked on.

**Crash points.**

| The process dies | What is left | Ends as |
|---|---|---|
| before the intent is committed | nothing, and nothing was written | no record: the caller got no answer and the object did not change |
| between the intent and the update | an intent | `NOT_APPLIED`, by the release record |
| after the update, before the outcome | an intent, and the attempt on the object | `APPLIED` |
| while reconciling | the same intent | whatever the next pass finds |

**What is recorded.**
Strings are cut at 1024 characters and NUL is replaced, because the log is append-only and Postgres refuses NUL in
JSON: a refused call could otherwise store megabytes, or go unrecorded by carrying one byte.
The tenant is the caller's own, or for an admin the one the namespace belongs to when the call begins.
The owner must still be that one after the object is read and before every update is sent, or the call ends `ABORTED`
with nothing written, so no release stands in another tenant's history.
What remains is the time between that check and the update, as for the namespace rule itself.
A call without valid credentials ends in the interceptor and is not recorded, because it has no caller.
`StreamRollout` changes nothing and is not recorded.

### Evidence for #962

Against the branch without the journal, all 5 of the first `ReleaseAuditTest` cases failed on their assertions.
The reconciler has no counterpart there, so its cases are shown by the mutations below; the cases added after the review
are shown the same way.

| Mutation | Red test |
|---|---|
| skip the outcome, or the intent | `eachWriteLeavesItsIntentAndOneCompletedRecord` and most of both classes |
| the attempt is not put on the object | `aCrashAfterTheWriteIsSettledAsAppliedAndOnlyOnce` and more |
| an end without an answer is called a refusal, or its code is dropped | `aWriteWhoseAnswerWasLostIsSettledFromTheObjectWithTheCodeTheCallerGot` |
| settle by what serves and not by the attempt | `aCrashBeforeTheWriteIsNotCreditedWithAnothersEqualRelease` |
| an accepted write without an entry is called refused, or another write from the same generation speaks for it | `anAcceptedWriteThatLeftNoEntryIsNotCalledRefused`, `aWriteFromTheSameGenerationSpeaksOnlyForWhatItRead` |
| a definite refusal is left open | `anUpdateTheApiserverRefusedIsRecordedAsNotApplied` |
| a release decided at the next generation counts as evidence | `aReleaseDecidedOnTheNextGenerationDoesNotSpeakAgainstTheOneThatMadeIt` |
| a hidden generation is called not applied | `anOutsideWriteThatHidesWhoMadeTheGenerationIsUndecidable` |
| a gone object is called not applied, or the UID is not compared | `aDeletedOrRecreatedObjectIsUndecidable` |
| the age of the intent is ignored | `anIntentWhoseWriteMayStillLandIsLeftOpen` |
| one failure ends the pass, or a failed pass ends reconciliation | `anIntentThatFailsDoesNotHoldBackTheNext`, `theReconcilerRunsOnAThreadOfItsOwnAndSurvivesAFailedPass` |
| outcomes are not unique | `twoReplicasReconcilingAtOnceLeaveOneRecord` and more |
| the record keeps the release as sent | `anAppliedReleaseIsRecordedAsAdmitted`, `aReleaseThatChangedNothingIsRecordedAsWhatStillServes` |
| the answer waits for the record without a limit, for all the time that is left, or not at all | `aSlowOutcomeDoesNotHoldTheAnswerPastTheCallsLimit`, `aSlowOutcomeLeavesTheClientTimeForItsAnswer`, `aPromptOutcomeIsRecordedBeforeTheAnswer` |
| the attempt in the release record is not read, or an unseen target is taken from the request | `anAttemptTheReleaseRecordNamesIsAppliedWithoutAnEntry`, `aCrashedWriteFollowedByAnEditIsAppliedAtAnUnknownGeneration` |
| a stopping server does not wait for records | `aRecordStillWaitingIsWrittenBeforeTheServerStops` |
| an admin's write goes on after the namespace changed its owner | `anAdminsWriteIsAbortedWhenTheNamespaceChangesOwner`, `anAdminsUpdateIsNotSentAgainAfterTheNamespaceChangedOwner`, `aChangedOwnerEndsAnOperationWithoutAnotherLook` |
| the intent is not bounded by the call | `aStalledIntentEndsWithTheCall` |
| NUL is stored as sent, or strings are not bounded | `aRefusedCallsStringsAreStoredBoundedAndWithoutNul` |

On kind, `hack/model-release/grpc-runs/20261222211217-27828-tenant/` ran every step of #958 and #960 again, and then:

- a trigger in Postgres held the outcome while the API's JVM was killed with SIGKILL, so the write was done, its caller
  got `UNAVAILABLE`, and the log held the intent alone;
- the same operation sent again returned the release at the generation the dead call had made, and wrote nothing;
- the reconciler of the new process recorded the dead call as `APPLIED`, with no status code because none was given;
- an update refused for a missing right was recorded as `NOT_APPLIED` by the call itself;
- an update the apiserver answered with a 500, because a webhook did not answer it, was settled as `NOT_APPLIED` by the
  release record, and the same followed by an edit outside the API as `UNDECIDABLE`;
- `audit.jsonl` holds the rows: 24 calls, 24 completed records.

The retries in it were answered from a real apiserver, so the digest of the sent spec matched the one read back.
No admission webhook there rewrites an InferenceDeployment; the unit tests cover that.
It ran at `2e58a47e7`, before the check of the namespace owner, which the unit tests cover.
