# Usage to invoice under faults, one run

Written by `hack/billing-e2e-kind/score_cells.py` from the files beside it; the verdict is `PASS`.

- Commit `71ef81414661d547286c201188ccc91467675b49`, target `kind`.
- Engine: CPU stub (stub://profile?tokens=32&ttft-ms=5&itl-ms=2&usage=request; long streams stub://profile?tokens=2000&ttft-ms=5&itl-ms=5&usage=request), no GPU.
- Each cell is its own window and invoice; its files, `fault.json` and `cell-verdict.json` are under `cells/<cell>/`.

| Cell | Verdict | Final | Status | Served attempts | Without a line | Uncounted lines | Gaps over window |
|---|---|---|---|---|---|---|---|
| baseline | PASS | True | RECONCILED | 200 | 0 | 0 | 0 |
| dup-id | PASS | True | RECONCILED | 20 | 0 | 0 | 0 |
| api-restart | PASS | True | RECONCILED | 300 | 0 | 0 | 0 |
| ingest-lag | PASS | True | RECONCILED | 100 | 0 | 0 | 0 |
| batch-kill | PASS | True | RECONCILED | 600 | 0 | 0 | 0 |
| engine-cut | PASS | False | OPEN | 8 | 0 | 8 | 0 |
| client-cancel | PASS | False | OPEN | 8 | 0 | 8 | 0 |
| gw-replaced | PASS | False | OPEN | 20 | 20 | 0 | 1 |
| gw-killed | PASS | False | OPEN | 4 | 4 | 0 | 1 |
| after-gap | PASS | True | RECONCILED | 50 | 0 | 0 | 0 |

## Reasons


## What this run does not show

- More than one gateway replica, a Postgres failure, clock skew between machines, or a network partition.
- Recovery of a lost row: the chain detects a loss and keeps the invoice open; it does not bring the row back.
- How an open invoice is resolved: no operator path exists, so a window with a loss or an uncounted line stays open.
- Load or scale: each cell runs once, at the sizes in its settings.json.
