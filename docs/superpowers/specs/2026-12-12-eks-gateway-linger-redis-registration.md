# Gateway shutdown linger and Redis failure on EKS with the real engine: registration

Date: 2026-12-12.
Status: registered before any run of these phases on EKS.
The kind rehearsals named below are rehearsals of the harness, with the CPU stub in place of vLLM, and are not results.
Runner: `hack/eks-integration/run.sh`, phases `linger` and `redis`, on the cluster of one combined paid session.
Judges: `hack/eks-integration/judge_linger.py` and `hack/eks-integration/judge_redis.py`, checked against this page by `test_judge_linger.py` and `test_judge_redis.py` in the same directory.

## Question

1. Does the gateway's shutdown linger (`--shutdown-linger`, the overlay's 5 s) remove the request failures a rollout restart of three gateway replicas otherwise causes, under long streams to a real vLLM engine and a keep-alive client?
2. With Redis gone for 10 s or frozen for 8 s, does each admission gate that depends on it (the shared rate limit and the shared in-flight cap) refuse every request until it can decide again, and does the gateway serve again afterwards?

## Why these run on EKS with a GPU, and what the GPU does not change

The engine is vLLM serving Qwen/Qwen2.5-3B-Instruct on one A10G, the engine the integration session already runs.
For question 1 the engine matters: a long stream is what a drain that ends too early cuts, and only a real engine streams for as long as a user's answer takes.
For question 2 the judged quantities are the gateway's refusals inside the fault window, and a refused request never reaches the engine, so the GPU changes none of them.
It is in the path so the requests the gateway admits around the fault, and the recovery, are the real engine's, and so both phases share the cluster and the session of the other integration phases rather than adding one.

## The linger phase

### Design

- Arms: `tobe`, three replicas of `config/gateway-ha` with the overlay's `--shutdown-linger`, read from `config/gateway-ha/deployment-patch.yaml` by the runner; and `tobe0`, the same with `--shutdown-linger=0s`.
  The runner refuses a unit whose live Pods carry any other linger, and the restart event records the linger the Pods ran with.
- Unit: a fresh arm, its health gate, two clients for 150 s, `kubectl rollout restart` of the same image at 30 s, and a wait until every Pod the rollout replaced is gone.
  Both arms restart the same image in the same direction, so they differ in the linger alone.
  This replaces the Argo CD drill's version-to-version alternation, where the arm was tied to the direction of the change.
  The drill stays outside Argo CD because Argo CD's self-heal would undo a `rollout restart`.
- Clients, from a Pod in the cluster:
  - chat: 4 streams per second to the engine, `max_tokens` 512 with `ignore_eos`, so every stream runs to its length; deadline 210 s, longer than any stream.
  - probe: 50 requests per second to the gateway's own `/readyz` on the API port, with keep-alive, never resent; it reaches the stopping gateway's connection handling at a rate the engine could not serve.
- Order: 8 pairs, the order within each pair drawn from a seed (the run id's checksum unless `LINGER_SEED` is set) and written to `order.tsv` before the first unit.
- Baseline: one unit on `tobe` with no rollout, before the pairs.
  The runner reads it before any pair: if it failed a request, no pair is run and the phase is inconclusive.
- What the arms differ in: the linger flag as shipped.
  The gateway's stop deadline is the linger plus its 25 s drain, so the to-be arm also has 5 s more to finish streams.
  The verdict is about the flag, not about which of its two effects (closing connections first, a longer stop) removed a failure; the report keeps the chat and probe failures apart so the two can be read separately.

### Outcome and test

- A unit failed when any request of either client that ended at or after the restart, its send time plus its latency, did not complete.
  A stream sent before the restart and cut by the drain is therefore a failure of the unit, not a void.
- The unit, not the request, is the outcome, because the failures of one rollout come together: one closed pool of connections fails many requests at once.
- Test: the exact one-sided sign test on the discordant pairs (McNemar's exact test), because the order was randomized within pairs; alpha 0.05.
  An unpaired Fisher test would ignore the pairing the randomization made and could pass at 4 of 8 (p 0.038) where the paired test gives 1/16.
- With 8 pairs and no `tobe` unit failed, the test passes when only the control failed in at least 5 pairs (p 1/32); 4 is p 1/16.
- Power, if the control fails a unit with probability p and the linger arm never fails: p 0.5 gives 0.36, 0.7 gives 0.81, 0.85 gives 0.98, 0.95 gives 1.00.
- p on EKS is unknown before the run; the only earlier reading is one failed request in three pre-linger rolling restarts on kind at 100 per second, without the probe.
  The kind rehearsal estimates p on the stub only, is reported beside this page, and does not change the registered 8 pairs.
  An inconclusive result because the control rarely failed is a possible and acceptable outcome of this spend, and is reported as such.

### Verdict

In this order:
1. **INCONCLUSIVE** when the baseline failed a request or is missing, because a failure under a rollout could then be the engine's own.
2. **FAIL** when a scored `tobe` unit failed a request: the claim is that the linger leaves none.
3. **INCONCLUSIVE** when any unit is void, a missing one included.
4. **PASS** when the sign test gives p at or under 0.05.
5. **INCONCLUSIVE** otherwise: the control did not fail often enough for the test to tell the arms apart.

A unit is void when its health gate failed; a client's rows are incomplete or it was interrupted; the restart or old-Pods-gone event is missing or did not take effect, or any event did not; the Pods ran another linger than the arm's; a request failed before the restart; the restart came under 20 s after the clients started or the clients ended under 10 s after the old Pods were gone; or no probe request sent between the restart and the old Pods being gone reused a connection.
The last shows the idle-connection race was reachable, not that it was met: which Pod a reused connection led to is not recorded.

## The redis phase

### Design

- Arm: `tober`, three replicas of `config/gateway-ha` with the overlay's linger, Redis as the store, fail-closed, lease TTL 10 s, and the in-flight cap on tenant `eksint` only.
- Two tenants at once, 20 requests per second each, to the engine: `eksint` meets only the in-flight cap, and `eksint-rl` only the rate limit (a GPUQuotaPolicy with a rate no test reaches), so a fail-open in either gate cannot hide behind the other's refusal.
- Before any drill, `DEBUG SLEEP 0` must succeed (Redis runs with `--enable-debug-command local`), or no drill runs.
- Test D, per repetition: Redis replaced, its lease hold started by one request and waited out, both tenants checked served, a health gate, 90 s of load, Redis scaled to zero at 20 s and held down 10 s, then scaled back and stamped when it answers `PING`.
- Test F, per repetition: as D, 60 s of load, Redis frozen by `DEBUG SLEEP 8` at 20 s.
- 3 repetitions of each.

### Rules

Scored by `hack/gateway-ha/score.py`'s `score_drill` under the study's names (`rediskill`, `rediskillcap`, `redisfreeze`, `redisfreezecap`), so the windows, the 20-request minimum, the 0.9 refused share, the lease hold and the safety rules of the gateway HA registration's amendments 5 and 7 apply unchanged; the offered rate is this phase's 20 per second.
Amendment 7 ends each certainly-faulted window 1 s early, because a request sent just before Redis answers again can be decided after it does; makes any request in a fault window that was neither refused by the gate nor answered 200 (a 502, a timeout) keep the repetition from passing; and lets a baseline error no longer hide an admission while frozen.
- **FAIL** when any scored repetition admitted a request inside a fault window it observed, whatever its exposure, or a conclusive repetition did not recover inside its window.
- **INCONCLUSIVE** when any repetition was refused, its fault was not exercised, or a fault window held an unresolved request.
- **PASS** when every repetition of all four tests was exposed, safe and available.

## The client Pod, in all three gateway phases (ha, linger, redis)

The loadgens run in one client Pod that asks the scheduler for 250m of CPU and 256Mi, with no limit.
It once asked for a whole core, and on EKS that request is the likeliest reason the Pod was never placed: the hold-cap study's collector still held a core of one t3.large, and the run had no events to say otherwise.
The session now deletes the study's namespace, after archiving it, before any phase starts, but a smaller request is kept as well, because a request is a reservation and the loadgens use little.
A smaller request must not let the client set the pace, because a client that sends late puts fewer requests into a fault window and changes the result it measures.
So each phase reads its own loadgen rows (`hack/eks-integration/client_keeps_up.py`) before its verdict can stand:

- every run's send lag p99 (send minus scheduled time, over the requests sent) is at most 20 ms, the gateway HA registration's client lag bound;
- every step's achieved rate, its requests sent over the time they took to send, is at least 0.98 of its registered rate.

A phase whose client fails either rule fails, with its verdict void, whatever the judge said; the per-run figures are in `client-keepup.json` beside the verdict.
The kind rehearsal runs the client capped at 250m (`CLIENT_CPU_LIMIT`), the CPU the EKS Pod is guaranteed under contention, so a pass there is a lower bound on what the client can do with its request; the paid run sets no cap.

## What a result here can and cannot claim

If the linger phase passes, it supports: "On EKS, under long streams to vLLM on an A10G and a keep-alive client, 8 rollout restarts of three gateway replicas with the gateway's 5 s shutdown linger failed no request, while the paired rollouts without it failed requests in k of 8 (exact one-sided sign test p = x)."
That is a claim about the flag as shipped, which both closes kept-alive connections before the drain and gives the drain 5 s more.
It does not support a rate of failure per rollout without the linger, a claim about clients that resend their own requests, or a claim about streams longer than those run.

If the redis phase passes, it supports: "With the shared store fail-closed, Redis gone for 10 s or frozen for 8 s made both shared admission gates refuse every request in the fault window, and the cap kept refusing through the lease hold after Redis came back empty; the gateway served again within the observed recovery times (a range, not a bound)."
It does not support:
- Redis high availability: there is one Redis Pod, and the outage is the price of that.
  A Sentinel or replica failover is not run and not claimed; with asynchronous replication a promoted replica can lose leases while keeping the hold key, and the cap could then over-admit, so a failover needs a fence this code does not have.
- That a tenant's rate is held across data loss: the token bucket is rebuilt at its full burst after Redis returns empty, so a tenant can start up to one burst more than its rate allows right after the outage.
- A bound on recovery time: the recovery times are observed, not enforced.
- A network partition between one gateway and Redis, or a Redis outage longer than the lease while streams hold a cap that binds.
