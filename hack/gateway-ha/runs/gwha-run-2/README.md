# Gateway HA on kind: gwha-run-2, the registered study

Study `gateway-ha-2026-12-12`, registered in [the registration](../../../../docs/superpowers/specs/2026-12-12-gateway-ha-registration.md), three repetitions of every test and arm.
It ran on a local kind cluster (one control-plane node and two workers, `kindest/node:v1.37.0`) with the CPU stub as the engine, from 2026-12-11 23:25 UTC to 2026-12-12 01:37 UTC, by its log.
No EKS cluster and no GPU took part.

## Which harness ran

`manifest.json` records commit `488328d3344bf23933c477c07c710d730d686802` with 0 uncommitted files under `cmd/`, `internal/`, `experiments/`, `config/` and `hack/gateway-ha/`.
That commit was the branch tip before the branch was rebased onto `dev`, so it is not in the published history.
After the rebase the same change is the commit with the subject `test: pin that the loadgen dials a connection per request with fresh conns`.
`git diff` between the two is empty under `cmd/gateway`, `internal/gateway`, `experiments/gateway-ha`, `config/gateway-ha` and `hack/gateway-ha`.

## Result

`score.txt` is the scorer's output at the end of the run, and `score.json` is the same result as data.
Tests A, B, C, E, F, G and H were scored.
Test D was **inconclusive**: in repetitions 1 and 3 Redis answered again 0.488 and 0.485 s after the stop began, and the scorer reports "the fault was not exercised" for both of its loads.
Test D alone was rerun after the harness was fixed; that run is [gwha-run-3d](../gwha-run-3d/README.md), and the registration's amendment 3 says what changed.

## What was changed

In `log.txt` the operator's home directory was replaced with `~`.
Nothing else was changed.
Private addresses inside the kind network, Pod names and image digests are left as written.

## What was not committed

`NOT-COMMITTED.sha256` lists the 54 row files (`runs/<run>.jsonl`, one row per scheduled request), 3.3 GB in all, with the sha256 of each.
Every other file the run wrote is committed and listed in `SHA256SUMS`, including the small files the scorer reads besides the rows (`*.meta.json`, `*.events.jsonl`, `*.gate.json`, `*.pods-after.json`, `*.stub.json`, `*.gw-metrics.json` and `*.samples.tsv`).

## How to rescore

The rows are kept by the repository owner outside the repository and are available from them on request.
To rescore, copy this directory somewhere outside the repository, put the row files into its `runs/`, and check them:

```
sha256sum -c SHA256SUMS
sha256sum -c NOT-COMMITTED.sha256
python3 -I hack/gateway-ha/score.py <copy>
```

The scorer writes `score.json` into the directory it scores, which is why it is run on a copy.
It exits 1 for this run, because test D is inconclusive.

`score.txt` and `score.json` are the scorer's output as it was when the run ended, and they are kept unchanged.
`score-rescored.txt` and `score-rescored.json` are the output of the scorer after a review fixed five of its rules (the registration's amendment 4), rescored from a `git archive` export of this directory plus the rows above.
They are not listed in `SHA256SUMS`, because the run did not write them.
The only difference is that four of test D's runs (`rediskill-tobe-r1`, `rediskill-tobe-r3`, `rediskillcap-tobe-r1` and `rediskillcap-tobe-r3`) now read `"pass": false` where they read `"pass": true`.
Each of the four was already "the fault was not exercised", and a run the fault never reached is no longer called a pass.
No verdict label and no figure changed: test D is still inconclusive, and every other test's verdict is the same.

This README was added after the run.
