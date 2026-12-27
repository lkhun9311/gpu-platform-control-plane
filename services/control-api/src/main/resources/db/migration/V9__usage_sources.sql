-- Every gateway replica whose ledger this service was ever told to read.
-- The configuration alone cannot say which replicas hold an invoice back: one that was removed leaves rows on its volume
-- that nobody has read, and it holds every later window until an administrator says when it stopped.
-- It is apart from ingest_cursors because a replica that never answered has no cursor and may still have served.
CREATE TABLE usage_sources (
    source     TEXT PRIMARY KEY,
    first_seen TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- When an administrator said the replica stopped; NULL while it may still have rows to give.
    stopped_at TIMESTAMPTZ
);
INSERT INTO usage_sources (source) SELECT source FROM ingest_cursors UNION SELECT source FROM ingest_gaps;
