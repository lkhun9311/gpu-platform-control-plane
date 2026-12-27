# The 21 kept repetitions, scored again

Issue #933 asked whether the four `HARNESS_ERROR` repetitions of `engine-cut` were cut.
They were, and all 21 repetitions pass.
Nothing was run again: both programs below read the unchanged files of `../set.tar.xz`, whose 4,731 checksums the test verifies first.

## The four

Each had 8 streams in flight when the engine Pod was deleted, asked for at least 1,500 tokens (`min_tokens`) and received about 180.
None can have finished by itself, and the gateway closed every one within 25 ms of the harness's log line for the fault.

| Repetition | What the client received last | What the records prove | Class | What was billed in the run | Defect of |
|---|---|---|---|---|---|
| `cuts-04`, `cuts-05`, `cuts-12` | tokens, an `InternalServerError` event, `[DONE]` | no count | unknown, 24 of 24 | nothing, and each invoice stayed `OPEN` | the scorer |
| `cuts-06` | tokens, `finish_reason: "abort"`, the engine's usage, `[DONE]` | the engine's own final count | exact, 8 of 8 | that count: 750 input and 1,424 output tokens, $0.02361, final | the scorer; the platform's label, not its charge |

The scorer took `[DONE]` as the end of a whole answer.
vLLM v0.27.1 also sends it after giving a stream up: told to stop without a drain time, it aborts the running requests.
That the client then sees an abort, an engine error or a dropped connection fits a race between that shutdown and the kill one second later, which these files do not show directly.

The platform had one defect here, and it was not in the money.
The gateway recorded the eight aborted answers of `cuts-06` as `completed`.
It now records such an answer as `incomplete`, with the engine's count unchanged.
The present scorer notes the old label on this run and fails it on a run of the new gateway.

## "You fixed the scorer, not the billing"

The rows and invoices are the ones the run wrote on 2026-12-13, before either program existed, and they were not touched.
So the question is only whether they were right, and a program that shares nothing with the scorer answers it.

`expect_class.py` is given the client's files and nothing else: no row, no invoice, no fault record, no verdict.
It decides from the engine's frames whether a request's count is proven.
`compare_class.py` then holds that against the rows and the invoices, and computes each final amount itself.

| Expected from the records | In the platform | Requests |
|---|---|---:|
| exact | exact, at the same two counts and the same money | 1,278 |
| exact | no row, and the invoice not final | 20 |
| unknown | unknown, billed nothing, and the invoice not final | 328 |

48 of 49 cells agree.
The other is `gw-replaced`, whose fault deletes the gateway's ledger file before it was read: 20 proven requests are gone, and the invoice says so by staying open.
No invoice was final with an unknown in it, and no request was billed a token its records do not prove.

## What this does not show

- No request of the set was refused, so that class was not tested.
- The engine's own log was not kept. "The engine's records" here are the frames it sent, as the client received them.
- `gw-killed` did not run on EKS.
- An unknown that becomes exact: only `ingest-lag` had records arrive late, and all of them were counted.
- How often each ending happens. The 21 sets of streams ended 17, 3 and 1 times in the three ways, all with the same Pod deletion on one engine.

## Whether the record is whole

`evidence.py` declares what each cell's record must hold and is asked before either program reads one.
Nothing it declares is missing from the 49 cells.
Two things did not exist in that harness and are not asked of this set: the list of requests written before each was sent, and whether tokens arrived in the second before the fault.
That every planned request was sent rests here on the line the client wrote when each one ended.

## Files

- `summary.md` and `summary.json`: `summarize_reps.py` after the present `score_cells.py`.
- `classes.txt` and `classes.json`: `compare_class.py` over the 21 runs.

`python3 hack/billing-e2e-kind/test_kept_set.py` unpacks the archive and checks every figure above that a program printed.
