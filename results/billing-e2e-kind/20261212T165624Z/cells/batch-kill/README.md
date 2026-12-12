# Usage to invoice on kind, one run

Written by `hack/billing-e2e-kind/score.py` from the files beside it; the verdict is `PASS`.

## Setup

- Commit `71ef81414661d547286c201188ccc91467675b49`, tree clean under the built paths.
- One kind node; engine: CPU stub (stub://profile?tokens=32&ttft-ms=5&itl-ms=2&usage=request; long streams stub://profile?tokens=2000&ttft-ms=5&itl-ms=5&usage=request), no GPU.
- Tenant `load`, model `qwen2.5-3b-instruct`, 600 streamed requests at concurrency 8 from a client Pod inside the cluster.
- Window `[2026-12-12T17:03:40Z, 2026-12-12T17:03:53Z)`, price version 1, settle-after shortened to 10s for the rehearsal.
- Component images and digests are in `images.tsv` and `built-images.tsv`.

## What was shown

- The client counted 600 requests, 77550 input and 19200 output tokens, from its own streams.
- Each of those requests has exactly one gateway ledger row in the window, the same entry id in the control API's ledger, and one invoice line whose tokens equal the client's.
- Smoke requests before the window (622 gateway rows) were left out of the invoice by the window, not by a filter.
- Billing's Job read the control API over gRPC as a USAGE_READER account, and the invoice is RECONCILED and final.
- Its exact amount 0.520650000000 USD, total 0.52 USD and 728 KRW equal the client's tokens at the seeded price and rate.

## What was not shown

- A GPU engine, a real tokenizer, or more than one tenant, model, window or price version.
- On its own, what the fault did: this is one cell of a fault run, and the fault, its observations and the cell's own verdict are in fault.json, cell-verdict.json and the run's README.md.
- The 2-hour settle-after of the shipped CronJob; this run used 10s.
- A market exchange rate or a list price: both were seeded for the run.
- bcrypt for the usage-reader password; the rehearsal's account list uses `{noop}`.
- Billing's REST API; the invoice was read from billing's Postgres.
- Anything about time: the client, gateway and control API share one host clock, so a skew between machines was never in play.
