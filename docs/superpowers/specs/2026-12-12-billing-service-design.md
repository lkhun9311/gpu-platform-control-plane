# ADR: a billing service that rates the control API's usage

Status: accepted, 2026-12-12.
Scope: `services/billing` (new), one function in `hack/eks-gitops-session.sh`, one kind manifest beside the control API's.
The control API's `.proto` gained three things billing needs, on the control API's own branch: a resume position on
`StreamUsageRecords`, an `ingested_through` mark on `TenantUsage`, and a `USAGE_READER` role (see
`docs/superpowers/specs/2026-12-11-control-api-grpc-design.md`); each is an addition, so older callers are unaffected.

## Problem: metering is not rating

The platform already **meters**.
The gateway records every request in its ledger, and the control API copies those rows into an append-only Postgres
ledger keyed by the gateway's entry id (`services/control-api/README.md`, "Usage").
Metering answers "what happened": which tenant, which model, how many input and output tokens, when.

Nothing **rates**.
Rating answers "what is owed for it": a price applied to each metered row under a named price version, a total rounded
by a stated rule, and a check that what was billed is exactly what was metered.
The two have different owners and different change rates.
The ledger must never change; prices change on a business decision and must apply to a window without rewriting the
ledger; an invoice, once final, must never change even when prices or exchange rates do later.

A second, separate question is what the project's own GPU sessions cost.
Paid EKS sessions buy Spot GPU instances by the hour, and the evidence of each session records what it bought but not
what it paid over time.
That is the same rating problem with a different price source: instance seconds against a Spot price that moves.

## Decision

A separate service, `services/billing`, in Kotlin on Spring Boot 3.5 and Spring Batch 5, with its own Postgres schema
owned by Flyway.
It reads usage only through the control API's gRPC `UsageService`, never its database.
A Kubernetes CronJob runs it to completion once a day.

## Alternatives considered

### A. A Go CronJob that exports the ledger

A small Go binary beside the gateway reads the control API's REST usage endpoint (or the gateway's export) and writes a
priced CSV per tenant.

- Cost: everything a batch framework gives would be hand-written — a restart position that survives a crash, a record of
  which windows ran and how they ended, a refusal to run a finished window again.
  The Go side of the repository has no money type; `math/big` decimals would be new to it, and a float slip is the
  default failure.
  An export file is not a queryable invoice, so "what did tenant X owe for day D, and was it reconciled" needs another
  store anyway.
- What it would be good at: one more binary in a toolchain the repository already builds and lints.

### B. Spring Batch inside the control API, reading its own database

The job lives in `services/control-api` and reads `usage_ledger` with SQL.

- Cost: billing's tables, the JobRepository and the price tables join the control API's schema, so the database that
  holds keys and the ledger also holds money, and a migration for one is a deploy of both.
  The control API's ArchitectureTest freezes its layering violations and lets the count only shrink
  (`docs/superpowers/specs/2026-12-11-control-api-grpc-design.md`); a batch job reading JDBC from core code is exactly the
  kind of violation it exists to stop.
  The control API is on the control path and is restarted for key changes; a long rating step would hold its
  connection pool and its shutdown.
- What it would be good at: no network hop, and one transaction could cover ledger and invoice.

### C. `@Scheduled` in the control API

A scheduled method computes and stores invoices.

- Cost: everything in B, plus none of the batch bookkeeping: no restart position, no record of attempts, no guard against
  two replicas running the same schedule (the control API is one replica today, but nothing prevents two).
  A failure mid-window either leaves half an invoice or must roll back the whole window.
- What it would be good at: the least code of all four.

### D. A separate billing service: Spring Batch and a gRPC reader (chosen)

- Cost: a second service, a second Postgres, a gRPC client to keep compatible with the control API's `.proto`, and a
  network hop on every row.
- Why it fits now:
  - The gRPC port already exists, was built for control-path callers with deadlines, and its stream is already paged by a
    keyset cursor on the server; billing is the caller it was designed for.
  - Spring Batch's JobRepository supplies what A and C would hand-write: a JobInstance per (tenant, window, price
    version), a refusal to rerun a completed one, a restart from the last committed chunk, and a record of every attempt.
  - The money lives in its own database, so an invoice cannot be changed by a control API migration and the control API's
    ledger cannot be written by billing.
  - Billing's stubs are generated from the control API's `.proto` in place, so the two cannot silently diverge (see "Contract").

## The rating job

`rateUsageJob` takes four identifying parameters: `tenant`, `windowFrom`, `windowTo` (a closed window `[from, to)`) and
`priceVersion`.
A validator refuses a window that has not settled — one ending less than `billing.rating.settle-after` ago (a setting,
2 h) — or one longer than the control API's 31-day cap.

| Step | What it does |
|---|---|
| `openInvoice` | Creates the invoice row if absent; refuses a final invoice, a different price version once the invoice holds a line, or an unknown or empty one; an invoice with no line follows the version asked for |
| `rateUsage` | Chunk step (`billing.rating.chunk-size`, a setting, 500): gRPC reader → price processor → idempotent writer |
| `reconcileInvoice` | Compares the lines' totals with `GetTenantUsage`; RECONCILED finalizes the invoice, MISMATCH fails the job |

### Reader and restart

The reader opens `StreamUsageRecords` with a deadline over the whole stream (`billing.control-api.stream-deadline`, a
setting, 5 min), so a stalled server fails the step rather than holding it.
The control API also caps a whole stream on its side (`control-api.grpc.max-stream-duration`, 5 min by default); either
bound fails the step, and the restart below continues from the last committed chunk.
At each chunk commit the reader stores its cursor in the step's ExecutionContext, in the same transaction as the
chunk's lines: the end time and entry id of the last row read, the server's own `(ended_at, entry_id)` position.
On restart it sends that position as the stream's `after`, and the server reads only the rows after it.

The comparison is the server's, in Postgres's own collation of entry ids, so billing never has to reproduce that order.
An earlier version, with no resume position on the server, re-read the window and skipped rows client-side, and to stay
clear of collation it had to keep every entry id at the cursor's end time.
The reader checks on every row that end times never decrease, stay inside the window and, on a restart, are not before
the position or the position's own row, and fails the step otherwise.
A server that ignored `after` would send the window from its start and fail that check at its first earlier row; a repeat
of another row at the position's own end time cannot be told apart and is absorbed by the upsert.

The proto exposes no ledger sequence number, so the line key uses the entry id, which is the ledger's own primary key
and idempotency key.

### Completeness

Matching totals do not show the ledger was whole: if the control API's puller falls behind the gateways, the stream and
`GetTenantUsage` read the same incomplete ledger, agree, and would finalize an undercharge for good.
Elapsed time since the window ended (`settle-after`) says nothing about whether the copy kept up.
So `reconcileInvoice` reads `ingested_through` with the totals and refuses to finalize unless it is at or past the
window's end.
The control API reports it as the earliest of the watermarks each configured gateway sent with the last page that read
its ledger to its end, and a puller that stops succeeding stops moving it; unset means the control API cannot say, and
is refused the same way.
The watermark is the gateway's, not the control API's clock.
The gateway writes records asynchronously, so a record still in its queue or spool when the control API reads the file
to its end lands there later with an earlier `ended_at`.
A mark taken from the control API's clock at that read would pass it, and the invoice would be finalized without it.
The gateway's recorder registers each record's `EndedAt` as it stamps it, under the lock its watermark is read under,
and the watermark is the earlier of now and the oldest `EndedAt` not yet written or counted lost.
The export reads it before its snapshot, so a reader that reaches the file's end has every row that ended before it.
The gateway sends none while records of unknown age a previous process left in the spool are unwritten, and a page with
none leaves the mark where it was.
A refusal is recorded in `invoice_reconciliations` as INCOMPLETE with its reason, in its own transaction.
The invoice stays OPEN, and the job ends FAILED, which is not terminal: the same parameters launched later re-rate the
window and reconcile again.
`settle-after` is now only a scheduling delay, so the daily run seldom finds the mark short; it is no longer what stands
in for a gateway's queue.

### Settlement

Added for issue #1149.
A gap in the ledger never closes by itself, so without a decision its invoices would stay OPEN for good.
The control API owns the decision, because it owns the gap and the audit log; billing owns what the decision does to an
invoice.

- `ingested_through` still stops at a settled gap.
  `settled_through` and `settlements` are fields of their own, so a billing build that predates them keeps the invoice
  OPEN and cannot take a decision for a proof.
- Billing uses a gap decision only when `ingested_through` is short of the window's end and `settled_through` is not.
- A decision on lines without an engine count names how many it covers.
  Billing alone counts them, so the rule for which lines those are is not repeated in the control API, and the ledger is
  append-only, so the same number means the same requests.
- The adjustment is in USD.
  Tokens would need a model to be priced by, which a gap does not name, and a decision that cannot be changed must not
  depend on a price table listing one.
- The decisions are written in the transaction that finalizes the invoice.
  A run killed before that commit leaves an OPEN invoice with none of them, and the next run reads them again.
- Triggers tie the states to the evidence: a final invoice is SETTLED exactly when it holds a settlement, and a final one
  takes no more.

### Accuracy

The gateway records how its meter knew each row's tokens (`engine_final`, `engine_partial`, `estimated`, `unknown`), and
the control API now streams it as `UsageRecord.accuracy` (field 12); an older server sends nothing, which billing reads
as no accuracy, never as exact.
Every invoice line keeps it, and the invoice response totals the lines by it (`byAccuracy`).
The rule follows `docs/superpowers/specs/2026-12-10-usage-invoice-reconciliation.md`, which separates these cases:

| line | rated | the invoice may be finalized |
|---|---|---|
| `engine_final` | at the price | yes |
| `engine_partial` | at the price, a lower bound of what was served | yes, and `byAccuracy` shows how much of it is a lower bound |
| refused, any accuracy | zero | yes |
| `unknown` on a failed request | zero: the response carried nothing the meter could read | yes, and `byAccuracy` counts it |
| `estimated`, `unknown` on any other outcome, or none sent | zero | **no**, unless settled: the invoice stays OPEN, recorded INCOMPLETE with the count |

A zero for a request that was served with no count is a plausible wrong number, and once final it could not be
corrected, so those rows keep the invoice provisional rather than being finalized as free.

### Writer

`INSERT ... ON CONFLICT (tenant_id, window_from, window_to, entry_id) DO NOTHING`.
The reader's cursor already prevents a second write; the key makes a cursor error harmless instead of a double charge.
The lines' trigger refuses any change to a line of a final invoice, checked against the invoice a line leaves as well as
the one it joins, and refuses any change of a line's invoice key at all; checking only the new parent let a line move
out of a final invoice into an open one.
That trigger is in `V1__billing.sql`, edited in place, as the INCOMPLETE outcome and its `reason` column are.
That is safe under the same condition as the earlier in-place edits: billing has not been deployed anywhere, so no
database holds the earlier V1 and Flyway's checksum has nothing to disagree with.
Once a billing database exists, such changes become new migrations.

### Reconciliation

Requests, input tokens and output tokens of the lines must equal `GetTenantUsage` for the same window exactly.
A near match is a mismatch, because a lost or doubled row differs by one row.
Every attempt is recorded in `invoice_reconciliations` with both sides' totals, in its own transaction, so the record of
a MISMATCH survives the job's failure.
On MISMATCH the invoice's status is MISMATCH and it is not final; the job fails.

A refused request (`outcome = refused`: the gateway answered it without handing it to a backend) carries no tokens and a
model that may be empty or unknown, so it is not priced: it becomes a zero-cost line that keeps its outcome, and the
request count still matches the ledger's.
Every other outcome reached a backend, so its model must be in the price table even with zero tokens; an unpriced one
fails the job rather than being rated at zero.
The outcome names are the gateway's (`internal/usage/store.go`), and `invoice_lines.outcome` is checked against them.

A row the control API copies from a gateway after billing read the window shows up here as a MISMATCH, not as a silent
under-charge; `settle-after` exists to make that rare, and the reconciliation is what makes it visible when it happens.

### What a rerun with the same parameters does

The JobRepository is in billing's database (`V2__spring_batch.sql`, Spring Batch 5.2.6's Postgres schema, owned by Flyway).

| State of the JobInstance | A launch with the same parameters |
|---|---|
| COMPLETED | Refused with `JobInstanceAlreadyCompleteException`; nothing is read or written |
| FAILED in `rateUsage` (stream error, deadline, crash) | Restarts that step from the cursor of its last committed chunk |
| FAILED in `reconcileInvoice` (MISMATCH, INCOMPLETE, or no exchange rate) | Re-rates the whole window (the rating step is `allowStartIfComplete`), then reconciles again; the upsert writes each line once |
| STARTED, left by a runner that died | Released first, then restarted from the cursor, as below |
| STARTED, left by a runner that died after the invoice's finalization committed | Released, then `openInvoice` finds the invoice final at the same price version and the job ends COMPLETED without reading a row or touching a line; a final invoice at another price version is still refused |

A runner killed mid-step never writes its end, so its execution stays STARTED and Spring Batch refuses every later launch
as already running.
`RateLauncher` marks such an execution FAILED (not ABANDONED, which Batch never restarts) only when it was created longer
ago than `billing.run.stale-after` (a setting, 40 minutes).
The condition relied on is the Pod's `activeDeadlineSeconds` (1800): the kubelet enforces it on the node, so even a
runner on a node cut off from the control plane is dead within it, and no runner can still own an older execution.
`concurrencyPolicy: Forbid` is not what makes this safe, because it covers neither a Pod on a lost node nor a Job created
by hand; a runner started any other way must honour the same deadline.
`StaleAfterDeadlineTest` reads the CronJob in `billing-kind.yaml` and `stale-after` in `application.yaml` (or a
`BILLING_RUN_STALE_AFTER` the manifest sets) and fails unless `stale-after` exceeds `activeDeadlineSeconds` by 5
minutes.
The margin is a setting, chosen for the kubelet's enforcement, the Pod's termination grace period and clock skew between
the runner that created an execution and the one that releases it.

The CronJob's run treats an already-completed day as done, so a repeated trigger is harmless.
With no arguments it rates the previous UTC day, and then again every window of the last `retry-open-for` (7d) whose
invoice an earlier run left not final; `--from`/`--to` (both or neither) and `--tenant` rate another window,
which is how a day the schedule missed is recovered (the manifest's comment has the command).
Re-rating a final invoice is not possible: the database refuses any change to a final invoice or its lines.

### Money

BigDecimal only, in Kotlin, and NUMERIC in Postgres, which adds exactly.
Prices are USD per million tokens with at most six decimal places, so a line (tokens × price ÷ 10⁶) has at most twelve
and is never rounded.
The database checks the scale rather than declaring `NUMERIC(p, 6)`, because a declared scale would round a seventh
place away silently instead of refusing it.

**Rounding rule:** an invoice total is the exact sum of its lines, rounded once, half-even, to the cent.
Half-even so that rounding many invoices does not bias their sum upward.
Money is a decimal string in every API response.

### REST

`GET /invoices/{tenant}?window=<from>/<to>`, HTTP Basic over a configured account list with the control API's roles:
an admin reads every tenant, anyone else only its own, and another tenant's invoice is 403, not an empty answer.

## Instance-time cost of paid GPU sessions

### Price source abstraction

Two price sources, one per kind of usage:
`TokenPriceSource` (the versioned token table in billing's database) and `InstancePriceSource` (price steps for an
instance type and zone).
`SpotPriceHistory` reads a session's recorded `describe-spot-price-history`; `OnDemandListPrice` holds a list price per
type; `ByLifecycle` sends each interval to the right one.

### Rating instance time

Input: a session's instance intervals (type, zone, purchase option, start, end) and the Spot price history for that type
and zone over the interval.
The price in effect at the interval's start is the latest step at or before it; an interval that starts before any
recorded step is refused, because rating its first seconds at a later price is a guess.
Each price change inside the interval splits it, and each second is rated at the price then in effect.
Linux instances are billed per second with a 60-second minimum, by AWS's published billing rule (not something this
project measured); the minimum is charged at the start price.
The seconds at each price are multiplied exactly and divided by 3600 once per instance, half-even at twelve places.
Output: a USD cost per instance and per session.
A Spot interruption refund, if AWS grants one, is not modelled.

### What the sessions recorded, and the change

The archived session `hack/eks-serve/holdcap-study/runs/eks-session-20261207T053855Z/` records the instance type and zone
(`gpu-node.json` labels), the node's creation time, the session log's "scaling ... to 1" and "scaling ... to 0" lines,
the redacted instance id (`gpu-instances.txt`), and one Spot price per zone read at purchase (`spot-price.txt`), which is
also the ceiling check against `MAX_SPOT_PRICE`.
It does not record EC2's launch or termination time, nor how the price moved while the instance ran.
So no archived session can be rated exactly, and no fixture was derived from one; the test fixture is shaped like a
session's evidence with prices chosen for the test, and only its type and zone come from that session.

`hack/eks-gitops-session.sh` now writes, when it scales its GPU instances down:

- `instances.tsv`: label (`gpu-1`, `gpu-2`, ... — never the instance id), type, zone, `spot` or `on-demand`, EC2
  `LaunchTime`, and the end.
  An end is written only for an instance whose `State.Name` is `terminated` in the same read: EC2's own termination time
  from `StateTransitionReason` when it states one (`transition-reason`), otherwise the time of that read, which follows
  the termination (`observed-after`, an upper bound).
  An instance in any other state, or one that could not be read, is an open interval: no end and `end_source` `open`.
  Billing refuses a file with an open interval, because any end it chose would understate a card that may still run;
- `spot-price-history.json`: `describe-spot-price-history` for the closed Spot instances' types over their whole span,
  as the CLI prints it.

Neither file holds an account or instance id, so neither needs redaction when an archive is committed.
A failure to record is logged and does not change the session's outcome.

### Allocation when one GPU is shared

Default: **by reserved GPU-seconds**, behind `CostAllocator`.
Each tenant pays in proportion to the GPU-seconds it reserved; idle time nobody reserved is spread over the reservers in
the same proportion, so the whole instance cost is recovered.
Shares are cut to twelve places and the leftover units go to the largest remainders, ties by tenant name, so the shares
sum to the cost exactly and do not depend on input order.

Why reservation, when the repository has measured that reservation and use differ:
`results/INDEX.md` (2026-09-06, "Does reserved GPU time track real GPU use?") records two arms that reserved 51.084 and
50.802 GPU-seconds while the card was busy 48.115 and 12.193 device-seconds — a factor of four, invisible to
reservation, for a workload programmed to idle three quarters of the time.
Reservation is still the right default to bill, because a reserved GPU is unavailable to anyone else whether or not the
reserver keeps it busy; the cost of the instance is caused by the reservation.

| Rule | For | Against |
|---|---|---|
| Reserved GPU-seconds (default) | Charges for what was withheld from others; the scheduler already knows it; a tenant can predict it | A tenant idling a reserved card pays as if it used it — by design, but the measured gap above shows how large that can be |
| Actual device time | Charges for work done; rewards efficient tenants | Needs device telemetry per tenant on every node (the queue lab observed it on A10Gs, the platform does not collect it in general); idle reserved time becomes the platform's cost; a tenant can lower its bill by holding a card idle |
| Tokens | Already metered and reconciled; matches what an inference tenant sees | Tokens cost different GPU time per model and per batch size, so a cheap-per-token model subsidises a dear one; useless for training |

`TenantGpuUse` carries device seconds and tokens beside reservations, so another rule is another `CostAllocator`, not a
change to callers.
Where reservations come from is not part of this change: nothing in the gRPC contract reports them today.

### Estimate versus the authoritative bill

The instance-time figure is an **estimate of instance cost only**.
The authoritative bill (Cost Explorer, or the Cost and Usage Report) also holds the EKS control plane, NAT gateways, EBS
volumes and data transfer, under other service names, and it settles about a day after the usage.
`ActualCostSource` is the interface for importing it; `JsonFileActualCostSource` is the stub, one JSON file per session
with amounts as decimal strings.
`EstimateReconciliation.compare` sets the estimate beside the bill's `Amazon Elastic Compute Cloud - Compute` line only,
and lists every other service separately, since the estimate never covered them.
A bill with no compute line is refused rather than read as zero.
Nothing in code or tests calls AWS; attributing a bill to one session needs a session cost-allocation tag, which is
outside this change.

## Currency

USD is the billing currency, stored exactly.
KRW is a display amount: the payable USD total times a stored USD/KRW daily rate, half-even to whole won.
Each rate row keeps its source name and the source's date; a correction is a new version for the same date, and the
table is append-only.
An invoice uses the latest version of the latest rate dated on or before the UTC day of its last moment, carried forward
at most `billing.fx.max-rate-age` (a setting, 7 days) for days a source does not publish, and pins that row's id when it
becomes final.
Recomputing an old invoice reads the pinned row, so a later correction does not move its KRW.
Rating never fetches a live rate.
**VAT is not included**, in USD or KRW, and the API says so (`vatIncluded: false`).

## Contract with the control API

Billing's Gradle build compiles `services/control-api/src/main/proto` in place; there is no copy.
A field billing reads that is removed fails billing's compilation.
What compilation cannot catch — a renumbered field, a changed type, a removed field billing does not name — is caught by
`ProtoContractTest`, which requires every line of a committed golden (`control-api-contract.txt`) to still hold in the
generated descriptors and lets additions pass.
The golden now also lists `StreamUsageRecordsRequest.after`, `StreamPosition`, `TenantUsage.ingested_through` and
`UsageRecord.accuracy`, the fields billing started to read.
`buf breaking` was not used because the repository pins no `buf`; the test needs nothing beyond the generated code.
The billing CI workflow runs on a change to the `.proto` as well as to billing.

## Trigger

`services/control-api/deploy/billing-kind.yaml`: a `billing` namespace with its own Postgres, and a CronJob
`billing-rate` that runs the image as a run-to-completion Job.
Its settings: daily at 02:30 UTC, `concurrencyPolicy: Forbid`, `startingDeadlineSeconds: 3600`,
`activeDeadlineSeconds: 1800`, `backoffLimit: 2`, `ttlSecondsAfterFinished: 86400`, non-root (uid 65532), read-only root
filesystem with an `emptyDir` at `/tmp`, all capabilities dropped, no token for the Kubernetes API.
It is created suspended, so a cluster left running does not start billing by itself.
It is a separate file in a separate namespace because `hack/control-api-kind.sh` requires the `control-api` namespace to
hold no Pod at all after it kills the control API and its Postgres; a billing Postgres there would fail that check.
None of the rehearsal scripts applies it yet, and it has not been run on kind.
Billing calls the control API with the token of its own ServiceAccount, which is bound to `USAGE_READER` there: it reads
every tenant's usage totals and records and nothing else, so billing holds no credential that can issue or revoke keys
or create tenants.
The manifest's header has the one caller entry the control API needs for it.
Until #964 it was a password account in a Secret.

## Switch signals

These are conditions to watch, not measurements; none has been observed.

- **Event streaming (Kafka, or CDC from the control API's ledger):** when a tenant needs its charges sooner than the
  daily run plus `settle-after` gives them (prepaid credit, spend limits that must cut off service), or when the wait
  for `ingested_through` to pass a window's end becomes the dominant delay.
  The ledger's append-only rows and entry-id key are already the shape a change stream needs.
- **Partitioned steps:** when one day's window for the largest tenant no longer completes inside the CronJob's
  `activeDeadlineSeconds` (a setting, 1800 s), partition the window by time range; each partition gets its own cursor,
  and the line key already makes overlapping partitions safe.
- **A commercial billing engine:** when pricing needs tiers, commitments, credits, proration across plan changes,
  invoices sent to customers, or tax — the parts listed as out of scope below.
  Billing's metering-to-rated-line boundary is where such an engine would take over; the reconciliation stays.

## Out of scope

- Payments, collections and dunning.
- Tax, including Korean VAT; amounts are pre-tax and say so.
- Export of invoices to S3 or anywhere else.
- Live exchange rates; rates are stored records only.
- Calling AWS for prices or bills; both come from records a session or an operator stored.

## Verification

68 tests (`services/billing/README.md` states them by class; CI compares that with the executed suite):
Testcontainers Postgres 16 and an in-process gRPC server standing in for the control API's `UsageService`, which
refuses a call without the credential billing is configured with.

| Check | Deliberate break | Result |
|---|---|---|
| Happy path reconciles | writer drops one line per chunk | red: 8 tests, including the happy path (MISMATCH) |
| Restart resumes from the cursor, server-side | the client sends no `after` on restart | red: restart, deadline and stale-release tests, each failing the reader's check that a resumed row is after the position (the server sent the window again) |
| Rerun is idempotent | plain INSERT instead of the upsert | red: rerun test (duplicate key) and mismatch-then-fix test |
| MISMATCH fails the job, invoice not final | `reconcile` always answers RECONCILED | red: mismatch test and the unit test |
| Stream deadline fails the step, job restartable | stream opened without a deadline | red: the test's own 60s timeout |
| Money exact where doubles drift | line amount computed through a double | red after a strengthened test: the first version of the test stayed green, because a double round-trips exactly at realistic token counts; an 18-significant-digit line now pins it |
| Invoice sum exact | sum taken in `float8` in SQL | red only with the strengthened test, for the same reason |
| Spot price change inside an interval | price changes ignored | red |
| KRW stable across recomputation | `fx_rates` append-only trigger removed | red |
| Allocation by reserved GPU-seconds | leftover units not handed out; weights taken from device time | red, both |
| Another tenant's invoice refused | access rule always true | red |
| Money core depends on no framework | `org.springframework.util.Assert` used in `Money` | red |
| Refused requests rate as free lines that keep their outcome | the refused branch removed | red: the unit test (unpriced empty model) and the job test (FAILED) |
| A dead runner's STARTED execution is released, then restarted from the cursor | never released; released while young | red, each: `JobExecutionAlreadyRunningException`, and a young execution released |
| An explicit window replaces yesterday | `--from` ignored for yesterday | red: 2 plan tests; a first break that did not compile tested nothing and was replaced |
| Only a terminated instance gets an end | the script's state check removed | red: a running instance got `observed-after` |
| Billing refuses an open interval | the parser's open check removed | red |
| Training cleanup records instance time | `train_down`'s `record_instance_time` call removed | red: the cleanup-path test |
| Contract: renumbered or removed field | `UsageRecord.ended_at` 11→12; `TenantUsage.cost_usd` removed; `StreamUsageRecordsRequest.after` 3→4 | red, each |
| An incomplete ledger leaves the invoice open | the `ingested_through` check skipped | red: the completeness test, whose first run finalized, so its later launch was refused as complete |
| A runner that died after finalizing | `openInvoice` throws on a final invoice again | red: the restart ended FAILED |
| A refused `openInvoice` fails the job | its FAILED transition removed, so the catch-all carried it into rating | red: the other-price-version test |
| A line cannot leave its invoice | the trigger back to checking the new parent only, with no key check | red: the line-move test |
| `stale-after` above the Pod deadline by 5 min | the Pod's `activeDeadlineSeconds` set to 2400 in the manifest | red |
| A record still queued in the gateway holds the control API's mark below it | the puller marks at its own clock again | red: 3 `UsageLedgerTest` tests, the late-arrival one included |
| The gateway's watermark stays below an unwritten record | `Watermark` ignores the unsettled records | red: the late-record watermark test |
| No watermark while a previous process's records are unwritten | the recovered count ignored | red: the recovered-spool watermark test |
| The export carries the watermark | the handler no longer sets it | red: the export watermark test and the wire golden |
| A late record is billed by the run after it lands, never left out | the `ingested_through` check skipped | red: the late-arrival job test and the completeness test |
| Rows with no engine count keep the invoice OPEN | `needsEngineCount` always false | red: the uncounted-rows test |
| A missing accuracy is never read as exact | an empty accuracy read as `engine_final` | red: the uncounted-rows test |
| Every line keeps its accuracy | the line insert writes `engine_final` for every line | red: the line-accuracy test and the uncounted-rows test |
| A restart with the clock behind never stamps below an advertised watermark | the recorder starts without the kept floor; the export stops keeping it | red, each: the restart-with-backward-clock test |
| Lines with no engine count are counted in SQL, a missing accuracy included | `=` instead of `IS NOT DISTINCT FROM` in the free-failure exclusion | red: the counting test (10 against 11, the failed line with no accuracy dropped) |
| The control API streams each row's accuracy | accuracy dropped from `toProto`; dropped from the reader's mapping | red, each: the streamed-accuracy test |

Each break was applied to the committed code, the whole suite run, and the file restored with `git checkout`.

## Weak points

- `ingested_through` is the gateways' own watermark, chosen over a time bound added to the control API's mark because a
  bound is a guess about queue lag that a stalled store or a long spool backlog can exceed without anyone seeing it.
  The watermark covers every record the gateway's recorder was given; a record counted lost (a full queue, a store that
  refused it, a spool tail torn before a restart) is passed by it, and is reported only by
  `gpuaas_gateway_usage_records_lost_total`.
  A request still being served is not covered and need not be: its record is stamped when it ends, after the watermark.
  It assumes one gateway clock: every `ended_at` and the watermark come from it, and a stamp is never placed below a
  watermark already advertised.
  The highest advertised watermark is kept in the ledger file before the page carrying it is sent, and a restarted
  recorder starts from it, so a clock stepped back across a restart does not place a record below a mark the control
  API holds; the cost is one small write to the ledger file per page that carries a watermark.
- A replaced ledger file (a new volume) starts with no floor, and its process may stamp records with a clock behind the
  old mark, so the control API drops the source's mark when it meets the new file and waits for that file's own.
  A file replaced again before it gave a mark leaves a gap from the beginning of time, so every window rated after that
  needs an administrator's settlement.
- A settlement cannot be corrected, so a wrong amount is final with its invoice.
  It never takes anything off, because a total below zero could not be closed by any later run.
- The control API does not know which invoices are final, so it stores a decision for a finalized window, which billing
  then never applies.
- A spool frame the writer cannot read back holds the gateway's watermark at that record's end until the process
  restarts, and records a previous process left hold back any watermark until they are written, so a damaged or
  backlogged spool keeps every invoice after it OPEN.
  That is the intended failure, but nothing alerts on a watermark that stopped moving yet.
- A gateway older than the watermark sends none, so its control API mark never moves and every invoice stays OPEN until
  the gateway is upgraded; the control API and gateway must be rolled out together.
- An invoice holding a line with no engine count stays OPEN until an administrator settles it ("Settlement" above): the
  ledger row will not change, so re-rating writes the same line.
  A line written before billing stored accuracy has none and keeps its open invoice OPEN the same way; deleting the
  open invoice's lines lets the next run rate them again with their accuracy.
- A failed request with `unknown` accuracy is finalized as a zero line.
  The meter reads `unknown` only when the response carried nothing it could read, so nothing it could count was
  served, but that is the meter's reading, not a proof that the engine did no work.
- An invoice left OPEN by an INCOMPLETE ledger is rated again by the daily runs of the following `retry-open-for`
  (7d); after that, and for a day no run attempted, it needs the manual `--from`/`--to` run.
- Reserved GPU-seconds per tenant have no source in the platform's contract yet; the allocator takes them as input.
- The instance-time rating has been run only on a test fixture: no session has yet recorded `instances.tsv` and
  `spot-price-history.json`, so the session script change is untested against AWS, and it was exercised only against a
  stubbed `aws` command (`SessionRecordingTest` runs the function from the committed script against it).
- The stale-execution release is safe only for runners bounded by the Pod deadline.
  `StaleAfterDeadlineTest` holds the shipped manifest and config apart by 5 minutes, but a runner started from another
  manifest, or with `BILLING_RUN_STALE_AFTER` set outside it, is not checked.
- The CronJob manifest has not been applied to any cluster, and no rehearsal script creates its Secrets.
- Nothing serves the REST API on kind yet: the manifest has the CronJob only, not a billing Deployment.
- The rehearsals that run billing (`hack/billing-e2e-kind.sh`, `hack/eks-integration/run.sh`) bind its ServiceAccount's
  token since #964.
  Only the first has been run since, on kind and with its `baseline` cell alone.
- The in-process server is a fake of the control API's `UsageService`; parity with the real one rests on the shared
  `.proto` and on the control API's own `UsageGrpcTest`, not on a test that runs both.
