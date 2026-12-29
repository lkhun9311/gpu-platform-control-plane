# How many streamed requests did users lose, when some of the records are missing?

Issue #1018, second part: the offline calculator, the alert replay and the budget state.
Date: 2026-12-29.
Status: built and tested offline; the thresholds below were fixed here, before any run used them.
Use: `go run ./cmd/sloledger score -gateway FILE -client FILE -client-meta FILE -budget FILE` and `go run ./cmd/sloledger replay -namespace NS POD=FILE`; `hack/check-slo-replay.sh` compares the replay with promtool.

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
The joint verdict takes the first of these that applies: bad when any objective calls the request bad, unknown when any is unknown, excluded when completion excludes it, good otherwise.
So a client that left late with nothing is jointly bad, although completion excludes it.

**New record fields, because they are truly missing.**
The done line gains `streamOutcome`, `model`, `maxContentGapNanos`, `lastContentUnixNanos`, `streamEndedUnixNanos` and `firstContentWaitNanos`, and the arrive line gains `stream`.
The outcome, the model and the two times are what the gateway already decided or stamped; the longest gap is one new comparison per content event.
`firstContentWaitNanos` is the wait the histogram observed, from the handler's entry, because the record's own first stamp is a little later.
`streamEndedUnixNanos` is the end the outcome was decided by, because the handler returns only when the engine closes its connection.
Request handling does not change.
`streamOutcome` is always written, as `none` for a request counted under no stream outcome, so a done line without it is known to come from a gateway that could not say.
A record without the fields is not guessed at: it counts as no gateway end, so its request is unknown unless a client row saw how it ended.
A done line that no gateway writes, with a time that runs backwards or an answer complete under a status that is not 2xx, is believed in nothing.
Such a line, an outcome the gateway could not see and an outcome name this reader does not know all count as no gateway end as well: a client row that saw how the request ended still decides its completion.

**The join.** The key is the request ID, and no time of one clock is ever subtracted from a time of the other.

| client row | gateway record | verdict for completion |
|---|---|---|
| ended, same class as the gateway | one done line | that class |
| ended, another class | one done line | unknown, counted as a disagreement |
| ended | arrive only, or none | the client's: a loss somebody saw is a loss |
| no answer at all (`transport`) | any | unknown |
| `[DONE]` came and the client still calls it cut | one done line | the gateway's: the client wants a content frame and the gateway does not |
| the same, or a status that is neither 2xx, 429 nor 5xx | arrive only, or none | unknown |
| none | done line | the gateway's |
| none | arrive only | unknown: in flight when the gateway stopped writing |

First content and the gap are the gateway's to decide, because the bar is on its clock and on its definition of a content event.
A client row alone proves neither: the client stamps a content line when it reads it, and the gateway when the whole event was flushed.

**Duplicates and retries.** Identical lines are one line, so a file given twice changes nothing.
Two different client rows for one schedule slot, one ID on two client rows, or a client row whose ID the gateway handled more than once make those requests unknown.
Without client rows each handling under a repeated ID is counted as the gateway counted it, because a caller may send one ID with every request.
Lines of an older gateway under that ID, which carry no stream field and no outcome, are unknown by themselves and take nothing from the handlings a later gateway recorded.
A client row without an ID cannot be paired.
While such rows exist, or client rows are missing, or a row's transport sent its request twice, every unpaired gateway handling is unknown too: the row that would have confirmed or contradicted it is not there.
One request can then be counted as two unknowns, which only widens the answer.

**Missing evidence.** A last line without its newline is dropped and the file is marked truncated.
A truncated gateway file with no client rows gives NO RESULT, because nothing says how many requests are missing.
So does one beside a client list that is empty or has rows missing, because such a list cannot say whose requests the lost end held.
A client file shorter than its meta's `rows_written` adds the difference as unknown requests, and a truncated client file without a meta gives NO RESULT.
A line that is not JSON anywhere else is an error and nothing is reported.

**Bounds.** With g good, b bad and u unknown, the loss is between b/(g+b+u) and (b+u)/(g+b+u).
The verdict is MET when the upper bound is within the budget, MISSED when the lower bound is over it, and NO RESULT otherwise, or when nothing was counted, or when evidence is missing.
Refused and excluded requests are printed beside every objective.

**Replay.** The same done lines become the counter series the gateway would have exported, one series per gateway process, sampled on a fixed step.
The step is a whole number of milliseconds, as Prometheus times its evaluations, and any other is refused.
Firing and recovery times are printed with their milliseconds.
The replay holds exactly the series the gateway creates: every series of a tenant and model from zero once that pair is routed, and for a request it never routed only the one outcome series its count created, which begins already raised.
A test drives the gateway and compares the two sets.
The rules' arithmetic, `rate` and `increase` with Prometheus' extrapolation and counter resets, the ratio, the bar and the count of five, is evaluated at each step, and the first firing and the recovery of each of the four burn alerts are printed.
The three alerts on missing series are not replayed, because a record says nothing about a scrape.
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

## Review of this design

An independent review raised twelve points, each checked against the code.
Ten changed the text above: missing client rows now demote unpaired gateway handlings, a client row no longer proves first content, a client's cut after `[DONE]` is no longer a loss by itself, the joint verdict has an order, the record gained the stream's end and the observed wait, and the replay's claim was narrowed three times.
One was rejected: counting an unpairable request twice turns MET into NO RESULT and never the reverse, which is the refusal this design prefers; it is a limit below.
One was a wording error about what the gateway already computed.

A second review, of the code, raised twelve more.
Ten were true and are fixed with a test each: a complete answer under a 503 and times that run backwards are refused, an ID that a contradicted slot also names is unknown, the budget's reader refuses counts that would overflow and bounds that are not those of its counts, a done line without an outcome is unknown without its arrive line too, no bound is printed while evidence is missing, first content stamped at the handler's end is unknown, a file given after the flags is an error, the bounds are compared with the enumeration, and the target of the good request is no longer called a guarantee.
One is a limit below: the replay begins a series when its first stream entered, and the gateway creates it a little later, at routing.
One changed a comment in the gateway: with content that left only as the handler returned, the recorded wait is not the one the histogram observed, and the ledger calls it unknown.

A third and last review raised eight.
Five were true and are fixed with a test each: a first content wait shorter than its own stamps and a client row whose outcome contradicts its status are refused, the replay refuses every line the ledger believes in nothing and every first content timed at the handler's end, and the budget's reader refuses anything after the object.
Two were this design saying less than it meant about repeated IDs and old records, and the two sentences above now say it.
One is a limit below: content an engine sends after `[DONE]`.

## Limits

- No committed evidence holds gateway request records, so the join and the replay have run only on rows written for the tests.
  The one fitting set of recorded rows is a client's alone: the six Redis-kill runs of `hack/gateway-ha/runs/gwha-run-3d`, 54,000 rows.
  Over them completion is MISSED in every run, 10,817 of the 54,000 requests being 5xx, and first content and the gap are NO RESULT.
- The existing client learns the request ID from the response, so a request that got no answer cannot be paired; a client that sends its own ID would close that.
- First content and the gap are measured only by the gateway, so client rows alone never give MET for them or for the good request; enough witnessed losses can still give MISSED.
- A client row without an ID and its gateway record are counted as two unknowns, so a killed gateway widens the answer by more than it lost.
- The state is `ok` on three good requests as on three thousand; the counts are beside it.
- The replay agrees with promtool on the series it builds, and those are not always the series a live Prometheus had.
  A stream that had its first content and then died with its gateway was in the live histogram and has no done line.
  A gateway that restarts appends to the same file with nothing marking the restart, so the replay shows no counter reset there; one file per process does.
  A live scrape can miss the first increments of a new series, and the replay samples every step.
  The replay begins a series on the first step after its first stream entered, and the gateway creates it a little later, at routing; across a step boundary the live alert has one sample less.
  A live Prometheus evaluates its rule groups apart, so an alert can read a ratio one interval old; the replay and the promtool test read the ratio of the same step.
- The comparison ran against promtool 2.55.1; Prometheus 3 leaves the first sample of a range out, which the replay does on request and which no promtool here has checked.
- A budget state is never `ok` while an objective counted nothing, so client rows alone, or streams without content, freeze.
- A 5xx the gateway sends before it has read the body is in no stream outcome; a client row still counts it as a lost request.
- The gateway goes on timing content an engine sends after `[DONE]`, so such a stream can have a gap its reader never waited for.
- One bar for every model; `spec.slo` is still not built.
- No cluster has run any of this.
