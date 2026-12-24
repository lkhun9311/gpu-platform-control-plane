-- Spans of time a gateway ledger cannot vouch for: rows of the source that ended in [from_at, to_at) may be missing.
-- A gap comes from a replaced ledger file (from the mark before it to the new file's first mark), or from a loss row
-- the gateway itself wrote (a killed process, records counted lost).
-- The caught-up mark alone cannot carry this, because it only moves forward and the new file's mark is soon past the
-- span; a window that overlaps a gap is complete only up to the gap's start, which is what billing is told.
-- to_at is NULL while the source has not vouched again since the gap opened.
CREATE TABLE ingest_gaps (
    source      TEXT NOT NULL,
    gap_key     TEXT NOT NULL,
    from_at     TIMESTAMPTZ NOT NULL,
    to_at       TIMESTAMPTZ,
    records     BIGINT,
    reason      TEXT NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (source, gap_key),
    CHECK (to_at IS NULL OR to_at >= from_at)
);
