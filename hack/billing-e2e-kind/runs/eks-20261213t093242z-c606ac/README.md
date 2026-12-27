# Billing faults on EKS, repeat set, 2026-12-13

The paid re-run of the billing fault set on EKS with vLLM, at the fixed harness, integration run `20261213t093242z-c606ac`: the full fault set once, then `engine-cut` and `client-cancel` 20 more times.
`set/` is the base directory `hack/billing-e2e-kind/repeat.sh` wrote, less the changes listed below.
`set/summary.md` and `set/summary.json` are the output of `summarize_reps.py`.

## How it is kept here

`set.tar.xz` holds all 4,731 files of `set/`, and `set.SHA256SUMS` lists the sha256 of each.
They are the files of the archive branch, but on 2026-12-24 the two IPv4 addresses in 1,676 of them were replaced with `<ip-1>` and `<ip-2>`.
The scorers named below then rewrote every verdict file byte for byte.
Beside it only `set/summary.md`, `set/summary.json` and the full set's `README.md` and `verdict.json` are unpacked, so the verdict can be read without unpacking anything.
The paths below that start with `set/` are inside the archive.
Unpack it first, from the repository root, in a scratch worktree:

```
tar -C hack/billing-e2e-kind/runs/eks-20261213t093242z-c606ac -xJf hack/billing-e2e-kind/runs/eks-20261213t093242z-c606ac/set.tar.xz
(cd hack/billing-e2e-kind/runs/eks-20261213t093242z-c606ac && sha256sum --quiet -c set.SHA256SUMS)
```

The commits and trees named under "Reproduction" are those of the archive branch `feat/eks-evidence-archives`, where the files were first committed one by one.

## What it shows

The set is `FAIL`.
`client-cancel` passed 21 of 21, with 168 streams cut.
`engine-cut` passed 17 of 21; `cuts-04`, `cuts-05`, `cuts-06` and `cuts-12` scored `HARNESS_ERROR`, on the grounds that the fault cut no stream.
Every other cell passed once.

Issue #933 reads the saved client responses of those four as streams the fault did cut, which vLLM closed with an error frame or `finish_reason: "abort"` and then `[DONE]`, and asks for the scorer to classify a stream by those frames.
This archive is committed as the run scored it.
[rescored-2026-12-26](rescored-2026-12-26/README.md) scores the same files again: the fault cut all four, and all 21 repetitions pass.

## Provenance

- Harness and scorer commit: `f32e91bd81957578032b36dc45efb2c392bea5a1` (`set/*/provenance.txt`).
- Engine image: `vllm/vllm-openai@sha256:0a51ea5b…` (`set/full/images.tsv`).
- The scorers are `hack/billing-e2e-kind/score_cells.py` and `summarize_reps.py` at that commit.
  That commit is not on `dev` when this archive is added; GitHub serves it by SHA.

## What was changed after the run

- The AWS account ID was replaced with `<account>` and Amazon's EKS image registry account ID with `<eks-registry-account>`, in the 21 `images.tsv` files.
- The operator's home directory was replaced with `~`, in the 21 `log.txt` files.
- No file was removed, and no measured row was changed.
- `NOT-COMMITTED.sha256` holds the sha256 of each of those 42 files as the run wrote it, before masking.

## Reproduction from the committed files

Run in a clean `git worktree add --detach` at the commit that added `set/` (tree `7bb17dd4`), with the scorers taken from `f32e91bd` by `git archive`, Python 3.14:

```
B=hack/billing-e2e-kind/runs/eks-20261213t093242z-c606ac/set
for d in $B/full $B/cuts-*; do python3 <f32e91bd>/hack/billing-e2e-kind/score_cells.py $d; done
python3 <f32e91bd>/hack/billing-e2e-kind/summarize_reps.py $B 20
```

`full` and 16 cut runs scored `PASS`, and `cuts-04`, `cuts-05`, `cuts-06` and `cuts-12` `HARNESS_ERROR`.
The summary printed `set: FAIL` with the same eight problems and exited 1, and `git status` showed no change afterwards: every rewritten verdict, README and summary file is byte-identical to the committed one.
