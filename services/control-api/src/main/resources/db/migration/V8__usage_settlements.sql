-- An administrator's decision to accept usage the ledger cannot establish, for one tenant and one billing window.
-- It is on either a gap or a number of served requests without an engine count, and the gap's own row never changes.
-- A decision is not evidence, so it is kept apart from the ledger, and every reader is told which ones it relies on.
CREATE TABLE usage_settlements (
    id                 BIGSERIAL PRIMARY KEY,
    tenant_id          TEXT NOT NULL REFERENCES tenants (id),
    window_from        TIMESTAMPTZ NOT NULL,
    window_to          TIMESTAMPTZ NOT NULL,
    source             TEXT,
    gap_key            TEXT,
    uncounted_requests BIGINT CHECK (uncounted_requests > 0),
    -- Never negative: a gap or a missing count can only hide usage, and an amount to take off could leave an invoice no run can close.
    -- The scale is that of an invoice line, so billing adds it without rounding.
    adjustment         NUMERIC NOT NULL CHECK (adjustment BETWEEN 0 AND 1000000 AND scale(adjustment) <= 12),
    unit               TEXT NOT NULL CHECK (unit = 'USD'),
    reason             TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 500),
    settled_by         TEXT NOT NULL,
    settled_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (window_from < window_to),
    CHECK ((source IS NULL) = (gap_key IS NULL)),
    CHECK ((source IS NULL) = (uncounted_requests IS NOT NULL)),
    FOREIGN KEY (source, gap_key) REFERENCES ingest_gaps (source, gap_key),
    -- Of two callers that decide the same thing at once, these leave the first.
    -- A NULL never conflicts, so each constraint reaches only the kind of decision it names.
    UNIQUE (tenant_id, window_from, window_to, source, gap_key),
    UNIQUE (tenant_id, window_from, window_to, uncounted_requests)
);
CREATE TRIGGER usage_settlements_append_only BEFORE UPDATE OR DELETE ON usage_settlements
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER usage_settlements_no_truncate BEFORE TRUNCATE ON usage_settlements
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_rewrite();
