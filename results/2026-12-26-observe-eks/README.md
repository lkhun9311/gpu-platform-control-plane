# One A10G held 7 requests a second for 15 minutes and did not hold 8, both directly and through the gateway

**Answer: 7 req/s held and 8 did not on the direct path and through the gateway, in both repetitions of one EKS session, and the observability timeline of the same engine was valid.**
The third registered cell, the OpenTelemetry collector fault, did not run because of a defect in the session script, so nothing here says what a collector outage costs.

## What was asked

The [registration](../../hack/eks-serve/observe-study/README.md) fixed three cells before any card was bought:

- **A, collector fault:** is a 90s collector outage seen by the gateway's own counters, and what does it cost the requests in flight?
- **B, timeline:** what do utilisation, power, framebuffer, KV usage, queue and TTFT do on one card while load changes?
- **C, capacity:** what is the highest grid rate that holds for 15 minutes, direct to the engine and through the gateway?

## Setup

- **Where:** EKS in ap-northeast-2, one g5.xlarge Spot instance (one A10G), 2026-12-26, tooling from `main` at `8b3a513d6`.
- **Engine:** one vLLM 0.27.1 replica serving `Qwen/Qwen2.5-3B-Instruct`, admission `Off`, one Pod for both cells with no restart.
- **Load:** 512 input and 128 output tokens per request, sent from a Pod on the CPU node.
- **A hold holds** when each of its three sub-windows has goodput of at least 0.99 and TTFT p99 of at most 2,000 ms, and the TTFT median does not climb.
  Goodput counts requests completed with TTFT within 2,000 ms over requests planned.
- **Order:** repetition 1 ran direct first at each rate, and repetition 2 ran the gateway first.
  Both paths replay the same arrivals at a rate within one repetition.

## Verdicts

| Cell | Registered criterion | Outcome |
|---|---|---|
| A | Control blocks clean, faults applied, requests answered, losses shown, recovery, usage recovered (gates A1 to A7) | **not measured**: the cell did not start |
| B | Every series in at least 95% of the expected ticks of every phase | held: at least 300 complete ticks in every 300s phase |
| B | No gap over 3s | held: the longest was 1.007s |
| B | Every value finite and in range, one device, every device sample attributed to the engine's Pod | held |
| B | No engine restart, no unsent planned request | held: 0 and 0 |
| C | Every search closed, on both paths and in both repetitions | held |
| C | Every overload and recovery cycle ran | held: 4 of 4 |
| C | No invalid hold (no unsent arrival, at most 1% of sends over 100 ms late) | held: 0 unsent and 0 late in 10 holds |

Cell B is **VALID** and cell C is **complete**.
The committed scorers give the same verdict files byte for byte from the archived rows.

## Sustained capacity

| Repetition | Rate | Path | Held | Goodput | Worst sub-window goodput | TTFT p50 ms | TTFT p99 ms |
|---|---:|---|---|---:|---:|---:|---:|
| 1 | 6 | direct | yes | 1.0000 | 1.0000 | 146.9 | 377.5 |
| 1 | 6 | gateway | yes | 1.0000 | 1.0000 | 147.9 | 382.6 |
| 1 | 7 | direct | yes | 1.0000 | 1.0000 | 163.8 | 524.6 |
| 1 | 7 | gateway | yes | 1.0000 | 1.0000 | 165.7 | 527.4 |
| 1 | 8 | direct | **no** | 0.7270 | 0.2333 | 442.5 | 7,495.0 |
| 1 | 8 | gateway | **no** | 0.7239 | 0.2243 | 453.8 | 7,561.4 |
| 2 | 7 | direct | yes | 1.0000 | 1.0000 | 160.9 | 423.0 |
| 2 | 7 | gateway | yes | 1.0000 | 1.0000 | 163.2 | 430.9 |
| 2 | 8 | direct | **no** | 0.9913 | 0.9847 | 219.4 | 1,956.0 |
| 2 | 8 | gateway | **no** | 0.9913 | 0.9851 | 223.2 | 1,934.2 |

Repetition 2 started at 7 req/s as registered, so 6 req/s has one repetition.

**The two failures at 8 req/s are not alike.**
In repetition 1 the first sub-window served under a quarter of its requests in time.
In repetition 2 the whole hold passed both bounds and only the first sub-window missed them, with p99 of 2,107.4 ms direct and 2,087.6 ms through the gateway.
The repetitions use different arrivals, so 8 req/s sits near the edge and its result depends on the trace.

At 1.5 times the held rate (10.5 req/s for 90s) goodput fell to between 0.096 and 0.182 and the queue reached 178 to 200 requests.
Every request was still answered, and all four cycles met the recovery rule in the window that starts 40s after the overload ended.

### Gateway against direct

The registration set no criterion for this difference, so it is **descriptive**.

| Repetition | Rate | Difference of p50 ms | Difference of p99 ms | Median difference of the same request ms |
|---|---:|---:|---:|---:|
| 1 | 6 | +0.95 | +5.09 | +1.66 |
| 1 | 7 | +1.96 | +2.72 | +1.68 |
| 1 | 8 | +11.29 | +66.41 | +5.06 |
| 2 | 7 | +2.26 | +7.92 | +2.42 |
| 2 | 8 | +3.85 | -21.82 | +2.30 |

Positive means slower through the gateway.
The overhead is not zero: the median was higher through the gateway in all five pairs and in both orders.
At the rates that held it was 1.0 to 2.3 ms of a 147 to 166 ms median.
It is below the resolution of this ladder, whose step is 1 req/s, so it did not move the bracket.
The last column was computed after the run from the archived rows and is not a registered endpoint.

## Timeline

| Order | Phase | Rate | GPU utilisation p50 | Power p50 W | KV usage p50 | Queue max | TTFT p50 ms | TTFT p99 ms |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| 1 | idle | 0 | 0% | 58.7 | 0.0% | 0 | - | - |
| 1 | steady | 3 | 93% | 188.6 | 1.1% | 1 | 103.0 | 208.1 |
| 1 | burst | 8 | 95% | 236.4 | 9.1% | 35 | 714.5 | 3,805.6 |
| 2 | idle | 0 | 0% | 58.9 | 0.0% | 0 | - | - |
| 2 | burst | 8 | 95% | 233.7 | 8.2% | 42 | 309.1 | 4,688.2 |
| 2 | steady | 3 | 93% | 188.7 | 1.0% | 1 | 103.2 | 213.1 |

- **Utilisation did not show the overload.**
  It read 93% at 3 req/s and 95% at 8 req/s, while TTFT p99 rose from 0.2s to 3.8s and 4.7s.
  The queue and TTFT separated the two loads.
- **Framebuffer did not move with load.**
  It stayed between 20,651 and 20,657 MiB, idle included.
- **Reserved against used:** the engine held the card for 1,801.5 GPU-seconds over the six phases, and the utilisation-weighted figure is 1,120.0.
  That ratio follows from the registered mix of phases and is not a property of a workload.

## The cell that did not run

The session ended with one failed check: "the NVIDIA device plugin could not be applied again".

To free the cluster for the fault cell the session deletes what Argo CD deployed, including the namespace `gpu-platform-control-plane-system`.
It then applied the device plugin, whose manifest names that same namespace, and the API server answered `namespaces "gpu-platform-control-plane-system" not found`.
The missing step is a namespace that survives the clearing.
Creating the old one again would not help, because the fault harness refuses a cluster that already has it.
The session now applies the plugin to `kube-system`, as the tenant boundary study already did.
The session's offline check had accepted any manifest there, and it now refuses one for the deleted namespace.
The fix has been checked offline only and has not run on EKS.

## What this does not show

- **One GPU, one model, one request shape.** Nothing here covers other cards, longer prompts or several replicas.
- **One session.** The two repetitions ran on one engine and are not independent sessions.
- **One trace per rate and repetition.** Both paths replayed it, so their agreement is not two independent results.
- **No finer number than the grid.** The answer is a bracket between 7 and 8 req/s, and not a capacity of the gateway alone.
- **No admission control.** Admission was `Off`, so the gateway only added its hop.
- **No split by tenant.** One engine served everything, and no device counter says whose request ran.
- **Nothing about a collector outage.** Cell A has no evidence from a card.

## Cost and teardown

These are estimates and not a bill:

| Item | Estimate | Basis |
|---|---:|---|
| One g5.xlarge Spot | $2.42 | 3.892 h (03:05:03 to 06:58:33 UTC) at $0.6211 an hour, the recorded quote of its zone |
| Cluster | $1.38 | 4.436 h (02:49:41 to 07:15:50 UTC, an upper bound) at the registration's $0.31 an hour |
| **Total** | **about $3.8** | registered: about $6.3 expected with all three cells |

NAT data was not recorded and is not in the total.
At 07:15:50 UTC every residue query was answered and none found a resource of this session.

## Raw record

[Session evidence](../../hack/eks-serve/observe-study/runs/eks-session-20261226T0249Z/README.md), with the command that scores it again.
