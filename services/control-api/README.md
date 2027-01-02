# Control API

A Java 21 Spring Boot service for tenants, API keys, the usage ledger and the audit log.
It is on the control path only: no inference request waits on it, and none fails when it or its Postgres is down.

## Boundary

| Concern | Owner | Why there |
|---|---|---|
| Key validation, rate limit, admission, routing, SSE | Go gateway | Hot path; it reads keys from its informer cache, not from a service |
| Tenants, key issue and revoke, usage ledger, audit log | Control API | Durable, audited state that changes rarely |

### Keys: the API writes the Secret the gateway already watches

The gateway already resolves keys from the `gateway-api-keys` Secret through a namespace- and name-scoped informer
(`internal/gateway/server.go` `NewCache`, `internal/gateway/tenant.go`).
The control API writes that Secret; the gateway change is only a second lookup form.

- The API stores a key as the SHA-256 of its secret (`api_keys.key_hash`), with scopes and a per-key version.
  The secret is returned once, by the issue call.
- The Secret holds `sha256-<hex>` entries whose value is the tenant.
  The gateway hashes the presented key and looks that entry up first, then the old plaintext form.
  A caller presenting an entry's name (the hash) is refused, so reading the Secret does not yield a credential.
- Every key change bumps `key_snapshot_state.version` in the same transaction.
  The publisher reads the version and the active `inference` keys in one REPEATABLE READ snapshot, writes them with the
  Secret's resourceVersion (409 retries), and records the version in the annotation
  `control-api.gpuaas.io/key-snapshot-version`.
  An older version never overwrites a newer one, so a slow writer cannot bring a revoked key back.
- Plaintext entries an operator added by hand are carried over untouched.
- It publishes right after each change and again every `resync` (15s), so a failed write is repaired by the next pass.
  That timer has a thread of its own, so a usage pull that waits on a gateway does not hold it up.
  A pass that cannot read the database writes nothing, so a database outage leaves the last snapshot in place.

Why a Secret rather than the gateway pulling a versioned snapshot over HTTP: the gateway already watches this Secret,
so the hot path gains no new client, no new failure mode and no new startup dependency.
The apiserver is the durable last good snapshot: a gateway that restarts while the API is down still loads every key.
A pull design would need the gateway to persist its own last good copy to survive that same restart.

### Usage: the API pulls the gateway's ledger by cursor

The gateway already records every request in its SQLite ledger (`internal/usage`) off the request path.
It now also serves `GET /usage/records?after=<seq>&limit=<n>` on the metrics port, behind the usage token:
rows in rowid order, the file's random `ledgerId`, and `maxSeq`.

- The API keeps one cursor per source (`ingest_cursors`) and moves it in the same transaction as the rows it covers.
- Rows are keyed by the gateway's `entryId`, minted per handling of a request.
  The caller's `X-Request-Id` is not the key: a client that retries with the same id was served twice.
- A duplicate (same entry, same content) inserts nothing; a conflicting copy goes to `usage_conflicts` and the first
  copy stays.
  Order does not matter, because every total is a sum over distinct entries.
- A new `ledgerId`, or a `maxSeq` below the cursor, means the gateway's file was replaced; the API reads it from 0
  again, which the entry key makes harmless.
- `usage_ledger` and `audit_log` are append-only in Postgres itself (triggers refuse UPDATE, DELETE and TRUNCATE).
- `GET /api/v1/usage/reconciliation` pulls the source, then compares per-tenant requests and tokens with the gateway's
  own `/usage` report for the same window.

The gateway never calls the API, so the API being down only delays its copy.

A row can carry `cachedInputTokens`, how many of its input tokens the engine read from its prefix cache.
It is null when the engine did not report it, which is also every row from before migration V10, and 0 is a reported miss.
Two copies of a row conflict over it only when both carry it and the numbers differ.
`GET /api/v1/tenants/{t}/usage` sums it under `cachedInput`, with the input tokens of the same rows and the number of rows that carry no count.
It is not on the gRPC stream, because no price depends on it.

### A tenant's monthly budget

`GET /api/v1/tenants/{t}/budget` answers what a tenant plans to spend in a calendar month in UTC, and `PUT` with `{"monthlyUsd": ...}` sets it, or takes it away with null.
Only an administrator sets one, and every change is in the audit log as `budget.set`.

The budget is for display: nothing is refused or slowed by it.
That is why it is a row here and not a field of the `GPUQuotaPolicy`, whose every limit the gateway or the operator enforces.
It is not in billing either, because there only the rating job writes, and no person.
The amount it is compared with comes from billing (`GET /invoices/{tenant}/charged`), so changing a budget never changes a charge.

### Reading every gateway replica

Replicas do not share a ledger, so each one is a source with a cursor, a watermark and gaps of its own.
`config/gateway-ha-metered` runs them as a StatefulSet, whose Pods keep their names, addresses and volumes, and one entry
here reads them all:

```yaml
control-api:
  usage:
    replicated-sources:
      - name: gateway            # the StatefulSet's name; replica i is the source gateway-<i>
        replicas: 3
        url: "http://{replica}.gateway-replicas.gpu-platform-control-plane-system.svc:8081"
        token-file: /etc/usage-token/token
```

A window is complete only once every source has been read past its end, so what matters is what happens when the number of
replicas changes:

- **More replicas than `replicas` says.** Each pass asks the cluster's DNS for the next few names, records what it finds
  before it reads anything, and reads it.
  A new replica's file was created inside some billing window, and nothing before it can be vouched for, so an invoice
  whose window is open then needs a settlement for the gap `before:<ledger>`.
- **Fewer replicas.** The one that is gone still holds every window after its last read, because its volume may have rows
  that nobody read.
  Scaling back up reads them.
  To let it go for good, an administrator says when it stopped:

```
POST /api/v1/usage/sources/gateway-2/retire   {"stoppedAt": "2026-11-03T10:15:00Z", "reason": "scaled to two"}
```

  Windows after `stoppedAt` are free of it at once.
  The span from its last read to `stoppedAt` becomes a gap, which holds the invoices it overlaps until it is settled.
  A source is refused with 409 while it is configured or its name has an address, and when it gave a row that ended at
  `stoppedAt` or later.
  A `stoppedAt` before 1970 or at it says that the source never served, as for a name that was a mistake, and leaves no gap.
- **A replica that comes back** is read from where it was, and its retirement is taken back.
  Its gap stays, so a window it overlaps still needs the decision.

`GET /api/v1/usage/sources` lists every source with whether it holds invoices, and the log names each unconfigured one
once.
Moving from a single `sources` entry to `replicated-sources` leaves the old name behind, and it is retired the same way.
A source whose URL is a Service in front of several replicas would mix their ledgers, so an entry without `{replica}` in
its URL, or two sources of one name, stops the start.
So does a source that has the name of any replica, even of one that does not run yet.

### Settling usage the ledger cannot establish

A gap (`ingest_gaps`) is a span in which rows of one gateway may be missing: time before its ledger file was created, a
replaced file, rows pruned unread, records the gateway counted lost, or a replica retired with rows unread.
An invoice that overlaps one stays open, because nothing can bring the rows back.
An administrator can decide to close it as it is:

1. `GET /api/v1/tenants/{t}/usage/gaps?from=&to=` lists the gaps that overlap the window.
2. `POST /api/v1/tenants/{t}/usage/settlements` settles one of them for that tenant and window:

```json
{"source": "gateway", "gapKey": "before:4f1c", "from": "2026-11-01T00:00:00Z", "to": "2026-11-02T00:00:00Z",
 "adjustment": "1.25", "unit": "USD", "reason": "the volume was lost in the move"}
```

- `from` and `to` are the invoice's own window; a decision for another window is not used for it.
  Its bounds follow the rule in "Windows" below.
- `adjustment` is what the invoice adds and is never negative; `0` accepts the usage as it was recorded.
  It is money and not tokens, because a gap does not say which model was used, and billing prices by model.
- A decision is never changed or taken back, by the database's own rule, so of two callers the second gets a 409.
- A gap with no end yet is refused with 409, and one outside the window with 400.
- Served requests without an engine token count also keep an invoice open.
  Billing reports how many there are, and `"uncountedRequests": 3` in place of `source` and `gapKey` settles exactly that
  many; if another arrives later, the new number needs a decision of its own.
- `GET /api/v1/tenants/{t}/usage/settlements?from=&to=` lists the decisions for a window, for the tenant too.
- Each decision writes one `usage.settle` row to the audit log in the same transaction.

The gap itself is never changed, and `ingested_through` still stops at it.
`GetTenantUsage` reports the time that holds with the settled gaps accepted as `settled_through`, beside the
`settlements` it needs, so a client that knows neither field sees the window as incomplete as before.
This API does not know which invoices are final: a decision for a finalized window is stored here, and billing never
applies it.

## Roles

| | admin | tenant-admin | viewer | usage-reader |
|---|---|---|---|---|
| Create tenants, read the whole audit log, key-snapshot status, reconcile, pull | yes | no | no | no |
| Settle a usage gap, list and retire usage sources | yes | no | no | no |
| Issue and revoke keys | any tenant | own tenant | no | no |
| Read keys (never the secret or hash), tenant detail | any tenant | own tenant | own tenant | no |
| Read a tenant's deployments and its own part of the audit log, in the fields the design document lists | any tenant | own tenant | own tenant | no |
| Chat in the console's playground, which the tenant pays for | no | own tenant | no | no |
| Read usage totals and records (REST and gRPC), one request's records, gaps and settlements | any tenant | own tenant | own tenant | any tenant |

A tenant's own accounts get the same routes with these fields less, over REST and gRPC alike:

| Answer | Fields a tenant gets | Fields only the platform's accounts get |
|---|---|---|
| tenant | `id`, `displayName`, `createdAt` | `createdBy` |
| key | `id`, `tenantId`, `keyPrefix`, `scopes`, `version`, `status`, `createdAt`, `revokedAt` | `createdBy`, `revokedBy` |
| key issued or revoked | `key`, `secret`, `published` | `snapshotVersion` |
| one request's records | `requestId`, `entries`, `truncated` | `sources`, and `source` of an entry |
| usage gap | `from`, `to` | `source`, `key`, `records`, `reason` |
| settlement | `tenant`, `from`, `to`, `uncountedRequests`, `adjustment`, `unit`, `settledAt` | `id`, `source`, `gapKey`, `reason`, `settledBy` |

A settlement whose `uncountedRequests` is null was made on a gap.
Over gRPC the fields a tenant does not get are empty, and `gap` is still set so that the subject is known.
A request id that the tenant never used answers with no entries, whether or not another tenant used it.
No entry does not prove that nothing happened: the copy may be behind, and `usage/gaps` names the spans it may be short in.
`web/TenantAnswers.java` decides this in one place, and an answer of a type it does not list is an error and is not sent to a tenant.

The usage-reader (`USAGE_READER`) is the role billing reads as: it rates every tenant, and an admin account would
also let it issue and revoke keys and create tenants.
Like an admin it names no tenant; an account list that gives it one is refused at startup.

A 401 carries no `WWW-Authenticate: Basic` challenge, so a browser never caches the credential and a forged
cross-site POST has nothing to ride on; that is why CSRF tokens are off on this stateless API.
REST takes a person's sign-in token as `Authorization: Bearer ...` (the `PERSON` issuer under "Callers" below) or HTTP
Basic over a configured account list, and gRPC callers send signed tokens.
A REST token that proves nobody is a 401, a proven person whom nobody has bound is a 403, and issuer keys that cannot be
read are a 503.
A `PIPELINE` or `WORKLOAD` token is a 401 on REST, because REST issues keys and gRPC does not.
`GET /api/v1/me` tells a caller whether it is an admin, which tenant it is bound to and whether it may chat with that
tenant's models in the console's playground, which takes the right to issue the tenant's keys; the console asks it
(`docs/superpowers/specs/2026-12-26-console-oidc-sign-in-design.md`).
Every decision is made in `security/Access.java` on the resolved caller, whichever way it was authenticated.

## API

`openapi.json` is the served spec; `OpenApiSpecTest` fails when they differ (`./gradlew test -DupdateOpenApi=true`
rewrites it).

## Windows

Every usage window is made by `UsageWindow`, so REST and gRPC refuse the same ones: an empty or inverted window, one longer
than 31 days, and one with a bound finer than a microsecond.
PostgreSQL rounds a time to the microsecond, so a window that starts 100 ns after a row would otherwise count that row.
A bound the service makes itself, for an end left out, is cut to the microsecond and never refused.
The position a stream resumes `after` follows the same rule.

## Metrics

`GET /actuator/prometheus` on the management port (`CONTROL_API_MANAGEMENT_PORT`, 8081) gives the service's meters: the HTTP
requests by route and status, the JVM, the connection pool and the timers.
`config/prometheus/control_api_monitor.yaml` scrapes it through the Service `control-api-metrics`, and the Service callers
use does not name that port.

- The port answers health and metrics without a credential, as the gateway's metrics port does, and serves no other endpoint
  of the actuator and nothing of the API.
- On the REST port there are no metrics, and `/livez` and `/readyz` are the probes; `/actuator/health` is on the management
  port only.
- Set to the REST port, the management port gives the metrics to nobody.
- The gRPC calls are not in these series, and no dashboard or alert reads them yet.
- `MetricsScrapeTest` holds the monitor, the Service, the Pod and the port to each other; no cluster has scraped this yet.
- No NetworkPolicy of this repository selects this Pod, so none keeps Prometheus out; one that is added must admit it to 8081.

## Tracing

Off by default.
`MANAGEMENT_TRACING_ENABLED=true` turns it on and `MANAGEMENT_OTLP_TRACING_ENDPOINT` names the OTLP/gRPC collector; with no endpoint nothing is exported.
It is Spring Boot's Micrometer Tracing over the OpenTelemetry bridge, parent-based sampling at probability 1.0 and baggage off.
Unlike the gateway's inference port, a caller's `traceparent` is honoured before authentication, so an unauthenticated caller can choose the parent and, with a sampled flag of 00, keep its request out of the trace backend.

- Inbound HTTP requests are server spans, and a caller's `traceparent` is their parent.
- Each JDBC connection, statement and result set is a span (`datasource-micrometer`); statements are recorded with their `?` placeholders, not their values.
- The gateway reads (`GET /usage/records`, `GET /usage`) are client spans, and the gateway's `gateway.usage` span is their child, so a reconciliation is one trace across both services.
- The Secret write is a `publish key snapshot` span, and its apiserver requests carry `traceparent` on their first attempt; a retry the client runs on another thread may not.

The gateway never calls this API, so the link runs one way only.
`hack/control-api-tracing-kind.sh` records one key issue and one reconciliation on kind; the run in
`hack/control-api-tracing-kind-20261207T073825Z/` holds both traces, their trees and the image digests.
That run is kind with no GPU and no inference backend, so its durations say nothing about EKS.

## Structure

The key and usage features are being moved to ports and adapters in stages; the plan and the reasons it stops where it
does are in `docs/superpowers/specs/2026-12-11-control-api-grpc-design.md`.

- `key/port`, `usage/port`: the use cases the front ends call, implemented by `ApiKeyService` and `UsageService`.
- `key/web`, `usage/web`: the REST controllers, which hold routing and authorisation only.
- `key/grpc`, `usage/grpc`: the Kotlin gRPC services over the same ports; `grpc/` holds the server, auth and error
  mapping they share.
- `audit/port`, `release/port`: also the two reads a tenant's people have of themselves, implemented by
  `AuditPagesService` and `TenantDeploymentsService`, which build every answer field by field.
  `docs/superpowers/specs/2026-12-28-tenant-screens-design.md` lists what is shown, what is left out and why.
- `key/persistence`, `usage/persistence`: the JDBC adapters of the reads the gRPC work added and of the ingest
  completeness mark; the older SQL is still in the services, and the key adapter reads with `ApiKeyService`'s row
  mapping rather than a copy.
- Services throw domain exceptions (`error/`, and per feature) with no HTTP type; `web/ErrorHandling` maps them.
- `ArchitectureTest` states the target layering for every feature and freezes today's violations of it in
  `src/test/resources/archunit_store`.
  Only those pass; a new one fails the build, and a fixed one leaves the store on the next run.
  The store's violation count is the migration's progress measure.

## gRPC

A second front end in Kotlin on port 9090 (`CONTROL_API_GRPC_PORT`, off with `CONTROL_API_GRPC_ENABLED=false`),
for control-path callers on the model-serving side; the schema is `src/main/proto/gpuaas/controlapi/v1/control_api.proto`.
Key and usage RPCs only read; the release RPCs write one thing, the model an InferenceDeployment serves.

- `KeyService.ResolveKey`: whose key a secret is.
  It reads Postgres, so it is not for the per-request inference path, which keeps reading the gateway's Secret.
- `UsageService.GetTenantUsage`: the same answer as `GET /api/v1/tenants/{t}/usage`, plus `ingested_through`: the
  earliest of the watermarks each source that is not retired sent with the last page that read its ledger to its end, unset
  while any has never sent one.
  A gateway's watermark stays below every record still queued in its recorder, so a record that lands in its ledger
  after the read cannot end before it.
  A caller that must not undercount, such as billing, waits until it passes the window's end.
  `settled_through` and `settlements` carry an administrator's decisions, as "Settling usage" above says.
- `UsageService.StreamUsageRecords`: one tenant's ledger rows in a window, streamed a page at a time.
  `after` resumes after a row's `(ended_at, entry_id)`, compared by the server, so a reader that kept its last row
  does not read the window again.
- `ModelReleaseService.CreateRelease`, `StreamRollout`, `RollbackRelease`: a release is a write of
  `spec.model.storageUri` (and optionally `spec.image`, `modelRevision` of `spec.engine.vllm` or `spec.engine.triton`) that the InferenceDeployment
  controller rolls out as it does any spec change; the replaced release is kept in an annotation as the one rollback
  target, and the stream reports the controller's own phase and `Available` condition for one generation.
  A tenant-bound caller may name only the namespace its tenant's GPUQuotaPolicy targets, by the gateway's rule, whose
  `platform.lkhun9311.github.io/tenant` label names the same tenant, and may write only where no other tenant's policy
  targets it.
  The stream reports `READY` only after every serving replica, asked through the gateway with the tenant's own key,
  answered with the release; a replica that serves something else keeps it at `SERVED_MISMATCH` and is named, and a
  check that could not run is `UNVERIFIED`.
  It is `UNVERIFIED` as well, with the gateway's reason, while the gateway refuses the deployment's requests because its
  endpoint picker has no ready Pod or is held by something else, although every replica serves the release.
  So it is while the Service can send a request to an endpoint nobody could ask, such as one that names no Pod.
  Gateway and control API are upgraded together, because the answer between them is read whole.
  The check needs `CONTROL_API_GRPC_RELEASE_GATEWAY_URL` (the gateway's tenant-facing URL) on the server and `tenant_api_key` in
  the request, and without either the stream ends `UNVERIFIED`; set both before upgrading a pipeline that waits for
  `READY`.
  Use an `https` URL where others can read the network to the gateway, because the key crosses it; the server warns at
  start about an `http` one.
  `docs/superpowers/specs/2026-12-26-served-revision-check-design.md` has what is compared and its limits.
  A Triton engine names no address and no revision, so its replica is read from the `model.json` its Pod was created with
  (`docs/superpowers/specs/2026-12-28-triton-served-revision-design.md`).
  Writes need the label `platform.lkhun9311.github.io/release-owner=control-api` on the object, which its owner sets
  and the API never does; label the objects the API already releases before upgrading to this version, because an
  unlabelled one is refused, its rollback included.
  Each write call, refused or not, ends as one `release.outcome` row in the audit log, and a write is announced there by
  a `release.intent` row before it is sent, so a release is refused `UNAVAILABLE` while Postgres is down.
  When the process dies in between, or the apiserver's answer is lost, a reconciler completes the row from the object
  after `CONTROL_API_GRPC_RELEASE_SETTLE_AFTER` (2m), as `APPLIED`, `NOT_APPLIED`, or `UNDECIDABLE` when the object no
  longer says.
  Writes are refused on an object Argo CD tracks, labelled or not, and on a deployment with no replica to serve.
  A write may name the UID and generation it was decided on, and is `ABORTED` when another release came in between.
  With those it may also carry an `operation_id`: the same request sent again returns the first result and writes
  nothing, also after a restart or on another replica, because the operation is remembered on the object by the write
  itself; `docs/superpowers/specs/2026-12-22-release-safety-design.md` has the retention and the crash points.
  `docs/superpowers/specs/2026-12-16-grpc-model-release-design.md` has the reasons and the rejected alternatives.
  The API's ServiceAccount then needs `get`/`update` on `inferencedeployments`, cluster-wide `list` on
  `gpuquotapolicies` and `get` on namespaces; `hack/model-release/grpc-rehearse-kind.sh` grants exactly those.
  It also needs `get` on Pods in each tenant's namespace, for the served revision.
  The tenant bundle (`config/tenant/bundle.yaml.tmpl`) grants that to `control-api/control-api`, namespace by namespace, so
  re-apply the bundles before upgrading; in a namespace without it a rollout stays `UNVERIFIED`.
  `GET /api/v1/tenants/{tenant}/deployments` needs `list` on `inferencedeployments` there too, beside the cluster-wide
  `list` on `gpuquotapolicies` and `get` on namespaces above, whether or not the release service is on.
  The bundle grants the first; without any of them the answer is a 503 with the code `deployments_unreadable`.
  `GET /api/v1/tenants/{tenant}/training-jobs`, `/queues` and `/quota` need `list` on `mltrainingjobs` and `localqueues`
  and `get` on `resourcequotas` there, beside the same two cluster-wide rights.
  The bundle grants the three, so re-apply it first; without them the answer is a 503 with the code `compute_unreadable`.
  Where `config/policy` is installed, only the ServiceAccounts in the ClusterRoleBinding
  `inferencedeployment-release-writer` may change the release fields of a labelled object;
  it names `control-api/control-api`, so an API that runs under another ServiceAccount is added there, or its releases are
  refused.
  A release does not carry `spec.model.manifestSHA256`, so on a deployment that sets it a release of another
  `storage_uri` is `FAILED_PRECONDITION` with nothing written; one that changes only the image goes through.
  The service is served only with `control-api.grpc.releases-enabled: true`, so a deployment without that RBAC does not
  offer RPCs that would fail.

Calls carry a signed token as `authorization: Bearer ...` metadata (see "Callers" below) and get the permissions of the
role it is bound to, which are the REST accounts' own.
Domain refusals map to `NOT_FOUND`, `INVALID_ARGUMENT`, `FAILED_PRECONDITION` (a revoked key, a rollout not yet
Ready, nothing to roll back to), `ALREADY_EXISTS` (the release is already served), `ABORTED` (the object changed during
the write, or a newer generation superseded a followed one) and `PERMISSION_DENIED`;
a call with no deadline is capped at `CONTROL_API_GRPC_MAX_CALL_DURATION` (10s by default, a setting, not a
measurement), and a whole stream, each page still under that cap, at `CONTROL_API_GRPC_MAX_STREAM_DURATION` (5m by
default, also a setting); at the stream cap the rows already sent arrive, then `DEADLINE_EXCEEDED`.
The design and its limits are in `docs/superpowers/specs/2026-12-11-control-api-grpc-design.md`.

### Callers

A gRPC caller proves itself with a token signed by an issuer the control API is configured to trust.
The issuer says who the caller is, and this configuration alone says which tenant it acts for:

```yaml
control-api:
  tokens:
    issuers:
      - issuer: https://kubernetes.default.svc.cluster.local   # the token's exact iss
        kind: WORKLOAD                                          # the one kind of caller it may name
        audience: control-api                                   # an aud the token must carry
        jwk-set-file: /etc/control-api/jwks.json                # or jwk-set-uri, https only
        callers:
          - {subject: "system:serviceaccount:billing:billing", role: USAGE_READER}
          - subject: "system:serviceaccount:release:pipeline"
            role: TENANT_ADMIN
            tenant: team-a
      - issuer: https://token.actions.githubusercontent.com
        kind: PIPELINE
        audience: control-api
        jwk-set-uri: https://token.actions.githubusercontent.com/.well-known/jwks
        callers:
          - subject: "repo:<owner>/<repository>:environment:release"
            role: TENANT_ADMIN
            tenant: team-a
            claims:                                             # the token must carry each with exactly this value
              - {name: ref, value: refs/heads/main}
              - {name: repository_id, value: "<the repository's number>"}
      - issuer: https://accounts.google.com
        kind: PERSON
        audience: <the OAuth client ID>
        jwk-set-uri: https://www.googleapis.com/oauth2/v3/certs
        callers:
          - {subject: "<the account's sub>", role: VIEWER, tenant: team-a}
```

| Kind | Who signs | What a subject must look like |
|---|---|---|
| `PERSON` | Google sign-in | the opaque `sub`, never an email address |
| `PIPELINE` | GitHub Actions | `repo:<owner>/<repository>:` with a branch (`ref:refs/...`), or with an environment and the `ref` claim pinned |
| `WORKLOAD` | a Kubernetes apiserver | `system:serviceaccount:<namespace>:<name>` |

A binding of another shape stops the start, and so does one that pins an email claim.
Pin `repository_id` for a pipeline too, because a repository made anew under an old name gets the old subject.

- The signature (RS256 or ES256), issuer, audience and expiry are checked; a token that fails any of them, or carries no
  expiry, ends the call `UNAUTHENTICATED`, and the log says which check failed.
- A `PERSON` token must also be made for the configured client alone: an `azp`, when there is one, is that client ID, and
  without one the token has a single audience.
- A valid token whose subject is bound to no caller ends `PERMISSION_DENIED`.
  The log names its issuer, and its subject only for a `WORKLOAD`; no token, person or email address is logged.
- `UNAVAILABLE` means the issuer's keys could not be read, or were read too recently to be read again for a key ID they
  lack; try again.
  An issuer that does not answer holds a call for 7 s at most, and is asked twice in 30 s however many calls arrive.
- The audit log's actor is `<issuer>#<subject>`.
- `hack/lib/kube-token-issuer.sh` reads a cluster's issuer and public keys, and
  `kubectl create token NAME --audience=control-api` makes a token; on EKS use the cluster's OIDC issuer URL and its
  public key set.

**What is left of the password accounts.**
`control-api.users` is a second way into the REST port, beside a person's token, for a cluster with no console sign-in.
The gRPC port reads that list only with `CONTROL_API_GRPC_BASIC_AUTH=true`, which the control API refuses to start with
unless `CONTROL_API_GRPC_PLAINTEXT=true` also confines the port to the loopback address.
To switch the accounts off, leave `control-api.users` empty: REST then takes a person's token only, and gRPC callers with a
token are not affected.

**Upgrading a deployment whose callers send a password:** bind each caller's token first, and finish or drop retries that
carry an operation ID, because an ID is remembered with the caller's name.
A client that still sends a password gets `UNAUTHENTICATED`, "a valid bearer token is required".

### TLS

The gRPC port serves TLS, and the control API does not start without a certificate for it.
The REST port is plaintext.

- `CONTROL_API_GRPC_TLS_CERTIFICATE_FILE` and `CONTROL_API_GRPC_TLS_PRIVATE_KEY_FILE` name a PEM chain and its PKCS#8 key.
- The certificate must carry the DNS name clients dial, such as `control-api.control-api.svc`, because they verify it.
- The files are read again every `CONTROL_API_GRPC_TLS_RELOAD_INTERVAL` (1m), so a rotated certificate needs no restart.
  A pair that cannot be read, is outside its dates, or whose key is not the certificate's, is logged as an error and the
  previous one stays in service.
  A certificate that expires with no replacement is logged as an error at every interval.
- TLS 1.2 is the lowest version served.
- `CONTROL_API_GRPC_ENABLED=false` turns the port off, for a deployment that wants REST only.
- `CONTROL_API_GRPC_PLAINTEXT=true` is for local development: it serves plaintext on the loopback address only, and is
  refused beside a certificate.

**Upgrading a deployment that ran the plaintext port:** create the certificate and give every client its CA first.
A new Pod without a certificate stops at startup, and a client that still speaks plaintext gets `UNAVAILABLE`.

**Issue and rotation on kind.**
`hack/lib/grpc-tls.sh` makes a CA and a certificate with `openssl`; the CA's key stays in the run's private directory.
`deploy/kind.yaml` mounts the certificate from the Secret `control-api-grpc-tls`, and `deploy/billing-kind.yaml` mounts
the CA from the ConfigMap `control-api-ca`.
To rotate, call `grpc_tls_cert` again and replace the Secret; the kubelet updates the mount and the port reads it.

**Issue and rotation on EKS.**
cert-manager, which the operator's webhooks already use, issues and renews the certificate from a CA `Issuer`.
This has not been run on EKS.

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: control-api-grpc, namespace: control-api}
spec:
  secretName: control-api-grpc-tls
  dnsNames: [control-api.control-api.svc]
  duration: 2160h
  renewBefore: 720h
  # cert-manager writes PKCS#1 keys unless told otherwise, and the control API reads PKCS#8.
  privateKey: {algorithm: ECDSA, size: 256, encoding: PKCS8, rotationPolicy: Always}
  issuerRef: {name: control-api-ca, kind: Issuer}
```

- Mount the Secret as a directory and not by `subPath`, because a `subPath` mount never sees a renewed Secret.
- Clients get the CA certificate from a ConfigMap, and never the Secret, which also holds the server's key.
- To replace the CA itself, first give clients a bundle with the old and the new CA and restart them, then change the
  issuer, and drop the old CA once the certificate it signed has been replaced.

## What CI runs

Each command below is the one a workflow job runs, from the directory shown.
`hack/check-component-gates.py` fails when a job's command is missing from this list.

| Gate | Directory | Command | Workflow |
|---|---|---|---|
| Tests | `services/control-api` | `./gradlew test --console=plain` | `control-api.yml` |
| Stated test count | repository root | `python3 -I hack/check-control-api-test-count.py` | `control-api.yml` |
| Kotlin lint | `services/control-api` | `./gradlew detekt --console=plain` | `jvm-gates.yml` |
| Library scan | repository root | `python3 -I hack/vuln-scan.py jar services/control-api` | `jvm-gates.yml` |
| Image scan | repository root | `python3 -I hack/vuln-scan.py image control-api` | `image-scan.yml` |

- The lint is detekt with `detekt-baseline.xml`: the findings of the day the gate was added are listed there, and only a new one fails.
  `./gradlew detektBaseline` rewrites the list; a change to it is reviewed like code.
  `detekt.yml` holds the rules changed from detekt's defaults.
- The two scans fail on a HIGH or CRITICAL finding that has a fixed version, in the jar's libraries and in the image's packages.
  `hack/vuln-scan/trivyignore.yaml` lists what is accepted for now, each with its reason and the day that ends.
- CodeQL analyses the Java and Kotlin of this service from a build of its own (`codeql.yml`).

## Tests

```
cd services/control-api && ./gradlew test        # Testcontainers Postgres 16; needs Docker
```

770 tests: `UsageSnapshotTest` (1, a pull between the two reads of a tenant's usage is in neither), `TenantBudgetTest` (28, who reads and who sets a monthly budget, and what is refused as one), `TenantAnswersTest` (9, which fields each role gets of every route a tenant reaches), `TenantAuditTest` (15, what a tenant reads of the audit log and that its pages stay in place), `TenantDeploymentsTest` (15, what a tenant reads of its deployments, whose namespace that is and an unreachable cluster), `TenantDeploymentStateTest` (17, what each of the controller's reasons becomes for a tenant), `TenantComputeTest` (23, the training jobs, queue and GPU quota a tenant reads, that nothing meant for the platform is in them, and a cluster that does not answer), `MaintenanceReconcilerTest` (29, a node out for maintenance and back, with the service killed and a second replica at any write), `KubernetesNodesTest` (9, what goes to the apiserver for it and how its answers are read), `NodeMaintenanceApiTest` (3, who may ask for it), `UsageSourcesTest` (16, every gateway replica as a source and what a changed replica count does to an invoice), `UsageSettlementTest` (12, who may settle a usage gap, what is refused, and what billing is told), `RequestEvidenceTest` (10, the usage rows of one request ID and what the ledger can vouch for), `PermissionTest` (65), `PersonSignInTest` (8, a person's token on the REST port), `PersonErrorDispatchTest` (1, a failure told to a person as one), `PermissionsTest` (2, one question for REST and gRPC, and no answer to it), `UsageLedgerTest` (29), `IssueKeyBodyTest` (8), `KubernetesSecretPublisherTest` (7,
fabric8 CRUD mock apiserver), `KeySnapshotSyncTest` (3), `KeySnapshotScheduleTest` (1, the resync beside a usage pull that does not come back), `MetricsPortTest` (3, what each port answers to a scrape), `MetricsOnOnePortTest` (1), `MetricsScrapeTest` (2, the ServiceMonitor against the deployed Service), `TracingTest` (3), `MarkResetMigrationTest` (1, an upgrade over a mark an earlier build wrote), `ReconciliationTest` (4), `OpenApiSpecTest` (1),
`RevokeTwiceTest` (1), `KeyLimitTest` (4), `AuditPagingTest` (2), `GatewayExportContractTest` (1, the gateway export golden), `ArchitectureTest` (6, the frozen
layering rules below), `KeyGrpcTest` (11), `UsageGrpcTest` (22), `GrpcErrorsTest` (2),
`GrpcTokenTest` (21, signed, spoiled and unbound tokens of the three kinds of issuer on the usage and release services), `TokenCallersTest` (10, the
issuer's keys and the refused configurations), `GrpcTlsTest` (4, the port Spring starts, dialled by trusted, untrusted, misnamed and plaintext clients), `GrpcTransportTest` (11,
the transport settings, the refused starts, the rotation and the TLS floor), `ModelReleaseGrpcTest` (51, fabric8
CRUD mock apiserver), `ReleaseIntentTest` (48, the expected
release, operation IDs over restarts and two replicas, and how long they are remembered), `ReleaseOwnershipTest` (6, the release owner
label), `ReleaseAuditTest` (15, what the audit log holds after each call), `ReleaseReconcilerTest` (21, crashes and lost
answers settled from the object), `ModelReleaseContractTest` (2, the release RPCs' wire golden and its streaming modifiers), `ClusterCallsTest` (3),
`EngineCommandLineTest` (38, which model, revision and served name a container was started with, and the lines nobody can
read), `ServedEvidenceTest` (53, the two served revision designs' tables of evidence, row by row), `ServedRevisionTest` (32, a
rollout that is `READY` only once every replica serves the release),
`TritonRepositoryTest` (13, what a Triton replica was given to serve, and what is not read), `TritonReleaseTest` (6, a release and a rollback of a Triton
deployment held to that, and the records from before),
`KubernetesAdaptersTest` (12, the update a release sends, an unreachable or throttling apiserver, a change between read and write, a refused write
the client does not retry, a cancelled write that sends nothing, a Pod this API may not read or whose name is none, and which mounted annotations count as files), `ReleaseGateTest` (39, what the release gate decides and restores when the candidate, the stream, the API or the job fails, and its exit codes), `ReleaseCliTest` (10, the rehearsal client's own
deadlines, its one-line refusals, its refusal of an empty rollback precondition, and its usage for missing arguments).
On a shared host, `TESTCONTAINERS_CPUSET=16-31` confines the Postgres container.

## Measured results

Two sources: the Testcontainers suite above, and the kind rehearsal `hack/control-api-kind.sh`, whose record is
`hack/control-api-kind/runs/20261204T132231Z/` (commit `3a3ed20c`, `result.json` holds every figure below).
The rehearsal fails on any false criterion, so its exit 0 is the verdict; the figures are from that record.

| Criterion | Result | How it was measured |
|---|---|---|
| Duplicate and reordered events: double counting | **0** | Testcontainers: 2000 distinct rows plus 1000 duplicates, shuffled (seed 718) and appended in uneven batches; 2000 inserted, 1000 duplicates, per-tenant totals equal the distinct rows' sums. Pages served reversed with every row twice: 1500 inserted, 1500 duplicates. kind: cursor reset to 0 and the whole gateway ledger read again: 759 duplicates, **0 inserted**, rows and token sums unchanged (759 / 336897 / 84352) |
| Restart: totals match | **match** | kind: after the API and Postgres were both killed and brought back, reconciliation against the gateway's `/usage` matched for both tenants (`load` 659 requests, 336897 input, 84352 output tokens; `probe` 100). The output tokens equal the stub's own `usageCompletionTokens` (84352) and its served requests (659). A further API restart left the `load` totals identical. Testcontainers: a pull that dies after two committed pages resumes from the committed cursor in a fresh puller (1150 then +250, totals 1400 rows) |
| Key revoke propagation to the gateway | **p99 29.0ms** (p50 19.4, p90 24.7, max 32.2; n=100) | kind, `hack/control-api-kind/propagation.py`: the clock starts before the revoke request is sent and stops at the first 401 from the gateway for that key, polled every ~2ms. It covers the API's commit, its Secret write, the watch event and the gateway's informer. Issue to first acceptance: p99 1.1ms, because the issue call answers after its Secret write |
| Permission tests | **30 refusals, 0 side effects** | `PermissionTest`: tenant-admin refused tenant creation, other tenants' keys, usage and detail, audit, key-snapshot and reconciliation; viewer refused every write including its own tenant's keys; another tenant's admin refused team-a's keys; usage-reader refused every write and every read but usage. Each refused call leaves the `api_keys`, `audit_log` and `tenants` row counts unchanged. A key id from another tenant through one's own path is a 404 and the key stays active |
| Control API killed during streamed load: failed inference requests | **0 of 658** | kind: capacityrun streamed 8 req/s for 90s (658 scheduled, 658 written, all 200 and completed with a terminated stream). At 20s the API was scaled to 0 and its Pod force-deleted; at 35s Postgres was scaled to 0; both stayed down to the end of the load (health answered nothing, no Pods in the namespace). The key was issued through the API before the kill and served throughout from the Secret |

Mutations that turned the suite red (each restored afterwards): tenant check dropped from `canManageKeys`; the
publisher's older-version guard removed; the puller's replaced-ledger reset removed; the duplicate comparison made to
accept anything; the `ended_at` comparison dropped from it.
One mutation survived and is equivalent: `ON CONFLICT (entry_id)` to `ON CONFLICT`, since `entry_id` is the only
unique key.

## Limits

- The Secret holds every active key, and Kubernetes bounds a Secret's size.
  An entry is its 71-byte name (`sha256-` and 64 hex characters) and the tenant name, at most 63 bytes, as its value.
  An issue is refused with 409 once a tenant holds `CONTROL_API_KEYS_MAX_ACTIVE_PER_TENANT` active keys (1000) or all
  tenants together hold `CONTROL_API_KEYS_MAX_ACTIVE` (7000); both are settings, and 7000 entries of the longest
  tenant name are 938000 bytes of names and values.
  A total above 7825 is refused at the start, because that many entries of the longest name fill the 1MiB of a Secret.
  Entries added to the Secret by hand are not counted.
- If the database is restored to a version older than the Secret's annotation, publishing stops and reports
  `secret is at version N and the database at M` until an operator clears the annotation; it never rolls keys back.
- The rehearsal exposes the gateway's metrics port through a rehearsal-only Service; in production, reach it with a
  NetworkPolicy that admits only the control API.
- Retention on the gateway keeps its newest row past the retention, so rowids never repeat in one file.
- Timestamps are stored at microsecond precision; the gateway's are nanoseconds, so a row ending within 1µs of a
  window edge could fall on the other side in reconciliation.
- A first rehearsal attempt hung for 30s on the call right after a rolling restart; the script now waits for the old
  Pod to be deleted, and the cause (a connection to the terminating Pod) is the likely one, not a proven one.
