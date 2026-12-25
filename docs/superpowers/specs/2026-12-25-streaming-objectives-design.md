# When is a streamed answer lost, and when should somebody be woken?

Issue #1018, first part: the objectives, the outcome series, the burn-rate alerts and a sample route to a webhook.
Date: 2026-12-25.
Status: rules and gateway change tested with promtool and with stub engines in Go tests; no cluster has run them.

A streamed reply sends its 200 before it can fail.
Until now a stream cut after its first token was a success in `requests_total`, and nothing said how many such failures are too many.

## The two objectives

| objective | target | window |
|---|---|---|
| completion | 99% of counted streams reach the end of their answer | 30 days |
| first content | 95% of streams have their first content within 1.5 s of reaching the gateway | 30 days |

They are a lab profile, one bar for every model, and not a promise to a customer.
No run was read to choose them, and they were fixed before any run used them.
1.5 s at p95 is the `ttftP95Ms: 1500` that `docs/02_CONTROL_PLANE_API.md` has advertised since 2026-08-07.
99% is a choice with no measurement behind it; at 95% the hour-long page would need 72% of the streams to be lost.
A run that uses them states any change before it starts.

## Which requests count

A request counts once its body has asked for a stream, whether or not a backend was reached.
The gateway gives each one exactly one outcome when it ends (`internal/gateway/slo.go`).

| outcome | completion | why |
|---|---|---|
| `complete` | good | the client has the answer up to `[DONE]`; only a 2xx can be complete, because an error sent as an event stream also ends in `[DONE]` |
| `cut_after_content`, `cut_before_content` | lost | the client holds part of an answer, or none, under a 200; a clean end without `[DONE]` is the same loss |
| `engine_error` | lost | the engine reported its own failure under a 200, usually followed by a proper `[DONE]` |
| `failed` | lost | a 5xx, or a 401, 403, 404 or 405 from an engine after the gateway had accepted the caller and the model |
| `refused` | neither | a 429 is the limit working; counted as good it would hide a shortage, counted as lost it would page for a tenant over its limit |
| `caller_error` | neither | only the caller can fix it |
| `client_left` | neither | the platform did not end the answer, and the gateway cannot know whether the client had what it wanted |
| `client_left_late` | neither, but late | it left with nothing after 1.5 s, so it counts against first content |
| `unknown` | neither | compressed, or not an event stream; the gateway cannot see whether it ended |

**One rule picks the outcome: the first end to happen is the end, and nothing after it changes the outcome.**
What the engine sends happens when a flush delivers it to the client's connection, not when the gateway buffers it.

- A client that leaves often makes the engine abort and report an error. The client left first, so the platform is not charged for it.
- An answer whose `[DONE]` or error event could not be flushed is a client that left.
- A client that leaves after `[DONE]`, an error event or an error status was delivered changes nothing.
- A client that leaves after the engine died, or after the gateway's idle bound ended the stream, had its stream cut.
- An error event before `[DONE]` is an engine error, and one after it is not.

The order is the gateway's view: a client that is gone counts as leaving when its connection shows it.

"Neither" is not silence.
`gateway:stream_outcome:share_rate1h` publishes every outcome as a share of all streams, so more refusals show up there and cannot improve the objective unseen, and `GatewayStreamOutcomesUnknown` fires when the unknown share passes a tenth.

First content is measured over the streams that had some, plus `client_left_late`.
The histogram never sees a client that gave up, so without that addition the slowest requests of all would drop out of the latency objective by giving up.
A stream lost before its first content is not counted there again.

## Why a new series

The existing ones cannot be combined into this.
`requests_total` has the cut stream under 200 and does not say which requests were streams.
`responses_cut_short_total` does not say whether the client had content, counts a connection cut after `[DONE]`, and misses a clean end without one.
Neither sees an error event.

Every outcome of a model exists at zero from its first stream on, because Prometheus cannot see the increment that creates a series.
`_unresolved` is not prepared this way, so each gateway process loses its first count there.

## The alerts

| alert | burn rate | windows | budget spent when it fires |
|---|---|---|---|
| fast, page | 14.4 | 1 h and 5 min | 2% |
| fast, page | 6 | 6 h and 30 min | 5% |
| slow, ticket | 1 | 3 d and 6 h | 10% |

The long window says the loss matters and the short one that it is still going on, so a two-minute spike does not page and a fixed fault stops paging.

**Low traffic.** One lost stream out of one is a burn rate of 100, so each pair also needs five lost streams in its long window.
A quiet model that loses everything still pages, only later: at one stream every ten minutes, within the hour.
Fewer than five in three days raises nothing, and only the ratios show it.

**No traffic and no data.** With nothing counted the ratios are absent, not 0, because 0 would be drawn as a perfect hour.
`GatewayStreamObjectiveNotMeasured` fires when no gateway is scraped, and `GatewayStreamOutcomesMissing` when a gateway streams and reports no outcome.

`config/prometheus/alertmanager_webhook_sample.yaml` routes both severities to one webhook whose address is read from a mounted Secret.

## The settled decisions of 2026-09-21

From [the five decisions](2026-09-21-the-five-decisions-settled.md):

1. **The objective lives in `InferenceDeployment.spec.slo`: stands, and is not built.**
   One bar in a rules file is a lab profile; a bar per model needs the field and a reader for it.
2. **Only the proxy path is in the denominator: changes for errors, stands for refusals.**
   Refusals and callers' mistakes stay out.
   A 5xx the gateway answers itself after reading the body, such as a failed model lookup, now counts as lost: left out, a platform that can place no request would read as one with no traffic.
3. **The predicate is latency at first byte: changes.**
   First content is measured since then and is what the user waits for, and completion is added because a status cannot show it.
4. **No budget without a consumer: stands.**
   The alerts are a reader of the burn rate. Nothing publishes the budget that is left, because no release waits for it yet.
5. **"Goodput" is not used: stands.**

## What this does not cover

- **A gateway that is killed.** Its running requests are in no outcome; the issue asks for them as unknown, and that needs request records read from outside the process.
- **A 5xx before the body is read** (the key Secret, the policy lookup, the shared rate limit store): the gateway does not yet know whether a stream was asked for. `GatewayUpstreamErrorsReachingClients` covers it under `model=""`.
- **The rate limiter's own 429s** are refused before the body is read, so they are in `rate_limited_total` and not in the share.
- **A stall in the middle of an answer** that the client ends by leaving is `client_left`; the gap between chunks has no objective yet.
- **Tool calls and reasoning text** are not first content, so a stream of only those has no latency here and still counts for completion.
- **One tenant's loss** can be diluted by another's traffic to the same model; the series has the tenant and the alerts do not.
- The offline calculator, the incident report, the release freeze and the console are later parts of the issue.
