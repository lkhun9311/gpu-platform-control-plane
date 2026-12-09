# Release gate on a real vLLM engine, one A10G: registration

Status: **registered, not run.**
Written on 2026-12-09, before any paid session, and committed before the run it describes.
Nothing here has been bought, and the owner has not approved the purchase.

## Why

The release CI in `hack/serving-release.sh` rejects a slow and a never-Ready candidate and restores the saved spec, but
only on kind, against a CPU stub whose latency and readiness are configuration (`hack/serving-release.md`).
It has no evidence that the same gate works when the engine is vLLM on a GPU, where readiness is a real model load,
first-content latency is a real prefill, and a failed release is a process that exits.
This study runs the same gate shape against controller-rendered vLLM engines on one A10G on EKS.

## What a PASS claims

On one g5.xlarge or g5.2xlarge Spot A10G in ap-northeast-2, with the operator and gateway Argo CD deploys from `main`,
in one session:

1. **v1** (`Qwen/Qwen2.5-3B-Instruct`, engine profile `v0.27.1-a10g`) became Ready at its own generation, rendered from
   its own spec, and answered three judged requests of a fixed 7,695-token prompt through the gateway within 3,000 ms
   each; only then was its spec saved as last known good, and the TTFT bound for every later release set to 1.5 times
   v1's median.
2. **healthy** (the same weights under a new served name) became Ready and passed under that bound.
3. **ttft-regression** (`Qwen/Qwen2.5-7B-Instruct`) became Ready and answered every judged request whole, with the
   right model name, and every one of them over the bound; that is the only reason it failed.
4. **never-ready** (the 3B with a model revision the Hub does not have) was rendered, its engine started and restarted
   at least once without ever becoming Ready within 900 s, and nothing answered with its model name.
5. After each of the three, re-applying the saved spec rendered exactly what v1 rendered, became Ready, and passed
   under the same bound.
6. A prober inside the cluster sent one short request at a time through the gateway for the whole run, and its records
   are whole: numbered without a hole, never more than 15 s apart, in the registered phase order; v1 and every restore
   ended with three probes served in a row.

`check_release.py --expect gpu` decides all six from the evidence; this page does not.

## What it does not claim

- **Uninterrupted serving.** It cannot be had here, and the run measures how long it is lost instead.
  The controller renders every engine with the `Recreate` strategy on purpose, so a capped and an uncapped engine never
  serve behind one Service (`internal/controller/inference_engine.go`), and one A10G holds one engine at the profile's
  0.90 memory share anyway.
  So every release, good or bad, removes the serving engine before its own starts.
  The prober's records give, per release, the seconds from the first probe sent in its phase, which goes out just
  before its apply, to the first probe sent that was answered (`unservedFromPhaseStartS`), and the longest unserved
  stretch in each phase; they are reported, not judged.
  Both ends are probe send times, so the figure is an estimate of the outage, not a measurement from the apply to an
  answer; a release that was never answered reports `answered: false`, and its figure is then only a lower bound.
  The stub CI's never-Ready case kept the old Pod answering only because the stub is rendered with a rolling update;
  that does not carry over to a vLLM engine.
- **A rollback controller or GitOps rollback.** The restore is the runner's `kubectl replace` of a saved spec, as in
  the stub CI; the controller does not roll back by itself, by design.
- **That the bound is an SLO.** 1.5 times v1's median on one prompt is a regression test against the last known good,
  not a latency target.
- **Anything about engines this repository does not render.** One model family, one engine release, one profile, one
  card, one session; the timings are this session's, not a distribution.
- **The 7B as a supported model.** It is used only as a real release that is slower to first content; the profile was
  measured with the 3B.
- **Fast failure.** The never-ready candidate is held for the whole 900 s wait, as the stub CI holds its own; a gate
  that gave up after the first crash would shorten the outage, and this one does not.

## Apparatus

| part | what | why |
|---|---|---|
| card | one g5.xlarge (or g5.2xlarge when Seoul has no g5.xlarge Spot), `gpu_single` node group, Spot | the session's existing SERVE path, price gate and GPU deadline |
| engine image | `vllm/vllm-openai@sha256:0a51ea5b…d967` (v0.27.1) | the only digest the CRD accepts for the validated profiles |
| profile | `v0.27.1-a10g`: half precision, 16,384 context, 64 sequences, 0.90 memory, prefix caching off, 512-token prefill step, priority scheduling | what config/serving runs; no free-form arguments exist |
| releases | `releases/*.yaml`, one `InferenceDeployment` `serve-a/release`, in `SHA256SUMS` | the specs the scorer's table names |
| prompt | `prompt-40000.txt`, 40,000 characters from `benchharness print-prompt`, 7,695 tokens | the token count `internal/bench/inputlengths.go` records for this tokenizer; the 7B's tokenizer files are byte-identical at its revision (`price-records.txt`) |
| smoke | `hack/serving-release/smoke.py` from a client Pod, one warm-up and three judged requests, `max_tokens` 16 | the stub CI's smoke; the warm-up is recorded and not judged, because a fresh engine's first request carries one-off start-up work |
| prober | `probe.py` in the same Pod, one request at a time, period 1 s, 10 s limit, "Reply with one word.", 4 tokens | traffic that never stops, labelled with the phase the runner set before each apply |
| client | `python:3.12-slim@sha256:5b5fe805…6015` in namespace `release-client` | in the cluster, because a port-forward hides client cancellation and can drop mid-run |
| tenant | `serve-a`, with a key the runner adds to `gateway-api-keys` | the gateway routes a tenant only to backends in its own namespace |

| release | served name | weights | revision | must show |
|---|---|---|---|---|
| v1 | `qwen25-3b-release-v1` | Qwen2.5-3B-Instruct | `aa8e7253…` | pass under 3,000 ms |
| healthy | `qwen25-3b-release-v2` | Qwen2.5-3B-Instruct | `aa8e7253…` | pass |
| ttft-regression | `qwen25-7b-release-v3` | Qwen2.5-7B-Instruct | `a09a3545…` | slow first content, and nothing else |
| never-ready | `qwen25-3b-release-v4-badrev` | Qwen2.5-3B-Instruct | `0000…0000` | never Ready, engine restarted |

### Why these bad candidates

- **Never Ready.** The engine has no free-form arguments, so an invalid flag cannot be written.
  A model revision the Hub does not have is the realistic mistake left: it satisfies the CRD, whose rule checks only
  the form of a commit, and vLLM exits when it fetches the configuration at that revision.
  The Hub answered 404 for it and 200 for v1's on 2026-12-09.
  The scorer requires a restart, so an engine that is merely slow to load is not credited as never Ready.
- **Slow first content.** Not a sleep: a model upgrade whose prefill is heavier.
  The 7B has 6.5 billion non-embedding parameters against the 3B's 2.8 billion, about 2.4 times the multiply-adds per
  prompt token; attention, which grows with the square of the prompt, rises less (28 layers of 3,584 against 36 of
  2,048), so the expected first-content time is about 2 to 2.4 times v1's.
  It fits the card at the profile's settings: 15.2 GB of weights in about 21.7 GB, leaving roughly 4.5 GB for a KV cache
  that needs 0.94 GB for one 16,384-token sequence.

### The bound

The registered prediction for v1 is about 1.2 to 1.4 s: on this card and engine a 7,695-token prompt held other
requests for about 1.35 s under load (`docs/11_WHAT_THIS_MEASURED.md`, Finding 9).
The 3,000 ms ceiling is a sanity check on v1, about twice that.
The bound is 1.5 times v1's median, rounded up to the millisecond: about 2.0 s if v1 lands at 1.35 s, which a restore of
the same spec should clear by a wide margin and the 7B, predicted at 2.7 to 3.2 s, should not.
If the 7B lands inside 1.5 times v1, the gate passes it and the study **fails**; the bound is not moved afterwards.

## Procedure

`hack/eks-gitops-session.sh` with `STUDY=release`:

1. The GitOps baseline, `serve-sync` and `serve-rehearse`, as every SERVE session.
2. `run.sh prepare`, before any card: remove config/serving's engine, which holds `serve-a`'s one GPU (the serving
   Application syncs by hand, so nothing restores it); add the tenant key; start the client Pod and check that the
   scripts in it are the committed ones.
   A failure here buys nothing.
3. `gpu_up`: the Spot price gate (`MAX_SPOT_PRICE`, default $1.00, every zone), the AWS-side GPU deadline, the lease.
4. `run.sh run`: the prober starts; v1; then healthy, ttft-regression and never-ready in that order, each followed by a
   restore of the saved spec; the prober stops; `check_release.py --expect gpu` scores.
5. `gpu_down`, then the session's destroy.

Every wait is bounded: 900 s per release to be Ready (the startup probe's own allowance), 150 s per smoke, and after
v1 and each restore up to 60 s for the prober to see three answers served in a row before the next candidate.
`lib.sh` holds them, and the session's card deadline is built from the same file: 11,490 s of card budget, so
`TTL_MINUTES` of at least 252.

## Stop rules

- One session. No candidate, restore or smoke is repeated, and a failed or incomplete score is published as it is.
- v1 failing its ceiling ends the run: there is no last known good spec, so nothing after it is tested.
- A candidate is not started unless it and its restore fit before the card's deadline less the teardown's ten minutes.
- No Spot capacity or a price over the gate: nothing is bought, and the session is not retried that day without the
  owner.
- `WAIT_S` and `CORRUPT_LKG` are refused outside a rehearsal, so the paid run cannot shorten its own waits.

## Cost

From `price-records.txt` (Spot, 2026-12-09 13:47Z): g5.xlarge $0.6084 to $0.6389, g5.2xlarge $0.6867 to $0.7407 an hour.
Not re-read: the cluster's $0.364 an hour (`hack/prefix-route/2026-12-09-routing-2x2/README.md`, section 6) and NAT data
processing at $0.059 per GB.

| line | expected | how |
|---|---|---|
| card | about $0.70 | 1.1 h: node and plugin 7 min, v1 10 min (first image pull, as the conformance engine's 9 min 31 s), 4 min per 3B start, 6 min for the 7B, 15 min held by never-ready, a minute per smoke, scale-down 5 min; at $0.639 |
| cluster | about $0.69 | 1.9 h from apply to destroy at $0.364 |
| NAT | about $3.30 | the 9.1 GiB image once (9.8 GB), the 3B's 6.17 GB five times (v1, healthy, three restores: the emptyDir does not survive a new Pod), the 7B's 15.2 GB once: 56 GB at $0.059 |
| **total** | **about $4.70** | |

Worst case: the card to its deadline, about 3.6 h at the $1.00 gate, $3.60; the cluster to the 252-minute TTL and the
40-minute destroy allowance, 4.9 h at $0.364, $1.78; NAT as above with one more 7B download, $4.20.
**About $9.60.**
A session that finds no Spot capacity costs the cluster's time only, about $0.35.

## Rehearsal

`rehearse-kind.sh` runs `run.sh` on kind against `fake-vllm/`, tagged in each node's containerd under the pinned vLLM
digest, so the CRD's image rule, the operator's rendering and the `Recreate` rollout run unchanged around it.
The fake's start-up, crash and prefill times are configuration; nothing about vLLM is measured there.

`rehearsals/20261209T140929Z/`, from commit `38522e69` with a clean tree, $0, `CPUSET=16-31`, wait shortened to 120 s:

| run | score | rows |
|---|---|---|
| normal | `pass` under `--expect rehearsal` | healthy pass, ttft-regression ttft (three requests at 3,123 ms against a bound of 2,045 ms set by v1's 1,363 ms), never-ready never-ready; every restore pass |
| corrupt (`CORRUPT_LKG=1`, saved spec rewritten to the 7B) | `pass` under `--expect corrupted-lkg`; the same evidence scores `fail` under `--expect rehearsal`, on its three restores | every restore applied, became Ready and failed on TTFT alone |

The normal run's prober, which in the paid run is the number to read: a release was unserved for 42 s (healthy),
51 s (ttft-regression) and 134 s (never-ready, the 120 s wait plus the restore), from the first probe of its phase to
the first probe answered.
On the card each engine start downloads its weights, so the predicted figures are minutes, and for never-ready at least
the 900 s wait.

Two earlier rehearsals each found a defect, and both are fixed in the commits named:

- The never-ready revision, all zeros and unquoted, is a YAML integer; the API refused it three times, and the scorer
  graded the run `incomplete` rather than crediting a refusal as never Ready (fixed: every revision is quoted).
- The healthy restore ended with two served probes, not three: the gateway serves a renamed model only once its route
  cache settles, and the next candidate's apply raced that check (fixed in `15e005d4`: the runner waits up to 60 s
  for three served probes after v1 and each restore, and the scorer still judges them).
  A third attempt then stopped both runs at the runner's deadline check, because the rehearsal's own deadline sum had
  not grown with the wait (fixed in `38522e69`: it reads `release_budget`).

Guards broken on purpose, each turning its check red: the session's release budget, its credential check and its
terraform variables (`hack/test/check-train-session-refusals.sh`); the runner's refusals of `WAIT_S` and `CORRUPT_LKG` on
a paid run, of a run without `prepare`, of an edited release and of a deadline too close; and nine scorer rules
(restart required, all requests slow, prober gap, EKS node, never-ready answering, rendering, bound, served tail,
apply-failed as incomplete), each caught by `test_check_release.py`, whose fixtures are this rehearsal's own output.

## Launch, after the owner's approval

From a clean checkout of the commit this page is in, with `aws sso login --profile gpu-lab` done first:

```
systemd-run --user --unit=release-gate-gpu -p KillMode=process --same-dir -E PATH="$PATH" -E HOME="$HOME" env AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes STUDY=release TTL_MINUTES=252 bash hack/eks-gitops-session.sh
```

The evidence lands in `ex/eks-session-<UTC time>/release-study/`; `verdict.txt` is the score's first line.
`release-key.txt` beside it is a gateway key of the destroyed cluster and is never committed.
