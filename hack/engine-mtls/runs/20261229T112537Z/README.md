# Engine mutual TLS on kind, run of 2026-12-29T11:25:37Z

One run of [`hack/engine-mtls-kind.sh`](../../../engine-mtls-kind.sh) at commit `e9ac3cd2f`, from a clean checkout, on a kind cluster named `mtls` that the run created and deleted.
No GPU and no cloud resource was used.
The result page is [results/2026-12-29-engine-mtls-kind](../../../../results/2026-12-29-engine-mtls-kind/README.md).

## Files

| File | What it is |
|---|---|
| [`summary.json`](summary.json) | the commit, the count of uncommitted files, the ten checks with the facts each was decided on, and the verdict |
| [`checks.jsonl`](checks.jsonl) | the same checks, one line each, as the script appended them |
| [`results/long.json`](results/long.json) | what the client read of the stream that ran through the renewal |
| [`results/cut.json`](results/cut.json) | what the client read of the stream whose engine was killed |
| [`commit.txt`](commit.txt) | the commit the images were built from |

## What was changed before commit

The engine Pod's address is replaced by `<pod>` in `summary.json` and `checks.jsonl`, in the six error texts of the `direct` check.
Nothing else was changed.
The script's log and the operator's and the gateway's logs are not kept here, because they hold cluster addresses on most lines.

## Command

```
CLUSTER=mtls OUT=<directory outside the repository> hack/engine-mtls-kind.sh
```

It ran under the shared kind lock and a 12 GiB memory claim, and took 9 minutes 46 seconds.
An earlier run the same day at `4d124bf40`, before the engine Pod's identity and the count of `[DONE]` lines were checked, passed its ten checks too; its files are not kept.
