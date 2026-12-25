# Serving failover between two A10Gs: registration

**Status: run on EKS on 2026-12-13, and closed there since 2026-12-25.**
The run and its verdict are in [runs/eks-session-20261213T065635Z](runs/eks-session-20261213T065635Z/README.md).
A review of the runner after it found faults in how it changes and cleans up a cluster, so `run.sh` and `STUDY=failover` refuse EKS unless `FAILOVER_STUDY_REOPENED=yes` is set.
Set it only after those are fixed; the kind rehearsal is not affected.

## What is asked

When DCGM reports a fatal fault on the card a real vLLM engine is serving from, does the platform take the engine off that card, start it on the other A10G, and bring traffic through the gateway back, and what does that cost the clients?
And once the fault clears, does the faulted node take GPU work again?

Before this study the fault path displaced only Kueue-admitted training Jobs.
A Deployment's Pod on a faulted node was reported (`GPUFaultPodNotDisplaced`) and left on the card, so a serving engine kept running on a card DCGM called faulted for as long as the fault lasted.
`--gpu-fault-evict-serving` (`internal/controller/nodehealth_gpufault_serving.go`) is the change this study measures.

## What the platform does

With `--gpu-fault-source=dcgm --gpu-fault-evict-serving`, once a fault is latched and the node carries the `platform.lkhun9311.github.io/gpu-fault` NoSchedule taint, every Deployment-owned GPU Pod on the node is moved:

- a single-replica Deployment that surges (`engine.rollout: Surge`, maxSurge 1, maxUnavailable 0) and has no rollout in progress is rolled through a Pod-template annotation named after the taint, so the new engine is Ready on another card before the old one is removed;
- a surge that has not taken the engine off the node within `--gpu-fault-serving-surge-grace` (10 minutes) is followed by an eviction, because a card that is really gone serves nobody while the rollout waits;
- every other Deployment's Pod (Recreate, or more replicas, or a rollout in progress) is evicted through the Eviction API, so a PodDisruptionBudget can refuse it; a refusal is retried on the 2 s poll and never forced;
- a GPU Pod no Deployment owns is reported and left.

Rolling updates are not limited by PodDisruptionBudgets, but the surge path never takes the engine below one available replica, which is what a `minAvailable: 1` budget on one replica asks.

## The cells

Two A10G nodes of one instance type in the `gpu` node group, the real NVIDIA device plugin, the DCGM exporter with its own host engine (`config/dcgm-exporter-fault`), the operator built from this commit, and one vLLM engine rendered by the operator from `hack/eks-serve/release-study/releases-surge/v1.yaml` (Qwen2.5-3B-Instruct at a pinned revision, profile `v0.27.1-a10g`), renamed `failover`, behind the platform gateway.
A client Pod in the cluster sends a chat completion (`max_tokens` 4) through the gateway every 0.5 s, open loop, each bounded to 30 s in total (streamed, and a success only with the usage chunk and `[DONE]`), and records every request (`load.py`).

| arm | operator | rollout | stimulus | what it shows |
|---|---|---|---|---|
| N | evict-serving on | Recreate | none | nothing moves without a fault |
| B | evict-serving on | Recreate | single-bit ECC count 1 (field 310) | a benign value read by the operator moves nothing |
| C | evict-serving **off** | Recreate | Xid 79 (field 230) | the control: the taint appears and the engine stays on the flagged card |
| E | evict-serving on | Recreate | Xid 79 | eviction: the engine moves after an outage of one cold start |
| S | evict-serving on | Surge | Xid 79 | make before break: the engine moves while the flagged card still answers |

Order, registered: N1 B1 C1 E1 C2 E2 C3 E3 S1 S2 S3.
C and E alternate so the control and the treatment share the session's conditions; S comes last as a block because switching the rollout restarts the engine, and one switch costs one cold start where three would cost five.
The faulted node is always the one the engine is on, so the direction alternates, and a move lands on the node an earlier repetition faulted.

Each repetition: the arm's operator flags and rollout, settled (the Deployment's observed generation current, one updated, Ready, available replica, no other engine Pod); four watches stamped on the runner's host (`watch.py`); the load for 35 s; the injection, bracketed by the host clock; then E and S wait until the engine is Ready on the other node (at most 900 s) and 135 s more, C waits 300 s, N and B 130 s; the load stops and drains; zero is injected; E and S then run a one-GPU probe Pod that the scheduler must place on the cleared node (CUDA vectorAdd on EKS).

## Pass and fail, registered before any run

`score.py` decides every one of these from the repetition directories, and `test_score.py` bends a passing repetition one way per rule to show each can fail.
Every time compared is a receipt time on the runner's host, so no two clocks are subtracted, and each platform hop is an upper bound by the watch's delivery delay.
Detect is reported as the interval `[taint − t_inj1, taint − t_inj0]`.

E and S, each repetition:

- **P1** the faulted node's gpu-fault taint is seen within 10 s of the injection call.
- **P2** the old engine Pod is deleted, and a new one is Ready on the other node, within 900 s; no engine Pod other than the old one is ever placed on the faulted node.
- **P3** (EKS) the new engine's card UUID, read inside its container, is the other node's card as its exporter labels it and not the faulted card; the new engine's own `vllm:request_success_total` rose between a reading taken once the old engine Pod is gone and one taken after the sustain window; P4 is what shows the successes inside the window.
  The run of 2026-12-13 took the first reading when the new engine became Ready, before the old Pod was gone.
- **P4** a request sent after the old engine Pod was deleted succeeds, and every request sent from it until 120 s after it ended succeeds.
  The deletion, not the endpoint removal, is the handoff, because the gateway's pooled connections can still reach an engine draining in its preStop.
  With one replica, every success sent after it is the new engine's, and the first one's end is "serving again".
- **P5** after zero is injected, the taint is gone within 10 s, and the probe Pod runs on the cleared node within 120 s (`Test PASSED` on EKS).
- **P6** no Pod outside the runner's own namespace is deleted in the window other than the old engine, and the other node is never tainted.
- **P7** (S only) the new engine is Ready before the old engine Pod is deleted, and no request sent from the injection to the end of the sustain window fails.

E reports its failed requests and the client-side outage; they are measured, not bounded, because one replica with Recreate must be down for one cold start.

C, each repetition: **Q1** the taint is seen within 10 s (the stimulus reached the operator, so the engine staying is not an unseen fault); **Q2** the old engine Pod is not deleted and is on the faulted node at the window's end, and no `serving-displaced-at` is written; P5's taint clear applies too.

N and B, each repetition, with serving eviction on: no taint on either node, the engine not displaced, no failed request in 120 s; for B the operator's recorded reading must carry the single-bit value, or the repetition is INVALID (V7), because a quiet result from an operator that never read the value shows nothing.

Validity, any arm (INVALID, neither pass nor fail): **V1** the injected value was never read back (`dcgmi dmon` on EKS) — a slow exporter is not invalid, it is P1's failure; **V2** at any moment of the 30 s before the injection a request that also finished before it failed (one still in flight at the injection is judged with the treatment and counted in its failures), the engine was not the only engine Pod (a second one counts before it is Ready), Ready and on the node to be faulted, or a GPU node was tainted; **V3** the load has no clean start and end line, a scheduled request has no record, a request was sent more than 1 s late, or the load stopped before the window it judges ended (for E and S a failure already seen still fails the repetition); **V4** a watch started after the 30 s baseline began, ended before the window closed, or was cut off mid-event; **V5** the GPU nodes at the end are not the nodes at the start (a Spot reclaim or a replacement).
**V6** the client Pod's clock, measured against the runner's by an exec before and after the load, is known to worse than 1 s (half the round trip plus the drift between the two probes); otherwise the client's times are moved onto the runner's clock, and a request sent within that uncertainty of the handoff is not credited to the new engine.

Per arm: PASS when 3 valid repetitions pass; FAIL when any valid repetition fails; otherwise UNJUDGED.
N and B are one repetition each and are reported as such.
The study PASSES when every registered arm passes; a repetition that stopped before it was recorded counts as INVALID for its arm, and one the deadline left unrun leaves its arm short, so neither can be dropped into a pass.

## What a PASS would claim, and what it would not

It would claim: on two A10Gs on EKS, with a real vLLM engine serving through the platform gateway, a DCGM-reported Xid 79 on the engine's card was detected within the measured interval, the engine was moved to the other card (by eviction in E, by surge in S), real inference resumed on the other card's UUID through the gateway, and the faulted node took a CUDA job again once the fault cleared, in 3 of 3 repetitions of each; under surge no request of the 2-per-second stream failed; without serving eviction the engine stayed on the flagged card for the whole 300 s.

It would not claim:

- a real hardware fault: every fault is a value injected into DCGM's cache, and the card never broke; S's zero failures depend on the flagged card still answering, which a real Xid 79 would not allow;
- that the NVIDIA device plugin or the kubelet reacted: injection produces no NVML event, so `allocatable` is not expected to change;
- more than one replica, a fleet, node replacement, or a Spot reclaim during a move;
- zero downtime in general: only this stream, at 2 requests a second, in 3 repetitions;
- any time as a distribution: 3 repetitions in one session.

## Running it

On EKS, attached to a session that has two Ready A10Gs in the `gpu` group (the release study's `RELEASE_CARDS=2` bring-up is that shape), with the operator image built from this commit and pushed to `gpu-platform-e2e/controller`:

```
TARGET=eks CONTEXT=<ctx> CONFIRM_CONTEXT=<ctx> OPERATOR_IMAGE=<registry>/gpu-platform-e2e/controller:<tag> \
  DEADLINE=$(( $(date +%s) + 2 * 3600 )) bash hack/serving-failover/run.sh <out-dir>
```

It turns off automated sync on `gpu-platform-root` and `gpu-platform-operator` (which would undo the operator change), runs the operator from `OPERATOR_IMAGE` with the fault path's flags, binds the eviction verbs main's operator role lacks (checked with `kubectl auth can-i` as the operator's service account), applies the fault exporter, deletes serve-a's GitOps engine, raises serve-a's GPU quota to 2 for the surge, and adds a gateway key; the cleanup puts back only what this run changed, recreates the GitOps engine from its saved copy, and injects zero into both cards if the run injected anything.
A repetition whose budget would pass `DEADLINE` less 600 s is not run and is listed in `not-run.txt`.

The free rehearsal: `flock ~/workspace/temp/tmp-disk/kind.lock bash hack/serving-failover/rehearse-kind.sh`.
