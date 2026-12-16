# Billing faults: the full set once and the cut cells 20 more times

Written by `hack/billing-e2e-kind/summarize_reps.py`; the set is `FAIL`.

| Cell | Runs | PASS | Other verdicts | Streams cut |
|---|---|---|---|---|
| after-gap | 1 | 1 | - | - |
| api-restart | 1 | 1 | - | - |
| baseline | 1 | 1 | - | - |
| batch-kill | 1 | 1 | - | - |
| client-cancel | 21 | 21 | - | 168 |
| dup-id | 1 | 1 | - | - |
| engine-cut | 21 | 17 | HARNESS_ERROR 4 | 136 |
| gw-replaced | 1 | 1 | - | - |
| ingest-lag | 1 | 1 | - | - |

## Problems

- cuts-04: verdict HARNESS_ERROR
- cuts-04: engine-cut cell verdict HARNESS_ERROR
- cuts-05: verdict HARNESS_ERROR
- cuts-05: engine-cut cell verdict HARNESS_ERROR
- cuts-06: verdict HARNESS_ERROR
- cuts-06: engine-cut cell verdict HARNESS_ERROR
- cuts-12: verdict HARNESS_ERROR
- cuts-12: engine-cut cell verdict HARNESS_ERROR
