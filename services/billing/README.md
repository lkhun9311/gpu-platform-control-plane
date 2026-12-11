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
| Restartable gRPC reader over `StreamUsageRecords`, cursor in the step ExecutionContext | `batch/UsageRowReader.kt` |
| Exact money: BigDecimal only, one rounding rule | `rating/Money.kt` |
| Idempotent invoice lines keyed by (tenant, window, entry id) | `persistence/BillingJdbc.kt`, `V1__billing.sql` |
| Reconciliation with `GetTenantUsage`: RECONCILED, or MISMATCH and the job fails | `RateUsageJobConfig.reconcileInvoice` |
| Read-only REST `GET /invoices/{tenant}?window=<from>/<to>`, HTTP Basic | `web/` |
| Instance-time cost of paid GPU sessions from recorded Spot price history | `infracost/InstanceTime.kt`, `infracost/aws/SessionEvidence.kt` |
| Allocation of a shared GPU's cost by reserved GPU-seconds | `infracost/Allocation.kt` |
| Estimate against the authoritative bill, with a JSON-file stub | `infracost/ActualCost.kt` |
| USD stored, KRW displayed at a pinned, versioned daily rate, VAT excluded | `fx/Krw.kt` |
| Daily CronJob on kind | `services/control-api/deploy/billing-kind.yaml` |

## Rules

- **Rounding.** A line is exact: prices have at most six decimal places per million tokens, so a line has at most twelve
  and is never rounded.
  An invoice total is the exact sum of its lines, rounded once, half-even, to the cent.
  KRW is that USD total times the pinned rate, half-even to whole won.
- **Rerun.** The JobRepository lives in billing's database (Flyway `V2__spring_batch.sql`).
  The same parameters after COMPLETED are refused and change nothing.
  After a failure in the rating step they restart it from the last committed cursor.
  After a MISMATCH they re-rate the whole window, and the upsert writes each line once.
- **Finality.** An invoice is final only when RECONCILED and every figure is pinned; Postgres triggers then refuse any
  change to it or its lines.
  Two invoices of one tenant may not overlap in time (an exclusion constraint).
- **No live calls.** Rating fetches no exchange rate and calls no AWS API; both are read from stored records.

## Running

```
cd services/billing && ./gradlew test     # Testcontainers Postgres 16 and an in-process gRPC server; needs Docker
./gradlew bootJar && docker build -t billing:dev .
```

A rating run is the same image with `BILLING_RUN_ENABLED=true` and `SPRING_MAIN_WEB_APPLICATION_TYPE=none`: it rates the
previous UTC day for `BILLING_RUN_TENANTS` at `BILLING_RUN_PRICE_VERSION`, exits 0 only if every tenant completed, and
treats an already-completed day as done.
`--from=<instant> --to=<instant>` rate another window, for a day the schedule missed, and `--tenant=<name>` narrows the
run; the manifest's comment has the kubectl command.

## Tests

36 tests: `RateUsageJobTest` (9), `MoneyTest` (6), `InstanceTimeRaterTest` (5), `SessionRecordingTest` (1), `AllocationAndBillTest` (4),
`InvoiceApiTest` (4), `RateCommandPlanTest` (3), `KrwStabilityTest` (1), `StaleExecutionTest` (1), `ProtoContractTest` (1), `ArchitectureTest` (1).
On a shared host, `TESTCONTAINERS_CPUSET=16-31` confines the Postgres container.
