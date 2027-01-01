-- The first UTC day a tenant is billed for.
-- A scheduled run rates every closed day from it that has no invoice, so a night that never ran is found by a later one.
CREATE TABLE tenant_billing_starts (
    tenant_id   TEXT PRIMARY KEY CHECK (length(tenant_id) > 0),
    start_day   DATE NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A tenant that already has invoices began on the day that holds its earliest window.
-- The day is taken whole, so a first window that began at noon leaves its morning owed and named, not forgotten.
INSERT INTO tenant_billing_starts (tenant_id, start_day)
SELECT tenant_id, (min(window_from) AT TIME ZONE 'UTC')::date FROM invoices GROUP BY tenant_id;

-- The day may move earlier, which only adds days to rate.
-- A later day would put invoices that exist before the start, and would stop the search for days already owed.
CREATE FUNCTION refuse_later_billing_start() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.tenant_id <> OLD.tenant_id OR NEW.start_day > OLD.start_day THEN
        RAISE EXCEPTION 'the billing start day of % moves only earlier: it is %, not %', OLD.tenant_id, OLD.start_day,
            NEW.start_day;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER tenant_billing_starts_only_earlier BEFORE UPDATE ON tenant_billing_starts
    FOR EACH ROW EXECUTE FUNCTION refuse_later_billing_start();
CREATE TRIGGER tenant_billing_starts_append_only BEFORE DELETE ON tenant_billing_starts
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();

-- One lock per tenant, taken by a new invoice and by a new start day until their transactions end.
-- Without it an invoice for an early window and the tenant's first start day could each be written without seeing
-- the other.
CREATE FUNCTION lock_billing_start(tenant TEXT) RETURNS void LANGUAGE sql AS $$
    SELECT pg_advisory_xact_lock(hashtextextended('billing-start:' || tenant, 0));
$$;

-- No invoice begins before its tenant's start day, whatever launched the job.
-- An invoice that already exists is let through: this INSERT is then the no-op that opens it again for a retry.
CREATE FUNCTION refuse_invoice_before_billing_start() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    first_day DATE;
BEGIN
    PERFORM lock_billing_start(NEW.tenant_id);
    IF EXISTS (SELECT 1 FROM invoices i WHERE i.tenant_id = NEW.tenant_id AND i.window_from = NEW.window_from
            AND i.window_to = NEW.window_to) THEN
        RETURN NEW;
    END IF;
    SELECT start_day INTO first_day FROM tenant_billing_starts WHERE tenant_id = NEW.tenant_id;
    IF first_day IS NOT NULL AND NEW.window_from < (first_day::timestamp AT TIME ZONE 'UTC') THEN
        RAISE EXCEPTION 'invoice %/%/% begins before the billing start day % of its tenant', NEW.tenant_id,
            NEW.window_from, NEW.window_to, first_day;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoices_not_before_billing_start BEFORE INSERT ON invoices
    FOR EACH ROW EXECUTE FUNCTION refuse_invoice_before_billing_start();

-- An invoice is named by its tenant and window, and its lines carry the same three columns.
-- Moving the window of an open invoice would slip it before the start day, or over rows its lines were not rated from.
CREATE FUNCTION refuse_invoice_key_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'invoice %/%/% never changes its tenant or window', OLD.tenant_id, OLD.window_from, OLD.window_to;
END;
$$;
CREATE TRIGGER invoices_key_is_fixed BEFORE UPDATE ON invoices
    FOR EACH ROW WHEN ((NEW.tenant_id, NEW.window_from, NEW.window_to) IS DISTINCT FROM (OLD.tenant_id, OLD.window_from, OLD.window_to))
    EXECUTE FUNCTION refuse_invoice_key_change();

-- The retry of not-final invoices reads them by when they were made.
CREATE INDEX invoices_not_final_created ON invoices (created_at) WHERE NOT final;
