# Distributed restart, `realtrain`: a real training job, resumed, compared with the run that was never interrupted

Written 2026-12-12, before any run of this stage.
Status: **registered; rehearsed on kind; not run on EKS.**
The paid run needs the owner's approval; nothing here starts one.
The apparatus, the fencing protocol and every rule not restated here are those of `docs/superpowers/specs/2026-11-01-distributed-restart-design.md`, `2026-11-04-restart-retarget-design.md` and `2026-11-06-restart-corelimit-design.md`.

## Why this stage

The `full` stage (`results/2026-11-04-distributed-restart-eks/README.md`) accepted 8 of 8 faults, and three things limit what it can say:

- its workload was a 4-8-1 MLP on 40 synthetic samples for 30 steps, which no reader takes for training;
- "equal to the reference" compared that MLP's final parameter vector only;
- it ran two cases of each kind, and never a rank that hangs rather than dies.

## The workload

`experiments/distributed-restart/train.py` with `CKPT_WORKLOAD=gpt` keeps two registered sizes, while the MLP stays the default so every earlier check runs unchanged:

- the paid EKS stage uses the nanoGPT Shakespeare character configuration of 6 layers, 6 heads, width 384, context 256, batch 32, dropout 0.1 and 10,795,776 parameters (about 10.8 million);
- the CPU kind rehearsal and the default local check use 4 layers, 4 heads, width 128, context 64 and batch 32, because they check restart logic and a CPU step at the paid size takes seconds;
- Tiny Shakespeare (`karpathy/char-rnn`, `data/tinyshakespeare/input.txt`, 1,115,394 bytes, sha256 `86c4e6aa9db7c042ec79f339dcb96d42b0075e16b8fc2e86bf0ca57e2dc565ed`), refused by the trainer if its hash differs;
- the first 90 % as non-overlapping context-plus-one windows, sharded by `DistributedSampler(shuffle, seed 0, drop_last)`, with 32 windows per rank per step;
- the last 10 % as 8 fixed validation batches, read at every save with dropout off;
- AdamW (lr 1e-3, betas 0.9/0.95, weight decay 0.1, `foreach=False`), gradient clipping at 1.0, linear warmup over 20 steps then cosine to 1e-4 over a fixed 300-step horizon;
- a checkpoint every 10 steps through the existing manifest and LATEST protocol, holding model, optimizer, LR scheduler, sampler epoch and position, CPU RNG and CUDA RNG;
- deterministic mode (`torch.use_deterministic_algorithms(True)`, `CUBLAS_WORKSPACE_CONFIG=:4096:8`, TF32 off), embeddings and loss written as one-hot matmuls and a log-softmax product so no backward pass accumulates through atomics, attention written out rather than through a fused kernel;
- one dropout stream per rank (seed 1000 + rank after the shared initialisation), so ranks hold different RNG states and a restore that routes one rank's state to another is visible;
- DDP without buffer broadcast (the only buffers are constant masks), so the first collective of a step is the gradient all-reduce.

Records the comparison reads: every step's training loss per rank, the state-dict digest at every save and at the end, the validation loss at step 0 and every save, a per-component digest of what each save wrote, and a per-component digest of what each rank holds right after its restore, the model's read before DDP can overwrite it with rank 0's.

## Cases

`RESTART_STAGE=realtrain` (`hack/lib/restart-session.sh`, `restart_cases`), in this order:
`reference reference-2 no-rng-control rank-kill-1 hang-1 terminate-wait-1 rank-kill-2 hang-2 terminate-wait-2 rank-kill-3 hang-3 terminate-wait-3`.

| kind | injection | where attempt 2 runs | resumes from |
|---|---|---|---|
| `rank-kill` | rank 1 SIGKILLs itself in step 150's save, its shard written and not synced (`kill-before-fsync:150:1`) | the same nodes | step 140 |
| `hang` | rank 1 stops before step 150's forward pass and sleeps; rank 0 waits in that step's all-reduce until the 60 s collective timeout, and the Job's teardown ends rank 1 | the same nodes | step 140 |
| `terminate-wait` | rank 1's EC2 instance terminated once LATEST names step 100 or later and before any rank records step 250, with no spare; the runner fences the node once EC2 reports it terminated | a replacement the group launches | the newest checkpoint attempt 1 published |
| `no-rng-control` | as `rank-kill`, then resumed without the RNG | the same nodes | step 140 |

The group is two g5.xlarge from the start (`RESTART_GROUP_SIZE=2`); there is no spare.
Every case runs 300 steps with no ballast, a 60 s collective timeout, a 600 s rendezvous timeout, a 720 s case budget and core dumps off.
Only `terminate-wait` sleeps 0.25 s after each step because the runner must observe the window after LATEST names step 100 and before either rank records step 250 between its probes.
The baselines, `no-rng-control`, `rank-kill` and `hang` use no step sleep because the trainer places their fault at a fixed step and they need no timing window.
The sleep is outside the computation and changes no loss, so baselines remain comparable across cases.
Every rank runs with `TORCH_DISTRIBUTED_DEBUG` unset, `TORCH_NCCL_ASYNC_ERROR_HANDLING=3`, `TORCH_NCCL_BLOCKING_WAIT=0` and `TORCH_NCCL_DUMP_ON_TIMEOUT=0`, and records them: a dump on timeout makes torch 2.5.1's watchdog wait for its 480 s heartbeat timeout before acting, which would sit inside the hang's recovery.

The `hang` case is a missing-participant collective timeout: rank 1's process is alive and its watchdog thread runs.
It is not a wedged driver or a frozen GPU.

## The rule (registered here, before any run)

A baseline (`reference`, `reference-2`) is ACCEPTED when the job succeeds in one attempt, every rank records every step from 1 to 300, the ranks end with one state-dict digest, and every rank's validation loss falls at least 1.0 nat from step 0 to step 300.
`reference-2` must in addition equal `reference` bit for bit: every (rank, step) loss and the final digests.
If it does not, the session has not shown the training deterministic, exact equivalence cannot be claimed for any case, and the runner stops.
No tolerance is substituted: two runs do not estimate a noise distribution.

A fault case is ACCEPTED when every condition of the earlier stages holds (delivery, trigger, fencing for a termination, transport, the clock checks, every step of attempt 2 from the resume to 300 once) and:

1. attempt 2 resumed from the newest checkpoint attempt 1 published, read from the volume's listing; for the in-trainer faults that is step 140;
2. every step record of either attempt and either rank, replayed steps included, has exactly the loss `reference` recorded for that rank and step;
3. both ranks end with `reference`'s final state-dict digest;
4. each rank's restored model, optimizer, scheduler, sampler and RNG digests equal what that rank's own save of the resumed step recorded;
5. for `hang`, rank 0 of attempt 1 shows the timeout: NCCL's watchdog line naming an `ALLREDUCE` (`collective operation timeout: WorkNCCL(SeqNum=…, OpType=ALLREDUCE`), or on gloo an error record with `Timed out waiting`; without it the case is VOID, because another crash followed by a good resume would otherwise pass as a hang.

`no-rng-control` is ACCEPTED when its resume is valid by condition 1 and then its losses differ from `reference`'s, and its restore differs in the RNG components alone.
A control that matches, or that differs for another reason, says the comparison cannot see the RNG, and the runner stops.
Determinism at the large size is established only when `reference-2` reproduces `reference` bit for bit on the GPUs.
If that comparison fails, the runner stops after those two cases.

Abort conditions, added to the earlier ones: `reference-2` not ACCEPTED, or any case of the first round (`*-1`) not ACCEPTED.
A case whose whole enforced slot cannot fit in the remaining registered cap is NOTRUN, every later case is also NOTRUN, and no figure is reported for any such case.
A run with any NOTRUN case has not completed the registered 3 x 3 fault cases and is reported as incomplete, never as a partial pass rate.

Recovery, per case: from the fault (the trainer's own `fault` record, placed on the runner's clock by the probes, for `rank-kill` and `hang`; the runner's termination mark, already on its clock, for `terminate-wait`) to the later of the two ranks' first step of attempt 2.
Lost work is the last step every rank of attempt 1 completed minus the resumed checkpoint: 10 for `rank-kill` (step 150 completed, its save cut), 9 for `hang` (step 150 never completed), and the observed count for `terminate-wait` even when training publishes another checkpoint after the request.
The scorer reports that count exactly when every attempt-1 stream is complete, reports a two-value lockstep bound when at least one rank's stream is complete and another is cut, and withholds it when no complete stream remains or a Pod cannot be mapped to its rank.
The two-value bound is sound because DDP synchronizes gradients on every step, so a complete rank's last recorded step places a cut rank's completion at that step or one step earlier, while refusing a single number the cut log cannot prove.
For `hang` the 60 s timeout is a configured part of the recovery; for `terminate-wait` the recovery includes EC2's report of the termination and the runner's fencing, which this apparatus performs and a production platform would need its own actor for.

### Outputs

- checkpoint MB per case, the median attempt-1 shard size in decimal megabytes;
- save s per case, the median attempt-1 checkpoint duration;
- load s per case is the maximum attempt-2 restart-state duration over ranks.
  Each rank's timer covers checkpoint selection, rank agreement that waits for the slower peer, shard verification, rejected offers and restoration.
  This duration measures the time a restart spends getting back its state and is not comparable with earlier stages' figures.
- lost steps per case, the last step every rank completed minus the resumed checkpoint;
- measured real step time per case, a complete attempt-1 rank's median consecutive-step interval minus that case's recorded per-step sleep;
- lost-work s per case, `lost steps × measured real step time`, reported with both factors so it estimates discarded training work rather than apparatus delay;
- lost-wall s per case, lost steps multiplied by the unadjusted median consecutive-step interval, so it reports the elapsed wall time replayed;
- recovery s per case, from the registered fault to both ranks having taken their first attempt-2 step.

### The 480 s question

`phases_eks.py` reports, for each hang case, the time from the trainer's fault record to the controller's trigger, when rank 0's abort ends the Pod, and to the first step of attempt 2.
A fault-to-trigger result near the 60 s collective timeout says torch 2.5.1 did not wait for its 480 s heartbeat timeout under the pinned environment.
A result near 540 s says it did wait for that heartbeat timeout.
This decision is read from the EKS rows only.

## Budget

Expected GPU time is 311 s from purchase to the first case, measured in the 2026-11-04 full session from scale at 00:35:58 to first submit at 00:41:09.
The expected cases and scale-down are 3 x 240 s for `reference`, `reference-2` and `no-rng-control`, 3 x 250 s for `rank-kill`, 3 x 310 s for `hang` including the 60 s collective timeout, 3 x 660 s for `terminate-wait`, 2 x 300 s to replenish after the first two terminate-waits, and 300 s to scale down, making 5,591 s total.
The per-case inputs are the 2026-11-04 measured slots of 141 s for rank-kill, 101-102 s for DCGM and 477-484 s for terminate-wait from submit to next submit.
The allowance beyond those measurements estimates the GPT workload because its GPU step time is not yet measured for 300 steps, a 129.6 MB checkpoint every 10 steps and the 0.25 s step sleep used only by terminate-wait.
Twice 5,591 s is 11,182 s, registered as `RESTART_REALTRAIN_GPU_CAP=11220`, or 187 min.
`restart_gpu_budget` returns the smaller of that cap and the sum of enforced shares, so TTL_MINUTES must be at least 267 (307 with the destroy), within the 700-minute credential limit.
The cap is the total bound the deadlines enforce while every per-case share remains enforced unchanged.
The per-case sleep change does not alter those enforced shares or any case budget.
The launch checks of `retarget` and `corelimit` hold here too: the operator revision and digest given and deployed, and the nightly destroy workflow disabled by hand for the session.

## Free evidence before any purchase

- `experiments/distributed-restart/check_equivalence.py`: the rule against synthetic records, each defect named by the check that owns it.
- `experiments/distributed-restart/check_realtrain.py`: two gloo ranks in the CPU image; two baselines bit-identical; `rank-kill`, `hang` and a resume after the epoch boundary identical to the baseline; seven controls (no optimizer, no scheduler, no sampler, no epoch, no RNG, the other rank's RNG, rank 1 keeping fresh weights) each caught, the last by the restore digest alone.
- `experiments/distributed-restart/check_realtrain.py CORPUS IMAGE large`: the paid size for 30 CPU steps, two bit-identical baselines and a rank-kill resume from step 10, proving the size, checkpoint path and CPU determinism without claiming that 30 steps establish learning.
- GPU-side bit-exactness at about 10.8 million parameters is first shown by `reference-2` on EKS.
- `hack/restart-lifecycle-kind.sh` run `g`: the unmodified runner on kind with CPU/gloo ranks on NFS, AWS stubbed, every case expected ACCEPTED, each termination recovered on a replacement that joins 60 s later.

## What a passing session would still not show

- Anything beyond this approximately 10.8 million-parameter, two-rank, one-GPU-per-node configuration.
- The GPU nodes are Spot, and a Spot reclaim is not a registered fault.
- The runner records the termination response so a terminate case is VOID unless its target was running, and any GPU node that disappears during another case makes that case VOID.
- Recovery from a rank-0 or rendezvous-store loss, from a frozen GPU, or from a fault during a save's publication on rank 0.
- A reliability estimate: three of three per kind bounds the per-kind success probability below only at about 37 % (one-sided 95 %).
- Determinism on other GPU types, NCCL versions or world sizes.
- Autonomous recovery from an instance's disappearance: the runner, not the platform, writes the fence.
