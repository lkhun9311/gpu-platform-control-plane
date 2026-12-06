An inference gateway for a team sharing GPUs allows the team to efficiently manage and distribute GPU resources among multiple tasks or models in real-time, optimizing performance and ensuring that no GPU is underutilized, thereby maximizing productivity and resource utilization.

<details>
<summary>Gateway diagnostics</summary>

| Request | | Timing | |
|:--|:--|:--|:--|
| Tenant | `team-a` | Gateway first content | 27 ms |
| Replica | `qwen-a` | Admission wait | 0.0 ms |
| Routing | Prefix affinity: new prefix, least busy replica | Output tokens | not reported |
| Trace | not traced | Status | 200 |

*Gateway first content is the time from the gateway receiving the request to it sending the first token on, measured at the gateway, not in your browser.*

</details>