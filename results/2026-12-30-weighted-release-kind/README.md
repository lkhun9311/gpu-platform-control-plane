# What a release in weighted steps does when the candidate fails, the driver dies or the evidence is missing

A candidate that failed every request was taken out of traffic 0.7 s after its first failed answer.
Two of the 29 requests sent until then had failed, because it held 10% of the traffic.

A driver Pod that was killed inside a step was replaced and its replacement finished the release.
When a gateway replica was replaced during a step, the release stopped and waited, because the counts of that step were no longer whole.
When the old revision could not serve, the rollback waited until it could and said why.

This is one run on a kind cluster with CPU stub engines and two gateway replicas.
The design is in [the weighted release design](../../docs/superpowers/specs/2026-12-29-weighted-release-steps-design.md).

Run by `hack/weighted-release/rehearse-kind.sh` at commit `82dc9507c816e491df1e92858e6b45daafdd7e25` with 0 uncommitted files (`run/summary.json` `.commit`, `.dirtyFiles`).
Each step was observed for 25 seconds, and the client sent 20 requests a second through the gateway (`run/summary.json` `.stepSeconds`, `.requestsPerSecond`).
A cluster administrator's edit of the weight was refused by the admission policy (`admission.txt`).

Every path in the tables below is under [`run/`](run).

## Result

| scenario | result | checks that held | source |
|---|---|---|---|
| good | pass | 10 of 10 | `good/checks.json` |
| failing | pass | 7 of 7 | `failing/checks.json` |
| resume | pass | 12 of 12 | `resume/checks.json` |
| evidence | pass | 6 of 6 | `evidence/checks.json` |
| unproven | pass | 7 of 7 | `unproven/checks.json` |

## Figures

| figure | value | source |
|---|---|---|
| good: requests the client sent | 2008 | `good/checks.json` `.figures.requests`; lines of `good/rows.jsonl` |
| good: candidate's share of the client's answers at weight 10 | 10.1% of 456 | `good/checks.json` `.figures.candidateShareByStep` |
| good: candidate's share of the client's answers at weight 50 | 50.1% of 455 | `good/checks.json` `.figures.candidateShareByStep` |
| good: candidate's share of the client's answers at weight 100 | 100.0% of 454 | `good/checks.json` `.figures.candidateShareByStep` |
| good: requests that failed | 0 | `good/checks.json` `.figures.failedRequests` |
| failing: requests the client sent | 454 | `failing/checks.json` `.figures.requests`; lines of `failing/rows.jsonl` |
| failing: failed answers between the start and the rollback | 2 of 29 (6.9%) in 1.4 s | `failing/checks.json` `.figures.failedShareBeforeRollback` |
| failing: failed answers the first weight allows in that time | 4.9 | `failing/checks.json` `.figures.failedAllowedBeforeRollback` |
| failing: seconds from the first failed answer to weight 0 | 0.7 | `failing/checks.json` `.figures.secondsFromFirstFailureToRollback` |
| failing: answers not from the old revision, from 3 s after the rollback | 0.0% of 263 | `failing/checks.json` `.figures.requestsNotStableAfterRollback` |
| failing: failed answers at the client, and requests the record calls touched | 2 and 2 | `failing/checks.json` `.figures.clientFailures`, `.recordAffected` |
| resume: requests the client sent | 2008 | `resume/checks.json` `.figures.requests`; lines of `resume/rows.jsonl` |
| resume: candidate's share of the client's answers at weight 10 | 10.0% of 460 | `resume/checks.json` `.figures.candidateShareByStep` |
| resume: candidate's share of the client's answers at weight 50 | 49.9% of 459 | `resume/checks.json` `.figures.candidateShareByStep` |
| resume: candidate's share of the client's answers at weight 100 | 100.0% of 455 | `resume/checks.json` `.figures.candidateShareByStep` |
| resume: requests that failed | 0 | `resume/checks.json` `.figures.failedRequests` |
| resume: the driver was killed in step 1, phase observing | release-steps-6648c6f856-kfth5 then release-steps-6648c6f856-4jnt5 | `resume/kill.json` |
| resume: decisions written, over both processes | close-epoch resume-53775347.4, advance resume-53775347.5, close-epoch resume-53775347.6, complete resume-53775347.6, close-epoch resume-53775347.2, advance resume-53775347.3 | `resume/checks.json` `.figures.decisionsWritten` |
| evidence: requests the client sent | 1594 | `evidence/checks.json` `.figures.requests`; lines of `evidence/rows.jsonl` |
| evidence: requests that failed | 0 | `evidence/checks.json` `.figures.failedRequests` |
| evidence: the record after a gateway replica was replaced | {"phase": "frozen", "reason": "not-enough-evidence", "rollbackDue": null, "step": 0} | `evidence/status-frozen.json` |
| unproven: requests the client sent | 608 | `unproven/checks.json` `.figures.requests`; lines of `unproven/rows.jsonl` |
| unproven: the record while the old revision could not serve | {"phase": "frozen", "reason": "rollback-target-unproven", "rollbackDue": true, "cause": "error-rate"} | `unproven/status-blocked.json` |

## What this run cannot show

- The stubs load at once and answer at a fixed pace. A real engine takes longer to load, and its errors and latency are its own.
- The rollback is judged by errors only. A candidate that is slow or answers wrongly is not caught here.
- Each scenario ran once, so the 0.7 s is one observation and not a bound.
- One client on the same machine sent 20 requests a second.

Addresses and home paths are taken out of `run/pods.txt` and `run/log.txt`; everything else is as the run wrote it.
The first attempt ended in the setup, before any scenario, because an update of the gateway met a newer version of the object. The script now sends a patch.
A second attempt passed all five scenarios too. A review then changed how a release's epochs are named, so the run was made again on the changed code, and this is that run.
Later commits are not in this run. A release now waits beside a third deployment, also one made again under the old revision's name. A candidate that was rolled back is no fallback. A hold ends only when every gateway replica was read, and a weight counts only on a deployment that was handed to the release.
Tests cover each of them, and the script is run again before the release code is merged.
