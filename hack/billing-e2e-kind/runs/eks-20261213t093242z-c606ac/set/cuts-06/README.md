# Usage to invoice under faults, one run

Written by `hack/billing-e2e-kind/score_cells.py` from the files beside it; the verdict is `HARNESS_ERROR`.

- Commit `f32e91bd81957578032b36dc45efb2c392bea5a1`, target `eks`.
- Engine: vLLM, the integration run's engine deployment eksint-engine/eksint-vllm.
- Each cell is its own window and invoice; its files, `fault.json` and `cell-verdict.json` are under `cells/<cell>/`.

| Cell | Verdict | Final | Status | Served attempts | Without a line | Uncounted lines | Gaps over window |
|---|---|---|---|---|---|---|---|
| engine-cut | HARNESS_ERROR | True | RECONCILED | 8 | 0 | 0 | 0 |
| client-cancel | PASS | False | OPEN | 8 | 0 | 8 | 0 |

## Reasons

- engine-cut (harness error): 8 stream(s) reached [DONE] after the fault, so it did not cut them
- engine-cut (not exercised): no stream had content and was then cut

## What this run does not show

- More than one gateway replica, a Postgres failure, clock skew between machines, or a network partition.
- Recovery of a lost row: the chain detects a loss and keeps the invoice open; it does not bring the row back.
- How an open invoice is resolved: no operator path exists, so a window with a loss or an uncounted line stays open.
- Load or scale: each cell runs once, at the sizes in its settings.json.
