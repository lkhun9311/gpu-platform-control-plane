# Billing

A Kotlin Spring Boot 3.5 and Spring Batch 5 service that turns metered usage into invoices.
The control API meters: it keeps the append-only usage ledger copied from the gateways.
Billing rates: it applies a versioned price table to that ledger and reconciles what it billed with what was metered.
It reads the control API only through its gRPC port (`UsageService`), and never its database.
The design and the alternatives weighed are in `docs/superpowers/specs/2026-12-12-billing-service-design.md`.

## What it does

| Duty | Where |
|---|---|
| Token rating: `rateUsageJob` (tenant, closed window, price version) | `batch/RateUsageJobConfig.kt` |
| Restartable gRPC reader over `StreamUsageRecords`, cursor in the step ExecutionContext and sent back as the stream's `after` | `batch/UsageRowReader.kt` |
| Exact money: BigDecimal only, one rounding rule | `rating/Money.kt` |
| Idempotent invoice lines keyed by (tenant, window, entry id) | `persistence/BillingJdbc.kt`, `V1__billing.sql` |
| Reconciliation with `GetTenantUsage`: RECONCILED, or MISMATCH and the job fails; INCOMPLETE, invoice left OPEN and the job fails, while the control API's `ingested_through` is before the window's end or a line has no engine token count; SETTLED when an administrator's decision covers both | `RateUsageJobConfig.reconcileInvoice` |
| Read-only REST `GET /invoices/{tenant}?window=<from>/<to>`, HTTP Basic | `web/` |
| Read-only REST `GET /invoices/{tenant}/windows`: which windows have an invoice, newest first and at most 200 | `web/` |
| Read-only REST `GET /invoices/{tenant}/charged?from=&to=`: the sum of `totalUsd` over the final invoices wholly in the period, null without one, and how many invoices of it are not in the sum | `web/` |
| Instance-time cost of paid GPU sessions from recorded Spot price history | `infracost/InstanceTime.kt`, `infracost/aws/SessionEvidence.kt` |
| Allocation of a shared GPU's cost by reserved GPU-seconds | `infracost/Allocation.kt` |
| Estimate against the authoritative bill, with a JSON-file stub | `infracost/ActualCost.kt` |
| USD stored, KRW displayed at a pinned, versioned daily rate, VAT excluded | `fx/Krw.kt` |
| Daily CronJob on kind | `services/control-api/deploy/billing-kind.yaml` |

## Connection to the control API

Billing dials `BILLING_CONTROL_API_TARGET` over TLS and verifies that the certificate names the target's host.
`BILLING_CONTROL_API_CA_FILE` names the PEM CA to trust, and billing does not start without it.
A control API whose certificate a public CA signed needs that CA's file here too, such as the system's bundle.
`BILLING_CONTROL_API_PLAINTEXT=true` is for local development against a plaintext control API; it logs a warning, and is
refused beside a CA file.

It calls with the signed token in `BILLING_CONTROL_API_TOKEN_FILE`, read again for every call because the kubelet
replaces it before it expires.
Over TLS billing does not start without that file.
`BILLING_CONTROL_API_USER` and `BILLING_CONTROL_API_PASSWORD` are for local development over plaintext, against a control
API that accepts passwords; a password beside a token file is refused.

## Rules

- **Rounding.** A line is exact: prices have at most six decimal places per million tokens, so a line has at most twelve
  and is never rounded.
  An invoice total is the exact sum of its lines, rounded once, half-even, to the cent.
  KRW is that USD total times the pinned rate, half-even to whole won.
- **Rerun.** The JobRepository lives in billing's database (Flyway `V2__spring_batch.sql`).
  The same parameters after COMPLETED are refused and change nothing.
  After a failure in the rating step they restart it from the last committed cursor, and the control API sends only the
  rows after it.
  After a MISMATCH or an INCOMPLETE ledger they re-rate the whole window, and the upsert writes each line once.
  After a runner died between finalizing and recording COMPLETED, the released execution's restart finds the invoice
  final at the same price version and completes without touching it.
- **Finality.** An invoice is final only when RECONCILED or SETTLED and every figure is pinned; Postgres triggers then refuse any
  change to it or its lines.
  A line cannot move from one invoice to another.
  Two invoices of one tenant may not overlap in time (an exclusion constraint).
- **Completeness.** Matching totals finalize an invoice only when the control API vouches that its ledger is complete
  through the window's end (`ingested_through`); both sides of the comparison read that ledger, so a match alone cannot
  show it was whole.
  `ingested_through` is the gateways' own watermark, so a record still queued in a gateway when the control API read it
  holds it below that record's end.
- **Settlement.** A window the ledger cannot prove is finalized only by decisions an administrator made at the control API
  (`services/control-api/README.md`, "Settling usage the ledger cannot establish").
  Its state is SETTLED and never RECONCILED, and a window that needed no decision is never SETTLED; Postgres refuses either.
  `settlements` in the invoice response names each decision, its reason and its adjustment, which is a line of its own:
  `amountUsdExact` is the rated lines plus the adjustments, and no rated line changes.
  A tenant's own account gets `uncountedRequests`, `adjustmentUsd` and `settledAt` of each, and an administrator gets every field.
  A decision on lines without an engine count is used only while billing counts exactly that many.
  A decision never takes anything off, because billing makes no refund.
  A decision made after the invoice is final is never applied.
  The daily run picks a decision up within `BILLING_RUN_RETRY_OPEN_FOR`; an older window needs `--from` and `--to`.
- **Accuracy.** Every line keeps the gateway's accuracy for its row.
  An `engine_partial` line is priced as the lower bound it is, and a failed request the meter could not read is a zero
  line; both may be finalized, and `byAccuracy` in the invoice response shows them.
  A line with no engine count on a served request (`estimated`, `unknown`, or no accuracy sent) keeps the invoice OPEN until it is settled.
- **Account.** Billing's token is bound to `USAGE_READER` at the control API, which reads every tenant's usage and
  nothing else.
- **No live calls.** Rating fetches no exchange rate and calls no AWS API; both are read from stored records.

## Running

```
cd services/billing && ./gradlew test     # Testcontainers Postgres 16 and an in-process gRPC server; needs Docker
./gradlew bootJar && docker build -t billing:dev .
```

A rating run is the same image with `BILLING_RUN_ENABLED=true` and `SPRING_MAIN_WEB_APPLICATION_TYPE=none`: it rates the
previous UTC day for `BILLING_RUN_TENANTS` at `BILLING_RUN_PRICE_VERSION`, exits 0 only if every tenant completed, and
treats an already-completed day as done.
After that day it rates again every window of those tenants from the last `BILLING_RUN_RETRY_OPEN_FOR` (7d) whose
invoice an earlier run left not final, so a night that failed is retried by the following nights.
An invoice with no line yet follows the price version of the run, so a window that failed on a model without a price
is rated once a version that lists the model is configured.
An invoice that holds lines is retried at the version of those lines, and lines rated at one version are refused once
the invoice names another.
`--from=<instant> --to=<instant>` rate another window and nothing else, and `--tenant=<name>` narrows the run; the
manifest's comment has the kubectl command.

### A night that never ran

Each tenant has a stored billing start day (`tenant_billing_starts`), the first UTC day it is billed for.
A scheduled run writes it from `BILLING_RUN_START_DAY` for a tenant that has none, and refuses a tenant that has neither.
After its own day the run rates every closed UTC day since the start day that no invoice meets, oldest first, and then
the invoices that are not final.
So a day whose night never ran gets its invoice from the next night that does, and a second run finds nothing to do.

| Rule | Where it is enforced |
|---|---|
| No invoice begins before the tenant's start day | trigger `invoices_not_before_billing_start` |
| The start day moves only earlier and is never deleted | triggers on `tenant_billing_starts` |
| An invoice never changes its tenant or window | trigger `invoices_key_is_fixed` |
| Two runs cannot make two invoices for one day | the primary key, the exclusion constraint and the JobRepository |

A day that an invoice covers only in part is not rated: the run names it and exits non-zero until the rest is rated
with `--from` and `--to`.
A not-final invoice is retried while its window, or the day it was made, is inside `BILLING_RUN_RETRY_OPEN_FOR`.
To bill earlier days, move the day back: `UPDATE tenant_billing_starts SET start_day = '2026-11-01' WHERE tenant_id = 'load'`.
The catch-up has no limit on how far back it reaches, and a backlog longer than the Pod's deadline continues the next night.

### GPU time

With `BILLING_GPU_METER_URL` set, a run reads the operator's GPU meter export for the tenant and window before it rates
any token row, and writes one line per pod that held GPUs in the window (`invoice_gpu_lines`).
A line is the pod's GPUs times the nanoseconds it held them inside the window times the price of its GPU class in USD
per GPU-second (`gpu_prices`, at most nine decimal places), which is exact at eighteen places.
The invoice's exact amount is the sum of its token lines, its GPU lines and its settlements, and it is rounded once.
`GET /invoices/{tenant}` answers the GPU part under `gpu`, with subtotals by the evidence for each pod's end.

The window is not rated, and the invoice stays open with every reason recorded by name, when:

- the meter's coverage does not hold the window from end to end, so a stretch it did not record is never read as zero;
- the meter saw a pod it could not time, or a row has no end and nothing vouches for it at the window's end;
- the GPU class has no price in the invoice's price version.

A retry reads the ledger again, so the invoice finalizes once the ledger covers the window.
A stretch the ledger never recorded stays a refusal: there is no decision yet by which an administrator closes such a
window, as there is for token rows that were lost.
The GPU class is the resource name the meter counts (`nvidia.com/gpu`), which is all the ledger supplies today.
Without the URL no GPU time is rated: the invoice's GPU figures are NULL and `gpu` is null, which is not zero.
An invoice that was final before the URL was set stays as it is.
An open invoice that holds GPU lines of an earlier attempt is not made final by a run without the URL.
GPU lines do not hold an invoice at its price version: a run at another version, with the meter configured, removes them
and rates them again.
A price version that invoices already use can still gain the price of a GPU class it lacks; no price is ever rewritten.

| Rule | Where it is enforced |
|---|---|
| A line's amount is its GPU-nanoseconds times its price | CHECKs on `invoice_gpu_lines` |
| A rating's coverage holds its window | CHECK on `invoice_gpu_ratings` |
| A final invoice's GPU figures are the sums of its lines | trigger `invoices_gpu_figures_match_lines` |
| The GPU rows of a final invoice do not change | triggers on `invoice_gpu_lines` and `invoice_gpu_ratings` |
| A GPU price is not changed once written | trigger on `gpu_prices` |

`hack/gpu-invoice-kind.sh` rehearses a held GPU and a dropped stretch on kind with simulated GPUs.

## Metrics

Billing exports none, and Prometheus has no monitor for it.
It is deployed as a CronJob that opens no HTTP port and exits when the day is rated, so a scrape would have nothing to reach.
A run's result is its exit code, the Job's status and the reconciliation row in billing's database.
The invoice API answers only where the image is started as a web service, which no shipped manifest does; a deployment that
does so needs a metrics port of its own first, as the control API has.

## What CI runs

Each command below is the one a workflow job runs, from the directory shown.
`hack/check-component-gates.py` fails when a job's command is missing from this list.

| Gate | Directory | Command | Workflow |
|---|---|---|---|
| Tests | `services/billing` | `./gradlew test --console=plain` | `billing.yml` |
| Stated test count | repository root | `python3 -I hack/check-control-api-test-count.py services/billing/README.md services/billing/build/test-results/test` | `billing.yml` |
| Kotlin lint | `services/billing` | `./gradlew detekt --console=plain` | `jvm-gates.yml` |
| Library scan | repository root | `python3 -I hack/vuln-scan.py jar services/billing` | `jvm-gates.yml` |
| Image scan | repository root | `python3 -I hack/vuln-scan.py image billing` | `image-scan.yml` |

- The lint is detekt with `detekt-baseline.xml`: the findings of the day the gate was added are listed there, and only a new one fails.
  `./gradlew detektBaseline` rewrites the list; a change to it is reviewed like code.
  `detekt.yml` holds the rules changed from detekt's defaults.
- The two scans fail on a HIGH or CRITICAL finding that has a fixed version, in the jar's libraries and in the image's packages.
  `hack/vuln-scan/trivyignore.yaml` lists what is accepted for now, each with its reason and the day that ends.
- CodeQL analyses the Java and Kotlin of this service from a build of its own (`codeql.yml`).

## Tests

121 tests: `GpuInvoiceTest` (12, GPU lines, refusals and frozen rows against Postgres), `GpuRatingTest` (8, the rating rules), `GpuMeterContractTest` (4, the operator's golden page and the HTTP source), `MissedDayCatchUpTest` (13, a night that never ran and the billing start day), `SettledWindowTest` (7, a window closed by an administrator's decision), `ControlApiChannelTest` (9, the channel against a real TLS port), `RateUsageJobTest` (17), `OpenWindowRecoveryTest` (10), `MoneyTest` (8), `InstanceTimeRaterTest` (5), `SessionRecordingTest` (2), `AllocationAndBillTest` (4),
`InvoiceApiTest` (11), `InvoiceSnapshotTest` (1, one answer from one database snapshot), `RateCommandPlanTest` (3), `KrwStabilityTest` (1), `StaleExecutionTest` (3), `ProtoContractTest` (1), `ArchitectureTest` (1),
`StaleAfterDeadlineTest` (1).
On a shared host, `TESTCONTAINERS_CPUSET=16-31` confines the Postgres container.
