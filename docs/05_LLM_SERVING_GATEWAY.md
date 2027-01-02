# LLM Serving Gateway

> Design of record: `docs/superpowers/specs/2026-06-28-m4-b-gateway-design.md` (M4-b, codex-reconciled) plus the M5 extension `docs/superpowers/specs/2026-07-04-m5-admission-guard-design.md`. **Status (2026-10-12): deployed on kind, and on EKS it has served one tenant's request once.** The 2026-09-25 GitOps cycle put it on a real cluster and the request came back `403 no_policy`, which is the auth layer answering. On 2026-10-12 a second cycle routed a tenant's streaming request through it, under HoldCap admission, to a controller-rendered vLLM engine on an A10G, and the answer came back 200 (`hack/eks-serve/runs/20261012T095840Z/README.md`). The banner said "never on EKS" until 2026-09-30, which that cycle had already contradicted. M4-b (routing/auth/rate-limit/proxy/metrics) is merged. The gateway runs on kind from `config/gateway-kind` in front of a stub backend (`hack/observability-kind.md`, `hack/chaos-fr002-serving-pod-killed.md`), was driven by the benchmark harness through its real pipeline on kind with no GPU (`hack/m5b-gateway-path.md`), was chained to a real vLLM running on CPU (`hack/m5b-chain-live.sh`, where the `InferenceDeployment` is a routing record; the CRD could not describe a vLLM container then, and since 2026-10-11 describes one pinned engine, see "Per-backend HoldCap" below), and was deployed into the kind cluster of the paid A10G sessions. One request on EKS, in a session torn down the same hour, is not operation, so nothing here is an operational claim. The M5 KV-cache-aware admission guard has since run against a real GPU — four paid repetitions on 2026-09-03, where it missed its pre-registered 1.25x premium-tail target at 83.7x and the harness declared the run invalid — and its vLLM metrics fixture is now a real capture from the pinned image, which replaced a synthetic one whose assumptions it falsified. (This line read "built and unit-tested — never deployed" until 2026-09-17, while `docs/06` said "The gateway IS deployed" and the paid session logs showed it serving traffic.)

The gateway is not the main feature; it is the runtime boundary that makes the GPUaaS control plane actually usable, and it enforces Layer 4 of admission — statically via the token bucket (M4-b) and dynamically via the KV-cache-aware admission guard (M5).

## Responsibilities (M4-b "minimum done")

| Function             | Detail                                                                                                                               |
|----------------------|--------------------------------------------------------------------------------------------------------------------------------------|
| tenant resolution    | `Authorization: Bearer <key>` → tenant via the `gateway-api-keys` Secret                                                             |
| tenant provisioning  | tenant → `GPUQuotaPolicy` (`spec.tenant` match); no policy → 403                                                                     |
| token bucket         | per-tenant `rateLimit{requestsPerMinute,burst}` from the policy → 429                                                                |
| model routing        | body `model` → `InferenceDeployment` with `spec.model.name == model` in the policy's `targetNamespace` (cache field index) → Service |
| proxy                | `httputil.ReverseProxy`, streaming-safe (`FlushInterval`), 502/504 mapping, upstream 5xx passthrough                                 |
| OpenAI compatibility | `POST /v1/chat/completions` (ADR-3) and `GET /v1/models` for the key's tenant; `/v1/embeddings` deferred                             |
| metrics              | 23 `gpuaas_gateway_*` series on a separate `:8081` (`internal/gateway/metrics.go`, `holdcap.go` for the per-backend mode, `routing.go` for routing) |
| audit                | structured logs with tenant, model, `request_id` (generated if absent, forwarded + echoed)                                           |

The routed Service is the one named after the `InferenceDeployment`, and the controller refuses to adopt a same-name Service it does not own (`Available=False`, reason `ServiceConflict`).
The gateway drops such a deployment from the head and from fallback, and answers 404 when none is left (`internal/gateway/router.go`, #703).
A spec edit alone does not clear it, because the condition's `observedGeneration` is not compared; the controller's next look does.
A routing record that fronts a hand-made engine Service opts back in with the annotation `platform.lkhun9311.github.io/route-to-unowned-service: "true"`; nothing adds it to an existing object.
Only a platform operator may set, change or remove it: the admission policy `tenant-reserved-route` refuses a tenant identity that does (#841).
This blocks routing to an **observed** conflict only.
The controller checks the Service before its other refusals, so a later `DeploymentConflict` or `QuotaPolicyAmbiguous` does not overwrite the reason while the foreign Service stands.
Before the first reconcile, or right after a Service is replaced, the conflict is not on record and the gateway still routes by name.
A request resolves its backends once, so one already admitted or waiting when the conflict is recorded still goes to the backends it resolved.
`hack/m5b-gpu-session.sh` registers an `InferenceDeployment` as a routing record in front of an engine Deployment and Service the operator does not own, on a cluster that runs the operator, so it now refuses before the GPU scales.
`hack/m5c-gpu-session.sh` runs no operator, so nothing records the conflict and its routing records still route.
`hack/m5c-matrix.sh` on a cluster that does run the operator would answer 404 the same way, and it does not refuse yet.

The gateway removes a caller's `X-Gateway-Destination-Endpoint` before proxying, with `Authorization` and the idempotency headers.
A Gateway API Inference Extension proxy behind the gateway routes by that header, and under a fail-open pool with its endpoint picker down nothing would overwrite the caller's value.
The experiment that puts such a proxy behind this gateway, with the llm-d EPP choosing the engine, is `docs/superpowers/specs/2026-12-05-gie-epp-arms-design.md` (#773, not yet run).

## Identity chain (canonical)

```
API key --(Secret gateway-api-keys)--> tenant
tenant  --(GPUQuotaPolicy spec.tenant)--> policy   (0 → 403; >1 → deterministic oldest + warn)
policy.spec.targetNamespace --> namespace to route InferenceDeployments in
policy.spec.rateLimit       --> token-bucket config (nil → unlimited, logged + metric)
policy.spec.maxOutputTokens --> most output tokens one request may ask for (absent → passed on untouched)
policy.spec.maxOpenRequests --> most requests open at once (absent → only --tenant-max-inflight applies)
policy.spec.tokensPerMinute --> token budget of one minute that refills at this rate (absent → no tokens are counted)
```

## Error contract

| Condition                                       | Status      | canonical `error.code`      |
|-------------------------------------------------|-------------|-----------------------------|
| wrong method/path                               | 405 / 404   | —                           |
| missing/unknown API key                         | 401         | `unauthorized`              |
| tenant has no GPUQuotaPolicy                    | 403         | `no_policy`                 |
| token bucket exhausted                          | 429         | `rate_limited`              |
| guard engaged, standard-tier long-context (M5)  | 429         | `kv_cache_pressure`         |
| malformed JSON / missing model                  | 400         | `bad_request`               |
| output limit over the policy's cap              | 400         | `output_limit`              |
| tenant already has its cap of open requests     | 429         | `inflight_limited`          |
| tenant used the tokens its policy allows        | 429         | `token_limited`             |
| a rate cannot be read from the shared store     | 503         | `rate_limit_unavailable`    |
| open requests cannot be counted                 | 503         | `inflight_unavailable`      |
| the shared store lost its count and recovers    | 503         | `inflight_recovering`       |
| body outside the M5-b request profile           | 422         | `profile_violation`         |
| body too large                                  | 413         | `payload_too_large`         |
| input larger than the bucket can ever hold      | 413         | `payload_too_large`         |
| no InferenceDeployment for model                | 404         | `model_not_found`           |
| upstream connect/refused/DNS                    | 502         | `bad_gateway`               |
| in-flight lease lost before the answer began    | 503         | `inflight_lease_lost`       |

> ⚠️ **The two 413 rows share a status AND a code**, and they are different refusals: a body over the size cap
> is turned away before admission runs, while an input larger than the bucket can ever hold IS an admission
> decision. They are told apart by `X-Admission-Reason`, which the gateway sets to `input_exceeds_burst` on the
> second and leaves absent on the first, since admission never ran for it.
>
> The gateway has always sent that header — it is set for any non-empty reason before the refusal branch is
> reached. What was missing until 2026-09-28 was on the reading side: `internal/bench/report.go` classified
> every 413 as work the bucket shed, so a body-limit refusal was attributed to the guard and entered both terms
> of the admitted-work fraction. The signal was there and nothing consumed it.
>
> ⚠️ Four of these codes were wrong until 2026-09-19, and the oversized-body row named the wrong status as
> well. The document said `unknown_api_key`, `tenant_not_provisioned`, `invalid_request` and
> `upstream_unreachable`; `errorCode` in `internal/gateway/proxy.go` has always returned `unauthorized`,
> `no_policy`, `bad_request` and `bad_gateway`, and an oversized body is refused with 413, not 400. Every one
> of them reads as a plausible name, which is why nobody caught them by reading. `hack/check-doc-symbols.sh`
> now fails on a name the repository never mentions.
| upstream timeout/deadline                       | 504         | `upstream_timeout`          |
| the replica already holds its bound of requests | 503         | `replica_full`              |
| the tenant already holds its share of the bound | 503         | `replica_tenant_full`       |
| upstream HTTP 5xx                               | passthrough | (upstream body, unmodified) |

The two 429 sources are deliberately distinguishable — the M5 flagship's R3/R4 comparison depends on telling them apart in logs and metrics.
A response whose upstream has sent its headers and then nothing for five minutes is ended, because a streaming engine sends headers before its first token and nothing else bounds the silence after them; the client sees its stream close, and the gateway logs why. The bound is on silence, not on length.

`rate_limited` carries `Retry-After` set to the seconds until the tenant's next token, rounded up, plus 0 or 1 at random so clients refused together do not return together; an admission 429 carries a fixed `Retry-After: 5`, since the gateway cannot compute when pressure clears.

### Sending an unanswered request again

By default the gateway tries a second `InferenceDeployment` of the model only when it could not connect to the first.
`--resend-unanswered-after`, off by default, adds one more try for a request that an engine may have received and gave no byte of an answer to.
The first attempt's connection is closed before the second is opened, so only one of them can reach the client and the usage ledger.
A stream that has begun is never sent again.
`--resend-share` (0.1) and `--resend-burst` (10) bound how many requests of a model that may be.
The share is a whole number of thousandths, and any other value is refused at start, because the budget counts in thousandths and would round it.
A request that admission charged to one backend, or whose engine an endpoint picker chose, is never sent again.
[The design](superpowers/specs/2026-12-28-fence-and-resend-design.md) gives every phase and the limits.

## M5 extension — KV-cache-aware admission guard

The token bucket is static; it cannot protect a premium tenant's p99 from a *within-limit* long-context noisy neighbor on a shared vLLM instance. The guard scrapes the backend's KV-cache usage and waiting-queue depth (pinned vLLM image, golden `/metrics` fixture), and while pressure is engaged (hysteresis-guarded) selectively rejects standard-tier long-context requests. Design, thresholds, tier model, and pre-registered success criteria: the guard spec. Flagship experiment protocol: doc 04.

## Admission modes and priority binding

`--admission-mode` selects one admission control (`internal/gateway/admission.go`, `prospective.go`):

- `off`, the default, admits everything that passed the token bucket.
- `static-cap` is a pressure-blind input-token bucket per backend.
- `kv-aware` is the guard above.
- `prospective` reserves a standard-tier request's estimated input tokens and a stream slot per backend before forwarding. It releases the input at the first body byte the client receives and the stream when the request ends. Both caps (`--admission-prospective-prefill-tokens`, `--admission-prospective-streams`) are required and have no default, and a reserved request is never sent to a fallback backend.
- `serial-prefill` holds a standard-tier request until no other standard-tier request on its backend is in prefill, and refuses it with 429 after `--admission-serial-prefill-max-hold`.
- `fixed-spacing` admits standard-tier requests to a backend no closer together than `--admission-fixed-spacing`, holding each for at most `--admission-fixed-spacing-max-hold`.

Both, and HoldCap, which uses serial-prefill's line, hand turns round-robin across tenants and in arrival order within one, so a tenant that queued many requests on a backend holds one turn per round rather than every turn ahead of a tenant that queued one. With a single standard tenant, as in every registered run, the order is the arrival order it was.

What the three may hold at once is bounded, in total and per tenant, in requests and in body bytes (`internal/gateway/holdbudget.go`). A held request keeps a goroutine and its buffered body, up to 1 MiB, and without a bound a burst could have the gateway OOM-killed under its 256 Mi limit.

| Flag | Default |
|---|---|
| `--admission-hold-max-requests` | 1024 |
| `--admission-hold-max-bytes` | 64 MiB |
| `--admission-hold-tenant-max-requests` | 512 |
| `--admission-hold-tenant-max-bytes` | 32 MiB |

Only a request that has to wait is charged, from joining a line until it leaves it by any way. One past a limit is refused at once with 503, `Retry-After` and `X-Admission-Reason: hold_full` or `hold_tenant_full`. Not 429: `internal/bench` reads every 429 as the policy shedding work, and counts a hold refusal apart and invalidates the arm instead. The registered HoldCap traces hold at most 232 contender requests under 10 MiB, inside every default (`docs/superpowers/specs/2026-11-14-gateway-hold-capacity-design.md`).

`--bind-priority` writes the tenant tier's engine priority into every forwarded body (premium 0, standard 1), overwriting any caller value, and reports it in `X-Engine-Priority`. It only matters to an engine started with `--scheduling-policy=priority`.
Without the flag, the gateway binds the tier anyway when every backend a request may still be sent to is an engine the controller reports in force, its `EngineInForce` condition True for the current generation (set once every serving Pod runs the template rendered from `spec.engine`), because every rendered engine schedules by priority; without a bound tier all requests reach it at one priority and the policy does nothing. The hold-cap product study measured that on EKS: the product's Off left the premium TTFT p99 at 6 to 10 s where the lab's off, which bound the tier, gave about 1.5 s (`hack/eks-serve/holdcap-study/runs/`). A request that may fall back to a backend the controller does not render stays unbound, since that engine may not accept a priority.
Unbound does not mean caller-chosen: such a request that may still reach a rendered engine has any `priority` the caller sent removed, because the rendered head would otherwise schedule a standard tenant's -100 ahead of premium's 0. Only a request that can reach no rendered engine keeps the caller's field.

Both are off by default. They are M5-b's successor mechanisms, shown correct on kind (`hack/test/rehearse-prospective-admission.sh`) (`docs/superpowers/specs/2026-10-06-m5b-stays-closed-and-what-a-successor-needs-first.md`). `prospective` has not been measured for protection. Priority binding has, only as a constant: every arm of the admission studies ran with `-bind-priority` (`hack/lib/prospective-pilot.sh`), so its own effect was not separated. `serial-prefill` and `fixed-spacing` were measured on an A10G: the hold alone left the premium tail at 0.99 of off's, with the engine's cap it cut it to about 0.30, and a fixed spacing tuned at that load tied within 15% (`docs/11_WHAT_THIS_MEASURED.md`, Finding 9).

### Per-backend HoldCap

An `InferenceDeployment` with `admission.mode: HoldCap` and an `engine` is admitted by serial-prefill with its own `admission.maxHold`, whatever `--admission-mode` says.
The two never stack: the process-wide mode has no say over a HoldCap backend.
The controller renders the measured vLLM engine for it, with `--long-prefill-token-threshold=384` (`internal/controller/inference_engine.go`).
The gateway applies HoldCap only while the object's `status.admission` reports HoldCap for its current generation and its spec still asks for it (`backendAdmission` in `internal/gateway/router.go`).
The controller reports HoldCap only once the capped engine is the only one serving.

On a HoldCap backend:

- every request carries its tier's engine priority, whether or not `--bind-priority` is set;
- a request is never sent to another backend, premium included, and a fallback never enters a HoldCap backend;
- a standard-tier request that does not stream, or asks for other than one choice, is refused with 400 (`holdcap_requires_stream`, `holdcap_single_choice`), because the hold is released by the first event that carries a generated delta: content, reasoning or a tool call.

`gpuaas_gateway_backend_admission_mode{namespace,name,mode}` shows, per backend, whether it gets `hold-cap` or the process-wide mode (`gateway`).

What the evidence licenses: HoldCap was measured on one A10G, one engine version, one model (Qwen2.5-3B-Instruct) and one streaming load, in three registered blocks, against no admission (`docs/11_WHAT_THIS_MEASURED.md`, Finding 9).
A fixed spacing tuned for that load tied with it within the registered 15%, so HoldCap offers protection that needs no spacing retuned to the load, within the loads and prompt lengths measured and with its own cap and `maxHold` still configured, not the lowest tail and not an SLO.
It raises standard-tier latency and refuses a standard request held longer than `maxHold`.

The rendering itself was checked on a real engine on 2026-10-11 (`hack/holdcap-conformance/runs/20261011T030610Z/README.md`).
The engine the controller started reported the measured arguments with the cap, status turned HoldCap only once that engine was ready and Off 0.1 s after HoldCap was turned off, and Recreate rolled to an engine without the cap.
That session ran no gateway and measured no latency.

Known gaps *(corrected 2026-11-07: this line said none of them holds requests for an engine without the cap; the second one does, for up to the cache lag plus `maxHold`)*:

- Editing the object, `maxHold` included, moves its generation, so the backend gets the process-wide mode until the controller reports HoldCap again.
- When HoldCap is turned off and the gateway's cache lags the new engine becoming ready, requests can be held briefly for the uncapped engine: no protection, and holds bounded by `maxHold`. The window is the cache lag plus up to `maxHold`, not the cache lag alone, because a request keeps the admission it was routed with while it waits. It has not been measured.
- A plain deployment ahead of a HoldCap one for the same model no longer falls back into it, so if the plain one is down, its requests fail.
- serial-prefill state lives in one gateway process. Until 2026-11-21 a gateway rollout under the default RollingUpdate briefly ran two, each admitting on its own; the manifest now uses `strategy: Recreate`, which trades that overlap for a gap with no gateway during a rollout. Nothing stops a hand-scaled second replica (see "Running more than one replica").

### Triton engine

`engine.triton` names a pinned Triton Inference Server instead of `engine.vllm`, and exactly one of the two is set.
The controller renders it as a Deployment and rolls a new model out by Pod rollout, with the settings of the measured sessions.
No engine it rendered has run on a GPU yet.
With `engine.rollout: Surge` and no spare GPU the `CapacityBlocked` condition says why the release waits, and `engine.capacityPolicy: ReplaceOne` chooses in advance to replace one engine at a time without an extra GPU, at the price of one engine fewer while it does.
vLLM engines get the same; `docs/superpowers/specs/2026-12-26-capacity-aware-rollout-design.md` says how it is decided.

```yaml
model:
  name: qwen                  # a directory name in Triton's model repository, so no "/"
  storageUri: hf://Qwen/Qwen2.5-3B-Instruct
image: nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
engine:
  triton:
    profile: 26.10-vllm-a10g  # the configuration hack/eks-serve/gpu-case/triton.sh measured
    modelRevision: aa8e72537993ba99e69dfaafa59ed015b17504d1
    defaultMaxTokens: 1024    # required; the frontend's own default is 16
```

It is refused with HoldCap, `autoscaling`, `endpointSelection: Delegated` and `backend: KServe`, and `docs/21_FEATURE_COMPATIBILITY.md` gives each reason.
The gateway binds no priority for it on its own, because the frontend answers a request field it does not know with 422, and it removes a caller's `priority`.
`--bind-priority` still writes one into every request, so a gateway started with it cannot serve a Triton engine.

What is known of the frontend's protocol was read from the source in the pinned image: it takes `stream_options.include_usage` and ends such a stream with a usage chunk of empty `choices` before `[DONE]`, as vLLM does.
No response bytes of it are recorded in this repository, so the gateway's parsing has not been tested against them.

### Experimental engine profile

`engine.vllm.profile: experimental-a10g` exists for an engine-version study: the same A10G settings as `v0.27.1-a10g`, on a vLLM release and an async-scheduling choice the spec states in `engine.vllm.experimental`.

```yaml
engine:
  vllm:
    profile: experimental-a10g
    modelRevision: aa8e72537993ba99e69dfaafa59ed015b17504d1
    experimental:
      release: v0.27.1          # enum of reviewed releases
      asyncScheduling: Enabled  # Enabled or Disabled, no default
```

- `release` is an enum of releases whose flags were reviewed in `experimentalReleases` (`internal/controller/inference_engine.go`), and a CEL rule pins `spec.image` to that release's digest from any registry. A newer vLLM may rename or drop a flag, so it is added by writing its argument list into a new row after checking it against that release's `vllm serve --help`, adding it to the enum, and adding its `release == '…' && self.image.endsWith('@sha256:…')` clause to the CEL rule. `TestEveryReleaseInTheCRDHasAReviewedRow` and `TestEveryReleaseDigestIsTheOneTheCRDPins` fail when the three disagree.
- Two releases are reviewed. On `v0.27.1` with `asyncScheduling: Disabled` the profile renders exactly the `v0.27.1-a10g` arguments (`TestExperimentalV0271WithAsyncOffRendersTheValidatedEngine`). `Enabled` changes only `--no-async-scheduling` to `--async-scheduling`.
- `v0.32.0` is pinned to `sha256:befccf0e…5b34` (`VLLMV0320Digest`), the manifest list Docker Hub's tag resolved to on 2026-11-15. Its image records the build commit the `v0.32.0` tag names, and its entrypoint is `vllm serve`, as in v0.27.1.
  - Each flag was checked against the source at that commit. Every one kept its spelling, so the row equals v0.27.1's. The records are `hack/engine-flag-reviews/vllm-v0.32.0-async-off.json` and `hack/engine-flag-reviews/vllm-v0.32.0-async-on.json`, with each flag's source line and the hashes of the files read.
  - `TestExperimentalV0320RendersItsReviewedRecord` holds the rendering to those records.
  - The async flag is always rendered, because v0.32.0 turns async scheduling on when the flag is absent. An explicit `--async-scheduling` fails at startup on an incompatible configuration rather than being dropped.
  - This is a source review, not a measurement: nothing has run v0.32.0 here.
- The CRD refuses `experimental` on any other profile, the profile without it, an unreviewed release or async value, a digest other than the release's, and HoldCap. The controller refuses the same combinations itself rather than render guessed flags.
- Routing rules are unchanged: `PrefixAffinity` still requires `replicas` at most 1, and the profile neither adds nor relaxes a routing rule.
- Nothing about this profile's latency has been measured. It still schedules by priority, so the gateway binds tiers on it as on the validated profiles.

Every rendered engine's Pod template carries `platform.lkhun9311.github.io/rendered-engine`, a JSON object with the `image` and the full `args` the container was rendered with, so a benchmark row read off a Pod can be traced to the exact flags it ran.

### Routing across the deployments serving one model

Without a policy the gateway sends every request for a model to its oldest `InferenceDeployment` and keeps the others as fallback.
`spec.routing.policy` on an `InferenceDeployment` selects `RoundRobin`, `LeastQueue` or `PrefixAffinity` (`internal/gateway/routing.go`).
A policy applies only when every deployment serving the model in the namespace names the same one and none is HoldCap; any disagreement keeps the default ordering.

- `LeastQueue` picks the deployment with the fewest requests this gateway has outstanding on it.
- `PrefixAffinity` re-implements the approximate prefix index of Gateway API Inference Extension proposal 0602 and llm-d: a chain of hashes over 256-character chunks of the prompt, seeded with the tenant and the model, a per-backend LRU sized to the A10G engine's measured KV capacity (`internal/gateway/prefixindex.go`), and a load escape to the least-loaded deployment that is an uncalibrated heuristic.
- A routed response carries `X-Routing-Policy`, `X-Routing-Backend`, `X-Routing-Reason`, `X-Routing-Load` and, under `PrefixAffinity`, `X-Routing-Match`; `gpuaas_gateway_routing_decisions_total` and `gpuaas_gateway_routing_outstanding_requests` count the decisions and the outstanding requests per backend.
- The engine profile `v0.27.1-a10g-prefix-cache` is the measured profile with vLLM's prefix caching on; the CRD refuses HoldCap on it.
- The engine profile `v0.27.1-a10g-prefix-cache-mbt2048` is that profile with `--max-num-batched-tokens=2048` instead of 512 and nothing else changed, added for the routing 2×2 registered in `hack/prefix-route/2026-12-09-routing-2x2/README.md`; it is unmeasured, and the CRD refuses HoldCap on it.
  The gateway's `--routing-step-budget-tokens` stays at 512 unless set, so `PrefixAffinity`'s load escape in front of it still assumes a 512-token step.

What the evidence licenses: the registered study in `docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md` ran all twelve cells on two A10Gs on 2026-10-28, and its verdict is **NOT MET**.
`PrefixAffinity` raised the engines' prefix-cache hit ratio to 0.819 to 0.831 against at most 0.554, and its TTFT p50 to about 80 ms against 104.7 to 504.2 ms, in all three shared blocks.
In `shared-942` its TTFT p99 was not below both other arms' and its worse backend's p99 was above `RoundRobin`'s, and one failed block decides the verdict ("Run 2" in that page).
So the claim it would have licensed, a lower p99 without a hot backend, is not made.
The index and the outstanding counts live in one gateway process, so a second replica would route on its own view.

## Open WebUI principle

> Open WebUI must not connect directly to vLLM. It always uses the gateway as its OpenAI-compatible base URL.

This single rule is what makes it "a platform boundary" rather than "a UI bolted onto vLLM."

Until 2026-11-07 the rule was a convention: nothing in the cluster stopped a Pod from calling an engine's Pod IP directly, around the gateway's authentication, rate limits and priority binding.
The tenant bundle (`config/tenant/`, rendered per tenant by `hack/tenant/render.sh`) makes it a NetworkPolicy: an engine Pod accepts traffic only from gateway Pods in a namespace labelled `platform.lkhun9311.github.io/role: platform` and from a namespace labelled `platform.lkhun9311.github.io/role: monitoring`, and a tenant's own trainer in the same namespace is refused too.
It holds only where two things are true: the namespace is enrolled with the bundle, and the CNI enforces NetworkPolicy.
The kind proof runs Calico (`hack/tenant-boundary/run.sh`); on EKS, enforcement is the VPC CNI switch `network_policy_enabled` in `infra/aws/cluster`, which is off by default and has not been applied.
The demo and session namespaces this page's runs used are not enrolled, so for them the rule is still a convention.

## Minimum metrics (M4-b)

```
gpuaas_gateway_requests_total{tenant,model,code}
gpuaas_gateway_request_duration_seconds_bucket{model}
gpuaas_gateway_rate_limited_total{tenant}
gpuaas_gateway_rate_admitted_total{tenant}
gpuaas_gateway_upstream_errors_total{tenant,model}
```

M5 adds the guard series (`gpuaas_gateway_admission_decisions_total`, backend pressure gauges — guard spec), and the prospective mode adds `gpuaas_gateway_admission_reserved_input_tokens` and `gpuaas_gateway_admission_running_standard_streams`, by backend.
Every series this component exposes carries the `gpuaas_gateway_` prefix (`internal/gateway/metrics.go`); this
line named it `admission_guard_decisions_total`, which matches nothing a scrape would return.

The four latency histograms (`request_duration_seconds`, `time_to_first_byte_seconds`, `time_to_first_content_seconds`, `inter_chunk_gap_seconds`) are labelled by model only.
They carried a `tenant` label before, which made 61 series for every tenant and model on every replica, and no rule, panel or console query in this repository read it.
A query that selects one `tenant` in these four finds nothing from a gateway with this change, and one that groups by `tenant` returns a single total, so a private dashboard that does either must change before the upgrade.
A tenant's total latency is still in the request lines, as `duration_ms` on the finished line with its `tenant`; per-tenant first-content time and chunk gap are no longer exposed as series.
The counters (`requests_total`, `rate_limited_total`, `rate_admitted_total`, `upstream_errors_total`, `stream_outcomes_total`) and `admission_wait_seconds` keep their `tenant` label.

`rate_admitted_total` also has one series without a tenant that stays 0, so a reader can tell a gateway with no requests from one without this counter.
The console gives no request rate while a replica without that series was scraped in the last two minutes and 40 seconds, which is the time of an upgrade from such a gateway.

`request_duration_seconds` and `time_to_first_byte_seconds` start at the handler's entry, before authentication, the policy lookup, the rate-limit decision, the body read and routing, and the first byte is stamped after the first flush to the client returned without error, or just before the handler returns for a response never flushed (issue #709); before that both started at admission.
The first byte is gateway-side: a flush that returned means the bytes left for the client's socket, not that the client read them, and for a response never flushed it is an estimate taken at the handler's return.
Both metric names were kept across this change rather than versioned, so a panel or alert spanning it sees a step up by the pre-proxy time; compare only windows on one side of the deploy.
`gpuaas_gateway_time_to_first_content_seconds{model}` starts at the same entry and ends at the successful flush of the first server-sent event that carries generated content: a non-empty string in a `content` or `text` key, so the role-only first chunk, a `null` or tool-call-only delta, a usage-only chunk and `[DONE]` do not count, and neither does `reasoning_content` (`internal/gateway/streamtiming.go`).
`gpuaas_gateway_inter_chunk_gap_seconds{model}` is the time between the flushes of consecutive content-bearing events of one response; events one flush sent together are observed at zero, and one event may carry several tokens, so it is not time per output token.
Both are observed only for a 2xx `text/event-stream` response without a `Content-Encoding`, so a non-streaming completion, an upstream error, a compressed stream a client asked for with its own `Accept-Encoding`, and a client that left before a flush succeeded add nothing; the body is scanned as it passes, with no buffering, and an event counts only once the blank line that ends it has been flushed.
They are the gateway's view, not the engine's TTFT and TPOT: the gateway's own pre-proxy time is in the first, the network to the client is in neither, and against a CPU stub they measure the stub's configured delay, not model latency.
Each of those earlier steps is observed on its own in `gpuaas_gateway_pre_proxy_seconds{stage}`, with `stage` one of `auth`, `policy`, `rate_limit`, `body`, `request_record`, `backend_lookup` and `routing`; admission's hold is `admission_wait_seconds`.

A response that had started and then ended before its upstream finished it is counted in `gpuaas_gateway_responses_cut_short_total{tenant,model,cause}`, with `cause` one of `upstream_aborted`, `client_gone` or `idle_timeout`, and the request record's done line carries the same value as `cutShort` (`internal/gateway/cutshort.go`).
`requests_total` cannot say this: the status line had already gone out, so such a request counts there under the 200 it had.
`gpuaas_gateway_stream_outcomes_total{tenant,model,outcome}` counts each request that asked for a stream once, by how it ended for the client, refusals included (`internal/gateway/slo.go`); the objectives and burn-rate alerts over it are in `config/prometheus/gateway_slo_rules.yaml` and the reasons in [the design](superpowers/specs/2026-12-25-streaming-objectives-design.md).
Its `complete` needs a `[DONE]`, while the usage ledger also accepts a `finish_reason` on every choice, so an engine that never sends `[DONE]` is complete in the ledger and cut in the objective.
Until issue #571 a cut stream was missing from `requests_total` altogether and recorded as a complete 200, because `ReverseProxy` reports a failed body copy only by panicking with `http.ErrAbortHandler`; the client still sees the connection abort.
Before that abort, a server-sent event stream cut by its upstream or by the idle bound gets one last event, `data: {"error":{"code":"upstream_aborted"|"idle_timeout","message":...}}`, and no `[DONE]`.
On 2026-12-06 such a cut reached the end-to-end client with no `[DONE]` and no error event, so a client that checks neither would take the truncated answer as whole ([results](../results/2026-12-06-e2e-control-plane/README.md)); whether a proxy in front of the gateway passes the abort on is up to the proxy, and the event does not depend on it.
The event is best effort and is sent only where it cannot change what the client already has: on an event boundary, before a complete `[DONE]`, to a client still connected, and to an uncompressed event stream with no `Content-Length` and no `Cache-Control: no-transform`.
A cut in the middle of an event is left to the abort, so the absence of an error event is not proof that a stream completed; only `[DONE]`, or a non-null `finish_reason` on every choice the request asked for, is.
When the idle bound or a lost in-flight lease ends a response, the write to the client is bounded at the same moment, so the request ends and gives back what it holds whether or not its client is reading (`internal/gateway/clientstall.go`).
A client that reads, however slowly, keeps completing writes and is not cut by this, and the API server still has no write timeout.

### Usage ledger

`--usage-ledger-path` keeps one record per request of an identified tenant in a SQLite file (`internal/usage`, issue #718).
It is per-tenant usage metering, not a billing record, and a record can still be lost; `/usage` says so in its `notice` field.
`platformctl usage invoice` prices the same records and carries the same limit in its own `notice`: it covers the records in the ledgers it read and nothing else.
By default the queue in front of the writer is in memory: a record still queued when the process is killed is gone, and that loss is not counted anywhere, because the counter dies with the process.
`--usage-spool-dir` replaces that queue with a durable local spool, below.

A record holds tenant, model, status, outcome (`completed`, `cut_short`, `incomplete`, `refused`, `failed`), an accuracy, input and output tokens, the cached input tokens where the engine reports them, content events, cost with the price source it came from, and start and end time.

- Tokens are the engine's `usage` object, read from the bytes that reached the client, so a request the gateway retried on another backend is metered once, on the answer the client got.
- The cached input tokens are the engine's `usage.prompt_tokens_details.cached_tokens`, the part of the input it read from its prefix cache.
  The field is absent from a record when the engine did not send it, and 0 only when the engine reported a miss.
  vLLM sends it only when it runs with `--enable-prompt-tokens-details`, and the operator does not set that flag today, so a deployment made by it reads "not reported" on the console.
- Every streaming request is rewritten after admission to send `stream_options.include_usage: true`, whatever the caller set, so the count does not depend on a client option. A caller that did not ask for it (`false` or absent) does not receive the usage chunk: the gateway takes that one event, empty `choices` with a `usage` object, out of its stream. Other chunks may carry `"usage": null` as an engine sends them under `include_usage`. The client's `Accept-Encoding` is dropped so the bytes stay readable.
- An engine that is known to count while it runs is asked for a token count on every chunk as well (`stream_options.continuous_usage_stats`), so a stream cut before its usage chunk still has a count to be priced by.
  It is asked only when every backend the request may reach is a vLLM engine the controller reports in force for the current spec, on an image a recorded exchange covers: v0.27.1 today (`internal/gateway/testdata/vllm-wire`).
  Any other engine is sent the request without the field, because Triton's frontend refuses a field it does not know, and the same holds for a request whose fallback is such an engine.
  A caller that did not ask for running counts does not see them: the gateway takes the `usage` object out of each chunk and leaves every other byte as the engine sent it.
  A caller that asked for the usage chunk alone still gets that chunk, once.
- What a cut stream is recorded as, on an engine that is asked and on one that is not:

  | Cut | Asked | Not asked |
  |---|---|---|
  | before any chunk | `unknown` | `unknown` |
  | after the first chunk, which carries the role and no text | `engine_partial`, the prompt and no output | `unknown` |
  | between two chunks with text | `engine_partial`, the last count that arrived | `estimated` |
  | after the finish and before the usage chunk | `engine_final` | `estimated` |

- `accuracy` is `engine_final` (the engine's usage on a response that ended properly), `engine_partial` (the last running usage of a stream that did not end, or that ended without a count of the whole request, a lower bound), `estimated` (no usage object, so only the content events the client received are kept, in `contentEvents`) or `unknown`. Only the two engine accuracies carry tokens and cost; events are never summed into tokens.
  vLLM counts each choice by itself while it runs, so with `n` above 1 the last running count covers one choice and stays `engine_partial` even when every choice finished.
  A running count followed by an error event stays `engine_partial` too, although vLLM then sends `[DONE]`.
- A stream is `completed` only when it reached `[DONE]` or a `finish_reason` on every choice the request asked for (`n`, at most 128 tracked). One that ended with a success status but neither is `incomplete`, because the status went out before the first token. An empty body and a JSON body that does not parse are `incomplete` too. So is an answer the engine aborted (`finish_reason: "abort"`): it ends as a finished one does, and the engine's own count beside it stays exact.
- An error object from the engine, as one event of a stream or as the whole JSON body, makes the record `failed` even under a 200 and even when `[DONE]` follows; the engine's usage counts beside it are kept.
- Cost is computed when the record is written, at the price in `--usage-prices-path` then, and stored with its `source`; a later price table does not change it. A record with no price has a null cost, which the report keeps apart from 0.
- Each record has its own entry id, so a write retried after an ambiguous commit is stored once, and a client that reuses its `X-Request-Id` is recorded for each time it was served. The series count only records the ledger inserted, so a resubmitted record does not move them twice.
- Records are written by one goroutine.
  A record the schema refuses is taken out of its batch and counted lost, and the rest is written at once.
  With the in-memory queue, a record the queue cannot take, a batch that fails three times, a request still running when exit stops waiting, and a record still queued when the writer's close times out are each counted once in `gpuaas_gateway_usage_records_lost_total` and in `lostRecords` of the report.
  The count is per process and starts at 0 again after a restart.
- `GET /usage?from=&to=` (RFC 3339) on `:8081` answers per tenant, model and hour. `to` defaults to now and `from` to 24 hours before it, and a window over 31 days is refused. It demands `--usage-bearer-token-file`, or the metrics token when that is not set, and the gateway refuses to start with `--usage-ledger-path` and neither, because the report names every tenant. Each replica answers for its own file only.
- Series: `gpuaas_gateway_usage_tokens_total{tenant,model,kind,accuracy}`, `gpuaas_gateway_usage_requests_total{tenant,model,outcome,accuracy}` and `gpuaas_gateway_usage_cost_usd_total{tenant,model}`; the model label is empty for a refused request.
- `--usage-retention` (default 30 days, 0 keeps everything) deletes older records hourly. The ledger file records the latest end among the records deleted from it, and `platformctl usage invoice -ledger` refuses a period that starts at or before it unless `-allow-partial` is given, which marks the invoice partial; a file that already held records when a gateway first recorded pruning starts its mark at the time of that open; with the default, an invoice for a 31-day month read from the file is therefore always refused or partial, so set the retention above the invoice period or read the export before the cutoff reaches it. Measured on 200,000 records: 272 bytes each with their indexes, so a day at 8 req/s is about 190 MB and at 42 req/s about 1 GB, and 30 days at those rates about 5.6 GB and 30 GB. SQLite reuses deleted pages without shrinking the file, so the volume must hold the peak.
- `config/gateway/usage-prices.json` prices `qwen2.5-3b-instruct` at the #733 cost basis: $0.1661 per 1M output tokens at 8 req/s over the 50 s pilot window on a g5.xlarge Spot instance, and input at 0 because that method charges the whole instance-hour to output tokens. It is a cost, not a list price.
  Correction, 2026-12-23: $0.1661 counts the tokens of the requests that arrived in that window; by an estimate of the tokens emitted inside it the figure is $0.1624, and the price file keeps the registered $0.1661.
- The capture in `hack/usage-ledger-kind/20261202T143311Z/` predates schema version 2: its counts are the version 1 fields, with counted events summed into output tokens.

#### Where the ledger file has to live

The control API can vouch only for time after a ledger file was created, so a replaced file leaves a gap, and billing keeps every invoice that overlaps the gap open.
Put `--usage-ledger-path`, and `--usage-spool-dir` with it, on a volume that outlives the Pod: a PersistentVolumeClaim that the Deployment names and that a rollout does not delete.
An `emptyDir` survives a container restart and not a new Pod, so every rollout replaces the file.
SQLite needs a volume that one gateway process writes, so give each replica a claim of its own, and keep the `Recreate` strategy that `config/gateway/deployment.yaml` sets, because a surging Pod would wait for the claim or open the same file.
Create the volume before the first billing window a tenant is invoiced for, because time before the file is a gap too.
`config/gateway-ha-metered` does this for three replicas: a StatefulSet gives each one a name, a claim of its own and, through the headless Service `gateway-replicas`, an address the control API reads its ledger at.
`config/gateway-ha` keeps no ledger, and a gateway without one writes `this gateway does not meter usage` at start-up.
The control API side, and what a changed replica count does to an invoice, is in `services/control-api/README.md`, "Reading every gateway replica".
Do not force-delete a replica's Pod while its node may still run it: the new Pod would open the ledger the old process still writes.
A gap that happened anyway is closed by an administrator's decision: `services/control-api/README.md`, "Settling usage the ledger cannot establish".

#### Durable spool

`--usage-spool-dir` (empty by default, needs `--usage-ledger-path`) keeps the writer's queue in append-only, CRC-checked segment files instead of memory (`internal/usage/spool.go`; design and loss table: `docs/superpowers/specs/2026-12-09-usage-spool-design.md`).
The handler appends one frame with one `write(2)` and never waits for SQLite, let alone Postgres; the writer reads the frames back in order and deletes a segment once every record in it is settled.

What it guarantees, with the spool on:

- A record the spool took survives the process being killed: the next start finds it before the gateway listens, queues it ahead of every new record, and writes it to the ledger while serving.
- A checkpoint of how far the writer has settled, rewritten after every batch, keeps a restart from replaying records already written, so retention that deleted their rows cannot bring them back.
- Replay reuses the record's entry id, so a record that had already landed inserts nothing, the usage series do not move twice, and the export (`/usage/records`) gets no second row; the Control API's insert by entry id therefore sees nothing new either.
- A replayed record has the same content as the original, to the nanosecond and the exact cost, so a copy that reached the Control API twice, as after a replaced SQLite file, is a duplicate there and not a conflict.
- Records reach the ledger, and the export's `seq`, in the order they were submitted, across segments and across a restart.
- A batch the store keeps refusing stays in the spool and is tried again, with a back-off capped at 5 s, rather than being counted lost after three attempts.
- A segment that cannot be opened or read, as when file descriptors run out, is retried the same way, through a fresh handle; its records are not counted lost, and at exit they stay for the next start.
- Records the writer had not written by the exit deadline stay in the spool for the next start; exit reports them as left in the spool, and they are not counted lost.
  A record whose append was still running at the deadline is counted once its append ends: left in the spool if the frame reached the file, lost if not.
  Every record is counted exactly once, as written, lost or left in the spool, however the deadline falls.
- The request id and model are stored as the bytes the caller sent, as with the in-memory queue, even when they are not UTF-8.
- Every frame carries a format byte; a spool holding frames of another format, such as one from an unreleased build of this branch, is refused at start with the segment named, rather than read as the wrong format, and the gateway does not start until the directory is moved aside.
- A spool whose checkpoint covers every byte still on disk accepts records again: settled segments are deleted before the bound refuses anything.
- A checkpoint that exists and cannot be read stops the start; one whose checksum does not match is logged and ignored, and the start replays every segment left rather than deleting any.

What it does not guarantee:

- A request still running at exit, or running when the process is killed, has no record yet; the first is counted lost, the second is counted nowhere.
- A node or power loss takes what was written since the last fsync: `--usage-spool-fsync-interval` (default `1s`) bounds that; `0` fsyncs every record before its response ends.
  With the interval, the request that fills a 4 MiB segment does not fsync either; the sealed segment and the directory are synced on the next pass, and a failed sync is retried on the pass after.
  Closing the spool at exit runs one more pass at once, without waiting for the ledger writer.
- The checkpoint is not fsynced, so after a node crash it can be older than what was settled, and the restart replays the records in between; any whose row retention deleted meanwhile would be inserted again.
- The spool is as durable as its volume: on an `emptyDir` it survives a container restart and not a rescheduled Pod; a failed disk takes it with the SQLite file beside it.
- A spool past `--usage-spool-max-bytes` (default 256 MiB) refuses the record, and the refusal is counted in `gpuaas_gateway_usage_records_lost_total`; nothing is dropped uncounted.
  The bound counts the files on disk: a settled segment whose delete failed stays in it until a later pass deletes it, and a fully settled active segment is reclaimed before a record is refused.
  A settled segment that cannot be deleted at start does not stop the start either; it is reported, kept in the bound without being read, and deleted later.
  A settled segment that cannot be deleted does not hold back the deletion of the settled segments after it, so only its own bytes stay in the bound.
- A frame torn by a crash is cut off at the next start and counted lost once per damaged segment, which is a lower bound; damage the writer meets while running, including a frame that runs past what was written or a file shorter than it, is counted as every record it hides; a segment found shorter is sealed before the loss is reported, so later records go to a new one and are not hidden by the same damage.
  A record submitted in the instant between the read that finds the damage and the seal is still hidden by it, and is counted lost.
  The frames counted lost are settled at once, so a damaged tail that fills `--usage-spool-max-bytes` does not refuse every later record, and the next start deletes the damaged segment without counting them again.
  A segment shortened and then appended to before the writer met the damage is replayed at the next start, and what was cut off is counted torn: a record appended at the shortened end is taken back when it is whole and counted lost when it is not, never assumed settled.
  The checkpoint carries the digest of every byte the writer read before its offset, so a record appended after a cut is taken back rather than skipped as settled, whether it ends exactly at the checkpoint's offset or lies before a record the writer read there.
  If records slipped into a damaged segment before it was sealed and the process dies before the writer reaches them, the next start replays that segment and counts one torn record for it, which is a lower bound: it can count damage already counted once again and still miss records the damage hid.
- The lost count is still per process, so a record the schema refused in the batch being written when the process died is counted again when the restart replays it.
- One directory serves one gateway process; nothing stops a second process from opening the same one, so the manifests must give each Pod its own.

Request-path cost, measured with `BenchmarkSubmit` and `BenchmarkSubmitParallel` in `internal/usage/spool_test.go` against a no-op store on a local NVMe ext4 disk (AMD Ryzen 9 9950X, three runs each, 2026-12-09): the in-memory queue takes about 90 to 145 ns per record, the spool with the 1 s fsync interval about 1.3 µs (1.4 µs per record with every CPU submitting, which serializes on the spool's one mutex), and the spool fsyncing every record about 5.2 ms.
The in-memory queue refused 9 to 23% of records in one session's three runs and none in another's, because whether a single submitter outruns even a no-op writer and fills its 1,048,576 slots depends on scheduling; the spool refused none in either.
These are one machine's numbers, not a cloud volume's: an EBS fsync is a network round trip, so measure there before choosing `0`.

## Deployment

`config/gateway/`: Deployment `replicas: 1` (in-memory bucket — scaling multiplies limits; documented ADR), Service, ServiceAccount, minimal RBAC (`get;list;watch` on the two CRDs + the api-keys Secret). Definition of done for M4-b includes the Makefile target, a gateway Dockerfile, and these manifests — `go run` is not a deployment story.

### Running more than one replica

`--rate-limit-store=redis` keeps each tenant's bucket in one Redis that every replica shares, so N replicas apply one limit rather than N (`internal/gateway/ratelimit_redis.go`; design: `docs/superpowers/specs/2026-11-21-gateway-shared-ratelimit-design.md`).
The default, `memory`, is the store above, and the manifests in `config/gateway/` still run it at one replica.

- One Lua script per request refills and spends the bucket on Redis's own `TIME`, so replicas neither race for the last token nor refill on their own clocks.
- `--rate-limit-redis-failure-policy=local` (default) decides on each replica's own bucket while Redis cannot answer, up to N times the limit across N replicas; `closed` answers 503 `rate_limit_unavailable`. A failure keeps the replica off Redis for one second.
- Two profiles are supported, and nothing else is claimed. **single-instance**: the memory store at one replica with `strategy: Recreate`, which is what `config/gateway/` ships and `TestGatewayManifestIsTheSingleInstanceProfile` checks; any admission mode and backend. **shared-limit**: the redis store, `--admission-mode=off`, and backends with default ordering, `RoundRobin` or `LeastQueue`.
- Under the redis store the gateway refuses every `--admission-mode` but `off` at start, and answers 503 `single_gateway_required` for a HoldCap or `PrefixAffinity` backend, which can appear after start. Scaling the memory-store Deployment past one is not prevented: the gateway cannot read Deployments.
- [21_FEATURE_COMPATIBILITY.md](21_FEATURE_COMPATIBILITY.md) answers every pair of these features, and a test fails when a rule changes and the page does not.
- New series: `gpuaas_gateway_ratelimit_redis_seconds`, `gpuaas_gateway_ratelimit_redis_errors_total`, `gpuaas_gateway_ratelimit_degraded_decisions_total{policy}`, `gpuaas_gateway_ratelimit_redis_available` and `gpuaas_gateway_single_gateway_refusals_total{feature}`.

The kind measurement at one and three replicas, with Redis stopped and with a gateway Pod deleted under load, is `hack/gateway-shared-ratelimit/2026-11-21-run1/README.md`.

### Caps on one request's output and on open requests

Two optional fields of `GPUQuotaPolicy` cap a tenant without a gateway restart, and its status reports both.

`maxOutputTokens` is the most output one request may ask for.

| The request | What happens |
|---|---|
| asks for more, in `max_tokens` or `max_completion_tokens` | 400 `output_limit`, and no engine sees it |
| sends both names | each is checked, so the larger decides |
| sends a limit that is not a plain whole number of at least 1 | 400, because vLLM reads `"5"`, `5.0` and `true` as numbers |
| sends no limit, or null | the gateway writes the cap into `max_tokens` |
| asks for `n` completions | each may ask for the cap divided by `n`, rounded down |

Those two names are the ones vLLM v0.27.1 and v0.32.0 read on `/v1/chat/completions`, the only completion route the gateway proxies.
The body is written again for a capped tenant, so a name sent twice reaches the engine once, with the value that was checked.

`maxOpenRequests` is the most requests the tenant may have at an engine at once.
It uses the store of `--tenant-max-inflight`, and when both name a tenant the smaller holds.

- With `--rate-limit-store=redis` the count is shared by every replica, and with `memory` it is each process's own.
- Lowering the cap ends nothing, and new requests get 429 until fewer than the new cap are open.
- While Redis does not answer, a capped tenant gets 503 whatever `--rate-limit-redis-failure-policy` says, because this count has no local fallback.
- After Redis restarts without data, a capped tenant gets 503 for one lease (`--tenant-inflight-lease-ttl`), in which the open requests are counted again.
- A Redis that cannot hold the count, such as one that persists or evicts, stops a gateway whose flag sets a cap. Without the flag the gateway starts, says so in its log and answers 503 to a tenant whose policy sets this cap.

Limits:

- A request sent while the tenant had no cap is not counted, so the first cap holds fully once those have ended. A deployment that sets `--tenant-max-inflight=*=N` with a large N counts everyone from the start.
- The first cap ever used on a Redis meets the same 503 for one lease as a restart.
- A replica applies an edit when its watch delivers it, so for that moment two replicas can hold different caps.
- A request is held to the policy it arrived under, also when it waits in admission first.
- A slot comes back when the gateway ends a request. The engine may take a moment longer to stop work on one that was cancelled.

### Tokens per minute

`tokensPerMinute` in `GPUQuotaPolicy` limits the tokens of a tenant, prompt and output together (`internal/gateway/tokenlimit.go`).
It is a budget that holds one minute's tokens and refills at the rate.
It is kept on the store `--rate-limit-store` names, so with `redis` every replica shares it and with `memory` each process has its own.

| Question | Decision | Why |
|---|---|---|
| When is a request charged | when it ends, with the engine's count of prompt and output | nobody knows the output before, and this is the count its usage row holds |
| How often | once per client request, also when it was sent to a second engine | the count is read from the one answer the client got |
| Who is admitted | every request that finds the budget above zero | |
| What a response without an engine count costs | nothing | its usage row holds no tokens, and a guess would be a charge no row explains |
| What a refused client is told | 429 `token_limited`, with `Retry-After` the time until the budget is above zero, in whole seconds rounded up | a client that waits that long is admitted, if no other request of its tenant was charged meanwhile |

A count that the engine gave before the end is charged too.
A stream that its client cancelled is charged for its last running count when every engine it could reach sends one, and a failed answer for the count it carried.
The gateway asks the engine for its count also when it keeps no usage ledger, and the caller does not see a count it did not ask for.

#### How far over the limit a tenant can go

In any window of t minutes a tenant is served at most:

```text
tokensPerMinute x (t + 1)  +  maxOpenRequests x (maxOutputTokens + the longest prompt)
```

The 1 is the minute a full budget starts with.
The second part is the overshoot: every open request may have been let in on the same last token.
The gateway does not cap the prompt, so the longest prompt is what the engine's context length allows.
The bound holds because a request asks the budget only after it has its slot, and is charged before it gives the slot back.
`--tenant-max-inflight` can stand in for `maxOpenRequests`, and without either of them or without `maxOutputTokens` there is no such bound.
It also needs every charge to arrive and every count to be whole, so it does not cover a store that failed or lost its data, or the requests under Limits below.

Going over is not forgiven: the budget goes below zero, and the tenant waits until the debt is refilled.

The specs in `internal/gateway/tokenlimit_test.go` measure it with three gateways on one Redis.
With one token left and four open requests of 60 tokens each, the budget ends at 1 - 240 = -239, one token inside the bound of 240.

#### When the store fails or the policy changes

- While Redis does not answer, `--rate-limit-redis-failure-policy` decides, as for `requestsPerMinute`: `local` uses a budget of each replica's own, up to N times the limit over N replicas, and `closed` answers 503 `rate_limit_unavailable`. `maxOpenRequests` is stricter and always refuses.
- A charge that Redis did not take is not sent again, because it may have arrived.
- Under `local` every charge also goes to the own budget of the replica that served it, so an outage starts with what that replica's requests have used and not with a full minute. That budget decides only while Redis does not.
- A Redis that lost its data gives a tenant a full minute again and forgets its debt, as a lost request bucket is full again. `maxOpenRequests` refuses for one lease instead.
- A request budget and a token budget have keys of their own. The gateway does not start with a `--rate-limit-redis-key-prefix` that does not end in a colon, and it does not count open requests under a `--tenant-inflight-redis-key-prefix` that overlaps the token budgets' keys, which are `<prefix without its colon>.tokens:<tenant>`: it stops when `--tenant-max-inflight` is set, and otherwise refuses the tenants whose policy sets `maxOpenRequests`. Two deployments on one Redis must not use prefixes that overlap these either, which a gateway cannot check.
- An edit holds from the next request and needs no restart. A request that waited in admission is held to the rate of the moment its wait ends, so it cannot bring an older rate back. A question that reaches the store late is ordered by the policy's `generation`, and one from before the edit in force is answered at the rate in force. The store keeps a budget, and the edit with it, without an expiry, so a tenant that is gone leaves one small Redis hash behind. A cluster restored from a backup can hand out a lower `generation` again, and the edits then pass for old ones until the tenant's hash is deleted. Two policies have no such order, so while one replaces the other a late question can hold the old rate until the next one. Time before it is refilled at the old rate, a debt stays, and a lower rate cuts the budget to its own minute.
- A policy without the field asks no store, and the request and its answer pass as before.

`gpuaas_gateway_token_limit_decisions_total{tenant,decision}` counts `admitted`, `exhausted` and `unavailable`.
`gpuaas_gateway_token_limit_charges_total{tenant,result}` counts `charged`, `no_count` and `lost`.
While the last two do not grow, the tokens charged are the tokens on the tenant's usage rows.

Limits:

- A tenant whose clients leave before the engine gives a count is not charged for that work. Engines without a running count, and answers that are not streamed, have only the count at the end. The open-request cap and the request rate still hold, and `no_count` shows it.
- The same holds for a JSON answer of more than 8 MiB, whose count the meter does not read. A cancelled stream with several choices (`n`) is charged for the running count that came last, which is that of one choice.
- A request that went to the engine while the tenant had no rate is not charged. One that was let in under a rate is charged also when the rate is removed before it ends.
- A refused request has spent a token of `requestsPerMinute`, as one refused by `maxOpenRequests` has.
- A client that is not streaming can have its whole answer a moment before the charge, so its next request may still be let in. The bound above covers that.
- Usage rows can be lost where the charge was not, and `gpuaas_gateway_usage_records_lost_total` counts those.

### Bound on the requests one replica holds

A replica keeps a goroutine, connection buffers and the request body for every completion request it has accepted and not finished.
Nothing limited how many it held, and in the kind run `gwha-run-2` the single replica was OOM killed in each of three ramps (issue #1154).
`--replica-max-requests=N` bounds that number for one process.

- The slot is taken when the request arrives, before the key is looked up and before any of the body is read, so a slow upload counts as held.
- The slot is given back when the handler returns: after the answer, after a stream ends, when the client leaves, when the engine fails and when the handler panics.
- Above the bound the answer is 503 `replica_full` with `Retry-After` of one or two seconds, and the gateway never buffers the body.
- `/readyz` and `/metrics` are never refused, so a full replica is not restarted for being full.
- `GET /v1/models` and the diagnostics route are outside the bound, because they read no body and wait for no engine.
- The count is each process's own, so with three replicas the fleet holds three times the bound.

The flag's default is 0, which sets no bound, and the single-replica manifest in `config/gateway` sets 1024.
The multi-replica overlay in `config/gateway-ha` sets its own arguments and no bound, because no run has tried one there.
`hack/gateway-ha/replica-memory-kind.sh` compared that number with twice the memory limit, twice the CPU limit and `GOMEMLIMIT`, one change at a time, three ramps each ([gwmem-run-1](../hack/gateway-ha/runs/gwmem-run-1/README.md)).
Only the bound stopped the OOM kill, and it completed more of the offered requests than the settings before it.
Its cost is a 503 for every request over the bound, and 1024 fits short bodies only.

`--replica-tenant-max-requests=M` is the most of the bound one tenant may hold, answered 503 `replica_tenant_full` above it.
Without it one tenant can fill the replica, by uploading slowly or by streaming for a long time, and every other tenant is then refused.
The existing limits do not cover this.
The rate limit counts arrivals per minute and says nothing about how long a request stays.
`--tenant-max-inflight` is taken after the body is read and the request is placed, so it does not count an upload, and it is empty by default.
The share is checked right after the key names the tenant, which is still before the body is read.
A request with no valid key holds a slot only until it is answered 401.

Four series report it, with or without a bound: `gpuaas_gateway_replica_requests`, `gpuaas_gateway_replica_requests_peak`, `gpuaas_gateway_replica_requests_limit` and `gpuaas_gateway_replica_refusals_total{reason}`.
The peak is the highest count since the process started, because a scrape every few seconds misses a queue that forms and drains between two readings.
Heap and resident memory were already exposed by the Go and process collectors as `go_memstats_heap_inuse_bytes` and `process_resident_memory_bytes`.

What one held request costs was measured in a gateway process on its own, three repetitions per cell ([rows and method](../experiments/gateway-held-memory/README.md)).
Each figure is the difference between the process with nothing held and with n requests held, divided by n; the table gives the lowest and highest of the three repetitions.

| Held request | n | Heap still referenced | Goroutine stacks | Resident memory |
|---|---|---|---|---|
| 100-byte body, engine not yet answered | 500 | 39 to 44 kB | 33 to 36 kB | 46 to 59 kB |
| 100-byte body, stream open after its first frame | 500 | 76 to 77 kB | 30 to 31 kB | 68 to 75 kB |
| 1 MB body, engine not yet answered | 100 | 1.06 MB | 38 to 39 kB | 1.40 to 1.98 MB |
| 1 MB body, stream open after its first frame | 100 | 1.09 to 1.10 MB | 37 kB | 1.23 to 2.38 MB |
| 1 MB body, half uploaded | 100 | 0.57 MB | 17 to 18 kB | 0.44 to 0.50 MB |
| 1 MB body, all but the last byte uploaded | 100 | 1.22 to 1.23 MB | 18 to 20 kB | 1.11 to 1.14 MB |

So the bound that fits a memory limit depends on the bodies.
At the highest resident figure of the table, 2.38 MB, a bound of 64 requests is about 150 MB above the idle process, and at the 75 kB of a short stream a bound of 1024 is about 77 MB.

Limits of this section:

- The figures are from one machine and a gateway that reads its keys and policies from a fake client, so the idle process is not the cluster's and only the differences are reported.
- The engine was a stub that holds the request, so a request waiting in an admission hold or mid-retry was not measured.
- Resident memory does not fall when the heap shrinks, which is why its range is wider than the heap's.
- Connections that have not finished sending their headers are not requests yet and are not counted; the read-header timeout of 10 s bounds how long each lasts.
- The cluster run used short bodies and one tenant, so it says nothing of a replica full of large prompts.

`--metrics-bearer-token-file` makes `/metrics` on `:8081` demand `Authorization: Bearer <token>` read from that file, answering 401 with no metric bytes otherwise; unset, `/metrics` stays open as before, and the gateway refuses to start if the flag names a missing or empty file (`internal/gateway/metricsauth.go`).
`/readyz` on the same port stays open either way, because the kubelet's readiness and liveness probes call it without credentials; `config/prometheus/gateway_podmonitor.yaml` sends no token, so an operator who sets the flag also adds an `authorization` block referencing a Secret with the same token.

## Deferred

`/v1/embeddings` · Redis high availability for the shared bucket · sharing HoldCap and the prefix index across replicas · per-model limits · Open WebUI wiring · `platformctl` · ServiceMonitor.
