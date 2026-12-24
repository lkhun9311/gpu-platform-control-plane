# Release gate on a real vLLM engine, one A10G: registration

Status of the one-card study: **registered, not run.**
The two-card study below ran three times, and attempt 3 passed on 2026-12-10 on On-Demand cards.
Written on 2026-12-09, before any paid session, and committed before the run it describes.
On 2026-12-10 KST the owner approved the two-card purchase below.
The one-card purchase is not the one being bought.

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
  The prober's records give, per candidate, the seconds from the first probe labelled with the candidate's phase to the
  first probe answered in that phase or in its restore's (`unservedFromPhaseStartS`), and the longest unserved stretch
  in each phase; they are reported, not judged.
  The runner relabels the prober's target before each apply, but the prober reads it on its own one-second clock, so
  the first labelled probe may be sent before or after the apply; the figure is an interval between probe send times,
  with no promised order relative to the apply.
  For a candidate that never served, the first answer is its restore's, so `answered: true` there means the restore
  served, not the candidate.
  Only when neither phase was answered is `answered: false`, and the figure then runs to the last probe sent, a lower
  bound.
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
   prepare first refuses a tree whose study files differ from `HEAD`, records that commit in `tooling-commit.txt`, and
   pins the runner, its library, the scorer, the prober, the prompt, the releases and the smoke from that commit's
   objects into `release-study/tooling/`.
   A failure here buys nothing.
3. `gpu_up`: the Spot price gate (`MAX_SPOT_PRICE`, default $1.00, every zone), the AWS-side GPU deadline, the lease.
4. `run.sh run`: the prober starts; v1; then healthy, ttft-regression and never-ready in that order, each followed by a
   restore of the saved spec; the prober stops; `check_release.py --expect gpu` scores.
   The session launches the pinned copy, and that copy refuses to run as any other, so a checkout changed while the
   card is held changes nothing that is applied or scored.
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

Estimated worst case: the card to its deadline, about 3.6 h at the $1.00 gate, $3.60; the cluster to the 252-minute TTL
and the 40-minute destroy allowance, 4.9 h at $0.364, $1.78; NAT as above with one more 7B download, $4.20.
**About $9.60, an estimate, not a cap.**
It holds only if the Spot price stays at or under $1.00 after the purchase and the instance terminates promptly once
asked to: the price gate reads the price once, before the scale-up, and does not limit what AWS bills afterwards, and
the GPU deadline sets the group's desired size to 0, which asks for the termination rather than completing it.
A price that rises after the purchase, or a slow termination, or a destroy that runs past its allowance, costs more.
A session that finds no Spot capacity costs the cluster's time only, about $0.35.

## Rehearsal

`rehearse-kind.sh` runs `run.sh` on kind against `fake-vllm/`, tagged in each node's containerd under the pinned vLLM
digest, so the CRD's image rule, the operator's rendering and the `Recreate` rollout run unchanged around it.
The fake's start-up, crash and prefill times are configuration; nothing about vLLM is measured there.

The tests read the two rehearsals below, named in `FIXTURES` in `test_check_release.py`.
Both ran from commit `53e4a69a` on 2026-12-09, $0, `CPUSET=16-31`, wait shortened to 120 s, and the runner was the copy prepare pinned from that commit.
In each `rehearsal.log` the operator's home directory is replaced by `~`; no file a `SHA256SUMS` covers was changed.

`rehearsals/20261209T171431Z-cards1/`, one card:

| run | score | rows |
|---|---|---|
| normal | `pass` under `--expect rehearsal --cards 1` | healthy pass, ttft-regression ttft, never-ready never-ready; every restore pass |
| corrupt (`CORRUPT_LKG=1`, saved spec rewritten to the 7B) | `pass` under `--expect corrupted-lkg`; the same evidence scores `fail` under `--expect rehearsal`, on its three restores | every restore rendered the 7B instead of v1's engine |

The one-card normal run's prober, which in the paid run is the number to read: a release was unserved for 42 s
(healthy), 51 s (ttft-regression) and 136 s (never-ready, the 120 s wait plus the restore), from the first probe of its
phase to the first probe answered.

`rehearsals/20261209T173140Z-cards2/`, two cards, normal only (the two-card purchase prerequisite):
`pass` under `--expect rehearsal --cards 2`, with the same three rows and every restore pass.
Its prober answered all 473 probes sent during the releases, one a second (`RELEASE_PROBE_INTERVAL_S`), so no probe found the service unserved.
That is a sample, not continuous availability: a gap shorter than the probe interval, or a request other than the probe's, is not excluded.
On kind the fake engine's start-up time is configuration, so this shows that the surge rollout keeps the old engine
serving, not how long a vLLM start takes on a card.

The first rehearsal, `rehearsals/20261209T140929Z/` from commit `38522e69`, predates the evidence fields the review
asked for and is kept only as the record it was.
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

## Two cards (`RELEASE_CARDS=2`): registration

**Status: run three times. Attempt 1 made no release, attempt 2 scored incomplete, and attempt 3 passed on 2026-12-10 on On-Demand cards, under the amendment written before it.**
The owner approved it on 2026-12-10 KST, and the registration below was committed before the first run.
It changes no rule of the one-card registration above, which stays as written.

### What a PASS would claim

On two A10Gs of one type (g5.xlarge, or g5.2xlarge when Seoul has no g5.xlarge Spot), both Spot, in the `gpu` node
group, in one session, with every release rendered with `engine.rollout: Surge` (one new engine beside the old one,
none removed before the new one is Ready):

1. **v1**, **ttft-regression** and **never-ready** are the one-card releases' weights and revisions, from
   `releases-surge/`, all under the one served name `qwen25-release`, because clients ask for a name and a name that
   changed with each release would itself interrupt them.
   **healthy** is the 3B at `82f42baa…`, the parent Hub commit of v1's revision, which differs from it only in
   `README.md`, so the engine is replaced while its weights and answers are the same.
2. v1, healthy, ttft-regression and every restore are judged exactly as in the one-card claim, 1 to 3 and 5: the same
   3,000 ms ceiling, the same bound of 1.5 times v1's median, the same smoke, and every restore rendering v1's arguments
   exactly.
3. **never-ready** was rendered, its new engine started and restarted at least once and was never seen Ready within
   900 s, and the smoke sent after the wait **passed**: every judged request answered whole under the bound, because
   the surge never removed v1, which answered under the same name.
4. The prober's records are whole as in the one-card claim 6, v1 and every restore end with three probes served in a
   row, and **no probe failed in any phase after v1**: `releasesFailedProbes` is 0.
5. Exactly two GPU nodes were recorded at the run's start, the same two at its end, and the releases' engines ran on
   both of them, so the surge used the second card.
   Both nodes carried the same `node.kubernetes.io/instance-type`, `eks.amazonaws.com/nodegroup` `gpu` and
   `eks.amazonaws.com/capacityType` `SPOT`, as `run.sh` records them from the node labels at the run's start and end;
   so the hardware in the first paragraph is established by the score, not assumed from the provisioning.
6. Every release's Deployment was rendered with the strategy `RollingUpdate`, `maxSurge: 1`, `maxUnavailable: 0`.

`check_release.py --expect gpu --cards 2` decides all six; any failed probe after v1 fails the study.

### What it would not claim

- That a client never sees an error during a release in general: only that this prober, one short request at a time
  each second through the gateway, saw none.
  A replaced engine is drained for 30 s after it leaves the Service's endpoints (`surgeDrainSeconds`,
  `internal/controller/inference_autoscale.go`); a longer request than the drain allows is not tested.
- Anything with `admission.mode: HoldCap` or the KServe backend, which the CRD refuses with Surge.
- More than one replica, or a surge with no spare card: on one card a Surge release would leave the new engine Pending.
- The timings as a distribution: one session.

### Procedure

As the one-card procedure, with these differences:

- `RELEASE_CARDS=2` makes the session size the `gpu` node group instead of `gpu_single`, whose `max_size` is 1, with
  `-var=gpu_node_instance_type=$SERVE_INSTANCE_TYPE -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT`
  (`hack/eks-gitops-session.sh`), because the group's own default is an On-Demand g4dn.12xlarge.
- `gpu_up` scales that group to 2 under the same Spot price gate, per card, and waits for two Ready nodes, each
  advertising one GPU through the real plugin with no simulator.
- `run.sh prepare` also raises `serve-a`'s GPU quota to 2, so the old and the new engine can run together; the
  cluster is destroyed afterwards, so it is not put back.
- `run.sh run` applies `releases-surge/` and scores with `--cards 2`.

The waits are the one-card waits, so the card budget is the same 11,490 s and `TTL_MINUTES` must be at least 252:
(900 node + 600 plugin + 600 prepare + 8,490 run + 600 scale-down + 300) s = 11,490 s, plus the hour every SERVE
session keeps, is 15,090 s, 251.5 minutes, rounded up.
The 8,490 s are 7 releases of (900 + 150 + 60 + 60) s plus 300 s (`lib.sh`, `release_budget`).
`hack/test/check-train-session-refusals.sh` refuses 251 for two cards as for one.

### Cost

Inputs: two cards of the priced type, billed together from the scale-up to the scale-down, because the group runs
both the whole time (`hack/eks-gitops-session.sh`); Spot g5.xlarge $0.6084 to $0.6389 an hour on 2026-12-09
(`price-records.txt`); the cluster's $0.364 an hour and NAT at $0.059 per GB, not re-read (as in the one-card cost).

| line | expected | how |
|---|---|---|
| cards | about $1.53 | 1.2 h each: the one-card 1.1 h, plus about 6 minutes for the second card's own first image pull, which its first engine waits for; 2 × 1.2 h × $0.6389 |
| cluster | about $0.73 | 2.0 h from apply to destroy at $0.364 |
| NAT | about $3.87 | the 9.8 GB image pulled once on each card, 19.6 GB; the 3B's 6.17 GB five times, 30.85 GB, counted as on one card although a restore that reuses an earlier ReplicaSet may download less; the 7B's 15.2 GB once: 65.65 GB at $0.059 |
| **total** | **about $6.13** | |

Re-read before the purchase (Spot, 2026-12-09 22:01Z): g5.xlarge $0.6083 to $0.6400 an hour.
At $0.6400 the cards line is 2 × 1.2 h × $0.6400 = $1.54 and the total about $6.14.

Estimated worst case: both cards to their deadline, about 3.6 h at the $1.00 gate, 2 × 3.6 × $1.00 = $7.20, or
2 × 4.03 h × $1.00 = $8.07 if the cards were bought at once (the GPU deadline is the watchdog's less 10 minutes, so
242 minutes from the session's start at the latest); the cluster to the 252-minute TTL and the 40-minute destroy
allowance, 4.9 h at $0.364, $1.78; NAT as above with one more 7B download, 80.85 GB, $4.77.
**About $13.75, or $14.62 with the cards bought at once: estimates, not caps.**
They hold only if the Spot price stays at or under $1.00 after the purchase and both instances terminate promptly once
asked to, for the reasons the one-card worst case gives: the gate reads the price once before the scale-up, and the
deadline asks for desired size 0 without completing the termination.
A session that gets only one of the two cards buys nothing more: `gpu_up` fails after its 900 s node wait, so the
estimate is the cluster's time, about $0.35 as for one card, and that one card for the 900 s wait and the 600 s
scale-down wait, 0.42 h at $0.6389, about $0.27, on the same conditions.

### Rehearsal and launch

The rehearsal is `CARDS=2 hack/eks-serve/release-study/rehearse-kind.sh`, on two kind workers each labelled as a
g5.xlarge with one simulated device; its normal run must score `pass` under `--expect rehearsal --cards 2` before any
purchase, and that run alone is the two-card prerequisite.
There is no two-card corrupted run: on two cards the surge keeps whatever the restore before never-ready left serving,
which a corrupted saved spec makes the slow 7B, so never-ready's smoke fails on it and the run cannot show what the
one-card corruption shows.
The restore check that corruption exercises is the same code for both card counts, and the one-card corrupt run covers
it; `rehearse-kind.sh`, `run.sh` and `check_release.py` each refuse a two-card corruption rather than score one.
After the owner's approval, the launch is the one-card command with `RELEASE_CARDS=2`:

```
systemd-run --user --unit=release-gate-gpu2 -p KillMode=process --same-dir -E PATH="$PATH" -E HOME="$HOME" env AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes STUDY=release RELEASE_CARDS=2 TTL_MINUTES=252 bash hack/eks-gitops-session.sh
```

### Attempt 1, 2026-12-09: refused before any release, no verdict

Evidence: [`runs/20261209T221139Z-cards2-refused/`](runs/20261209T221139Z-cards2-refused/), the session log and the runner's log, with the account, the instance ids and the home path replaced.
The session began at 22:11:39Z, scaled the `gpu` group to two cards at 22:28:40Z and ran the gate at 22:36:39Z.
The API server refused v1 at once: `strict decoding error: unknown field "spec.engine.rollout"` (`release-study/run.log`).
`engine.rollout` is added by this branch (c6564890), while EKS deploys the CRD and the operator from `main` through Argo CD.
The kind rehearsal installs this branch's CRD, so it could not see the difference.
The gate stopped, the cards scaled to 0 at 22:36:42Z, and the destroy finished at 22:54:50Z with no resource of the session left.
No release was made, so nothing here is a result, and the registration above is unchanged.

Cost, estimated and not billed: the two cards from 22:28:40Z to at most the destroy's start at 22:43:32Z, 2 × 0.25 h × $0.6400, about $0.32; the cluster from 22:12Z to 22:54:50Z, 0.71 h × $0.364, about $0.26; NAT not measured.
About $0.6 in all.

Fixed in f8afb35c: `run.sh prepare` now creates every release with a server-side dry run against the cluster before the session buys a card, so a CRD that does not know a field refuses the run while only the cluster is billing.
The two-card kind rehearsal from that commit scored `pass` under `--expect rehearsal --cards 2` on 2026-12-09.
The next attempt waits until `engine.rollout` is in the operator and CRD that `main` deploys.

### Attempt 2, 2026-12-10: every candidate judged as registered, verdict incomplete

Evidence: [`runs/20261210T053816Z-cards2-incomplete/`](runs/20261210T053816Z-cards2-incomplete/), with the account, the four instance ids, the four GPU node names (`node-a` to `node-d`), the VPC id and the home path replaced.
It ran from `main` at `001e2d0f`, whose CRD and operator know `engine.rollout`.
The server-side dry run accepted all four releases at 05:54:47Z, and the `gpu` group was scaled to two cards at 05:55:07Z.

| Release | Judged | Restore |
|---|---|---|
| healthy | pass | pass |
| ttft-regression | `ttft`, smoke TTFT about 2.69 s against about 1.13 s | pass |
| never-ready | `never-ready` | pass |

`check_release.py` scored the run `incomplete` (`release-study/verdict.txt`), for two reasons, and no PASS is claimed.

- The GPU nodes at the end differ from those at the start.
  The card in 2a was reclaimed by Spot at 06:18:45Z (`Server.SpotInstanceTermination`); its replacement had launched at 06:18:22Z.
  The card in 2d was terminated at 06:39:03Z as `User initiated`, after a replacement had launched at 06:36:42Z, which is how the managed node group's Capacity Rebalance replaces a Spot node; that cause is inferred, not read from AWS.
- 461 of the 2,645 probes taken during the releases failed with HTTP 502, all in one window from 06:38:32Z to 06:46:12Z inside the never-ready release (`release-study/probe.jsonl`).
  The serving engine was on the 2d node just before that release (`ttft-regression/restore/evidence.json`, `engineNodes`), and serving came back when it started again on a new node.
  Before the window, the never-ready engine had started beside the serving one and the serving one kept answering, as `Surge` should.

The session's own destroy failed at 06:57:30Z: terraform could not refresh the SSO token, while the CLI's re-issued role credential that the pre-flight had measured was still valid.
The cards had already been scaled to 0 at 06:49:19Z.
The same destroys, run by hand on the exported credential, finished at 07:10:32Z with 97 resources destroyed, and no cluster, instance, NAT gateway, VPC, address, volume or load balancer of the session was left.

Cost, estimated and not billed: four cards for 114.7 minutes in all at most $0.6234 an hour, about $1.19; the cluster from 05:38Z to 07:10:32Z, 1.54 h × $0.364, about $0.56; NAT not measured.
About $1.75 in all.

Fixed in d93dcf7c, before the next attempt:
- The session exports the credential its pre-flight measured and removes the profile, so terraform and the kill switch run on that credential rather than refreshing an SSO token.
- Before buying the release gate's Spot cards, and for no other purchase, the session turns Capacity Rebalance off on the node group's Auto Scaling group and refuses to buy unless it reads back off.
  A Spot interruption still takes a node, and would make a Spot attempt `incomplete` the same way.
  AWS documents Capacity Rebalance as what lets a managed node group drain a Spot node correctly, so the opt-out is narrowed to the release gate on Spot (`hack/lib/capacity-rebalance.sh`), and the next attempt does not use it: it buys On-Demand, under the amendment below.

### Amendment before attempt 3, 2026-12-10

Made before attempt 3 is launched, and before any of its cards are bought.

- Attempt 3 buys On-Demand g5.xlarge cards (`RELEASE_CAPACITY=ON_DEMAND`), not Spot.
  The claim above needs both cards to stay through every release, and attempt 2 lost both to replacement: one to a Spot reclamation, one to a replacement that matches Capacity Rebalance.
  An On-Demand card is not reclaimed by the market and is not rebalanced.
- With `RELEASE_CAPACITY=ON_DEMAND` the session sizes the `gpu` group with `-var=gpu_capacity_type=ON_DEMAND` in place of `SPOT`, and the cards' price gate reads the On-Demand list price from the Pricing API against a ceiling of $1.40 an hour per card, with the On-Demand G and VT quota's room for both cards, before the cluster is built and again at the purchase (`hack/eks-gitops-session.sh`, `release_on_demand_gates`).
  The price it read goes to `on-demand-price.txt` in the session's evidence, and no `spot-price.txt` is written.
  The score holds both cards to `ON_DEMAND` in the `gpu` group, from the capacity the summary records (`check_release.py`).
- Cost, recomputed from g5.xlarge at $1.237 an hour On-Demand in ap-northeast-2 (read from the Pricing API on 2026-12-10), on the inputs and budget of the cost table above, which are unchanged (11,490 s of card budget):
  cards about $2.97 (2 × 1.2 h × $1.237), cluster about $0.73, NAT about $3.87, **about $7.57 expected**.
  Worst case on the same terms: cards 2 × 3.6 h × $1.237 = $8.91, or 2 × 4.03 h × $1.237 = $9.97 if bought at once; cluster $1.78; NAT $4.77; **about $15.46, or $16.52 with the cards bought at once: estimates, not caps.**
  A session that gets only one card: the cluster's time, about $0.35, and that card for 0.42 h at $1.237, about $0.52.
- The launch command:

```
systemd-run --user --unit=release-gate-gpu2 -p KillMode=process --same-dir -E PATH="$PATH" -E HOME="$HOME" env AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes STUDY=release RELEASE_CARDS=2 RELEASE_CAPACITY=ON_DEMAND TTL_MINUTES=252 bash hack/eks-gitops-session.sh
```

For attempt 3, "both Spot" in the first paragraph of the claim and `SPOT` in its item 5 read "both On-Demand" and `ON_DEMAND`.
Nothing else in the registration changes: the releases, the bound, the waits, the stop rules, the scorer's rules other than the purchase type, and the rest of what a PASS would and would not claim are as written above.

### Attempt 3, 2026-12-10: pass on On-Demand cards

Evidence: [`runs/20261210T111440Z-cards2-pass/`](runs/20261210T111440Z-cards2-pass/), with the account, the two instance ids, the two GPU node names (`node-a`, `node-b`), the home path and the other instance-level identifiers replaced.
It ran from the tooling at `8fc450e8` (`release-study/tooling-commit.txt`) with `RELEASE_CAPACITY=ON_DEMAND`.
The price gate read g5.xlarge On-Demand in ap-northeast-2 at $1.237 an hour against the $1.40 ceiling, before the cluster was built and again at the purchase (`on-demand-price.txt`).
The cluster was up at 11:27:10Z, the `gpu` group was scaled to two cards at 11:31:19Z, and the gate ran from 11:33:24Z to 12:18:38Z.

The summary records `capacity` as `ON_DEMAND` and `cards` as 2.
The two GPU nodes at the end are the two at the start, unchanged (`release-study/nodes-start.json` and `nodes-end.json` are identical).

| Release | Judged | Restore |
|---|---|---|
| healthy | pass | pass |
| ttft-regression | `ttft`, smoke TTFT about 2.69 s against the bound | pass |
| never-ready | `never-ready` | pass |

`check_release.py` scored the run `pass` (`release-study/verdict.txt`).
The bound is `ttftBoundMs` 1701.
v1 served at about 1.13 s, and the healthy release and every restore served at about 1.13 s.
The ttft-regression candidate served at 2,694 ms to 2,712 ms, the three smoke probes each carrying the cause `ttft`.

The probes taken during the three releases (candidate and restore phases) were 2,221 (`releasesProbes`), and none failed (`releasesFailedProbes` 0).
The service was answering at the start of every release phase (`unservedFromPhaseStartS` 0.0 for all three).
The first v1 row (`service v1`: 484 probes, first OK after 473.1 s) is the initial deployment, not a release.
The scorer does not count it among the release probes, so it is not in the 2,221, and it is not a failure.

Re-derived on the archived copies after the redaction, not taken from the archive's own verdict:

```
python3 -I check_release.py --expect gpu --cards 2 --probe <archived probe.jsonl> <archived summary.json>
```

It printed `"verdict": "pass"`, `"releasesFailedProbes": 0` and `"releasesProbes": 2221`, and its service rows match `release-study/verdict.txt`.

Teardown: the cards were scaled to 0 at 12:18:38Z, the destroy returned zero, and the session's residue queries were all answered and found no resource of the session (`session.log`, 12:38:01Z).
The session was running from 11:14:40Z to 12:38:01Z.

Cost: not yet in the billing data.
The session's three billing files read `none`, which is no figure, so none is stated here.
The amendment's estimate above is the only number, and it is an estimate made before the run.
