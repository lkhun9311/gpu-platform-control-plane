-- SETTLED is final like RECONCILED, but by an administrator's decision on usage the ledger could not establish.
-- It is never a passing state, so a reader that sees it can rely on the decision being stored with the invoice.
ALTER TABLE invoices DROP CONSTRAINT invoices_status_check;
ALTER TABLE invoices ADD CONSTRAINT invoices_status_check CHECK (status IN ('OPEN', 'RECONCILED', 'MISMATCH', 'SETTLED'));
ALTER TABLE invoices DROP CONSTRAINT invoices_check2;
ALTER TABLE invoices ADD CONSTRAINT invoices_final_status CHECK (NOT final OR status IN ('RECONCILED', 'SETTLED'));
ALTER TABLE invoices ADD CONSTRAINT invoices_settled_is_final CHECK (status <> 'SETTLED' OR final);

-- An attempt that relied on decisions compared equal, and its reason names them.
ALTER TABLE invoice_reconciliations DROP CONSTRAINT invoice_reconciliations_outcome_check;
ALTER TABLE invoice_reconciliations ADD CONSTRAINT invoice_reconciliations_outcome_check
    CHECK (outcome IN ('RECONCILED', 'MISMATCH', 'INCOMPLETE', 'SETTLED'));
ALTER TABLE invoice_reconciliations DROP CONSTRAINT invoice_reconciliations_check;
ALTER TABLE invoice_reconciliations ADD CONSTRAINT invoice_reconciliations_reason
    CHECK ((outcome IN ('INCOMPLETE', 'SETTLED')) = (reason IS NOT NULL));

-- The decisions a SETTLED invoice relies on, copied from the control API so the invoice explains itself.
-- Each adjustment is a line of its own beside invoice_lines, whose rated amounts it never changes.
CREATE TABLE invoice_settlements (
    tenant_id          TEXT NOT NULL,
    window_from        TIMESTAMPTZ NOT NULL,
    window_to          TIMESTAMPTZ NOT NULL,
    settlement_id      BIGINT NOT NULL,
    source             TEXT,
    gap_key            TEXT,
    uncounted_requests BIGINT,
    adjustment_usd     NUMERIC NOT NULL CHECK (scale(adjustment_usd) <= 12),
    reason             TEXT NOT NULL CHECK (length(reason) > 0),
    settled_at         TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, window_from, window_to, settlement_id),
    FOREIGN KEY (tenant_id, window_from, window_to) REFERENCES invoices (tenant_id, window_from, window_to),
    CHECK ((source IS NULL) = (gap_key IS NULL)),
    CHECK ((source IS NULL) = (uncounted_requests IS NOT NULL))
);
CREATE TRIGGER invoice_settlements_append_only BEFORE UPDATE OR DELETE ON invoice_settlements
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();

CREATE FUNCTION refuse_settlement_of_final_invoice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM invoices i WHERE i.tenant_id = NEW.tenant_id AND i.window_from = NEW.window_from
            AND i.window_to = NEW.window_to AND i.final) THEN
        RAISE EXCEPTION 'invoice %/%/% is final; it takes no settlement', NEW.tenant_id, NEW.window_from, NEW.window_to;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoice_settlements_before_final BEFORE INSERT ON invoice_settlements
    FOR EACH ROW EXECUTE FUNCTION refuse_settlement_of_final_invoice();

-- Neither final state can be written for the other's reason, whatever the job does.
CREATE FUNCTION refuse_unexplained_final_status() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    settled BOOLEAN := EXISTS (SELECT 1 FROM invoice_settlements s WHERE s.tenant_id = NEW.tenant_id
        AND s.window_from = NEW.window_from AND s.window_to = NEW.window_to);
BEGIN
    IF NEW.status = 'SETTLED' AND NOT settled THEN
        RAISE EXCEPTION 'invoice %/%/% has no settlement to be SETTLED by', NEW.tenant_id, NEW.window_from, NEW.window_to;
    END IF;
    IF NEW.status = 'RECONCILED' AND settled THEN
        RAISE EXCEPTION 'invoice %/%/% relies on a settlement and is not RECONCILED', NEW.tenant_id, NEW.window_from, NEW.window_to;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoices_final_status_is_explained BEFORE INSERT OR UPDATE ON invoices
    FOR EACH ROW WHEN (NEW.final) EXECUTE FUNCTION refuse_unexplained_final_status();
