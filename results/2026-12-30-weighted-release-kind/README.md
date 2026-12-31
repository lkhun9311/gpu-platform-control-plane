# What a release in weighted steps does when the candidate fails, the driver dies or the evidence is missing

A candidate that failed every request was taken out of traffic 2.4 s after its first failed answer.
Five of the 57 requests sent until then had failed, because it held 10% of the traffic.

A driver Pod that was killed inside a step was replaced and its replacement finished the release.
When a gateway replica was replaced during a step, the release stopped and waited, because the counts of that step were no longer whole.
When the old revision could not serve, the rollback waited until it could and said why.

This is one run on a kind cluster with CPU stub engines and two gateway replicas.
The design is in [the weighted release design](../../docs/superpowers/specs/2026-12-29-weighted-release-steps-design.md).

Run by `hack/weighted-release/rehearse-kind.sh` at commit `46ebdf79253400c018f700af6a1c929bb09f31b5` with 0 uncommitted files (`run/summary.json` `.commit`, `.dirtyFiles`).
Each step was observed for 25 seconds, and the client sent 20 requests a second through the gateway (`run/summary.json` `.stepSeconds`, `.requestsPerSecond`).
A cluster administrator's edit of the weight was refused by the admission policy (`admission.txt`).

Every path in the tables below is under [`run/`](run).

## Result

| scenario | result | checks that held | source |
|---|---|---|---|
| good | pass | 14 of 14 | `good/checks.json` |
| failing | pass | 8 of 8 | `failing/checks.json` |
| resume | pass | 16 of 16 | `resume/checks.json` |
| evidence | pass | 9 of 9 | `evidence/checks.json` |
| unproven | pass | 10 of 10 | `unproven/checks.json` |

## Figures

| figure | value | source |
|---|---|---|
| good: requests the client sent | 2014 | `good/checks.json` `.figures.requests`; lines of `good/rows.jsonl` |
| good: candidate's share of the client's answers at weight 10 | 10.0% of 459 | `good/checks.json` `.figures.candidateShareByStep` |
| good: candidate's share of the client's answers at weight 50 | 49.9% of 453 | `good/checks.json` `.figures.candidateShareByStep` |
| good: candidate's share of the client's answers at weight 100 | 100.0% of 451 | `good/checks.json` `.figures.candidateShareByStep` |
| good: requests that failed | 0 | `good/checks.json` `.figures.failedRequests` |
| failing: requests the client sent | 480 | `failing/checks.json` `.figures.requests`; lines of `failing/rows.jsonl` |
| failing: failed answers between the start and the rollback | 5 of 57 (8.8%) in 2.9 s | `failing/checks.json` `.figures.failedShareBeforeRollback` |
| failing: failed answers the first weight allows in that time | 7.7 | `failing/checks.json` `.figures.failedAllowedBeforeRollback` |
| failing: seconds from the first failed answer to weight 0 | 2.4 | `failing/checks.json` `.figures.secondsFromFirstFailureToRollback` |
| failing: answers not from the old revision, from 3 s after the rollback | 0.0% of 258 | `failing/checks.json` `.figures.requestsNotStableAfterRollback` |
| failing: failed answers at the client, and requests the record calls touched | 5 and 5 | `failing/checks.json` `.figures.clientFailures`, `.recordAffected` |
| resume: requests the client sent | 2025 | `resume/checks.json` `.figures.requests`; lines of `resume/rows.jsonl` |
| resume: candidate's share of the client's answers at weight 10 | 9.9% of 467 | `resume/checks.json` `.figures.candidateShareByStep` |
| resume: candidate's share of the client's answers at weight 50 | 49.9% of 461 | `resume/checks.json` `.figures.candidateShareByStep` |
| resume: candidate's share of the client's answers at weight 100 | 100.0% of 450 | `resume/checks.json` `.figures.candidateShareByStep` |
| resume: requests that failed | 0 | `resume/checks.json` `.figures.failedRequests` |
| resume: the driver was killed in step 1, phase observing | release-steps-5548777d59-pqtg2 then release-steps-5548777d59-g9d7r | `resume/kill.json` |
| resume: decisions written, over both processes | close-epoch resume-097a2387.4, advance resume-097a2387.5, close-epoch resume-097a2387.6, complete resume-097a2387.6, close-epoch resume-097a2387.2, advance resume-097a2387.3 | `resume/checks.json` `.figures.decisionsWritten` |
| evidence: requests the client sent | 1530 | `evidence/checks.json` `.figures.requests`; lines of `evidence/rows.jsonl` |
| evidence: requests that failed | 0 | `evidence/checks.json` `.figures.failedRequests` |
| evidence: the record after a gateway replica was replaced | {"phase": "frozen", "reason": "not-enough-evidence", "rollbackDue": null, "step": 0} | `evidence/status-frozen.json` |
| unproven: requests the client sent | 656 | `unproven/checks.json` `.figures.requests`; lines of `unproven/rows.jsonl` |
| unproven: the record while the old revision could not serve | {"phase": "frozen", "reason": "rollback-target-unproven", "rollbackDue": true, "cause": "error-rate"} | `unproven/status-blocked.json` |

## What this run cannot show

- The stubs load at once and answer at a fixed pace. A real engine takes longer to load, and its errors and latency are its own.
- The rollback is judged by errors only. A candidate that is slow or answers wrongly is not caught here.
- Each scenario ran once, so the 2.4 s is one observation and not a bound.
- One client on the same machine sent 20 requests a second.

Addresses and home paths are taken out of `run/pods.txt` and `run/log.txt`; everything else is as the run wrote it.
Earlier attempts are not kept here.
The first ended in the setup, before any scenario, because an update of the gateway met a newer version of the object, and the script now sends a patch.
Later ones passed on code that a review then changed.
In the last one before this, one check of the evidence scenario failed on the client and not on the release: its four workers all waited ten seconds for the replica that had been taken away, so it sent nothing for 9.9 s.
The client now starts each request on schedule whatever the others wait for, and this is the run with that client.
`check.py` got a stricter rule after this run: the client must not be silent for more than two seconds before the rollback and after the last change of weight.
The stored rows were judged again with it and all five scenarios still pass, with 0.05 s as the longest silence in those windows.
The `checks.json` files are the ones the run wrote, so they do not list the added checks.
