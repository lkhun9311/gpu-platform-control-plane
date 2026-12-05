# Three gateway replicas kept one tenant to one rate limit once they shared a Redis store

![Requests admitted in 60 s by arm, with the one-bucket bound](charts/admitted-requests.svg)

## What was asked

A tenant's rate limit is a token bucket in the gateway. With several gateway replicas, does each replica give the tenant its own bucket (multiplying the limit), and does a shared Redis store fix that?

## Setup

- **Where:** a throwaway single-node kind cluster, CPU stub backend, no GPU; 2026-11-22 (run 2).
- **What was measured:** requests admitted against the bound one bucket allows, 5 + 59.90 = 64.90 over the 59.90 s from first to last request.
- **Load:** one tenant at 60 requests a minute with burst 5; open loop at 10 requests a second for 60 s.
- **n:** three arms, three repetitions each.

## Result

| Arm | Replicas | Bucket store | Admitted, rep 1 / 2 / 3 | Admitted / bound |
|---|---:|---|---|---:|
| Control | 1 | memory | 64 / 64 / 64 | 0.99 |
| Per-Pod buckets | 3 | memory | **192 / 192 / 192** | **2.96** |
| Shared bucket | 3 | Redis | **64 / 64 / 64** | **0.99** |

Admitted equalled the backend's served count in every arm, and every admitted stream completed.
With Redis stopped, the default local policy kept answering with per-replica buckets and the closed policy refused with 503.

## What this does not show

- Large scale, or Redis high availability: one Redis Pod, no persistence.
- Real network latency: the latency figures in the record are loopback.
- HoldCap admission, which is not supported in this multi-replica profile.

## Raw record

[Run 2 record](../../hack/gateway-shared-ratelimit/2026-11-22-run2/README.md), with per-request rows and `score.txt`.
