# GPU time on the invoice, and a day whose run was missed

Registered 2026-12-30, before any code. Part of #1190.

## Question

Can a tenant's invoice carry the GPU time the meter recorded, and can a day the schedule never ran still get exactly one invoice?

## What exists

| Piece | State on dev |
|---|---|
| `internal/gpumeter` | Records one row per GPU pod in a SQLite ledger and the time of the last complete list. It keeps no history of when it was listing, so a reader cannot tell a quiet hour from an hour the meter was down. Nothing serves the ledger over the network. |
| Operator flag `--gpu-meter-ledger-path` | Set by no manifest under `config/`. |
| `services/billing` | Rates token rows only. A scheduled run rates yesterday, then retries invoices of the last 7 days that are not final. A day with no invoice row is never found. |
| Invoice uniqueness | Primary key and an exclusion constraint on (tenant, window), and the Spring Batch JobRepository refuses a second running execution of the same parameters. |

## Decision

The work is two parts, and the first is finished before the second starts.

### Part 1: a missed day

- A table `tenant_billing_starts (tenant_id, start_day)` holds the first UTC day a tenant is billed for.
- The migration seeds it from existing invoices: the UTC day that holds the tenant's earliest window start.
- A scheduled run reads the row. For a tenant without one it inserts `billing.run.start-day`, or the day of an earlier invoice when that is earlier. With neither it refuses the tenant by name and rates nothing for it, because a start taken from the first night that happened to run would hide the nights before it.
- The row can only move to an earlier day, and it cannot be deleted; a trigger enforces both.
- A trigger on `invoices` refuses a new invoice whose window begins before the tenant's start day, whatever launched the job. It takes a per-tenant advisory lock that the start-day insert also takes, so the two cannot pass each other. A second trigger refuses any change of an invoice's tenant or window.
- A scheduled run rates, in this order: yesterday, then every closed UTC day from the start day that no invoice overlaps (oldest first), then the not-final invoices.
- A not-final invoice is retried while its window or its creation is inside the retry horizon, so a catch-up of an old day that failed gets the same nights of retries as a fresh day.
- A day that an invoice overlaps only in part is not rated and fails the run by name, because rating it whole would bill rows twice and skipping it silently would lose the rest.
- A catch-up day is an ordinary `rateUsageJob` launch, so its idempotence and its refusal of a concurrent twin are the ones the job already has.
- A run with `--from` and `--to` does only what it was asked, as before.

### Part 2: GPU-seconds as a line of their own

- **Coverage.** The meter ledger gains `meter_coverage` spans (schema version 3, and a version 2 file is migrated in place with no span, so its past is uncovered). A complete list extends the latest span when it comes within `--gpu-meter-max-list-gap` (default four intervals) of that span's end, and starts a new span otherwise. Time outside every span is time the ledger cannot vouch for. A pause shorter than the gap is not a gap: a pod alive at either list is still recorded with kubelet times, and a pod that lived wholly inside the pause is the blind spot listing always had.
- **Pods the meter saw and could not time.** A terminal GPU pod whose runs lost every start, or whose finish precedes its start, has no row today. It is written to `unplaced_pods` with its creation time and first sighting, and it blocks every window that meets that span.
  A pod still waiting whose status does not account for every attempt is recorded the same way, and its span has no end until it is gone.
  An attempt the runtime could not start is reported with a start at the Unix epoch, so it is accounted for and held nothing.
  A later start removes the record only when no run is lost any more; otherwise the record stays and ends just before that start.
- **Export.** The operator serves `GET /gpu-meter/intervals?tenant=&from=&to=` on its own listener behind a bearer token file, as the gateway serves its usage ledger. An empty tenant is refused. The answer echoes the tenant and bounds and carries the metered resource, the coverage spans, the tenant's intervals and its unplaced pods that meet the window, all read in one snapshot. More rows than the limit is an error, never a truncated page. A golden file pins the JSON for both the Go writer and the Kotlin reader.
- **Class.** The GPU class of a row is the resource name the ledger meters, which is all the ledger can supply today. A class with no price at the invoice's price version is a refusal. Issue #1191 adds finer classes on another branch and is not relied on.
- **Rating.** A new step `rateGpuTime` runs before the token rows are rated. It refuses, and leaves the invoice OPEN with an INCOMPLETE record committed on its own that names every reason, unless one coverage span holds the whole window and no row is refused. Otherwise it replaces the invoice's GPU lines with one line per pod: `gpus × nanoseconds held inside the window × price`.
- **Evidence per line.** `observed` (kubelet start and finish), `running_at_window_end` (listed not terminal at or after the window's end), `list_time` (ended at an unknown moment, billed to the last list that saw it running). An open row last seen before the window's end, and a row with no end and no sighting, are refused by name. Each line keeps the ledger state it was billed on, and two flags of its own: `start_incomplete` (the time is a lower bound) and `policy_changed`.
- **Money.** The price is USD per GPU-second with at most nine decimal places. A line is `gpu_nanos × price / 10^9`, a shift of the decimal point, so it is exact at scale 18. The invoice total is the exact sum of token lines, GPU lines and adjustments, rounded once, half-even, to the cent. The invoice response gains a `gpu` part, null when GPU time was not rated.
- **Pinning.** GPU lines are rated whole on every attempt, so they do not hold an invoice at its price version: a move to another version removes them in the same transaction and the next step rates them at the new price. The move lets them go only when a meter is configured to rate them again, and a retry follows the run's version for an invoice that holds no token line. A price version in use may still gain the price of a GPU class it lacks, since an unpriced class was never billed. GPU lines of an earlier attempt are not made final when no meter is configured to rate them again. A trigger lets an invoice become final only when its GPU figures equal the sum of its GPU lines.
- **Not configured.** With no meter URL the step does nothing and the invoice's GPU figures stay NULL, which reads "not rated", not zero. With a URL, an invoice becomes final only with a GPU rating record. An invoice that was final before the URL was set stays as it is.
- **Manifests.** `config/gpu-meter` turns the meter and its export on; `billing-kind.yaml` gives the rating Job the URL and token.

## Rejected alternatives

| Alternative | Why not |
|---|---|
| Route GPU intervals through the control API (pull, store, gRPC) | A third copy and a third service for the same rows. The control API can take the same export later, when #1014 needs it. |
| Price per GPU-hour | Dividing by 3600 does not end in decimal, so every line would be rounded. |
| Read a gap from `last_complete_list` alone | It shows only the latest list, so a gap in the middle of the window is invisible. |
| Catch-up limited to the retry horizon (7 days) | A day older than that would again have no invoice and no finder. |
| Start day in configuration only | Two runs with different settings would disagree on which days are owed. |
| Bill only `observed` rows | A pod that crosses midnight would never be billed for the first day. |

## Failure cases

| Case | Result |
|---|---|
| Two runs catch up the same day at once | One invoice: the second launch is refused or finds the day final. |
| Meter down for part of the window | Invoice OPEN, INCOMPLETE record names the span, job fails. |
| Operator restarted on a fresh ledger | Coverage starts at the new file, so earlier time is a gap. |
| Meter export unreachable or answers for another window | Job fails before any GPU line is written. |
| Pod metered under no tenant | Not on any invoice; `platformctl gpu-usage` reports it. |
| Backlog longer than the Pod's deadline | The Pod is killed; the next night continues, oldest first after its own day. |

## What would refute the claim

- A second scheduled run that changes any row of `invoices`, `invoice_lines` or `invoice_gpu_lines`.
- Two invoices for one tenant-day after concurrent runs.
- A final invoice whose window has an uncovered span while a meter URL is configured.
- A GPU line whose amount differs from `gpus × held nanoseconds × price / 10^9` recomputed in integers from the line's own columns.
- An invoice whose window begins before the tenant's start day and was created after the row.

## Tests

- Gradle on Postgres 16: missed day rated once; second run changes nothing (table checksums); no day before the start; partial overlap fails by name; two concurrent catch-ups give one invoice; GPU line equals an integer recomputation; a gap keeps the invoice open and is named; unpriced class refused; final GPU lines frozen.
- Go: coverage spans across a pause; export golden; token refusal; over-limit refusal.
- Contract: the Go golden page is parsed by the Kotlin reader.
- One mutation per new guard, run and seen caught.
- Kind check `hack/gpu-invoice-kind.sh`: one simulated GPU held for a known time gives a line of that time times the price, and a span without the meter keeps the invoice open. Run once: `results/billing-e2e-kind/20261230T043124Z`.

## Review of this design, 2026-12-30

An independent read-only review (codex, sol grade, medium) gave twelve findings; each was checked against the code.

| Finding | Verdict |
|---|---|
| A complete list can vouch for a day while a terminal pod with lost starts has no row | True. `unplaced_pods` added. |
| A failed catch-up of an old day falls out of both finders | True. The retry also reads by creation time. |
| A start taken from the first night that runs hides earlier missed nights; a noon window seeds the next day | True. The start day is explicit, and the seed takes the day whole. |
| A token-only invoice finalized before the URL was set never gets GPU time | Intended, and now stated: a final invoice does not change. |
| The ledger can improve a row after the invoice froze; an end-unknown row with no sighting counts zero | Partly. The zero case is refused. A later improvement is a stated limit. |
| The price pin ignores GPU lines | True. They count as lines. |
| The total and the response would disagree | True. The response gains `gpu`. |
| The start trigger can be passed by a concurrent insert, and a window can be updated | True. Advisory lock and a key trigger added. |
| A pause shorter than the gap is not recorded | By construction. The wording now says what a gap is. |
| A gap record written in the step's transaction rolls back; token lines exist before an unpriced class is found | True. Own transaction, and the GPU step runs first. |
| The page does not echo its tenant and bounds; an empty tenant returns everyone | True. Echoed and refused. |
| A version 2 ledger cannot be opened | True. Migrated in place. |

## Review of the code, 2026-12-30

The same reviewer read the branch's diff, without running tests, and gave seven findings; each was checked against the code.

| Finding | Verdict |
|---|---|
| A terminal row with no finish and no sighting that started before the window is left out of the export | True. The export adds such a row when the list that first saw it ended was taken after the window began. |
| A retry without a meter makes GPU lines of an earlier attempt final | True. The GPU step refuses it. |
| An unplaced record outlives a later interval for the same pod | True. The record is removed once the stored interval holds every run, and until then it ends just before the stored start. |
| GPU lines hold an invoice at a version that lacks a token price | True. A move removes them, see Pinning. |
| A start day that could not be stored lets a day before the configured start be rated | True. The run leaves such a day out. |
| A list with a refused row is bridged by the next list | Half true. A refused pod that has a row keeps its last sighting and is billed to it as `list_time`, as intended. One with no row left nothing behind; it is now recorded as unplaced with the reason `refused`. |
| A day's GPU-nanoseconds can exceed 64 bits | True above about 106,700 GPUs held all day by one tenant (2^63 GPU-nanoseconds over 86,400 s). It is refused by an overflow error, not billed wrong. |

A second read of the fixed branch gave eight findings.

| Finding | Verdict |
|---|---|
| A move to another version without a meter erases GPU lines and the invoice finalizes without them | True. See Pinning. |
| A refused pod with no row disappears inside a joined span | True. See the row above. |
| Scheduled retries keep a GPU-only invoice at its version | True. See Pinning. |
| An open invoice with token lines at a version without a GPU price cannot finish | True. See Pinning. |
| A lowered list gap hides an unresolved pod from a window covered under the larger one | True. Fixed: the ledger keeps the list that first saw the pod ended, and that list is the bound. |
| A day rated as two adjacent windows makes the scheduled run fail on its own day | True, and as before this change: the run's own day is launched whole. Not fixed here. |
| The kind rehearsal counted ten checks and makes eight | True. Fixed, and the second run's Job must now have ended. |

## Limits

- A pod that lives wholly between two lists is not metered; the list gap bounds how long it can have run.
- A status shows at most two attempts, so a pod that failed to start more often than that is recorded as unplaced although it may have used no GPU.
- A pod first listed with a start and an earlier run already lost has no unplaced record; its line is marked `start_incomplete`, and a lost run in an earlier window is not reported there.
- `list_time` and `running_at_window_end` rest on the API showing the pod not terminal, which is not proof its containers ran.
- A row whose policy changed is billed to its first tenant.
- Unattributed GPU time and idle capacity are not billed.
- Without a persistent volume the ledger dies with the operator Pod, and the days before the restart cannot be finalized.
- The catch-up has no bound on how far back it goes; a start day set years back is rated day by day.
- A row whose end is known keeps its start, so a start that comes back after that leaves the pod unplaced and the earlier day OPEN.
- A GPU gap or an unplaced pod has no administrator settlement yet, so such an invoice stays OPEN.
- A `list_time` line is a lower bound pinned when the invoice became final; a finish the ledger learns later is not billed.
- The meter export is plain HTTP inside the cluster behind a bearer token, as the gateway's usage export is.
