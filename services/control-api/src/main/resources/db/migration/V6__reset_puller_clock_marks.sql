-- Builds before the gateway sent a watermark wrote caught_up_at from the puller's own clock.
-- That mark can be ahead of usage the gateway still had queued, and the new writer only moves the mark forward, so it
-- would keep vouching for rows that never arrived.
-- Clearing it makes each source unknown until its next pass writes the gateway's own watermark, so billing waits
-- for that pass rather than finalize a window on a mark no gateway gave.
UPDATE ingest_cursors SET caught_up_at = NULL;
