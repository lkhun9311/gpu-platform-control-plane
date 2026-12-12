# Gateway HA on kind: three replicas sharing Redis against one replica, under load, Pod loss, rollouts and Redis faults

## What was asked

Does the to-be gateway profile (three replicas sharing admission through Redis) sustain more traffic and survive the loss of a Pod, a rollout and a Redis failure better than the as-is profile (one replica, in-process limits), and does it keep every tenant inside its limits while doing so?
The questions, arms, rules and thresholds were registered before any scored run in [the registration](../../docs/superpowers/specs/2026-12-12-gateway-ha-registration.md).

## Where this ran, and what that means

**This ran on kind, on one developer machine, with a CPU stub as the engine.**
It did not run on EKS, and no GPU, vLLM or real model took part.
The client, the gateways, Redis and the stub shared the machine's CPUs, in a kind cluster of one control-plane node and two workers.
So every figure below is the gateway's own capacity and failure behaviour on that machine, not the latency or throughput of a served model, and not what EKS would show.

## Setup

- **Arms:** **as-is**, one gateway replica with in-process limits and a `Recreate` rollout, as `config/gateway` ships; **to-be**, three replicas sharing the rate limit and the in-flight cap through one Redis Pod, fail-closed, with a rolling update, a 5 s `preStop` sleep and a disruption budget (`config/gateway-ha`); **control**, three replicas with in-process limits, used only in G and H to show those tests can fail; **direct**, the stub with no gateway, used only in A.
- **Engine:** the CPU stub in `cmd/benchharness`, with a fixed 20 ms to the first token.
- **Repetitions:** 3 of every test and arm, interleaved.
- **Runs:** the registered run, [gwha-run-2](../../hack/gateway-ha/runs/gwha-run-2/README.md), made every test; test D was inconclusive there and was rerun alone, after a harness fix, as [gwha-run-3d](../../hack/gateway-ha/runs/gwha-run-3d/README.md).
  The registration's amendment 3 records that change.
  Test D's figures below come from the rerun, and every other figure from the registered run, unchanged.
- **Code measured:** both runs used the loadgen and gateway as they were before `16851a3f`.
  That commit later split their step wait and lease watch into helpers to meet the lint bounds, with no intended change in behaviour, and left the scorer and the runner untouched.
  A review after both runs then changed the gateway and the loadgen in ways that do change behaviour, and neither run measured those changes.
  The gateway now refuses a replica whose lease TTL differs from the one recorded in Redis, keeps a tenant's lease set alive until its latest lease expires, ends a lease whose renewal reply comes after its deadline, checks Redis's persistence and eviction settings at start, and takes its in-flight key prefix from a flag.
  The loadgen now counts a stream complete only when its `data: [DONE]` line is followed by a blank line and nothing after it, so a stream cut inside that final event or one that sent more after it, both of which the runs' loadgen counted as complete, would now count as an error.
  The rows cannot tell whether any such stream occurred.

Every figure on this page was read from the scorer's output in those two directories.
The scorer was fixed after the review as well (the registration's amendment 4), and both runs were rescored with it from a `git archive` export of the archive plus the registered run's rows.
The new output is committed beside the old as `score-rescored.txt` and `score-rescored.json`; the rerun was rescored with the registered run's ramp named as the source of its drill eligibility.
No figure on this page changed, and no verdict label on this page changed.
In the registered run, four test D runs that were already "the fault was not exercised" changed their `pass` field from true to false.
Scored alone with the fixed scorer, the rerun's test D verdict reads inconclusive, for the eligibility reason given under D below.

## A. Throughput ramp: max sustained requests per second

A step meets the SLO when at most 0.1% of its requests fail and its TTFT p99 is at most 250 ms; max sustained RPS is the highest rate whose step and every lower step met it.

| Arm | Repetition 1 | Repetition 2 | Repetition 3 | First failing rate |
|---|---:|---:|---:|---|
| as-is | 3000 | 3000 | 3000 | 4000 in all three |
| to-be | 6000 | 8000 | 6000 | 8000, 10000, 8000 |
| direct | at least 16000 | at least 16000 | at least 16000 | none: censored at the top of the ladder |

Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

- The registered comparison reads **to-be better**: to-be's lowest, 6000, is above as-is's highest, 3000, and direct's lowest, 16000, is above to-be's, so the stub was not what limited the gateways.
  Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).
- **The direct arm is censored.** It met the SLO at the top rate of 16000 in every repetition, so its ceiling is not known; it says only that the stub sustained at least 16000.
  Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).
- **As-is broke by losing its process.** At 4000 per second each as-is ramp completed 0.3965 to 0.4747 of its requests, with timeouts and transport failures, and the kubelet recorded 2 restarts of the gateway Pod in each ramp, the last ended `OOMKilled`.
  In the samples, its CPU counter fell once per ramp, between 299.1 and 304.6 s after the ramp began, around the start of the 4000 step at 300 s.
  Sources: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt), and the ramp start in [ramp-asis-r1.meta.json](../../hack/gateway-ha/runs/gwha-run-2/runs/ramp-asis-r1.meta.json) and its r2 and r3 siblings.
- **To-be broke at its Redis calls.** In its first failing step, every failed request was a 503 `rate_limit_unavailable` or `inflight_unavailable`, the gateway's answer when a call to Redis fails; why the calls failed (Redis, the network or the gateways' CPU) was not measured.
  No to-be gateway Pod restarted during a ramp.
  Source: [gwha-run-2/score.json](../../hack/gateway-ha/runs/gwha-run-2/score.json), `tests.A_ramp.reps`.

## B. Pod kill under 100 requests per second

One gateway Pod was deleted with no grace period, 20 s into a 60 s load; 3,989 requests were scheduled from the kill to the end.

| Arm | Failed requests after the kill | Recovery time |
|---|---|---|
| as-is | 580, 610, 624 (mostly timeouts: 554, 577, 595) | 11, 11, 12 s |
| to-be | 0, 0, 0 | 0 s in all three |

Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).
The registered comparison reads **to-be better** on both.

## C. Rolling restart under 100 requests per second

`kubectl rollout restart` of the gateway, 15 s into a 90 s load; 8,500 requests were scheduled after the warm-up.

| Arm | Failed requests | Rollout complete after |
|---|---|---|
| as-is | 600, 651, 608 | 26.046, 26.522, 26.124 s |
| to-be | 0, 1, 0 | 48.273, 48.245, 48.692 s |

Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

The registered reading is **zero-downtime: no** for both arms, because it requires 0 failures in all three repetitions.
To-be's one failure, in repetition 2, was a transport failure.
The client makes one attempt per request, so 0 means no failed request, not none after retries.

**Why the one to-be request failed.**
It is row 3110 of `rolling-tobe-r2.jsonl`, one of the rows listed in `NOT-COMMITTED.sha256`.
It was sent about 16 s after `kubectl rollout restart` returned, while old Pods were being replaced, on a keep-alive connection the client had used before, and it read EOF 0.14 ms after the send without a byte of response.
That is a server closing an idle connection at the moment the client wrote a request onto it.
The gateway's drain did exactly that: `http.Server.Shutdown` closes every idle keep-alive connection at once, HTTP/1.1 gives a server no way to warn a client off one, and a client may not resend a POST by itself.
In gwha-run-2 this signature, a request on a reused connection failing with EOF and no response, appears in six runs.
Three are the as-is ramps, 2,501 to 3,606 times each, whose gateway was overloaded and OOM-killed twice in each.
The other two besides this one are runs where a gateway process was stopped, and there it is the first failure of the run, about 10 ms before the connection refusals began: as-is repetition 2's Recreate rollout, after 0.197 ms, and as-is pod-kill repetition 1, after 7.348 ms.
The other to-be runs sent 3,536,925 requests on reused connections with no gateway stopping, and none failed this way.
No gateway log or Pod termination time was captured during the run, so which Pod's drain closed the connection is inferred from the signature and its window, not observed.
The gateway now answers every request on an open connection with `Connection: close` for a linger after SIGTERM, so a client moves off a stopping Pod one request at a time before the drain closes what is left (`--shutdown-linger`, 5 s in `config/gateway-ha`).
`cmd/gateway/serve_linger_test.go` reproduces the EOF without the linger and pins the answer with it.
Whether a rollout then loses no request is what `PROFILE=ha` of `hack/argo-revert-drill.sh` measures, and this run did not.

## G and H. Limits across replicas, with the control failing as intended

Each request used a fresh connection, and each gateway replica's own counter showed it took part.

**G, rate limit** (600 per minute, burst 10, offered at 30 per second for 60 s):

| Arm | Admitted | Bound | Verdict |
|---|---|---|---|
| as-is | 609, 609, 609 | 609.67, 609.669, 609.669 | pass |
| to-be | 609, 609, 609 | 609.672, 609.67, 609.67 | pass |
| control | 1748, 1743, 1758 | 609.669, 609.671, 609.67 | **fail**, as intended: 2.867, 2.859 and 2.884 times the bound |

Each to-be replica took 555 to 646 of the tenant's 1,800 requests.
Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

**H, in-flight cap** (cap 20, offered at 40 per second for 60 s):

| Arm | Peak in flight at the stub | Completed | Verdict |
|---|---|---|---|
| as-is | 20, 20, 20 | 1146, 1142, 1146 | pass |
| to-be | 20, 20, 20 | 1146, 1146, 1146 | pass |
| control | 42, 42, 42 | 2375, 2373, 2370 | **fail**, as intended: three in-process counts of 20 |

Each to-be replica took 781 to 811 of the tenant's 2,400 requests.
Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

The control failing every repetition is what shows G and H can see over-admission; three replicas with in-process limits admitted nearly three times the rate limit and twice the cap.

## D. Redis crash under 100 requests per second (to-be only), with the rerun

Two tenants at once: one limited only by the rate limit, one only by the in-flight cap.

**The registered run did not exercise the fault.**
`SHUTDOWN NOSAVE` was followed by Redis answering again 0.488, 1.583 and 0.485 s after the stop began, so in repetitions 1 and 3 each tenant's fault window held 4 requests and the scorer called both runs "the fault was not exercised".
Test D was **inconclusive** there.
Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

**The rerun held Redis down for 10 s, and test D passed.**
Redis was scaled to zero replicas, held for 10 s, and scaled back, empty.

| Tenant | Redis gone | Requests sent while it was down | Completed while down | Last refusal after the stop | Failed of 6,990 to 6,991 after the stop |
|---|---|---|---|---|---|
| rate limit only | 11.231, 11.774, 11.818 s | 1044, 1043, 1044 | 0 | 13, 14, 15 s | 1277, 1311, 1412, all `rate_limit_unavailable` |

| Tenant | Requests sent while it was down | Completed while down | Requests in the hold after Redis returned empty (one lease TTL less 0.5 s, from the last failed `PING`) | Completed in the hold | Last refusal after the stop | Failed of 6,995 after the stop |
|---|---|---|---|---|---|---|
| in-flight cap only | 1045, 1043, 1043 | 0 | 914, 912, 912 | 0 | 23, 23, 24 s | 2209, 2278, 2330, all `inflight_unavailable` or `inflight_recovering` |

Source: [gwha-run-3d/score.txt](../../hack/gateway-ha/runs/gwha-run-3d/score.txt).

Every run was exposed, safe and available, so the registered verdict is **pass**.
Scored alone, the rerun calls D inconclusive for one reason: it has no ramp, so it cannot check that to-be's median max sustained RPS is at least 200; the registered run's ramp gives 6000.
The original scorer printed that reason beside a `"pass"` verdict; the fixed scorer makes the verdict itself inconclusive when scored alone, and **pass** when the registered run's ramp is named as the eligibility source ([gwha-run-3d/score-rescored.txt](../../hack/gateway-ha/runs/gwha-run-3d/score-rescored.txt)).

## E. Redis crash while the in-flight cap binds (to-be only)

Cap 20, offered at 40 per second for 90 s, streams of about 15 s against a 10 s lease, Redis stopped with `SHUTDOWN NOSAVE` at 30 s.

- The stub's peak concurrent requests was 20 in every repetition: the cap held across the restart.
- 16 streams in each repetition were sent before the stop and still running after Redis answered again, held only by lease renewal and reassertion.
- No stream was cut with `inflight_lease_lost`, and the stub served exactly what the client completed: 137, 138 and 138.

Verdict **pass**.
Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

## F. Redis frozen for 8 s under 100 requests per second (to-be only)

`DEBUG SLEEP 8` keeps Redis's data but answers nothing, standing in for a partition.

| Tenant | Window certainly frozen | Requests in it | Completed in it | Failed after the freeze began | Recovery time |
|---|---|---|---|---|---|
| rate limit only | 7.714, 7.704, 7.7 s | 771, 770, 770 | 0 | 944, 946, 948 | 10, 10, 10 s |
| in-flight cap only | 7.714, 7.704, 7.7 s | 772, 770, 770 | 0 | 959, 805, 1010 | 10, 9, 11 s |

Every refusal carried the gate's own code (`rate_limit_unavailable` or `inflight_unavailable`).
Verdict **pass**.
Source: [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).

## The trade-off

To-be removes the single process as the failure: a Pod kill cost it no request where as-is lost 580 to 624, and its ramp sustained 6000 to 8000 per second against as-is's 3000.
It adds Redis as one.
**During a Redis outage to-be refuses a tenant's requests, by design (fail-closed), for about the outage plus its recovery.**
In the rerun, Redis was gone for 11.231 to 11.818 s, and every request sent while it was down was refused.
The rate-limited tenant's last refusal came 13 to 15 s after the stop; the capped tenant's came 23 to 24 s after it, because after Redis returns empty the cap refuses new reservations for one lease TTL so that no forgotten lease is overrun.
Sources: [gwha-run-3d/score.txt](../../hack/gateway-ha/runs/gwha-run-3d/score.txt), [gwha-run-2/score.txt](../../hack/gateway-ha/runs/gwha-run-2/score.txt).
As-is has no Redis, so it has no such outage; it was not run in D, E or F.
A Redis that cannot fail this way would need Redis high availability, which this study did not build or measure.

## What is not claimed

- **Nothing about EKS, GPUs, vLLM or a real model.**
  The engine was a CPU stub, and the cluster was kind on one machine; the EKS hook (`GATEWAY_HA=yes`) has not been run.
- **No absolute capacity.**
  3000, 6000 and 8000 per second are this machine's figures with the client, the gateways, Redis and the stub sharing it; they rank the arms here and do not size a deployment.
- **Not the cause of either ceiling.**
  As-is's process was OOM-killed at 4000 per second; to-be's Redis calls failed at 8000 or 10000; why, in either case, was not measured.
- **Not zero-downtime rollouts.**
  To-be had one failed request in one of three rolling restarts, so the registered reading is no.
- **Not Redis high availability, a network partition, zone failure or the disruption budget.**
  There is one Redis Pod, F freezes Redis rather than partitioning it, kind has no zones, and no test evicts a Pod.
- **Not a pre-registered test D.**
  D's passing figures come from a rerun whose fault was changed after the registered run was scored; the thresholds and the scorer were not changed, and the registered run's inconclusive D stays on the record.
- **Not HoldCap**, which the shared store refuses.

## Raw record

The registered run: [gwha-run-2](../../hack/gateway-ha/runs/gwha-run-2/README.md), every small file the run wrote, with the 54 row files (3.3 GB) listed by sha256 in `NOT-COMMITTED.sha256`.
The test D rerun: [gwha-run-3d](../../hack/gateway-ha/runs/gwha-run-3d/README.md), everything the run wrote, its rows gzipped.
Each README says which harness commit produced the run and how to rescore it.
