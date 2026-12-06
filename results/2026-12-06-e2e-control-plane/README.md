# One key, one stream, two ledgers: the control API, gateway, operator and usage ledger in one run

## What was asked

Each piece had its own kind evidence: the Spring control API ([#766](https://github.com/lkhun9311/gpu-platform-control-plane/pull/766)), the gateway's usage ledger ([#740](https://github.com/lkhun9311/gpu-platform-control-plane/pull/740)) and the operator's stub serving.
Does one run show them working together, per request, and what does each part see when the engine dies under a live stream?

## Setup

- **Where:** a throwaway single-node kind cluster, CPU stub engine, no GPU; 2026-12-06, two runs at commit `1ffd5ca2`.
- **Path:** control API (Spring Boot, Postgres) issues the key and writes its hash to the gateway's key Secret; the Go gateway serves the stream; the stub runs behind an InferenceDeployment the operator manages; the gateway's SQLite ledger is pulled into the control API's append-only Postgres ledger.
- **Load:** after the gateway accepts the new key (one probe each time here), 60 streamed chat completions (64 tokens each, 4 at a time) on tenant `e2e`; then a revoke; then 100 issue-and-revoke rounds on tenant `probe`; then one 600-token stream whose engine Pod is deleted after its 20th content event.
- **Scoring:** [`score.py`](../../hack/e2e-kind/score.py) joins each authenticated `e2e` request id (streams and probes) across both ledgers, searches every row for the refused ones, and fails on any missing step, missing or empty required artifact, or `e2e` row nobody sent; its tests and 45 mutants run in CI.

## Result

| Step | Run 1 (`035836Z`) | Run 2 (`040114Z`) |
|---|---|---|
| Key stored | Hash in the Secret and in `api_keys`; plaintext (or its base64) 0 times in the Secret and in a 138 kB `pg_dump` | same |
| Streams served | 60 of 60: 200, `[DONE]`, engine usage | same |
| Ledger, tenant `e2e` | 65 requests sent with an accepted key (62 streams, 3 probes to a model nobody serves), 65 gateway rows, 65 Postgres rows, one per request id, same entry id in both | same |
| Tokens, the 60 main streams | Ledger 540 in / 3,840 out = the engine usage the client parsed; stub served 60 = client's 60 | same |
| Reconciliation and replay | Matched, 0 lost, 0 conflicts; a full replay of all 165 gateway rows inserted 0 | same |
| Revoke, main key | First 401 17.5 ms after the revoke was sent; 20 more probes and a real stream all 401; none left a row in either ledger, under any tenant | 17.7 ms; same |
| Revoke to first 401, 100 rounds | p50 13.2 ms, p90 19.4, p99 29.7, max 36.5 | p50 13.2 ms, p90 18.4, p99 22.5, max 23.8 |
| Engine Pod killed mid-stream | Client: HTTP 200, 21 content events, then the stream ended: no `[DONE]`, no `finish_reason`, no error event, no transport error | same |
| Ledger for that stream | One row in each ledger: `cut_short` (`upstream_aborted`), 21 content events, accuracy `estimated`, 0 tokens, no cost | same |
| Recovery | Pod replaced; the next stream on it completed | same |

The 100-round revoke figure agrees with the control API's own rehearsal (p99 29.0 ms, n=100, 2026-12-04); it was measured again here rather than copied.

## What this shows, and two things it found

- A request can be followed from key to bill: the id the client sent with an accepted key is the same row in the gateway's ledger and in Postgres, with the same entry id and counts, and no row exists that the client did not cause.
- **A stream cut by an engine death looks finished to a careless client.** The gateway had sent 200 before the first token, and it ends the stream without an error event; only the missing `[DONE]` and `finish_reason` tell the client. A client that checks neither takes a truncated answer as whole.
- **The cut stream is billed nothing.** The ledger records it honestly (`cut_short`, 21 events, accuracy `estimated`), but tokens are 0 and cost is null, because the stub sends usage only at the end and the ledger keeps counted events apart from tokens by design (#740). Pricing from events is a policy decision, not done here.

## What this does not show

- A real engine or GPU: the stub sends one token per event and usage only at the end; vLLM's behaviour on a kill may differ.
- More than one node, more than one gateway replica, or a network between the client and the cluster: requests went to NodePorts on 127.0.0.1.
- Load: 60 streams 4 at a time, not a capacity figure.
- EKS. `run.sh` can target an existing cluster (`E2E_CONTEXT`), but no run on EKS has been made yet.

## Raw record

- [Run 1](../../hack/e2e-kind/runs/20261206T035836Z/verdict.json) and [run 2](../../hack/e2e-kind/runs/20261206T040114Z/verdict.json), each directory with the client rows, both ledger exports, the revoke rows and `log.txt`.
- Two earlier runs at `b1547d78`, before the last review fixes (a refused request's row searched under any tenant, a rerun on the same cluster); both also pass the final scorer:
  [run 1](../../hack/e2e-kind/runs/20261206T034948Z/verdict.json) (p99 25.9 ms) and [run 2](../../hack/e2e-kind/runs/20261206T035214Z/verdict.json) (p99 24.6 ms).
- Five runs before that, each PASS under the scorer of its own commit, made before the wait for the gateway to accept a new key, a stricter replay check and a whole-tree clean check.
  The final scorer refuses them, because they have no record of that wait; their figures agree with the ones above:
  [`4e794162`, 30 revoke rounds](../../hack/e2e-kind/runs/20261206T032302Z/verdict.json) (p50 18.6 ms, max 33.9 ms);
  `0bdae713` [run 1](../../hack/e2e-kind/runs/20261206T032725Z/verdict.json) (p99 23.8 ms) and [run 2](../../hack/e2e-kind/runs/20261206T033117Z/verdict.json) (p99 23.6 ms);
  `40755423` [run 1](../../hack/e2e-kind/runs/20261206T033820Z/verdict.json) (p99 23.5 ms) and [run 2](../../hack/e2e-kind/runs/20261206T034220Z/verdict.json) (p99 23.4 ms).
- Two first attempts failed before any measurement on harness defects (a newline in a generated password, the Kueue webhook not yet answering); their records were not kept.
- How to run it: [hack/e2e-kind/README.md](../../hack/e2e-kind/README.md).
