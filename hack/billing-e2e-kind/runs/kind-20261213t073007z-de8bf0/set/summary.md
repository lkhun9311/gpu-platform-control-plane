# Billing faults: the full set once and the cut cells 20 more times

Written by `hack/billing-e2e-kind/summarize_reps.py`; the set is `PASS`.

| Cell | Runs | PASS | Other verdicts | Streams cut |
|---|---|---|---|---|
| after-gap | 1 | 1 | - | - |
| api-restart | 1 | 1 | - | - |
| baseline | 1 | 1 | - | - |
| batch-kill | 1 | 1 | - | - |
| client-cancel | 21 | 21 | - | 168 |
| dup-id | 1 | 1 | - | - |
| engine-cut | 21 | 21 | - | 168 |
| gw-replaced | 1 | 1 | - | - |
| ingest-lag | 1 | 1 | - | - |

## Problems

- none
