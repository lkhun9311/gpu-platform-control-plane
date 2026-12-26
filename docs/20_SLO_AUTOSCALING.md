# SLO Autoscaling for InferenceDeployment

An InferenceDeployment can ask the controller to choose its replicas from the engines' own queue and KV-cache signals instead of CPU.
This page says why the controller does it itself, what the API is, how a scale-down protects streams in flight, and what a free kind lab with CPU stub engines measured.

The lab engines sleep instead of computing.
Every latency below is the stub's queue wait before its first byte, not a time to first token of any model.

## Contents

- [Mechanism](#mechanism)
- [API](#api)
- [Decision rules](#decision-rules)
- [Scale-down drain](#scale-down-drain)
- [Lab: registered pass criteria](#lab-registered-pass-criteria)
- [Lab: results](#lab-results)
- [Tests and mutations](#tests-and-mutations)
- [Limits](#limits)

## Mechanism

Three ways fit an autoscaler onto this API, and the controller doing it itself adds the fewest moving parts.

| Option | New components in the cluster | Signal path | Fail-safe on a lost signal |
|---|---|---|---|
| KEDA ScaledObject | KEDA operator and its metrics server | engine `/metrics` → Prometheus → KEDA → HPA | KEDA `fallback` replicas, a fixed count rather than the current one |
| HPA on external metrics | prometheus-adapter, plus its rule file | engine `/metrics` → Prometheus → adapter → HPA | HPA holds, with `ScalingActive=False` |
| **The controller (chosen)** | none | engine `/metrics` → controller | holds the current count, with `ScalingActive=False` |

The controller already writes the Deployment, already has `replicasOwner` to name one writer, and already renders the pod template the drain has to change.
KEDA and the HPA would each add a second writer of the same field and two components whose versions have to be pinned and kept running.
They would also add a Prometheus scrape interval and an adapter cache in front of a decision whose whole point is reacting to a queue.

The signals are the two series the gateway's KV-aware guard already reads (`internal/gateway/kvguard.go`): `vllm:num_requests_waiting` and `vllm:kv_cache_usage_perc`, with the pre-rename `vllm:gpu_cache_usage_perc` as a fallback.
The controller reads them from each ready engine Pod directly rather than from the gateway.
The gateway's own series do not fit: `admission_wait_seconds` has no model or backend label, and its per-backend gauges exist only in kv-aware mode and sample one engine through the Service.

`replicasOwner: External` stays for an outside autoscaler such as AIBrix ([docs/15](15_AIBRIX_AUTOSCALING_LAB.md)); the CRD refuses it together with `autoscaling`, because both would write the same field.

## API

```yaml
spec:
  replicas: 1                     # the starting count, clamped to [minReplicas, maxReplicas]
  autoscaling:
    minReplicas: 1                # default 1, at least 1
    maxReplicas: 4                # required, 1..64
    targetWaitingPerReplica: 2    # default 2
    targetKVCacheUsagePercent: 80 # default 80
    scaleUpCooldown: 15s          # default 15s, 0s..10m
    scaleDownCooldown: 5m         # default 5m, 0s..1h
    drainSeconds: 60              # default 60, 1..90
status:
  autoscaling: {desiredReplicas, readEngines, waitingRequests, kvCacheUsagePercent, lastScaleTime, scaleDownSince, scaleDownTo}
  conditions: [{type: ScalingActive, status: "True" | "False", reason: SignalsRead | MetricsUnavailable}]
```

The CRD refuses `autoscaling` with `replicasOwner: External`, with `admission.mode: HoldCap`, and with `routing.policy: PrefixAffinity`.
HoldCap and PrefixAffinity are correct only on one engine, the same reason they already refuse `External`.
`minReplicas` is at least 1, because with no engine running there is no queue to read and nothing would scale back up.
`drainSeconds` stops at 90 because the Pod's grace period is the drain plus 30 seconds, and the GPU Pod webhook caps grace at 120 (`maxGraceSeconds` in `internal/webhook/v1/gpupod_webhook.go`).

Three readers that judged "how many engines" by `spec.replicas` now treat an autoscaled deployment like an externally scaled one.
The phase is judged against the Deployment's own replicas, a WorkloadRun no longer reads `spec.replicas: 0` as "asked for zero", and the gateway counts up to `maxReplicas` engines so its single-engine guards stand aside.

## Decision rules

Every 5 seconds per deployment (`autoscaleInterval`), the controller lists the Pods of ReplicaSets the Deployment controls, skips Pods that are terminating or not ready, and reads each one's `/metrics` on the serving port with a 2-second timeout.
A Pod that only carries the instance label is never read.

1. **Bounds first.** A count outside `[minReplicas, maxReplicas]` is moved inside at once, whether or not the engines can be read.
2. **Fail safe.** If any ready engine cannot be read, or none is ready, the count is held, `ScalingActive` turns False with `MetricsUnavailable`, and any pending scale-down is cancelled.
   A missing signal is never read as an idle one.
3. **Per-signal recommendation.** For each signal, ratio = observed mean per engine ÷ target, and the recommendation is `ceil(engines read × ratio)`, or the engines read when the ratio is within 10% of 1, as in the HPA.
   The desired count is the larger of the two recommendations, clamped to the bounds.
   The queue is what rises first under a step; the KV-cache share is what keeps engines that still hold running streams once the queue has emptied.
4. **Scale-up** goes straight to the desired count once `scaleUpCooldown` has passed since the last scale.
5. **Scale-down** needs every reading for `scaleDownCooldown` to ask for fewer, and `scaleDownCooldown` since the last scale.
   It goes to the highest count asked for in that window, so one quiet reading does not remove an engine.
   A reading that asks for the current count or more, or that fails, restarts the window.
   No scale-down starts while fewer engines are ready than the Deployment asks for, because engines still starting would read as absent.

The decision and its window live in `status.autoscaling`, so a controller restart neither forgets a cooldown nor shortens one.

## Scale-down drain

When `autoscaling` is set, every serving container gets a `preStop` sleep of `drainSeconds`, and the Pod's `terminationGracePeriodSeconds` becomes `drainSeconds + 30`.
A Pod chosen for removal leaves the Service's endpoints at once and goes on serving what it holds for the whole sleep; only then does the engine get SIGTERM.
vLLM aborts every running stream on SIGTERM unless it has `--shutdown-timeout`, so the operator gives 25 s to each vLLM engine that drains.
On the CPU build of v0.27.1, three of three streams were cut without it and none with it ([record](../hack/autoscale-late/evidence/sigterm-2026-12-26/), `hack/autoscale-late/sigterm-cpu.sh`).
The price is that a removed engine holds its GPU for `drainSeconds` even when idle, and a stream that outlasts `drainSeconds` and those 25 s is still cut.
Removing `autoscaling` removes the drain and puts the grace period back to the default 30.

## Lab: registered pass criteria

Registered before any measured run, in the commit that adds this page.

Setup: one-node kind (`hack/slo-autoscaling.sh`), the InferenceDeployment reconciler in a Pod bound to the generated `manager-role`, and `hack/slo-autoscaling/engine` as the engine.
Each stub engine serves 4 streams at once and queues the rest; a stream is 20 chunks 100 ms apart.
The workload is `minReplicas 1, maxReplicas 4, targetWaitingPerReplica 2, targetKVCacheUsagePercent 80, scaleUpCooldown 15s, scaleDownCooldown 60s, drainSeconds 10`.
Load is open-loop with evenly spaced arrivals from a Pod in the cluster, through one keep-alive connection pool, straight to the Service; the gateway is not in the path.
A request is **broken** if it does not end with the stream's `[DONE]`: a refused connection, a non-200, or a cut stream.
The SLO used for scoring is the stub's first-byte wait at most 1 s, and a broken request counts as a violation.

| Run | Load | Criterion | Pass |
|---|---|---|---|
| A step | 60 s at 1/s, 120 s at 6/s, 150 s at 0.5/s | A1 first scale-up decision after the step starts | within 20 s |
| | | A2 first scale-down decision after the drop starts | between 60 s and 90 s |
| | | A3 broken streams, whole run | 0 |
| | | SLO violation rate during the step | reported, and compared with run C |
| B outage | 90 s at 6/s, then 240 s at 0.5/s; every engine's `/metrics` returns 503 from the drop for 150 s | B1 replicas during the outage | unchanged from the count at its start, no decision, reason `MetricsUnavailable` |
| | | B2 scale-down after the metrics return | reported |
| | | B3 broken streams, whole run | 0 |
| C control | 60 s at 1/s, 120 s at 6/s, autoscaling off, 1 replica | SLO violation rate during the step | reported; A passes only if its rate is lower |

Each run's raw files (`requests.jsonl`, `timeline.tsv`, `reconciler.log`, `pins.txt`) are kept under `hack/slo-autoscaling/runs/`, and `hack/slo-autoscaling/analyze.py` computes every number from them.

## Lab: results

Measured on 2026-12-04, with images built from commit 70c43738 (image IDs in each run's `pins.txt`).
`pins.txt` reports `dirty 1` for each run, and that one path is the run's own output directory, created before the pins are written.
Another session's workload shared the host, and the kind node was moved to CPUs 16-31 while runs were in progress; the stub engines sleep, so this bounds how far the decision times should be read, not the serving numbers.

| Run | Requests | Broken | First scale-up decision | 4 replicas ready | Scale-down decision | Step requests over 1 s first-byte wait or broken |
|---|---|---|---|---|---|---|
| A step, first attempt `20261204T122551Z` | 856 | **1** | +2.9 s | +4.5 s | +73.2 s after the drop, 4→1 | 272 / 721 (0.377) |
| A step `20261204T123252Z` | 856 | 0 | +3.0 s | +4.1 s | +73.2 s after the drop, 4→1 | 272 / 721 (0.377) |
| B outage `20261204T123840Z` | 661 | 0 | +2.7 s | +6.0 s | +63.2 s after the metrics returned, 4→1 | 215 / 541 (0.397), first 90 s |
| C control, 1 fixed replica `20261204T124429Z` | 781 | 338 | none | never | none | 717 / 721 (0.994) |
| A without keep-alive, not registered `20261204T124947Z` | 856 | 0 | +2.9 s | +4.6 s | +63.1 s after the drop, 4→2, then 2→1 at +128.2 s | 130 / 721 (0.180) |

Against the registered criteria:

| Criterion | Result |
|---|---|
| A1 scale-up within 20 s | PASS: 3.0 s |
| A2 scale-down between 60 s and 90 s after the drop | PASS: 73.2 s |
| A3 zero broken streams | **FAIL on the first attempt, PASS on the second** |
| A violation rate lower than C | PASS: 0.377 against 0.994 |
| B1 replicas held through a 150 s outage | PASS: 4 throughout, no decision, reason `MetricsUnavailable` |
| B3 zero broken streams | PASS |

**The first A run broke one stream, and the cause was the stub, not the controller.**
The request started 8.8 s after the 4→1 decision, inside the 10 s drain, on a keep-alive connection to a Pod already out of the endpoints, and it ended after 14 of 20 chunks with `unexpected EOF`.
The stub's `main` returned as soon as `ListenAndServe` did, which is the moment `Shutdown` begins, so the process exited while `Shutdown` was still waiting for that stream.
The fix waits for `Shutdown` to finish, and the rerun is a new run, not a replacement: both are kept.
What it does show is codex's point below: a pooled connection can carry a new request into a Pod that is already draining.

**The step violated the SLO for 38% of its requests even at four replicas, and the decision speed is not why.**
Four replicas were ready 4 s after the step, yet violating requests start throughout the 120 s step, with a p95 first-byte wait of 11.4 s.
The run without keep-alive, added after A and not registered, cuts the rate to 0.180 with a p95 of 4.1 s.
So about half the violations come from connections opened to the first engine during the overload and then reused, which keeps sending it more than its share, since kube-proxy balances connections, not requests.
The other half remain at four engines with random spreading and about 71% of the slots in use, under a ceiling of `maxReplicas: 4`.
The gateway pooled its connections to the Service too, so the first effect applied to it as well.
Since 2026-12-26 it opens one for each request to a backend with several engines (`spreadingTransport` in `internal/gateway/delegated.go`), and keeps the pool for a backend with one.
Those requests go through a transport of their own that keeps no connection, so an idle one from the time of one engine is not used either.

## Codex review

`codex review --base origin/dev` (gpt-5.6-sol, high) returned three findings, and all three held up when checked against the code:

| Finding | What was done |
|---|---|
| P1: the tenant bundle's default-deny blocks the manager from engine Pods, so every read would time out and the replicas would never move | `allow-manager-to-engines` in `config/tenant/bundle.yaml.tmpl`, rendered to both bundles, held to the manager's Pods and the `http` port; `hack/test/check-tenant-boundary.sh` passes |
| P1: a preStop sleep does not stop new requests on a pooled connection, so a request accepted late in the drain gets less than `drainSeconds` | Fixed on 2026-12-26 in the gateway, which gives each request to a backend with several engines its own connection. Not fixable in the controller: closing those connections needs the engine to answer `Connection: close` or the gateway to route by endpoint |
| P2: a bounds clamp during a metrics outage reported `ScalingActive=True` | The clamp still applies, and the condition now stays `False/MetricsUnavailable`; the unit test asserts it |

A second pass over the fixed diff returned two more, and both held up:

| Finding | What was done |
|---|---|
| P1: the manager followed a redirect from an engine's `/metrics`, so tenant code could aim the manager's requests anywhere it can reach | Redirects are refused, as the gateway's scraper already does; `TestEngineReaderRefusesARedirect` fails without it |
| P2: a huge finite gauge could wrap `int32` negative, and the clamp would read extreme overload as `minReplicas` | Counts saturate before conversion; `TestAutoscaleSaturatesAnEnormousSignalAtTheCeiling` fails without it |

The reviews were static; the tests and the lab runs above are separate.
The lab ran images from commit 70c43738, before all five fixes; none of them changes a decision for the readings the stub produces.

## Tests and mutations

The rules are in one pure function, `decideReplicas`, so each rule has a unit test with an injected clock (`internal/controller/inference_autoscale_test.go`).
The envtest specs (`inference_autoscale_envtest_test.go`) check the CRD's defaults and refusals against a real API server, and drive `Reconcile` with real ReplicaSet and Pod objects and a fake signal reader.
None of them compiles without this change, because `spec.autoscaling` and `decideReplicas` do not exist before it.

| Mutation | Caught by | Failure |
|---|---|---|
| M1: a failed reading returns `minReplicas` instead of the current count | `TestAutoscaleHoldsTheReplicasWhenTheEnginesCannotBeRead`, and the envtest spec "scales up on the queue, holds through a metrics outage…" | `replicas = 1, want the 3 it had`; envtest `Expected <int32>: 1 to equal <int32>: 4` |
| M2: a scale-down goes to the latest reading instead of the highest in the window | `TestAutoscaleScalesDownOnlyAfterTheCooldownAndToTheHighestCountAskedFor` | `after the cooldown: replicas 1, want 2` |

The gateway engine count and the WorkloadRun serving rule each carry a test that names the mutation it exists to catch.

## Limits

- The engines are stubs, so the lab shows the control loop's timing and safety, not how a real engine's queue or KV cache moves under load.
- Load goes straight to the Service, not through the gateway; the gateway's own keep-alive pool and fallback were not in the path.
- One node and CPU only: a real scale-up waits for a GPU node and minutes of weight loading, which the 15 s cooldown and the lab's seconds-long start say nothing about.
  A [study on two GPUs](superpowers/specs/2026-12-26-late-autoscaling-design.md) is registered for that and has not run.
- Scale-down picks Pods by the Deployment controller's own ranking; the controller does not steer it to the least busy engine.
- The drain protects streams that start before the Pod leaves the endpoints. A client that reaches the Service without the gateway can still send a late request on a pooled connection, which gets what is left of the sleep plus the engine's 25 s.
- Keep-alive connections opened to one engine keep sending it more than its share after a scale-up (the lab measured 0.377 against 0.180 without keep-alive), so routing, not only replica count, decides how much a scale-up helps.
- Engines are read one after another within a reconcile, so a hung engine costs up to 2 s of the single worker per Pod.
