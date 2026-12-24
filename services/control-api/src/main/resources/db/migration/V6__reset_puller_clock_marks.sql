-- Builds before the gateway sent a watermark wrote caught_up_at from the puller's own clock.
-- That mark can be ahead of usage the gateway still had queued, and the new writer only moves the mark forward, so it
-- would keep vouching for rows that never arrived.
-- Clearing it makes each source unknown until its next pass writes the gateway's own watermark, so billing waits
-- for that pass rather than finalize a window on a mark no gateway gave.
UPDATE ingest_cursors SET caught_up_at = NULL;
-- The same builds read gateways that could drop a record without a trace, and nothing tells when that ended.
-- So nothing before the first watermark can be vouched for: the gap stays open until it, as for a source met anew.
INSERT INTO ingest_gaps (source, gap_key, from_at, to_at, reason)
SELECT source, 'upgrade:' || ledger_id, 'epoch', NULL,
       'the source was read here before its gateway could report lost records'
FROM ingest_cursors
ON CONFLICT (source, gap_key) DO NOTHING;
