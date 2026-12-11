# Control API gRPC interface (Kotlin)

Status: design, 2026-12-11.
Scope: `services/control-api` only.
The Go gateway is not changed.

## Why a gRPC port at all

The control API answers REST today (`/api/v1/...`, HTTP Basic, `openapi.json`).
A component on the model-serving side that needs the same answers — "whose key is this and is it still good", "how much
has this tenant used" — would rather hold a typed, generated client with deadlines than hand-write JSON over HTTP.
gRPC gives it that, and the service side costs one adapter layer, because the domain services already exist.

## Boundary this does not move

The README's boundary stays as it is.
The gateway resolves keys on the inference hot path from the `gateway-api-keys` Secret through its informer, and the
control API is on the control path only: no inference request waits on it.

So the gRPC `ResolveKey` below is **not** a per-request validator for the gateway.
It reads Postgres, so it is unavailable whenever Postgres is, and putting it on the request path would make every
inference request depend on the database the README promises it does not depend on.
It is for control-path callers that check a key once, at a moment that may fail and be retried: a batch or
fine-tuning job submitter verifying the key it was handed before it queues work, a model-registry hook, or an operator
tool.

## Services

Two services, the slice a serving-side caller would use, and nothing that writes.
Issue, revoke and tenant creation stay REST-only: they are human or CI actions, they return a secret once, and they
carry the Secret publish step, which a second front end would have to repeat exactly.

| RPC | Domain call | Existing rule it reuses |
|---|---|---|
| `KeyService.ResolveKey` | `ApiKeyService.resolve(secret)` (new read, by `key_hash`) | the key is looked up by its SHA-256 only, as `KeyMaterial.hash`; a key of another tenant is as absent as an unknown one (`ApiKeyService.require`) |
| `UsageService.GetTenantUsage` | `UsageLedger.totals` | the `[from, to)` window and its 31-day cap, now in `UsageWindow` and shared with `UsageController` |
| `UsageService.StreamUsageRecords` | `UsageLedger.records` (new read) | the same window; rows of one tenant, ordered by `(ended_at, entry_id)` |

`ResolveKey` returns tenant, key id, scopes, version and status.
There are no per-key limits in this service's domain — rate limits live in the gateway — so the answer carries none,
rather than inventing them.

The two new reads are Java methods on the existing services, so REST could expose them later without a second copy.

### The .proto

`src/main/proto/gpuaas/controlapi/v1/control_api.proto`, package `gpuaas.controlapi.v1`:

```proto
service KeyService {
  rpc ResolveKey(ResolveKeyRequest) returns (ResolvedKey);
}

service UsageService {
  rpc GetTenantUsage(GetTenantUsageRequest) returns (TenantUsage);
  rpc StreamUsageRecords(StreamUsageRecordsRequest) returns (stream UsageRecord);
}
```

Times are `google.protobuf.Timestamp`; money is a decimal string (`cost_usd`), because the ledger stores
`NUMERIC(20, 12)` and a double would round it.
An absent cost (no price known) is an unset `optional string`, not `"0"`.

`StreamUsageRecords` is server streaming rather than paged, because the server already pages the ledger by a keyset
cursor and the client only has to read until the stream ends.
Cancellation between pages stops the reads.

## Coexistence with REST

```
REST controller (Java) ─┐
                        ├─> ApiKeyService / UsageLedger / TenantService (Java) ─> Postgres
gRPC service (Kotlin) ──┘
         └─ same Access checks, same Caller, same UserDetailsService
```

- Both front ends call the same Java services.
  The window rule moves out of `UsageController` into `usage/UsageWindow.java` so both use one copy.
- Kotlin and Java live in one Gradle module: `src/main/java`, `src/main/kotlin`, `src/main/proto`.
  Kotlin compiles against the Java classes; the generated Java and Kotlin stubs come from the protobuf Gradle plugin.
- The gRPC server is a Spring `SmartLifecycle` bean on its own port (default 9090, `CONTROL_API_GRPC_PORT`), started and
  stopped with the context, so the REST port, actuator and graceful shutdown are untouched.

## Authentication and authorisation

- The caller sends `authorization: Basic <base64 user:password>` as call metadata, the same accounts as REST.
- A server interceptor authenticates it with Spring Security's `DaoAuthenticationProvider` over the existing
  `UserDetailsService` and `PasswordEncoder` beans, so the password check is the REST one, not a re-implementation.
- No or bad credentials close the call `UNAUTHENTICATED` before any handler runs.
- Each handler then asks `security.Access` the same question the REST `@PreAuthorize` asks (`canRead`), so the
  permission table has one implementation.
- Like the REST port, the gRPC port is plaintext; TLS is the deployment's job for both and is not added here.

## Error mapping

| Domain error | gRPC status |
|---|---|
| no or bad credentials | `UNAUTHENTICATED` |
| `Access` refuses | `PERMISSION_DENIED` |
| `ApiException` 400 | `INVALID_ARGUMENT` |
| `ApiException` 404, unknown key, key of another tenant | `NOT_FOUND` |
| `ApiException` 409 | `ALREADY_EXISTS` |
| revoked key on `ResolveKey` | `FAILED_PRECONDITION` |
| database unreachable (`DataAccessResourceFailureException`, `TransientDataAccessException`) | `UNAVAILABLE` |
| server-side call cap reached | `DEADLINE_EXCEEDED` |
| anything else | `INTERNAL`, with no message, so an exception's text does not leak |

A revoked key is refused rather than answered with a status field, so a caller that forgets to read the field cannot
accept it.
It is `FAILED_PRECONDITION`, not `NOT_FOUND`, because the holder of the secret already knows the key exists and the
distinction tells an operator to issue a new key rather than to check for a typo.
A key of another tenant answers `NOT_FOUND` before revocation is considered, so a tenant-bound caller learns nothing
about another tenant's keys.

## Deadlines

- The client's deadline cancels the handler's coroutine (grpc-kotlin does this).
- Every blocking JDBC call runs in `runInterruptible(Dispatchers.IO)`, so a cancelled call interrupts the worker thread
  rather than leaving it parked.
  An interrupt does not abort a statement Postgres is already executing; that statement ends on its own or at the
  connection's timeout, and its result is discarded.
- A call with no deadline is capped by the server (`control-api.grpc.max-call-duration`, default 10s), because a
  caller that forgets a deadline should not hold a thread forever.
  The default is a setting, not a measurement.

## Tests

In-process server (`InProcessServerBuilder`) built from the same Spring beans and the same interceptor as production,
against the Testcontainers Postgres the suite already uses:

- success for each RPC;
- `UNAUTHENTICATED` with no and with wrong credentials;
- `NOT_FOUND` for an unknown key and for another tenant's key; `FAILED_PRECONDITION` for a revoked key;
- `PERMISSION_DENIED` for usage of another tenant;
- `DEADLINE_EXCEEDED` from a client deadline against a slowed service, and from the server cap with no client deadline,
  each also checking that the worker thread was interrupted;
- parity: `ResolveKey` against the REST key listing, and `GetTenantUsage` against `GET /api/v1/tenants/{t}/usage`, for
  the same input.

One mapping is broken deliberately to see a test fail, then restored.

## Deployment

The container exposes 9090 next to 8080; the kind manifest gains a `grpc` container port and Service port.
Nothing under `infra/aws` changes.

## Follow-ups, not in this change

- The gateway does not call this API and should not start calling `ResolveKey` per request (see the boundary above).
  If a serving-side Go component needs it, it generates a Go client from the same `.proto` (`buf` or `protoc-gen-go-grpc`)
  and calls it at job admission, with a deadline.
- gRPC health (`grpc.health.v1`) and server reflection are not added; the readiness probe stays on HTTP.
- TLS, for both ports.
- CI: the control API workflow already runs `./gradlew test`; the protoc and Kotlin compilers are fetched by Gradle, so
  no workflow change is needed beyond the README test count it already checks.
