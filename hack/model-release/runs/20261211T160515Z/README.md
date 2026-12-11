# model release rehearsal on kind, 2026-12-11T16:05Z (result: pass)

Run by `hack/model-release/rehearse-kind.sh` on kind, at commit `5843a583811a407aef65d60b3723838b4d7f77f8` (`summary.json` `.commit`; the log's first lines say `dirty files: 0`), which holds the drain fix.
That id is the one that actually ran.
The branch was rebased onto `origin/dev` afterwards, so the id no longer resolves to a commit on the branch.
The directory name is the UTC time of `refs/committed.json`, the first file the run wrote.

It repeats run `20261211T153526Z`, which failed with 2 of 42 stable requests answered 502 during the promote roll.

## Result

`summary.json` `.result` is `pass`; both scenarios pass.

| figure | value | source |
|---|---|---|
| promote scenario result | pass | `summary.json` `.scenarios[0].result` |
| rows sent during the promote window | 1328 | `promote/guard.json` `.rows`; 1328 lines in `promote/guard-rows.jsonl` |
| stable rows | 998 | `promote/guard.json` `.stableRows`; rows with `backendHeader` `serving/stub-chat` in `promote/guard-rows.jsonl` |
| stable failures | 0 of 998 | `promote/guard.json` `.stableFailures`; no row of `promote/guard-rows.jsonl` has a `status` other than 200 |
| window covered | true | `promote/guard.json` `.covered` |
| stable successes before the action's start and at or after its end | 27 and 90 | `promote/guard.json` `.stableOkAtOrBeforeStart`, `.stableOkAtOrAfterEnd` |
| the stable Deployment rolled | true, generation 1 to 2 | `promote/rollout.json` `.rolled`, `.generationBefore`, `.generationAfter` |
| the roll was drained | true; `drainSeconds` 30, `graceSeconds` 60 | `promote/rollout.json` `.drained`, `.drainSeconds`, `.graceSeconds`; the Deployment has a `preStop` sleep of 30 s and `terminationGracePeriodSeconds` 60 in `promote/stable-after-deployment.json` |
| rollback scenario result | pass | `summary.json` `.scenarios[1].result` |
| rollback stable failures | 0 of 632 | `rollback/guard.json` `.stableFailures`, `.stableRows` |
| rollback rows that failed | 0 of 636 | `rollback/guard.json` `.failures`, `.rows` |

## What it does not show

- The engine is a stub (`stub://profile/...` in `promote/rollout.json`), so it says nothing about a GPU engine's own shutdown.
- The stable Deployment has one replica, as in the failing run, so this is the same shape that failed there.

## Redaction

Absolute paths in the files were rewritten: the rehearsal's run directory is `<tmp>/run`, and the repository checkout is `<repo>`.
The home directory, the worktree's name, account ids, ECR hosts, host names, instance ids and public addresses are absent (grepped; none found).
Private addresses inside kind stay, since they name nothing outside the destroyed cluster: `10.244.0.9` to `10.244.0.12` (pods), `10.96.0.1` (a service), `172.18.0.2` (the kind node) and `127.0.0.1`.
The `lkhun9311` that remains is the API group `platform.lkhun9311.github.io`, part of the project's own CRDs.
`log.txt` is the run's log.
`SHA256SUMS` lists every other file, and `sha256sum -c SHA256SUMS` from this directory checks them.
Because the paths were rewritten after the run, a checksum taken of the original files would differ.
