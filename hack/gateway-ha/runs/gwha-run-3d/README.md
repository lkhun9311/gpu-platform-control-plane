# Gateway HA on kind: gwha-run-3d, test D rerun

Study `gateway-ha-2026-12-12`, test D (Redis crash under steady load, to-be arm) only, three repetitions, run with `ONLY=rediskill`.
It ran on a local kind cluster (one control-plane node and two workers, `kindest/node:v1.37.0`) with the CPU stub as the engine, from 02:25 to 02:33 UTC on 2026-12-12, by its log.
No EKS cluster and no GPU took part.

## Why it exists

In the registered run, [gwha-run-2](../gwha-run-2/README.md), `SHUTDOWN NOSAVE` left Redis unreachable for under two seconds, so two of the three repetitions of test D held 4 requests per load in their fault window and were inconclusive.
The harness was changed to hold Redis down for 10 s by scaling its Deployment to zero, and test D alone was rerun.
The registration's amendment 3 records the change and why.

## Which harness ran

`manifest.json` records commit `6a61e8bdceecd6d2abdf91a1fd79bcaac1f47c84` with 0 uncommitted files under `cmd/`, `internal/`, `experiments/`, `config/` and `hack/gateway-ha/`.
That commit was the branch tip before the branch was rebased onto `dev`, so it is not in the published history.
After the rebase the same change is the commit with the subject `fix: prove the test d stop by pod deletion and bound each ping so the hold stays ten seconds`.
`git diff` between the two is empty under `cmd/gateway`, `internal/gateway`, `experiments/gateway-ha`, `config/gateway-ha` and `hack/gateway-ha`.
Against gwha-run-2's harness it differs only in `hack/gateway-ha/rehearse-kind.sh`; the scorer, the gateway and the loadgen are the same.

## Result

`score.txt` is the scorer's output.
Test D passed: all six runs (three repetitions, two loads each) were exposed, safe and available.
Every other test is refused as missing, because this run did not make it; that is expected for a run of one test and is not a result.
The scorer exits 1 for that reason.

## What was changed

In `log.txt` the operator's home directory was replaced with `~`.
Each `runs/<run>.jsonl` is committed as `runs/<run>.jsonl.gz`; `SHA256SUMS` lists it under its uncompressed name with the sum of the uncompressed rows.
Nothing else was changed, and nothing was left out.

## How to rescore

The scorer reads `.jsonl`, not `.gz`, and writes `score.json` into the directory it scores, so rescore a copy:

```
cp -a hack/gateway-ha/runs/gwha-run-3d <copy> && gunzip <copy>/runs/*.jsonl.gz
(cd <copy> && sha256sum -c SHA256SUMS)
python3 -I hack/gateway-ha/score.py <copy>
```

`score.txt` and `score.json` are the scorer's output as it was when the run ended, and they are kept unchanged.
In them test D's verdict reads `"pass"` while the list of inconclusive results names test D for having no ramp, and those two contradict each other.

A review fixed the scorer so that an arm under the registered drill eligibility makes each of its drill verdicts inconclusive (the registration's amendment 4).
Scored alone with that scorer, this run's test D verdict is `"inconclusive"`, its test E gains the same eligibility line, and test B's comparison gives the eligibility as its reason.
The rerun takes its eligibility from the registered run's ramp instead, which the scorer now accepts as an explicit input:

```
python3 -I hack/gateway-ha/score.py <copy> --ramp-score <rescored copy of gwha-run-2>/score.json
```

`score-rescored.txt` and `score-rescored.json` are that output, rescored from a `git archive` export with gwha-run-2's `score-rescored.json` as the input.
They are not listed in `SHA256SUMS`, because the run did not write them.
Against `score.txt`, they add the line naming the eligibility source (gwha-run-2, to-be median 6000) and drop the six eligibility lines for B, C, D and F.
Test D's verdict is `"pass"`, as before, and no figure changed.
The scorer still exits 1, because every test other than D is missing from this run.

This README was added after the run.
