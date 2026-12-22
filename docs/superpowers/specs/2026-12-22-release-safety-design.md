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
The last 16 operations are kept, fewer when they would pass 32 KiB, because all annotations of an object share 256 KiB.
One operation that does not fit in 32 KiB alone is `INVALID_ARGUMENT`, before anything is sent.
There is no clock in it.
Forgetting an ID must not allow a second write, so **an operation ID requires the expected release**: a retry whose ID
was forgotten is then stale by its own precondition and ends `ABORTED`.
A deleted object takes its record with it, and the UID in the precondition refuses the retry on its successor.

**The same ID with a different request** is `INVALID_ARGUMENT`.
It is not `ALREADY_EXISTS`, which this API answers when the spec already serves the release and which a pipeline may
read as success.
The caller's account is part of the request's hash, so one caller is never given another's result.

**A caller that omits both** gets what it got before: the write is guarded against a change during the call and not
against one before it.
Requiring the fields would break every existing caller on a field it does not know; the audit record of #962 says which
calls carried a precondition.
A server that predates the fields ignores them, so `Release` echoes `operation_id`: an empty echo tells a caller that
its precondition was not looked at.
