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
when the caller sets them, `spec.image` and `spec.engine.vllm.modelRevision`.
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

## Streaming the rollout

`StreamRollout(deployment, generation)` sends a `RolloutStatus` each time the object's status changes and ends after
`READY` or `FAILED` for that generation.
The state is the console's reading (`rolloutState` in `web/console/src/screens/Deployments.tsx`): a status observed at
an older generation is `NOT_OBSERVED`, and otherwise the phase maps one to one (`Degraded` is `FAILED`).
Each message carries the controller's `Available` condition as it stands on the object, so a caller and the rehearsal
compare it with `kubectl` field for field.
A newer generation ends the stream `ABORTED` without a message, because the status then describes a spec the caller
did not ask about and a `READY` read off it would be a release that never served.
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
- within that namespace, a tenant-admin may release and roll back, and a viewer may only stream;
- a usage-reader is bound to no tenant and is refused;
- a tenant with no policy has no namespace and is refused, as the gateway routes it nowhere.

Every refusal is `PERMISSION_DENIED` with a fixed description, raised before the object is read, so a caller cannot
tell an absent deployment in another tenant's namespace from a present one.
The role rule is `Access.mayManageReleases`, next to the key rule it mirrors, so the permission table stays in one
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
| `ModelReleaseContractTest` (1) | every RPC, field number and type, and enum value number of the release API against `model-release-contract.txt` |
| `ModelReleaseGrpcTest` (13) | create, stream to `READY`, stream to `FAILED`, `ABORTED` on a newer generation, rollback, one-deep history, the preconditions, and cross-tenant refusal for every RPC, over an in-process server with the production interceptor against a fabric8 CRUD apiserver |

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

## Kind rehearsal

`hack/model-release/grpc-rehearse-kind.sh` runs on the long-lived `kind-platform` cluster, by context on every call,
and creates no cluster.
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

## Weak points

- A release changes only what serves; it does not check that the new model is any good.
  That is the pipeline's gate (`2026-12-11-model-release-pipeline-design.md`).
- The history is one deep.
- A rollout longer than the stream cap needs the caller to reopen the stream.
- Each poll re-checks the namespace rule, which lists the cluster's GPUQuotaPolicies; that is one list per poll per
  stream, acceptable for a release pipeline and not for a dashboard of many streams.
- The tenant-bound write path on a real apiserver and controller is not rehearsed on `kind-platform`, for the webhook
  reason above; it is covered by the CRUD-apiserver tests only.
