# One key, one stream, two ledgers: the control API, gateway, operator and usage ledger in one run

## What was asked

Each piece had its own kind evidence: the Spring control API ([#766](https://github.com/lkhun9311/gpu-platform-control-plane/pull/766)), the gateway's usage ledger ([#740](https://github.com/lkhun9311/gpu-platform-control-plane/pull/740)) and the operator's stub serving.
Does one run show them working together, per request, and what does each part see when the engine dies under a live stream?

## Setup

- **Where:** a throwaway single-node kind cluster, CPU stub engine, no GPU; 2026-12-06, two runs of the final harness (each record's `run.json` names its commit).
- **Path:** control API (Spring Boot, Postgres) issues the key and writes its hash to the gateway's key Secret; the Go gateway serves the stream; the stub runs behind an InferenceDeployment the operator manages; the gateway's SQLite ledger is pulled into the control API's append-only Postgres ledger.
- **Load:** after the gateway accepts the new key (one probe each time here), 60 streamed chat completions (64 tokens each, 4 at a time) on tenant `e2e`; then a revoke; then 100 issue-and-revoke rounds on tenant `probe`; then one 600-token stream whose engine Pod is deleted after its 20th content event.
- **Scoring:** [`score.py`](../../hack/e2e-kind/score.py) joins each authenticated `e2e` request id (streams and probes) across both ledgers, searches every row for the refused ones, and fails on any missing step, missing or empty required artifact, or `e2e` row nobody sent; its tests and 48 mutants run in CI, and every record is scanned with the repository's gitleaks rules.

## Result

| Step | Run 1 (`051502Z`) | Run 2 (`051725Z`) |
|---|---|---|
| Key stored | Hash in the Secret and in `api_keys` (matched on an 8-hex label; the record keeps no key, prefix or full hash); plaintext (or its base64) 0 times in the Secret and in a 138 kB `pg_dump` | same |
| Streams served | 60 of 60: 200, `[DONE]`, engine usage | same |
| Ledger, tenant `e2e` | 65 requests sent with an accepted key (62 streams, 3 probes to a model nobody serves), 65 gateway rows, 65 Postgres rows, one per request id, same entry id in both | same |
| Tokens, the 60 main streams | Ledger 540 in / 3,840 out = the engine usage the client parsed; stub served 60 = client's 60 | same |
| Reconciliation and replay | Matched, 0 lost, 0 conflicts; a full replay of all 165 gateway rows inserted 0 | same |
| Revoke, main key | First 401 18.6 ms after the revoke was sent; 20 more probes and a real stream all 401; none left a row in either ledger, under any tenant | 25.2 ms; same |
| Revoke to first 401, 100 rounds | p50 15.1 ms, p90 21.8, p99 28.3, max 30.0 | p50 13.5 ms, p90 19.5, p99 25.3, max 28.8 |
| Engine Pod killed mid-stream | Client: HTTP 200, 22 content events, then the stream ended: no `[DONE]`, no `finish_reason`, no error event, no transport error | same, 21 events |
| Ledger for that stream | One row in each ledger: `cut_short` (`upstream_aborted`), 22 content events, accuracy `estimated`, 0 tokens, no cost | same, 21 events |
| Recovery | Pod replaced; the next stream on it completed | same |

The 100-round revoke figure agrees with the control API's own rehearsal (p99 29.0 ms, n=100, 2026-12-04); it was measured again here rather than copied.

## What this shows, and two things it found

- A request can be followed from key to ledger row: the id the client sent with an accepted key is the same row in the gateway's ledger and in Postgres, with the same entry id and counts, and no row exists that the client did not cause.
- **A stream cut by an engine death looks finished to a careless client.** The gateway had sent 200 before the first token, and it ends the stream without an error event; only the missing `[DONE]` and `finish_reason` tell the client. A client that checks neither takes a truncated answer as whole.
- **The cut stream carries no cost.** The ledger records it honestly (`cut_short`, 21 or 22 events, accuracy `estimated`), but tokens are 0 and cost is null (no price, which the report keeps apart from 0), because the stub sends usage only at the end and the ledger keeps counted events apart from tokens by design (#740). Pricing from events is a policy decision, not done here.

## What this does not show

- Billing: the ledgers are request metering, reconciled between the gateway and Postgres.
  A record lost inside the gateway before it is written (a full queue, a batch that fails three times, a gateway killed with records still queued) never reaches Postgres; the gateway counts the first kinds in `gpuaas_gateway_usage_records_lost_total`, but that count is per process, so a killed gateway's losses are not reported, and this run did not kill the gateway.
- A real engine or GPU: the stub sends one token per event and usage only at the end; vLLM's behaviour on a kill may differ.
- More than one node, more than one gateway replica, or a network between the client and the cluster: requests went to NodePorts on 127.0.0.1.
- Load: 60 streams 4 at a time, not a capacity figure.

## The same check on EKS, 2026-12-11

The harness ran once on a disposable EKS cluster with images from ECR, a Postgres volume on EBS (gp3) and the same CPU stub engine, and scored PASS ([record](../../hack/e2e-kind/runs/20261211T125813Z/verdict.json)).
All 65 authenticated requests have one row in each ledger with the same entry ids, the 22 refused probes left none, and the replay inserted 0 of 165.
Revoke to first 401 was p50 70.5 ms and p99 130.1 ms over 100 rounds.
These went through `kubectl port-forward`, so they include the API server's tunnel and are not comparable with the kind figures above.
The stream whose engine was killed got 42 events, then an `upstream_aborted` error event and no `[DONE]`, and the ledger recorded it as `cut_short` with an estimated count.
The kind runs above sent no such error event.
The session's cost was not recorded; it also held the [OpenTelemetry check](../2026-12-11-otel-eks/README.md), whose page says what the teardown found.

## Raw record

- [Run 1](../../hack/e2e-kind/runs/20261206T051502Z/verdict.json) and [run 2](../../hack/e2e-kind/runs/20261206T051725Z/verdict.json), each directory with the client rows, both ledger exports, the revoke rows and `log.txt`.
- Nine earlier passing runs of earlier harness versions, each PASS under the scorer of its own commit; the final scorer refuses them, because each lacks a step added later (the gitleaks scan of the record, and in the first five the wait for the gateway to accept a new key).
  Their key hashes were cut to the same 8-hex labels and the key prefixes dropped before publication.
  Revoke p99 at n=100: 23.8, 23.6, 23.5, 23.4, 25.9, 24.6, 29.7 and 22.5 ms ([032725Z](../../hack/e2e-kind/runs/20261206T032725Z/verdict.json), [033117Z](../../hack/e2e-kind/runs/20261206T033117Z/verdict.json), [033820Z](../../hack/e2e-kind/runs/20261206T033820Z/verdict.json), [034220Z](../../hack/e2e-kind/runs/20261206T034220Z/verdict.json), [034948Z](../../hack/e2e-kind/runs/20261206T034948Z/verdict.json), [035214Z](../../hack/e2e-kind/runs/20261206T035214Z/verdict.json), [035836Z](../../hack/e2e-kind/runs/20261206T035836Z/verdict.json), [040114Z](../../hack/e2e-kind/runs/20261206T040114Z/verdict.json)); the first, [032302Z](../../hack/e2e-kind/runs/20261206T032302Z/verdict.json), ran 30 rounds (max 33.9 ms).
- Two first attempts failed before any measurement on harness defects (a newline in a generated password, the Kueue webhook not yet answering); their records were not kept.
- How to run it: [hack/e2e-kind/README.md](../../hack/e2e-kind/README.md).
