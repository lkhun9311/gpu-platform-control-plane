# The recorded kind run of engine mutual TLS

Issue #992: the feature is on dev (PR 1115) and `hack/engine-mtls-kind.sh` has no recorded run.

## Question

Can the script pass without proving one of its four claims?
The claims: a direct call without the client certificate is refused, the same request through the gateway is served, a renewal during a long stream breaks no stream, and later requests use the new certificates.

## What exists

The script has nine checks, and three of them are controls that must fail: `open` for `direct`, `unarmed` for `gateway`, `cut` for the stream of `renewal`.

## What was found by reading it

| Gap | Change |
|---|---|
| "later requests use the new certificates" has no control: nothing shows that its judgement can fail | a tenth check, `stale`, applies the same judgement to the pair served before the renewal and must be refused |
| a gateway that restarted would also serve with the new certificate, without having reloaded it | `renewal` reads the gateway Pod's name and restart count before and after, and fails on a change |
| a pass does not say whether the tree was clean, although the images are built from the working tree | `summary.json` carries the count of dirty files, and the verdict is `pass` only with none |

## What the review of this design added

| Finding | Verdict |
|---|---|
| the proxy logs a pair at a handshake, so the pair is not tied to the later request | true, and the script cannot tie them: it now claims a handshake with the new pair on the same gateway Pod and proxy, and three served requests after it; tying one request to one handshake needs the proxy to log it |
| the stream need not overlap the renewal | fixed: the stream's own start and end must lie around the renewal and the new pair |
| a stream with an error event, or with `[DONE]` before its end, was judged whole | fixed: `[DONE]` must be the last line and no error object may appear |
| `stale` would not catch a judgement that reads one certificate | fixed: a pair with only one new certificate must be refused too |
| the direct and the gateway requests differed | fixed: the gateway check sends the probe's body byte for byte |
| `open` did not run the judgement of `direct` | fixed: that judgement is applied to the served call and must say no |
| `ready` advertised a health call it never made | the comment was wrong and is corrected |
| a failed lookup read as "the Certificate is gone" | fixed |

A review of the committed script added four more.

| Finding | Verdict |
|---|---|
| a Pod that replaced the engine would hold the new certificate with no restart | fixed: the engine Pod's UID must be the same before and after |
| a `git status` that failed read as a clean tree | fixed: the run stops |
| two `[DONE]` lines, or an error object written with spaces, were still judged whole | fixed |
| the stream's start and end are whole seconds of the client's clock | kept as a limit: with 600 tokens 400 ms apart the stream lasts four minutes, and the renewal and the new pair fall more than a second inside it |

## Decision

Fix these, run once on a clean checkout of the commit with the fixes, on a cluster named `mtls`, under the kind lock and a memory claim.
Raw results go to `hack/engine-mtls/runs/20261229T112537Z/` and the result page to `results/2026-12-29-engine-mtls-kind/`.

## Result

The run at `e9ac3cd2f` passed its ten checks, and the result page says what each saw.

## Rejected

| Alternative | Why not |
|---|---|
| Break each check by editing the cluster by hand after the run | a control outside the script is not repeated by the next run |
| A second run with the proxy image built without client verification | it tests the proxy, which unit tests cover, and doubles the run |

## What would refute the run

- `stale` or `cut` passes its judgement, or `open` is refused, or `unarmed` is served.
- The long stream had ended before the new pair was served.

## Limits

The engine is a CPU stub, one node, one gateway replica, cert-manager's self-signed CA, one renewal.
Nothing here measures latency, a real engine, or a CA rotation.
