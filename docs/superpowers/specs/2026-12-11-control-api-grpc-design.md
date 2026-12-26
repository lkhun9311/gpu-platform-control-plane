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
| `KeyService.ResolveKey` | `ResolveKeyUseCase.resolve(caller, secret)` (new read, by `key_hash`) | the key is looked up by its SHA-256 only, as `KeyMaterial.hash`; a key of another tenant is as absent as an unknown one (`ApiKeyService.require`) |
| `UsageService.GetTenantUsage` | `TenantUsageQuery.markedUsage`, over `UsageLedger.totals` and `IngestMarks` | the `[from, to)` window and its 31-day cap, now in `UsageWindow` and shared with `UsageController`; the completeness mark read before the totals |
| `UsageService.StreamUsageRecords` | `TenantUsageQuery.records`, over `UsageRecordReader` (new read) | the same window; rows of one tenant, ordered by `(ended_at, entry_id)`, optionally after a `StreamPosition` |

`ResolveKey` returns tenant, key id, scopes, version and the display prefix; a revoked key is refused (see error mapping).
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

### Resuming a stream

`StreamUsageRecordsRequest.after` (field 3, a `StreamPosition` of `ended_at` and `entry_id`) starts the stream after
that row in the stream's own order; unset, it starts at the window's start.
The position is the same keyset cursor the server pages with (`UsagePosition`), so a resumed read costs the rows that
are left, not the window.
The comparison is Postgres's, so a caller never reproduces Postgres's collation of entry ids; it only sends back the
last row it kept.
An `after` without `ended_at` is `INVALID_ARGUMENT`.
A new field number on an existing message keeps the change compatible: an older client never sets it, and an older
server ignores it and sends the whole window, which a client can detect by a row at or before its position.

### How far the ledger is complete

A total is only as complete as the control API's copy of the gateways, and an elapsed time since the window ended says
nothing about whether the copy kept up.
`TenantUsage.ingested_through` (field 8) is what the copy can truthfully report:

- `UsagePuller` reads the clock before it asks a gateway for a page.
  When that page is short, the pass has reached the ledger's end, so every row the gateway's store held at that moment
  is now committed, and the source's mark (`ingest_cursors.caught_up_at`, migration `V2`) moves to that time.
  It is written after the page's rows commit, and it never moves back.
- A pass that fails, or stops at its page bound, does not move the mark, so a puller that stops succeeding stops
  claiming anything newer; the mark is the time of its last complete read, never a guess about the present.
- `ingested_through` is the earliest mark over every configured source, because any source may hold a tenant's next
  row; it is unset when no source is configured or any has never caught up.
- `markedUsage` reads the mark before the totals.
  A mark is written only after its rows commit, so totals read after it include them; the other order would let a pull
  landing between the two reads vouch for rows the totals missed.

The mark lives behind an outbound port (`usage/port/IngestMarks`, adapter `usage/persistence/JdbcIngestMarks`), as the
other new reads do, because the architecture test refuses new JDBC in core code.

## Approaches: how far to take ports and adapters

A second front end is the moment the question gets asked: is the control API layered (controller, service, JDBC) or
hexagonal (use-case ports in, repository ports out, adapters on both sides)?
Three answers were weighed.

**A. Keep it layered.**
The Kotlin gRPC service calls `ApiKeyService` and `UsageLedger` exactly as the controllers do.
It is the least code, but two things leak.
The services throw `ApiException(HttpStatus...)`, so the gRPC adapter would translate HTTP statuses into gRPC codes,
and a domain rule would be expressed in the vocabulary of one of its two front ends.
And the reconciliation lives in `UsageController`, so a second front end would either copy it or call a controller.

**B. Full hexagonal.**
Inbound use-case ports, outbound repository ports for keys and the ledger with the `JdbcClient` code as their adapter,
and a `domain / application / adapter.in.web / adapter.in.grpc / adapter.out.persistence` package tree per feature.
It was started and then cut back, for the outbound side in particular:

- There is one persistence implementation and no second one in sight.
  A repository interface with exactly one implementation is indirection a reader has to step through, not a seam
  anyone uses.
- The ledger's guarantees are Postgres's own: `ON CONFLICT`, the append-only triggers, `FOR UPDATE` on the cursor,
  `REPEATABLE READ` for the key snapshot.
  An in-memory fake of a repository port could not honour them, so the tests would keep running against real Postgres
  (Testcontainers) anyway, and the port would buy no faster test either.
- The SQL of one feature reads best together, next to the rule it implements; splitting it across a port and an
  adapter puts the rule (dedupe, conflict, cursor) in one file and its enforcement in another.
- The package re-layout would move every class and every test import for no behaviour change.

**C. Ports where a boundary pays (chosen as stage 1).**
Hexagonal at the inbound side and in the error vocabulary, layered behind that:

- Inbound use-case ports in `key/port` and `usage/port`, implemented by the existing services.
  REST and gRPC both call the ports; neither adapter holds a rule.
  The reconciliation moved from `UsageController` into `UsageService`, and the window rule into `UsageWindow`.
- Domain exceptions with no HTTP or gRPC type (`error/` base classes, feature subclasses such as
  `KeyNotFoundException`, `UnknownScopeException`, `KeyRevokedException`, `InvalidWindowException`).
  Each adapter maps them: `web/ErrorHandling` keeps today's exact REST statuses and bodies, `grpc/GrpcErrors` maps to
  gRPC codes.
- No outbound repository port for the existing code: services keep `JdbcClient` and their SQL.
  The two reads this change adds are the exception, and the architecture test is why: new JDBC in core code is a new
  violation, so `ResolveKey` reads through `key/port/ApiKeyByHash` (adapter `key/persistence/JdbcApiKeyByHash`) and
  the usage stream through `usage/port/UsageRecordReader` (adapter `usage/persistence/JdbcUsageRecordReader`).
  New code arrives in the target shape; old code waits for stage 2.
  The key adapter reads with `ApiKeyService.ROW` and `COLUMNS` rather than a copy; stage 2 moves them into the adapter
  with the rest of the key SQL.
  The mapping could not move to the adapter now, because `ApiKeyService` would then depend on an adapter, a new
  violation; the adapter depending on core is allowed.
- `KeySnapshotPublisher` stays the outbound port it already was, because it does have two implementations (the
  Kubernetes Secret and the disabled no-op) and a test fake.
- Per-feature packages stay; inside `key/` and `usage/` only `port/`, `web/` (the moved controller) and `grpc/` (the
  Kotlin adapter) are added.
  `tenant/`, `audit/` and `security/` are unchanged, except that `TenantService.require` now throws a domain
  `TenantNotFoundException` with the same message, so a missing tenant reaches gRPC without an HTTP type.
- An architecture test (ArchUnit) states the target rules for every feature, and freezes today's violations of them
  (see the migration plan below).

Where it stops, and why: the boundary that changed — a second front end — got a port; the boundary that did not — one
database — did not.
If a second store ever appears (a read replica for usage queries, say), the ledger is the place an outbound port would
go first, and the use-case ports already isolate the adapters from that change.

### What is still adapter-side

- Authorisation stays at the inbound adapters, as REST has it today (`@PreAuthorize`), and both adapters ask the one
  policy object `security.Access`.
  The exception is `ResolveKey`, whose "another tenant's key is as absent as an unknown one" is a rule of the use case
  and lives there.
- The REST issue and revoke handlers still call `KeySnapshotSync.publish()` after the use case returns, because the
  publish must run after the transaction commits.
  Moving that into a use case needs a non-transactional orchestrator around the transactional one; it is not needed by
  gRPC, which does not write, and is left as a follow-up.

## Migration plan

Hexagonal is adopted as a gradual migration, and this change is stage 1.
The architecture test (`ArchitectureTest`) holds the target rules for all features at once:

- core code (a feature's own package and its `port`) depends on no Spring web, servlet, gRPC, protobuf or JDBC type,
  and on no adapter package;
- a REST controller lives in its feature's `web` package, and a gRPC service in its feature's `grpc` package;
- a port depends only on core types;
- the REST and gRPC adapters do not depend on each other.

The rules are wrapped in ArchUnit's `FreezingArchRule`.
Every violation that exists when a rule is first frozen is recorded in the committed store
(`services/control-api/src/test/resources/archunit_store`), and only those pass.
A new violation fails the build, and a violation that is fixed drops out of the store on the next run, so the store
can only shrink.
**The number of frozen violations is the progress measure of the migration**; the count at the end of stage 1 is in
the commit that freezes it and in the README.

| Stage | Scope | Frozen violations it removes |
|---|---|---|
| 1 (this change) | Domain exceptions; inbound use-case ports for key and usage; REST controllers moved to `key/web`, `usage/web`; Kotlin gRPC adapters in `key/grpc`, `usage/grpc`; the two new reads behind narrow outbound ports | the HTTP types in the key and usage services, and the controllers outside `web` for key and usage, before the store was first written |
| 2 | Outbound repository ports and JDBC adapters for key and usage, with in-memory fakes, so the business rules (scope check, revoke idempotency, duplicate and conflict detection, cursor moves) get fast unit tests and the Testcontainers tests shrink to adapter tests | `JdbcClient` and `java.sql` in `ApiKeyService`, `KeySnapshotSync`, `UsageLedger` |
| 3 | Tenant and audit get the same treatment: ports, a web adapter package, a persistence adapter | the `tenant` and `audit` entries |
| 4 | The package layout (`domain / application / adapter.in.web / adapter.in.grpc / adapter.out.persistence`), with the rules tightened to it; the frozen store at zero, and the freeze removed | whatever is left |

Adding a constructor parameter to `ApiKeyService` changed the text of one frozen violation (its `JdbcClient`
parameter), which ArchUnit matches by text, so the store was refrozen once in the gRPC commit.
That refreeze was checked to be a one-for-one swap of that line, with every other entry equal once line numbers are
ignored; a refreeze is otherwise how the ratchet would be defeated, so each one should be reviewed as such.

Stage 2 is where option B's objection is answered rather than ignored: the port becomes worth its indirection when a
fake behind it lets the rules be tested without Postgres, and the Postgres guarantees keep their own adapter tests.

## Coexistence with REST

```
key/web, usage/web (Java REST) ──┐                         ┌─> ApiKeyService ─┐
                                 ├─> key/port, usage/port ─┤                  ├─> JdbcClient ─> Postgres
key/grpc, usage/grpc (Kotlin) ───┘                         └─> UsageService ──┘
both ask security.Access; both authenticate against the same UserDetailsService
```

- Kotlin and Java live in one Gradle module: `src/main/java`, `src/main/kotlin`, `src/main/proto`.
  Kotlin compiles against the Java classes; the generated Java and Kotlin stubs come from the protobuf Gradle plugin.
- The gRPC server is a Spring `SmartLifecycle` bean on its own port (default 9090, `CONTROL_API_GRPC_PORT`), started and
  stopped with the context, so the REST port, actuator and graceful shutdown are untouched.
- The REST response shapes do not change; `OpenApiSpecTest` compares the served spec with `openapi.json` and must stay
  green without regenerating it.

## Authentication and authorisation

- The caller sends `authorization: Basic <base64 user:password>` as call metadata, the same accounts as REST.
  Since #964 callers send a signed token instead, and passwords need `CONTROL_API_GRPC_BASIC_AUTH`
  (`2026-12-23-grpc-identity-design.md`).
- A server interceptor authenticates it with Spring Security's `DaoAuthenticationProvider` over the existing
  `UserDetailsService` and `PasswordEncoder` beans, so the password check is the REST one, not a re-implementation.
- No or bad credentials close the call `UNAUTHENTICATED` before any handler runs.
- Each handler then asks `security.Access` the same question the REST `@PreAuthorize` asks (`canReadUsage` for the
  usage RPCs), so the permission table has one implementation.
- A fourth role, `USAGE_READER`, reads every tenant's usage totals and records over both ports and nothing else: not
  keys, tenant detail, the audit log, or any write.
  It is the account billing reads as, so billing no longer needs an admin account that could also issue and revoke
  keys and create tenants.
  It names no tenant, like an admin; `ResolveKey` treats it as bound to none, so every key is `NOT_FOUND` to it.
- Like the REST port, the gRPC port is plaintext; TLS is the deployment's job for both and is not added here.
  Since #963 the gRPC port serves TLS (`2026-12-23-grpc-identity-design.md`); the REST port is still plaintext.

## Error mapping

| Domain error | gRPC status |
|---|---|
| no or bad credentials | `UNAUTHENTICATED` |
| `Access` refuses | `PERMISSION_DENIED` |
| `InvalidRequestException` (unknown scope, bad window) | `INVALID_ARGUMENT` |
| `NotFoundException` (unknown tenant, source, key, or another tenant's key) | `NOT_FOUND` |
| `KeyRevokedException` on `ResolveKey` | `FAILED_PRECONDITION` |
| database unreachable (`DataAccessResourceFailureException`, `TransientDataAccessException`) | `UNAVAILABLE` |
| a `Timestamp` outside 0001-01-01..9999-12-31 or with nanos outside 0..999999999, or an `after` without `ended_at` | `INVALID_ARGUMENT` |
| server-side call cap or stream cap reached, or Postgres cancelled the statement at it (SQLState 57014) | `DEADLINE_EXCEEDED` |
| anything else | `INTERNAL`, with no message, so an exception's text does not leak |

A revoked key is refused rather than answered with a status field, so a caller that forgets to read the field cannot
accept it.
It is `FAILED_PRECONDITION`, not `NOT_FOUND`, because the holder of the secret already knows the key exists and the
distinction tells an operator to issue a new key rather than to check for a typo.
A key of another tenant answers `NOT_FOUND` before revocation is considered, so a tenant-bound caller learns nothing
about another tenant's keys.

## Deadlines

A first version bounded only the coroutine: `withTimeout` around `runInterruptible(Dispatchers.IO)`.
This did not reach the database: an interrupt does not stop a PostgreSQL socket read, so a stalled query kept its
pooled connection after the caller had been answered.
The deadline now reaches Postgres:

- The budget of a call is the shorter of the server cap (`control-api.grpc.max-call-duration`, default 10s, a setting)
  and what is left of the caller's gRPC deadline.
- Every call runs in one read-only transaction whose first statement is
  `SELECT set_config('statement_timeout', '<budget>ms', true)`, and the use cases join that transaction.
  Postgres cancels any statement that outlives it, with SQLState 57014, which maps to `DEADLINE_EXCEEDED`.
- `SET LOCAL` (through `set_config`, because `SET` takes no bind parameter) was chosen over JDBC's
  `Statement.setQueryTimeout`.
  The JDBC timeout is whole seconds, so a sub-second deadline would round up to a second.
  pgjdbc enforces it from a client-side timer that sends a cancel over a second connection, whereas `statement_timeout`
  is enforced by the server running the statement.
  A transaction-local setting ends with the transaction, so it cannot leak to the connection's next borrower.
- The coroutine timeout stays as a backstop, one second (`DomainCalls.GRACE`, a setting) above the statement timeout,
  so that the database's cancel normally ends the call first and the worker is not interrupted inside JDBC.
  A failure after the backstop fires is still reported as `DEADLINE_EXCEEDED`, not `INTERNAL`.
- The last backstop is pgjdbc's `socketTimeout` (60s, a setting, in `application.yaml`), which drops a connection whose
  socket stays silent, for the case where the database cannot even answer a cancel.

A stream has a bound of its own, because a caller with no deadline would otherwise hold a worker and a connection for
as long as the rows last:

- `control-api.grpc.max-stream-duration` (default 5 min, a setting, not a measurement) bounds the whole
  `StreamUsageRecords` call; startup refuses a value below `max-call-duration`, since one page may take that long.
- Each page read gets the shortest of the page cap, the caller's remaining deadline and what is left of the stream's
  bound, so Postgres cancels a page that would outlive the stream.
- A page that comes back after the bound is not sent.
  The stream then ends `DEADLINE_EXCEEDED` behind the rows already sent, so the caller can resume with `after` from the
  last row it received.
- A coroutine timeout one `GRACE` past the bound is the backstop for what the database cannot cancel, such as a client
  too slow to take the rows.

## Wire validation

A `google.protobuf.Timestamp` is checked with protobuf-java-util's `Timestamps.isValid` before it is converted.
Without the check, nanos of a second or more were carried into the seconds, and a second past 9999-12-31 was read as a
year Java can hold, so a malformed window was answered as if it were a real one.

## Tests

In-process server (`InProcessServerBuilder`) built from the same Spring beans and the same interceptor as production,
against the Testcontainers Postgres the suite already uses:

- success for each RPC;
- `UNAUTHENTICATED` with no and with wrong credentials;
- `NOT_FOUND` for an unknown key and for another tenant's key; `FAILED_PRECONDITION` for a revoked key;
- `PERMISSION_DENIED` for usage of another tenant;
- `DEADLINE_EXCEEDED` from a client deadline against a slowed service, and from the server cap with no client deadline,
  each also checking that the worker thread was interrupted;
- against a real stall: another connection holds `LOCK TABLE api_keys IN ACCESS EXCLUSIVE MODE`, so the resolve query
  waits in Postgres; with the server cap, and separately with a client deadline, the call ends `DEADLINE_EXCEEDED`,
  the pool's active connections return to their count before the call, and `pg_stat_activity` shows no resolve query
  still running;
- `INVALID_ARGUMENT` for out-of-range nanos and for an out-of-range second, the latter on both usage RPCs;
- the stream cap: a page source that never runs out and takes 300 ms a page, against a 1 s cap and no client deadline,
  ends `DEADLINE_EXCEEDED` with every row of the pages read before the cap delivered first, in order, and nothing of
  the page that crossed it;
- resume: a position inside a group of rows sharing one end time returns exactly the rows after it, and the ledger
  hands the stream only those 7 of 11 rows;
- the completeness mark: it moves only when a pass reaches a ledger's end, stays through a failed pass, never moves
  back, and is unknown while any configured source has never caught up; the totals carry the earliest;
- the usage-reader: reads usage of every tenant on both ports, is refused every write and every other read (ten
  refusals in `PermissionTest`), and resolves no key;
- parity: `ResolveKey` against the REST key listing, and `GetTenantUsage` against `GET /api/v1/tenants/{t}/usage`, for
  the same input.

One mapping is broken deliberately to see a test fail, then restored; the architecture test is broken once the same way.
The later fixes were each broken once on the committed code, the whole suite run, and the file restored:

| Break | Result |
|---|---|
| stream cap set out of reach | red: the stream-cap test hit its own 30 s timeout |
| `after` ignored | red: the resume test and the missing-`ended_at` test |
| the mark moved after every page, short or not | red: the mark test |
| the latest mark answered instead of the earliest | red: the totals mark test |
| `canReadUsage` reduced to `canRead` | red: the usage-reader tests, REST and gRPC |
| `canRead` widened to the usage-reader | red: two refused reads in `PermissionTest`, and `ResolveKey` answered it |
| `key_prefix` mapped from another column in the shared row mapping | green at first, because both reads now share the mapping and agreed; a check of the prefix against the secret was added, and it turned red |
The deadline fix was broken by removing the `set_config` statement (both stall tests red) and by removing the 57014
mapping (the server-cap stall test red, `UNAVAILABLE`); the timestamp check was broken once for nanos and once for
seconds, each turning its own test red.

## Weak points

- `statement_timeout` limits each statement, so a call of several statements could spend up to that many times its
  budget in the database; every use case behind the gRPC port runs one or two short statements.
- The stream cap's coroutine backstop, for a client too slow to take the rows, is not separately tested; the test
  covers a slow page source only.
- Graceful shutdown waits `max-call-duration`, not the stream cap, so a shutdown can cut a long stream; its reader
  resumes with `after`.
- `ingested_through` covers rows in a gateway's own store when it was read; a row still in the gateway's memory queue
  or spool is not covered, and the mark is the control API's clock compared with the gateway's `ended_at`, so it
  assumes the two clocks agree.
- The startup refusal of a usage-reader that names a tenant is not tested.
- The stall tests use a table lock, which stalls the query before execution; a query that is slow while executing is
  cancelled by the same setting but is not separately tested.
- The REST port is plaintext (the gRPC port was too until #963), there is no rate limit on Basic attempts, and gRPC has no health or reflection service.
- The REST issue and revoke handlers still call `KeySnapshotSync.publish()` after the use case.
- The key adapter depends on `ApiKeyService` for its row mapping until stage 2 moves the mapping into the adapter.

## Deployment

The container exposes 9090 next to 8080; the kind manifest gains a `grpc` container port and Service port.
Nothing under `infra/aws` changes.

## Follow-ups, not in this change

- The gateway does not call this API and should not start calling `ResolveKey` per request (see the boundary above).
  If a serving-side Go component needs it, it generates a Go client from the same `.proto` (`buf` or `protoc-gen-go-grpc`)
  and calls it at job admission, with a deadline.
- gRPC health (`grpc.health.v1`) and server reflection are not added; the readiness probe stays on HTTP.
- TLS for the REST port; the gRPC port has it since #963.
- CI: the control API workflow already runs `./gradlew test`; the protoc and Kotlin compilers are fetched by Gradle, so
  no workflow change is needed beyond the README test count it already checks.
