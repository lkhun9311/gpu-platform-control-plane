# How many streamed requests did users lose, when some of the records are missing?

Issue #1018, second part: the offline calculator, the alert replay and the budget state.
Date: 2026-12-29.
Status: design; the thresholds below are fixed here, before any run uses them.

## Question

When replies stream and some observations are missing, how many requests did users lose, and when should somebody be woken?

## What exists

[The design of 2026-12-25](2026-12-25-streaming-objectives-design.md) gave the gateway one outcome per stream, two objectives and burn-rate alerts tested with promtool.
Its counters are incremented when the handler returns, so a request held by a killed gateway is in no outcome.
The gateway's request record (`internal/gateway/requestrecord.go`) writes an `arrive` line that is synced before admission and a `done` line on every way out.
The done line has no stream outcome, no model and no gap, and the arrive line does not say whether a stream was asked for.
The load client of `experiments/gateway-ha/loadgen` writes one row per scheduled request with a closed outcome vocabulary, and a meta file with the number of rows it wrote.
Nothing joins the two, nothing publishes a budget, and the gap between chunks has no objective.

## Decision

**Records, not counters.** `internal/sloledger` reads the gateway's record files and, when there is one, the client's rows, and gives every request one verdict for each objective: good, bad, excluded or unknown.
`cmd/sloledger` prints the report and writes the budget state.

**Four objectives.**

| objective | bar | target | decided by |
|---|---|---|---|
| completion | the answer reached `[DONE]` under a 2xx | 99% | as on 2026-12-25 |
| first content | within 1.5 s of entering the gateway | 95% | as on 2026-12-25 |
| gap | no wait over 5 s between content events, or from the last one to the end | 99% | new: 5 s is the largest edge of the gap histogram, and 99% is a choice |
| good request | good in all three | 93% | new: 100% less the three budgets added |

No run was read to choose the new numbers.
A request is jointly bad when any objective calls it bad, unknown when none does and one is unknown, and excluded only when completion excludes it.

**Three new fields, because they are truly missing.**
The done line gains `streamOutcome`, `model`, `maxContentGapNanos` and `lastContentUnixNanos`, and the arrive line gains `stream`.
The gateway already computes each of them; request handling does not change.
A record without them is not guessed at: its request is unknown.

**The join.** The key is the request ID, and no time of one clock is ever subtracted from a time of the other.

| client row | gateway record | verdict for completion |
|---|---|---|
| ended, same class as the gateway | one done line | that class |
| ended, another class | one done line | unknown, counted as a disagreement |
| ended | arrive only, or none | the client's: a loss somebody saw is a loss |
| no answer at all (`transport`) | any | unknown |
| none | done line | the gateway's |
| none | arrive only | unknown: in flight when the gateway stopped writing |

First content and the gap are the gateway's to decide, because the bar is on its clock.
A client row alone can prove first content good (its wait contains the gateway's) and never bad, and it proves nothing about the gap.

**Duplicates and retries.** Identical lines are one line, so a file given twice changes nothing.
Two different client rows for one schedule slot, one ID on two client rows, or more than one handling under one ID make those requests unknown.
A client row without an ID cannot be paired; while such rows exist every unpaired gateway handling is unknown too, so a pair that cannot be made only widens the answer.

**Missing evidence.** A last line without its newline is dropped and the file is marked truncated.
A truncated gateway file with no client rows gives NO RESULT, because nothing says how many requests are missing.
A client file shorter than its meta's `rows_written` adds the difference as unknown requests.
A line that is not JSON anywhere else is an error and nothing is reported.

**Bounds.** With g good, b bad and u unknown, the loss is between b/(g+b+u) and (b+u)/(g+b+u).
The verdict is MET when the upper bound is within the budget, MISSED when the lower bound is over it, and NO RESULT otherwise, or when nothing was counted, or when evidence is missing.
Refused and excluded requests are printed beside every objective.

**Replay.** The same done lines become the counter series the gateway would have exported, one series per gateway process, sampled on a fixed step.
The rules' arithmetic, `rate` and `increase` with Prometheus' extrapolation and counter resets, the ratio, the bar and the count of five, is evaluated at each step, and the first firing and the recovery of each alert are printed.
It replays one clock only.

**Budget state.** `gpuaas.slo.budget/v1`, one JSON object: for each objective the four counts, both bounds, the target and a state `ok`, `spent` or `unknown`; an overall state that is `spent` if any is, else `unknown` if any is, else `ok`; and `freeze`, true unless the overall state is `ok`.
The window is the record set that was given, and the reader chooses that set.

## Rejected

| alternative | why not |
|---|---|
| derive the outcome from status and `cutShort` | a clean end without `[DONE]` and an engine error event both read as a complete 200 |
| read the budget from Prometheus | the counter never sees a killed gateway's requests, which is the trap the issue names |
| count an unknown as lost | one number again, and wrong in the other direction |
| correct the client's clock to the gateway's | the offset is itself an estimate; not subtracting needs none |
| let the client's late first content count as bad | its wait includes the network and the queue before the gateway |

## Failure cases

A cut stream under 200, a client that left by itself, a client that left late with nothing, a killed gateway, a file given twice, a retried ID, a torn last line, an empty record set, a counter reset in the replay, two records that disagree, a done line whose end is before its start.

## What would refute it

- A record set for which the calculator gives a verdict and some assignment of its unknowns gives the other.
- A request that is in a record and in no count.
- A series for which promtool and the replay differ in any evaluation step.
- A shift of every client time that changes a count.

## Tests

Table tests for each failure case, each guard with one mutation seen caught.
A randomized comparison: stories are generated with their true classes, written as records in random order with duplicates, and the counts must equal the generator's; the bounds and the verdict must equal an enumeration of every assignment of the unknowns.
The replay's alert states are written as a promtool test and promtool must agree at every step.
One run over rows already in the repository.

## Limits

- No committed evidence holds gateway request records, so the join has run only on rows written for the tests.
- The existing client learns the request ID from the response, so a request that got no answer cannot be paired; a client that sends its own ID would close that.
- The gap is measured only by the gateway, so client rows alone give NO RESULT for the gap and for the good request.
- The state is `ok` on three good requests as on three thousand; the counts are beside it.
- The replay assumes one sample per step and a series that begins with the process's first stream.
- One bar for every model; `spec.slo` is still not built.
- No cluster has run any of this.
