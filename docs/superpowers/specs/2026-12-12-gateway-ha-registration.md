# Gateway HA, as-is against to-be: registration

Date: 2026-12-12. Study ID: `gateway-ha-2026-12-12`.
Status: registered before any measurement of this study has run, and amended twice (amendments 1 and 2), each after an unscored kind rehearsal and before any scored run.
The registered run, three repetitions of every test on kind (`hack/gateway-ha/runs/gwha-run-2`), ran on 2026-12-11 and 2026-12-12 and was scored; test D was inconclusive there because its fault was not exercised.
Amendment 3, made after that run was scored, changed how test D stops Redis, and test D alone was rerun on kind (`hack/gateway-ha/runs/gwha-run-3d`).
Amendment 4, made after a review of the scorer, fixed five places where the scorer did not apply this page's rules, and both runs were rescored; no verdict label of a published result and no figure changed.
The EKS run (`GATEWAY_HA=yes`) has not been made.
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
| Long-stream stub profile | `stub://profile?tokens=60&ttft-ms=20&itl-ms=250`, about 15 s a stream, 1 replica (Service `stublong`, test E, amendment 2) |
| Tenants | `tenant-load` (no binding limit), `tenant-rl` (600 requests per minute, burst 10), `tenant-cap` (in-flight cap 20, no rate limit), `tenant-grl` (a rate limit that never binds, no cap) and `tenant-gcap` (a cap that never binds, no rate limit) (amendment 2) |
| In-flight caps | `tenant-load=100000,tenant-gcap=100000,tenant-cap=20` on every gateway arm, no `*` entry (amendment 2) |
| Lease TTL | 10 s (the default) |
| Redis | one Pod, `redis:7.4.7-alpine` pinned by digest, no persistence |
| Ramp rates | 50, 100, 200, 400, 800, 1200, 1600, 2000, 2500, 3000, 4000, 5000, 6000, 8000, 10000, 12000, 16000 requests per second (amendments 1 and 2) |
| Ramp step | 30 s, of which the first 5 s are warm-up and not scored |
| Ramp early stop | after a step that completed under 50% of its requests, or whose scored rows break the SLO or the client lag bound (amendment 1) |
| Steady drill rate | 100 requests per second, `tenant-load` in B and C, `tenant-grl` and `tenant-gcap` together in D and F |
| SLO for a ramp step | error rate at most 0.1% and TTFT p99 at most 250 ms |
| Client | the loadgen in one in-cluster Pod requesting 2 CPUs on kind and 1 on EKS (amendment 2), keep-alive pool except where a test opens a fresh connection per request, no retries (enforced, amendment 2), no connection cap |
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

## Pre-run amendment 2 (2026-12-12): a higher ladder, a health gate, and rules that a broken gateway cannot pass

Made after the first `REPS=3` kind run (commit `30acd8f9`) and an independent review of that run and its code, and before any scored run.
That run is treated as a second rehearsal, not as a scored run, and none of its figures is a result of this study.
Each change below gives its reason; the numbers quoted from that run were re-derived from its rows for this page.

**Test A, the ladder and the comparison.**

- *Why the ladder rises again.* To-be's max sustained RPS was 6000, 8000 and 8000, censored at the top rate in two repetitions, and direct was censored at 8000 in all three.
  The rates above add 10000, 12000 and 16000; the stop rule of amendment 1 ends each ramp at its own first failing step, so only arms that pass 8000 spend the extra steps.
- *Why the comparison changes.* The old rule read a censored figure as a number, so direct's "at least 8000" equal to to-be's "at least 8000" was reported as engine-bound, which nothing observed.
  A censored repetition is now an interval, "at least the top rate", and the rule below says when it can decide and what it cannot; an engine bound is reported only when direct found a ceiling not above an arm's.
- *Why the client asks for two CPUs.* On the development machine, outside kind, the loadgen pinned to one core sent 10000, 12000 and 16000 requests per second at a client lag p99 of 8.22, 4.19 and 7.62 ms, and on two cores at 3.49, 1.37 and 3.08 ms, against a local stub with every request completed.
  The client Pod therefore requests 2 CPUs on kind; it has no CPU limit, and the 20 ms lag bound remains the check in the cluster.
  On EKS, whose t3.large workers have two vCPUs each, it requests 1, and a ramp the client cannot drive is invalid there rather than a ceiling.
- *Why restarts are found before the step is cut.* In all three as-is ramps the gateway's CPU counter fell (80.59 to 2.10, 80.93 to 2.16 and 83.82 to 1.21 CPU seconds), so its process was replaced under the ramp.
  The old scorer looked for a fall only among the samples inside a step's scored window, so a fall whose earlier sample lay in the warm-up was invisible and the new process's figures were reported as the step's.
  Falls are now found on the whole series first; a Pod with one anywhere in a step has no resource figure for it, and each fall is reported with the ramp.
  Before and after each gateway ramp the runner also saves each container's previous log, which exists only after a restart.

**A health gate before every run.**

- *Why.* In two of the three as-is pod-kill runs every request in the baseline failed (1508 of 1508), with dial timeouts to the gateway's Service, until the kill replaced the Pod.
  Those runs began straight after an as-is ramp that broke at 4000 per second, so they measured the gateway not yet recovered from it, not the pod kill.
  That run recorded no container state, so whether the gateway was OOM-killed cannot be established from it.
- *The gate.* Before every run the runner requires the expected number of Pods behind the run's target, every one Ready and none waiting or terminating; the same number of ready endpoints in the target Service's EndpointSlices before and after a probe; the same Pods with the same restart counts before and after it; and the probe, 20 requests per second for 5 s on a fresh connection per request, to complete every request.
  It tries up to 30 times, about 5 minutes, and records each attempt and each Pod's uid, container, restart count and last termination reason and exit code in `runs/<run>.gate.json`.
  A run whose gate did not pass is not made, and the scorer refuses it, and a run with no gate record, with the gate's reason.
  After each run the same Pod record is written to `runs/<run>.pods-after.json`, and the scorer reports each gateway Pod's restarts during each ramp and the reason it last ended, as a description, not a judgement.

**The client's oracle.**

- *No retries, enforced.* Go's HTTP transport may resend a request on a new connection when its write to a reused one failed before any byte left, provided it can rewind the body; the loadgen's body could be rewound.
  The loadgen now removes the rewind, so such a request fails, and it records the connection attempts each request made.
  A completed row therefore means one request on one connection, which test C's zero-downtime reading depends on.
- *Timeouts.* A dial that timed out was counted as a transport failure or a timeout depending on which deadline was nearer: as-is rolling restarts had 599, 576 and 584 dial timeouts, of which only 275, 281 and 259 were counted as timeouts.
  Every network timeout now counts as a timeout, and each failure records where it stopped (dial, request, body or the loadgen's own cancel).
  Totals of failed requests are unchanged by this; only their breakdown by outcome is.
- *Error frames.* A stream succeeded when no error frame carried a message, so an error frame with an empty message followed by `[DONE]` read as a success.
  A stream now succeeds only when it ended with `[DONE]`, carried at least one content frame, and had no error frame and no frame that is not JSON; the row records its frame and malformed-frame counts.

**Each admission gate is tested on its own.**

- *Why.* The gateway decides the rate limit before the in-flight cap, and the old tenant of tests D and F had both, so with Redis down the rate limit refused every request (all 770, 771 and 771 requests in F's frozen windows got `rate_limit_unavailable`) and the cap's fail-closed path was never reached.
- *The tenants.* `tenant-grl` has a rate limit that never binds and no cap; `tenant-gcap` has a cap that never binds and no rate limit; `tenant-load`, the ramp's tenant, keeps both.
  Tests D and F run two loads at once on the same fault: one as `tenant-grl`, which only the rate limit can refuse, and one as `tenant-gcap`, which only the cap can refuse.
  The in-flight caps no longer have a `*` entry, so a tenant without one is uncapped.

**Test E exercises renewal and reassertion.**

- *Why.* The cap stub's responses last about a second, and in every repetition the last stream sent before the Redis stop ended before Redis answered again, so no stream held a slot across the outage and renewal, reassertion and lease-loss cancellation were never needed.
- *The change.* E now uses a stub whose streams last about 15 s, longer than the 10 s lease, so a stream admitted before the stop holds its slot after Redis returns empty only through renewal and reassertion.
  E requires at least one completed stream sent before the stop and still running after Redis answered again.
  The gateway's own tests make each mechanism fail its own test when it is removed: renewal, the reassertion of a lease Redis forgot, and the ending of a stream whose lease was lost.

**Replica participation in tests G and H.**

- *Why.* The client reused connections through one Service, and no row named the replica that served it, so a per-replica limiter would pass if the traffic reached one replica, and nothing showed it reached all.
- *The change.* G and H now open a fresh connection for every request, and the runner reads each gateway replica's own request counter for the test's tenant before and after the run.
  A repetition counts only when the arm's expected number of replicas each took at least 10% of the tenant's requests.

**Safety, exposure and availability are separate findings.**

- *Why.* The old rules checked only that nothing was over-admitted, so a gateway that answered every request after a fault with an unrelated 503 forever passed D and F, and one that served nothing passed E, G and H.
  The stub's counters were also read without checking they had been reset, and E and H's own test fixtures had client and stub counts that disagreed.
- *The change.* Each repetition of D to H reports safety (nothing over-admitted), exposure (the fault or limit was met by the gate under test) and availability (the gateway served again, as the test defines below).
  A repetition passes only when it was exposed, safe and available; one not exposed is inconclusive, because a fault no gate met proves nothing.
  The stub's counters must read zero just before each run, and its counts are taken as the difference.

**A token-bucket envelope for test G.**

- *Why.* The whole-run bound admits a gateway that spends a minute's allowance in its first seconds and refuses everything after.
- *The change.* G also requires that no run of consecutive admissions exceeds the bucket over the span it could have been admitted in, as the rule below states.

**Drills must surround their faults.**

- *Why.* The scorer checked each run's rows against its own metadata, not against the registered length, so a short run whose fault came after its load ended would have reported zero errors; and the runner did not check that a fault took effect.
- *The change.* Each drill's load must run its registered length; its first event must come at least 10 s after the start, with at least 20 s of load after it, and every event must end before the final 5 s.
  The events must be in their order, and no two rows may share a scheduled slot.
  Each event records whether its action took effect: a Pod delete that succeeded and whose Pod, by uid, is then gone; a Redis stop after which at least one `PING` failed; a `DEBUG SLEEP` that answered `OK`; and the scorer refuses a drill whose action is not known to have taken effect.

Every other setting, rule and threshold is unchanged.

## Post-run amendment 3 (2026-12-12): test D holds Redis down for 10 s, and D alone was rerun

Made after the registered run (`gwha-run-2`, harness commit `488328d3` before the branch was rebased) was scored.
Unlike amendments 1 and 2, this one comes after a scored result and changes how one test's fault is produced; it changes no threshold, rule or scorer constant.

- **What happened.** Test D stopped Redis with `SHUTDOWN NOSAVE`, and its container restarted at once.
  From the stamp before the stop to the stamp after the first successful `PING`, Redis was gone for 0.488, 1.583 and 0.485 s in repetitions 1 to 3.
  In repetitions 1 and 3 each load's fault window held 4 requests, under the 20 the exposure rule needs, so the scorer reported those four runs as "the fault was not exercised" and test D as inconclusive.
  Repetition 2's window held 108 requests per load, all refused by the gate under test, and it passed.
- **What was changed.** Test D now holds Redis down by scaling its Deployment to zero, waiting for the Pod to be deleted, holding for 10 s, and scaling it back to one; Redis comes back empty, as before, because it keeps no data.
  The stop is proven to have taken effect by the Pod's deletion rather than by a failed `PING`, because with no Pod each `PING` through `kubectl exec` waited up to a minute for one to start, and that wait once stretched a 10 s hold to 70 s.
  Each `PING` after the scale-up now gives up after one second, and the stamp of Redis answering again is unchanged in meaning.
  The changes are in `hack/gateway-ha/rehearse-kind.sh` only (`REDIS_DOWN_S` and `redis_down_for`), plus a switch, `ONLY=rediskill`, that runs test D alone.
  Test E still stops Redis with `SHUTDOWN NOSAVE`; its exposure rule needs a stream that spans the restart, not a long outage, and it was exposed in every repetition.
- **What was rerun.** Test D alone, three repetitions on the to-be arm, on a new kind cluster (`gwha-run-3d`, harness commit `6a61e8bd` before the rebase).
  The scorer, the gateway and the loadgen are the same as in the registered run; only the runner differs.
- **What is reported.** Test D's figures come from `gwha-run-3d`.
  Every other test's figures come from `gwha-run-2`, unchanged; the rerun made no other test.
  Scored alone, the rerun cannot meet the rule that a drill counts only when its arm's median max sustained RPS is at least 200, because it has no ramp, so its scorer lists test D among the inconclusive for that reason.
  The rule is read from the registered run instead, where to-be's median was 6000.
  The registered run's test D is kept on the record as inconclusive, beside the rerun.

## Post-run amendment 4 (2026-12-12): the scorer applies five rules it had not, and both runs are rescored

Made after both runs were scored, following a review of the scorer.
It changes no threshold and no constant.
Three of the changes make the scorer do what this page already said; the other two state what the page had left open, how a test B comparison treats a repetition that did not recover and where a rerun of drills alone takes its eligibility from.

- **Drill eligibility reaches every drill verdict.**
  The page says an arm whose median max sustained RPS is under 200 has its drills (B to F) inconclusive.
  The scorer only added a line to the list of inconclusive results, for B, C, D and F, and left the verdicts as they were, so `gwha-run-3d`'s `score.json` read test D `"pass"` beside a line calling test D inconclusive.
  It now makes test B's comparisons, test C's zero-downtime verdict and the D, E and F verdicts inconclusive for such an arm, and lists E as well.
- **A rerun names the ramp that decides its eligibility.**
  A run of drills alone has no ramp, so scored alone its drills are now inconclusive, without contradiction.
  The scorer takes `--ramp-score <score.json>` to read the medians from another scored run of this study, and records the source in its output.
  It refuses a source whose ramp was not scored with 3 conclusive repetitions per arm, and one with any finding about the whole run, such as uncommitted code; a finding about one drill or limit test does not void the ramp.
  For `gwha-run-3d` that source is `gwha-run-2`, as amendment 3 said in words.
- **An unexposed repetition is not a pass.**
  The page says a repetition passes only when it was exposed, safe and available; the scorer's `pass` field had left exposure out, though such a repetition was already listed as inconclusive and could not make a verdict pass.
- **A test B repetition not recovered in the window makes both comparisons inconclusive** and is listed among the inconclusive results, so it reaches the exit status.
  Such a repetition has no recovery time and a failed count cut short by the window, and ranking the arms on the repetitions that did recover would compare them on their better runs.
- **Replica participation needs complete counter snapshots.**
  The before and after snapshots must hold the same replicas, as many as the arm runs, each with its request counter, or the repetition is refused.
  A replica whose scrape failed had been left out of the snapshot, and one missing only from before would have counted its whole life as the run's.

Rescored from a `git archive` export of both run directories, with the rows checked against their sums:

- `gwha-run-2`: four test D runs (`rediskill-tobe-r1`, `rediskill-tobe-r3`, `rediskillcap-tobe-r1`, `rediskillcap-tobe-r3`) changed `"pass": true` to `"pass": false`; each was already "the fault was not exercised".
  No verdict label changed, and test D is still inconclusive.
- `gwha-run-3d`, with `--ramp-score` naming `gwha-run-2`'s rescored output: test D's verdict is `"pass"`, as published, and the six eligibility lines for B, C, D and F are gone.
  Scored alone, its test D verdict changes from `"pass"` to `"inconclusive"`, for the eligibility reason amendment 3 described.
- No figure changed in either run.

The new output is committed beside the old as `score-rescored.txt` and `score-rescored.json`, and the old output is kept.

## Pre-run amendment 5 (2026-12-12): a gateway that fails open fails D and F, and safety counts admitted requests

Written after both runs were scored and before any run of the current code.
A review found two ways the scorer could miss a gate that let requests through while Redis was gone.
- Safety counted completed requests in the fault window, so a stream admitted while Redis was gone and cut later did not count.
  Safety now counts every request the gateway answered 200 inside the window, completed or not.
- Exposure is the share of the window's requests the gate refused, so a gate that failed open for much of the window lowered its own exposure and made the repetition inconclusive, which D and F's aggregation then left out.
  A repetition whose fault window held at least 20 requests and admitted any of them is now a safety violation whatever its exposure, and one such repetition fails D or F.
  The windows come from the harness's own record of the fault (failed `PING`s, the freeze's own call), not from the gateway's answers, so a gate that failed open still has its fault observed.
Both changes can only turn a pass or an inconclusive into a fail.
`test_score.py` holds a fixture for each change and each was seen to fail with the change reverted.

## Post-run amendment 6 (2026-12-12): the archived runs predate the shutdown linger, and the runner would have dropped it

Both archived runs were made at commit `488328d3`, before `--shutdown-linger` was added to `config/gateway-ha` (`368982e4`).
So test C's to-be result, failures in one of three rolling restarts, is a result for the gateway without the linger.
The runner sets the gateway's arguments by replacing the overlay's whole list, so any later run would have dropped the linger too, and measured the old gateway again under the new name.
The runner now reads the linger from the overlay and adds it.
The EKS integration runner does the same and refuses an arm whose live Pods carry any other linger.
The linger's own effect is measured by a separate registered phase, `docs/superpowers/specs/2026-12-12-eks-gateway-linger-redis-registration.md`.

## Pre-run amendment 7 (2026-12-12): fault windows end before Redis answers, unresolved requests cannot pass, and a baseline error cannot hide a freeze admission

Written before any run of the current code, after a second review of the scorer.
- A row's time is when the client sent it, and the gateway reaches Redis a little later, so a request sent just before Redis answers again can get a valid answer and a 200.
  The down window of test D and the frozen window of test F now end 1 s earlier (`DECISION_SLACK_S`); the gateway's Redis calls time out after 100 ms with no retry.
- A request in a fault window that the gate did not refuse and that was not answered 200, such as a 502 or a timeout before headers, may be one the gate let through and that failed later.
  Such a request now keeps the repetition from passing, and it is reported as `unresolved_in_fault`.
- A freeze repetition with an error before the event was inconclusive, and that also kept an admission inside the frozen window from counting as a safety violation.
  An admission inside a frozen window of the registered length now counts whatever happened before the event.
The first change can turn a fail into a pass, but only through requests sent in a window's last second, and it can turn a pass into an inconclusive by leaving a window under 20 requests; the second can only turn a pass into an inconclusive; the third can only turn an inconclusive into a fail.
`test_score.py` holds a fixture for each, and each was seen to fail with its change reverted.

Both archived runs were rescored from their row files with amendments 5 and 7 together.
The D, E and F verdicts are the ones `score-rescored.json` already records: `gwha-run-2` D inconclusive (the fault was not exercised), E pass, F pass; `gwha-run-3d` D pass, E and F inconclusive (not rerun).
Every scored repetition admitted no request in its fault window and held no unresolved request there.

## Pre-run amendment 8 (2026-12-12): the EKS phases void a verdict whose client fell behind

On EKS the client Pod asks for 250m rather than a core, and each integration phase that drives this page's drills fails, verdict void, unless every loadgen run kept its send lag p99 within this page's 20 ms bound and every step reached 0.98 of its rate.
The rule and its reasons are in `2026-12-12-eks-gateway-linger-redis-registration.md`, under the client Pod.
The kind runs this page scores are not changed.

## Tests, metrics and rules

"Error" below is any scheduled request that did not complete: a non-200, a timeout, a transport failure, a stream without `data: [DONE]` or without a content frame, or one with an error frame or a frame that is not JSON.
Each drill runs its registered length: B 60 s, C 90 s, D 90 s, E 90 s, F 60 s, G 60 s and H 60 s.
A drill's first event must come at least 10 s after its start, with at least 20 s of load after it, and every event must end before the final 5 s; each event must record that its action took effect (amendment 2).

### A. Throughput ramp (as-is, to-be, direct)

Per step, from the rows scheduled after the step's warm-up:

- requests scheduled, completed, error rate, and errors by outcome and gateway code;
- TTFT, time to response headers (TTFB) and total latency at p50, p95 and p99 (nearest-rank, over the completed requests);
- client lag at p99 (send minus schedule);
- per gateway Pod: CPU in cores (process CPU seconds between the first and last sample inside the step, over the time between them) and resident memory (the last sample), sampled every 5 s from the Pod's `/metrics`.

A step is **valid** when it scheduled at least 1,000 scored requests, none were left unsent, and the client lag p99 was at most 20 ms.
A step **meets the SLO** when its error rate is at most 0.1% and its TTFT p99 is at most 250 ms.

**Max sustained RPS** of one repetition is the highest rate whose step and every lower step met the SLO, with the first failing rate as the upper end of its interval.
If every step met it, the result is "at least" the top rate (censored), an interval with no upper end.
If a step at or below the first failing step is invalid, the repetition is inconclusive.

**Comparison rule** (amendment 2).
With at least 2 conclusive repetitions in each of as-is, to-be and direct:

- if any as-is repetition is censored, the comparison is inconclusive: as-is headroom not established at the ladder top;
- if direct's lowest figure is not above as-is's highest, the comparison is inconclusive: engine bound;
- otherwise to-be sustains more if its lowest figure, read as a lower bound when censored, is above as-is's highest; to-be's figures are then reported as intervals, with a note when any is censored (to-be headroom not established at the ladder top) and when direct found a ceiling not above to-be's (to-be may be bound by the stub);
- as-is sustains more if no to-be repetition is censored and as-is's lowest is above to-be's highest;
- otherwise no separable difference.

Fewer than 2 conclusive repetitions in any of the three makes the comparison inconclusive.
Gateway-added TTFT p99 per step is reported as the arm's p99 minus direct's at the same rate and repetition, as a description only (a difference of percentiles, not a percentile of differences).
CPU and memory are reported, not judged.
A step in which a Pod's CPU counter fell, found on the Pod's whole series before the step is cut from it, has no resource figure for that Pod, and every such fall is reported with the ramp as a process restart.

### B. Pod kill under steady load (as-is, to-be)

100 rps for 60 s; at 20 s one gateway Pod is deleted with no grace period, and the event is valid only once the Pod with that uid is gone.

- **Failed requests:** errors among requests scheduled from the kill to the end, by outcome and code.
- **Recovery time:** from the kill to the end of the last 1-s bin, by scheduled time, holding an error; 0 when there is none.
  An error in the final 5 s means not recovered in the window.
- **Baseline:** errors scheduled between 5 s and the kill must be 0, or the repetition is inconclusive.

**Comparison rule:** to-be loses fewer if its largest failed count is below as-is's smallest; the same rule for recovery time.
A repetition not recovered in the window makes both comparisons inconclusive (amendment 4).
The drills run at 100 rps; if an arm's median max sustained RPS (test A) is below 200, its drills (B to F) are inconclusive, because the arm would be near overload before anything is broken.
A run of drills alone reads the medians from the scored run named by `--ramp-score` (amendment 4).

### C. Rolling restart under steady load (as-is, to-be)

100 rps for 90 s; at 15 s `kubectl rollout restart` of the gateway.

- **Zero-downtime:** yes for an arm only if all 3 repetitions have 0 errors among the requests scheduled after the 5-s warm-up; otherwise no, with the counts.
  The client makes one attempt per request (amendment 2), so a zero is zero failed requests, not zero failed requests after retries.
- The rollout must report complete before 75 s, or the repetition is inconclusive.

### D. Redis crash under steady load (to-be)

Two loads at once, each 100 rps for 90 s: `tenant-grl` (rate limit only) and `tenant-gcap` (in-flight cap only), amendment 2.
At 20 s Redis is stopped with `SHUTDOWN NOSAVE`, and its container restarts empty.
Amendment 3 replaced that stop with a 10 s hold at zero replicas, after which Redis also starts empty.

- **Refusals:** 503s with `rate_limit_unavailable`, `inflight_unavailable` or `inflight_recovering`, counted separately from other errors.
- **Safety, fail-closed:** completed requests sent while Redis was certainly down, from the stamp after the stop to the stamp before the last failed `PING`, must be 0 in both loads.
- **Safety, no over-admission after data loss** (`tenant-gcap` only, because only the cap's leases are lost with the data): completed requests sent between Redis answering again (the stamp after the first successful `PING`) and the end of the hold must be 0, the hold's end taken as the stamp before the last failed `PING` plus one lease TTL less 0.5 s.
- **Exposure:** each window above holds at least 20 requests, and at least 90% of them were refused with the code of the gate under test (`rate_limit_unavailable` for `tenant-grl`; `inflight_unavailable` or `inflight_recovering` for `tenant-gcap`).
- **Availability:** recovered in the window, as in B, with at least one completed request sent after Redis answered again (after the hold, for `tenant-gcap`).
- **Recovery time:** as in B, from the stop.
- **Baseline:** as in B.

Before each Redis test the Redis Pod is replaced and the run waits out one hold, so a container's restart back-off from an earlier repetition cannot lengthen this one's outage.
A repetition not exposed is inconclusive; one exposed that fails safety or availability fails D.

### E. Redis crash while the in-flight cap binds (to-be)

`tenant-cap` (cap 20) at 40 rps for 90 s to a stub whose streams last about 15 s, longer than the 10 s lease (amendment 2); Redis is stopped as in D at 30 s.

- **Safety:** the stub's peak concurrent requests over the run must be at most 20.
- **Exposure:** at least one completed stream was sent before the stop and was still running after Redis answered again, and the peak reached 18.
- **Availability:** no stream ended with `inflight_lease_lost`, the stub's served count agrees with the client's completed count within 1, and at least one request sent after the hold completed.

### F. Redis unresponsive under steady load (to-be)

The two loads of D, each 100 rps for 60 s; at 20 s Redis is frozen for 8 s with `DEBUG SLEEP 8`, which keeps its data.
This stands in for a partition: a frozen Redis answers nothing, as an unreachable one does.
It is not a network partition, and none is produced.

- **Safety, fail-closed:** completed requests sent while Redis was certainly frozen must be 0 in both loads.
  `DEBUG SLEEP` returns when the sleep ends, so the freeze certainly covered from the stamp after it returned less 8 s, plus 0.2 s for the clocks of two nodes, to the stamp before it was sent plus 8 s.
  A window shorter than 5 s makes the repetition inconclusive.
- **Exposure** as in D, over the frozen window.
- **Availability:** recovered in the window, as in B, with at least one completed request sent after the freeze returned.
- **Refusals** and **recovery time** as in D.

### G. Global rate-limit correctness (as-is, to-be, control)

`tenant-rl` (600 per minute, burst 10) at 30 rps for 60 s to the cap stub, whose single replica makes its served count the gateway's admitted count, with a fresh connection per request (amendment 2).

- **Admitted:** the stub's served count, cross-checked against the client's completed count (they must agree within 1, or the repetition is inconclusive).
- **Bound:** burst plus rate times the span from the first to the last send.
- **Safety:** admitted is at most the bound rounded down, plus 1, and the envelope holds: for any run of consecutive completed requests in send order, their number is at most the burst plus the rate times the span from the first one's send to the latest first byte among them, plus 1 (amendment 2).
- **Exposure:** the limit refused at least one request with 429, and every replica took part (below).
- **Availability:** admitted is at least 90% of the bound.
- The control must fail safety in every repetition, or test G is inconclusive.

### H. In-flight cap correctness (as-is, to-be, control)

`tenant-cap` (cap 20) at 40 rps for 60 s to the cap stub, with a fresh connection per request (amendment 2).

- **Safety:** the cap stub's peak concurrent requests is at most 20.
- **Exposure:** the cap must have been reached: a peak of at least 18 and, in the as-is and to-be arms, at least one `429 inflight_limited`; and every replica took part.
  In any arm, a peak below 18 makes that repetition inconclusive.
- **Availability:** at least one request completed, and the stub's served count agrees with the client's completed count within 1.
- The control must exceed 20 in every repetition, or test H is inconclusive.

**Replica participation (G and H, amendment 2).** Each gateway replica's request counter for the test's tenant is read before and after the run; the arm must have its expected replicas (as-is 1, to-be and control 3), and each must have taken at least 10% of the tenant's requests, or the repetition is not exposed.

## Inconclusive, in general

The scorer refuses, and says why, when: a registered run is missing; its health gate record is missing or did not pass (amendment 2); its rows, metadata, events or samples are missing or malformed; a run was interrupted; the number of rows differs from the number scheduled, or two rows share a scheduled slot; a drill ran other than its registered length, or its events are missing, out of order, outside the load as stated above, or not known to have taken effect (amendment 2); the stub's counters did not read zero before the run (amendment 2); a repetition's gateway counter snapshots do not hold the same expected replicas before and after, each with its request counter (amendment 4); the run directory records uncommitted changes under `cmd/`, `internal/`, `experiments/`, `config/` or `hack/gateway-ha/`; or fewer than the registered 3 repetitions ran (a rehearsal with fewer is scored but every comparison is reported as inconclusive).

## What a result here cannot claim

- Anything about GPUs, real engines, or token throughput.
- Redis high availability: there is one Redis Pod, and test D measures exactly what its loss costs.
- A network partition between a gateway and Redis (test F freezes Redis instead).
- The PDB's effect: no test evicts Pods; the PDB is part of the profile and is not exercised.
- Zone failure: kind has no zones, and the EKS hook runs on whatever CPU nodes the cluster has.
- HoldCap or any admission mode other than off, which the shared store refuses.
