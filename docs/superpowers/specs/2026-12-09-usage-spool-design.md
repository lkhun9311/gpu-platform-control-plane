# Usage ledger spool: closing the process-death and queue-overflow windows

Date: 2026-12-09. Status: design written before the code; implemented in `internal/usage/spool.go`; revised the same day after an independent review (section at the end).

This is metering, not billing.
Nothing on this page makes a record an invoice line; it narrows when a served request can go missing from the meter.

## How a record travels today

1. The handler builds a `usage.Record` with a gateway-minted random `EntryID` (`newRequestID`, 128 bits) and calls `Recorder.Submit` from its deferred `finish`.
2. `Submit` puts it on an in-memory channel of 16,384 (`usageQueue` in `cmd/gateway/main.go`) without blocking.
3. One writer goroutine takes up to 256 records and inserts them into the SQLite file in one transaction, `ON CONFLICT (entry_id) DO NOTHING`.
4. The Control API pulls `GET /usage/records?after=<seq>` by rowid cursor and inserts each row into Postgres `usage_ledger`, again `ON CONFLICT (entry_id) DO NOTHING`; a repeat whose content matches is a duplicate, one whose content differs goes to `usage_conflicts` (`services/control-api/.../usage/UsageLedger.java`).

So the reconcile is already idempotent by entry id, and a replay that reuses the same entry ids and the same content inserts zero new rows in either store.

## Where a record is lost now

| # | Window | Counted in `usage_records_lost_total` | Recovered |
|---|---|---|---|
| L1 | the request is still in its handler when exit stops waiting (`Drain`) | yes | no |
| L2 | the channel is full at `Submit` | yes | no |
| L3 | the batch fails three attempts (locked or failing SQLite) | yes | no |
| L4 | the record is queued or in the batch being written when the process is killed (OOM, SIGKILL, panic, node drain past the grace) | **no**: the counter dies with the process | no |
| L5 | the record is still queued when the writer's bounded close times out | yes | no |
| L6 | the schema refuses the record | yes | no, it can never be written |
| L7 | the SQLite file's disk fails or its volume is replaced | no | no |

L4 is the window a reviewer asks about, and it is the worst one: it is silent.

## What the spool changes

With `--usage-spool-dir` set, the queue between `Submit` and the writer is a directory of append-only segment files instead of the channel.

- `Submit` encodes the record into one frame and appends it to the active segment with a single `write(2)`, under one mutex, then wakes the writer.
  It never touches SQLite or Postgres, and it never blocks on the writer.
- The writer reads frames back from the segments in file order, writes them to SQLite in batches of up to 256 exactly as before, and only then marks them done.
- A segment is deleted once every frame in it is done and it is no longer the one being appended to.
- After each batch the writer records how far it has settled in a checkpoint file, so a restart takes back only the frames after it.
- At start, before the gateway listens, the spool opens every segment it finds and keeps every whole frame past the checkpoint; the writer writes them first, while the gateway already serves.
  Records that had already landed in SQLite before the process died insert nothing, because the entry id is the key.

Per window:

| # | With the spool |
|---|---|
| L1 | unchanged and still counted lost: the record does not exist yet, so there is nothing to spool |
| L2 | closed up to the spool's byte bound instead of 16,384 records in memory; past the bound the record is counted lost at `Submit`, and nothing is dropped uncounted |
| L3 | closed: a failing batch stays in the spool and is retried with a capped back-off for as long as the process runs, while new records fill the spool until L2 counts them lost |
| L4 | closed for process death, because a frame `write(2)` returned for is in the kernel's page cache, which survives the process; closed for node or power loss only up to the fsync policy below |
| L5 | closed: records the writer did not reach by the exit deadline stay in the spool, are reported as deferred rather than lost, and are written by the next start; a record whose append was still running at the deadline is settled when the append ends, deferred if the frame reached the file and lost if not |
| L6 | unchanged and counted lost, and the frame is marked done so this process does not retry it forever |
| L7 | unchanged: a spool on the same failed disk fails with it |

## What remains lossy

- **The window before the record exists.**
  A request still running at exit (L1), or a process killed while the handler runs, has no record to keep.
  L1 is counted; a kill mid-handler is not, because the counter dies too.
- **Node or power loss** loses whatever was written after the last fsync: up to one fsync interval of records, default 1 s.
- **Disk loss**, and **a Pod whose spool is on an `emptyDir`** that is deleted rather than restarted: a container restart keeps an `emptyDir`, a rescheduled Pod does not.
  The spool is only as durable as its volume; the same is true of the SQLite file beside it.
- **A frame torn by a crash** is unreadable; at start it is cut off and counted lost, one per damaged segment, which is a lower bound because a damaged tail can hold more than one frame.
- **A full spool** (L2) and **a schema refusal** (L6) are counted lost.
- The lost counter is still per process: a loss counted before a restart is not visible after it.
  Losses found at start (torn frames) are counted in the new process.
  A record the schema refused in the batch that was being written when the process died is replayed, refused and counted again.
- Two processes on one spool directory would corrupt each other's queue, and nothing locks it; each gateway process needs its own directory.
- **A stale checkpoint.**
  The checkpoint is not fsynced, so after a node crash it can be older than what was settled, and the restart replays the frames in between.
  Replay of a record still in the ledger inserts nothing; one whose row retention deleted in the meantime would be inserted again under a new seq, which needs a crash and a retention pass inside the same window.
  A checkpoint that cannot be written is logged and replays the same way.
  A checkpoint whose contents do not verify against their checksum is logged and replays every segment left the same way, rather than deleting segments it names.

## Frame format

`[u32 little-endian payload length][u32 CRC-32C of the payload][payload]`, payload a format byte (`2`) followed by a JSON object with every `Record` field, times as Unix nanoseconds and the cost as a JSON number.
The request id and model are base64 bytes, because the request id comes from a header and may hold bytes that are not UTF-8, which a JSON string would replace and so store a different id than the memory queue does.
The format byte exists because the encoding of the request id changed once already, from a JSON string to base64 bytes, and a frame read as the wrong format either fails to decode and is counted lost or, worse, decodes to a different request id.
The first format was never released, so no reader for it is kept: a spool holding a frame whose format byte is not `2` (a first-format payload begins with `{`) is refused at open with the segment named, and the gateway does not start until the operator moves the directory aside.
Refusing loudly is chosen over decoding both, because the only spools in the first format are test directories, and a second decoder would be code that no deployment exercises.
A later format change adds a decoder for the previous byte rather than reusing it.
Go's float64 encoding round-trips exactly, so a replayed record has the same content as the original, and the Control API's content comparison reads a second copy as a duplicate, never as a conflict.
A length above 64 KiB is refused as corrupt: a record is bounded far below that by `MaxIDBytes` and the fixed-width fields.
Reading stops at the first frame whose length is out of range or whose CRC does not match, and at a frame that runs past what was written to its segment.
A frame cut by the end of one read chunk is not damage; the next read starts at it.
Only the bytes a read returned are decoded, so a file shorter than what was written is counted as damage rather than read from a stale buffer.
A segment that cannot be opened or read is an I/O error, not damage: no frame is counted lost, the reader stays where it is and retries with a back-off capped at 5 s, and at exit the segment stays for the next start.
A failed read drops its handle, so the retry opens the file again rather than reading through a handle that may have gone stale.
An active segment found shorter than what was written is sealed before any loss the read met is reported, an undecodable frame included, so the next record starts a new segment rather than landing at the file's real end, behind the reader.
A record appended in the instant between the read that finds the damage and the seal still lands behind the reader; the next read counts it lost, so it is never dropped uncounted.
Frames counted lost by a read that took no record are settled at once, as a batch the writer finished would be, so a damaged tail that fills the bound does not refuse every later record until a restart.

## fsync policy and its latency cost

`--usage-spool-fsync-interval` (default `1s`):

- `> 0`: a background goroutine fsyncs every segment written since its last sync, once per interval, and once more when the spool closes, without waiting for the ledger writer to stop.
  `Submit` pays one `write(2)` and no fsync.
  A rolled segment keeps its handle until the next pass fsyncs it, and the directory is fsynced on the next pass after a segment is created, so a new file's name survives a crash; the request that crosses the roll size does not wait for either.
  Each segment carries its own unsynced mark and a count of syncs in flight; a roll during a sync keeps the handle open until that sync returns, and a failed fsync marks that segment again, so the next pass retries the file that failed rather than the new active one.
- `0`: every `Submit` fsyncs before it returns.
  `finish` runs deferred inside the handler, before `net/http` ends the response, so this puts one fsync between the engine's last token and the end of every client response, and serializes handlers on the spool mutex for its duration.

The benchmark in `internal/usage/spool_test.go` measures the request-path cost of each; the numbers are in `docs/05_LLM_SERVING_GATEWAY.md`.

## Ordering

Frames are appended under one mutex, so file order is `Submit` order.
The writer reads in file order and the next start replays in segment order then file order, so records reach SQLite in the order they were submitted, and rowid (the export's `seq`) follows it.
A record that had already landed before a crash keeps its earlier rowid; the replay skips it rather than moving it.
Order by end time was never guaranteed and is not now.

## Idempotency on replay

The spool stores the entry id the handler minted; nothing is re-minted on replay.
SQLite's primary key on `entry_id` makes a replayed record that already landed a no-op, and the written series count only rows the ledger inserted, so neither the metrics nor the export see it twice.
If the SQLite file was replaced while the spool survived, the replayed rows get new seqs under a new ledger id, and the Control API's `ON CONFLICT (entry_id) DO NOTHING` with content comparison counts them as duplicates.

## Bounded size

`--usage-spool-max-bytes` (default 256 MiB) bounds the bytes of every live segment together, counted before the frame is written.
A frame that would pass it is not written: `Submit` returns false and the record is counted lost.
Segments roll at 4 MiB, so up to one segment of done frames can still be on disk beside the live ones.
A typical frame is 432 bytes (32-hex ids, a 19-character model name, a price source), so the default holds about 620,000 records, about 21 hours at 8 req/s with the writer stopped.
When a frame would pass the bound and every frame of the active segment is settled, the active segment is rolled and deleted first, so a bound below the roll size does not refuse records the writer has kept up with.
A settled segment whose file cannot be deleted keeps its bytes in the bound until a later pass deletes it, so the bound stays a bound on disk.
Its read handle, and its append handle once synced, are closed before the delete, because some volumes refuse to delete an open file.
A frame that would pass the bound first retries deleting settled sealed segments, so a restart whose checkpoint covers a full segment, or a delete that failed once, does not refuse every later record.

## Startup recovery

`usage.OpenSpool` runs before the gateway listens:

1. Read the checkpoint, and list the segment files in number order.
   A missing checkpoint means none; one that exists and cannot be read stops the open, because reading it as missing would replay settled records.
   The checkpoint holds the position, the digest of every byte of its segment the writer read before it (the first 16 bytes of their SHA-256, zero when the writer passed over damage to reach it), and a CRC-32C of both; one that does not parse or verify is not trusted, is logged, and the open proceeds as with none.
   Until the seventh revision the digest covered only the frame ending at the position; such a checkpoint has the same form, does not match the new digest unless that frame is the segment's first, and so replays its segment.
   A checkpoint in the earlier format without the digest does not parse, so the first start of this version replays every segment left.
2. Delete every segment numbered below a trusted checkpoint's: it was wholly settled.
   The writer records a sealed segment it settled to its end, a damaged one included, as the start of the next segment, so such a segment is deleted here whole and never read.
   A segment whose delete fails does not stop the open: the failure is reported through the I/O error hook, the file is kept ahead of the reader without being read, its bytes stay in the bound, and a later prune deletes it.
   An empty segment whose delete fails in step 3 is kept the same way.
3. Refuse the spool if a whole frame carries another format byte.
   Read each other segment from offset 0; stop at the first bad frame, truncate the file there and count one torn record.
   In the checkpoint's segment, start after the checkpoint's offset only when a whole frame ends there and the digest of every byte before it is the checkpoint's; otherwise start from 0.
   An offset alone proves nothing: a file shortened after the checkpoint and then appended to can end another record's frame exactly at it, or past it, and that record is indistinguishable from what was there by position, so the segment is replayed and the bytes cut off are counted torn rather than assumed settled.
4. Every segment found becomes part of the queue ahead of the new active segment, which always gets a number above both the files and the checkpoint.
5. The writer starts and writes them before anything submitted later, concurrently with serving; already-present entry ids insert nothing.

## Configuration

`--usage-spool-dir` is empty by default, so the ledger behaves exactly as before unless the operator asks for the spool.
It needs `--usage-ledger-path`, because the spool is the ledger's queue and nothing else reads it.
The spool directory should be on the same volume as the ledger file, so that a volume that survives keeps both.

## Revision after review

An independent review of the first version found twelve problems; each was reproduced by a test that failed first where that was possible, then fixed.

- A bound below the roll size refused every record after the first, because the settled active segment was never reclaimed.
- A frame whose length was damaged to run past its segment made the reader read the same offset forever.
- A segment that could not be opened, as when file descriptors ran out, had its intact frames counted lost and skipped.
- `release` could remove segments while the fsync loop was still in a pass; a test that blocks the loop's fsync now pins the order.
- A segment shorter than what was written was decoded from bytes an earlier read had left in the buffer.
- An unclean restart replayed settled frames, which re-inserted rows retention had deleted; the checkpoint closes that.
- A record whose append was still running when the exit deadline passed was reported as deferred before it was known to be on disk.
- A segment that could not be deleted left the bound while still on disk.
- The roll fsynced the sealed segment and the directory on the request path.
  The measured interval-mode cost fell from about 2.0 µs to about 1.3 µs per record with the revision, which fits two fsyncs per 4 MiB roll spread over about 10,000 records, but the revision changed other things too and the cause was not isolated.
- A failed interval fsync was not retried while the spool was idle.
- A request id that was not UTF-8 was rewritten by the JSON encoding.
- Tests that simulated a killed process left its goroutines running; they now release them at cleanup.

## Second revision after review

A second review of the revision found thirteen more.
Each code defect below has a test that fails when its fix is reverted.
Of the test defects, the close left running failed under `-race` as the review reported, and the in-memory wait failed once checkpoint writing was delayed by 300 ms; the spools left unreleased have no test that can fail, and were fixed by reading.

- Changing the request id to base64 changed the frame format with no way to tell the formats apart; frames now carry a format byte, and a frame of another format is refused at open.
- `syncPending` cleared the active segment's mark before its fsync ran, so a roll in between closed the handle under the fsync, and a failed fsync then marked the new active segment rather than the one that failed.
- After a restart whose checkpoint covered a full segment, every record was refused, because only the active segment was reclaimed under the bound.
- A segment found truncated stayed open for appends at its shorter end, behind the reader, so later records were counted lost without reaching the ledger.
- The last fsync ran only when the writer released the spool, which a store stuck through the exit deadline delays.
- A checkpoint with a damaged digit was obeyed and deleted unsettled segments; it now carries a checksum.
- A checkpoint that existed but could not be read was taken as absent and replayed settled records.
- A failed read kept its handle, so a handle gone stale failed every retry.
- A failed append was settled after the accounting lock was released, so a close giving up in between counted it deferred.
- A close that gave up subtracted the records still being appended from those pending, and the writer could settle a record before its append was marked finished, so that close could publish a negative count; a record is now counted pending when the queue makes it visible to the writer, under the queue's lock, and nothing is subtracted.
- Three tests left a spool's goroutine or a recorder's close running past their temporary directory, and one waited on the checkpoint in memory rather than on disk.

## Third revision after review

A third review of the second revision found three more and a test defect.
Each code defect below has a test that fails when its fix is reverted.

- The damaged segment was sealed only after its loss was reported, so a `Submit` while the report ran could still append behind the reader.
- Frames counted lost by a read that took no record were never settled, so a damaged tail that filled the bound refused every record until a restart.
  Settling them leaves the checkpoint past the last whole frame, which recovery had taken as untrusted and replayed the whole segment from; this revision made recovery take nothing back, which the fifth revision replaced.
- A settled segment was deleted before its read handle was closed, so a volume that refuses to delete an open file never let it go.
- Two fsync tests waited without a bound and skipped releasing the held sync when they failed, so a regression hung the package instead of failing.

## Fourth revision after review

A fourth review of the third revision found one defect and three smaller ones.

- A damaged tail the writer had counted lost and settled was counted lost again at the next start when part of a frame was left past the last whole one; this revision cut off bytes the checkpoint lay past without counting them, which the fifth revision replaced.
- A read that found its segment short reported an undecodable frame before sealing the segment; decode errors are now reported after the seal, and a test fails when they are reported first.
- Two tests could leave their reader, or the spool standing in for a killed process, running past a failure.
  They now join the reader and close the handles before the spool is released or reopened; the panic the review described for the first was not reproduced in three forced timeouts, so this fix rests on reading the code.

## Fifth revision after review

A fifth review found that the checkpoint offset alone was taken as proof the writer had seen damage.
A segment shortened before the reader met the damage, then appended to at its new end before a crash, held a record no one had counted, and the restart cut it off as settled: torn 0 and recovered 0.
The third revision's rule had the same flaw for a whole frame appended at a shortened end, which the restart skipped as settled.

- Recovery no longer infers anything from an offset past the last whole frame: it replays the segment and counts the cut-off bytes torn, as the first version did, which can replay more and never hides a record.
- The writer instead records a sealed segment it settled to its end as the start of the next segment, so a damaged segment it counted is deleted whole at the next start rather than read.
- Tests pin both sides: a record appended at a shortened end is counted torn when part of it is left, and taken back when it is whole; a settled damaged segment is neither taken back nor counted twice.
  Each fails when its rule is reverted: the fourth revision's suppression, the third revision's take-nothing-back, and keeping the mark at the segment's end.
- What remains: a damaged segment the writer could not settle to its end, because a record slipped in between the read that found the damage and the seal, keeps a mark inside it; a crash before the reader reaches that record replays the segment's settled frames and counts the damage torn again.
  This revision said that over-counts and never under-counts; the sixth revision corrected it.

## Sixth revision after review

A sixth review found that the fifth revision still lost an accepted record uncounted.
Three equal frames were settled with the active segment unsealed, so the checkpoint stayed inside it at the end of the third; the file was cut to two frames and one record appended, which ended exactly at the checkpoint's offset, and the restart started after it: torn 0 and recovered 0.

- The checkpoint now carries the digest of the frame the writer read that ends at its offset, and recovery starts after the offset only when the frame ending there has that digest.
  A mark that settles damage and ends at no frame the writer read carries a zero digest, which is never trusted.
  Tests reproduce the reviewed case and two siblings found while fixing it: two records appended after a cut to one frame that end at the checkpoint, and two records that slip in between the read that finds the segment short and the seal and end where the reader's view of it ended.
  All three fail with offset-only trust.
- A settled segment, or an empty one, whose delete fails at open no longer stops the gateway from starting; it is reported, counted in the bound, never read, and deleted by a later prune.
- The seal race was described too strongly.
  More than one `Submit` can finish between the read that snapshots the frame count and the seal, and a crash before the next read leaves recovery to cut off every record behind the damage while counting one torn record per segment.
  The count at a restart is therefore a lower bound, as it is for any torn tail: it can count the damage the previous process already counted a second time and still count fewer records than the damage hid.

## Seventh revision after review

A seventh review of the sixth revision found one more uncounted loss and one bound that refused records the writer had kept up with.
Each has a test that fails on the sixth revision and passes with the fix.

- A matching final frame did not prove the writer had read the frames before it.
  Three equal frames were settled, the segment was cut to the first, and three records were appended at the shortened end before the next read.
  The reader resumed at its old offset, read only the third of them, and settled it; a crash before the next read left a checkpoint whose frame matched, and the restart took nothing back: torn 0 and recovered 0, though the other two were intact and never read.
  The checkpoint's digest now covers every byte of the segment the writer read before its offset, kept as a running SHA-256 by the reader, and recovery trusts the offset only when the bytes on disk before it have that digest.
  Otherwise the segment is replayed, which can take back settled records, counted in `Recovered` and harmless by entry id unless retention ran in between, and never hides one.
  A reader that passes over damage drops its running digest, and every later mark in that segment carries the zero digest, which is never trusted.
  The checkpoint's form, `num off digest sum`, is unchanged; only what the digest covers changed.
- Pruning stopped at the first settled segment whose delete failed, so every later settled segment stayed in the bound with it, and the bound refused records although the writer had settled every one.
  Pruning now deletes every settled sealed segment at the front and keeps only those whose delete failed, with their bytes still in the bound.
  A reader whose own segment was deleted now goes on with the next segment after it rather than the oldest one left, which could be a settled segment kept only because it would not go; the test fails with either rule reverted.
  `release` deletes what it can the same way, and keeps the checkpoint while any file remains.
