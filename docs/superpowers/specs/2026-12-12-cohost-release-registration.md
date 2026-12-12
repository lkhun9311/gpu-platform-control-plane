# Two vLLM revisions on one A10G: the release canary on real engines, and its GitOps path

Date: 2026-12-12.
Status: **registered, not run** for the EKS cell; the kind GitOps rehearsal is archived under `hack/model-release/runs/`.
This page is committed before any paid run it describes.

## Why

The model release pipeline (`docs/superpowers/specs/2026-12-11-model-release-pipeline-design.md`) promotes and rolls
back on CPU stubs only.
Its write-ups said a canary of a real engine needs a second card, because the engine profile asks for 0.90 of the card.
That was the profile's setting, not a measurement: on 2026-09-12 two engines of this model ran on one A10G at 0.475 each
and served 3,943 of 4,120 requests (`2026-09-10-does-splitting-the-card-buy-protection.md`, "What the fourth pilot
measured").
So this adds an engine profile sized for two engines on one card, runs the canary with two real revisions on it, and
puts each release step in git so Argo CD is what changes the cluster.

## Memory arithmetic

Every input is one engine's own startup report on an A10G with this model and image (vLLM v0.27.1,
`Qwen/Qwen2.5-3B-Instruct`), `experiments/a10g-capacity/runs/s2/run/results/engine.log`:

| quantity | value | line |
|---|---|---|
| device memory the engine saw | 22.06 GiB | 46, `Free memory on device (21.81/22.06 GiB)` |
| in use before the engine started | 0.25 GiB | 46, 22.06 - 21.81 |
| weights and non-torch memory, CUDA context included | 5.99 GiB | 46 |
| peak activation on a cold start (torch.compile) | 0.58 GiB | 46; a warm start reported 0.04 (line 6716), and the larger is used |
| CUDA graphs | 0.22 GiB | 45 |
| KV bytes per token | 36,864 | 2 (K, V) x 36 layers x 2 KV heads x 128 dims x 2 bytes; lines 6710-6711, 13.82 GiB for 402,592 tokens, agree |

These were measured at `--max-model-len=16384 --max-num-seqs=64 --max-num-batched-tokens=512` on a whole card.
The co-host profile keeps the batch budget at 512 and lowers the other two, so the activation figure is an upper
estimate for it, not a measurement of it; the cell below measures the real footprint.

Per engine, everything but the KV cache is 5.99 + 0.58 + 0.22 = **6.79 GiB**.
With an absolute cache `K` per engine and a reserve `R` of 1.0 GiB:

```
0.25 + 2 x (6.79 + K) + R <= 22.06   =>   K <= 3.615 GiB
```

**K = 3.0 GiB** (`--kv-cache-memory=3221225472`), so one engine is 9.79 GiB and two take 0.25 + 19.58 = **19.83 of
22.06 GiB**, 2.23 GiB free.
3 GiB holds 3,221,225,472 / 36,864 = **87,381 tokens** (87,381.3 before vLLM rounds to whole blocks).

`--max-model-len=4096` and `--max-num-seqs=16` make the nominal worst case 16 x 4,096 = 65,536 tokens, which fits the
87,381 the cache holds.
That is a footprint bound, not a scheduler guarantee; the release window uses far less (a prompt of 2,832 characters
and 64 output tokens per request), and the cell records each request's token counts from the engine's own usage.

`--gpu-memory-utilization` is only vLLM's startup check here: it refuses to start when free memory is below that
share of the card, and it reads the fraction even when `--kv-cache-memory` is set.
An engine starting beside the other sees 22.06 - 0.25 - 9.79 = 12.02 GiB free; **0.45** asks for 9.93 GiB, which is
the engine's own 9.79 rounded up and passes at 12.02.
A fraction alone cannot size two engines: the same page measured two identical engines at 0.475 getting 3.33 and
1.52 GiB of cache, because the second counts the first's memory as its own usage.

`internal/controller/cohost_sizing.go` holds these numbers and `TestCohostProfilesFitTwoEnginesOnOneA10G` reruns the
arithmetic on the arguments the profiles render.

What co-hosting costs against the whole-card profile (`v0.27.1-a10g`):

| | whole card | one co-host engine | two co-host engines |
|---|---|---|---|
| KV tokens | 386,912 cold start, 402,592 warm (engine report) | 87,381 (arithmetic) | 174,762 (arithmetic) |
| share of the whole card's cache | 1 | 22.6% cold, 21.7% warm | 45.2% cold, 43.4% warm |
| max-model-len | 16,384 | 4,096 | 4,096 |
| max-num-seqs | 64 | 16 | 32 |
| compute | the card | time-sliced with the other engine | the card |

The latency cost is not arithmetic; the cell's single-engine baseline (E2) measures it on the same card.

## Profiles

- `v0.27.1-a10g-cohost`: `--dtype=half --max-model-len=4096 --max-num-seqs=16 --gpu-memory-utilization=0.45
  --kv-cache-memory=3221225472 --no-enable-prefix-caching --max-num-batched-tokens=512 --scheduling-policy=priority
  --no-async-scheduling`, placed only on the sharing node group (`platform.lkhun9311.github.io/gpu-sharing`), whose card
  the time-slicing plugin advertises as two `nvidia.com/gpu`.
- `v0.27.1-a10g-cohost-seqs2`: the same with `--max-num-seqs=2`, the regressed candidate.
  Under the window's concurrency its requests queue, so its time to first token rises, while its answers stay correct.
- Both roll out by `Recreate`, because the card has no third device for a surge, and both drain for 30 s before
  their engine is signalled, so a replaced engine finishes the streams it holds while the canary beside it takes new
  requests.
- HoldCap refuses both (the existing CEL rule).

## Model references

`config/model-release/models/qwen25-3b/` holds three references, each naming its Hub commit and pinning the Hub's file
list (with each LFS file's sha256) as its artifact:

| ref | revision | profile | role |
|---|---|---|---|
| r1 | `82f42baa` | `v0.27.1-a10g-cohost` | stable |
| r2 | `aa8e7253` | `v0.27.1-a10g-cohost` | good candidate: the serving files equal r1's; only `README.md` differs between the two Hub trees |
| r3 | `aa8e7253` | `v0.27.1-a10g-cohost-seqs2` | regressed candidate |

r2 is the control for a revision change that changes no serving byte: the gate must not refuse it on the card's
noise.
`TestEngineModelReferencesMatchWhatTheControllerRenders` holds each reference's flags equal to the controller's
profile and makes the harness compute exactly the arguments the controller writes into the Pod.

## The EKS cell (registered, not run)

`hack/model-release/eks-cohost-cell.sh`, on a cluster the session script has brought up with Argo CD, the operator and
gateway Applications synced from `main`, and one node of the sharing group.
One command runs it unattended; it buys nothing, and every serving change it makes is a git commit Argo CD syncs.

1. **Repository.** The cell starts a git server inside the cluster and seeds it with this commit's `config/`, whose
   operator and gateway digests are the ones ci.yml's pin step wrote on `main`.
   No run pushes to GitHub, so the cell's commits cannot reach the public repository.
2. **Pin.** The root Application's automated sync is turned off for the run, so it does not undo step 3.
   The repository's gateway Application is moved to the cell's server, syncs one commit that turns on the gateway's
   request diagnostics (the gate reads them), and the run stops unless the running gateway and operator digests equal
   the pins in the seed.
   Both Applications are put back at the end.
3. **Serving.** An Application for `config/model-release/cohost` (tenant, quota, engines) syncs each step:
   a commit serving r1 as stable; per good round a canary commit, a promote commit, a commit removing the canary only
   after the stable serves the candidate, and a commit resetting the stable to r1; per bad round a canary commit and
   `git revert` of it.

The stable r1 starts alone and takes a single-engine baseline at the window's load; then three good rounds (r2) and
three bad rounds (r3), each a canary beside r1, a gate window of 240 requests at concurrency 8, and the action.
Every request sends the same prompt (`hack/model-release/prompts/release-prompt.txt`) with `max_tokens` 64 and
temperature 0, through a port-forward to the gateway; the gate's latency is the gateway's own first-content time, so
the forward adds to no judged figure, but a request it drops counts as failed.
A guard at the same concurrency keeps traffic on the model while each canary starts and through each action.
`hack/model-release/cohost_judge.py` scores the run directory with these rules, and nothing else decides it:

| | passes when | otherwise |
|---|---|---|
| E1 | every engine read reports the same GPU UUID, a KV cache within 1% of 87,381 tokens, and the card's memory in use; no engine container restarted or was OOMKilled | FAIL: an OOM, a startup refusal or a restart is the sizing failing, not an outside event |
| E2 | the single-engine baseline recorded rows (its TTFT p50 and p99 are reported, not judged) | FAIL |
| E3 x3 | verdict promote, action promote, the stable Deployment rolled to r2, no request failed on any backend during the promotion (guard rule `cohost-recreate`), and no stable request failed while the canary started | FAIL |
| E4 x3 | verdict rollback for `canary-ttft-regression` with the **relative** predicate true (canary p99 above 1.25 x stable p99 + 50 ms), the stable arm's p99 within the 1,000 ms SLO, the stable object unchanged, no request failed during the removal, and no stable request failed while the canary started | FAIL |
| E5 | `release.py gitops-check --mode eks-cohost`: the history is exactly seed, diagnostics, stable, three times (canary, promote, remove, reset), three times (canary, revert), linear, every commit synced, each revert undoing the canary commit before it | FAIL |
| INVALID | only when the sharing node left Ready during the run | |

The reset to r1 after each good round has no canary beside it and is recorded, not judged.

### Cost (estimate)

| | minutes |
|---|---|
| cluster and platform from the session script | 25 |
| node, plugin, first image pull and weights | 15 |
| stable and baseline | 8 |
| three good rounds (canary start, window, promotion, reset), about 9 each | 27 |
| three bad rounds (canary start, window, removal), about 6 each | 18 |
| teardown | 15 |
| **total** | **about 108** |

The sharing group is On-Demand in `infra/aws/cluster/vpc.tf` (`gpu_shared = "ON_DEMAND"`, $1.237 an hour there), so the
card's rate is the On-Demand g5.xlarge rate, not Spot.

## The kind GitOps rehearsal (free)

`SYNC=argocd hack/model-release/rehearse-kind.sh` runs the stub release with every serving change made in git:
a local git server and registry on the kind network, Argo CD at the chart version `infra/aws/argo-bootstrap` pins, and
the repository's own gateway Application with only its repoURL changed.

1. ci.yml's pin step: `kustomize edit set image` of the operator and gateway digests the run pushed, in one commit;
   the gateway Application syncs it, and the run checks both running digests against the pin.
   The operator is applied from that commit with kubectl, because its Application deploys the webhook variant that
   needs cert-manager.
2. A canary is a commit adding it to `config/model-release/serving`.
3. A promotion is a commit of the new stable, and only after the stable serves the candidate, a commit removing the
   canary.
4. A roll-back is `git revert` of the canary's commit.

`release.py gitops-check` passes the run only when the repository holds exactly seed, pin, canary, promote, remove,
canary and revert, in a linear history, each commit synced, Synced and Healthy, and the revert names the canary commit
it undoes.

## What a pass would not show

- A weighted canary: RoundRobin splits one request in two.
- GitHub or a CI workflow run: the cell's commits go to a git server inside the cluster, seeded from the commit whose
  ECR digests CI pinned; the operator is checked against its pin but stays on its own Application from `main`.
- That a single-engine stable restarts without downtime: the co-host promotion relies on the canary answering while
  the stable restarts.
- Co-host latency as a product figure: three rounds on one card, one load shape.
- That `max_num_seqs` 2 stands for regressions in general.
- That r2 is a different model.
