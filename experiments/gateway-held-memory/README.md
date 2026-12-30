# Memory of one request held by the gateway

Issue #1154 asks what one request in flight costs a gateway replica, with short and with 1 MB bodies, streaming and not.
This directory holds the rows of that measurement and the script that turns them into figures.
It ran on one development machine on 2026-12-30.
No cluster and no GPU took part.

## Method

The measurement is `TestHeldRequestMemory` in `internal/gateway/heldmemory_test.go`.

- The gateway runs alone in a child process, so the clients and the engine stub are outside the memory that is read.
- Every cell and repetition starts a new child, because resident memory does not fall when a heap shrinks.
- The child first serves 20 requests of the cell's body that complete, and is then read with nothing held: the `base` row.
- The parent opens n connections, sends n requests and waits until the gateway reports n held and the engine stub reports n arrived.
- For the upload cells the parent keeps back part of the body, and waits until the gateway reports n held and the stub reports none.
- One second later the child is read again: the `held` row.
- The run stops without writing the row when that state is not reached within 60 s.

A reading is taken by the child itself: `HeapInuse`, `StackInuse` and `Sys` from the Go runtime, resident memory from `/proc/self/statm`, then `HeapInuse` again after a forced collection as `heap_live`.

```
GATEWAY_HELD_MEMORY_OUT=$PWD/experiments/gateway-held-memory/rows-20261230.tsv \
  go test ./internal/gateway -run '^TestHeldRequestMemory$' -count=1 -v
python3 -I experiments/gateway-held-memory/summarize.py experiments/gateway-held-memory/rows-20261230.tsv
```

## Result

`rows-20261230.tsv` has the two readings of every repetition.
`summarize.py` prints (held - base) / n for each repetition, in bytes per held request.

| Cell | Rep | n | Heap live | Stacks | Resident |
|---|---|---|---|---|---|
| short-plain | 1 | 500 | 39256 | 32965 | 46014 |
| short-plain | 2 | 500 | 44106 | 34931 | 59015 |
| short-plain | 3 | 500 | 40780 | 35914 | 59146 |
| short-stream | 1 | 500 | 77185 | 31457 | 73638 |
| short-stream | 2 | 500 | 76694 | 30278 | 68051 |
| short-stream | 3 | 500 | 76202 | 31326 | 75325 |
| 1mb-plain | 1 | 100 | 1057915 | 39322 | 1396081 |
| 1mb-plain | 2 | 100 | 1057915 | 38666 | 1979474 |
| 1mb-plain | 3 | 100 | 1058570 | 38339 | 1401078 |
| 1mb-stream | 1 | 100 | 1095926 | 36700 | 2379981 |
| 1mb-stream | 2 | 100 | 1093960 | 37356 | 1229865 |
| 1mb-stream | 3 | 100 | 1097400 | 36700 | 1390838 |
| 1mb-upload-half | 1 | 100 | 574505 | 17039 | 454410 |
| 1mb-upload-half | 2 | 100 | 574177 | 17039 | 437658 |
| 1mb-upload-half | 3 | 100 | 571884 | 18022 | 500326 |
| 1mb-upload-last-byte | 1 | 100 | 1219379 | 18022 | 1108378 |
| 1mb-upload-last-byte | 2 | 100 | 1229701 | 19661 | 1119355 |
| 1mb-upload-last-byte | 3 | 100 | 1221755 | 18350 | 1137459 |

The short body is 100 bytes and the 1 MB body is 1,000,000 bytes, under the gateway's limit of 1 MiB.
`plain` is a request whose engine has not answered, and `stream` is one whose engine sent its first frame and then nothing.
A held request has four goroutines in the gateway in the `plain` and `stream` cells: the rows read 2006 goroutines with 500 held and 8 with none.

## Limits

- One machine, one Go version, default `GOGC` and no `GOMEMLIMIT`; the rows' second line records them.
- The gateway reads keys and policies from a fake client, so the `base` rows are not a cluster replica's idle memory.
- The stub holds each request, so requests in an admission hold, in a retry or mid-stream at full speed were not measured.
- Resident memory includes pages the runtime freed and has not returned, so in the 1 MB cells it varies between repetitions by up to 1.15 MB per request.
- In the upload-half cell resident memory rose by less than the live heap, because the warm-up had already left freed pages in the process.
- Three repetitions show the spread and are too few for an interval.
- This says what a held request costs and does not say that held requests are what killed the replica in `gwha-run-2`; the run in `hack/gateway-ha/replica-memory-kind.sh` is for that.
