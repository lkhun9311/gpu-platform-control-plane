# Billing faults on kind, repeat set, 2026-12-13

The kind rehearsal of the repeat set at the fixed harness: the full fault set once, then `engine-cut` and `client-cancel` 20 more times.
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
tar -C hack/billing-e2e-kind/runs/kind-20261213t073007z-de8bf0 -xJf hack/billing-e2e-kind/runs/kind-20261213t073007z-de8bf0/set.tar.xz
(cd hack/billing-e2e-kind/runs/kind-20261213t073007z-de8bf0 && sha256sum --quiet -c set.SHA256SUMS)
```

The commits and trees named under "Reproduction" are those of the archive branch `feat/eks-evidence-archives`, where the files were first committed one by one.

## What it shows

The set is `PASS`: `engine-cut` 21 of 21 and `client-cancel` 21 of 21, 168 streams cut in each, and every other cell `PASS` once.

## Where it ran

On a local kind cluster, not on EKS: `set/full/log.txt` line 10 attaches to the integration run on `kind-eksint-kind`, and `set/full/images.tsv` lists the kind control plane.
The engine was the CPU stub, `benchharness:eksint-f32e91bd8195` in `eksint-engine` (`set/full/images.tsv`).
`provenance.txt` and each cell's `settings.json` say `target=eks` and "vLLM" because the harness ran in its EKS mode against that cluster; those labels name the mode, not the hardware.
The rehearsal driver set the stub to end a stream after 60 tokens unless `min_tokens` holds it open, as vLLM did in the EKS run `../eks-20261213t053754z-fa4cf9`; that driver is not in this archive.

## Provenance

- Harness and scorer commit: `f32e91bd81957578032b36dc45efb2c392bea5a1` (`set/*/provenance.txt`).
- The scorers are `hack/billing-e2e-kind/score_cells.py` and `summarize_reps.py` at that commit.
  That commit is not on `dev` when this archive is added; GitHub serves it by SHA.

## What was changed after the run

- The operator's home directory was replaced with `~`, in the 21 `log.txt` files.
- No file was removed, and no measured row was changed.
- `NOT-COMMITTED.sha256` holds the sha256 of each of those files as the run wrote it, before masking.

## Reproduction from the committed files

Run in a clean `git worktree add --detach` at the commit that added `set/` (tree `9af57b11`), with the scorers taken from `f32e91bd` by `git archive`, Python 3.14:

```
B=hack/billing-e2e-kind/runs/kind-20261213t073007z-de8bf0/set
for d in $B/full $B/cuts-*; do python3 <f32e91bd>/hack/billing-e2e-kind/score_cells.py $d; done
python3 <f32e91bd>/hack/billing-e2e-kind/summarize_reps.py $B 20
```

All 21 runs scored `PASS`, the summary printed `set: PASS` and exited 0, and `git status` showed no change afterwards: every rewritten verdict, README and summary file is byte-identical to the committed one.
