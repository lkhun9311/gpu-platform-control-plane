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
This asks nothing of the engine's own shutdown, which matters because a vLLM build's SIGTERM behaviour has not been measured here.
The price is that a removed engine holds its GPU for `drainSeconds` even when idle, and a stream longer than `drainSeconds` can still be cut.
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

Pending: filled in from the runs after this page is committed.

## Tests and mutations

Pending: filled in with the mutation runs.

## Limits

- The engines are stubs, so the lab shows the control loop's timing and safety, not how a real engine's queue or KV cache moves under load.
- Load goes straight to the Service, not through the gateway; the gateway's own keep-alive pool and fallback were not in the path.
- One node and CPU only: a real scale-up waits for a GPU node and minutes of weight loading, which the 15 s cooldown and the lab's seconds-long start say nothing about.
- Scale-down picks Pods by the Deployment controller's own ranking; the controller does not steer it to the least busy engine.
