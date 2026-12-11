# Gateway HA, as-is against to-be: registration

Date: 2026-12-12. Study ID: `gateway-ha-2026-12-12`.
Status: registered before any measurement of this study has run, and amended once (amendment 1) after an unscored kind rehearsal and before any scored run.
Scorer: `hack/gateway-ha/score.py`, which holds every constant below and is checked against this page by `hack/gateway-ha/test_score.py`.
Runner: `hack/gateway-ha/rehearse-kind.sh` (kind, `TARGET=kind`, the default) and the same script with `TARGET=existing` (an existing cluster with CPU nodes only, used by `GATEWAY_HA=yes` in `hack/eks-gitops-session.sh`).

## Question

Does the to-be gateway profile (three replicas sharing admission through Redis) sustain more traffic and survive the loss of a Pod, a rollout and a Redis failure better than the as-is profile (one replica, in-process limits), and does it keep every tenant inside its limits while doing so?
Every answer is a number with a rule registered here, or the word inconclusive with the reason.

## What this measures and what it does not

The engine is the CPU stub in `cmd/benchharness` (`stub://profile?...`), with a fixed time to first token and a fixed gap between tokens.
So what changes between arms is the gateway, its Service and Redis, never the engine.
**None of these numbers says anything about GPU throughput, vLLM, or latency a user of a real model would see.**
They are the gateway's own capacity and failure behaviour on the stated hardware, which for kind is one developer machine shared by the client, the gateway, Redis and the stub.

## Arms

| Arm | Replicas | Rate limit and in-flight cap | Rollout | Disruption budget, spread | Used in |
|---|---:|---|---|---|---|
| **as-is** | 1 | in process (`--rate-limit-store=memory`) | `Recreate`, as `config/gateway` ships | none | every test |
| **to-be** | 3 | Redis (`--rate-limit-store=redis`, `--rate-limit-redis-failure-policy=closed`) | `RollingUpdate`, surge 1, unavailable 0, `preStop` sleep 5 s | PDB `minAvailable: 2`, topology spread by node | every test |
| **control** | 3 | in process | as as-is | none | correctness tests G and H only |
| **direct** | – | none (the stub's Service, no gateway) | – | – | ramp A only |

The to-be profile is `config/gateway-ha/`, an overlay of `config/gateway/`.
Both gateway arms run with the same CPU limit per Pod as `config/gateway/deployment.yaml` (500m) and the same flags otherwise.
The control arm exists to show that tests G and H can fail: three replicas on the in-process store are expected to over-admit, and a test that the control passes is a test that cannot see over-admission.
The direct arm exists to show the stub is not what limits the ramp.

### The in-flight cap was implemented for this study

The owner's decision (option b) is three replicas with Redis atomic admission, request-id reservations, a lease TTL and fail-closed behaviour.
Before this change the Redis store shared only the token bucket, which limits how fast a tenant starts requests but not how many it has running.
This change adds the smallest version of the reserved admission (`internal/gateway/inflight.go`, flags `--tenant-max-inflight` and `--tenant-inflight-lease-ttl`):

- A tenant may have at most N requests being served at once, N from `--tenant-max-inflight` (`tenant=N` pairs, `*=N` for every other tenant); the cap is a flag because a CRD field would need generated manifests this study does not regenerate.
- The memory store counts in the process.
- The Redis store keeps one sorted set per tenant; each admitted request adds a member named by an id the gateway mints (never the caller's `X-Request-Id`), scored by its lease expiry on Redis's clock, in one Lua script that counts and adds atomically.
- The holder renews every third of the TTL and stops its own request, closing the stream with `inflight_lease_lost`, one call timeout before Redis could expire the lease; the deadline is measured from before the call, so the holder always stops first.
- A Redis that lost its data (a hold key that never expires is missing) refuses new reservations for one TTL with `503 inflight_recovering`; within that TTL every live holder re-asserts its lease or stops.
- No local fallback: Redis unreachable is `503 inflight_unavailable`, and the cap on the Redis store requires `--rate-limit-redis-failure-policy=closed`.
- HoldCap admission is refused by the shared store (as before, `single_gateway_required`), so these results say nothing about HoldCap, and HoldCap results say nothing about this profile.

Lease leader election (one active gateway) was ranked lower by the owner because a deposed leader still serving needs fencing; it is not an arm here.

## Registered settings

These are choices made before any run, not measurements.

| Setting | Value |
|---|---|
| Throughput stub profile | `stub://profile?tokens=8&ttft-ms=20&itl-ms=5`, 2 replicas (Service `stub`) |
| Cap stub profile | `stub://profile?tokens=50&ttft-ms=20&itl-ms=20`, 1 replica (Service `stubcap`) |
| Tenants | `tenant-load` (no binding limit), `tenant-rl` (600 requests per minute, burst 10), `tenant-cap` (in-flight cap 20) |
| In-flight caps | `tenant-cap=20,*=100000` on every gateway arm |
| Lease TTL | 10 s (the default) |
| Redis | one Pod, `redis:7.4.7-alpine` pinned by digest, no persistence |
| Ramp rates | 50, 100, 200, 400, 800, 1200, 1600, 2000, 2500, 3000, 4000, 5000, 6000, 8000 requests per second (amendment 1) |
| Ramp step | 30 s, of which the first 5 s are warm-up and not scored |
| Ramp early stop | after a step that completed under 50% of its requests, or whose scored rows break the SLO or the client lag bound (amendment 1) |
| Steady drill rate | 100 requests per second, `tenant-load` |
| SLO for a ramp step | error rate at most 0.1% and TTFT p99 at most 250 ms |
| Client | the loadgen in one in-cluster Pod, keep-alive pool, no retries, no connection cap |
| Repetitions | 3 of every test and arm, interleaved, the arm order alternating by repetition |

TTFT is the time from the client's send to the first content frame, which includes the stub's fixed 20 ms.
The 250 ms bound is a registered setting chosen as an order of magnitude above the stub's TTFT; it is not derived from any measurement.

Every drill event (a kill, a restart, a Redis stop or answer, a freeze) is stamped before and after its action by the loadgen binary reading its clock in the client Pod, so events and rows are read off one clock.
Resource samples are taken by the runner on its own host and placed on that clock by an offset measured at the start of each ramp.
On EKS the study runs on two CPU workers of the cluster's default type (t3.large), with no GPU node.

## Pre-run amendment 1 (2026-12-12): a ladder that can find a ceiling

Made after one kind rehearsal (`REPS=1`, commit `99e4430e`) and before any scored run.
The rehearsal is not evidence for any result of this study; it is the reason for this change.

- **Why.** In the rehearsal every arm, direct included, met the SLO at the old top rate of 1500 per second, so test A was censored in every arm and could compare nothing.
  The rehearsal's as-is gateway used about 0.40 cores at 1500 per second, under its 500m limit, so no arm was near a ceiling the old ladder could reach.
- **Ladder.** The rates above replace 50, 100, 200, 300, 400, 600, 800, 1000, 1200, 1500.
  Above 2000 they rise by a quarter to a third per step, so a ceiling is found to within that ratio.
- **Stop rule.** The loadgen now stops a ramp after the first step whose scored rows (after the warm-up) break the SLO or the client lag bound, reading them exactly as the scorer does.
  Max sustained RPS never depends on a step above the first failing one, so stopping there changes no figure and saves the time of every step above it.
  A ramp that stopped while its last step met the SLO and was valid is inconclusive, as before.
- **One client Pod is kept.** On the development machine, outside kind, the loadgen pinned to one core sent 2000 to 8000 requests per second to a local stub with a client lag p99 of 1.05 to 1.22 ms, and to 12000 per second on four cores at 1.07 ms.
  That is measured on the host and not in the cluster, so the lag bound remains the check: a step whose client lag p99 exceeds 20 ms is invalid and stops the ramp, and the repetition is then inconclusive rather than a ceiling.
- Every other setting, rule and threshold is unchanged.

## Tests, metrics and rules

"Error" below is any scheduled request that did not complete: a non-200, a timeout, a transport failure, a stream without `data: [DONE]`, or one with an error frame.

### A. Throughput ramp (as-is, to-be, direct)

Per step, from the rows scheduled after the step's warm-up:

- requests scheduled, completed, error rate, and errors by outcome and gateway code;
- TTFT, time to response headers (TTFB) and total latency at p50, p95 and p99 (nearest-rank, over the completed requests);
- client lag at p99 (send minus schedule);
- per gateway Pod: CPU in cores (process CPU seconds between the first and last sample inside the step, over the time between them) and resident memory (the last sample), sampled every 5 s from the Pod's `/metrics`.

A step is **valid** when it scheduled at least 1,000 scored requests, none were left unsent, and the client lag p99 was at most 20 ms.
A step **meets the SLO** when its error rate is at most 0.1% and its TTFT p99 is at most 250 ms.

**Max sustained RPS** of one repetition is the highest rate whose step and every lower step met the SLO.
If every step met it, the result is "at least" the top rate (censored).
If a step at or below the first failing step is invalid, the repetition is inconclusive.

**Comparison rule.**
With at least 2 conclusive repetitions per arm: to-be sustains more if its lowest repetition is above as-is's highest; as-is sustains more if the reverse; otherwise no separable difference.
Fewer than 2 conclusive repetitions in either arm makes the comparison inconclusive.
**Engine bound:** if direct's lowest max sustained RPS is not above an arm's highest, that arm's figure is reported as engine-bound and the comparison is inconclusive.
Gateway-added TTFT p99 per step is reported as the arm's p99 minus direct's at the same rate and repetition, as a description only (a difference of percentiles, not a percentile of differences).
CPU and memory are reported, not judged; a step in which a Pod's CPU counter went down (a restart) has no resource figure.

### B. Pod kill under steady load (as-is, to-be)

100 rps for 60 s; at 20 s one gateway Pod is deleted with no grace period.

- **Failed requests:** errors among requests scheduled from the kill to the end, by outcome and code.
- **Recovery time:** from the kill to the end of the last 1-s bin, by scheduled time, holding an error; 0 when there is none.
  An error in the final 5 s means not recovered in the window.
- **Baseline:** errors scheduled between 5 s and the kill must be 0, or the repetition is inconclusive.

**Comparison rule:** to-be loses fewer if its largest failed count is below as-is's smallest; the same rule for recovery time.
The drills run at 100 rps; if an arm's median max sustained RPS (test A) is below 200, its drills (B to F) are inconclusive, because the arm would be near overload before anything is broken.

### C. Rolling restart under steady load (as-is, to-be)

100 rps for 90 s; at 15 s `kubectl rollout restart` of the gateway.

- **Zero-downtime:** yes for an arm only if all 3 repetitions have 0 errors among the requests scheduled after the 5-s warm-up; otherwise no, with the counts.
- The rollout must report complete before 75 s, or the repetition is inconclusive.

### D. Redis crash under steady load (to-be)

100 rps for 90 s; at 20 s Redis is stopped with `SHUTDOWN NOSAVE`, and its container restarts empty.

- **Refusals:** 503s with `rate_limit_unavailable`, `inflight_unavailable` or `inflight_recovering`, counted separately from other errors.
- **Fail-closed:** completed requests sent between the stop and Redis answering again must be 0.
- **No over-admission after data loss:** completed requests sent between Redis answering again (the stamp after the first successful `PING`) and the end of the hold must be 0, the hold's end taken as the stamp before the last failed `PING` plus one lease TTL less 0.5 s.
  Before each Redis test the Redis Pod is replaced and the run waits out one hold, so a container's restart back-off from an earlier repetition cannot lengthen this one's outage.
- **Recovery time:** as in B, from the stop.
- **Baseline:** as in B.

Any of the first three rules failing in any repetition is a fail.

### E. Redis crash while the in-flight cap binds (to-be)

`tenant-cap` (cap 20) at 40 rps for 90 s to the cap stub, whose responses last about a second, so demand is about twice the cap; Redis is stopped as in D at 30 s.

- **No over-admission:** the cap stub's peak concurrent requests over the run must be at most 20.

### F. Redis unresponsive under steady load (to-be)

100 rps for 60 s; at 20 s Redis is frozen for 8 s with `DEBUG SLEEP 8`, which keeps its data.
This stands in for a partition: a frozen Redis answers nothing, as an unreachable one does.
It is not a network partition, and none is produced.

- **Fail-closed:** completed requests sent while Redis was certainly frozen must be 0.
  `DEBUG SLEEP` returns when the sleep ends, so the freeze certainly covered from the stamp after it returned less 8 s, plus 0.2 s for the clocks of two nodes, to the stamp before it was sent plus 8 s.
  A window shorter than 5 s makes the repetition inconclusive.
- **Refusals** and **recovery time** as in D.

### G. Global rate-limit correctness (as-is, to-be, control)

`tenant-rl` (600 per minute, burst 10) at 30 rps for 60 s to the cap stub, whose single replica makes its served count the gateway's admitted count.

- **Admitted:** the stub's served count, cross-checked against the client's completed count (they must agree within 1, or the repetition is inconclusive).
- **Bound:** burst plus rate times the span from the first to the last send.
- **Pass** when admitted is at most the bound rounded down, plus 1.
- The control must fail in every repetition, or test G is inconclusive.

### H. In-flight cap correctness (as-is, to-be, control)

`tenant-cap` (cap 20) at 40 rps for 60 s to the cap stub.

- **Pass** when the cap stub's peak concurrent requests is at most 20.
- The cap must have been reached: a peak below 18 in a gateway arm makes that repetition inconclusive.
- The control must exceed 20 in every repetition, or test H is inconclusive.

## Inconclusive, in general

The scorer refuses, and says why, when: a registered run is missing; its rows, metadata, events or samples are missing or malformed; a run was interrupted; the number of rows differs from the number scheduled; an event stamp is missing; the run directory records uncommitted changes under `cmd/`, `internal/`, `experiments/`, `config/` or `hack/gateway-ha/`; or fewer than the registered 3 repetitions ran (a rehearsal with fewer is scored but every comparison is reported as inconclusive).

## What a result here cannot claim

- Anything about GPUs, real engines, or token throughput.
- Redis high availability: there is one Redis Pod, and test D measures exactly what its loss costs.
- A network partition between a gateway and Redis (test F freezes Redis instead).
- The PDB's effect: no test evicts Pods; the PDB is part of the profile and is not exercised.
- Zone failure: kind has no zones, and the EKS hook runs on whatever CPU nodes the cluster has.
- HoldCap or any admission mode other than off, which the shared store refuses.
