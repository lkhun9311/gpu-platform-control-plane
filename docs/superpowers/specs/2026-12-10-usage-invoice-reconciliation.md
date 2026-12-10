# Usage ledger: period invoices and a reconciliation check

Date: 2026-12-10. Status: design written before the code; implemented in `internal/usage/invoice.go`, `internal/usage/reconcile.go` and `cmd/platformctl/usage.go`.

The usage ledger already says what each request consumed (`internal/usage/store.go`), and `/usage` already aggregates it by hour.
What it lacks for billing is a statement per tenant and period that a reader can check line by line, and a check that the ledger holds what the gateway counted as written.
Both are read-only tools over a ledger file or its export; neither changes what the gateway records.

## Inputs

- **A ledger file** (`-ledger PATH`): the gateway's SQLite file, opened read-only (`usage.OpenForRead`, SQLite `mode=ro`) and read page by page through `Store.After`, the same query the export serves.
  The gateway's `usage.Open` is not used, because it writes the schema into a file that lacks it and mints an identity in one that has none, so a zero-byte or unrelated file would become an empty ledger and every answer would be "nothing".
  The reader refuses a path that does not exist or is not a regular file, a file without the three ledger tables, a schema version other than this binary's, and a file without exactly one identity, and it leaves every refused file as it was.
  The SQLite URI is built from the escaped absolute path with the options set apart, because SQLite reads the name as a URI: an unescaped `?` would open another file, `#` would drop `mode=ro`, and `%` would be decoded.
  Symlinks are resolved before the path is made absolute, so the file checked is the file opened, and SQLite finds that file's own `-wal` and `-journal`.
  The file is always opened in plain `mode=ro`, never `immutable=1`, so SQLite reads rows still in a `-wal` and refuses a file whose hot rollback `-journal` needs recovery, as it does for any reader.
  An immutable open would skip both, and so could omit committed rows or read uncommitted pages; an earlier version chose it when no `-wal` sat beside the path, and a symlink or a hot journal defeated that test.
  The known limit is the price: opening a cleanly closed WAL-mode ledger read-only leaves an empty `-wal` and a `-shm` beside it (observed with the pinned driver), so the directory must be writable; point `-ledger` at a copy when it must not change or is read-only.
  The ledger file's own bytes are not changed.
- **An export** (`-export PATH`): one or more `ExportPage` documents as `GET /usage/records` answers them, concatenated.
  Every field the export writes must be present, and only `costUSD` may be null.
  Decoding alone would read a missing or null count as zero and a page without `records` as an empty ledger; an explicit `0` or `[]` stays valid.
  Every member name must be one the export writes, exactly and once, at page and at record level.
  The struct decode matches names without regard to case and keeps the last of two, so a `"Records": []` after a checked `"records"` would otherwise empty the page, and a second `outputTokens` would replace the checked one.
  A record whose seq is above its page's `maxSeq` is refused.

Every row is checked against every rule the schema's `CHECK` constraints encode: seq at least 1, a non-empty entry id, a tenant of 1 to 256 characters counted as SQLite's `length()` counts them, up to the first NUL, a request id and model of at most 256 stored bytes, a status from 100 to 599, a known outcome and accuracy, a cut-short cause exactly on a `cut_short` outcome, counts from 0 to `MaxTokens`, tokens only on engine records, content events only on estimated records, a cost only on an engine record and only with a price source, a non-negative finite cost, a refused request with neither, a start after the Unix epoch, an end the ledger's nanoseconds can hold, and `ended >= started`.
A file the schema wrote cannot break them, but an export file can be edited, so a row that breaks one is refused with its entry id, not summed.
The byte bound of an exported request id is applied to what it can have been when stored: the gateway keeps a request id's bytes as they came, and the export's JSON encoder turns each invalid byte into U+FFFD, three bytes, so each U+FFFD in an exported request id is counted as one byte.
The model gets no such allowance, because the gateway decodes it from the request's JSON before cutting it, so it is stored as valid UTF-8 and exported unchanged, and a row read from the file itself is its stored bytes for both.

Every row read is held in memory, because duplicates are looked for across all inputs.
A row is a 248-byte struct plus about 180 bytes of strings, so about 0.5 KB, and ten million rows need several GB; this figure is computed from the struct, not profiled.
Streaming the aggregation is not done: the duplicate check would still need every entry id, so it would shrink the bound rather than remove it, and the CLI help states the limit instead.

## What an invoice line is

An invoice covers one tenant and the records whose `EndedAt` is in `[from, to)`, the rule `Store.Hourly` already uses: a request belongs to the period in which its last token was served.
A record ending exactly at `from` is in; one ending exactly at `to` is in the next period, so adjacent periods neither share nor lose a record.

A line is the records with the same **(model, accuracy, price source)**.
Grouping by accuracy and price source is what keeps a reader from mistaking one kind of number for another:

| accuracy | price source | the line says |
|---|---|---|
| `engine_final` | set | engine-counted tokens and their cost: the billable part |
| `engine_partial` | set | the engine's running count when the stream was cut, priced: a **lower bound** of what was served |
| `engine_final` / `engine_partial` | empty | engine-counted tokens with **no price** (the model was not in the price table when the request was written) |
| `estimated` | always empty | no tokens, only content events, which are not tokens; never priced |
| `unknown` | always empty | nothing the meter could read, refused requests included; never priced |

Each line carries the request count by outcome (completed, cut short, incomplete, refused, failed), the token sums, the content-event sum, and the cost.
Two price sources for the same model and accuracy are two lines, never one blended figure: the price table changed in the period, and the reader needs to see which part was priced from which evidence.

Cost is summed in integer nanodollars.
Each record's `CostUSD` is rounded to the nearest 1e-9 USD once, and the sums are integers, so the total is the same whatever order the records arrive in, and is printed with exactly nine decimals.
The rounding moves a line by at most 0.5e-9 USD per record; a sum that would overflow is refused.

The invoice's totals give the priced cost and, beside it, the count of requests the cost does **not** cover: unpriced engine records, estimated records, unknown records.
It also gives how many priced requests are partial, so the cost is known to be a lower bound when that count is not zero.
Nothing is excluded silently: every record in the period is in exactly one line.

What the invoice cannot cover, and says so in its notice:

- records the gateway never wrote (`gpuaas_gateway_usage_records_lost_total`); the ledger does not know them;
- records retention already pruned;
- other gateway replicas, each of which keeps its own file; several inputs can be given, and the invoice lists the ledger ids it read.

### Refusals

- **A duplicate entry id** anywhere in the input, inside the period or not, refuses the invoice and names the ids.
  A single SQLite file cannot hold one (the entry id is its primary key), so a duplicate means overlapping exports or a file edited by hand, and the reconciliation is the tool that explains it.
- **A row that breaks a schema rule**, as above.
- **`from` not before `to`**, or a missing tenant.

An empty period is not a refusal: the invoice says zero records and has no lines.

## Reconciliation rule

The independent count is the gateway's own Prometheus counters, incremented by `ObserveUsageWritten` for every record the store inserted:

- `gpuaas_gateway_usage_requests_total{tenant, model, outcome, accuracy}`
- `gpuaas_gateway_usage_tokens_total{tenant, model, kind, accuracy}`
- `gpuaas_gateway_usage_cost_usd_total{tenant, model}`
- `gpuaas_gateway_usage_records_lost_total`

They live in process memory and the rows live in the file, so they disagree when the file loses, duplicates or gains a row the process did not write (see the section on the Control API for what they cannot see).
They are not independent of the meter: both are fed the same `Record`, so the check catches what happens between write and read, not a miscounted token.

The ledger side is projected onto the counters' labels exactly as `ObserveUsageWritten` does: a refused record is counted under model `""`, tokens only when positive, cost only when positive.
Then, per label set:

- request counts must be **equal**;
- token sums must be **equal** (both are integers, exact in a float64 counter up to 2^53);
- cost must agree within the float rounding of the two sums, `(n + 2) * 2^-52 * (|ledger| + |counter after| + |counter before|)`, where n is the number of records summed.
  The counter adds the same float64 costs in write order and the ledger re-adds them, so the only legitimate difference is rounding.
  A missing or extra record cannot hide inside the bound, because it also changes the exact request count.
- the lost counter's delta must be **zero**: a lost record is missing from both sides alike, so they agree and are both short.

Any difference is a FAIL, listed with both values.
Nothing is netted: a label set with one more on each of two outcomes is two findings, not zero.
A duplicate entry id anywhere in the input is a FAIL of its own, looked for before the seq and tenant selection, so the reconciliation fails whatever the invoice refuses.
The report says which side has more, never why, because the ledger cannot establish the cause.

Which rows to compare: the counters cover what one process wrote since it started, so the rows must be the rows that process wrote.
The selection is by seq, `(-after-seq, -through-seq]`, the order rows were written in, not by `EndedAt`, because a spooled record from before a restart is written, and counted, by the next process.
An absent `-through-seq` means no upper bound, and an explicit one, `0` included, is a bound; equal bounds select no row, which is how an idle interval checks that the counters did not move.
With `-metrics-baseline` the comparison is against the counters' increase between two scrapes.
Both scrapes must carry `process_start_time_seconds`, as one unlabelled gauge with a finite positive value, and the same value in both, because a restarted process can climb past every earlier value before the second scrape and look monotonic.
A different start time, or a series that went down or vanished, is a counter reset and is refused rather than compared.
The gateway binary serves the start time through controller-runtime's process collector; a test in `cmd/gateway` pins that.
Rows from more than one ledger id are refused, because one process's counters describe one file.

The check is only exact on a quiet gateway: a batch is committed before its counters move, so a scrape taken during traffic can see rows the counters have not caught up with.
That reads as a FAIL, which is the right answer at that instant; repeat on a quiet gateway before calling it a defect.

A scrape that lacks `gpuaas_gateway_usage_records_lost_total` is refused: every gateway registers that series, so its absence means the file is not a gateway scrape, and comparing against it would read as a ledger full of extra rows.

## How this relates to the Control API

The Control API (`services/control-api`) already pulls every gateway's export into Postgres `usage_ledger` and serves two things over it.

- `GET /api/v1/tenants/{tenant}/usage` gives one tenant's totals over `[from, to)` by `ended_at`: request count, input and output token sums, and one `SUM(cost_usd)`.
  The invoice uses the same window rule, so for the same rows its total request count and token sums equal those totals.
  Its priced cost can differ from `costUsd` by at most 0.5e-9 USD per priced record, from the per-record rounding above.
  What the invoice adds is the split: that single cost sum blends price sources and partial lower bounds, and does not say how many requests it leaves unpriced.
- `GET /api/v1/usage/reconciliation` compares Postgres against the gateway's own `/usage` report per tenant, and reports `lostRecords` and the copies whose content conflicted.
  That is the gateway file against its copy.
  This reconciliation is not a second copy of it: it compares the gateway file against the gateway process's own counters, a pair the Control API never reads.

What the counter check can and cannot see, stated plainly because it is easy to over-read:

- The counters move only for rows the store inserted (`Recorder.settle` calls `onWritten` with the inserted records).
  A record lost before the store, by a full queue, a batch that failed every attempt or a drain that gave up, is missing from the file **and** from the request counters, so the two still agree.
  The only trace of it is `usage_records_lost_total`, and the check fails on any increase of it rather than letting the agreement read as completeness.
  A process killed with records in its memory queue leaves no trace in either, because the lost counter dies with it; no check here can find those.
- What the comparison itself finds is a file that no longer matches what the process wrote: rows removed by retention or a replaced volume, rows that appeared without being counted (a spooled record written by a later process is counted by that process, not this one), and duplicate entry ids in an export.

## Exposure

`platformctl usage invoice` and `platformctl usage reconcile`, beside `platformctl workload-runs`.
platformctl already exists to read durable records from a shell, so it gains a second record type rather than the repository gaining a ninth binary.
No Control API endpoint is added: the Control API's view is Postgres, and the counters this check needs are scraped from the gateway's metrics port, which the Control API does not read today.
Adding the invoice split to `/api/v1/tenants/{tenant}/usage` is the natural next step on that side, and is left to a change in the Java service.
`reconcile` exits non-zero on FAIL so a script can gate on it.
Both commands refuse an argument that is not a flag, because the flag parser stops at the first one and would drop every flag after it.
The text forms quote, with Go escapes, any caller-supplied value, in series keys as in invoice cells, that holds a control character, a space, a quote or a comma, or that reads `-`, so a model name cannot add a column, a row or a terminal escape; the JSON forms and the grouping keep the original bytes.
A ledger read and found empty is still named in both reports, because its identity comes from the file, not from its rows.

## What each test pins

| test | failure it pins |
|---|---|
| empty period | an invoice with no lines still states zero records, not an error and not a blank |
| boundary at `from` and `to` | a record at exactly `from` is in, at exactly `to` is out |
| nil cost on an engine record | an unpriced line with tokens and no cost; the total says how many requests it leaves out |
| estimated and unknown accuracy | their own lines, never priced, counted in the uncovered totals |
| mixed price sources | two lines for one model and accuracy, never one summed figure |
| partial accuracy | its own line, and the totals say the cost is a lower bound |
| duplicate entry id | the invoice refuses; the reconciliation fails and names the id |
| invalid row | a cost on an estimated record is refused, not summed |
| determinism | the same records in any order give byte-identical text and JSON |
| count mismatch | one row fewer in the ledger than the counters fails and names the label set |
| netting | +1 on one outcome and -1 on another is two findings |
| cost drift beyond rounding | fails; within rounding passes |
| baseline reset | a counter lower in the later scrape, or a different process start time, is refused |
| baseline without a start time | either scrape lacking `process_start_time_seconds` is refused |
| not a ledger | a zero-byte, text, unrelated or unrelated WAL-mode SQLite file, a directory, or another schema version is refused and left byte-identical |
| missing or null export field | a page with only `ledgerId`, a null `records`, a missing or null count, a missing `costUSD` are refused; `[]` and a null cost are not |
| schema mirror | status, lengths, cut-short cause, seq and time range are refused like the schema refuses them |
| control characters | a model with a tab, newline and escape is quoted in the table and unchanged in JSON; U+202E in a series key or entry id is escaped in the reconciliation text |
| exported request id at the bound | a stored 256-byte id with invalid bytes, exported by the real handler, is read |
| tenant and NUL | a leading NUL is refused; a stored prefix, NUL and long suffix the schema accepted is read |
| URI characters in the path | `?` (not on Windows, which forbids it), `#` and `%` in the file name open that file, not a decoy, and create nothing but its WAL sidecars |
| closed and live WAL ledgers | a closed one is read with its bytes unchanged and at most an empty `-wal` and a `-shm` added; a live one's rows in the log are seen, also through a symlink |
| symlink before clean | `link/../x.db` opens the file the operating system resolves, not a decoy beside the link |
| model allowance | an exported model of 100 U+FFFD is refused; the allowance is for exported request ids only, and not for rows read from the file |
| member names | a second-case or repeated member at page or record level is refused |
| process start shape | an infinite, NaN, zero, negative or labelled start time is refused |
| empty ledger | its identity is listed by the invoice and the reconciliation |
| duplicate outside the selection | the reconciliation fails on it |
| idle interval | equal seq bounds pass with a zero increase and fail with any other; `-through-seq 0` is a bound |
| leftover argument | both commands refuse it |
| lost records | a non-zero lost delta fails although both sides agree |
| not a gateway scrape | a scrape without the lost series is refused |
| gateway contract | rows observed through `ObserveUsageWritten` and gathered from the real registry reconcile to PASS, so a renamed series or label fails a test |
