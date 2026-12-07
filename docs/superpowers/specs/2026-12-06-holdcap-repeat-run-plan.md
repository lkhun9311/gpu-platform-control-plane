# Plan: repeating the hold-cap product study on EKS

Written 2026-12-06 for #783. Status: **a plan for the owner to approve; nothing has been bought and nothing runs from this page.**
It follows the code review of the HoldCap path recorded in the same pull request.

## Why repeat it

Run 3 (`hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md`) is the only run against the Off that binds by tier.
It is one card, one session and three traces: premium TTFT p99 0.280, 0.283 and 0.305 of Off's, contender median 1.26 to 1.38 times Off's, no refusal and no preemption.
Its own write-up calls that one observation, not a rate.
A repeat answers one question: does the same apparatus give the same verdict and ratios again, and how far apart are they.

## What the review changed before this plan

Re-scored after the fixes from a clean detached checkout, runs 1, 2 and 3 give `verdict.txt` byte for byte as published; no number moved.
The scorer now refuses evidence it used to accept without proof, each with a fixture that passed before the fix:

- rows without a return time, which ended the sampling window before it began and let an empty samples file pass, and a cell with no sample inside its replay;
- a preemption count read before the engine drained, or one that fell across the cell; and any cell, Off included, not drained when its after metrics were read;
- an answered row whose `X-Admission-Reason` is not its arm's, so a contender that skipped the hold no longer counts toward HoldCap (under the bound Off the priorities alone cannot tell the arms apart);
- a sample whose status is for an older generation, and an identity record that names no node or Pods;
- a cell file that does not match its `SHA256SUMS`, and a sender record that is not the harness the run built, aimed at the manifest's gateway with the registered model and connection reuse;
- a HoldCap cap other than exactly 384 (a substring match took 3840 for it), an Off engine with any cap, and a priority checked only on successful rows instead of every answered one;
- a second `InferenceDeployment` in `serve-a`, where the study tenants' policies route;
- a wrong cell order or an extra attempt that used to outrank a refusal the registration counts first.

The runner now refuses an output directory an earlier attempt used, copies a failed cell's rows off the collector before the teardown deletes it, and stops on the same full identity the scorer compares.
None of these occurred in runs 1 to 3; the repeat runs with them in force.

## What is measured

The apparatus is run 3's, unchanged: one g5.xlarge Spot A10G, the product deployed by Argo from `main`, the same three frozen traces (`hack/eks-serve/holdcap-study/diagnostic/`, checked against `SHA256SUMS`), the same collector, sender and arm order, a fresh engine per cell.

**Repetitions: three**, back to back on the same card in one session, each the full six cells in the registered order.
That is 18 cells.
Three gives a range, not a confidence interval; it says whether run 3's verdict repeats on one card, not across cards or days.

**Gating lines, per block and per repetition, exactly as registered** in `docs/superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md`: premium TTFT p99 at most 0.85 × Off's; contender completion at least 95%; contender p50 at most 1.5 × Off's and p95 at most 25s; no refusal; premium content-event gap p99 at most 1.25 × Off's; no preemption.
Each repetition gets its own verdict; the three are reported side by side and never pooled.

**Validity added by the review, stated here so the repeat registers it before it runs:** the checks listed above, among them every answered row's `X-Admission-Reason` matching its cell: `admission_off` under Off, `premium_unreserved` for premium and `serial_prefill_free` or `serial_prefill_waited` for the contender under HoldCap.
Run 3's write-up checked that by hand; the scorer now checks it.

**Contender metrics, reported for every cell beside the premium tenant's, with no limit**, because no limit was registered before run 3 and one chosen now, after seeing its values, would be fitted to them:

| metric | definition | run 3, HoldCap / Off |
|---|---|---|
| completion | successes within 30s over contender requests | 1.000 / 1.000 in every block |
| latency p50, p95, p99, max | scheduled instant to last content event | p50 1.26 to 1.38 ×, max 1.19 to 1.26 × |
| TTFT p50 and p95 | scheduled instant to first content event | p50 1.39 to 1.51 ×, p95 1.24 to 1.40 × |
| throughput | completed contender requests per minute of replay, and engine generation tokens per second from `vllm:generation_tokens_total` across the window | requests: 26.3 to 32.5 per minute, within 1.3% between arms in each block |
| error rate | rows with a non-200 status, an error kind or a stream error, by kind | 0 |
| starvation | contender requests not completed within 30s, and hold-timeout refusals (`serial_prefill_hold_timeout`) | 0 and 0 |

The run 3 column is re-derived from its raw rows by a script that shares no code with `score.py`.
Its contender TTFT ratio, up to 1.51 × in block 852, was never published; the median the registration gates on is the end-to-end latency, not the first token.

**Also reported:** each block's premium p99 with block 853's 14 short-by-one-frame premium rows counted as successes (the engine reports 64 completion tokens for each), beside the registered figure that counts them as failures.

## Cost

The estimate uses the registration's own method (its "Budget" section) and today's price.

| | basis | estimate |
|---|---|---|
| Spot price | `describe-spot-price-history`, ap-northeast-2, 2026-12-06: 0.6331 to 0.6447 $/h across three zones | |
| card | run 3's 628 to 657s per cell, so about 18 × 650s = 3.25 h, plus run 3's 0.3 h outside the cells: 3.55 h at $0.645 | $2.3 |
| cluster without the card | run 3's $0.26 an hour, about 4.0 h | $1.0 |
| NAT data | 19 engine starts at 6.18 GiB and one 9.1 GiB image pull: 126.5 GiB (135.8 GB) at $0.059 a GB | $8.0 |
| **total** | | **about $11.3** |

NAT data is 70% of it, because every fresh engine downloads the model again.
Caching the model on the node would cut that to about $1, but it changes how an engine starts and so the apparatus; it is not proposed for this run.

**Worst case:** the session's `SERVE_BUDGET` for 18 cells is 900 + 600 + 1,500 + 900 + 18 × 1,500 + 600 + 300 = 31,800s, 8.83 h of card at the $1.00 gate ($8.8), the cluster an hour longer ($2.6), and NAT as above ($8.0): about **$19.4**.
The proposed ceiling is **$25**.

## Caps and teardown

- **Spot only.** If the card cannot be bought at or under `MAX_SPOT_PRICE=1.00` in every zone, nothing is bought. If the card is reclaimed, the study stops, the cells already written are kept and scored as cut, and no On-Demand card replaces it.
- **Per-cell start rule:** a cell starts only if its 25-minute budget plus the teardown reserve still fits before the card's deadline; otherwise the remaining cells are not started.
- **Identity:** the study stops at the first change of the frozen identity (Argo revisions, images, node).
- **TTL:** `TTL_MINUTES` of at least 590, because the session refuses to start unless it covers `SERVE_BUDGET` plus an hour. It is a cleanup backstop, not a dollar limit.
- **When it can start.** The session refuses a TTL that comes within two hours of the 18:00 UTC nightly destroy unless that workflow is disabled by hand, so with 590 minutes and the workflow enabled the latest start is 06:10 UTC (it can also start after 20:00 UTC). The credential must outlast the TTL plus the watchdog's 40-minute destroy, 630 minutes, and the session now refuses one that does not; a sign-in made just before the start is the practical way to meet it.
- **Teardown:** the AWS scheduled scale-down fires at the card's deadline, before the laptop watchdog, so the card goes first whichever clock wins; the watchdog then destroys the cluster, and the session records the destroy's exit and empty residue queries, as run 3 did.

## Before any money

Each is a separate change with its own test, merged before the session:

1. a study ID for the repeat, `holdcap-product-repeat-2026-12-06`, in `internal/bench/study.go`, pinned equal to run 3's in every field but the ID, and named in `score.py` with run 3's bound-Off priorities;
2. `run.sh` running the six cells three times, each repetition in `holdcap-study/repeat-<k>/` as a run of its own that `score.py` scores alone, with `verdicts.txt` listing the three verdicts side by side;
3. `report.py`, the contender report written beside each repetition's verdict, with a test per metric;
4. `hack/eks-gitops-session.sh`'s `SERVE_BUDGET` for 18 cells when `STUDY_ID` names the repeat, and the credential check above;
5. the kind rehearsal (`rehearse-kind.sh`, `STUDY_ID=holdcap-product-repeat-2026-12-06`) end to end with three repetitions against the stub engine.

Launch: `SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=holdcap STUDY_ID=holdcap-product-repeat-2026-12-06 TTL_MINUTES=590 MAX_SPOT_PRICE=1.00 hack/eks-gitops-session.sh`.

Then the owner's explicit approval of the run and the ceiling. No engine's recommendation starts it.

## Out of scope

New traces or seeds, a second card, a heavier load, and the model cache above.

## Amendment, 2026-12-07: three sessions of one repetition

Registered before any repetition ran, on the owner's approval the same day.
Neither 2026-12-07 attempt reached a cell: the first ended at the engine's readiness step when the local session running it was killed, the second on a collector that was never Ready, so no row of the repeat exists to have informed this change.

**What changes.** The three repetitions run as three sessions instead of one, each the six cells in the registered order, under its own ID: `holdcap-product-split-2026-12-07-r1`, `-r2` and `-r3`.
Each ID is registered exactly as `holdcap-product-repeat-2026-12-06` is (and so as run 3 is), bound Off included; `internal/bench/study.go` copies the entry and `study_test.go` pins all three equal to run 3's but for the ID.
Everything else above holds: the apparatus, the traces, the arm order, the validity checks, the per-repetition verdict, and never pooling.

**Why.** One session needs a TTL of 590 minutes and a sign-in that outlives it and the destroy, so a credential renewed mid-afternoon cannot start it, and a Spot reclaim late in the session loses every repetition not yet finished.
A six-cell session needs 290 minutes, as run 3 did.

**What it costs in meaning.** The repeat asked whether run 3's verdict repeats on one card; three sessions buy three cards, usually on different days.
Card-to-card and day-to-day variation is therefore inside the spread, and the result is reported as repeating, or not, across cards, which is a wider claim than the one registered above and is not compared to it.
The three sessions are reported side by side in session order, and a missing session is reported as missing, never filled from another.

**Cost**, by the method above with a second t3.large at its $0.104 list price.
Each session builds its own cluster, pulls the 9.1 GiB image once and starts the engine seven times, so its NAT data is about 52.4 GiB, $3.3.
Expected per session: 1.38 h of card at $0.645 ($0.9), 2.38 h of cluster at $0.364 an hour ($0.9) and NAT ($3.3), about $5.1; for three, about **$15.2**.
Worst per session: the six-cell `SERVE_BUDGET` of 13,800 s (43% of the single session's 31,800 s), 3.83 h of card at the $1.00 gate ($3.8), the cluster an hour longer ($1.8) and NAT ($3.3), about $8.9; for three, about **$26.7**, over the $25 ceiling.
The ceiling still caps the three together, so it is kept by a start rule rather than by the worst case: **session 3 starts only if sessions 1 and 2 actually cost $16.09 or less** (Cost Explorer for their days, or the instance-hour and NAT-byte records each session keeps), so that its own worst case still fits.
The first 2026-12-07 version of this section said $13.3 and "about a third", which left out each session's own NAT cost; it was corrected before session 1 finished.

**The collector.** Each session runs with `cpu_node_count=2`, a second t3.large beside the first, because the 2026-12-07 collector never became Ready on one node beside the product as deployed now; the node type is run 3's.

Launch, per session `<k>` in 1, 2, 3: `SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=holdcap STUDY_ID=holdcap-product-split-2026-12-07-r<k> TTL_MINUTES=290 MAX_SPOT_PRICE=1.00 hack/eks-gitops-session.sh`.
