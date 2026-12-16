# Usage to invoice on kind, one run

Written by `hack/billing-e2e-kind/score.py` from the files beside it; the verdict is `PASS`.

## Setup

- Commit `f32e91bd81957578032b36dc45efb2c392bea5a1`, tree clean under the built paths.
- EKS; engine: vLLM, the integration run's engine deployment eksint-engine/eksint-vllm.
- Tenant `eksint`, model `Qwen/Qwen2.5-3B-Instruct`, 300 streamed requests at concurrency 8 from a client Pod inside the cluster.
- Window `[2026-12-13T07:35:19Z, 2026-12-13T07:35:51Z)`, price version 1, settle-after shortened to 10s for the rehearsal.
- Component images and digests are in `images.tsv` and `built-images.tsv`.

## What was shown

- The client counted 300 requests, 38775 input and 18000 output tokens, from its own streams.
- Each of those requests has exactly one gateway ledger row in the window, the same entry id in the control API's ledger, and one invoice line whose tokens equal the client's.
- Smoke requests before the window (539 gateway rows) were left out of the invoice by the window, not by a filter.
- Billing's Job read the control API over gRPC as a USAGE_READER account, and the invoice is RECONCILED and final.
- Its exact amount 0.386325000000 USD, total 0.39 USD and 546 KRW equal the client's tokens at the seeded price and rate.

## What was not shown

- More than one tenant or price version.
- On its own, what the fault did: this is one cell of a fault run, and the fault, its observations and the cell's own verdict are in fault.json, cell-verdict.json and the run's README.md.
- The 2-hour settle-after of the shipped CronJob; this run used 10s.
- A market exchange rate or a list price: both were seeded for the run.
- bcrypt for the usage-reader password; the rehearsal's account list uses `{noop}`.
- Billing's REST API; the invoice was read from billing's Postgres.
- Anything about time: the client, gateway and control API share one host clock, so a skew between machines was never in play.
