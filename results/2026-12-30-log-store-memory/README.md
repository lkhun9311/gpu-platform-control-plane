# Memory of the log store when a collector catches up, 2026-12-30

`python3 hack/log-loss/store_memory.py` on a machine with 32 cores, three times for each row.
The store and the collector are the shipped images with the shipped memory limit and collector configuration.
Each run starts with an empty store and full log files, as after a collector was away.

| Lines waiting | CPU limit of the store | Most memory | Killed for its memory |
|---:|---|---:|---:|
| 80,000, one gateway | none | 454 to 494 MiB | 1 of 3 |
| 80,000, one gateway | 1 | 126 to 136 MiB | 0 of 3 |
| 320,000, four gateways | none | 500 to 509 MiB | 3 of 3 |
| 320,000, four gateways | 1 | 119 to 152 MiB | 0 of 3 |

The limit is 512 MiB.
With the CPU limit every line was stored, in at most 13.5 s.

The figures are of this machine: the memory grows with the cores the store may use, and a node with fewer cores needs less without a limit.
Nothing was read by anyone meanwhile, and the store held no older lines.
