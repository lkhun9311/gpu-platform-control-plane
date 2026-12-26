# Which serving features work together

This page is written by `go run ./cmd/featurematrix -write` and not by hand; a test fails when it differs.
The refusals are asked of the CRD's validation rules and of the gateway's own checks.
What was tested together is listed in `internal/featurematrix/evidence.json`, and each entry names its test or its run.

| Mark | Meaning |
|---|---|
| R | refused by the CRD on create |
| S | refused when the gateway starts |
| Q | refused per request with 503 |
| I | accepted, and one of the two has no effect |
| T | tested together |
| N | possible, not supported |
| ? | not tested: nothing refuses it and nothing shows that it works |
| = | two values of one field |

Each pair is judged on an `InferenceDeployment` with the measured engine on one card, and on nothing else set.
A pair without a refusal says nothing about three features at once.
The Triton engine takes the vLLM engine's place in its pairs.
The CRD accepts it and the controller does not render it yet, which the deployment's status says with the reason `EngineNotRendered`, so a pair of it that is not refused has never run.

What the gateway does with HoldCap holds while HoldCap is in force, which is when the controller's status reports it for the current generation.
Until then the gateway treats the deployment as one without HoldCap: its own admission mode and the routing policy apply, and the shared store refuses nothing because of HoldCap.
What the CRD refuses does not wait for the status.

| | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10 | 11 | 12 | 13 | 14 | 15 |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 HoldCap | | I | I | I | I | R | R | R | R | R | R | R | Q | I | N |
| 2 RoundRobin | I | | = | = | = | ? | ? | ? | ? | ? | ? | ? | T | ? | N |
| 3 LeastQueue | I | = | | = | = | ? | ? | ? | ? | ? | ? | ? | ? | ? | N |
| 4 PrefixAffinity | I | = | = | | = | R | R | R | ? | ? | ? | ? | Q | ? | N |
| 5 PendingPrefill | I | = | = | = | | R | R | R | ? | ? | ? | ? | Q | ? | N |
| 6 2+ engine replicas | R | ? | ? | R | R | | ? | ? | ? | ? | ? | ? | ? | ? | N |
| 7 autoscaling | R | ? | ? | R | R | ? | | R | ? | ? | R | R | ? | ? | N |
| 8 external replica owner | R | ? | ? | R | R | ? | R | | ? | ? | R | ? | ? | ? | N |
| 9 delegated endpoint selection | R | ? | ? | ? | ? | ? | ? | ? | | ? | R | R | ? | ? | N |
| 10 surge rollout | R | ? | ? | ? | ? | ? | ? | ? | ? | | R | ? | ? | ? | N |
| 11 KServe backend | R | ? | ? | ? | ? | ? | R | R | R | R | | R | ? | ? | N |
| 12 Triton engine | R | ? | ? | ? | ? | ? | R | ? | R | ? | R | | ? | ? | N |
| 13 gateway Redis store | Q | T | ? | Q | Q | ? | ? | ? | ? | ? | ? | ? | | S | = |
| 14 gateway admission mode | I | ? | ? | ? | ? | ? | ? | ? | ? | ? | ? | ? | S | | N |
| 15 2+ gateways, memory store | N | N | N | N | N | N | N | N | N | N | N | N | = | N | |

## Refused by the CRD

Each row is sent by the test "refuses every pair of features the compatibility page calls refused, and creates the others" in `internal/controller/feature_matrix_envtest_test.go`.

| One | Other | Reason |
|---|---|---|
| HoldCap | 2+ engine replicas | admission.mode HoldCap requires replicas at most 1: serial-prefill keys on the Service, so two engines behind it would be serialized as one |
| HoldCap | autoscaling | autoscaling refuses admission.mode HoldCap: HoldCap requires one engine, and the autoscaler may add a second |
| HoldCap | external replica owner | replicasOwner External refuses admission.mode HoldCap: HoldCap requires one engine, and an autoscaler may add a second |
| HoldCap | delegated endpoint selection | endpointSelection Delegated refuses admission.mode HoldCap: HoldCap was measured with no endpoint picker in the path |
| HoldCap | surge rollout | engine.rollout Surge refuses admission.mode HoldCap: a surge serves the old and the new engine together, and the cap holds only while one engine serves |
| HoldCap | KServe backend | backend KServe refuses admission.mode HoldCap: the cap is proven only on a Recreate rollout this controller writes, and KServe owns the rollout |
| HoldCap | Triton engine | engine.triton refuses admission.mode HoldCap: HoldCap sends every request an engine priority, and Triton's frontend refuses a request field it does not know |
| PrefixAffinity | 2+ engine replicas | routing.policy PrefixAffinity requires replicas at most 1: the Service spreads a deployment's requests over its engines, so the prefix the gateway remembers is cached on only one of them |
| PrefixAffinity | autoscaling | autoscaling refuses routing.policy PrefixAffinity: PrefixAffinity requires one engine, and the autoscaler may add a second |
| PrefixAffinity | external replica owner | replicasOwner External refuses routing.policy PrefixAffinity: PrefixAffinity requires one engine, and an autoscaler may add a second |
| PendingPrefill | 2+ engine replicas | routing.policy PendingPrefill requires replicas at most 1: it routes by the same prefix index as PrefixAffinity, so the prefix the gateway remembers is cached on only one engine |
| PendingPrefill | autoscaling | autoscaling refuses routing.policy PendingPrefill: PendingPrefill requires one engine, and the autoscaler may add a second |
| PendingPrefill | external replica owner | replicasOwner External refuses routing.policy PendingPrefill: PendingPrefill requires one engine, and an autoscaler may add a second |
| autoscaling | external replica owner | autoscaling refuses replicasOwner External: both would write the Deployment's replicas |
| autoscaling | KServe backend | backend KServe refuses autoscaling: the autoscaler scales a Deployment this controller renders, and KServe owns the predictor's replicas |
| autoscaling | Triton engine | engine.triton refuses autoscaling: the autoscaler reads vllm:num_requests_waiting and vllm:kv_cache_usage_perc, and Triton's vLLM backend exports neither |
| external replica owner | KServe backend | backend KServe refuses replicasOwner External: KServe owns the predictor's autoscaler, and this controller pins it to spec.replicas |
| delegated endpoint selection | KServe backend | endpointSelection Delegated refuses backend KServe: KServe renders its own endpoint picker, and two would disagree about the same Pods |
| delegated endpoint selection | Triton engine | engine.triton refuses endpointSelection Delegated: the endpoint picker scores engines by their waiting queue and KV-cache use, and Triton's vLLM backend exports neither |
| surge rollout | KServe backend | engine.rollout Surge refuses backend KServe: KServe owns the predictor's rollout, and this controller has not reviewed how it surges |
| KServe backend | Triton engine | engine.triton refuses backend KServe: nobody has reviewed a Triton predictor there |

## Refused at gateway start

Each row is sent by the test "TestInstallRateLimiterRedisRefusesPerProcessAdmission" in `cmd/gateway/ratelimit_store_test.go`.

| One | Other | Reason |
|---|---|---|
| gateway Redis store | gateway admission mode | every mode but off keeps its state in one gateway process |

## Refused per request

| One | Other | What happens | Shown by |
|---|---|---|---|
| HoldCap | gateway Redis store | 503 `single_gateway_required`, counted as `holdcap` | "refuses a HoldCap backend with 503 under the shared store" in `internal/gateway/ratelimit_shared_pipeline_test.go` |
| PrefixAffinity | gateway Redis store | 503 `single_gateway_required`, counted as `prefix_affinity` | "refuses PrefixAffinity with 503 under the shared store and leaves the index untouched" in `internal/gateway/ratelimit_shared_pipeline_test.go` |
| PendingPrefill | gateway Redis store | 503 `single_gateway_required`, counted as `pending_prefill` | "refuses PendingPrefill with 503 under the shared store" in `internal/gateway/sharedstore_test.go` |

## One is ignored

| One | Other | What happens | Shown by |
|---|---|---|---|
| HoldCap | RoundRobin | the gateway keeps its own order for a model with a HoldCap backend, so RoundRobin has no effect | "TestRoutingPolicyNeedsEveryCandidate" in `internal/gateway/routing_test.go` |
| HoldCap | LeastQueue | the gateway keeps its own order for a model with a HoldCap backend, so LeastQueue has no effect | "TestRoutingPolicyNeedsEveryCandidate" in `internal/gateway/routing_test.go` |
| HoldCap | PrefixAffinity | the gateway keeps its own order for a model with a HoldCap backend, so PrefixAffinity has no effect | "TestRoutingPolicyNeedsEveryCandidate" in `internal/gateway/routing_test.go` |
| HoldCap | PendingPrefill | the gateway keeps its own order for a model with a HoldCap backend, so PendingPrefill has no effect | "TestRoutingPolicyNeedsEveryCandidate" in `internal/gateway/routing_test.go` |
| HoldCap | gateway admission mode | HoldCap replaces the gateway's own mode for the requests of its backend, and the two never stack | "admits through HoldCap a request the process-wide mode would refuse" in `internal/gateway/holdcap_pipeline_test.go` |

## Tested together

| One | Other | What happens | Shown by |
|---|---|---|---|
| RoundRobin | gateway Redis store | a request is answered 200 with RoundRobin set on both backends and a stub in place of Redis; the test does not show the turns | "serves plain and RoundRobin backends under the shared store" in `internal/gateway/ratelimit_shared_pipeline_test.go` |

## Possible, not supported

| One | Other | Reason |
|---|---|---|
| HoldCap | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| RoundRobin | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| LeastQueue | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| PrefixAffinity | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| PendingPrefill | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| 2+ engine replicas | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| autoscaling | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| external replica owner | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| delegated endpoint selection | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| surge rollout | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| KServe backend | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| Triton engine | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
| gateway admission mode | 2+ gateways, memory store | each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled |
