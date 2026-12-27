# READY only when every serving replica answers with the release

Date: 2026-12-26.
Issue: #959, part of #944.
Scope: `internal/gateway` (one read-only route), `services/control-api` (`StreamRollout`), the stub engine, and the kind
rehearsal in `hack/model-release/grpc-rehearse-kind.sh`.
No CRD, no controller and no rendered engine changes.

## Problem

`StreamRollout` said `READY` when the InferenceDeployment's conditions said Ready.
Kubernetes Ready says that enough Pods pass `/health`.
It does not say what they serve.
A Ready Pod of the release before, still behind the Service, answers a share of the tenant's requests with the old model.

## Decision

`READY` now needs two things: the controller's Ready, as before, and one answer from every serving replica that agrees
with the release.

1. The caller sends the tenant's own gateway key in `StreamRolloutRequest.tenant_api_key`.
2. When the controller reports Ready, the control API calls the gateway with that key:
   `GET /v1/gpuaas/deployments/{name}/served-revision`.
3. The gateway resolves the key, the tenant, the policy and the route as it does for a chat request.
   It then asks each Pod behind the deployment's Service that can still answer for `/v1/models` and returns what each one said.
4. The control API reads each named Pod, compares both answers with the release in the spec, and reads the object again.

| Result | State | Stream |
|---|---|---|
| Every replica agrees, and there are as many as the controller counts | `READY` | ends |
| A replica serves something else | `SERVED_MISMATCH`, naming it | goes on, because an old replica can be on its way out |
| The check could not run, or did not cover every replica | `UNVERIFIED`, saying why | goes on |
| Every replica agrees, and the gateway refuses the deployment's requests | `UNVERIFIED`, with the gateway's reason | goes on |
| No key in the request, or no gateway configured | `UNVERIFIED` | ends, because no retry can help |

A state that lasts ends at the stream's cap with `DEADLINE_EXCEEDED`, as an unfinished rollout always did.
A known mismatch wins over a replica that could not be asked, because it is the firmer finding.
`ServedReplica.differs` is true for the replica that was found wrong and false for one nobody could judge, so a release step can act on the one and leave the other (`hack/model-release/contain.py`).

## One replica at a time, through the gateway

The gateway balances through the Service, so one request shows one replica.
The route therefore does not go through the Service.
It lists the Pods that can answer from the Service's EndpointSlices, read from the apiserver, and asks each address over the transport
that refuses an answer from any other address (`pickedTransport`, from delegated routing).
Every one is asked exactly once, so there is no sampling and no probability.

The answer covers everything a request can reach, or `uncovered` says what it does not cover, and then the deployment is
`UNVERIFIED`.

| An endpoint of the Service | What the route does |
|---|---|
| a Pod that is ready or being deleted, at any port and in either address family | asked, at each address |
| one that names no Pod, has a host name for an address, or has no port | named in `uncovered` |
| a Pod that is neither ready nor being deleted | named: the Service opens no connection to it, and an open one still reaches it |
| one in a slice of another Service | asked, and the two Services are named |
| one in a slice without the operator's labels | asked: `kube-proxy` goes by the Service's name alone, and the gateway's cache leaves such a slice out, so the list comes from the apiserver |
| one past the limit, new since the first look, or in a list the apiserver cut | named |
| under an endpoint picker, a Pod only the gateway's cache still lists | asked, because `confirmPick` goes by the cache |
| under an endpoint picker, all but a ready or draining Pod behind the recorded Service | left out, because `confirmPick` refuses it and no request goes through the Service |

A Pod that is being deleted is asked too.
A surge rollout deletes the old Pod and lets it drain, no Deployment count includes it by then, and a pooled connection
still reaches it.
It must agree with the release like any other replica, and it stands in for none that is missing, so an old engine keeps
the release out of `READY` until it is gone.

A deployment that no request can reach is not found, by the rules a chat request follows: the attempt cap, HoldCap, the
endpoint picker, the routing policy and the shared-store refusal.

A delegated deployment whose picker has no ready Pod, or whose picker's name something else holds, is found, and its
requests are refused with 503.
The route asks `pickerFor`, the function the chat path asks before each question to a picker, and returns its reason as
`refusal`.
What each replica said stays in the answer, and only the deployment's verdict changes.

### Engines behind mutual TLS

A deployment with `engineTransport: MTLS` is asked over mutual TLS with the gateway's own certificate, at each Pod's address.
The engine's certificate names the Service and no address, so the check dials the Pod and expects the Service's name.
The rule for a request holds here as well: nothing goes out in the clear while the spec or the status says MTLS, or while
another deployment of the model does.
The deployment is looked at again before each engine is asked, because an engine can wait seconds for its turn.
It is held to the first look as a whole, as a request is held to its grant, so a new model name, Service, picker or
transport ends the asking.

| What happened | What the answer says |
|---|---|
| the engine speaks no TLS, or its certificate is not this deployment's | the replica's `reason` is `engine_tls_handshake_failed` |
| the gateway has no certificate, or an expired one | `engine_tls_not_configured`, `engine_tls_certificate_missing` or `engine_tls_certificate_expired` |
| the deployment changed while the engines were asked | named in `uncovered`, because a request can go another way now than the answers came |
| another deployment of the model asked for TLS and this one is plain | `refusal` is `engine_tls_required`, as a chat request is answered |

The check asks no grant, because a grant is what admission gave a request and the check is none.
Its one way to an engine, `probe`, takes nothing from its caller but the deployment and the address, so no prompt and no
key can go out by it.
The control API reads `--host`, which the controller adds to the command line of an engine behind the proxy.

The bounds are settings and not measurements: 64 replicas per check, 16 at a time, 2 s each, 8 s in all, 16 checks at once
per gateway and one per tenant.
A tenant's own engines decide how long its check lasts, so the limit per tenant is what keeps one tenant from holding up
the others.
An address or a revision over 512 bytes is unreadable, and the control API reads at most 1 MiB of an answer.
A deployment with more than 64 replicas is answered as not covered, which is `UNVERIFIED`.
The slices are read again after the replicas answered.
An address that passed to another Pod loses its answer, and a replica that appeared meanwhile leaves it
uncovered.

**Rejected: sampling the Service until every replica was seen.**
The number of requests has no upper bound, only a probability.
A replica that a balancer avoids is never seen, and connection reuse makes the draws dependent.
Each draw would also be a billed completion.

**Rejected: the control API calling the Pods itself.**
It would prove that the Pods answer and not that the gateway routes to them, and the tenant network policy admits only
the gateway to an engine.

**Rejected: a header that pins a chat request to a Pod.**
It would let any tenant steer around the endpoint picker, and a completion does not name a revision anyway.

## Whose key, and where the check runs

The control API stores only SHA-256 hashes of keys, so it cannot call the gateway for a tenant by itself.
The caller has the key, so the caller sends it with the stream.
The control API uses it for that stream and never stores or logs it.
The gateway decides which tenant it is, and an answer about another namespace is `UNVERIFIED`, so a key of another tenant
proves nothing here.
Each check takes one request from the tenant's rate limit, and an unchanged status is asked about again only every
`served-check-interval` (5 s).

**Rejected: a key of the control API's own that opens every tenant.**
It would be a stored credential for every tenant's models, and it would not show that the tenant's own key works.

**Rejected: leaving the check to the release pipeline.**
`READY` would still mean Kubernetes Ready, and each caller would have to know that it must not trust it.

**Rejected: keeping `READY` for a request without a key.**
An old client would go on reading a check that never ran as a pass.
The new enum values and fields are additions, so an old client still decodes the stream; it sees a state it does not know
and not `READY`.

## What an engine reports, and what it does not

vLLM's `/v1/models` gives `id`, the served name, and `root`, the model argument it was started with.
It gives no revision and no digest (read in the source of v0.27.1 and v0.32.0; `entrypoints/openai/models/serving.py`).
SGLang repeats the served name in `root`.
So two witnesses are compared: the engine through the gateway, and its Pod by the UID the gateway named.

An address is evidence only when it names content by itself, which one function decides for every runtime
(`namesItsContent`).
Whatever equals a directory, a bucket or a branch can hold another model tomorrow under the same name.

`ServedEvidenceTest` has one case for each row and fails when a row has no case or a case no row.

| Row | What is found | Result |
|---|---|---|
| A1 | a hub repository at a commit, in a rendered engine | match |
| A2 | an address the platform downloaded and held to `spec.model.manifestSHA256` | match |
| A3 | a `stub://` address, which is the whole model of a stub | match |
| A4 | a directory as the address, equal in the release, the command line and `root` | `UNVERIFIED` |
| A5 | a hub repository without a commit, equal everywhere | `UNVERIFIED` |
| A6 | a hub repository at a branch or tag, equal everywhere | `UNVERIFIED` |
| A7 | a bucket or another address without a manifest, equal everywhere | `UNVERIFIED` |
| N1 | the engine does not list the model name, or does not answer | `UNVERIFIED` |
| N2 | the engine was started under another served name | mismatch |
| M1 | `root` is another address | mismatch |
| M2 | `root` is the address spelled as the controller does not hand it to that engine | mismatch |
| M3 | there is no `root`, and the engine was started with another model | mismatch |
| M4 | there is no `root`, and the engine was started with the model | match |
| M5 | `root` is the served name and not the address, as SGLang gives it | `UNVERIFIED` |
| M6 | `root` is a directory and there is no manifest | `UNVERIFIED` |
| D1 | the fetcher was given another address | mismatch |
| D2 | the fetcher was given another manifest | mismatch |
| D3 | `root` is not the directory the fetcher wrote | mismatch |
| D4 | the engine was started with another directory than the fetcher wrote | mismatch |
| D5 | the fetcher is missing, or its command line cannot be read | `UNVERIFIED` |
| R1 | the engine sends another revision | mismatch |
| R2 | the engine was started with another revision | mismatch |
| R3 | the engine's command line names no revision, and the release does | `UNVERIFIED` |
| R4 | the engine or its command line names a revision, and the release does not | `UNVERIFIED` |
| R5 | a downloaded model whose engine names the revision the release records | match |
| R6 | a downloaded model whose engine names another revision than the release records | `UNVERIFIED` |
| P1 | the serving container, found by its name, runs another image | mismatch |
| P2 | the engine's command line cannot be read | `UNVERIFIED` |
| P3 | the Pod is gone or was replaced | `UNVERIFIED` |
| P4 | the Pod has no container that serves, or two | `UNVERIFIED` |
| P5 | the image ID differs between replicas; it is reported and not compared, because a release names an image | match |

- A command line is read by the grammar of the engine the controller renders (`EngineCommandLine`), into the model, the
  revision and the served name, and only these three are compared.
  A string that appears somewhere else on the line is no evidence: `--model` is the model for vLLM and the served name for
  the generic container.
  A repeated flag, a flag the controller does not render, a shortened one, a word with no flag, a reference to the
  environment, or a command of its own leaves the line unread, and the replica is `UNVERIFIED`.
  A test reads the controller's own goldens and flags, so a flag added there and not here fails.
- The whole answer is read.
  Every entry of the served name in the model list must agree, a Pod is asked at each of its addresses, and a repeated
  key, a second value, an adapter, two serving containers, an address that two Pods
  had before or after it was asked, or a gateway field that the control API does not know, misses or finds of another type is
  `UNVERIFIED`; so gateway and control API are upgraded together.
  A field of the engine's list counts only under its exact name, because Go's decoder would fold a look-alike into it.
  Only a field of the engine's own list that this does not know is passed over, because vLLM's versions differ there.
- A served name can also be the repository of the release before, which is why row M5 is not read either way.

`revision` in the model list is this platform's addition; the stub sends it when it is started with `--revision`.

**Rejected: a second served name that carries the revision.**
vLLM would list it, but it changes the arguments of every rendered engine, so an operator upgrade would restart them all,
and it repeats the command line that the Pod already shows.

**Rejected: a digest of the weights at check time.**
No engine offers one, and reading the files again costs a full read of the model for every replica.
`manifestSHA256` holds the files before the engine starts.

## Guarantees kept

- Everything the stream refused before it still refuses: a superseded generation, a recreated object, a deployment with no
  replica, a lost namespace.
- The object is read again after the replicas answered, and `READY` is sent only if its status is still the one checked.
- `CreateRelease` and `RollbackRelease` are unchanged.
- The key never reaches an engine, and a refusal never carries an engine's address.

## What an upgrade needs

- `CONTROL_API_GRPC_RELEASE_GATEWAY_URL` on the control API.
- `get` on Pods in each tenant's namespace, which the tenant bundle now grants; without it the stream is `UNVERIFIED` and
  names the missing right.
  A cluster-wide grant was rejected, because a Pod's spec can hold values its namespace's owner never agreed to show, and
  the gateway gets no right to read Pods at all.
- A gateway with the route; an older one answers 404, which is `UNVERIFIED`.
- `tenant_api_key` in the pipeline's request.

Until then no stream reaches `READY`.
That is on purpose, and it is the one change an existing client notices.

## Limits

- For vLLM the revision is what the process was told to load, not a digest of what is in its memory.
- A generic container that serves a hub repository, a bucket or a directory never reaches `READY`, because a release has no
  commit or manifest to give it.
- An engine that does not answer `/v1/models`, or answers it as SGLang does, never reaches `READY`.
- A mutable image tag that moved between two replicas is visible in `image_id` and not refused; pin images by digest.
- An admission webhook that rewrites a Pod's image makes its replica a mismatch.
- A picker that is Ready and gives no usable answer is not caught, because the route asks no picker: a question without a
  request would enter the picker's own accounting.
- The check describes one moment; a replica replaced later is not followed.
- The gateway asks Pod addresses, so a broken Service address or DNS name between the gateway and the engines is not
  caught.
- Several deployments can serve one model; the check covers the released one and says nothing about the share of requests
  it gets.
- `engine.triton` has no grammar here and its `modelRevision` is not part of a release, so a Triton replica is `UNVERIFIED`.
- On the KServe backend the Pod's arguments are written by KServe; the comparison was not run there.
- `CreateRelease` still accepts a release on a deployment that is Ready and unverified; rollback targets proven healthy are
  #1016.
- The key crosses the control API and the hop to the gateway; the server warns at start about an `http` gateway URL.
- Protobuf's own `toString` prints the key although the field is marked `debug_redact`.
  The handler takes the key out of the message first, into a type that prints none, so only the handler's first lines hold
  a message that could show it.
- 16 tenants with hanging engines can still take every slot of one gateway for up to 8 s.
- The image's entry point and the values of its environment are not read, so an image that starts another program under
  the rendered arguments is not caught.
- An address over 512 bytes never reaches `READY`.
- A Pod taken out of the EndpointSlices altogether, by a changed label, is not seen, although a connection opened before can
  still reach it.

## Evidence

Red on the base (`origin/dev` at `972fbe6e0`), each failing on an assertion:

- Two ready replicas and one Pod of the release before: the base stream answered `READY`.
- The gateway route and the stub's `/v1/models`: 404 where 200 is expected.

Mutations, each made by hand, run and reverted:

| Suite | Guards removed one at a time | Result |
|---|---|---|
| the gateway's `served revision` specs | every replica asked, second look at the slices, one Service only, rate limit, ready replicas only, routing, model name, key kept from the engine, number of checks at once, replicas not asked, attempt cap, routing policy, shared-store refusal | 13 of 13 red |
| `ServedRevisionTest` | engine and Pod address (together and each alone), Pod and engine revision, unnamed revision, manifest digest, image, silent replica, replaced Pod, replica count, incomplete answer, the gateway's generation, UID and namespace, the read after the check, `UNVERIFIED` told from `READY`, missing key, mismatch over silence, key format, slow check, the check itself | 22 of 22 red |
| the same specs, after the security review | one check per tenant, the bound on all tenants, the turn given back, draining Pods asked, draining told, long address, long revision | 7 of 7 red |
| `ServedRevisionTest` and `KubernetesAdaptersTest`, after the security review | draining Pods judged and not counted, answer length, unasked revision, directory without a manifest, serving container by name, fetcher's arguments, Pod name, `http` warning, the key's type, the request logged in the handler, served name in place of an address, the engine's directory in its answer and on its command line | 14 of 14 red |
| `EngineCommandLineTest` and `ServedRevisionTest`, after the push review | model, revision and served name each not compared; model, served name and repeated flag misread; unknown flag, own command, environment (twice) and late bare word accepted; unread line accepted; engine without a grammar; downloader's address and unread line | 14 of 14 red |
| both suites, on answers read whole | first entry only, adapter, repeated key (twice), one address per Pod, two Pods at one address, draining told by one slice or one answer, trailing value, unknown and missing gateway field, two models, first serving container, entries read into a struct, address without its scheme taken from any engine, two Pods at one address before it was asked, value of another type | 17 of 17 red |
| `ServedEvidenceTest` | one for each row of the table of evidence, which has to turn that row's own case red | 31 of 31 red |

After the second push review, the picker's refusal was tested in both suites.
Seven of seven mutations were red: the reason left out of the gateway's answer, the picker's conflict ignored, its
readiness ignored, and the picker looked at before the engines answered; `refusal` ignored by the control API, put above a
mismatch, and allowed to be missing.

For what a request can reach and nobody asked, 15 of 15 mutations were red: each reason left out, the cache left out under a picker, each exception under a
picker removed, the slices read from the cache, and `uncovered` ignored or read loosely by the control API.

For engines behind mutual TLS, 22 of 22 mutations were red: 20 in the gateway and `internal/enginetls`, among them a fall
back to plain HTTP, the address expected as the engine's name, and the deployment looked at once or by its transport alone;
and `--host` left out of either engine's grammar in the control API.
The specs use the real proxy and real handshakes on one host, and no cluster ran this.

The mutation the issue names, accepting a Ready engine that still serves the previous revision, turns
`aReadyReplicaThatServesThePreviousRevisionKeepsTheReleaseOutOfReadyAndIsNamed` red.
Two more gateway mutations stayed green, because the limit and the one-Service rule were each enforced twice; the
duplicates were removed.

The kind rehearsal has the new steps and has not been run.
It sets two replicas, requires both to name the release's address before `READY`, requires `UNVERIFIED` without the key,
and puts a Ready engine of the release before behind the Service, which must be named and must keep the stream out of
`READY` until it is deleted.
An engine that names a revision the release does not have must keep it `UNVERIFIED` in the same way.
It has no delegated deployment, so the picker's refusal is shown by the two suites only.
No result here comes from a real vLLM engine or a GPU.
