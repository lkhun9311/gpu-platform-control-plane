# Usage to invoice on kind, one run

Written by `hack/billing-e2e-kind/score.py` from the files beside it; the verdict is `PASS`.

## Setup

- Commit `f51fca04bac929e44b2a7496706eb632b765bfcf`, tree clean under the built paths.
- EKS; engine: vLLM, the integration run's engine deployment eksint-engine/eksint-vllm.
- Tenant `eksint`, model `Qwen/Qwen2.5-3B-Instruct`, 200 streamed requests at concurrency 8 from a client Pod inside the cluster.
- Window `[2026-12-13T06:09:51Z, 2026-12-13T06:10:32Z)`, price version 1, settle-after shortened to 10s for the rehearsal.
- Component images and digests are in `images.tsv` and `built-images.tsv`.

## What was shown

- The client counted 200 requests, 18750 input and 10462 output tokens, from its own streams.
- Each of those requests has exactly one gateway ledger row in the window, the same entry id in the control API's ledger, and one invoice line whose tokens equal the client's.
- Smoke requests before the window (302 gateway rows) were left out of the invoice by the window, not by a filter.
- Billing's Job read the control API over gRPC as a USAGE_READER account, and the invoice is RECONCILED and final.
- Its exact amount 0.213180000000 USD, total 0.21 USD and 294 KRW equal the client's tokens at the seeded price and rate.

## What was not shown

- More than one tenant or price version.
- A rerun, a restart from a cursor, a late row (the MISMATCH path), or any injected failure.
- The 2-hour settle-after of the shipped CronJob; this run used 10s.
- A market exchange rate or a list price: both were seeded for the run.
- bcrypt for the usage-reader password; the rehearsal's account list uses `{noop}`.
- Billing's REST API; the invoice was read from billing's Postgres.
- Anything about time: the client, gateway and control API share one host clock, so a skew between machines was never in play.
