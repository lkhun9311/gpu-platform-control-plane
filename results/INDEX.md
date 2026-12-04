# Results index

Every measured result in this repository, oldest first, with failures and inconclusive answers left in.
Each number is copied from its record, with the condition it was measured under; the record is the authority.
"Verdict" is the record's own word where it registered one, and a plain description where it did not.

Where it ran:

- **A10G**: a rented AWS GPU instance (NVIDIA A10G, 24 GB), usually a g5.xlarge Spot instance, for minutes to hours.
- **EKS**: a short-lived AWS EKS cluster built and destroyed in the same session.
- **kind**: a local Kubernetes-in-Docker cluster, with a CPU stub or simulated GPUs; no real GPU.

The six strongest results have their own page with a chart: see [the list at the end](#result-pages).

| Date | Question | Key number, and its condition | Verdict | Where | Record |
|---|---|---|---|---|---|
| 2026-09-03 | Does a KV-cache-aware admission guard protect a premium tenant's latency? | Missed its pre-registered premium-tail target; the KV signal it was named for never fired at this load | Negative; the harness declared the run invalid | A10G | [write-up](../hack/m5d-writeup.md), [docs/19](../docs/19_PROJECT_RECORD.md#contention-and-the-admission-guard-in-brief) |
| 2026-09-06 | Can the queue lab see that a GPU was really used, not just reserved? | 8 runs on four A10Gs, all accepted with device use observed; owner wait separated by 28.8 s there against 29.0 s on kind. Nine sessions cost about $3.90 in all | Reading 1 MET | A10G (g5.12xlarge, 4 GPUs) | [spec](../docs/superpowers/specs/2026-09-05-the-device-was-never-observed.md), [docs/19](../docs/19_PROJECT_RECORD.md) |
| 2026-09-06 | Does reserved GPU time track real GPU use? | Two arms reserved 51.084 and 50.802 GPU-seconds, but the card was busy 48.115 and 12.193 device-seconds: a factor of four, invisible to reservation | Measured as registered | A10G | [docs/11 Finding 1](../docs/11_WHAT_THIS_MEASURED.md#finding-1--reservation-does-not-track-use-and-the-gap-reached-4x-for-a-workload-programmed-to-idle-three-quarters-of-the-time) |
| 2026-09-13 | Does splitting a GPU between two tenants protect the victim? (pilot) | Victim p99 27.2x isolated when shared, 14.5x when split; two repetitions, 68-token prompts | Superseded by the 2026-10-02 rerun; the two loads must not be combined | A10G | [docs/19](../docs/19_PROJECT_RECORD.md#the-earlier-three-arm-pilot-and-why-it-is-not-the-headline) |
| 2026-09-18 | Can the EKS cluster be created and destroyed cleanly? | 96 resources created and all 96 destroyed; one t3.large, no GPU | Clean cycle; the Argo CD steps were skipped (runner could not reach the API) | EKS | [record](../hack/eks-cluster-cycle-20260918.md) |
| 2026-09-24 | Does the platform report a job as running when no node can take it? | A 2-GPU job on fragmented nodes was unschedulable 5 of 5 times, yet its status said `Running` in 145 of 145 samples over 179.1 s | Defect found; fixed 2026-09-25 | kind | [docs/11 Finding 6](../docs/11_WHAT_THIS_MEASURED.md#finding-6--the-platform-reports-a-job-it-never-placed-as-running) |
| 2026-09-25 | Does the GitOps path install itself on a fresh EKS cluster? | All six pre-registered bars met; cluster destroyed 25 minutes later | Bars met; the session's own FAIL was wrong (a stale tag listing), and the teardown was confirmed by hand | EKS | [spec](../docs/superpowers/specs/2026-09-25-gitops-rehearsal-on-clean-kind.md) |
| 2026-09-30 | Does the SQLite ledger project a real run, and only once? | `seen=1 written=1 events-new=3`; a second pass `events-already=3` | Idempotent on one run | kind | [record](../hack/ledger-first-projection.md) |
| 2026-10-01 | How much does one noisy tenant slow another on a shared GPU? | Victim TTFT p99 174 ms alone, 3,998 ms shared: **23.0x**; five repetitions, 23,274 of 23,275 premium requests completed | Measured (contention, not isolation) | A10G | [page](2026-10-01-noisy-neighbor/README.md), [docs/19](../docs/19_PROJECT_RECORD.md#the-frozen-contract-run) |
| 2026-10-02 | Same question, at the frozen longer prompt: does splitting the card help? | Split card (time-slicing) 14,868 ms against shared 4,001 ms: worse than not splitting | **INCONCLUSIVE** | A10G | [docs/19](../docs/19_PROJECT_RECORD.md#the-earlier-three-arm-pilot-and-why-it-is-not-the-headline) |
| 2026-10-09 | Can the gateway run more than one replica with in-memory rate limits? | Two replicas admitted 68 requests against a bound of 34.90, 1.95x, in 3 of 3 repetitions | VALID; so the gateway runs one replica | kind | [experiment](../experiments/gateway-replica-limit/README.md) |
| 2026-10-12 | Can the platform serve a real request on EKS end to end? | One streaming request answered 200 by a vLLM engine on an A10G, under HoldCap; after the engine Pod was deleted, status returned 173 s later and a second request passed | All six bars shown; one request at a time, not operation | EKS + A10G | [record](../hack/eks-serve/runs/20261012T095840Z/README.md) |
| 2026-10-15 | Does HoldCap admission cut the premium tenant's tail on EKS? (runs 1 and 2) | Runs 1 and 2, against an Off that bound no priority | **Not met** (run 1: one refusal; run 2: contender median 1.505x on block 852) | EKS + A10G | [run 1](../hack/eks-serve/holdcap-study/runs/20261015T050622Z/README.md), [run 2](../hack/eks-serve/holdcap-study/runs/20261015T225425Z/README.md) |
| 2026-10-21 | Same question, against an Off that binds priority by tier (run 3) | Premium TTFT p99 cut to **0.280, 0.283 and 0.305** of Off's (limit 0.85); every contender completed, median 1.26 to 1.38x Off's (limit 1.5) | Observed on these traces | EKS + A10G | [page](2026-10-21-holdcap-eks/README.md), [run 3](../hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md) |
| 2026-10-21 | Is a distributed job with only one rank placed reported correctly? | Status said `Running` for 598.1 of 598.1 s while one rank had no node, holding 2 GPUs of quota | Defect found; fixed 2026-10-21, re-measured 2026-10-23 | kind | [docs/11 Finding 10](../docs/11_WHAT_THIS_MEASURED.md#finding-10--a-distributed-job-with-one-rank-placed-is-reported-running-and-holds-its-whole-quota-and-a-readiness-timeout-bounds-the-hold-but-not-the-report) |
| 2026-10-22 | Do two training ranks on two GPU nodes run one synchronised NCCL step through Kueue? | Smoke cell and all four arms passed; both ranks reported w = 0.4000000059604645; about $1 | PASS (not a throughput figure; nodes were in two zones) | EKS + 2x A10G | [experiment](../experiments/multi-pod-ddp/README.md#run-3-hackmulti-pod-ddp-eks-20261022t004202z-the-smoke-cell-and-all-four-arms-pass-under-the-nccl-profile) |
| 2026-10-26 | GPU fault reaction, first paid run | The job image could not be imported onto the node; no repetition ran | **REFUSED** | A10G (kind on EC2) | [spec](../docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md#result-2026-10-26-run-1-is-refused-because-the-job-images-archive-could-not-be-imported-onto-the-kind-node) |
| 2026-10-27 | Does the platform detect, taint and move work off a GPU with an injected fault? (run 2) | Xid 79 and ECC DBE each reacted 5 of 5; controls quiet 5 of 5; the stale-latched check failed (the exporter could not return to the tainted node) | RESULT; stale-latched **FAIL** | A10G (kind on EC2) | [spec](../docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md#result-2026-10-27-run-2-is-a-result-both-fault-arms-reacted-inside-every-bound-and-the-latched-stale-check-failed-because-the-platforms-own-taint-kept-the-exporter-off-the-node) |
| 2026-10-28 | Does prefix-aware routing lower the latency tail across two engines? | Prefix-cache hit ratio 0.819 to 0.831 against at most 0.554, but in block `shared-942` the TTFT p99 was 3,139.0 ms against RoundRobin's 2,577.0 | **NOT MET** | EKS + 2x A10G | [spec](../docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md#run-2-2026-10-28-twelve-cells-not-met-in-shared-942) |
| 2026-11-01 | GPU fault reaction run 3: after the fix, does the node also come back into service? | Detected in 1.634 s (Xid 79) and 1.666 s (ECC) median, 5 of 5 each; a CUDA job ran on the cleared card | RESULT; recovery PASS | A10G (kind on EC2) | [page](2026-11-01-gpu-fault-reaction/README.md) |
| 2026-11-04 | Does a 2-rank training job resume from its checkpoint after injected faults? | Resumed in 8 of 8 faults with the reference run's final parameters; recovery median 37.7 s to 411.2 s by fault kind | All 8 ACCEPTED | EKS + 3x A10G | [page](2026-11-04-distributed-restart-eks/README.md) |
| 2026-11-06 | Why did a rank kill take 47 s to recover? | Core limit 0: median 8.7 s; inherited core limit: 46.9 s; three each | H2 SUPPORTED, after an earlier hypothesis was REFUTED | EKS + 3x A10G | [record](../hack/distributed-restart-eks/2026-11-06-corelimit/README.md) |
| 2026-11-06 | Can memory-limit failures be told apart on Kubernetes? | Five cases, 15 of 15 as registered | As registered | kind | [results](../experiments/linux-diagnosis/README.md) |
| 2026-11-07 | Can network failures be told apart from a client-side capture? | Seven cases, 21 of 21 | As registered | kind | [results](../experiments/network-diagnosis/README.md) |
| 2026-11-07 | Do the per-tenant boundaries (RBAC, NetworkPolicy, Pod Security, queue selector) hold? | 23 of 23 checks | As registered | kind (Calico) | [design](../docs/superpowers/specs/2026-11-07-tenant-boundary-design.md) |
| 2026-11-07 | Does Slurm on EC2 isolate GPUs and requeue a job off a faulted node? | B1 4 of 4, B2 3 of 3, B3 2 of 2, B4 requeued and resumed; run 1 scored every check NOTRUN | Run 2 as registered; run 1 NOTRUN | EC2 + 2x A10G | [run 2](../hack/slurm-ec2-20261107T190644Z/README.md) |
| 2026-11-22 | Can several gateway replicas share one tenant rate limit? | Three replicas admitted 64 with a shared Redis store and 192 with per-Pod buckets, against a one-bucket bound of 64.90; 3 repetitions | As designed | kind, CPU stub | [page](2026-11-22-gateway-shared-ratelimit/README.md) |
| 2026-11-22 | Does a serving alert reach a receiver? | Firing notification received 367.2 s after the fault started; resolved 297.7 s after it ended; one of each | Delivered | kind, CPU stub | [record](../hack/gateway-alert-delivery.md) |
| 2026-11-23 | How much load does one A10G take, and does it recover from overload? | Highest stable pilot rate 8 req/s in both sessions; the 150 s saturation stage at 8 req/s did not hold; recovery 60 s after a 12 req/s overload | Measured; saturation **did not hold** | A10G | [page](2026-11-23-a10g-capacity/README.md) |
| 2026-11-23 | Does CI catch a bad serving release and restore the last good one? | Slow-first-content and never-Ready candidates failed and were restored; a corrupted saved spec failed the self-test as it must | Passed in CI | kind, CPU stub (CI) | [design and scope](../hack/serving-release.md) |
| 2026-12-02 | Does the per-tenant usage ledger count what the backend served? | 510 requests in the ledger and 510 at the stub; input tokens equal (229,929); 0 lost records | Counts equal | kind, CPU stub | [capture](../hack/usage-ledger-kind/20261202T143311Z/result.json) |
| 2026-12-04 | Do attacks through the real gateway get past the tenant boundary? | Every attack refused, and every check failed with its protection removed: 92 of 92 records | PASS | kind (Calico) | [attacks](../hack/tenant-boundary/2026-12-04-attacks/README.md) |

Release verification is dated by its pull request's merge (#677, 2026-11-23); the usage-ledger capture predates the ledger's schema version 2 ([docs/05](../docs/05_LLM_SERVING_GATEWAY.md#usage-ledger)).
Nothing here has served production traffic or run in a high-availability setup.

## Result pages

| Result | Where |
|---|---|
| [One noisy tenant slows another 23.0x](2026-10-01-noisy-neighbor/README.md) | A10G |
| [HoldCap admission protects the premium tail](2026-10-21-holdcap-eks/README.md) | EKS + A10G |
| [GPU faults detected and work moved, then the node returns](2026-11-01-gpu-fault-reaction/README.md) | A10G (kind on EC2) |
| [Training resumes from checkpoint in 8 of 8 faults](2026-11-04-distributed-restart-eks/README.md) | EKS + 3x A10G |
| [One shared rate limit across gateway replicas](2026-11-22-gateway-shared-ratelimit/README.md) | kind |
| [Capacity, overload and recovery on one A10G](2026-11-23-a10g-capacity/README.md) | A10G |
