# Which gateway log lines are lost in a failure: the third registered run

`hack/log-loss/run.sh` on kind at `fbb2c4417892da6a3d6cd33347d3bf0f1649651c` with no uncommitted file, three repetitions of eight cells, on 2026-12-30.
The table and what it means are in [the design](../../docs/superpowers/specs/2026-12-28-lost-log-lines-design.md#the-third-registered-run), and the rules are in [the registration](../../docs/superpowers/specs/2026-12-28-log-loss-registration.md).

`score.txt` is the scorer's output as the run wrote it: the figures of every cell, the table and the verdict.
`provenance.txt` names the commit and the node image.
The request rows, ledgers and stored lines are left out because they hold 2.6 GB, so the score cannot be recomputed from this folder alone.
`SHA256SUMS` lists all of them.

The scorer was made stricter after the run: once the store has answered, a question that fails no longer counts as watching it.
The 15 s that may pass between two looks at the store also run to the end of the next one now, and not to its start, and they count from the start of a fault instead of its tenth second.
The run was scored again from the same evidence, and every verdict stayed the same.
`score.txt` came out the same to the byte.
