# Model release and rollback through the control API's gRPC port

Date: 2026-12-16.
Issue: #944.
Scope: `services/control-api` (proto, Kotlin adapter, Java use case), and a kind rehearsal under `hack/model-release/`.
The Go controller, the CRD and the gateway are not changed.

## Intent

A release pipeline should be able to put a new model on an InferenceDeployment, follow the rollout to an end, and
return to the previous model, through a typed API with deadlines rather than by editing Kubernetes objects.
`ModelReleaseService` in `control_api.proto` is that API: `CreateRelease`, `StreamRollout`, `RollbackRelease`.

## What a release is

A release is a write of the spec fields that decide which model a deployment serves: `spec.model.storageUri`, and
when the caller sets them, `spec.image` and the `modelRevision` of `spec.engine.vllm` or `spec.engine.triton`.
The write bumps the object's generation, the controller renders a new Pod template from it, and its existing rollout
(`computeInfDPhase` in `internal/controller/inferencedeployment_controller.go`) reports Pending, Progressing, Ready or
Degraded with an `Available` condition for that generation.
Nothing about how engines are replaced is decided by the API.

**Rejected: driving the Deployment directly (`kubectl rollout undo` or a ReplicaSet revision).**
The controller renders the Deployment from the InferenceDeployment on every reconcile, so a change made underneath it
is reverted, and on the KServe backend KServe owns the Deployment.
`2026-12-11-model-release-pipeline-design.md` rejected Argo Rollouts for the same reason.

**Rejected: a canary beside the stable object, as the model release pipeline does.**
That pipeline decides promote or roll back from traffic the gateway measured; this API is the write and the wait that
such a decision ends in, so it stays a single-object operation and leaves the gate to the pipeline.

## Where the rollback target lives

The release this API wrote is recorded in the annotation `platform.lkhun9311.github.io/release`, and the release it
replaced in `platform.lkhun9311.github.io/previous-release`, both as JSON (`id`, `storageUri`, `image`,
`modelRevision`).
The recorded release also carries the object's `metadata.uid`, and both annotations are read as absent on an object
whose UID differs, so a manifest exported with them and applied again starts with no rollback target.
It also carries the generation its own update gave the object, and a rollback is refused once the generation has moved
past it: every spec write outside this API raises the generation, so an edit and its reversal are seen even when the
spec ends up matching the record again.
Spec and both annotations change in one update guarded by the resourceVersion that was read, so no reader ever sees a
spec whose rollback target belongs to a different release, and a concurrent edit ends the call `ABORTED`.
The previous release is taken from the **spec**, not from the recorded annotation, so a model put there by hand is
what a rollback returns to; it is reported with an empty `release_id`, because the recorded name belongs to a release
the spec no longer serves.

**Rejected: a table in the control API's Postgres.**
It would be a second record of what a deployment serves, out of step whenever someone edits the object, and its
rollback target would be whatever the table remembered rather than what served.

**Rejected: a status or spec field on the CRD.**
It needs regenerated manifests and a controller change for data only the API reads, and `make manifests` is not run
casually in this repository.

**Rejected: a list of past releases.**
An annotation is bounded (256 KiB for all of them on an object) and the issue asks for "the previous release".
The history is one deep: a rollback removes the kept release, so a second rollback is `FAILED_PRECONDITION` instead of
bouncing between two releases.

## Preconditions

- `CreateRelease` requires the deployment to be Ready at its current generation.
  A release stacked on an unfinished one would keep the unfinished one as the rollback target, so a rollback could
  return to a model that never served.
  Rejected: allowing it and keeping the last Ready release instead, which needs history the object does not hold.
- `RollbackRelease` is allowed in any state, because a release that never becomes Ready is what it exists for.
- A release the spec already serves is `ALREADY_EXISTS`: the write would not change the generation, so no rollout
  would follow and a caller waiting for one would wait for ever.
- `model_revision` on a deployment without `spec.engine` is `INVALID_ARGUMENT`; anything else the CRD refuses (its
  CEL rules, the revision pattern) comes back from the apiserver as 422 and is `INVALID_ARGUMENT` with its message.

Two kinds of deployment are refused for writes, release and rollback alike, with `FAILED_PRECONDITION`:

- **One Argo CD tracks.**
  Argo CD puts a tracked object back to its Git source on the next sync, so a release written here would be undone,
  and the stream's `READY` would describe a state that does not last.
  `config/argocd/serving.yaml` tracks `config/serving` this way (by hand-triggered sync, so the revert comes at the
  next sync, and until then the Application shows OutOfSync).
  The marker is the `app.kubernetes.io/instance` label, Argo CD 2.x's default tracking (the bootstrap pins chart
  7.7.0), or the `argocd.argoproj.io/tracking-id` annotation of 3.x.
  **Rejected: writing anyway and letting the next sync decide**, because the caller would be told a release happened
  that Git does not hold.
  **Rejected: committing the change to Git from the API**, which is the release pipeline's job, not a cluster API's.
  The label is also written by other tools that apply from a source, and those revert an edit too, so it refuses as
  well.
- **One scaled to zero.**
  The controller calls a deployment with a zero replica target Ready (reason `ScaledToZero`), and a release there has
  no rollout to follow.
  **Chosen: refuse the write**, and end a stream that reaches Ready with no ready replica `FAILED_PRECONDITION`
  without sending `READY`, because `READY` is the API's statement that a replica serves the generation.
  **Rejected: a distinct terminal state such as `SCALED_TO_ZERO`**: it would add a wire value every client must
  handle, for a release the API cannot follow to its end anyway; scaling up first and then releasing gives the
  caller a rollout it can watch.

A rollback is also refused when the spec was changed outside this API since the last release: the kept release
preceded the recorded one, not what now runs, and restoring it would overwrite that change with unrelated history.
The model name the gateway routes by (`spec.model.name`) is recorded beside the release and is part of that check,
since restoring the kept weights under a renamed route would serve them somewhere else.
A fixed replica target of zero (`spec.replicas: 0` with no autoscaler and no external owner, the controller's own
`replicaTarget` rule) is refused as soon as the spec says so, before the controller has drained and reported it.

`RollbackRelease` takes the `uid` and `generation` of the release being reverted, as `CreateRelease` returned them.
A caller that decided to revert r2 would otherwise revert r3 if another caller released it first; a mismatch is
`ABORTED` with nothing written.
**Chosen: optional fields**, empty or 0 skipping the check, so an operator rolling back by hand need not look them up
first; the rehearsal sends them, as a pipeline would.
**Rejected: required fields**, which would refuse that operator for no safety a person at a terminal lacks.

## Streaming the rollout

`StreamRollout(deployment, generation)` sends a `RolloutStatus` each time the object's status changes and ends after
`READY` or `FAILED` for that generation.
The state is the console's reading (`rolloutState` in `web/console/src/screens/Deployments.tsx`): a status observed at
an older generation is `NOT_OBSERVED`, and otherwise the phase maps one to one (`Degraded` is `FAILED`).
Each message carries the controller's `Available` condition as it stands on the object, so a caller and the rehearsal
compare it with `kubectl` field for field.
Since 2026-12-26 the controller's Ready is not enough for `READY`: every serving replica must answer with the release
through the gateway (`2026-12-26-served-revision-check-design.md`), and `SERVED_MISMATCH` and `UNVERIFIED` say when one does
not or cannot be asked.
A newer generation ends the stream `ABORTED` without a message, because the status then describes a spec the caller
did not ask about and a `READY` read off it would be a release that never served.
A deployment deleted and created again restarts its generations, so a generation alone could follow a new object to
`READY` as if it were the release.
Each message carries the object's UID, `Release` returns it, and the stream pins the UID the request names or else the
first one it reads; a different UID ends the stream `FAILED_PRECONDITION`.
The whole stream is bounded by `control-api.grpc.max-stream-duration` (5m, a setting), after which it ends
`DEADLINE_EXCEEDED` and the caller opens it again with the same generation.

**Chosen: polling the object every `rollout-poll-interval` (2s, a setting).**
Each read returns the current state, so the state that ends the stream cannot be missed.
**Rejected: a watch.**
A watch that closes or answers 410 Gone has to be re-listed and resumed correctly not to skip the one event that ends
the stream; for a stream of minutes that is more code to be wrong in, for a saving of one GET per interval.
The cost of polling is that a state shorter than one interval may not be seen; the terminal ones are not short.

## Authorisation: a caller scoped to one tenant namespace

The interceptor is unchanged: every call still authenticates the control API's own Basic accounts, and `KeyService`
and `UsageService` keep their rules (their tests run unchanged).
What is new is a namespace rule inside the use case, applied before the object is read:

- an admin may act in any namespace;
- a tenant-bound caller may act only in **the namespace its tenant's GPUQuotaPolicy targets**, chosen by the gateway's
  own rule (`policyForTenant` in `internal/gateway/ratelimit.go`: the oldest policy naming the tenant, ties by name);
- that namespace's `platform.lkhun9311.github.io/tenant` label, which the tenant bundle sets and a tenant cannot edit,
  must name the same tenant, because a policy says where a tenant's requests are routed and not who owns the
  namespace, and one provisioned against another tenant's namespace would otherwise hand over that tenant's
  deployments; a namespace without the label is no tenant's;
- within that namespace, a tenant-admin may release and roll back, and a viewer may only stream; this role rule runs
  first, before anything is read from the cluster, so a viewer's write is refused the same way during an outage;
- a write also needs every policy that targets the namespace to be the caller's tenant's: two tenants' policies may
  target one namespace, and a release there replaces what the other tenant is served, so a shared namespace is written
  only by an admin (reading it stays allowed, as the gateway routes the tenant there);
- a usage-reader is bound to no tenant and is refused;
- a tenant with no policy has no namespace and is refused, as the gateway routes it nowhere.

The namespace and name are checked as Kubernetes names (a DNS-1123 and a DNS-1035 label) before anything else,
because the client puts both into the request path, and a slash or a query string in either could reach another object
than the one the rule approved; a malformed one is `INVALID_ARGUMENT`.
Every refusal is `PERMISSION_DENIED` with a fixed description.
The rule is checked before the object is read, so a caller cannot tell an absent deployment in another tenant's
namespace from a present one.
Every call checks it again after the read, before it says whether the object exists, since a namespace can be handed
to another tenant during the call; a write checks it a third time after the adapter's last read, before it reports
that the object is gone or changed and before the update is sent.
Each later check can refuse as well, with the same fixed answer.
The permission is `Access.canUseReleases`, next to the key permission it mirrors, so the permission table stays in one
class.

**Rejected: a `namespace` field on each account in `control-api.users`.**
It is simpler and needs no cluster read, but it is a second mapping from tenant to namespace that can disagree with
the GPUQuotaPolicy the gateway routes by, which would let a tenant release a model into a namespace its own requests
never reach, or into another tenant's.
**Rejected: deriving the namespace from the caller and dropping it from the request.**
An admin has no tenant, and a request that names its target is one a pipeline log can be read against.
**Rejected: Kubernetes impersonation of the caller.**
The callers are the control API's accounts, not Kubernetes identities, and impersonation would hand the API the right
to act as any user.
**Rejected: an OIDC or token-scoped identity now.**
`SecurityConfig` says an OIDC resource server would replace only the user lookup, because every decision is made on
the `Caller`; this design keeps that property, so the change can come later without touching the rule.
It came with #964 for the gRPC port, and the rule was not touched.

The API's ServiceAccount needs `get` and `update` on `inferencedeployments` and cluster-wide `list` on
`gpuquotapolicies`; the rehearsal grants exactly those.
Nothing under `config/rbac` changes.

## Layout

- `release/` (Java): `ModelRelease`, `DeploymentState`, `RolloutStatus`, `RolloutState`, the refusals, and
  `ModelReleaseService`, which decides who may write what.
- `release/port/`: `ModelReleaseUseCase` in, `InferenceDeployments` and `TenantNamespaces` out.
- `release/kubernetes/` (Kotlin): the fabric8 adapters, reading the custom resources untyped so no Java model of the
  Go types can drift.
- `release/grpc/` (Kotlin): the gRPC adapter; `grpc/ClusterCalls` bounds each blocking Kubernetes call by the deadline,
  as `DomainCalls` does for Postgres.
- `ArchitectureTest` now counts `release` among the core packages, and the frozen store did not grow.

## Tests

| Test | What it pins |
|---|---|
| `ModelReleaseContractTest` (2) | that a client stream renders differently from a unary request, and every RPC, field number and type, and enum value number of the release API against `model-release-contract.txt` |
| `ModelReleaseGrpcTest` (48) | create, stream to `READY`, stream to `FAILED`, `ABORTED` on a newer generation, rollback, one-deep history, the preconditions, and cross-tenant refusal for every RPC, and the review findings below that sit behind the RPCs, over an in-process server with the production interceptor against a fabric8 CRUD apiserver |
| `ClusterCallsTest` (3) | a deadline interrupt that arrives wrapped is `DEADLINE_EXCEEDED`; a Kubernetes socket timeout inside the budget is `UNAVAILABLE`; a poll interval under 1ms is refused |
| `KubernetesAdaptersTest` (7) | an apiserver that gives no HTTP answer, or throttles past the client's retries, is `UNAVAILABLE`; a change between the deciding read and the write is `ABORTED` before the spec is touched; a write answered 503 is sent once; a cancellation that arrives while the update is prepared sends nothing; a write answered 401 is not sent again with a refreshed token; a write gives up near the call's deadline rather than when the apiserver answers |
| `ReleaseCliTest` (9) | the rehearsal client ends a call, and a follow stream, at its own deadline when the server never answers; a refusal over several lines prints as one JSON line; an empty expected UID or a generation below 1 is refused before the call; each verb given too few arguments prints its usage before the call |
| `hack/model-release/test-grpc-rehearse-signals.sh` | a signal that arrives while the rehearsal creates its objects still leaves them to teardown; a create whose kubectl printed no name is deleted by the run's label; an object without that label is refused before the create; nodes under the cluster's name with no ownership marker of this run are left up |
| `hack/model-release/test-grpc-rehearse-checks.sh` | a work directory that cannot be made stops the rehearsal before a path is built from it; a rollback stream that ends Ready at a generation other than the one the rollback answered fails the run, and one that ends at it passes |

The fabric8 apiserver keeps state and enforces resourceVersion but runs no controller, so the test writes the status
the controller would write; the kind rehearsal is where the real controller answers.

Red before, green after (2026-12-16, this branch):

- `ModelReleaseContractTest` failed against the proto without the service ("could not find" every golden line), and
  passed once the service was added.
- `ModelReleaseGrpcTest` failed 11 of 13 against a `ModelReleaseGrpcService` that implemented no RPC, which is how
  the base branch answers them (`UNIMPLEMENTED`); the two that passed pin what already held, the production wiring
  of the service class and the unchanged interceptor.
  All 13 passed with the implementation.

Mutations, each run and reverted:

| Mutation | Result |
|---|---|
| Remove the namespace comparison from `ModelReleaseService.authorize` | red: `aCallIntoAnotherTenantsNamespaceIsPermissionDenied` ("the call succeeded") and `aTenantWithoutAPolicyHasNoNamespace` |
| Roll back to the current release instead of the kept one (`write(state, state.serving(), null)`) | red: `aRollbackWritesTheKeptReleaseBackAndKeepsNothing` (expected `stub://chat/r1`), `aRollbackIsAllowedWhileTheReleaseIsFailing`, `aNewerGenerationEndsTheStreamAborted` |

## Review findings

A static review of the first version, given the diff and no prompt, raised ten findings.
Each was fixed after a test that failed for the finding's reason (run 2026-12-16, all ten red together, then green);
none was rejected.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 1 | P1: the namespace and name reach the request path unchecked | `aReferenceThatIsNotAKubernetesNameIsInvalid`: "the call succeeded" | both checked as Kubernetes names before lookup, `INVALID_ARGUMENT` |
| 2 | P1: a tenant whose oldest policy targets a namespace another tenant's policy also targets can release there | `aTenantCannotWriteInANamespaceAnotherTenantAlsoTargets`: "the call succeeded" | a write needs every policy targeting the namespace to be the caller's tenant's |
| 3 | P2: an interrupt at the deadline arrives wrapped by fabric8 and is answered `INTERNAL` | `aWrappedInterruptAtTheDeadlineIsDeadlineExceeded`: was `INTERNAL` | `ClusterCalls` recognises the interrupt in the cause chain, or a spent budget, as `DEADLINE_EXCEEDED` |
| 4 | P2: no HTTP answer is fabric8 code -1, which the outage rule (`0` or `>= 500`) missed | `anUnreachableApiserverIsUnavailable`: not `ClusterUnavailableException` | `code <= 0` is an outage |
| 5 | P2: a deployment deleted and recreated to the same generation is streamed as the release reaching `READY` | `aStreamDoesNotFollowARecreatedObjectToReady`: streamed `READY`; `aStreamGivenAnotherObjectsUidIsRefused`: no UID returned | the UID in `Release`, the request and each status, pinned by the stream |
| 6 | P2: a rollback to a release kept without an engine leaves an engine added since with its own revision | `aRollbackThatCannotRestoreTheEngineRevisionIsRefused`: "the call succeeded" | refused `FAILED_PRECONDITION`, the kept release left in place |
| 7 | P2: the write re-reads the object and edits it before the version check, so a removed engine fails as a fault | `aChangeBetweenReadAndWriteIsAConcurrentChange`: not `ConcurrentReleaseException` | the re-read version is compared with the deciding read before the spec is touched |
| 8 | P2: a kept release missing its image decodes with an empty image and rolls back to a spec nobody kept | `aMalformedKeptReleaseIsTreatedAsAbsent`: "the call succeeded" | a record is used only with all four fields as strings and a non-empty storage URI and image |
| 9 | P2: the rehearsal's cleanup deletes fixed names it may not have created | the rehearsal itself (below) | per-run names for the cluster-scoped objects, created with `kubectl create` only, and teardown deletes only what create returned |
| 10 | P3: a positive poll interval under 1ms truncates to no wait | `aPollIntervalBelowAMillisecondIsRefused`: nothing thrown | at least 1ms is required |

A second review round of the fixed branch (the same model and settings, against `origin/dev`), and an independent
design review, raised eight more; all were fixed, the first seven after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 11 | P2: routing and sole ownership read the policies in two lists, which can disagree when policies change between them | `oneCallReadsThePoliciesOnce`: two lists for one call | `TenantNamespaces.read()` returns one snapshot both rules read |
| 12 | P2: a rollback after an outside edit restores history that did not precede what runs | `aRollbackAfterAnOutsideEditIsRefused`: "the call succeeded" | refused while the recorded release no longer matches the spec |
| 13 | P2: a release from an empty storage URI, which the CRD allows without an engine, keeps no rollback target | `aReleaseFromAnEmptyStorageUriKeepsItForRollback`: no `previous` | a kept record may hold an empty storage URI |
| 14 | P2 (design review): a release to a deployment scaled to zero streams `READY` with nothing serving | `aDeploymentScaledToZeroIsNotReleasedOrReportedReady`: "the call succeeded" | writes refused; such a stream ends `FAILED_PRECONDITION` |
| 15 | P2 (design review): Argo CD reverts a release written to an object it tracks | `aDeploymentArgoCdTracksIsNotWritten`: "the call succeeded" | writes refused on either Argo CD marker |
| 16 | P3: the recreate test could read the object between delete and create, and end `NOT_FOUND` | `aStreamDoesNotFollowARecreatedObjectToReady` was timing-dependent, not red | the test holds the stream's next read until the replacement is whole |
| 17 | P2: the rehearsal client's follow verbs did not pass the written UID | none in the unit suite; the rehearsal's streams now carry it, and `matches` compares it with the object | `create-follow` and `rollback-follow` send the `Release`'s UID |
| 18 | P2: the rehearsal printed PASS when a cleanup step failed | a copy of `teardown` with failing `kubectl` and `ko_delete` counted 3 failures, and 0 when they succeed | each failed step is counted and fails the run |

A third review round, run the same way, raised six more; all were fixed, five after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 19 | P1: a rollback does not name the release it reverts, so a release made meanwhile is reverted instead | `aRollbackPinnedToAnEarlierReleaseIsAborted`: "the call succeeded" | `RollbackReleaseRequest.uid` and `generation`; a mismatch is `ABORTED` |
| 20 | P2: a fixed zero replica target is caught only once the controller reports Ready with none | `aFixedZeroReplicaTargetIsRefusedBeforeTheControllerReportsIt`: "the call succeeded" | the controller's `replicaTarget` rule applied to the spec |
| 21 | P2: a rollback after `spec.model.name` changed restores the weights under another route | `aRollbackAfterTheModelNameChangedIsRefused`: "the call succeeded" | the model name is recorded beside the release and compared |
| 22 | P2: the rehearsal defaulted to the shared `kind-platform` | none; a default is not a behaviour a test can pin | `TARGET=throwaway` is the default, `platform` an opt-in |
| 23 | P3: the annotation decoder read the first of two concatenated records | a case added to `aMalformedKeptReleaseIsTreatedAsAbsent`: "the call succeeded" | Jackson's `FAIL_ON_TRAILING_TOKENS` |
| 24 | P3: the contract golden could not tell a client stream from a unary request | `a client stream renders differently from a unary request`: duplicate lines | the request's streaming modifier is rendered too |

The fourth review round raised five more; all were fixed.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 25 | P2: a namespace handed to another tenant between the check and the read is written by the tenant that held it | `aNamespaceReassignedDuringTheCallIsNotWritten`: nothing thrown | the namespace rule is checked again after the object is read; the gap between that check and the write remains, as the apiserver offers no condition across two objects |
| 26 | P2: after an outside route rename the next release kept the old route's release ID | `aRenamedRouteIsKeptUnderNoReleaseName`: was `r2` | the recorded release counts only under the model name it was released for |
| 27 | P2: the rehearsal client dropped an unpaired expected UID and rolled back unconditionally | none in the unit suite; after the fix the client refuses a UID given without a generation, printing its usage line before connecting | the expected UID and generation come as a pair or not at all |
| 28 | P2: a 429 that outlasted the client's retries answered `INTERNAL` | `aThrottlingApiserverIsUnavailable`: not `ClusterUnavailableException` | 429 is `UNAVAILABLE` |
| 29 | P3: the malformed-record test passed on the fixture's missing model name, not on the record | the fixture now records the name and a whole record rolls back; turning off trailing-token rejection turns the test red | fixture corrected |

A fifth round, run on the branch after those fixes, raised five more; all were fixed, the four P1 and P2 findings after a
test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 30 | P1: fabric8 retries a 429 or 5xx update on its own executor, which the deadline's interrupt does not cancel, so a write could land after the caller was told `DEADLINE_EXCEEDED` | `aRefusedWriteIsNotRetriedByTheClient`: 5 requests, the write sent four times | writes go through a client derived with retries off; reads keep the retries |
| 31 | P2: a namespace handed to another tenant between the check and the read showed the former tenant the new tenant's status, UID and condition message | `aNamespaceReassignedDuringAStatusReadIsNotShown`: nothing thrown | the namespace rule is checked again after the status is read |
| 32 | P2: a signal that arrived as the rehearsal's create returned ran teardown before the created names were recorded, leaving them behind | `test-grpc-rehearse-signals.sh`: teardown saw nothing | a signal during the create is held until its output is recorded; the cluster is marked as this run's before it is created, and teardown still deletes it only by the ownership marker |
| 33 | P2: the rehearsal client set no deadline, so a port-forward that accepts and forwards nothing would hang it | `ReleaseCliTest`, both: hung to the test's 10 s bound | each call gets 60 s and each stream 6 min, fresh per call |
| 34 | P3: the final check read a `kind get clusters` that failed as the cluster being gone | none; checked by reading | only kind's explicit "not listed" answer counts as deleted |

A sixth round, run on the branch after those fixes, raised five more; all were fixed after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 35 | P1: the adapter read the object again after the service's last namespace check, so a handoff during that read was still written | `aNamespaceReassignedJustBeforeTheUpdateIsNotWritten`: nothing thrown with the check run where it was | `write` takes a hook that runs after the adapter's last read and just before the update; the service checks the namespace there |
| 36 | P2: a cancellation that arrived while the update was prepared did not stop it, because fabric8 sends before it waits on anything interruptible | `aWriteInterruptedBeforeItIsSentSendsNothing`: the object held r2 | the interrupt flag is checked after the hook, the last point before anything is sent; the instant between that check and the send remains |
| 37 | P2: in a namespace handed over during the lookup, a missing name answered `NOT_FOUND` where a present one answered `PERMISSION_DENIED` | `aMissingNameInANamespaceReassignedDuringTheLookupIsPermissionDenied`: was `NotFoundException` | the lookup's result is held until the namespace is checked again, for create, rollback and status |
| 38 | P3: a kept record with a field given twice was read with the last value | a case added to `aMalformedKeptReleaseIsTreatedAsAbsent`: "the call succeeded" | Jackson's `STRICT_DUPLICATE_DETECTION` |
| 39 | P3: the rehearsal client escaped only quotes and backslashes, so a description over several lines broke its one-line JSON | `aRefusalPrintsAsOneJsonLine`: the line held a newline | the refusal is written by a JSON serializer |

A seventh round raised three P2 findings; all were fixed after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 40 | P2: a namespace handed over between the service's last check and the adapter's own read let the former tenant tell a deleted object (`NOT_FOUND`) from a changed one (`ABORTED`) | `aHandoffDuringTheWritesOwnReadIsPermissionDeniedWhateverTheObjectDid`: `NotFoundException` for the deleted object, `ConcurrentReleaseException` for the changed one | the write's hook runs before either outcome is reported, as well as before the update |
| 41 | P2: a Kubernetes socket timeout is an `InterruptedIOException`, so `ClusterCalls` answered it `DEADLINE_EXCEEDED` inside the budget | `aKubernetesSocketTimeoutIsUnavailable`: was `DEADLINE_EXCEEDED` | a socket timeout is not read as an interrupt; one that used up the budget is still caught by the time spent |
| 42 | P2: the rehearsal client sent an empty expected UID or generation 0, which the service reads as not given, so the rollback ran unconditionally | `anEmptyRollbackPreconditionIsRefusedBeforeTheCall`: the call was made | refused before the call; leaving both out stays the one unconditional form |

An eighth round, run with a different model, raised three P2 findings and one P3; all were fixed after a test that
failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 43 | P2: a GPUQuotaPolicy provisioned against another tenant's namespace, with no other policy there, let its tenant release into it | `aPolicyAimedAtAnotherTenantsNamespaceGrantsNothing`: "Expecting code to raise a throwable" | the namespace's tenant label must name the caller's tenant as well; the API's ServiceAccount gains `get` on namespaces |
| 44 | P2: an engine profile changed outside this API left every release field alone, so a rollback restored the kept release under a configuration it never ran with | `aRollbackAfterAnOutsideEngineProfileChangeIsRefused`: "the call succeeded"; `aRollbackOnTheEngineItWasReleasedWithIsAllowed` passed before and after | `spec.engine` without its model revision is recorded beside the release and must still match |
| 45 | P2: a kubectl killed after the apiserver committed a create printed no name, so teardown could leave a cluster-wide binding behind | `test-grpc-rehearse-signals.sh`: no delete by label, and an unlabelled object was created | every object the run creates carries a run label, own_create refuses one that does not, and teardown also deletes by that label |
| 46 | P3: a viewer's write listed the policies before the role rule, so an outage answered it `UNAVAILABLE` | `aViewersWriteIsRefusedWithoutReadingTheCluster`: was `ClusterUnavailableException` | the role rule runs before anything is read from the cluster |

A ninth round raised three P2 findings; all were fixed, two after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 47 | P2: the release service was registered wherever gRPC ran, and on a deployment without its RBAC every release call would fail as a Kubernetes 403 | `theReleaseServiceIsOffUnlessEnabled`: the default properties served it | `control-api.grpc.releases-enabled`, off by default; the rehearsal and the test context turn it on |
| 48 | P2: HoldCap turned on outside this API changed the engine's command line without touching `spec.engine`, so a rollback ran the kept release in an admission mode it never ran in | `aRollbackAfterAnOutsideAdmissionModeChangeIsRefused`: "the call succeeded" | the recorded runtime is `spec.engine` without its revision together with `spec.admission` |
| 49 | P2: `TARGET=platform` could no longer pass, because `kind-platform`'s namespaces carry no tenant label | none; running the old mode would have touched the shared cluster, and the removal was checked by running `TARGET=platform`, which now exits 2 before any step | the mode is removed |

A tenth round raised two P2 findings; both were fixed after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 50 | P2: the serving port and the GPU count were not recorded, so a rollback after either changed outside this API ran the kept release in Pods it never ran in | `aRollbackAfterAnOutsidePortOrGpuCountChangeIsRefused`: "the call succeeded", for each field on its own | the recorded runtime also holds `spec.port` and `spec.gpuCount` unless the port is the controller's 8080 or the GPU count is 0, so an older record still matches a spec that kept them there |
| 51 | P2: a `kind create` cut by a signal left its retained nodes with no ownership marker, and teardown then deleted nothing | `test-grpc-rehearse-signals.sh`: the cluster name did not carry the run's ID, and with it changed alone teardown made no docker call | the cluster is named after the run, taken only when kind lists the name as free, and teardown records the nodes under that name when the marker is missing before deleting them; replaced by 52 |

An eleventh round raised two P2 findings and one P3; the P3 and one P2 were fixed after a test that failed first, and the
other P2 is follow-up issue #984.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 52 | P2: the fix for 51 let teardown delete a cluster another run made, because a name kind listed as free can be taken before the create, and teardown then recorded that run's nodes as its own | `check-kind-scripts-spare-clusters.sh`, which now runs this script: with the name lost in a race it removed the other run's node; `test-grpc-rehearse-signals.sh`: teardown removed a node it had no marker for | teardown removes only the nodes `ko_create` recorded, as the other kind scripts do; nodes with no marker are left up, logged, and counted as a failed cleanup step |
| 53 | P3: the rehearsal client threw an array index exception when create, create-follow or stream was given too few arguments | one `ReleaseCliTest` case per verb: an array index exception for create, create-follow and stream; the rollback cases passed before, as the client already refused half a precondition | each verb checks its argument count first, and too few prints its usage and exits 2 |
| 54 | P2: an unconditional rollback after the spec went from the recorded release to another and back, both outside this API, still restores the kept release, because the record is compared by content | none in this change | follow-up #984; fixed by 58 |

A twelfth round raised two P2 findings and one P3; all three were fixed after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 55 | P2: a deployment created again from an exported manifest kept the old object's release annotations, and a rollback, even one pinned to the new object's UID and generation, restored a model that never preceded a release on it | `aRecreatedDeploymentDoesNotRollBackToInheritedHistory`: the pinned rollback succeeded | the recorded release carries the object's UID, and both annotations are read as absent on an object whose UID differs or that has none recorded |
| 56 | P2: the rehearsal recorded the rollback as Ready at its generation without comparing the stream's last observed generation with it, as the release check does | `test-grpc-rehearse-checks.sh`: a stream ending at another generation was recorded as Ready at the answered one | the rollback check compares the last observed generation with the one the rollback answered |
| 57 | P3: a failed `mktemp -d` left the rehearsal's work directory empty, so its kubeconfig and credentials paths started at `/` | `test-grpc-rehearse-checks.sh`: the run went on with `KCFG=/kubeconfig` | the run stops unless the work directory was made |

A push-gate review after those fixes raised two more P2 findings; both were fixed after a test that failed first.

| # | Finding | Test, and how it failed first | Fix |
|---|---|---|---|
| 58 | P2: finding 54 — an outside edit of the release fields and a second edit that restored them left the spec matching the record, so an unconditional rollback skipped over the release that ran in between | `aRollbackAfterAnOutsideEditAndItsReversalIsRefused`: the rollback succeeded | the recorded release carries the generation its own update produced, and the record counts only while the object is still at that generation; any spec edit outside this API, a replica count included, now refuses a rollback, and a forward release is the way on; `aFixedZeroReplicaTargetIsRefusedBeforeTheControllerReportsIt` now reaches the zero-replica rule through a release, because its outside edits refuse a rollback on their own |
| 59 | P2: a deployment whose deletion had begun, held by a finalizer, could still read Ready and pass the version check, so a release or rollback there was reported as a success on an object about to disappear | `aDeploymentBeingDeletedIsNotReleasedOrRolledBack`: the release succeeded | both refuse `FAILED_PRECONDITION` when `metadata.deletionTimestamp` is set, before the write and again on the written object |
| 60 | P2: the writer turned off Fabric8's backoff retries but not its token interceptor, which resends a request answered 401 once it has a new token, so an update could still land after the call returned `DEADLINE_EXCEEDED` | `anUnauthorizedWriteIsNotResentWithARefreshedToken`: the write succeeded on a second PUT | the writer has its own HTTP client whose token interceptor, a `TokenRefreshInterceptor` with `shouldFail` always true, still refreshes before a request but never resends one; reads keep the shared client's resend |
| 61 | P2: the namespace check read only the tenant label, so a namespace being deleted passed it while its InferenceDeployment stayed writable, and a release or rollback there was reported for a generation whose Pods the namespace refuses | `aTerminatingNamespaceIsNotReleasedRolledBackOrStreamed` and `aNamespaceBeingDeletedIsNotReleasedRolledBackOrStreamed`: the release succeeded | create and rollback refuse `FAILED_PRECONDITION` when the namespace has a deletion timestamp or reports `Terminating`, after the namespace rule and again just before the update, for admins as well; status and the stream refuse it too, because a Ready read there is about to disappear with the namespace, as for a deployment being deleted (finding 59) |
| 62 | P2: the last namespace lookup before an update or a reported status checked only that the namespace was not being deleted, from a second read after the one that checked its tenant label, so a namespace relabelled to another tenant in between was still written or read by the tenant that lost it | `aNamespaceRelabelledBeforeTheFinalLookupIsNotWrittenOrShown`: the former tenant's release succeeded | one read of the namespace carries both its tenant label and whether it is being deleted, and every check, the one just before the update included, takes both from that read; an admin's check reads it for liveness only |
| 63 | P2: the deadline's interrupt stopped only Fabric8's wait for the update (`OperationSupport.waitForResult` calls `future.get()` and cancels nothing), so a request Vert.x was still connecting for, or waiting on, could be sent or answered after the caller got `DEADLINE_EXCEEDED` | `aWriteGivesUpWithinTheCallsDeadline`: with half a second left the write waited the apiserver's five seconds and succeeded | `ClusterCalls` hands the call's deadline to the worker thread, and the update carries what is left of it as its HTTP timeout, which Vert.x enforces on getting a connection and on the answer (`RequestOptions.setTimeout`); a request not sent by the deadline is never sent, and one already sent may still be applied, which `DEADLINE_EXCEEDED` already tells a caller to settle by reading the object |

## Kind rehearsal

`TARGET=platform` ran the rehearsal on the long-lived `kind-platform` cluster, by context on every call, and created no
cluster; it was the only mode of the first version, then an opt-in diagnostic, and has since been removed (finding 49).
What follows describes that mode as it ran, and its record is kept as the first version's evidence.
That cluster refuses every new Pod in a namespace labelled `gpu-quota-enforced`, because the `vgpupod` webhook it
still registers has no server behind it (a server-side dry run of a Pod in `serving` answers "connection refused"),
and every namespace a GPUQuotaPolicy targets carries that label.
So the release is made in a temporary namespace that no policy targets, by the admin account, and the tenant rule is
exercised against the cluster's real policies without creating a Pod: premium's viewer streams `serving/stub-llm`,
and tenant-a's admin is refused there and in the release namespace.
The operator on that cluster is the image it has run for months (`controller:latest`), not this branch's controller,
so the rehearsal shows the API against a real controller's conditions, not against the current controller code.

The release and the rollback are each written and then followed by one client process (`create-follow`,
`rollback-follow`), because a second process starts a JVM first and the stub rollout can finish within that time.
The first passing run followed in a second process, and each stream then held only its final `READY`.

Record: `hack/model-release/grpc-runs/20261216T132759Z/` (commit `ab1ae937`), PASS; every value below is from its
`result.json` and stream files.
The mode was removed rather than run again once the tenant label became part of the namespace rule: `kind-platform`'s
`serving` namespace carries no `platform.lkhun9311.github.io/tenant` label, so its viewer's stream would be refused, and
that shared cluster is not changed for a rehearsal.

| Check | Result |
|---|---|
| tenant-a's admin: create in the release namespace, stream in `serving` | `PERMISSION_DENIED` both; the object's generation unchanged |
| premium's viewer streams `serving/stub-llm` | one message, `READY` at generation 14, equal to the controller's status and condition |
| create r2 | generation 1 to 2; previous kept is r1's storage URI |
| its stream | `PROGRESSING` ("rollout in progress"), `PROGRESSING` ("waiting for old replicas to drain"), `READY` ("all replicas ready") |
| rollback | generation 3, storage URI r1, with an empty `release_id`, because r1 was applied with kubectl and never named |
| its stream | the same three states as the release |
| after each stream | last message equal to `kubectl get` of status and `Available`; the Deployment's Pod template runs that URI, rollout complete |
| second rollback | `FAILED_PRECONDITION`, "no release is kept to roll back to" |

Each streamed message is also checked against itself (state from its phase, condition at its own generation); that
check and the port probe were each run against a deliberately wrong input first and refused it.
Two runs before the recorded one failed for the rehearsal's own reasons and were not kept: a multi-platform image the
nodes could not import, and a port-forward the previous run's teardown had not stopped, which a probe that accepted an
`UNAVAILABLE` line as an answer let through to the first check.

### The tenant write path, on a cluster of its own

The script now always creates a kind cluster through `hack/lib/kind-owned.sh`, installs cert-manager, Kueue, the CRDs and
the operator with its webhooks (`config/operator-webhook`), all built from the commit under test, and deletes the
cluster at the end.
It checks that the webhooks answer before anything else: a server-side dry run of a Pod in the tenant's guarded
namespace must be admitted by `vgpupod.kb.io`, the call `kind-platform` answers "connection refused".
The release and the rollback are then made by the tenant's own admin, in the namespace the tenant's GPUQuotaPolicy
targets; the tenant's viewer and another tenant's admin are refused there.
The cluster-scoped objects the run creates carry a per-run suffix, are created with `kubectl create` only, and
teardown deletes only what create returned; a failed cleanup step fails the run.

Record: `hack/model-release/grpc-runs/20261217T042125Z-tenant/` (commit `bfb3170e`, the branch after the tenth review round's fixes), PASS.
Earlier passes at `b19585fa`, `61a4be10`, `8161d6c4`, `c12cfa55`, `4201a7df`, `3ff86221` and `bb8929e1` passed the same checks before the later fixes; they were
replaced by this one, and a run cut short by a full disk was removed without being kept.
How many `PROGRESSING` messages a stream holds depends on where the 200ms polls fall in the rollout, since a message is
sent only when the status changes; the run at `bb8929e1` held two states for the release where this one holds three.

| Check | Result |
|---|---|
| webhooks | `vgpupod.kb.io` registered and admitted a dry-run Pod in the guarded namespace |
| the viewer's create and rollback, the other tenant's create | `PERMISSION_DENIED` all three; the object's generation unchanged |
| the viewer streams the deployment | one message, `READY` at generation 1, equal to the controller's status and condition |
| the tenant admin's release of r2 | generation 2, r1 kept; stream `PROGRESSING` ("rollout in progress"), `PROGRESSING` ("waiting for old replicas to drain"), `READY` ("all replicas ready") |
| the tenant admin's rollback, naming the release's UID and generation 2 | generation 3, r1; stream `PROGRESSING` ("rollout in progress"), `PROGRESSING` ("waiting for old replicas to drain"), `READY` ("all replicas ready") |
| UID | the one `Release` returned, sent by the follow verbs, and the one in every streamed message |
| second rollback | `FAILED_PRECONDITION`, "no release is kept to roll back to" |
| cleanup | the run's role, binding and namespace deleted, then the cluster, which is named after the run; `kind get clusters` lists only `platform` |

## Weak points

- A release changes only what serves; it does not check that the new model is any good.
  That is the pipeline's gate (`2026-12-11-model-release-pipeline-design.md`).
- The history is one deep.
- A rollout longer than the stream cap needs the caller to reopen the stream.
- Each poll checks the namespace rule before and after it reads the object, and each check lists the cluster's
  GPUQuotaPolicies; that is two lists per poll per stream, and one more read of the namespace to see whether it is
  being deleted, acceptable for a release pipeline and not for a dashboard of many streams.
- The gRPC port was Basic authentication over plaintext when this was written; TLS came with #963 and
  signed tokens with #964 (`2026-12-23-grpc-identity-design.md`).
- The CI-driven release and rollback job of #944 is not built; this change is the API it would call.
