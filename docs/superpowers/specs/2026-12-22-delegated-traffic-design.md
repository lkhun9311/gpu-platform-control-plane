# Delegated traffic: the gateway asks the picker, and can prove it did

Issue: #970. It builds on the pool and picker of #969 (`2026-12-22-delegated-routing-design.md`).
Protocol: Envoy ext-proc v3 as llm-d router v1.1.0 (`16d145f3`) serves it.

## Who asks the picker

| Option | For | Against |
|---|---|---|
| **The Go gateway asks, then dials the Pod itself (chosen)** | What dials is what decided, so there is no second chooser to fall back to; no component added to the path | The gateway speaks one more protocol, and reads EndpointSlices |
| Envoy or Istio behind the gateway | Conformant proxies; proved in #773 and #969 | The choice is made out of the gateway's sight: evidence is a header the engine must echo; `failureMode` is another component's setting; a second proxy per tenant |
| Ask Envoy to report the address it used | Real upstream address | Same extra proxy, and its fallback cluster still exists to be reached |

## One request

The pick is the last step before the proxy: authentication, limits, routing among deployments, admission and priority have already run, so a refused request never reaches the picker. The deployment is read again at that point, because a request can wait in admission while the mode changes.

1. The gateway opens an ext-proc stream to `<name>-epp:9002` and sends the method, path, content type and a pick ID it makes itself, then the body it is about to forward, marked as ended. The picker answers only after the whole body. No caller header is passed on: llm-d reads several that steer or pin the choice, and the API key stops here.
2. It takes one thing from the answer, `x-gateway-destination-endpoint`. Every other change the picker offers is read and dropped, because the body's model, priority and usage options are the gateway's, set from the tenant's policy.
3. The value must be exactly one `address:port`, and a ready endpoint of this deployment's Service in the EndpointSlices the gateway watches. While the mode is on, that Service selects by the pool's four labels and not the instance label alone, so the two sets are the same.
4. The gateway dials that address, through a transport with no proxy setting, and checks the connection's remote address against the pick before any response byte is passed on.
5. The stream stays open while the engine answers. At the end the gateway sends the status and an empty, ended response body, so the picker counts the request as completed; a cut response cancels the stream instead. Once the picker has answered, losing it cannot cut a response.

Step 3 is what keeps a wrong, stale or hostile answer inside the tenant.

## No fallback path

- A delegated deployment is never followed by another in the attempt list, and never entered as another's fallback, as HoldCap already is not.
- The same-name Service URL is not in the list handed to the proxy, so nothing can reach for it.
- **Asking again is not falling back.** For up to 2 s the gateway repeats the question when the picker is unreachable, has no candidate, or names an address the EndpointSlices do not hold yet. This covers a picker or engine being replaced, and each answer is still the picker's. The deployment is read again each time, so a mode turned off meanwhile ends the asking.
- After that the client gets 503 `endpoint_picker_unavailable` or `endpoint_pick_invalid`. A picker that sheds the request gives 503 `endpoint_picker_refused` at once, and one that finds the request malformed gives 400 `endpoint_picker_rejected_request`. Each message names the picker, and no engine has seen the request.
- A pick whose engine refuses the connection is a 502, as today.

## When the mode takes effect

Turning the mode on must not refuse requests while the picker starts, and a picker that fails later must not hand its requests back to the Service. One condition cannot say both.
So the operator records `status.endpointSelection`: it becomes `Delegated` the first time the picker is ready and stays so until the operator sees the mode off, when it is cleared before anything is deleted.

| Spec | Status | Requests |
|---|---|---|
| `Service` or absent | any | the Service |
| `Delegated` | not yet `Delegated` | the Service, and every response says so |
| `Delegated` | `Delegated` | the picker, or a refusal |

A picker that never starts therefore leaves the deployment served and visibly not delegated. An off and on the operator never saw deleted nothing, so the mode simply stays in force. If `DelegatedRoutingReady` reports a conflict, someone else holds the picker's name, and the gateway refuses without sending it a prompt.

## Telling a pick from a fallback

| Evidence | Written by | Shows |
|---|---|---|
| `X-Endpoint-Selection: Delegated` or `Service` | gateway | which path this request took |
| `X-Endpoint-Picked`, `X-Endpoint-Served` | gateway: the Pod owning the picked address, and the Pod owning the connection's remote address, looked up again when the engine answers | the two are the same Pod; no `Served` when the address changed hands meanwhile. Names, not addresses, because the client reads them |
| `X-Endpoint-Pick-Id`, and the picker's log | gateway, picker | what the picker says it chose for this very question. The picker logs its choice at verbosity 3, so it is rendered with that |
| `x-gateway-destination-endpoint` on the engine's request | gateway, only from a pick | the engine's own log joins to the choice |
| `gateway_endpoint_picks_total{outcome}` | gateway | picked, unavailable, refused, rejected, invalid, not in force |

An engine's own copies of the response headers are dropped. The kind run joins the picker's, the gateway's and the engine's records, which three processes write separately.

## Permissions and exposure

The gateway gains get, list and watch on EndpointSlices, cluster-wide because tenants' namespaces are not known in advance, and caches only those of the operator's serving Services. The role has to reach the cluster no later than the gateway, or the new gateway never becomes ready and the old one keeps serving. It gains nothing on Pods or Services.

Two limits stay:

- **The picker is not authenticated.** Its certificate is self-signed. Replacing its Service takes write access to Services in the tenant's namespace, which tenants do not have; an administrator who does it reads prompts until the operator reports the conflict. Closing this means a certificate per picker, and so an operator that writes Secrets in every namespace, which is the larger exposure today.
- **A Pod is known by its address.** If an engine's address is given to another Pod before the EndpointSlices say so, the request goes there, as it does through a Service. Closing it takes workload identity on the engines.

## Not here

The picker sees no response content, so its token metrics stay empty, and flow-control eviction has no effect. The configuration #969 renders uses neither.
