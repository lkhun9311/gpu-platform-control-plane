# Billing faults on EKS, before the harness fix, 2026-12-13

The record of the paid run of the billing fault set on EKS with vLLM before the harness fix, integration run `20261213t053754z-fa4cf9`.
`run/` is the record directory as the harness wrote it, less the changes listed below.
Its own `run/README.md` and `run/verdict.json` are the scorer's output.

## How it is kept here

`run.tar.xz` holds all 2,889 files of `run/`, and `run.SHA256SUMS` lists the sha256 of each.
They are the files of the archive branch, but on 2026-12-24 the two IPv4 addresses in 1,316 of them were replaced with `<ip-1>` and `<ip-2>`.
The scorers named below then rewrote every verdict file byte for byte.
Beside it only `run/README.md` and `run/verdict.json` are unpacked, so the verdict can be read without unpacking anything.
The paths below that start with `run/` are inside the archive.
Unpack it first, from the repository root, in a scratch worktree:

```
tar -C hack/billing-e2e-kind/runs/eks-20261213t053754z-fa4cf9 -xJf hack/billing-e2e-kind/runs/eks-20261213t053754z-fa4cf9/run.tar.xz
(cd hack/billing-e2e-kind/runs/eks-20261213t053754z-fa4cf9 && sha256sum --quiet -c run.SHA256SUMS)
```

The commits and trees named under "Reproduction" are those of the archive branch `feat/eks-evidence-archives`, where the files were first committed one by one.

## What it shows

The set is `INCOMPLETE`: 7 cells `PASS`, and `engine-cut` and `client-cancel` `NOT_EXERCISED`.
In both cut cells all 8 saved stream bodies end with `data: [DONE]` (`run/cells/*/client-raw/out/*.body`): every stream had finished before the fault, so no stream was cut.
The harness at this commit counted a finished stream as one with content, and the request carried no `min_tokens`, so vLLM ended each stream at end-of-sequence, with `finish_reason` `stop`, well before `max_tokens`.
The repeat set `../eks-20261213t093242z-c606ac` ran the fixed harness.

## Provenance

- Harness and scorer commit: `f51fca04bac929e44b2a7496706eb632b765bfcf` (`run/provenance.txt`).
- The scorer is `hack/billing-e2e-kind/score_cells.py` at that commit.
  That commit is not on `dev` when this archive is added; GitHub serves it by SHA.

## What was changed after the run

- The AWS account ID was replaced with `<account>` and Amazon's EKS image registry account ID with `<eks-registry-account>`, in `run/images.tsv`.
- The operator's home directory was replaced with `~`, in `run/log.txt`.
- No file was removed, and no measured row was changed.
- `NOT-COMMITTED.sha256` holds the sha256 of each of the two files as the run wrote it, before masking.

## Reproduction from the committed files

Run in a clean `git worktree add --detach` at the commit that added `run/` (tree `29a98a86`), with the scorer taken from `f51fca04` by `git archive`, Python 3.14:

```
python3 <f51fca04>/hack/billing-e2e-kind/score_cells.py hack/billing-e2e-kind/runs/eks-20261213t053754z-fa4cf9/run
```

The scorer rewrites `run/README.md`, `run/verdict.json` and each cell's verdict files in place.
It exited 1, the exit code of a set that is not `PASS`, printed `INCOMPLETE` with the same nine cell verdicts, and `git status` showed no change afterwards: every rewritten file is byte-identical to the committed one.
As a check that this comparison can fail, dropping one line from `cells/baseline/invoice-lines.json` turned `baseline` to `FAIL` and changed six files.
