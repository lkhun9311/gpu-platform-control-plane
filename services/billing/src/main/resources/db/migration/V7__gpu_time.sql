-- GPU time on the invoice: a price per GPU class, one line per pod, and the record that the window was covered.

-- USD per GPU-second, in the same versions as the token prices, so an invoice is still rated against one version.
-- Per second and not per hour: a division by 3600 does not end in decimal, and a line would have to be rounded.
-- The scale CHECK refuses a tenth place instead of rounding it away, as token_prices does for a seventh.
CREATE TABLE gpu_prices (
    version            BIGINT NOT NULL REFERENCES token_price_versions (version),
    gpu_class          TEXT NOT NULL CHECK (length(gpu_class) > 0),
    usd_per_gpu_second NUMERIC NOT NULL CHECK (usd_per_gpu_second >= 0 AND scale(usd_per_gpu_second) <= 9),
    PRIMARY KEY (version, gpu_class)
);
CREATE TRIGGER gpu_prices_append_only BEFORE UPDATE OR DELETE ON gpu_prices
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
-- A version that invoices already use may still gain the price of a class it lacks, unlike a token price.
-- A class without a price is a refusal and never a zero, so no figure of any invoice was made without the price, and an
-- open invoice whose token lines hold it at a version from before GPU time was rated would otherwise have no way on.

-- NULL on both says that GPU time was not rated for this invoice, which is not the same as none was held.
ALTER TABLE invoices ADD COLUMN gpu_nanos BIGINT CHECK (gpu_nanos >= 0);
ALTER TABLE invoices ADD COLUMN gpu_usd_exact NUMERIC CHECK (gpu_usd_exact >= 0 AND scale(gpu_usd_exact) <= 18);
ALTER TABLE invoices ADD CONSTRAINT invoices_gpu_figures_together CHECK ((gpu_nanos IS NULL) = (gpu_usd_exact IS NULL));

-- That the meter's ledger was read for this window and vouched for all of it.
-- The span is the one coverage span of the meter that holds the window, in the ledger's own nanoseconds.
-- The CHECK is the guarantee itself: a rating whose span does not hold the window cannot be stored, so an invoice
-- with GPU figures never rests on a window the meter did not watch from end to end.
CREATE TABLE invoice_gpu_ratings (
    tenant_id                  TEXT NOT NULL,
    window_from                TIMESTAMPTZ NOT NULL,
    window_to                  TIMESTAMPTZ NOT NULL,
    -- The price version these GPU figures were rated at, which an open invoice may have left since.
    price_version              BIGINT NOT NULL,
    gpu_class                  TEXT NOT NULL CHECK (length(gpu_class) > 0),
    covered_from_unix_nanos    BIGINT NOT NULL,
    covered_through_unix_nanos BIGINT NOT NULL,
    lines                      BIGINT NOT NULL CHECK (lines >= 0),
    gpu_nanos                  BIGINT NOT NULL CHECK (gpu_nanos >= 0),
    usd_exact                  NUMERIC NOT NULL CHECK (usd_exact >= 0 AND scale(usd_exact) <= 18),
    rated_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, window_from, window_to),
    FOREIGN KEY (tenant_id, window_from, window_to) REFERENCES invoices (tenant_id, window_from, window_to),
    CHECK (covered_from_unix_nanos <= extract(epoch FROM window_from) * 1000000000
        AND covered_through_unix_nanos >= extract(epoch FROM window_to) * 1000000000)
);

-- One line per pod of the meter's ledger, keyed by the pod's UID, which is the ledger's own key.
-- held_from and held_to are the pod's interval clipped to the window, in the ledger's nanoseconds, and the CHECKs
-- tie every figure of the line to the others, so a line can be recomputed from itself and traced to its ledger row.
CREATE TABLE invoice_gpu_lines (
    tenant_id            TEXT NOT NULL,
    window_from          TIMESTAMPTZ NOT NULL,
    window_to            TIMESTAMPTZ NOT NULL,
    pod_uid              TEXT NOT NULL CHECK (length(pod_uid) > 0),
    namespace            TEXT NOT NULL,
    pod_name             TEXT NOT NULL,
    gpu_class            TEXT NOT NULL CHECK (length(gpu_class) > 0),
    gpus                 BIGINT NOT NULL CHECK (gpus > 0),
    held_from_unix_nanos BIGINT NOT NULL,
    held_to_unix_nanos   BIGINT NOT NULL,
    gpu_nanos            BIGINT NOT NULL CHECK (gpu_nanos > 0),
    evidence             TEXT NOT NULL CHECK (evidence IN ('observed', 'running_at_window_end', 'list_time')),
    ledger_state         TEXT NOT NULL CHECK (ledger_state IN ('open', 'observed', 'unobserved_end', 'end_unknown')),
    start_incomplete     BOOLEAN NOT NULL,
    policy_changed       BOOLEAN NOT NULL,
    usd_per_gpu_second   NUMERIC NOT NULL CHECK (usd_per_gpu_second >= 0 AND scale(usd_per_gpu_second) <= 9),
    usd                  NUMERIC NOT NULL CHECK (usd >= 0 AND scale(usd) <= 18),
    PRIMARY KEY (tenant_id, window_from, window_to, pod_uid),
    FOREIGN KEY (tenant_id, window_from, window_to) REFERENCES invoice_gpu_ratings (tenant_id, window_from, window_to),
    CHECK (held_from_unix_nanos < held_to_unix_nanos),
    CHECK (held_from_unix_nanos >= extract(epoch FROM window_from) * 1000000000
        AND held_to_unix_nanos <= extract(epoch FROM window_to) * 1000000000),
    CHECK (gpu_nanos = gpus * (held_to_unix_nanos - held_from_unix_nanos)),
    -- Written as a product, because NUMERIC division picks a scale and a product does not.
    CHECK (usd * 1000000000 = gpu_nanos * usd_per_gpu_second),
    -- Only an observed row carries a finish the kubelet wrote.
    CHECK ((evidence = 'observed') = (ledger_state = 'observed'))
);

-- The GPU rows of a final invoice are never changed, added or removed, as its token lines are not.
CREATE FUNCTION refuse_gpu_row_of_final_invoice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'INSERT' AND EXISTS (SELECT 1 FROM invoices i WHERE i.tenant_id = OLD.tenant_id
            AND i.window_from = OLD.window_from AND i.window_to = OLD.window_to AND i.final) THEN
        RAISE EXCEPTION 'invoice %/%/% is final; its GPU rows cannot change', OLD.tenant_id, OLD.window_from, OLD.window_to;
    END IF;
    IF TG_OP <> 'DELETE' AND EXISTS (SELECT 1 FROM invoices i WHERE i.tenant_id = NEW.tenant_id
            AND i.window_from = NEW.window_from AND i.window_to = NEW.window_to AND i.final) THEN
        RAISE EXCEPTION 'invoice %/%/% is final; its GPU rows cannot change', NEW.tenant_id, NEW.window_from, NEW.window_to;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoice_gpu_lines_frozen_when_final BEFORE INSERT OR UPDATE OR DELETE ON invoice_gpu_lines
    FOR EACH ROW EXECUTE FUNCTION refuse_gpu_row_of_final_invoice();
CREATE TRIGGER invoice_gpu_ratings_frozen_when_final BEFORE INSERT OR UPDATE OR DELETE ON invoice_gpu_ratings
    FOR EACH ROW EXECUTE FUNCTION refuse_gpu_row_of_final_invoice();

-- An invoice becomes final only with GPU figures that are the sums of its GPU lines, whatever the job does.
-- Without a rating it has no GPU line and no GPU figure; with one, the invoice, the rating and the lines agree.
CREATE FUNCTION refuse_final_with_other_gpu_figures() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    rated      invoice_gpu_ratings%ROWTYPE;
    line_count BIGINT;
    line_nanos NUMERIC;
    line_usd   NUMERIC;
BEGIN
    SELECT count(*), coalesce(sum(gpu_nanos), 0), coalesce(sum(usd), 0) INTO line_count, line_nanos, line_usd
        FROM invoice_gpu_lines l
        WHERE l.tenant_id = NEW.tenant_id AND l.window_from = NEW.window_from AND l.window_to = NEW.window_to;
    SELECT * INTO rated FROM invoice_gpu_ratings r
        WHERE r.tenant_id = NEW.tenant_id AND r.window_from = NEW.window_from AND r.window_to = NEW.window_to;
    IF NOT FOUND THEN
        IF NEW.gpu_nanos IS NOT NULL THEN
            RAISE EXCEPTION 'invoice %/%/% states GPU time and has no GPU rating', NEW.tenant_id, NEW.window_from, NEW.window_to;
        END IF;
        RETURN NEW;
    END IF;
    IF rated.price_version <> NEW.price_version THEN
        RAISE EXCEPTION 'invoice %/%/% has price version % and its GPU time was rated at %', NEW.tenant_id,
            NEW.window_from, NEW.window_to, NEW.price_version, rated.price_version;
    END IF;
    IF NEW.gpu_nanos IS NULL OR NEW.gpu_nanos <> line_nanos OR NEW.gpu_usd_exact <> line_usd
            OR rated.lines <> line_count OR rated.gpu_nanos <> line_nanos OR rated.usd_exact <> line_usd THEN
        RAISE EXCEPTION 'invoice %/%/% states GPU figures that are not the sums of its GPU lines', NEW.tenant_id,
            NEW.window_from, NEW.window_to;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER invoices_gpu_figures_match_lines BEFORE INSERT OR UPDATE ON invoices
    FOR EACH ROW WHEN (NEW.final) EXECUTE FUNCTION refuse_final_with_other_gpu_figures();
