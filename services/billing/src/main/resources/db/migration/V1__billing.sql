-- Billing's own schema; it never reads the control API's database, only its gRPC port.

-- An overlap check on time ranges per tenant needs equality on text inside a GiST index.
CREATE EXTENSION IF NOT EXISTS btree_gist;

-- Rows of these tables are facts once written: a price version, a stored exchange rate and a reconciliation attempt are
-- never edited, so an invoice that refers to one keeps meaning what it meant.
CREATE FUNCTION refuse_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$;

-- A token price table version; its prices are fixed once the version exists.
CREATE TABLE token_price_versions (
    version     BIGINT PRIMARY KEY CHECK (version > 0),
    description TEXT NOT NULL CHECK (length(description) > 0),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- USD per million tokens.
-- NUMERIC with a scale CHECK rather than NUMERIC(p, 6), because NUMERIC(p, 6) would round a seventh place away silently
-- instead of refusing it, and the line amounts are exact only while prices have at most six places.
CREATE TABLE token_prices (
    version             BIGINT NOT NULL REFERENCES token_price_versions (version),
    model               TEXT NOT NULL CHECK (length(model) > 0),
    input_usd_per_mtok  NUMERIC NOT NULL CHECK (input_usd_per_mtok >= 0 AND scale(input_usd_per_mtok) <= 6),
    output_usd_per_mtok NUMERIC NOT NULL CHECK (output_usd_per_mtok >= 0 AND scale(output_usd_per_mtok) <= 6),
    PRIMARY KEY (version, model)
);

-- USD/KRW daily rates.
-- A correction is a new version for the same date; the old row stays for the invoices that use it.
CREATE TABLE fx_rates (
    id          BIGSERIAL PRIMARY KEY,
    base        TEXT NOT NULL CHECK (base = 'USD'),
    quote       TEXT NOT NULL CHECK (quote = 'KRW'),
    rate_date   DATE NOT NULL,
    version     INTEGER NOT NULL CHECK (version > 0),
    krw_per_usd NUMERIC NOT NULL CHECK (krw_per_usd > 0 AND scale(krw_per_usd) <= 6),
    source      TEXT NOT NULL CHECK (length(source) > 0),
    source_date DATE NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (base, quote, rate_date, version)
);

-- One invoice per tenant and closed window, rated against one price version.
-- final is set only with every figure pinned, and once set the invoice and its lines cannot change (triggers below).
CREATE TABLE invoices (
    tenant_id        TEXT NOT NULL CHECK (length(tenant_id) > 0),
    window_from      TIMESTAMPTZ NOT NULL,
    window_to        TIMESTAMPTZ NOT NULL,
    price_version    BIGINT NOT NULL REFERENCES token_price_versions (version),
    status           TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'RECONCILED', 'MISMATCH')),
    final            BOOLEAN NOT NULL DEFAULT false,
    requests         BIGINT,
    input_tokens     BIGINT,
    output_tokens    BIGINT,
    amount_usd_exact NUMERIC,
    total_usd        NUMERIC CHECK (scale(total_usd) = 2),
    fx_rate_id       BIGINT REFERENCES fx_rates (id),
    total_krw        NUMERIC CHECK (scale(total_krw) = 0),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    finalized_at     TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, window_from, window_to),
    CHECK (window_from < window_to),
    CHECK (final = (finalized_at IS NOT NULL)),
    -- A MISMATCH or OPEN invoice is never final.
    CHECK (NOT final OR status = 'RECONCILED'),
    CHECK (NOT final OR (requests IS NOT NULL AND amount_usd_exact IS NOT NULL AND total_usd IS NOT NULL
        AND fx_rate_id IS NOT NULL AND total_krw IS NOT NULL)),
    -- Two invoices of one tenant over overlapping windows would bill the same rows twice.
    EXCLUDE USING gist (tenant_id WITH =, tstzrange(window_from, window_to) WITH &&)
);

-- One line per ledger entry, keyed by (tenant, window, entry id): the entry id is the ledger's own idempotency key, so a
-- second write of the same row is a no-op rather than a second line.
-- Line amounts are exact (scale at most 12); see Money.kt for the rule.
CREATE TABLE invoice_lines (
    tenant_id     TEXT NOT NULL,
    window_from   TIMESTAMPTZ NOT NULL,
    window_to     TIMESTAMPTZ NOT NULL,
    entry_id      TEXT NOT NULL CHECK (length(entry_id) > 0),
    -- Empty only on a refused request, whose model is whatever its body named, possibly nothing.
    model         TEXT NOT NULL,
    outcome       TEXT NOT NULL CHECK (outcome IN ('completed', 'cut_short', 'incomplete', 'failed', 'refused')),
    input_tokens  BIGINT NOT NULL CHECK (input_tokens >= 0),
    output_tokens BIGINT NOT NULL CHECK (output_tokens >= 0),
    input_usd     NUMERIC NOT NULL CHECK (input_usd >= 0 AND scale(input_usd) <= 12),
    output_usd    NUMERIC NOT NULL CHECK (output_usd >= 0 AND scale(output_usd) <= 12),
    ended_at      TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, window_from, window_to, entry_id),
    -- A refused request never reached a backend, so its line is free whatever its model.
    CHECK (outcome <> 'refused' OR (input_tokens = 0 AND output_tokens = 0 AND input_usd = 0 AND output_usd = 0)),
    FOREIGN KEY (tenant_id, window_from, window_to) REFERENCES invoices (tenant_id, window_from, window_to),
    CHECK (ended_at >= window_from AND ended_at < window_to)
);

-- Every reconciliation attempt, matched or not, with both sides' totals, so a MISMATCH can be read back later.
-- INCOMPLETE is an attempt that did not compare at all, because the control API could not vouch that its ledger held
-- the whole window; its reason says what the control API reported.
CREATE TABLE invoice_reconciliations (
    id                    BIGSERIAL PRIMARY KEY,
    tenant_id             TEXT NOT NULL,
    window_from           TIMESTAMPTZ NOT NULL,
    window_to             TIMESTAMPTZ NOT NULL,
    checked_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    outcome               TEXT NOT NULL CHECK (outcome IN ('RECONCILED', 'MISMATCH', 'INCOMPLETE')),
    reason                TEXT CHECK ((outcome = 'INCOMPLETE') = (reason IS NOT NULL)),
    billed_requests       BIGINT NOT NULL,
    billed_input_tokens   BIGINT NOT NULL,
    billed_output_tokens  BIGINT NOT NULL,
    metered_requests      BIGINT NOT NULL,
    metered_input_tokens  BIGINT NOT NULL,
    metered_output_tokens BIGINT NOT NULL,
    FOREIGN KEY (tenant_id, window_from, window_to) REFERENCES invoices (tenant_id, window_from, window_to)
);

CREATE TRIGGER token_price_versions_append_only BEFORE UPDATE OR DELETE ON token_price_versions
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER token_prices_append_only BEFORE UPDATE OR DELETE ON token_prices
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER fx_rates_append_only BEFORE UPDATE OR DELETE ON fx_rates
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER invoice_reconciliations_append_only BEFORE UPDATE OR DELETE ON invoice_reconciliations
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();

-- A price version's rows may be added only while no invoice uses it, so a version cannot change under an invoice.
CREATE FUNCTION refuse_price_of_used_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM invoices WHERE price_version = NEW.version) THEN
        RAISE EXCEPTION 'price version % is already used by an invoice', NEW.version;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER token_prices_frozen_once_used BEFORE INSERT ON token_prices
    FOR EACH ROW EXECUTE FUNCTION refuse_price_of_used_version();

-- A final invoice is never changed or removed.
CREATE FUNCTION refuse_final_invoice_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.final THEN
        RAISE EXCEPTION 'invoice %/%/% is final', OLD.tenant_id, OLD.window_from, OLD.window_to;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoices_final_is_final BEFORE UPDATE OR DELETE ON invoices
    FOR EACH ROW EXECUTE FUNCTION refuse_final_invoice_change();

-- Nor are the lines of one.
-- An UPDATE is checked against both the invoice the line leaves and the one it joins, and a line may not change
-- invoices at all: checking only the new parent would let a line be moved out of a final invoice into an open one.
CREATE FUNCTION refuse_line_of_final_invoice() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    r invoice_lines%ROWTYPE;
BEGIN
    IF TG_OP = 'UPDATE' AND (NEW.tenant_id, NEW.window_from, NEW.window_to)
            IS DISTINCT FROM (OLD.tenant_id, OLD.window_from, OLD.window_to) THEN
        RAISE EXCEPTION 'a line of invoice %/%/% cannot move to another invoice', OLD.tenant_id, OLD.window_from,
            OLD.window_to;
    END IF;
    FOREACH r IN ARRAY CASE TG_OP WHEN 'INSERT' THEN ARRAY[NEW] WHEN 'DELETE' THEN ARRAY[OLD] ELSE ARRAY[OLD, NEW] END
    LOOP
        IF EXISTS (SELECT 1 FROM invoices i WHERE i.tenant_id = r.tenant_id AND i.window_from = r.window_from
                AND i.window_to = r.window_to AND i.final) THEN
            RAISE EXCEPTION 'invoice %/%/% is final; its lines cannot change', r.tenant_id, r.window_from, r.window_to;
        END IF;
    END LOOP;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoice_lines_frozen_when_final BEFORE INSERT OR UPDATE OR DELETE ON invoice_lines
    FOR EACH ROW EXECUTE FUNCTION refuse_line_of_final_invoice();
