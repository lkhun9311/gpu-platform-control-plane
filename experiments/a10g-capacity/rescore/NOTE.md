# S2 and S3 rescored with scorer 2

Issue [#704](https://github.com/lkhun9311/gpu-platform-control-plane/issues/704).
Scorer 2 (`kit/analysis.py`, `SCORER_VERSION = a10g-capacity-673-v1/scorer-2`) corrects how scorer 1 applied the v1 contract's rules.
It adds no rule, so the contract id stays `a10g-capacity-673-v1` and `CONTRACT.md` and `kit/contract.json` are unchanged.

| Correction | Scorer 1 | Scorer 2 |
|---|---|---|
| X5 | once per directory, so the cycle's four stages were pooled | per `meta.segments` stage, over the whole stage by intended arrival; rejected and failed sends count, unsent do not |
| Missing `intendedNanos` or `sendNanos` | read as lag 0 | `not scorable`, with stage and row |
| Expected output length | `meta.outputTokens` | the contract's workload: 128, and 16 on a probe |
| `engineUsageReported` | not read | `false` breaks the token contract (X3), and a missing key is counted as unknown |
| Probe | stored `ok` trusted | an `ok` probe whose recorded status, end, counts or finish reason disagree is X3 |
| Plan | stored `cycle-plan.json` read back | rebuilt from the rungs' raw rows and compared with the stored verdicts and plan, and with the rates the cycle ran |
| Output | `report` overwrote `report.json` and `report.txt` | `report` refuses to overwrite them, and `rescore` writes only to a new directory |
| X2 | not applied | a results directory with no pilot rung recorded is X2 (S1 is now X2 here; its ledger row says X1, which the outcome file decides) |
| X4 | `meta.reconciled` trusted | each row is also held to its `trace.jsonl` row: index, stage and offset |
| Timeout | a `[DONE]` counted however late | a `[DONE]` more than 60s after the send is failed (`timeout`) |
| Restart window | `outcome` and `windowMs` copied | rebuilt from the probes, and a record that disagrees is not scorable |
| The word overload | follows the stored plan | also needs the cycle to have run at the rebuilt plan's rates |

## How it was run

```
python3 -I kit/analysis.py rescore kit/contract.json runs/s2/run/results rescore/s2 runs/s2/in/kit/analysis.py
python3 -I kit/analysis.py rescore kit/contract.json runs/s3/run/results rescore/s3 runs/s3/in/kit/analysis.py
```

The last argument is the scorer the session ran, so each directory holds both reports.
`original-reproduced.{json,txt}` comes from scorer 1 applied again, and `report.{json,txt}` comes from scorer 2.
`report.json` has a `provenance` block with the scorer's hash, the contract's hash, the sha256 of each of the 28 input files and of the original reports.
A hash of every file under `runs/s2` and `runs/s3`, taken before and after, was identical.

## Side by side

| | S2, scorer 1 | S2, scorer 2 | S3, scorer 1 | S3, scorer 2 |
|---|---|---|---|---|
| Reproduces the stored `report.json` and `report.txt` | yes, byte for byte | | yes, byte for byte | |
| Verdict | included | included | included | included |
| X5, cycle | 0 of 3,066 pooled | baseline 0/286, saturation 0/1,220, overload 0/1,083, recovery 0/477 | 0 of 3,066 pooled | same per-stage counts, all 0 |
| Largest dispatch lag in a cycle stage | | 4.78 ms (overload) | | 2.34 ms (saturation) |
| Missing instants on sent rows | not checked | 0 | not checked | 0 |
| Rows with `engineUsageReported` other than true | not read | 0 | not read | 0 |
| Pilot | saturated, R_sat 8, first unstable 10, read from the stored plan | the same, rebuilt from raw; the stored verdicts and plan agree; the cycle ran at 2, 8, 12, 2 as the plan says | same as S2 | same as S2 |
| Saturation held | no (S2, S3) | no (S2, S3) | no (S2, S3) | no (S2, S3) |
| Recovery | 60 s | 60 s | 60 s | 60 s |
| Restarts | 3 serving | 3 serving, no probe breaks the contract | 3 serving | 3 serving, no probe breaks the contract |

Every ledger, quantile, throughput, recovery window and restart window is the same number in both reports.
The differences are only in structure: the lag is split per stage, and `verdict`, `scorer`, `plan_check`, `not_scorable`, `declared_mismatches`, `usage_unknown` and `provenance` are new fields.
The probe record has no usage flag, so for the restarts the usage check is unknown, not passed.

## Not about the scorer

`hack/a10g-capacity-kit-test.sh` already exits 1 on `dev` before this change: step 3 fails with "the sender code changed after SRC_SHA; repin it", because `kit/run.sh` pins `SRC_SHA=b45b1e51` and `internal/bench`, `internal/gateway`, `cmd/capacityrun/main_test.go`, `go.mod` and `go.sum` changed after it.
This branch does not repin it, because the pin is the commit the v1 sessions built their sender from.
