# Which requests the gateway sends again after an engine fails

Date: 2026-12-28.
Issue: #1140.
Status: built and tested with stand-in engines in one process.
Nothing has run on a cluster or a GPU, and no figure here is a measurement.

## The question

An engine can accept a request and never answer it.
The gateway falls back only when it could not connect, so that request waits for the response header timeout of 30 s and ends in a 504, though a healthy engine stands beside it.
Sending it again without care could answer one request twice or charge for it twice.

So: which requests may the gateway send again, and when must it refuse?

## Decision

A request may be sent once more when its client has received nothing of an answer, after the first attempt is fenced off.
A stream that has begun is never continued and never replaced.

It is off by default.
`--resend-unanswered-after=10s` turns it on, and the duration is how long an engine may leave a streaming request without the first byte of its answer.

## Every phase

"Today" is the gateway without the flag, and it does not change.

| Phase | What the gateway knows | Today | With the flag | Why |
|---|---|---|---|---|
| not connected | the dial failed, so no byte was sent | falls back | the same, and it costs no budget | nothing can have been done twice |
| not connected, silent | the dial has not ended within the bound | waits for the dial timeout | fences and sends again | the connection may come up at that instant, so it is treated as a resend and pays for one |
| body being sent | a connection exists and the whole request was not written | 502 or 504 | fences and sends again | the engine may have the prompt, and the client has nothing |
| accepted, no header | the whole request was written | 502, or 504 after 30 s | fences and sends again | the engine may be generating, and nothing it produced has left the gateway |
| header, no content | a 2xx header came and no byte of body | the client gets the header, and a dead engine ends the stream with an error event | a stream's header is held back until the first body byte, or until the bound; before that, fences and sends again | a streaming engine sends its header before its first token, so this is where most waiting streams should be; an answer without a stream sends both together, so its header already counts as begun |
| content begun | at least one body byte went to the client | the stream ends with the error event and an aborted connection | the same | a second engine writes another text, and joining two answers is worse than an error |
| finished without usage | the answer ended, but no usage chunk came | one usage row without an engine count | the same | the client has its answer, and a second run to learn a count would be charged work nobody asked for |
| client gone | the request's context ended | the attempt is cancelled | the same, never sent again | nobody would read the answer |
| any other answer | the engine sent a status that is not 2xx | passed to the client | the same | a status is an answer, and the engine may have worked before it gave it |

Two answers of the gateway itself are not engine failures and are never sent again.
One is `admitted_backend_changed`, and the other is a refusal or failure of mutual TLS.
Another engine must not be a way around either.

"Content" is the first byte of the body and not the first token.
The gateway does not wait for a token, because any byte it passes on is something the client has.

## How the first attempt is fenced off

The order is: decide, end the first attempt, wait until it has returned, and only then open the second.

1. One lock decides between "the first byte arrived" and "the bound passed". Whichever takes it first wins, and the other does nothing.
2. The first attempt has a context of its own. Fencing cancels it, and the transport closes its connection. On HTTP/2 it resets the stream.
3. The second attempt starts in the same goroutine after the first has returned an error, so the two never run side by side in the gateway.
4. A response that arrives in that instant is closed unread. Its header and bytes were still held inside the attempt, so there is nothing to take back.

What an engine writes later meets a closed connection.
The usage meter reads the bytes on their way to the client, and the row is written once, when the handler ends.
So the fenced attempt has no way to the client, to the usage row, or to the timing series.

The fence holds inside the gateway and not inside the engine.
An engine that wakes up may still find the prompt in its socket and generate until it notices the closed connection.
That costs GPU time, which the platform pays and the tenant does not.

## Who may not be sent again

| Request | Why |
|---|---|
| one whose admission charged a single backend: HoldCap, `static-cap` within its budget, `prospective`, `serial-prefill`, `fixed-spacing` | the other engine never counted this work, so its cap could be exceeded |
| one whose engine an endpoint picker chose | the picker decides, and the gateway has one address |
| one whose model has one `InferenceDeployment` | the gateway knows the Service and not the Pod behind it, so a second try could reach the same dead engine |
| one over the budget below | an outage must not double the load |

The gateway cannot see whether a request has side effects.
It assumes that an engine only generates text: a tool call in an answer is run by the client, which receives one answer.
Where an engine itself runs tools or stores conversations, that assumption is wrong and the flag must stay off.

A second try always goes to another `InferenceDeployment`, never to the first one.

## The budget

A slow engine and a dead engine look the same from outside.
If every slow request were sent twice, a queue that is too long would become twice as long.

Each request that has a second backend adds `--resend-share` (0.1) to a budget, and each resend takes 1.
The budget starts full and holds at most `--resend-burst` (10).
So resends stay at or below 10% of those requests plus one burst of 10, however long the outage lasts.

There is one budget for each namespace and model, and separate ones for streams and other requests, each with its own burst.
A model in trouble cannot spend another's.
A request without a stream says nothing until its whole answer is done, so a long one can reach the 30 s header timeout with a healthy engine.
Those must not empty the budget of the streams.

A refused resend does no harm.
When the bound passes and the budget is empty, the first attempt is left running and any held header goes to the client, as without the flag.

## With the rest of the gateway

| Part | What happens |
|---|---|
| rate limit | the client sent one request, so one token is taken |
| tenant in-flight cap | one slot for the whole request; a fenced engine that still works is not counted |
| HoldCap and the reserving modes | not sent again, as above |
| `kv-aware` | it already asks every backend the request may reach, so a resend goes nowhere the guard did not judge |
| routing | the outstanding count and the pending prefill move to the second backend; the prefix index still names the first, as in today's fallback |
| grant | the second backend is opened under the same grant, so a deployment that changed meanwhile is refused with 503 |
| usage | one row, with what the second engine counted |
| streams | the bound applies, because a healthy engine's first byte comes early |
| other requests | no bound; a lost connection and the 30 s header timeout are the triggers |
| engine departure (`--retire-left-endpoints`) | separate; it keeps later requests away from a dead engine, and this feature covers those already waiting there |

The longest wait before a second try is the bound for a stream, and 30 s for another request.
The second attempt has today's limits: 30 s to its header, then the idle bound of five minutes.

## What an operator sees

| Where | What |
|---|---|
| `gpuaas_gateway_backend_resends_total` | requests for which a resend was due, by tenant, model, phase and result |
| request span | `gateway.resend.phase` and `gateway.resend.result`; each attempt is its own `gateway.upstream` span |
| request record and diagnostics | the same two words |
| `upstream_errors_total`, `backend_fallbacks_total` | the fenced attempt counts as one error, and an answered resend as one fallback |

The phases are `not_connected`, `sending`, `no_header` and `no_content`.
The results are `answered`, `failed` and `no_budget`.
`requests_total`, `backend_attempts_total` and the usage ledger count a request once, as before.

## Alternatives

| Alternative | Why not |
|---|---|
| Send again on any error, without a fence | the first engine may still answer, and nothing would stop a second answer or a second load |
| Hedging: open a second attempt while the first runs, take the faster | every slow request costs two generations, and two attempts write at once; it buys latency, and the problem here is loss |
| Client idempotency keys only | vLLM does not deduplicate by them, so the key promises what nobody keeps, and a client that has none is not helped; they remain the right tool for a client's own retry |
| A shorter header timeout | it turns the wait into an earlier 504, and it does not see an engine that sent its header and froze |
| Continue the stream on another engine | #986; the second engine needs the generated text as its prompt, and the answer has two authors |
| Send again to the same Service | the gateway cannot name the Pod it reached, so it cannot avoid it |
| Resend when the fault signal arrives instead of after a bound | faster, but it needs to know which engine holds which request, which the Service hides; it can be added later as a second trigger of the same fence |

## Predictions

| # | Prediction | Refuted by |
|---|---|---|
| P1 | No client receives bytes of two answers | one response with text of both engines |
| P2 | Each request has at most one usage row and is on one invoice line | two rows for one request |
| P3 | With an engine frozen, streams that waited there without content are answered within the bound plus the healthy engine's first-token time, as long as the budget lasts | a longer wait with `answered`, or such a stream lost with budget left |
| P4 | Streams that had begun are lost in every arm at the same rate | the resend arm loses fewer or more, beyond the spread between repetitions |
| P5 | Requests opened on the healthy engine rise by no more than the share plus the burst | a larger rise |
| P6 | Without a fault, no request is sent twice at a bound above the healthy first-token p99 | any resend in the control cell |

## Tests

`internal/gateway/resend_test.go` holds each row of the phase table.
The first engine there accepts the request, stays silent, and wakes up after the second has answered to finish its own answer with its own usage.
The specs run under the race detector, one of them with 95 requests whose first byte arrives at about the instant of the bound.
Each guard was removed once and a spec failed.

## Limits

- The engine is not told to stop. How long a woken engine works on a fenced request was not measured.
- One `InferenceDeployment` with several replicas gets nothing from this.
- The budget is kept in each gateway process, so N replicas have N bursts.
- Every request still goes to its first backend first. While that one is dead and still in its Service, each stream waits for the bound, and most requests are over the budget. Taking the engine out is the task of readiness and the fault signal.
- With the flag on, a client sees the header of a stream later than before, by at most the bound.
  A client that leaves in that time is recorded like one that left before the header, and a request that loses its in-flight slot gets a 502 and not a cut stream.
- A bound below the healthy first-token time sends healthy requests twice, until the budget stops it.
- A gateway that dies takes its requests with it. This is about engines.
- An engine that stops after the first byte still costs the client its stream.

## What the study must measure

On real GPUs, with two `InferenceDeployment`s of one model and both healthy at the start of every cell.

Arms, on the same faults and the same request trace:

1. readiness alone;
2. the GPU fault signal takes the engine out of its Service, with `--retire-left-endpoints`;
3. the same, with `--resend-unanswered-after`.

For each cell:

- the phase of every request at the instant of the freeze, from the engine's and the gateway's own records, because a cell without requests in a phase says nothing about it;
- requests lost in each phase, and the longest wait of a client;
- usage rows and invoice lines for each request, joined by request and entry id;
- the text of every answer, checked for one engine's mark;
- what the frozen engine did after it woke: requests it still worked on, tokens it generated for nobody, and for how long;
- requests opened on the healthy engine against the arm without resends, and its first-token p99 meanwhile;
- when vLLM sends its header and its first body byte, because the whole `no_content` row rests on it;
- resends in a cell without a fault, at a load near saturation.

A cell without one of these records is NO RESULT.
