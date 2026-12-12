# model release rehearsal on kind, 2026-12-11T15:35Z (result: fail)

Run by `hack/model-release/rehearse-kind.sh` on kind, at commit `ae6cffcff54654a1b19fb70ceef4f3ae51f91e2c` (`summary.json` `.commit`; the log's first lines say `dirty files: 0`).
That id is the one that actually ran.
The branch was rebased onto `origin/dev` afterwards, so the id no longer resolves to a commit on the branch.
The directory name is the UTC time of `refs/committed.json`, the first file the run wrote.

This is the run that found the undrained rollout.
Its promote scenario failed, and that failure is what the design doc's Findings section, "A one-replica rolling update cut stable requests", describes.
The fix is run `20261211T160515Z`.

## Result

`summary.json` `.result` is `fail`.
The promote scenario fails and the rollback scenario passes.

| figure | value | source |
|---|---|---|
| promote scenario result | fail | `summary.json` `.scenarios[0].result` |
| rows sent during the promote window | 84 | `promote/guard.json` `.rows`; 84 lines in `promote/guard-rows.jsonl` |
| stable rows | 42 | `promote/guard.json` `.stableRows`; rows with `backendHeader` `serving/stub-chat` in `promote/guard-rows.jsonl` |
| stable failures | 2 of 42, both HTTP 502 | `promote/guard.json` `.stableFailures`, `.failedIds` (`promote-g000081`, `promote-g000083`); `status` 502 and `done` false in `promote/guard-rows.jsonl` |
| stable successes at or after the action's end | 0 | `promote/guard.json` `.stableOkAtOrAfterEnd` |
| window covered | false | `promote/guard.json` `.covered` |
| the stable Deployment rolled | true, generation 1 to 2 | `promote/rollout.json` `.rolled`, `.generationBefore`, `.generationAfter` |
| the roll was drained | no such field in this run; the stable Deployment had one replica, `RollingUpdate` 25% surge and 25% unavailable, no `preStop`, `terminationGracePeriodSeconds` 30 | `promote/stable-after-deployment.json` `.spec.strategy`, `.spec.template.spec` |
| rollback scenario result | pass | `summary.json` `.scenarios[1].result` |
| rollback stable failures | 0 of 91 | `rollback/guard.json` `.stableFailures`, `.stableRows` |
| rollback rows that failed | 2, both 502 from the canary (`serving/stub-chat-canary`), which the scenario removes | `rollback/guard.json` `.otherRoutedFailures`, `.failedIds`; `rollback/guard-rows.jsonl` |

Each failed stable row was sent about 30 s before it ended (`sent` and `ended` in `promote/guard-rows.jsonl`), the length of the default grace period, which is consistent with a connection held by a pod that was going away.
That reading is the design doc's; this archive shows the rows and the Deployment, not the pod's last seconds.

## What it does not show

- It does not show a fix; run `20261211T160515Z` does.
- It does not show a GPU engine; the engine is a stub (`stub://profile/...` in `promote/rollout.json`).

## Redaction

Absolute paths in the files were rewritten: the rehearsal's run directory is `<tmp>/run`, and the repository checkout is `<repo>`.
The home directory, the worktree's name, account ids, ECR hosts, host names, instance ids and public addresses are absent (grepped; none found).
Private addresses inside kind stay, since they name nothing outside the destroyed cluster: `10.244.0.9`, `10.244.0.11` (pods), `10.96.0.1`, `10.96.79.118` (services), `172.18.0.2` (the kind node) and `127.0.0.1`.
The `lkhun9311` that remains is the API group `platform.lkhun9311.github.io`, part of the project's own CRDs.
`log.txt` is the run's log.
`SHA256SUMS` lists every other file, and `sha256sum -c SHA256SUMS` from this directory checks them.
Because the paths were rewritten after the run, a checksum taken of the original files would differ.
