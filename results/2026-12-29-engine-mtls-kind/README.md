# An engine behind mutual TLS answered the gateway and refused everyone else, and a renewal cut no stream, on kind

A caller with the gateway's network label and no certificate was refused by the engine's proxy, the same request through the gateway was served, and both certificates were renewed under a four-minute stream that ended whole.
The engine was a CPU stub, so this shows the transport and says nothing about a real engine.

Run on 2026-12-29 at `e9ac3cd2f` with `hack/engine-mtls-kind.sh`, one node, 9 minutes 46 seconds, verdict `pass` with ten checks out of ten.
Raw results: [hack/engine-mtls/runs/20261229T112537Z](../../hack/engine-mtls/runs/20261229T112537Z/README.md).

## What was asked, and what broke each check on purpose

| Claim | What the run saw | The same judgement, broken on purpose |
|---|---|---|
| A direct call without the client certificate is refused | six calls from a Pod with the gateway's label: no certificate, another engine's certificate and plain HTTP, to the Service and to the Pod. The TLS ones ended in `certificate required` and `bad certificate` from an engine that proved its name, the plain ones in 400, and the engine logged none of them | `open`: the same caller asked a deployment without mutual TLS, got 200, the engine logged it, and the judgement of "refused" said no |
| The same request through the gateway is served | the caller's request, byte for byte, came back 200 with its two tokens and `[DONE]`, and the engine logged it once | `unarmed`: a gateway without its certificate answered 503 `engine_tls_not_configured` and the engine logged nothing |
| A renewal during a long stream breaks no stream | both certificates were renewed one second into a stream of 600 tokens; it ended 240 seconds after it began with all 600, one `[DONE]` as its last line and no error event, on the same gateway Pod and the same engine Pod, with no restart | `cut`: the same stream with its engine killed gave 11 tokens, no `[DONE]` and `upstream_aborted`, and the judgement said not whole |
| Later requests use the new certificates | 65 seconds after the stream began, the proxy logged a handshake with the two new serial numbers, the request sent just before was served, and so were three more after it while the stream was still running | `stale`: the pair served before the renewal, and the two pairs with only one new certificate, were each judged "not the new pair" |

The other two checks: metrics are readable on the proxy's own port by a Pod with the operator's label and a completion sent there is answered 404, and turning the setting off returns the deployment to plain HTTP with twenty requests in a row served.

## Changes to the script before the run

The script on dev could pass in ways that proved less than it said, found by reading it and by two reviews.

| Before | Now |
|---|---|
| the judgement "the new pair is served" had no check that it can say no | `stale` |
| a gateway that restarted, or an engine Pod that was replaced, would hold the new certificate without having reloaded it | the gateway Pod's name and restarts and the engine Pod's UID must be the same before and after |
| a stream with `[DONE]` anywhere and the right count of content lines was whole | `[DONE]` once, as the last line, and no error object |
| the stream only had to be running when it was looked at | its own start and end must lie around the renewal and the new pair |
| the gateway was sent another request than the intruder's | the same body |
| `open` did not use the judgement of `direct` | it does, and must be refused by it |
| a failed lookup read as "the Certificate is gone", and a failed `git status` as a clean tree | both stop or fail |
| a pass did not say whether the images came from the commit | the verdict is `pass` only with no uncommitted file |

After the run the verdict rule was applied by hand to this run's checks with one uncommitted file, with nine checks, and with one check failed: `fail` each time.
That is a check by hand and no test repeats it.

## Limits

- The engine is a CPU stub behind the platform's proxy; nothing here is vLLM's or Triton's behaviour, and nothing is a latency.
- One node, one gateway replica, one engine replica, one renewal, cert-manager's own CA; the CA itself was not rotated.
- The proxy logs a pair of certificates when a handshake uses a new one, and not which request rode on it.
  So the run shows a handshake with the new pair and served requests after it, and does not tie one request to one handshake.
- The stream's start and end are whole seconds on the client's clock.
- One run: the 65 seconds until the new pair was served is what the kubelet took once to project the renewed Secrets, not a figure to plan with.
