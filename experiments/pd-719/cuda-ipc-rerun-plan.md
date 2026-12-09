# P/D rerun with the KV read over cuda_ipc: plan

Written before any paid session.
The 12-03 result is [`results/2026-12-03-pd-disaggregation/README.md`](../../results/2026-12-03-pd-disaggregation/README.md); its KV reads went over UCX `tcp/lo` at 103 to 223 MB/s.

## Why the 12-03 reads went over tcp/lo

Read from the bundled UCX source (v1.23.0, the version in `nixl_cu13` 1.5.2) and the 12-03 logs, not measured on an instance yet.

1. **cuda_ipc reads are off.**
   `uct_cuda_ipc_iface_get_max_get_zcopy` returns 0 when NVML reports no NVLink and `UCX_CUDA_IPC_ENABLE_GET_ZCOPY` is not `y` ("cuda-ipc get zcopy disabled as no nvlinks detected").
   NIXL's KV pull is a `ucp_get`, so cuda_ipc never entered the read protocol table and UCX emulated the read over TCP.
2. **The consumer could not see the producer's GPU.**
   Each engine ran with `CUDA_VISIBLE_DEVICES` set to its own GPU alone, and cuda_ipc maps the peer's memory into a device the process can see.
3. **Peer access itself.**
   cuda_ipc opens the peer's handle with `cuIpcOpenMemHandle(..., CU_IPC_MEM_LAZY_ENABLE_PEER_ACCESS)` on the local GPU, and the pilot's `nvidia-smi topo -p2p r` reports `NS` for every pair of the four A10Gs.
   CUDA documents that such a mapping needs peer access, so on g5.12xlarge the read is expected to stay unreachable over cuda_ipc after 1 and 2 are fixed.
   That expectation is what the first session tests.

## The change

- P/D engines get `UCX_CUDA_IPC_ENABLE_GET_ZCOPY=y` and every GPU visible with their own first (`1,0,2,3` for GPU 1), so they still run on their own GPU.
- Aggregated engines are unchanged, and so is everything else: vLLM 0.34.0, NIXL 1.5.2, the model, flags, W2, rates, SLO, seeds and the registration.
- **Guard:** after each P/D group's correctness gate, `engines.transport_guard` reads the consumer log's GPU-to-GPU read tables; unless every row is `cuda_ipc`, the session records no P/D cell and stops.
  The guard's verdict, the transports seen and CUDA's own peer-access matrix go to `transport-guard-<group>.json`.
  The guard's words are `CUDA_IPC`, `NOT CUDA_IPC` (a parsed row over another transport), `UNVERIFIED` (a table with no row or a row that did not parse), `NO GPU READ TABLE` and `NO LOG`; every word but `CUDA_IPC` refuses.
  The consumer log is rescanned after the group's cells, `transport-guard-<group>-after.json`, so a GPU read table first logged under load that is not all `cuda_ipc` stops the session there and voids that group's cells.
  The rescan includes the tables the first check already passed, so it finds a new fallback table; it does not show per transfer which transport carried a read.
  A P/D group that does not start or fails its gate also stops the session, with the guard run on the failed gate's log, since nothing would be left to pair the AGG cells with.
- The session wait logs every state probe with the CLI's error and stops after nine unreadable probes in a row, since the 12-02 seed 2 wait missed a Spot reclaim with the probe's errors discarded.

## Sessions and cost

- **Instance:** g5.12xlarge Spot (48 vCPU, the whole G and VT Spot quota), ap-northeast-2, launched by `hack/gpu-kit-session.sh` under its $3.48/h cap; only 2c was under the cap on 2026-12-07 ($3.2154/h).
- **Order:** seed 2 first, because its arm order starts with PD11, so the guard runs about a minute into the plan.
- **If the guard refuses:** the session ends after setup and one PD11 start; about 10 to 15 minutes, **about $0.6 to $0.9**, and no further session is launched.
- **If the guard passes:** seeds 2, 1 and 3, each about 2,150 s of kit like 12-03, about $2.5 to $2.8 each, **about $8 to $9 in all**, under the approved $10.
- **Before each launch:** the cost already billed plus the session's $3.9623 worst case must stay at or under $10, or the next seed is not launched.
- Spot only, no On-Demand fallback, stop on no capacity or a reclaim, self-shutdown and sweeper tag from the session, and a census at zero instances of this run's nonce after each session.

### Amendment, 2026-12-08: On-Demand

- **Why:** Seoul had no g5.12xlarge Spot capacity for 133 launch attempts between about 01:40Z and 14:15Z, with a placement score of 1 in every zone.
  The owner approved On-Demand for the three seeds that day, after an estimate of about 16,400 KRW expected and 30,760 KRW at worst.
- **Instance:** g5.12xlarge On-Demand, launched by `hack/gpu-kit-session.sh` with `MARKET=on-demand`, at the listed $6.97442/h, which the session checks against the live price before buying.
  Its worst case is $7.8644 a session, under the session's On-Demand cap of $8.00.
- **Before each launch:** the cost already billed plus $7.8644 must stay at or under $24, three worst cases, or the next seed is not launched.
- **Unchanged:** the kit, its commit, the seeds and their order, the guard and the pass rule.
  On-Demand removes the Spot reclaim as a way a session can end, and nothing else in the plan depends on the purchase option.

## Pass rule and comparison

- A session counts only with the guard at `CUDA_IPC` for PD11 and PD31, evidence returned and termination confirmed.
- With three counted seeds, the registered R1 to R4 rules are scored unchanged and compared with 12-03: goodput (R3), idle TTFT added by P/D (R2), decode stalls (R1), the TTFT-bounded rate (R4), and the per-transfer rate in MB/s.
- If the guard says `NOT CUDA_IPC`, the result is that UCX fell back to the transport it names for these reads on this instance, with the guard's tables and CUDA's peer-access matrix as the evidence, and no P/D number is reported.
- Any other refusal (`UNVERIFIED`, no table, no log, a gate failure or an engine that did not start) is reported as "could not verify the transport", with whatever the session returned, and no P/D number.

## Result, 2026-12-08: the guard refused, so no P/D number is reported

Seed 2 ran On-Demand on `i-079fc86296559adfb` in ap-northeast-2a, launched at 14:38:32Z and confirmed terminated at 14:49:28Z; evidence in [`../../hack/gpu-kit-runs/2026-12-08-pd-cudaipc-s2-od/`](../../hack/gpu-kit-runs/2026-12-08-pd-cudaipc-s2-od/).

- **Guard:** `NOT CUDA_IPC` for PD11, 108.2 s into the plan (`run/results/plan.log`).
  The consumer's UCX table for "remote memory read by ucp_get*(multi) into cuda/GPU0 from cuda" has one row, `0..inf`, software emulation over `tcp/lo` (`run/results/transport-guard-PD11.json`).
- **Why the transport is not cuda_ipc on this instance:** CUDA reports no peer access for any of the 12 ordered pairs of the four A10Gs (`peer_access` in the same file), and `nvidia-smi topo -p2p r` reports `NS`, not supported, for every pair (`run/results/topo-p2p-r.txt`).
- **Reading, as the pass rule registers it:** UCX fell back to `tcp/lo` for these reads on this instance, so the 12-03 P/D figures were measured over loopback TCP and this rerun cannot replace them with cuda_ipc ones on g5.12xlarge.
- **No further seed was launched**, as the guard requires.
- **Cost:** 10 min 56 s at $7.04272/h all in, about $1.28, against the amended $24.
