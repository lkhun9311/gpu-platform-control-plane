-- The W3C trace id of the request each row records, as the gateway's ledger carries it from schema version 3.
-- The empty string is a request with no sampled trace, and a row copied from an older gateway, so every row has one value
-- and none is NULL.
-- A constant default adds the column without rewriting a row, so the append-only triggers are not reached.
ALTER TABLE usage_ledger ADD COLUMN trace_id TEXT NOT NULL DEFAULT ''
    CHECK (trace_id = '' OR trace_id ~ '^[0-9a-f]{32}$');
